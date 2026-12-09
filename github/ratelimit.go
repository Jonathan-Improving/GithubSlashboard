package github

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	gh "github.com/google/go-github/v66/github"
)

const (
	headerRetryAfter     = "Retry-After"
	headerRateRemaining  = "X-RateLimit-Remaining"
	headerRateReset      = "X-RateLimit-Reset"
	secondaryLimitPhrase = "secondary rate limit"

	// secondaryDefaultWait is GitHub's documented floor when a secondary limit
	// carries no Retry-After: wait at least a minute before retrying.
	secondaryDefaultWait = time.Minute

	// throttleBodyPeek bounds how much of a 403 body is read to recognise a
	// secondary-limit message.
	throttleBodyPeek = 4096
)

// RateLimitPolicy governs how the acquisition client survives GitHub
// throttling (TDD 1.7). All three values come from config.
type RateLimitPolicy struct {
	Retries int           // retries after the first attempt
	MaxWait time.Duration // longest single wait honoured; longer aborts
	Spacing time.Duration // minimum gap between consecutive requests

	// TransientBackoff is the first wait before retrying a transient failure
	// (network error or 5xx); it doubles per retry. The retry budget is Retries.
	TransientBackoff time.Duration
}

// throttleTransport spaces requests and, on a throttled response, waits out
// the server's requested delay and retries. It only ever replays a request
// whose body can be re-obtained, and the tool issues read-only calls, so a
// replay is always safe (TDD 1.3).
type throttleTransport struct {
	next   http.RoundTripper
	policy RateLimitPolicy
	log    *slog.Logger
	stats  *requestStats

	sleep func(ctx context.Context, d time.Duration) error
	now   func() time.Time

	mu   sync.Mutex
	last time.Time
}

func newThrottleTransport(next http.RoundTripper, p RateLimitPolicy, log *slog.Logger) *throttleTransport {
	if log == nil {
		log = slog.Default()
	}
	return &throttleTransport{next: next, policy: p, log: log, stats: newRequestStats(), sleep: sleepCtx, now: time.Now}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// space blocks until Spacing has elapsed since the previous request began.
func (t *throttleTransport) space(ctx context.Context) error {
	if t.policy.Spacing <= 0 {
		return nil
	}
	t.mu.Lock()
	wait := t.policy.Spacing - t.now().Sub(t.last)
	t.last = t.now()
	if wait > 0 {
		t.last = t.last.Add(wait)
	}
	t.mu.Unlock()
	return t.sleep(ctx, wait)
}

func (t *throttleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	for attempt := 0; ; attempt++ {
		if err := t.space(ctx); err != nil {
			return nil, err
		}
		t.stats.recordSent(kindOf(req))
		resp, err := t.next.RoundTrip(req)
		if err != nil {
			if ctx.Err() != nil || attempt >= t.policy.Retries {
				return nil, err
			}
			next, rerr := rewind(req)
			if rerr != nil {
				return nil, err
			}
			wait := t.transientWait(attempt)
			t.log.Warn("github request failed, retrying", "error", err.Error(),
				"wait", wait.String(), "attempt", attempt+1, "of", t.policy.Retries)
			if serr := t.sleep(ctx, wait); serr != nil {
				return nil, fmt.Errorf("waiting to retry github request: %w", serr)
			}
			req = next
			continue
		}
		t.stats.recordQuota(resp)
		if isTransientStatus(resp.StatusCode) && attempt < t.policy.Retries {
			if next, rerr := rewind(req); rerr == nil {
				wait := t.transientWait(attempt)
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				t.log.Warn("github server error, retrying",
					"status", resp.StatusCode, "wait", wait.String(), "attempt", attempt+1, "of", t.policy.Retries)
				if serr := t.sleep(ctx, wait); serr != nil {
					return nil, fmt.Errorf("waiting to retry github request: %w", serr)
				}
				req = next
				continue
			}
		}
		wait, throttled := t.throttleWait(resp)
		if !throttled {
			return resp, nil
		}
		if attempt >= t.policy.Retries {
			return resp, nil // out of retries: surface GitHub's own error
		}
		if wait > t.policy.MaxWait {
			t.log.Warn("github throttle wait exceeds cap, not waiting",
				"wait", wait.String(), "cap", t.policy.MaxWait.String())
			return resp, nil
		}
		next, rerr := rewind(req)
		if rerr != nil {
			return resp, nil // body cannot be replayed; surface the throttle
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		t.log.Warn("github throttled, waiting before retry",
			"status", resp.StatusCode, "wait", wait.String(), "attempt", attempt+1, "of", t.policy.Retries)
		t.stats.recordThrottleWait()
		if err := t.sleep(ctx, wait); err != nil {
			return nil, fmt.Errorf("waiting out github throttle: %w", err)
		}
		req = next
	}
}

// isTransientStatus reports a server-side failure worth retrying (TDD 1.7a).
func isTransientStatus(code int) bool {
	switch code {
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// transientWait is the exponential backoff before retry number attempt+1.
func (t *throttleTransport) transientWait(attempt int) time.Duration {
	return t.policy.TransientBackoff << uint(attempt)
}

// rewind returns a request safe to send again, or an error if its body cannot
// be re-obtained.
func rewind(req *http.Request) (*http.Request, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return req, nil
	}
	if req.GetBody == nil {
		return nil, fmt.Errorf("request body is not replayable")
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	c := req.Clone(req.Context())
	c.Body = body
	return c, nil
}

// throttleWait reports whether resp is a throttle and how long to wait.
func (t *throttleTransport) throttleWait(resp *http.Response) (time.Duration, bool) {
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusForbidden {
		return 0, false
	}
	if ra := resp.Header.Get(headerRetryAfter); ra != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second, true
		}
	}
	if resp.Header.Get(headerRateRemaining) == "0" {
		if reset, err := strconv.ParseInt(resp.Header.Get(headerRateReset), 10, 64); err == nil {
			if d := time.Unix(reset, 0).Sub(t.now()); d > 0 {
				return d, true
			}
			return 0, true
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return secondaryDefaultWait, true
	}
	// A bare 403 is only a throttle if its message says so; peek and restore.
	peek, _ := io.ReadAll(io.LimitReader(resp.Body, throttleBodyPeek))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peek), resp.Body), resp.Body}
	if strings.Contains(strings.ToLower(string(peek)), secondaryLimitPhrase) {
		return secondaryDefaultWait, true
	}
	return 0, false
}

// IncompleteSearchPolicy governs re-asking for a search page that GitHub
// answered with incomplete_results after a server-side timeout (TDD 1.2a).
type IncompleteSearchPolicy struct {
	Retries int           // retries after the first attempt; 0 means try once and give up
	Pause   time.Duration // wait between attempts
}

// searchPage fetches one page of a search, re-asking up to the configured
// retry count while GitHub reports the page incomplete. A page that is still
// incomplete after the last attempt is an error: a partial match set is never
// returned to the caller (ANTI-PATTERNS #11).
func (c *Client) searchPage(ctx context.Context, query string, opts *gh.SearchOptions) (*gh.IssuesSearchResult, *gh.Response, error) {
	sleep := c.sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	for attempt := 0; ; attempt++ {
		res, resp, err := c.rest.Search.Issues(ctx, query, opts)
		if err != nil {
			return nil, nil, err
		}
		if !res.GetIncompleteResults() {
			return res, resp, nil
		}
		if attempt >= c.searchRetry.Retries {
			return nil, nil, fmt.Errorf("search %q returned incomplete results (GitHub search timeout) — aborting rather than persisting a partial match set", query)
		}
		slog.Warn("github search incomplete, retrying page",
			"attempt", attempt+1, "of", c.searchRetry.Retries, "pause", c.searchRetry.Pause.String())
		if err := sleep(ctx, c.searchRetry.Pause); err != nil {
			return nil, nil, fmt.Errorf("waiting to retry incomplete search: %w", err)
		}
	}
}

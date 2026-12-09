package github

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type scripted struct {
	resps []*http.Response
	calls int
}

func (s *scripted) RoundTrip(*http.Request) (*http.Response, error) {
	i := s.calls
	if i >= len(s.resps) {
		i = len(s.resps) - 1
	}
	s.calls++
	return s.resps[i], nil
}

func resp(code int, body string, hdr map[string]string) *http.Response {
	h := http.Header{}
	for k, v := range hdr {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func harness(next http.RoundTripper, p RateLimitPolicy) (*throttleTransport, *[]time.Duration) {
	tt := newThrottleTransport(next, p, nil)
	var slept []time.Duration
	tt.sleep = func(_ context.Context, d time.Duration) error {
		if d > 0 {
			slept = append(slept, d)
		}
		return nil
	}
	return tt, &slept
}

func get() *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "https://api.github.com/x", nil)
	return r
}

// TDD 1.7: a secondary limit with Retry-After is waited out and retried.
func TestThrottleRetriesAfterRetryAfter(t *testing.T) {
	s := &scripted{resps: []*http.Response{
		resp(403, "You have exceeded a secondary rate limit", map[string]string{"Retry-After": "7"}),
		resp(200, "ok", nil),
	}}
	tt, slept := harness(s, RateLimitPolicy{Retries: 2, MaxWait: time.Minute})
	got, err := tt.RoundTrip(get())
	if err != nil || got.StatusCode != 200 {
		t.Fatalf("want 200, got %v %v", got, err)
	}
	if len(*slept) != 1 || (*slept)[0] != 7*time.Second {
		t.Fatalf("want one 7s wait, got %v", *slept)
	}
}

// A bare 403 whose body names the secondary limit waits GitHub's one-minute floor.
func TestThrottleBare403SecondaryMessage(t *testing.T) {
	s := &scripted{resps: []*http.Response{
		resp(403, "You have exceeded a secondary rate limit.", nil),
		resp(200, "ok", nil),
	}}
	tt, slept := harness(s, RateLimitPolicy{Retries: 1, MaxWait: 5 * time.Minute})
	if got, _ := tt.RoundTrip(get()); got.StatusCode != 200 {
		t.Fatalf("want 200, got %d", got.StatusCode)
	}
	if len(*slept) != 1 || (*slept)[0] != time.Minute {
		t.Fatalf("want one 1m wait, got %v", *slept)
	}
}

// An ordinary 403 (permissions) is never retried.
func TestThrottleIgnoresPlain403(t *testing.T) {
	s := &scripted{resps: []*http.Response{resp(403, "Resource not accessible", nil)}}
	tt, slept := harness(s, RateLimitPolicy{Retries: 3, MaxWait: time.Minute})
	got, _ := tt.RoundTrip(get())
	body, _ := io.ReadAll(got.Body)
	if got.StatusCode != 403 || s.calls != 1 || len(*slept) != 0 || string(body) != "Resource not accessible" {
		t.Fatalf("plain 403 mishandled: code=%d calls=%d slept=%v body=%q", got.StatusCode, s.calls, *slept, body)
	}
}

// Retries are bounded; the final throttle is surfaced for the caller to abort on.
func TestThrottleGivesUpAfterRetries(t *testing.T) {
	th := func() *http.Response { return resp(429, "", map[string]string{"Retry-After": "1"}) }
	s := &scripted{resps: []*http.Response{th(), th(), th()}}
	tt, _ := harness(s, RateLimitPolicy{Retries: 2, MaxWait: time.Minute})
	got, _ := tt.RoundTrip(get())
	if got.StatusCode != 429 || s.calls != 3 {
		t.Fatalf("want 429 after 3 attempts, got %d after %d", got.StatusCode, s.calls)
	}
}

// A wait beyond MaxWait aborts immediately rather than stalling a scheduled run.
func TestThrottleWaitOverCapNotHonoured(t *testing.T) {
	s := &scripted{resps: []*http.Response{resp(403, "", map[string]string{"Retry-After": "3600"})}}
	tt, slept := harness(s, RateLimitPolicy{Retries: 3, MaxWait: time.Minute})
	got, _ := tt.RoundTrip(get())
	if got.StatusCode != 403 || s.calls != 1 || len(*slept) != 0 {
		t.Fatalf("over-cap wait mishandled: %d calls=%d slept=%v", got.StatusCode, s.calls, *slept)
	}
}

// Requests are spaced by the configured gap.
func TestThrottleSpacesRequests(t *testing.T) {
	s := &scripted{resps: []*http.Response{resp(200, "", nil)}}
	tt, slept := harness(s, RateLimitPolicy{Spacing: 250 * time.Millisecond})
	fixed := time.Unix(1000, 0)
	tt.now = func() time.Time { return fixed }
	_, _ = tt.RoundTrip(get())
	_, _ = tt.RoundTrip(get())
	if len(*slept) != 1 || (*slept)[0] != 250*time.Millisecond {
		t.Fatalf("want one 250ms spacing wait, got %v", *slept)
	}
}

// TDD 1.8: every request is counted by kind, throttle waits are counted, and the
// remaining quota GitHub reports is kept per resource.
func TestRequestStatsCountByKind(t *testing.T) {
	s := newRequestStats()
	mk := func(path string, k requestKind) *http.Request {
		req, _ := http.NewRequest(http.MethodGet, "https://api.github.com"+path, nil)
		if k != "" {
			req = req.WithContext(withRequestKind(req.Context(), k))
		}
		return req
	}
	s.recordSent(kindOf(mk("/search/issues", requestKindPR)))
	s.recordSent(kindOf(mk("/graphql", requestKindPR)))
	s.recordSent(kindOf(mk("/repos/o/n/pulls/1", requestKindPR)))
	s.recordSent(kindOf(mk("/repos/o/n/issues/1", requestKindIssue)))
	s.recordSent(kindOf(mk("/user", "")))
	s.recordThrottleWait()
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set(headerRateRemaining, "4999")
	resp.Header.Set(headerRateResource, "search")
	s.recordQuota(resp)

	if s.total() != 5 {
		t.Errorf("total = %d, want 5", s.total())
	}
	for k, want := range map[requestKind]int{requestKindSearch: 1, requestKindGraphQL: 1, requestKindPR: 1, requestKindIssue: 1, requestKindOther: 1} {
		if s.sent[k] != want {
			t.Errorf("%s = %d, want %d", k, s.sent[k], want)
		}
	}
	if s.throttleWaits != 1 || s.remaining["search"] != "4999" {
		t.Errorf("waits=%d remaining=%v", s.throttleWaits, s.remaining)
	}
}

type failThen struct {
	errs  int
	codes []int
	calls int
}

func (f *failThen) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	if f.calls <= f.errs {
		return nil, errors.New("dial tcp: lookup api.github.com: no such host")
	}
	i := f.calls - f.errs - 1
	if i >= len(f.codes) {
		i = len(f.codes) - 1
	}
	return resp(f.codes[i], "x", nil), nil
}

// TDD 1.7a: DNS/network errors and 5xx are retried with doubling backoff.
func TestTransientErrorAndServerErrorRetried(t *testing.T) {
	f := &failThen{errs: 1, codes: []int{502, 200}}
	tt, slept := harness(f, RateLimitPolicy{Retries: 3, TransientBackoff: time.Second})
	got, err := tt.RoundTrip(get())
	if err != nil || got.StatusCode != 200 {
		t.Fatalf("want 200, got %v %v", got, err)
	}
	if len(*slept) != 2 || (*slept)[0] != time.Second || (*slept)[1] != 2*time.Second {
		t.Fatalf("want 1s,2s backoff, got %v", *slept)
	}
}

// TDD 1.7a: a persistent failure surfaces after the retry budget.
func TestTransientFailureSurfacesAfterBudget(t *testing.T) {
	f := &failThen{errs: 100}
	tt, _ := harness(f, RateLimitPolicy{Retries: 2, TransientBackoff: time.Second})
	if _, err := tt.RoundTrip(get()); err == nil {
		t.Fatal("want error")
	}
	if f.calls != 3 {
		t.Fatalf("want 3 attempts, got %d", f.calls)
	}
	s := &scripted{resps: []*http.Response{resp(503, "x", nil)}}
	tt, _ = harness(s, RateLimitPolicy{Retries: 1, TransientBackoff: time.Second})
	if got, _ := tt.RoundTrip(get()); got.StatusCode != 503 || s.calls != 2 {
		t.Fatalf("want 503 after 2 calls, got %d/%d", got.StatusCode, s.calls)
	}
}

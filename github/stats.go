package github

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// headerRateResource names which GitHub quota (core, search, graphql) a
// response's X-RateLimit-Remaining belongs to.
const headerRateResource = "X-RateLimit-Resource"

// requestKind groups GitHub requests for the per-run count (TDD 1.8).
type requestKind string

const (
	requestKindSearch  requestKind = "search"
	requestKindPR      requestKind = "pr_read"
	requestKindIssue   requestKind = "issue_read"
	requestKindGraphQL requestKind = "graphql"
	// A GraphQL search, and a batched GraphQL read of many items.
	requestKindGraphQLSearch requestKind = "graphql_search"
	requestKindGraphQLRead   requestKind = "graphql_read"
	requestKindOther         requestKind = "other"
)

type requestKindKey struct{}

// withRequestKind tags ctx so requests made under it are counted as kind. A
// REST search is recognised by its path whatever the tag, and a GraphQL request
// counts as plain graphql unless tagged as a GraphQL search or batched read.
func withRequestKind(ctx context.Context, k requestKind) context.Context {
	return context.WithValue(ctx, requestKindKey{}, k)
}

func kindOf(req *http.Request) requestKind {
	switch p := req.URL.Path; {
	case strings.HasPrefix(p, "/search/"):
		return requestKindSearch
	case strings.HasSuffix(p, "/graphql"):
		switch k, _ := req.Context().Value(requestKindKey{}).(requestKind); k {
		case requestKindGraphQLSearch, requestKindGraphQLRead:
			return k
		}
		return requestKindGraphQL
	}
	if k, ok := req.Context().Value(requestKindKey{}).(requestKind); ok {
		return k
	}
	return requestKindOther
}

// requestStats counts what one run sent to GitHub. Safe for concurrent use.
type requestStats struct {
	mu            sync.Mutex
	sent          map[requestKind]int
	throttleWaits int
	remaining     map[string]string // quota resource -> last reported remaining
}

func newRequestStats() *requestStats {
	return &requestStats{sent: map[requestKind]int{}, remaining: map[string]string{}}
}

func (s *requestStats) recordSent(k requestKind) {
	s.mu.Lock()
	s.sent[k]++
	s.mu.Unlock()
}

func (s *requestStats) recordThrottleWait() {
	s.mu.Lock()
	s.throttleWaits++
	s.mu.Unlock()
}

func (s *requestStats) recordQuota(resp *http.Response) {
	rem := resp.Header.Get(headerRateRemaining)
	if rem == "" {
		return
	}
	res := resp.Header.Get(headerRateResource)
	if res == "" {
		res = "core"
	}
	s.mu.Lock()
	s.remaining[res] = rem
	s.mu.Unlock()
}

// total is the number of requests sent, retries included.
func (s *requestStats) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, v := range s.sent {
		n += v
	}
	return n
}

// logAttrs renders the counts as structured log attributes, in a stable order.
func (s *requestStats) logAttrs() []any {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	kinds := []requestKind{requestKindSearch, requestKindPR, requestKindIssue, requestKindGraphQL,
		requestKindGraphQLSearch, requestKindGraphQLRead, requestKindOther}
	attrs := []any{}
	for _, k := range kinds {
		total += s.sent[k]
		attrs = append(attrs, string(k), s.sent[k])
	}
	attrs = append([]any{"requests", total}, attrs...)
	attrs = append(attrs, "throttle_waits", s.throttleWaits)
	res := make([]string, 0, len(s.remaining))
	for r := range s.remaining {
		res = append(res, r)
	}
	sort.Strings(res)
	for _, r := range res {
		attrs = append(attrs, "quota_remaining_"+r, s.remaining[r])
	}
	return attrs
}

// LogRequestStats logs how many GitHub requests this client sent, by kind, how
// many throttle waits occurred, and the quota GitHub last reported remaining
// (TDD 1.8). Call it once at the end of a run, aborted or not.
func (c *Client) LogRequestStats(log *slog.Logger) {
	if c.stats == nil {
		return
	}
	log.Info("github requests this run", c.stats.logAttrs()...)
}

package github

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

var revisitNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

var testRevisit = RevisitPolicy{Factor: 1.0 / 12, Min: 0, Max: 7 * 24 * time.Hour}

// TDD 1.11: a longer-idle item waits longer, within the configured bounds.
func TestRevisitIntervalGrowsWithIdleAgeWithinBounds(t *testing.T) {
	p := RevisitPolicy{Factor: 1.0 / 12, Min: 30 * time.Minute, Max: 7 * 24 * time.Hour}
	day := 24 * time.Hour
	if got := p.Interval(day); got != 2*time.Hour {
		t.Errorf("1 day idle: want 2h, got %s", got)
	}
	if got := p.Interval(time.Hour); got != 30*time.Minute {
		t.Errorf("below the minimum: want 30m, got %s", got)
	}
	if got := p.Interval(120 * day); got != 7*day {
		t.Errorf("above the maximum: want 7d, got %s", got)
	}
	prev := time.Duration(0)
	for _, idle := range []time.Duration{time.Hour, day, 3 * day, 15 * day, 45 * day, 120 * day} {
		got := p.Interval(idle)
		if got < prev {
			t.Errorf("interval shrank at idle %s: %s < %s", idle, got, prev)
		}
		prev = got
	}
}

func TestAssessDueness(t *testing.T) {
	lastActivity := revisitNow.Add(-24 * time.Hour) // 2h interval
	base := crawlState{key: "o/n#1", lastActivity: lastActivity, lastQueried: revisitNow.Add(-time.Hour), updated: lastActivity}

	cases := []struct {
		name   string
		mutate func(*crawlState)
		policy RevisitPolicy
		due    bool
		active bool
	}{
		{"TDD 1.9 idle and not yet due", func(*crawlState) {}, testRevisit, false, false},
		{"TDD 1.9 interval elapsed", func(s *crawlState) { s.lastQueried = revisitNow.Add(-3 * time.Hour) }, testRevisit, true, false},
		{"TDD 1.10 activity since last crawl", func(s *crawlState) { s.updated = revisitNow.Add(-time.Minute) }, testRevisit, true, true},
		{"TDD 1.10 changed hard fact", func(s *crawlState) { s.changed = true }, testRevisit, true, true},
		{"TDD 1.12 never crawled", func(s *crawlState) { s.lastQueried = time.Time{} }, testRevisit, true, false},
		{"TDD 1.15 untrusted verdict", func(s *crawlState) { s.untrusted = true }, testRevisit, true, false},
		{"TDD 1.17 factor zero", func(*crawlState) {}, RevisitPolicy{}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			tc.mutate(&s)
			got := assess(s, tc.policy, revisitNow)
			if got.due != tc.due || got.active != tc.active {
				t.Errorf("due=%v active=%v, want due=%v active=%v", got.due, got.active, tc.due, tc.active)
			}
		})
	}
	if got := assess(crawlState{key: "x", lastActivity: lastActivity}, testRevisit, revisitNow); !math.IsInf(got.overdue, 1) {
		t.Errorf("never-crawled item must be infinitely overdue, got %v", got.overdue)
	}
}

// TDD 1.18: no cap crawls every due item; a cap bounds the count.
func TestSelectCrawlHonoursCap(t *testing.T) {
	var cands []crawlCandidate
	for i := 0; i < 10; i++ {
		cands = append(cands, crawlCandidate{key: fmt.Sprint(i), due: true, overdue: 1, idle: time.Duration(i) * time.Hour})
	}
	cands = append(cands, crawlCandidate{key: "not-due"})
	if got := selectCrawl(cands, CrawlCap{}); len(got) != 10 || got["not-due"] {
		t.Errorf("no cap: want the 10 due items, got %v", got)
	}
	if got := selectCrawl(cands, CrawlCap{Cap: 4, ReserveShare: 0.25}); len(got) != 4 {
		t.Errorf("cap 4: want 4 crawled, got %d", len(got))
	}
}

// TDD 1.19: with no reserve, active items come first, then least idle.
func TestSelectCrawlRanksActiveThenLeastIdle(t *testing.T) {
	cands := []crawlCandidate{
		{key: "idle-old", due: true, idle: 90 * 24 * time.Hour, overdue: 1},
		{key: "idle-young", due: true, idle: 2 * 24 * time.Hour, overdue: 1},
		{key: "active-old", due: true, active: true, idle: 60 * 24 * time.Hour, overdue: 1},
		{key: "idle-mid", due: true, idle: 10 * 24 * time.Hour, overdue: 1},
	}
	got := selectCrawl(cands, CrawlCap{Cap: 2})
	if !got["active-old"] || !got["idle-young"] || len(got) != 2 {
		t.Errorf("want active-old and idle-young, got %v", got)
	}
}

// TDD 1.20: a due set larger than the cap on every run still crawls every item
// within a bounded number of runs, the idlest included.
func TestSelectCrawlStarvesNoItem(t *testing.T) {
	const items, capN, runs = 100, 10, 60
	type item struct{ lastActivity, lastQueried time.Time }
	state := map[string]*item{}
	for i := 0; i < items; i++ {
		// Spread idle ages from a day to 200 days; all crawled once long ago.
		idle := time.Duration(i*2+1) * 24 * time.Hour
		state[fmt.Sprint(i)] = &item{lastActivity: revisitNow.Add(-idle), lastQueried: revisitNow.Add(-idle)}
	}
	// A schedule whose minimum interval is below the cadence keeps every item
	// due on every run, so the cap is exceeded indefinitely.
	policy := RevisitPolicy{Factor: 1.0 / 12, Min: 0, Max: time.Minute}
	lastCrawlRun := map[string]int{}
	worstGap := 0
	now := revisitNow
	for run := 1; run <= runs; run++ {
		now = now.Add(30 * time.Minute)
		var cands []crawlCandidate
		for k, it := range state {
			cands = append(cands, assess(crawlState{key: k, lastActivity: it.lastActivity, lastQueried: it.lastQueried}, policy, now))
		}
		chosen := selectCrawl(cands, CrawlCap{Cap: capN, ReserveShare: 0.2})
		if len(chosen) > capN {
			t.Fatalf("run %d crawled %d > cap %d", run, len(chosen), capN)
		}
		for k := range chosen {
			state[k].lastQueried = now
			if gap := run - lastCrawlRun[k]; gap > worstGap {
				worstGap = gap
			}
			lastCrawlRun[k] = run
		}
	}
	for k := range state {
		if lastCrawlRun[k] == 0 {
			t.Errorf("item %s never crawled in %d runs", k, runs)
		}
	}
	// ⌈D ÷ R⌉ with D=100 due and R=2 reserved slots.
	if bound := int(math.Ceil(float64(items) / 2)); worstGap > bound {
		t.Errorf("an item waited %d runs, beyond the ⌈D÷R⌉ bound of %d", worstGap, bound)
	}
}

// --- FetchTracked against a stub GitHub ---

type stubItem struct {
	number  int
	state   string // search state: open | closed
	updated time.Time
}

func searchBody(items ...stubItem) string {
	var parts []string
	for _, it := range items {
		parts = append(parts, fmt.Sprintf(`{
			"number": %d, "title": "PR %d",
			"html_url": "https://github.com/o/n/pull/%d",
			"pull_request": {"url": "https://api.github.com/repos/o/n/pulls/%d"},
			"state": %q, "created_at": "2026-01-01T00:00:00Z", "updated_at": %q
		}`, it.number, it.number, it.number, it.number, it.state, it.updated.Format(time.RFC3339)))
	}
	return fmt.Sprintf(`{"total_count": %d, "incomplete_results": false, "items": [%s]}`, len(items), strings.Join(parts, ","))
}

// prStub serves the searches and a per-PR crawl. Every PR resource reports
// pullState (closed or merged keeps the crawl off the open-only GraphQL path).
type prStub struct {
	mu        sync.Mutex
	authored  []stubItem
	reviewed  []stubItem
	pullState map[int]string // closed | merged | open
	queries   []string
	pullGets  map[int]int
}

func (s *prStub) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/search/"):
		q := r.URL.Query().Get("q")
		s.queries = append(s.queries, q)
		switch {
		case strings.Contains(q, "author:"):
			_, _ = w.Write([]byte(searchBody(s.authored...)))
		case strings.Contains(q, "reviewed-by:"):
			_, _ = w.Write([]byte(searchBody(s.reviewed...)))
		default:
			_, _ = w.Write([]byte(searchBody()))
		}
	case strings.Contains(p, "/pulls/") && !strings.Contains(p, "/reviews"):
		var n int
		_, _ = fmt.Sscanf(p[strings.LastIndex(p, "/")+1:], "%d", &n)
		s.pullGets[n]++
		st := s.pullState[n]
		if st == "" {
			st = "closed"
		}
		merged := st == "merged"
		state := "closed"
		if st == "open" {
			state = "open"
		}
		_, _ = fmt.Fprintf(w, `{"number": %d, "title": "PR %d", "html_url": "https://github.com/o/n/pull/%d",
			"state": %q, "merged": %t, "closed_at": "2026-05-01T00:00:00Z", "merged_at": "2026-05-01T00:00:00Z",
			"created_at": "2026-01-01T00:00:00Z"}`, n, n, n, state, merged)
	default:
		_, _ = w.Write([]byte(`[]`))
	}
}

func newStubClient(t *testing.T, s *prStub) *Client {
	t.Helper()
	if s.pullGets == nil {
		s.pullGets = map[int]int{}
	}
	ts := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(ts.Close)
	c := newTestSearchClient(t, ts)
	c.login = "op"
	c.now = func() time.Time { return revisitNow }
	c.SetAcquisitionPolicy(AcquisitionPolicy{Submitter: testRevisit, Reviewer: testRevisit, Issue: testRevisit})
	return c
}

func storedOpen(n int, role model.Role, lastActivity, lastQueried time.Time) model.PR {
	return model.PR{Repo: "o/n", Number: n, Role: role, Bucket: model.BucketOpen,
		Action: model.ActionAuthorActive, LastActivity: lastActivity, LastQueried: lastQueried,
		Created: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Companion: "stored note"}
}

func find(out []model.PR, n int) (model.PR, bool) {
	for _, p := range out {
		if p.Number == n {
			return p, true
		}
	}
	return model.PR{}, false
}

// TDD 1.9, TDD 1.10, TDD 1.12, TDD 1.21: an idle PR whose revisit is not due is carried with no
// per-PR request and its last_queried unchanged; an active one and a
// never-crawled one are crawled and stamped with the run's start.
func TestFetchTrackedGatesTheCrawl(t *testing.T) {
	lastActivity := revisitNow.Add(-10 * 24 * time.Hour) // 20h interval
	lastQueried := revisitNow.Add(-time.Hour)
	s := &prStub{authored: []stubItem{
		{number: 1, state: "open", updated: lastActivity},
		{number: 2, state: "open", updated: revisitNow.Add(-time.Minute)},
		{number: 3, state: "open", updated: lastActivity},
	}}
	c := newStubClient(t, s)
	prior := map[string]model.PR{
		"o/n#1": storedOpen(1, model.RoleSubmitter, lastActivity, lastQueried),
		"o/n#2": storedOpen(2, model.RoleSubmitter, lastActivity, lastQueried),
		"o/n#3": storedOpen(3, model.RoleSubmitter, lastActivity, time.Time{}),
	}
	out, err := c.FetchTracked(t.Context(), prior, false, nil, discardLog())
	if err != nil {
		t.Fatalf("FetchTracked: %v", err)
	}

	idle, _ := find(out, 1)
	if !idle.Carried || s.pullGets[1] != 0 {
		t.Errorf("idle PR: want carried with no request, got carried=%v gets=%d", idle.Carried, s.pullGets[1])
	}
	if !idle.LastQueried.Equal(lastQueried) || idle.Companion != "stored note" {
		t.Errorf("idle PR must keep its stored record, got %+v", idle)
	}
	for _, n := range []int{2, 3} {
		p, _ := find(out, n)
		if p.Carried || s.pullGets[n] != 1 || !p.LastQueried.Equal(revisitNow) {
			t.Errorf("PR %d: want crawled and stamped, got carried=%v gets=%d last_queried=%s", n, p.Carried, s.pullGets[n], p.LastQueried)
		}
	}
}

// TDD 1.21: an item culled by the cap stays due, last_queried unchanged.
func TestFetchTrackedCulledItemStaysDue(t *testing.T) {
	lastActivity := revisitNow.Add(-24 * time.Hour)
	s := &prStub{authored: []stubItem{
		{number: 1, state: "open", updated: revisitNow},
		{number: 2, state: "open", updated: revisitNow},
	}}
	c := newStubClient(t, s)
	c.acq.PRCap = CrawlCap{Cap: 1}
	old := revisitNow.Add(-48 * time.Hour)
	prior := map[string]model.PR{
		"o/n#1": storedOpen(1, model.RoleSubmitter, lastActivity, old),
		"o/n#2": storedOpen(2, model.RoleSubmitter, lastActivity, old),
	}
	out, err := c.FetchTracked(t.Context(), prior, false, nil, discardLog())
	if err != nil {
		t.Fatalf("FetchTracked: %v", err)
	}
	var carried []model.PR
	for _, p := range out {
		if p.Carried {
			carried = append(carried, p)
		}
	}
	if len(carried) != 1 || !carried[0].LastQueried.Equal(old) {
		t.Fatalf("want exactly one culled PR with last_queried unchanged, got %+v", carried)
	}
}

// TDD 1.16: a deep run crawls everything and keeps the full reviewed-by history.
func TestFetchTrackedDeepRunIgnoresSchedule(t *testing.T) {
	lastActivity := revisitNow.Add(-10 * 24 * time.Hour)
	s := &prStub{reviewed: []stubItem{{number: 1, state: "open", updated: lastActivity}}}
	c := newStubClient(t, s)
	c.acq.PRCap = CrawlCap{Cap: 1}
	prior := map[string]model.PR{"o/n#1": storedOpen(1, model.RoleReviewer, lastActivity, revisitNow.Add(-time.Minute))}
	if _, err := c.FetchTracked(t.Context(), prior, true, nil, discardLog()); err != nil {
		t.Fatalf("FetchTracked: %v", err)
	}
	if s.pullGets[1] != 1 {
		t.Errorf("deep run must crawl the idle PR, got %d gets", s.pullGets[1])
	}
	for _, q := range s.queries {
		if strings.Contains(q, "reviewed-by:") && strings.Contains(q, "is:open") {
			t.Errorf("deep run must not narrow reviewed-by: %q", q)
		}
	}
}

// TDD 1.22, 1.23: with reviewed-by narrowed to open PRs, a stored open PR the searches
// no longer list is checked: merged since, it moves to merged; still open, it
// is dropped. A stored terminal PR no search lists keeps its row.
func TestFetchTrackedRecoversUnlistedPRs(t *testing.T) {
	s := &prStub{pullState: map[int]string{1: "merged", 2: "open"}}
	c := newStubClient(t, s)
	stamp := revisitNow.Add(-time.Hour)
	merged := storedOpen(3, model.RoleReviewer, stamp, stamp)
	merged.Bucket, merged.Action = model.BucketMerged, ""
	prior := map[string]model.PR{
		"o/n#1": storedOpen(1, model.RoleReviewer, stamp, stamp),
		"o/n#2": storedOpen(2, model.RoleReviewer, stamp, stamp),
		"o/n#3": merged,
	}
	out, err := c.FetchTracked(t.Context(), prior, false, nil, discardLog())
	if err != nil {
		t.Fatalf("FetchTracked: %v", err)
	}
	for _, q := range s.queries {
		if strings.Contains(q, "reviewed-by:") && !strings.Contains(q, "is:open") {
			t.Errorf("reviewed-by must be narrowed to open PRs: %q", q)
		}
	}
	if p, ok := find(out, 1); !ok || p.GitHubState != model.GitHubStateMerged || p.Role != model.RoleReviewer {
		t.Errorf("PR merged since last run must be kept as merged, got %+v (found=%v)", p, ok)
	}
	if _, ok := find(out, 2); ok {
		t.Errorf("a still-open PR no search lists must be dropped")
	}
	if p, ok := find(out, 3); !ok || p.GitHubState != model.GitHubStateMerged || p.Carried {
		t.Errorf("an unlisted stored terminal PR must be carried, got %+v (found=%v)", p, ok)
	}
	if s.pullGets[3] != 0 {
		t.Errorf("a stored terminal PR must not be fetched")
	}
}

// TDD 1.13: a crawl that fails aborts acquisition and leaves every stored
// record, last_queried included, exactly as it was.
func TestFetchTrackedAbortLeavesPriorUntouched(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/search/") {
			if strings.Contains(r.URL.Query().Get("q"), "author:") {
				_, _ = w.Write([]byte(searchBody(stubItem{number: 1, state: "open", updated: revisitNow})))
				return
			}
			_, _ = w.Write([]byte(searchBody()))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	c := newTestSearchClient(t, ts)
	c.now = func() time.Time { return revisitNow }
	c.SetAcquisitionPolicy(AcquisitionPolicy{Submitter: testRevisit})
	stamp := revisitNow.Add(-48 * time.Hour)
	prior := map[string]model.PR{"o/n#1": storedOpen(1, model.RoleSubmitter, stamp, stamp)}
	before := prior["o/n#1"]

	if _, err := c.FetchTracked(t.Context(), prior, false, nil, discardLog()); err == nil {
		t.Fatal("want the failed crawl to abort acquisition")
	}
	if after := prior["o/n#1"]; !after.LastQueried.Equal(before.LastQueried) || after.Carried {
		t.Errorf("stored record mutated by an aborted crawl: %+v", after)
	}
}

package github

import (
	"strings"
	"testing"
	"time"

	gh "github.com/google/go-github/v66/github"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

func TestCountUnresolvedExcludesResolvedAndOutdated(t *testing.T) {
	threads := []reviewThread{
		{Resolved: false, Outdated: false}, // counts
		{Resolved: true, Outdated: false},  // resolved
		{Resolved: false, Outdated: true},  // outdated: line already rewritten
		{Resolved: true, Outdated: true},   // both
		{Resolved: false, Outdated: false}, // counts
	}
	if got := countUnresolved(threads, ""); got != 2 {
		t.Errorf("countUnresolved = %d, want 2", got)
	}
}

func TestCountUnresolvedEmpty(t *testing.T) {
	if got := countUnresolved(nil, ""); got != 0 {
		t.Errorf("countUnresolved(nil) = %d, want 0", got)
	}
}

func TestSummarizeReviewThreadsNilWhenNothingOutstanding(t *testing.T) {
	if ev := summarizeReviewThreads(nil, ""); ev != nil {
		t.Errorf("expected nil event for no threads, got %+v", ev)
	}
	resolved := []reviewThread{{Resolved: true}, {Resolved: false, Outdated: true}}
	if ev := summarizeReviewThreads(resolved, ""); ev != nil {
		t.Errorf("expected nil event when all threads settled, got %+v", ev)
	}
}

func TestSummarizeReviewThreadsCountsAndAttributes(t *testing.T) {
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	threads := []reviewThread{
		{Author: "Aryex", Created: base},
		{Author: "Aryex", Created: base.Add(time.Hour)},
		{Author: "yipin-chen", Created: base.Add(30 * time.Minute)},
		{Author: "ignored", Created: base.Add(9 * time.Hour), Resolved: true},
	}
	ev := summarizeReviewThreads(threads, "")
	if ev == nil {
		t.Fatal("expected an event")
	}
	if ev.Kind != model.EventReviewThreads {
		t.Errorf("kind = %q, want %q", ev.Kind, model.EventReviewThreads)
	}
	if !strings.Contains(ev.Text, "3 unresolved review threads") {
		t.Errorf("text should report the count, got %q", ev.Text)
	}
	// Authors are named with counts, sorted deterministically.
	if !strings.Contains(ev.Text, "Aryex (2), yipin-chen") {
		t.Errorf("text should name authors deterministically, got %q", ev.Text)
	}
	// Timestamp is the newest unresolved thread, so it sorts late in the trail.
	if !ev.Timestamp.Equal(base.Add(time.Hour)) {
		t.Errorf("timestamp = %v, want newest unresolved %v", ev.Timestamp, base.Add(time.Hour))
	}
	if ev.Author != "github-review" {
		t.Errorf("author = %q, want github-review", ev.Author)
	}
}

func TestSummarizeReviewThreadsSingularWording(t *testing.T) {
	ev := summarizeReviewThreads([]reviewThread{{Author: "a", Created: time.Now()}}, "")
	if ev == nil {
		t.Fatal("expected an event")
	}
	if !strings.Contains(ev.Text, "1 unresolved review thread outstanding") {
		t.Errorf("expected singular wording, got %q", ev.Text)
	}
}

func TestSummarizeReviewDecision(t *testing.T) {
	at := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		decision string
		want     string
	}{
		{"APPROVED", "approved"},
		{"CHANGES_REQUESTED", "changes requested"},
		{"REVIEW_REQUIRED", "review still required"},
	} {
		ev := summarizeReviewDecision(tc.decision, at, false)
		if ev == nil {
			t.Fatalf("%s: expected an event", tc.decision)
		}
		if !strings.Contains(ev.Text, tc.want) {
			t.Errorf("%s: text = %q, want it to mention %q", tc.decision, ev.Text, tc.want)
		}
		if ev.Kind != model.EventReviewDecision {
			t.Errorf("%s: kind = %q", tc.decision, ev.Kind)
		}
	}
}

func TestSummarizeReviewDecisionNilWhenAbsent(t *testing.T) {
	// GitHub reports an empty decision when no review has happened yet.
	if ev := summarizeReviewDecision("", time.Now(), false); ev != nil {
		t.Errorf("expected nil for empty decision, got %+v", ev)
	}
	if ev := summarizeReviewDecision("SOMETHING_NEW", time.Now(), false); ev != nil {
		t.Errorf("expected nil for unknown decision, got %+v", ev)
	}
}

func TestStandingChangesRequested(t *testing.T) {
	rv := func(login, state string) *gh.PullRequestReview {
		return &gh.PullRequestReview{User: &gh.User{Login: gh.String(login)}, State: gh.String(state)}
	}
	cases := []struct {
		name    string
		reviews []*gh.PullRequestReview
		want    bool
	}{
		{"standing", []*gh.PullRequestReview{rv("a", "CHANGES_REQUESTED")}, true},
		{"later comment does not lift it", []*gh.PullRequestReview{rv("a", "CHANGES_REQUESTED"), rv("a", "COMMENTED")}, true},
		{"later approval lifts it", []*gh.PullRequestReview{rv("a", "CHANGES_REQUESTED"), rv("a", "APPROVED")}, false},
		{"dismissed lifts it", []*gh.PullRequestReview{rv("a", "CHANGES_REQUESTED"), rv("a", "DISMISSED")}, false},
		{"any reviewer", []*gh.PullRequestReview{rv("a", "APPROVED"), rv("b", "CHANGES_REQUESTED")}, true},
		{"author's own is ignored", []*gh.PullRequestReview{rv("me", "CHANGES_REQUESTED")}, false},
	}
	for _, tc := range cases {
		if got, _ := standingChangesRequested(tc.reviews, "me", nil); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestReRequestedReviewerNoLongerStands pins TDD 4.9b at the GitHub boundary:
// a reviewer asked to review again since requesting changes no longer holds
// the PR on the author, while one not asked again still does.
func TestReRequestedReviewerNoLongerStands(t *testing.T) {
	rv := func(login, state string) *gh.PullRequestReview {
		return &gh.PullRequestReview{User: &gh.User{Login: gh.String(login)}, State: gh.String(state)}
	}
	cases := []struct {
		name                  string
		reviews               []*gh.PullRequestReview
		requested             []string
		standing, reRequested bool
	}{
		{"re-requested", []*gh.PullRequestReview{rv("a", "CHANGES_REQUESTED")}, []string{"A"}, false, true},
		{"one of two re-requested", []*gh.PullRequestReview{rv("a", "CHANGES_REQUESTED"), rv("b", "CHANGES_REQUESTED")}, []string{"a"}, true, true},
		{"someone else requested", []*gh.PullRequestReview{rv("a", "CHANGES_REQUESTED")}, []string{"c"}, true, false},
		{"approver re-requested", []*gh.PullRequestReview{rv("a", "APPROVED")}, []string{"a"}, false, false},
	}
	for _, tc := range cases {
		standing, reRequested := standingChangesRequested(tc.reviews, "me", tc.requested)
		if standing != tc.standing || reRequested != tc.reRequested {
			t.Errorf("%s: got standing=%v reRequested=%v, want %v %v", tc.name, standing, reRequested, tc.standing, tc.reRequested)
		}
	}
}

func TestAnsweredThreadIsNotTheAuthorsMove(t *testing.T) {
	threads := []reviewThread{
		{Author: "rev", LastAuthor: "me"},  // author replied last: reviewer's move
		{Author: "rev", LastAuthor: "rev"}, // reviewer spoke last: author's move
		{Author: "rev", LastAuthor: "ME", Resolved: true},
	}
	if got := countUnresolved(threads, "me"); got != 1 {
		t.Errorf("countUnresolved = %d, want 1", got)
	}
	if got := countAnswered(threads, "me"); got != 1 {
		t.Errorf("countAnswered = %d, want 1", got)
	}
	ev := summarizeReviewThreads(threads[:1], "me")
	if ev == nil || !strings.Contains(ev.Text, "replied to") || strings.Contains(ev.Text, "not yet resolved") {
		t.Errorf("answered-only summary wrong: %+v", ev)
	}
}

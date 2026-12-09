package classify

import (
	"context"
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

const neverAsked = `{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"provider should never be asked","emoji":"❌"}`

func carriedPR(lastActivity time.Time) model.PR {
	return model.PR{
		Repo: "o/n", Number: 7, Role: model.RoleSubmitter, GitHubState: model.GitHubStateOpen,
		Bucket: model.BucketOpen, Action: model.ActionAwaitingReview, Priority: model.PriorityElevated,
		Companion: "stored note", Emoji: "⏳", InputFingerprint: "fp", Provider: model.ProviderSourceFallback,
		CIFailing: true, LastActivity: lastActivity, Carried: true,
	}
}

// TDD 1.9: a carried PR keeps its stored verdict with no provider call.
func TestCarriedPRKeepsStoredVerdict(t *testing.T) {
	now := time.Now()
	pr := carriedPR(now.Add(-24 * time.Hour))
	c, cp := unchangedOpenClassifierWithPrior(neverAsked, now, map[string]model.PR{pr.Key(): pr})
	got := c.classifyOne(context.Background(), pr)
	if cp.calls != 0 {
		t.Errorf("provider called %d times for a carried PR, want 0", cp.calls)
	}
	if got.Bucket != pr.Bucket || got.Action != pr.Action || got.Companion != pr.Companion ||
		got.Priority != pr.Priority || got.InputFingerprint != pr.InputFingerprint || got.Provider != pr.Provider || !got.CIFailing {
		t.Errorf("carried verdict changed: %+v", got)
	}
	if got.StatusChanged {
		t.Errorf("an unchanged carried PR must not notify")
	}
}

// TDD 1.14: a carried open PR past the stale threshold goes stale without a crawl.
func TestCarriedPRGoesStaleByAge(t *testing.T) {
	now := time.Now()
	c, cp := unchangedOpenClassifierWithPrior(neverAsked, now, nil)
	pr := carriedPR(now.Add(-c.cfg.StaleAgeThreshold - time.Hour))
	got := c.classifyOne(context.Background(), pr)
	if cp.calls != 0 {
		t.Errorf("provider called %d times, want 0", cp.calls)
	}
	if got.Bucket != model.BucketStale || got.Action != "" || got.CIFailing {
		t.Errorf("want stale with no action and no CI flag, got %+v", got)
	}
	if got.Companion != "" || got.Emoji != "" {
		t.Errorf("a stored note must not outlive the live disposition it described (TDD 4.13b), got %q %q", got.Companion, got.Emoji)
	}
}

// TDD 4.13b: a cached note is not carried past a deterministic override that
// moved the action it was written under; the PR is re-judged instead.
func TestCachedNoteReJudgedWhenOverrideMovesAction(t *testing.T) {
	now := time.Now()
	events := []model.Event{{Timestamp: now.Add(-time.Hour), Kind: model.EventComment, Text: "lgtm"}}
	prior := priorUnchangedPR(events, false, 0, nil, false)
	prior.Role = model.RoleReviewer // cached awaiting_review with no live request is demoted (TDD 4.8a)
	fresh := freshUnchangedPR(events, false, 0, nil, false)
	fresh.Role = model.RoleReviewer
	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"author_active","priority":"neutral","companion":"fresh note here now","emoji":"🔧"}`,
		now, map[string]model.PR{prior.Key(): prior})
	got := c.classifyOne(context.Background(), fresh)
	if cp.calls != 1 {
		t.Errorf("provider called %d times, want 1 re-judge", cp.calls)
	}
	if got.Companion != "fresh note here now" {
		t.Errorf("stale cached note carried: %q", got.Companion)
	}
}

// TDD 1.14 for issues.
func TestCarriedIssueGoesStaleByAge(t *testing.T) {
	c, cp := issueClassifierWithPrior(neverAsked, nil)
	iss := model.Issue{Repo: "o/n", Number: 9, Role: model.IssueRoleAuthor, Bucket: model.IssueBucketOpen,
		Action: model.IssueActionAwaitingOthers, Companion: "stored note", Carried: true,
		LastActivity: issueRefNow.Add(-c.cfg.IssueStaleAgeThreshold - time.Hour)}
	got := c.classifyIssue(context.Background(), iss)
	if cp.calls != 0 {
		t.Errorf("provider called %d times, want 0", cp.calls)
	}
	if got.Bucket != model.IssueBucketStale || got.Companion != "stored note" {
		t.Errorf("want stale keeping its note, got %+v", got)
	}

	iss.LastActivity = issueRefNow.Add(-time.Hour)
	if got := c.classifyIssue(context.Background(), iss); got.Bucket != model.IssueBucketOpen || got.Action != iss.Action {
		t.Errorf("a recent carried issue must keep its verdict, got %+v", got)
	}
}

package classify

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/config"
	"github.com/Jonathan-Improving/githubslashboard/model"
	"github.com/Jonathan-Improving/githubslashboard/provider"
)

// fixedProvider always returns the same raw output.
type fixedProvider struct{ out string }

func (f fixedProvider) Name() string { return "fixed" }
func (f fixedProvider) Invoke(ctx context.Context, req provider.Request, correction string) (string, error) {
	return f.out, nil
}
func (f fixedProvider) Summarize(ctx context.Context, prompt string) (string, error) {
	return f.out, nil
}

func testClassifier(out string, now time.Time) *Classifier {
	cfg := config.Default()
	cfg.GitHubToken = "tok"
	cfg.ClassifyWorkers = 2
	// Tests that exercise per-row inference on floor PRs need the full path.
	cfg.SkipFloorNotes = false
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// nil prior: every existing test's PR is first-seen, so it must always
	// reach the provider (TDD 4.14) regardless of the new skip behavior.
	return New(fixedProvider{out: out}, nil, cfg, log, func() time.Time { return now }, nil, nil, "")
}

// countingProvider records how many times it was invoked.
type countingProvider struct {
	out   string
	calls int
}

func (c *countingProvider) Name() string { return "counting" }
func (c *countingProvider) Invoke(ctx context.Context, req provider.Request, correction string) (string, error) {
	c.calls++
	return c.out, nil
}
func (c *countingProvider) Summarize(ctx context.Context, prompt string) (string, error) {
	c.calls++
	return c.out, nil
}

func TestMergedFloorImmutable(t *testing.T) {
	// Provider tries to say "open"; the merged floor must win (TDD 4.1).
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"note about the thing","emoji":"✅"}`, time.Now())
	pr := model.PR{Repo: "o/n", Number: 1, GitHubState: model.GitHubStateMerged, Role: model.RoleSubmitter}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketMerged {
		t.Errorf("merged floor violated: got %q (TDD 4.1)", got.Bucket)
	}
	if got.Action != "" {
		t.Errorf("merged PR should carry no action, got %q", got.Action)
	}
}

func TestClosedFloorImmutableWithReason(t *testing.T) {
	// Provider proposes open bucket + a close_reason; floor keeps it closed and
	// only the reason is honored (TDD 4.2, 4.3).
	c := testClassifier(`{"bucket":"closed","close_reason":"superseded","priority":"neutral","companion":"replaced by newer PR","emoji":"✅"}`, time.Now())
	pr := model.PR{Repo: "o/n", Number: 2, GitHubState: model.GitHubStateClosed, Role: model.RoleSubmitter}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketClosed {
		t.Errorf("closed floor violated: got %q (TDD 4.2)", got.Bucket)
	}
	if got.CloseReason != model.CloseReasonSuperseded {
		t.Errorf("close_reason = %q, want superseded (TDD 4.3)", got.CloseReason)
	}
}

func TestOperatorStaleOverride(t *testing.T) {
	// Provider says open+merge_ready; operator override forces stale (TDD 5.1).
	c := testClassifier(`{"bucket":"open","action":"merge_ready","priority":"elevated","companion":"ready to go now","emoji":"✅"}`, time.Now())
	pr := model.PR{Repo: "o/n", Number: 3, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter, OperatorStale: true}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketStale {
		t.Errorf("operator override ignored: got %q (TDD 5.1)", got.Bucket)
	}
}

func TestAgeThresholdStale(t *testing.T) {
	now := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting on a reviewer","emoji":"✅"}`, now)
	// Last activity is well beyond the default 60-day threshold.
	pr := model.PR{Repo: "o/n", Number: 4, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: now.Add(-200 * 24 * time.Hour), LastActivity: now.Add(-200 * 24 * time.Hour)}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketStale {
		t.Errorf("age threshold not applied: got %q (TDD 5.2)", got.Bucket)
	}
}

// TestAgeThresholdStaleWhenUnverified covers the deterministic age-threshold
// stale fact on the UNVERIFIED path (TDD 5.2): age is a hard fact independent
// of whether the provider produced a usable verdict, so a PR past the threshold
// is Stale even when classification fell back to unverified. Regression for the
// empty-Stale-bucket defect — the unverified branch returned before applying
// stale-by-age, so a down provider emptied the Stale bucket entirely
// (ANTI-PATTERNS #6: a deterministic fact whose correctness depends on the
// rule combination a fixture did not reproduce).
func TestAgeThresholdStaleWhenUnverified(t *testing.T) {
	now := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	// Invalid JSON forces the unverified fallback on every attempt.
	c := testClassifier("not a verdict", now)
	old := now.Add(-200 * 24 * time.Hour)
	pr := model.PR{Repo: "o/n", Number: 41, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: old, LastActivity: old,
		Events: []model.Event{{Timestamp: old, Kind: model.EventComment, Text: "hi"}}}
	got := c.classifyOne(context.Background(), pr)
	if !got.Unverified {
		t.Fatalf("expected the provider to fall through to unverified; got verified")
	}
	if got.Bucket != model.BucketStale {
		t.Errorf("age-stale not applied on the unverified path: got %q (TDD 5.2)", got.Bucket)
	}
	if got.Action != "" {
		t.Errorf("a stale PR carries no action, got %q", got.Action)
	}
}

// TestUnverifiedLiveRequestNotStaled guards the precedence: a reviewer PR with a
// live pending review request is GitHub actively asking us to act, so it is not
// staled by age even on the unverified path (mirrors the verified path's
// !reviewerAwaiting guard on the age override).
func TestUnverifiedLiveRequestNotStaled(t *testing.T) {
	now := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	c := testClassifier("not a verdict", now)
	old := now.Add(-200 * 24 * time.Hour)
	pr := model.PR{Repo: "o/n", Number: 42, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: old, LastActivity: old, ReviewRequested: true,
		Events: []model.Event{{Timestamp: old, Kind: model.EventComment, Text: "hi"}}}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket == model.BucketStale {
		t.Errorf("a live review request must not be staled by age, even unverified (TDD 5.2 vs reviewerAwaiting)")
	}
	if got.Action != model.ActionAwaitingReview {
		t.Errorf("live request should keep action awaiting_review, got %q", got.Action)
	}
}

func TestInferredStale(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"stale","priority":"neutral","companion":"tombstone left open intentionally","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 5, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketStale {
		t.Errorf("inferred stale not honored: got %q (TDD 5.3)", got.Bucket)
	}
}

func TestOpenDisposition(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"blocked_external","priority":"elevated","companion":"blocked on upstream PR","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 6, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketOpen || got.Action != model.ActionBlockedExternal {
		t.Errorf("open disposition wrong: %q/%q (TDD 4.4)", got.Bucket, got.Action)
	}
	if got.Priority != model.PriorityElevated {
		t.Errorf("priority = %q, want elevated (TDD 4.6)", got.Priority)
	}
}

func TestUnverifiedFallback(t *testing.T) {
	now := time.Now()
	c := testClassifier("garbage not json", now)
	pr := model.PR{Repo: "o/n", Number: 7, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now}
	got := c.classifyOne(context.Background(), pr)
	if !got.Unverified {
		t.Errorf("bad provider output should mark row unverified (TDD 6.4)")
	}
}

func TestSkipFloorNotesAvoidsProviderForFloors(t *testing.T) {
	now := time.Now()
	cfg := config.Default()
	cfg.GitHubToken = "tok"
	cfg.ClassifyWorkers = 2
	cfg.SkipFloorNotes = true // fast path
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cp := &countingProvider{out: `{"bucket":"merged","priority":"neutral","companion":"three word note","emoji":"✅"}`}
	c := New(cp, nil, cfg, log, func() time.Time { return now }, nil, nil, "")

	prs := []model.PR{
		{Repo: "o/n", Number: 1, GitHubState: model.GitHubStateMerged, Role: model.RoleSubmitter},
		{Repo: "o/n", Number: 2, GitHubState: model.GitHubStateClosed, Role: model.RoleSubmitter},
	}
	out := c.ClassifyAll(context.Background(), prs)

	if cp.calls != 0 {
		t.Errorf("provider called %d times for floor PRs, want 0 when SkipFloorNotes", cp.calls)
	}
	if out[0].Bucket != model.BucketMerged {
		t.Errorf("merged floor lost: %q", out[0].Bucket)
	}
	if out[1].Bucket != model.BucketClosed || !out[1].CloseReason.Valid() {
		t.Errorf("closed floor/sub-reason wrong: %q/%q", out[1].Bucket, out[1].CloseReason)
	}
	if out[0].Unverified || out[1].Unverified {
		t.Error("floor rows must not be marked unverified when skipped")
	}
}

func TestSkipFloorNotesStillClassifiesOpen(t *testing.T) {
	now := time.Now()
	cfg := config.Default()
	cfg.GitHubToken = "tok"
	cfg.ClassifyWorkers = 2
	cfg.SkipFloorNotes = true
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cp := &countingProvider{out: `{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting on a reviewer","emoji":"✅"}`}
	c := New(cp, nil, cfg, log, func() time.Time { return now }, nil, nil, "")

	// A submitter PR: an open PR still needs the model even under skip-floor-notes.
	// (Submitter, not reviewer, because a reviewer PR's inferred awaiting_review
	// without a live pending request is now deterministically demoted — TDD 4.8a
	// — which is a separate concern from this test's point about the fast path.)
	pr := model.PR{Repo: "o/n", Number: 1, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter, Created: now, LastActivity: now}
	got := c.classifyOne(context.Background(), pr)
	if cp.calls != 1 {
		t.Errorf("provider called %d times for an open PR, want 1 (open still needs the model)", cp.calls)
	}
	if got.Bucket != model.BucketOpen || got.Action != model.ActionAwaitingReview {
		t.Errorf("open PR misclassified under fast path: %q/%q", got.Bucket, got.Action)
	}
}

// falseBool / trueBool are pointer helpers for the mergeable flag.
func falseBool() *bool { b := false; return &b }
func trueBool() *bool  { b := true; return &b }

func TestReviewFeedbackSubmitterOverride(t *testing.T) {
	// The valkey-glide-ruby#295 case: one reviewer approved while another left
	// line comments that are still open, so the model inferred "conditionally
	// approved / awaiting_review" — which reads as the ball being in someone
	// else's court. Unresolved threads are a hard GitHub fact and must override.
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"conditionally approved, awaiting final blessing","emoji":"⏳"}`, now)
	pr := model.PR{Repo: "o/n", Number: 295, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, UnresolvedThreads: 10}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketOpen {
		t.Errorf("PR should stay open, got %q", got.Bucket)
	}
	if got.Action != model.ActionReviewFeedback {
		t.Errorf("action = %q, want review_feedback (deterministic override)", got.Action)
	}
	// The model's nuance is preserved: only the action is overridden.
	if got.Companion == "" || got.Emoji == "" {
		t.Errorf("override must not clobber the inferred note/emoji: companion=%q emoji=%q", got.Companion, got.Emoji)
	}
}

func TestReviewFeedbackReviewerUnaffected(t *testing.T) {
	// Unresolved comments on a PR the operator only reviews are the other
	// author's to answer; the inferred action must stand.
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"author_active","priority":"neutral","companion":"author is iterating","emoji":"🔧"}`, now)
	pr := model.PR{Repo: "o/n", Number: 296, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: now, LastActivity: now, UnresolvedThreads: 5}
	got := c.classifyOne(context.Background(), pr)
	if got.Action == model.ActionReviewFeedback {
		t.Errorf("reviewer PR must not be marked review_feedback")
	}
}

func TestReviewFeedbackNotAppliedWhenAllResolved(t *testing.T) {
	// Zero unresolved threads: inference stands untouched.
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"merge_ready","priority":"neutral","companion":"approved and ready","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 297, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, UnresolvedThreads: 0}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionMergeReady {
		t.Errorf("action = %q, want the inferred merge_ready to stand", got.Action)
	}
}

func TestConflictWinsOverReviewFeedback(t *testing.T) {
	// A merge conflict is the harder blocker: it must be resolved before merge
	// is even possible, so it wins when both hold.
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting","emoji":"⏳"}`, now)
	pr := model.PR{Repo: "o/n", Number: 298, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, UnresolvedThreads: 3, Mergeable: falseBool()}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionConflicted {
		t.Errorf("action = %q, want conflicted to win over review_feedback", got.Action)
	}
}

func TestReviewFeedbackAppliedOnUnverifiedPath(t *testing.T) {
	// Hard facts must surface even when the model verdict could not be trusted.
	now := time.Now()
	c := testClassifier(`not json at all`, now)
	pr := model.PR{Repo: "o/n", Number: 299, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, UnresolvedThreads: 2}
	got := c.classifyOne(context.Background(), pr)
	if !got.Unverified {
		t.Fatalf("expected the row to be unverified")
	}
	if got.Action != model.ActionReviewFeedback {
		t.Errorf("action = %q, want review_feedback on the unverified path", got.Action)
	}
}

func TestConflictedSubmitterOverride(t *testing.T) {
	// Provider infers a perfectly open PR (merge_ready), but GitHub reports it
	// conflicts with base; the deterministic conflicted action must override the
	// inferred one for a submitter PR.
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"merge_ready","priority":"neutral","companion":"approved and ready","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 10, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: falseBool()}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketOpen {
		t.Errorf("conflicted PR should stay open, got %q", got.Bucket)
	}
	if got.Action != model.ActionConflicted {
		t.Errorf("action = %q, want conflicted (deterministic override)", got.Action)
	}
}

func TestConflictedReviewerUnaffected(t *testing.T) {
	// A conflicted PR the operator only reviews is not the operator's action;
	// the inferred action must stand.
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting on a reviewer","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 11, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: now, LastActivity: now, Mergeable: falseBool()}
	got := c.classifyOne(context.Background(), pr)
	if got.Action == model.ActionConflicted {
		t.Errorf("reviewer PR must not be marked conflicted")
	}
}

func TestConflictedDoesNotOverrideStale(t *testing.T) {
	// A stale PR's conflict is moot; stale wins.
	now := time.Now()
	c := testClassifier(`{"bucket":"stale","priority":"neutral","companion":"tombstone left open intentionally","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 12, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: falseBool()}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketStale {
		t.Errorf("stale should win over conflicted, got bucket %q", got.Bucket)
	}
	if got.Action == model.ActionConflicted {
		t.Errorf("stale PR should carry no action, got conflicted")
	}
}

func TestMergeableTrueKeepsInferredAction(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"merge_ready","priority":"neutral","companion":"approved and ready","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 13, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: trueBool()}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionMergeReady {
		t.Errorf("mergeable PR should keep inferred action, got %q", got.Action)
	}
}

func TestConflictedSurfacesWhenUnverified(t *testing.T) {
	// The model fails to produce a verifiable verdict, but GitHub reports a
	// conflict: the row is unverified yet still shows conflicted rather than the
	// meaningless awaiting_review raw-flag fallback.
	now := time.Now()
	c := testClassifier("garbage not json", now)
	pr := model.PR{Repo: "o/n", Number: 14, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: falseBool()}
	got := c.classifyOne(context.Background(), pr)
	if !got.Unverified {
		t.Errorf("expected unverified row (TDD 6.4)")
	}
	if got.Action != model.ActionConflicted {
		t.Errorf("action = %q, want conflicted even when unverified", got.Action)
	}
}

// TestMergeBlockedSubmitterOverride covers TDD 4.7a: GitHub's own
// mergeable_state "blocked" overrides a model-inferred merge_ready — the
// concrete defect (a green ✅ row on a PR GitHub itself reports as blocked)
// that motivated this rubric.
func TestMergeBlockedSubmitterOverride(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"merge_ready","priority":"neutral","companion":"approved and CI passing","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 20, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: trueBool(), MergeableState: "blocked"}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketOpen {
		t.Errorf("merge-blocked PR should stay open, got %q", got.Bucket)
	}
	if got.Action != model.ActionMergeBlocked {
		t.Errorf("action = %q, want merge_blocked (deterministic override)", got.Action)
	}
}

func TestMergeBlockedReviewerUnaffected(t *testing.T) {
	// A merge-blocked PR the operator only reviews is not the operator's to
	// clear; the inferred action must stand.
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting on a reviewer","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 21, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: now, LastActivity: now, Mergeable: trueBool(), MergeableState: "blocked"}
	got := c.classifyOne(context.Background(), pr)
	if got.Action == model.ActionMergeBlocked {
		t.Errorf("reviewer PR must not be marked merge_blocked")
	}
}

func TestMergeBlockedDoesNotOverrideStale(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"stale","priority":"neutral","companion":"tombstone left open intentionally","emoji":"✅"}`, now)
	pr := model.PR{Repo: "o/n", Number: 22, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: trueBool(), MergeableState: "blocked"}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketStale {
		t.Errorf("stale should win over merge_blocked, got bucket %q", got.Bucket)
	}
	if got.Action == model.ActionMergeBlocked {
		t.Errorf("stale PR should carry no action, got merge_blocked")
	}
}

func TestMergeBlockedSurfacesWhenUnverified(t *testing.T) {
	now := time.Now()
	c := testClassifier("garbage not json", now)
	pr := model.PR{Repo: "o/n", Number: 23, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: trueBool(), MergeableState: "blocked"}
	got := c.classifyOne(context.Background(), pr)
	if !got.Unverified {
		t.Errorf("expected unverified row (TDD 6.4)")
	}
	if got.Action != model.ActionMergeBlocked {
		t.Errorf("action = %q, want merge_blocked even when unverified", got.Action)
	}
}

func TestReviewFeedbackWinsOverMergeBlocked(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting","emoji":"⏳"}`, now)
	pr := model.PR{Repo: "o/n", Number: 24, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, UnresolvedThreads: 3, Mergeable: trueBool(), MergeableState: "blocked"}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionReviewFeedback {
		t.Errorf("action = %q, want review_feedback to win over merge_blocked (TDD 4.7a)", got.Action)
	}
}

func TestConflictedWinsOverMergeBlocked(t *testing.T) {
	// dirty and blocked are mutually exclusive states GitHub actually reports,
	// but if a PR were somehow both, conflicted must win as the harder blocker
	// (TDD 4.7a).
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting","emoji":"⏳"}`, now)
	pr := model.PR{Repo: "o/n", Number: 25, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: falseBool(), MergeableState: "blocked"}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionConflicted {
		t.Errorf("action = %q, want conflicted to win over merge_blocked", got.Action)
	}
}

func TestCarriedTerminalPreservesCachedNotesNoProviderCall(t *testing.T) {
	// A carried terminal record has its bucket set, a cached companion/emoji,
	// and NO event trail. classify must keep the cached verdict and must not
	// call the provider (nothing to judge). SkipFloorNotes is false (full path)
	// to prove the no-events guard — not the fast-path skip — is what protects it.
	now := time.Now()
	cfg := config.Default()
	cfg.GitHubToken = "tok"
	cfg.ClassifyWorkers = 2
	cfg.SkipFloorNotes = false
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cp := &countingProvider{out: `{"bucket":"merged","priority":"neutral","companion":"three word note","emoji":"✅"}`}
	c := New(cp, nil, cfg, log, func() time.Time { return now }, nil, nil, "")

	merged := model.PR{Repo: "o/n", Number: 1, GitHubState: model.GitHubStateMerged, Role: model.RoleSubmitter,
		Bucket: model.BucketMerged, Priority: model.PriorityElevated, Companion: "shipped in v2", Emoji: "🚀"}
	closed := model.PR{Repo: "o/n", Number: 2, GitHubState: model.GitHubStateClosed, Role: model.RoleSubmitter,
		Bucket: model.BucketClosed, CloseReason: model.CloseReasonSuperseded, Priority: model.PriorityNeutral,
		Companion: "replaced by #3", Emoji: "♻️"}

	out := c.ClassifyAll(context.Background(), []model.PR{merged, closed})

	if cp.calls != 0 {
		t.Errorf("provider called %d times for carried terminal PRs with no events, want 0", cp.calls)
	}
	if out[0].Companion != "shipped in v2" || out[0].Emoji != "🚀" || out[0].Priority != model.PriorityElevated {
		t.Errorf("carried merged verdict not preserved: %+v", out[0])
	}
	if out[1].Companion != "replaced by #3" || out[1].Emoji != "♻️" || out[1].CloseReason != model.CloseReasonSuperseded {
		t.Errorf("carried closed verdict not preserved: %+v", out[1])
	}
}

func TestReviewRequestedOverridesInferredAction(t *testing.T) {
	// The model reads the trail as changes_requested (we already reviewed), but
	// GitHub has a live pending review request on us: the deterministic override
	// marks it awaiting our review so it lands in "Awaiting Our Action".
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"reviewer requested rework","emoji":"🔄"}`, now)
	pr := model.PR{Repo: "o/n", Number: 76, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: now, LastActivity: now, ReviewRequested: true}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionAwaitingReview {
		t.Errorf("action = %q, want awaiting_review (pending review request is authoritative)", got.Action)
	}
}

func TestReviewRequestedNotStaleDespiteAge(t *testing.T) {
	// A pending review request keeps the PR actionable even past the stale age.
	now := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting on a reviewer","emoji":"⏳"}`, now)
	pr := model.PR{Repo: "o/n", Number: 77, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: now.Add(-200 * 24 * time.Hour), LastActivity: now.Add(-200 * 24 * time.Hour), ReviewRequested: true}
	got := c.classifyOne(context.Background(), pr)
	if got.Bucket != model.BucketOpen || got.Action != model.ActionAwaitingReview {
		t.Errorf("a pending review request should stay open/awaiting despite age, got %q/%q", got.Bucket, got.Action)
	}
}

func TestReviewRequestedSurfacesWhenUnverified(t *testing.T) {
	now := time.Now()
	c := testClassifier("garbage not json", now)
	pr := model.PR{Repo: "o/n", Number: 78, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: now, LastActivity: now, ReviewRequested: true}
	got := c.classifyOne(context.Background(), pr)
	if !got.Unverified {
		t.Errorf("expected unverified row")
	}
	if got.Action != model.ActionAwaitingReview {
		t.Errorf("action = %q, want awaiting_review even when unverified", got.Action)
	}
}

func TestNoReviewRequestKeepsInferredReviewerAction(t *testing.T) {
	// A reviewer PR without a pending request keeps the model's action (ball on
	// the author), so it is not force-placed in Awaiting Our Action.
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"we requested changes","emoji":"🔄"}`, now)
	pr := model.PR{Repo: "o/n", Number: 79, GitHubState: model.GitHubStateOpen, Role: model.RoleReviewer,
		Created: now, LastActivity: now, ReviewRequested: false}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionChangesRequested {
		t.Errorf("action = %q, want changes_requested preserved when no pending request", got.Action)
	}
}

func TestClassifyAllPreservesOrder(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting on a reviewer","emoji":"✅"}`, now)
	in := []model.PR{
		{Repo: "o/n", Number: 1, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter, Created: now, LastActivity: now},
		{Repo: "o/n", Number: 2, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter, Created: now, LastActivity: now},
		{Repo: "o/n", Number: 3, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter, Created: now, LastActivity: now},
	}
	out := c.ClassifyAll(context.Background(), in)
	for i := range in {
		if out[i].Number != in[i].Number {
			t.Errorf("order not preserved at %d: got %d", i, out[i].Number)
		}
	}
}

// unchangedOpenClassifierWithPrior builds a Classifier with the given prior
// store map, backed by a countingProvider so tests can assert whether the
// provider was actually invoked (TDD 4.13, 4.14).
func unchangedOpenClassifierWithPrior(out string, now time.Time, prior map[string]model.PR) (*Classifier, *countingProvider) {
	cfg := config.Default()
	cfg.GitHubToken = "tok"
	cfg.ClassifyWorkers = 2
	cfg.SkipFloorNotes = false
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cp := &countingProvider{out: out}
	return New(cp, nil, cfg, log, func() time.Time { return now }, prior, nil, ""), cp
}

// freshUnchangedPR and priorUnchangedPR build a matching first-run/second-run
// pair: the fresh PR carries the same deterministic inputs the prior record's
// InputFingerprint was computed from, and the prior record carries a settled,
// verified verdict a second run should be able to reuse untouched.
func priorUnchangedPR(events []model.Event, ciFailing bool, unresolved int, mergeable *bool, reviewRequested bool) model.PR {
	base := model.PR{
		Repo: "o/n", Number: 50, Role: model.RoleSubmitter,
		Events: events, CIFailing: ciFailing, UnresolvedThreads: unresolved,
		Mergeable: mergeable, ReviewRequested: reviewRequested,
	}
	fp := fingerprint(base)
	return model.PR{
		Repo: "o/n", Number: 50, Role: model.RoleSubmitter,
		Bucket: model.BucketOpen, Action: model.ActionAwaitingReview,
		Priority: model.PriorityElevated, Companion: "cached note from last run", Emoji: "⏳",
		Unverified: false, InputFingerprint: fp,
	}
}

func freshUnchangedPR(events []model.Event, ciFailing bool, unresolved int, mergeable *bool, reviewRequested bool) model.PR {
	return model.PR{
		Repo: "o/n", Number: 50, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: time.Now(), LastActivity: time.Now(),
		Events: events, CIFailing: ciFailing, UnresolvedThreads: unresolved,
		Mergeable: mergeable, ReviewRequested: reviewRequested,
	}
}

func TestUnchangedOpenPRSkipsProvider(t *testing.T) {
	now := time.Now()
	events := []model.Event{{Timestamp: now.Add(-time.Hour), Kind: model.EventComment, Text: "lgtm"}}
	prior := priorUnchangedPR(events, false, 0, nil, false)
	fresh := freshUnchangedPR(events, false, 0, nil, false)

	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"provider should never be asked","emoji":"❌"}`,
		now, map[string]model.PR{prior.Key(): prior})

	got := c.classifyOne(context.Background(), fresh)

	if cp.calls != 0 {
		t.Errorf("provider called %d times for an unchanged PR, want 0 (TDD 4.13)", cp.calls)
	}
	if got.Action != model.ActionAwaitingReview || got.Companion != "cached note from last run" || got.Emoji != "⏳" {
		t.Errorf("cached verdict not carried forward verbatim: %+v", got)
	}
	if got.Priority != model.PriorityElevated {
		t.Errorf("priority = %q, want the cached elevated value preserved", got.Priority)
	}
	if got.InputFingerprint == "" {
		t.Errorf("fingerprint must be stamped on the carried-forward record too")
	}
}

func TestChangedLastEventStillInvokesProvider(t *testing.T) {
	now := time.Now()
	priorEvents := []model.Event{{Timestamp: now.Add(-2 * time.Hour), Kind: model.EventComment, Text: "lgtm"}}
	freshEvents := []model.Event{{Timestamp: now.Add(-time.Hour), Kind: model.EventComment, Text: "actually, one more thing"}}
	prior := priorUnchangedPR(priorEvents, false, 0, nil, false)
	fresh := freshUnchangedPR(freshEvents, false, 0, nil, false)

	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"new comment changes things","emoji":"🔄"}`,
		now, map[string]model.PR{prior.Key(): prior})

	got := c.classifyOne(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times for a PR with a new trail event, want 1 (TDD 4.14)", cp.calls)
	}
	if got.Action != model.ActionChangesRequested {
		t.Errorf("action = %q, want the freshly judged value, not the stale cache", got.Action)
	}
}

func TestChangedCIFailingStillInvokesProvider(t *testing.T) {
	now := time.Now()
	events := []model.Event{{Timestamp: now.Add(-time.Hour), Kind: model.EventComment, Text: "lgtm"}}
	prior := priorUnchangedPR(events, false, 0, nil, false)
	fresh := freshUnchangedPR(events, true, 0, nil, false) // CI flipped to failing

	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"ci just started failing","emoji":"🚧"}`,
		now, map[string]model.PR{prior.Key(): prior})

	got := c.classifyOne(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times when CIFailing changed, want 1 (TDD 4.14) — this is the exact csharp#514 scenario, where a check-run cycle completed without moving any other signal", cp.calls)
	}
	if !got.CIFailing {
		t.Errorf("fresh CIFailing=true must be preserved on the judged result")
	}
}

func TestChangedUnresolvedThreadsStillInvokesProvider(t *testing.T) {
	now := time.Now()
	events := []model.Event{{Timestamp: now.Add(-time.Hour), Kind: model.EventComment, Text: "lgtm"}}
	prior := priorUnchangedPR(events, false, 0, nil, false)
	fresh := freshUnchangedPR(events, false, 2, nil, false) // new unresolved threads appeared

	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"new line comments","emoji":"💬"}`,
		now, map[string]model.PR{prior.Key(): prior})

	got := c.classifyOne(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times when UnresolvedThreads changed, want 1 (TDD 4.14)", cp.calls)
	}
	// The deterministic review-feedback override still applies on top of the
	// freshly judged result, same as any other classify run.
	if got.Action != model.ActionReviewFeedback {
		t.Errorf("action = %q, want review_feedback override applied on the fresh judgment", got.Action)
	}
}

func TestChangedMergeableStillInvokesProvider(t *testing.T) {
	now := time.Now()
	events := []model.Event{{Timestamp: now.Add(-time.Hour), Kind: model.EventComment, Text: "lgtm"}}
	prior := priorUnchangedPR(events, false, 0, trueBool(), false)
	fresh := freshUnchangedPR(events, false, 0, falseBool(), false) // base branch moved, now conflicting

	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"now conflicts with base","emoji":"⚠️"}`,
		now, map[string]model.PR{prior.Key(): prior})

	got := c.classifyOne(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times when Mergeable changed, want 1 (TDD 4.14)", cp.calls)
	}
	if got.Action != model.ActionConflicted {
		t.Errorf("action = %q, want conflicted override applied on the fresh judgment", got.Action)
	}
}

func TestChangedReviewRequestedStillInvokesProvider(t *testing.T) {
	now := time.Now()
	events := []model.Event{{Timestamp: now.Add(-time.Hour), Kind: model.EventComment, Text: "lgtm"}}
	prior := priorUnchangedPR(events, false, 0, nil, false)
	fresh := freshUnchangedPR(events, false, 0, nil, true) // a fresh review request landed
	fresh.Role = model.RoleReviewer
	prior.Role = model.RoleReviewer

	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"we already reviewed this","emoji":"🔄"}`,
		now, map[string]model.PR{prior.Key(): prior})

	got := c.classifyOne(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times when ReviewRequested changed, want 1 (TDD 4.14)", cp.calls)
	}
	if got.Action != model.ActionAwaitingReview {
		t.Errorf("action = %q, want awaiting_review override applied on the fresh judgment", got.Action)
	}
}

func TestFirstSeenPRAlwaysInvokesProvider(t *testing.T) {
	now := time.Now()
	fresh := freshUnchangedPR([]model.Event{{Timestamp: now, Kind: model.EventComment, Text: "first comment"}}, false, 0, nil, false)

	// Empty prior map: no record for this PR at all.
	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"brand new PR","emoji":"✅"}`,
		now, map[string]model.PR{})

	got := c.classifyOne(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times for a first-seen PR, want 1 (TDD 4.14)", cp.calls)
	}
	if got.Companion != "brand new PR" {
		t.Errorf("expected the freshly judged companion, got %q", got.Companion)
	}
}

func TestPreviouslyUnverifiedPriorAlwaysInvokesProvider(t *testing.T) {
	now := time.Now()
	events := []model.Event{{Timestamp: now.Add(-time.Hour), Kind: model.EventComment, Text: "lgtm"}}
	prior := priorUnchangedPR(events, false, 0, nil, false)
	prior.Unverified = true // last run's judgment was degraded, never a real cache
	prior.InputFingerprint = ""
	fresh := freshUnchangedPR(events, false, 0, nil, false) // identical inputs otherwise

	c, cp := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"merge_ready","priority":"neutral","companion":"now judged for real","emoji":"✅"}`,
		now, map[string]model.PR{prior.Key(): prior})

	got := c.classifyOne(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times when the prior record was unverified, want 1 (TDD 4.14) — an unverified result must never be cached forward", cp.calls)
	}
	if got.Action != model.ActionMergeReady {
		t.Errorf("expected the freshly judged action, got %q", got.Action)
	}
}

// TestStatusChangedOnOpenToMergedTransition covers TDD 9.2's reversal: a PR that
// transitions from a prior stored bucket of Open to Merged this run sets
// StatusChanged, so the notification hook actually fires on a merge — the exact
// live defect this rubric was rewritten to fix (a merged PR silently never
// appearing in a single notification, traced to StatusChanged being hardcoded to
// "bucket == open").
func TestStatusChangedOnOpenToMergedTransition(t *testing.T) {
	prior := model.PR{Repo: "o/n", Number: 60, Role: model.RoleSubmitter, Bucket: model.BucketOpen}
	c, _ := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"merge_ready","priority":"neutral","companion":"nothing further to report","emoji":"✅"}`,
		time.Now(), map[string]model.PR{prior.Key(): prior})

	fresh := model.PR{Repo: "o/n", Number: 60, Role: model.RoleSubmitter, GitHubState: model.GitHubStateMerged}
	got := c.classifyOne(context.Background(), fresh)

	if got.Bucket != model.BucketMerged {
		t.Fatalf("expected merged floor, got %q", got.Bucket)
	}
	if !got.StatusChanged {
		t.Error("Open→Merged is a transition and must set StatusChanged so the notification hook fires (TDD 9.2)")
	}
}

// TestStatusChangedOnOpenToClosedTransition mirrors the merged case for a closed
// PR.
func TestStatusChangedOnOpenToClosedTransition(t *testing.T) {
	prior := model.PR{Repo: "o/n", Number: 61, Role: model.RoleSubmitter, Bucket: model.BucketOpen}
	c, _ := unchangedOpenClassifierWithPrior(
		`{"bucket":"closed","close_reason":"cancelled","priority":"neutral","companion":"nothing further to report","emoji":"🗑️"}`,
		time.Now(), map[string]model.PR{prior.Key(): prior})

	fresh := model.PR{Repo: "o/n", Number: 61, Role: model.RoleSubmitter, GitHubState: model.GitHubStateClosed}
	got := c.classifyOne(context.Background(), fresh)

	if got.Bucket != model.BucketClosed {
		t.Fatalf("expected closed floor, got %q", got.Bucket)
	}
	if !got.StatusChanged {
		t.Error("Open→Closed is a transition and must set StatusChanged (TDD 9.2)")
	}
}

// TestStatusChangedOnOpenToStaleTransition covers the reversal for stale: the
// operator explicitly asked for this — a PR that just went stale is worth
// knowing about, unlike the old open-only rule.
func TestStatusChangedOnOpenToStaleTransition(t *testing.T) {
	now := time.Now()
	prior := model.PR{Repo: "o/n", Number: 62, Role: model.RoleSubmitter, Bucket: model.BucketOpen}
	c, _ := unchangedOpenClassifierWithPrior(
		`{"bucket":"stale","priority":"neutral","companion":"nothing further to report","emoji":"👀"}`,
		now, map[string]model.PR{prior.Key(): prior})

	fresh := model.PR{
		Repo: "o/n", Number: 62, Role: model.RoleSubmitter, GitHubState: model.GitHubStateOpen,
		Created: now, LastActivity: now,
		Events: []model.Event{{Timestamp: now, Kind: model.EventComment, Text: "going quiet"}},
	}
	got := c.classifyOne(context.Background(), fresh)

	if got.Bucket != model.BucketStale {
		t.Fatalf("expected stale bucket, got %q", got.Bucket)
	}
	if !got.StatusChanged {
		t.Error("Open→Stale is a transition the operator asked to be notified about and must set StatusChanged (TDD 9.2)")
	}
}

// TestStatusChangedOnStaleToOpenTransition covers the operator's explicit
// "someone finally touched a dead PR" case: a PR whose prior bucket was Stale
// and is freshly judged back into Open must set StatusChanged.
func TestStatusChangedOnStaleToOpenTransition(t *testing.T) {
	now := time.Now()
	prior := model.PR{Repo: "o/n", Number: 63, Role: model.RoleSubmitter, Bucket: model.BucketStale}
	c, _ := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"nothing further to report","emoji":"⏳"}`,
		now, map[string]model.PR{prior.Key(): prior})

	fresh := model.PR{
		Repo: "o/n", Number: 63, Role: model.RoleSubmitter, GitHubState: model.GitHubStateOpen,
		Created: now, LastActivity: now,
		Events: []model.Event{{Timestamp: now, Kind: model.EventComment, Text: "reviving this"}},
	}
	got := c.classifyOne(context.Background(), fresh)

	if got.Bucket != model.BucketOpen {
		t.Fatalf("expected open bucket, got %q", got.Bucket)
	}
	if !got.StatusChanged {
		t.Error("Stale→Open is a transition the operator asked to be notified about and must set StatusChanged (TDD 9.2)")
	}
}

// TestStatusChangedFalseWhenBucketUnchanged covers the negative case: a PR that
// stays in the same bucket AND whose disposition is unchanged (the prior
// stored record reproduces this run's judged signature exactly) does not set
// StatusChanged — there is genuinely nothing to notify about.
func TestStatusChangedFalseWhenSignatureUnchanged(t *testing.T) {
	now := time.Now()
	// The prior record carries the exact disposition this run will judge, so
	// the signatures match and no change is reported.
	prior := model.PR{
		Repo: "o/n", Number: 64, Role: model.RoleSubmitter, Bucket: model.BucketOpen,
		Action: model.ActionChangesRequested, Priority: model.PriorityNeutral,
		Companion: "still open awaiting changes", Emoji: "🔄", LastActivity: now,
	}
	c, _ := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"still open awaiting changes","emoji":"🔄"}`,
		now, map[string]model.PR{prior.Key(): prior})

	fresh := model.PR{
		Repo: "o/n", Number: 64, Role: model.RoleSubmitter, GitHubState: model.GitHubStateOpen,
		Created: now, LastActivity: now,
		Events: []model.Event{{Timestamp: now, Kind: model.EventComment, Text: "still going"}},
	}
	got := c.classifyOne(context.Background(), fresh)

	if got.Bucket != model.BucketOpen {
		t.Fatalf("expected open bucket, got %q", got.Bucket)
	}
	if got.StatusChanged {
		t.Error("an unchanged signature (same bucket, same disposition, same activity) must not set StatusChanged, even though the provider was freshly consulted")
	}
}

// TestStatusChangedOnWithinBucketDispositionChange covers TDD 9.2's core
// reversal: a PR whose bucket does not move but whose disposition does — here a
// reviewer PR that gains a pending review request, becoming awaiting_review
// while staying open — is notification-worthy, because the operator's notion of
// "changed" is the whole status, not the bucket alone (ANTI-PATTERNS #13).
func TestStatusChangedOnWithinBucketDispositionChange(t *testing.T) {
	now := time.Now()
	// Prior: an open reviewer PR the operator had already seen, where the
	// reviewer had previously requested changes.
	prior := model.PR{
		Repo: "o/n", Number: 66, Role: model.RoleReviewer, Bucket: model.BucketOpen,
		Action: model.ActionChangesRequested, Priority: model.PriorityNeutral,
		Companion: "changes requested earlier", LastActivity: now.Add(-time.Hour),
	}
	c, _ := unchangedOpenClassifierWithPrior(
		`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"changes requested earlier","emoji":"🔄"}`,
		now, map[string]model.PR{prior.Key(): prior})

	// Fresh: GitHub now has a pending review request on the operator — the
	// deterministic reviewerAwaiting override marks it awaiting_review, a
	// within-open disposition change, with newer activity.
	fresh := model.PR{
		Repo: "o/n", Number: 66, Role: model.RoleReviewer, GitHubState: model.GitHubStateOpen,
		ReviewRequested: true, Created: now.Add(-2 * time.Hour), LastActivity: now,
		Events: []model.Event{{Timestamp: now, Kind: model.EventReviewRequested, Text: "please review"}},
	}
	got := c.classifyOne(context.Background(), fresh)

	if got.Bucket != model.BucketOpen {
		t.Fatalf("expected bucket to stay open, got %q", got.Bucket)
	}
	if got.Action != model.ActionAwaitingReview {
		t.Fatalf("expected awaiting_review from the review-request override, got %q", got.Action)
	}
	if !got.StatusChanged {
		t.Error("a within-bucket disposition change (a review request landing) is notification-worthy and must set StatusChanged (TDD 9.2)")
	}
}

// TestStatusChangedFalseOnFirstSeenPR covers the first-seen case: a PR with no
// prior stored record is not a "transition" — 9.1's existing first-seen
// handling already surfaces it via the classification population itself, and
// StatusChanged staying false here is correct (there is nothing to have
// transitioned from).
func TestStatusChangedFalseOnFirstSeenPR(t *testing.T) {
	now := time.Now()
	c := testClassifier(
		`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"nothing further to report","emoji":"⏳"}`,
		now)
	fresh := model.PR{
		Repo: "o/n", Number: 65, Role: model.RoleSubmitter, GitHubState: model.GitHubStateOpen,
		Created: now, LastActivity: now,
		Events: []model.Event{{Timestamp: now, Kind: model.EventComment, Text: "brand new"}},
	}
	got := c.classifyOne(context.Background(), fresh)
	if got.StatusChanged {
		t.Error("a first-seen PR has no prior bucket to transition from and must not set StatusChanged")
	}
}

// Unresolved review threads outrank the merge-blocked override (TDD 4.7a): a
// blocked PR with a pending reviewer must still reach Awaiting Our Action
// through its review_feedback action, not be hidden behind merge_blocked.
func TestMergeBlockedDoesNotMaskReviewFeedback(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"reviewer requested changes","emoji":"📝"}`, now)
	pr := model.PR{Repo: "o/n", Number: 21, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: trueBool(), MergeableState: "blocked",
		UnresolvedThreads: 3, PendingReviewers: true}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionReviewFeedback {
		t.Errorf("action = %q, want review_feedback", got.Action)
	}
}

// A standing CHANGES_REQUESTED decision is the author's move even with every
// thread resolved and a reviewer pending on a blocked PR (TDD 4.7a).
func TestChangesRequestedDecisionIsFeedbackPending(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting on re-review","emoji":"⏳"}`, now)
	pr := model.PR{Repo: "o/n", Number: 25, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, Mergeable: trueBool(), MergeableState: "blocked",
		ChangesRequested: true, PendingReviewers: true}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionChangesRequested {
		t.Errorf("action = %q, want changes_requested (no unresolved threads, so not review_feedback)", got.Action)
	}
	before := fingerprint(pr)
	pr.ChangesRequested = false
	if fingerprint(pr) == before {
		t.Error("fingerprint must change when ChangesRequested flips")
	}
}

// A cached action is re-derived when the deterministic feedback rule applies,
// since a rule change alters no fingerprint input (TDD 4.7a).
func TestCarriedActionRederivesFeedbackDisposition(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"x y z","emoji":"⏳"}`, now)
	pr := model.PR{Repo: "o/n", Number: 26, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, ChangesRequested: true}
	old := pr
	old.Bucket, old.Action, old.Companion, old.Emoji = model.BucketOpen, model.ActionReviewFeedback, "waiting", "⏳"
	old.InputFingerprint = fingerprint(pr)
	c.prior = map[string]model.PR{pr.Key(): old}
	got := c.classifyOne(context.Background(), pr)
	if got.Action != model.ActionChangesRequested {
		t.Errorf("action = %q, want changes_requested", got.Action)
	}
}

// A blocked PR whose model verdict says the author owes the next move (e.g. a
// reviewer asked the author a question) keeps that verdict even with a reviewer
// still pending (TDD 4.7a); merge_ready is still overridden.
func TestMergeBlockedKeepsAuthorActiveVerdict(t *testing.T) {
	now := time.Now()
	for verdict, want := range map[string]model.Action{
		"author_active": model.ActionAuthorActive,
		"merge_ready":   model.ActionMergeBlocked,
	} {
		c := testClassifier(`{"bucket":"open","action":"`+verdict+`","priority":"neutral","companion":"reviewer asked a question","emoji":"💬"}`, now)
		pr := model.PR{Repo: "o/n", Number: 27, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
			Created: now, LastActivity: now, Mergeable: trueBool(), MergeableState: "blocked", PendingReviewers: true}
		if got := c.classifyOne(context.Background(), pr); got.Action != want {
			t.Errorf("verdict %s: action = %q, want %q", verdict, got.Action, want)
		}
	}
}

// Once the author has re-requested review from every reviewer who requested
// changes, a verdict resting on those reviews gives way: the PR awaits their
// re-review, blocked or not; a verdict that the author owes something else
// stands (TDD 4.9b).
func TestReRequestedReviewIsTheReviewersMove(t *testing.T) {
	now := time.Now()
	cases := []struct {
		verdict string
		blocked bool
		want    model.Action
	}{
		{"changes_requested", false, model.ActionAwaitingReview},
		{"review_feedback", false, model.ActionAwaitingReview},
		{"changes_requested", true, model.ActionMergeBlocked},
		{"author_active", true, model.ActionAuthorActive},
	}
	for _, tc := range cases {
		c := testClassifier(`{"bucket":"open","action":"`+tc.verdict+`","priority":"neutral","companion":"x y z","emoji":"⏳"}`, now)
		pr := model.PR{Repo: "o/n", Number: 28, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
			Created: now, LastActivity: now, ReReviewRequested: true, PendingReviewers: true}
		if tc.blocked {
			pr.Mergeable, pr.MergeableState = trueBool(), "blocked"
		}
		if got := c.classifyOne(context.Background(), pr); got.Action != tc.want {
			t.Errorf("verdict %s blocked=%v: action = %q, want %q", tc.verdict, tc.blocked, got.Action, tc.want)
		}
	}
}

// A cached changes_requested verdict gives way the same way, and the
// fingerprint moves when the re-request appears so the PR is re-judged
// (TDD 4.9b).
func TestCachedVerdictGivesWayToReRequest(t *testing.T) {
	now := time.Now()
	c := testClassifier(`{"bucket":"open","action":"changes_requested","priority":"neutral","companion":"x y z","emoji":"⏳"}`, now)
	pr := model.PR{Repo: "o/n", Number: 29, GitHubState: model.GitHubStateOpen, Role: model.RoleSubmitter,
		Created: now, LastActivity: now, ReReviewRequested: true, PendingReviewers: true}
	old := pr
	old.Bucket, old.Action, old.Companion, old.Emoji = model.BucketOpen, model.ActionChangesRequested, "fix it", "🔧"
	old.InputFingerprint = fingerprint(pr)
	c.prior = map[string]model.PR{pr.Key(): old}
	if got := c.classifyOne(context.Background(), pr); got.Action != model.ActionAwaitingReview {
		t.Errorf("action = %q, want awaiting_review", got.Action)
	}
	before := fingerprint(pr)
	pr.ReReviewRequested = false
	if fingerprint(pr) == before {
		t.Error("fingerprint must change when ReReviewRequested flips")
	}
}

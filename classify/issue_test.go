package classify

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/config"
	"github.com/Jonathan-Improving/githubslashboard/model"
	"github.com/Jonathan-Improving/githubslashboard/provider"
)

// issueRefNow is the fixed reference time for age-based issue assertions.
var issueRefNow = time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

// failingProvider always errors, so judgment falls through to unverified without
// the test needing a well-formed response.
type failingProvider struct{}

func (failingProvider) Name() string { return "failing" }
func (failingProvider) Invoke(ctx context.Context, req provider.Request, correction string) (string, error) {
	return "", errors.New("provider unavailable")
}
func (failingProvider) Summarize(ctx context.Context, prompt string) (string, error) {
	return "", errors.New("provider unavailable")
}

// issueClassifier builds a Classifier over the given provider at the fixed issue
// reference time, using the default thresholds (PR 40 days, issue 120 days) so
// the two are genuinely distinguishable.
func issueClassifier(p provider.Provider) *Classifier {
	cfg := config.Default()
	cfg.GitHubToken = "tok"
	cfg.ClassifyWorkers = 2
	cfg.SkipFloorNotes = false
	// One attempt only: these tests assert the unverified fallback, and retries
	// would just repeat an identical rejection.
	cfg.LLMRetryCap = 0
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(p, nil, cfg, log, func() time.Time { return issueRefNow }, nil, nil, "")
}

// openIssue builds an open issue with the given comment count and last activity.
func openIssue(comments int, lastActivity time.Time) model.Issue {
	return model.Issue{
		Repo:         "a/x",
		Number:       7,
		Title:        "Something",
		URL:          "u",
		Role:         model.IssueRoleAuthor,
		Created:      lastActivity,
		CommentCount: comments,
		LastActivity: lastActivity,
		Events: []model.Event{
			{Timestamp: lastActivity, Author: "op", Kind: model.EventStateTransition, Text: "opened"},
		},
	}
}

// issueClassifierWithPrior builds a Classifier with the given priorIssues store
// map, backed by a countingProvider so tests can assert whether the provider
// was actually invoked (TDD 8.8, 8.9).
func issueClassifierWithPrior(out string, priorIssues map[string]model.Issue) (*Classifier, *countingProvider) {
	cfg := config.Default()
	cfg.GitHubToken = "tok"
	cfg.ClassifyWorkers = 2
	cfg.SkipFloorNotes = false
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cp := &countingProvider{out: out}
	return New(cp, nil, cfg, log, func() time.Time { return issueRefNow }, nil, priorIssues, ""), cp
}

// priorUnchangedIssue and freshUnchangedIssue build a matching first-run/
// second-run pair for the issue fingerprint, mirroring priorUnchangedPR /
// freshUnchangedPR for PRs.
func priorUnchangedIssue(events []model.Event, comments int) model.Issue {
	base := model.Issue{Repo: "a/x", Number: 42, Role: model.IssueRoleAuthor, Events: events, CommentCount: comments}
	fp := issueFingerprint(base)
	return model.Issue{
		Repo: "a/x", Number: 42, Role: model.IssueRoleAuthor,
		Bucket: model.IssueBucketOpen, Action: model.IssueActionAwaitingResponse,
		Priority: model.PriorityElevated, Companion: "cached issue note from last run", Emoji: "⏳",
		Unverified: false, InputFingerprint: fp,
	}
}

func freshUnchangedIssue(events []model.Event, comments int) model.Issue {
	return model.Issue{
		Repo: "a/x", Number: 42, Role: model.IssueRoleAuthor,
		Created: issueRefNow, LastActivity: issueRefNow,
		Events: events, CommentCount: comments,
	}
}

func TestUnchangedOpenIssueSkipsProvider(t *testing.T) {
	events := []model.Event{{Timestamp: issueRefNow.Add(-time.Hour), Kind: model.EventComment, Text: "any updates?"}}
	prior := priorUnchangedIssue(events, 3)
	fresh := freshUnchangedIssue(events, 3)

	c, cp := issueClassifierWithPrior(
		`{"bucket":"open","action":"triage","priority":"neutral","companion":"provider should never be asked","emoji":"❌"}`,
		map[string]model.Issue{prior.Key(): prior})

	got := c.classifyIssue(context.Background(), fresh)

	if cp.calls != 0 {
		t.Errorf("provider called %d times for an unchanged issue, want 0 (TDD 8.8)", cp.calls)
	}
	if got.Action != model.IssueActionAwaitingResponse || got.Companion != "cached issue note from last run" || got.Emoji != "⏳" {
		t.Errorf("cached verdict not carried forward verbatim: %+v", got)
	}
	if got.InputFingerprint == "" {
		t.Errorf("fingerprint must be stamped on the carried-forward record too")
	}
}

func TestChangedCommentCountStillInvokesProviderForIssue(t *testing.T) {
	events := []model.Event{{Timestamp: issueRefNow.Add(-time.Hour), Kind: model.EventComment, Text: "any updates?"}}
	prior := priorUnchangedIssue(events, 3)
	fresh := freshUnchangedIssue(events, 4) // one more comment landed

	c, cp := issueClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_others","priority":"neutral","companion":"new comment changes things","emoji":"🔄"}`,
		map[string]model.Issue{prior.Key(): prior})

	got := c.classifyIssue(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times when CommentCount changed, want 1 (TDD 8.9)", cp.calls)
	}
	if got.Action != model.IssueActionAwaitingOthers {
		t.Errorf("action = %q, want the freshly judged value, not the stale cache", got.Action)
	}
}

func TestChangedLastEventStillInvokesProviderForIssue(t *testing.T) {
	priorEvents := []model.Event{{Timestamp: issueRefNow.Add(-2 * time.Hour), Kind: model.EventComment, Text: "any updates?"}}
	freshEvents := []model.Event{{Timestamp: issueRefNow.Add(-time.Hour), Kind: model.EventComment, Text: "closing the loop here"}}
	prior := priorUnchangedIssue(priorEvents, 3)
	fresh := freshUnchangedIssue(freshEvents, 3)

	c, cp := issueClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_others","priority":"neutral","companion":"new comment changes things","emoji":"🔄"}`,
		map[string]model.Issue{prior.Key(): prior})

	got := c.classifyIssue(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times for an issue with a new trail event, want 1 (TDD 8.9)", cp.calls)
	}
	if got.Action != model.IssueActionAwaitingOthers {
		t.Errorf("action = %q, want the freshly judged value", got.Action)
	}
}

func TestFirstSeenIssueAlwaysInvokesProvider(t *testing.T) {
	fresh := freshUnchangedIssue([]model.Event{{Timestamp: issueRefNow, Kind: model.EventComment, Text: "first comment"}}, 1)

	c, cp := issueClassifierWithPrior(
		`{"bucket":"open","action":"triage","priority":"neutral","companion":"brand new issue","emoji":"✅"}`,
		map[string]model.Issue{})

	got := c.classifyIssue(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times for a first-seen issue, want 1 (TDD 8.9)", cp.calls)
	}
	if got.Companion != "brand new issue" {
		t.Errorf("expected the freshly judged companion, got %q", got.Companion)
	}
}

func TestPreviouslyUnverifiedPriorAlwaysInvokesProviderForIssue(t *testing.T) {
	events := []model.Event{{Timestamp: issueRefNow.Add(-time.Hour), Kind: model.EventComment, Text: "any updates?"}}
	prior := priorUnchangedIssue(events, 3)
	prior.Unverified = true // last run's judgment was degraded, never a real cache
	prior.InputFingerprint = ""
	fresh := freshUnchangedIssue(events, 3) // identical inputs otherwise

	c, cp := issueClassifierWithPrior(
		`{"bucket":"open","action":"triage","priority":"neutral","companion":"now judged for real","emoji":"✅"}`,
		map[string]model.Issue{prior.Key(): prior})

	got := c.classifyIssue(context.Background(), fresh)

	if cp.calls != 1 {
		t.Errorf("provider called %d times when the prior issue record was unverified, want 1 (TDD 8.9) — an unverified result must never be cached forward", cp.calls)
	}
	if got.Action != model.IssueActionTriage {
		t.Errorf("expected the freshly judged action, got %q", got.Action)
	}
}

// TestNoConversationIssueNeverConsultsFingerprint covers the 8.9 note: an issue
// with no conversation is never sent to the model regardless of the prior
// record, so the fingerprint machinery does not even apply to it.
func TestNoConversationIssueNeverConsultsFingerprint(t *testing.T) {
	fresh := freshUnchangedIssue(nil, 0) // no comments at all

	c, cp := issueClassifierWithPrior(
		`{"bucket":"open","action":"triage","priority":"neutral","companion":"should never be called","emoji":"❌"}`,
		map[string]model.Issue{}) // no prior either, doubly proving it's the comment gate, not the cache, that applies

	got := c.classifyIssue(context.Background(), fresh)

	if cp.calls != 0 {
		t.Errorf("provider called %d times for an issue with no conversation, want 0 (TDD 8.3)", cp.calls)
	}
	if got.Action != model.IssueActionTriage {
		t.Errorf("action = %q, want triage from hard facts alone", got.Action)
	}
}

// TestIssueClosedFloorUsesGitHubStateReason covers TDD 8.2: a closed issue's
// bucket and close reason are hard GitHub facts and no model response may change
// them.
func TestIssueClosedFloorUsesGitHubStateReason(t *testing.T) {
	// The provider proposes an entirely different disposition; it must be ignored
	// for bucket and reason.
	c := issueClassifier(fixedProvider{out: `{"bucket":"open","action":"triage","priority":"neutral","companion":"still being discussed","emoji":"💬"}`})

	iss := openIssue(3, issueRefNow.Add(-24*time.Hour))
	iss.GitHubClosed = true
	iss.CloseReason = model.IssueCloseReasonNotPlanned

	got := c.classifyIssue(context.Background(), iss)

	if got.Bucket != model.IssueBucketClosed {
		t.Errorf("bucket = %q, want closed (TDD 8.2)", got.Bucket)
	}
	if got.CloseReason != model.IssueCloseReasonNotPlanned {
		t.Errorf("close_reason = %q, want not_planned from GitHub state_reason (TDD 8.2)", got.CloseReason)
	}
	if got.Action != "" {
		t.Errorf("action = %q, want empty on a closed issue", got.Action)
	}
}

// TestIssueClosedWithoutStateReasonDefaults covers the schema requirement that a
// closed row carries a reason even when GitHub supplied none (older issues
// predate the field).
func TestIssueClosedWithoutStateReasonDefaults(t *testing.T) {
	c := issueClassifier(failingProvider{})

	iss := openIssue(0, issueRefNow.Add(-24*time.Hour))
	iss.GitHubClosed = true
	iss.CloseReason = ""

	got := c.classifyIssue(context.Background(), iss)

	if got.CloseReason != model.IssueCloseReasonCompleted {
		t.Errorf("close_reason = %q, want completed default", got.CloseReason)
	}
}

// TestIssueWithNoCommentsSkipsProvider covers TDD 8.3: a zero-comment issue is
// classified from hard facts, is not sent to the model, carries no note, and is
// not marked unverified.
func TestIssueWithNoCommentsSkipsProvider(t *testing.T) {
	cp := &countingProvider{out: `{"bucket":"open","action":"awaiting_others","priority":"elevated","companion":"should not be used","emoji":"💬"}`}
	c := issueClassifier(cp)

	got := c.classifyIssue(context.Background(), openIssue(0, issueRefNow.Add(-24*time.Hour)))

	if cp.calls != 0 {
		t.Errorf("provider invoked %d times, want 0 for a zero-comment issue (TDD 8.3)", cp.calls)
	}
	if got.Bucket != model.IssueBucketOpen {
		t.Errorf("bucket = %q, want open", got.Bucket)
	}
	if got.Action != model.IssueActionTriage {
		t.Errorf("action = %q, want triage (no engagement yet) (TDD 8.3)", got.Action)
	}
	if got.Companion != "" || got.Emoji != "" {
		t.Errorf("companion/emoji = %q/%q, want empty — nothing was judged (TDD 8.3)", got.Companion, got.Emoji)
	}
	if got.Unverified {
		t.Error("unverified = true, want false — no judgment was attempted (TDD 8.3)")
	}
}

// TestIssueWithCommentsGetsInferredNote covers TDD 8.4: an issue with any
// conversation is judged from its trail and carries a note and emoji.
func TestIssueWithCommentsGetsInferredNote(t *testing.T) {
	cp := &countingProvider{out: `{"bucket":"open","action":"awaiting_response","priority":"neutral","companion":"maintainer asked for repro steps","emoji":"❓"}`}
	c := issueClassifier(cp)

	got := c.classifyIssue(context.Background(), openIssue(1, issueRefNow.Add(-24*time.Hour)))

	if cp.calls == 0 {
		t.Error("provider not invoked, want a call for an issue with a comment (TDD 8.4)")
	}
	if got.Action != model.IssueActionAwaitingResponse {
		t.Errorf("action = %q, want awaiting_response (TDD 8.4)", got.Action)
	}
	if got.Companion != "maintainer asked for repro steps" {
		t.Errorf("companion = %q, want the inferred note (TDD 8.4)", got.Companion)
	}
	if got.Emoji != "❓" {
		t.Errorf("emoji = %q, want the inferred glyph (TDD 8.4)", got.Emoji)
	}
}

// TestIssueRejectsPRActionVocabulary proves the issue and PR action sets stay
// separate: a PR action is not a valid issue action, so a response carrying one
// fails validation and drives the unverified fallback rather than being accepted.
func TestIssueRejectsPRActionVocabulary(t *testing.T) {
	c := issueClassifier(fixedProvider{out: `{"bucket":"open","action":"awaiting_review","priority":"neutral","companion":"waiting on a reviewer","emoji":"⏳"}`})

	got := c.classifyIssue(context.Background(), openIssue(2, issueRefNow.Add(-24*time.Hour)))

	if !got.Unverified {
		t.Error("unverified = false, want true — awaiting_review is not an issue action")
	}
	if got.Action != model.IssueActionTriage {
		t.Errorf("action = %q, want the conservative triage fallback", got.Action)
	}
}

// TestIssueStaleOnItsOwnThreshold covers TDD 8.5: an issue goes stale on the
// issue threshold, which is independent of the PR threshold.
func TestIssueStaleOnItsOwnThreshold(t *testing.T) {
	c := issueClassifier(fixedProvider{out: `{"bucket":"open","action":"awaiting_others","priority":"neutral","companion":"waiting on upstream fix","emoji":"⏳"}`})

	// The defaults are 40 days for PRs and 120 for issues, so 60 days of quiet is
	// stale for a PR but not for an issue.
	got := c.classifyIssue(context.Background(), openIssue(2, issueRefNow.Add(-60*24*time.Hour)))
	if got.Bucket != model.IssueBucketOpen {
		t.Errorf("bucket = %q at 60 days quiet, want open — the issue threshold is longer than the PR one (TDD 8.5)", got.Bucket)
	}

	got = c.classifyIssue(context.Background(), openIssue(2, issueRefNow.Add(-200*24*time.Hour)))
	if got.Bucket != model.IssueBucketStale {
		t.Errorf("bucket = %q at 200 days quiet, want stale (TDD 8.5)", got.Bucket)
	}
	if got.Action != "" {
		t.Errorf("action = %q, want empty on a stale issue", got.Action)
	}
}

// TestZeroCommentIssueStillAgesIntoStale proves the comment gate does not exempt
// an issue from the age threshold: a never-engaged, long-quiet issue is stale
// even though no model was consulted (TDD 8.3 + 8.5 together).
func TestZeroCommentIssueStillAgesIntoStale(t *testing.T) {
	c := issueClassifier(failingProvider{})

	got := c.classifyIssue(context.Background(), openIssue(0, issueRefNow.Add(-300*24*time.Hour)))

	if got.Bucket != model.IssueBucketStale {
		t.Errorf("bucket = %q, want stale for a 300-day-quiet zero-comment issue", got.Bucket)
	}
}

// TestIssueOperatorStaleWins covers the operator override on issues (TDD 8.7
// operator-set state), which short-circuits inference exactly as it does for PRs.
func TestIssueOperatorStaleWins(t *testing.T) {
	c := issueClassifier(fixedProvider{out: `{"bucket":"open","action":"awaiting_response","priority":"neutral","companion":"maintainer asked a question","emoji":"❓"}`})

	iss := openIssue(3, issueRefNow.Add(-time.Hour))
	iss.OperatorStale = true

	got := c.classifyIssue(context.Background(), iss)

	if got.Bucket != model.IssueBucketStale {
		t.Errorf("bucket = %q, want stale from the operator override", got.Bucket)
	}
	if got.Action != "" {
		t.Errorf("action = %q, want empty on a stale issue", got.Action)
	}
}

// TestClosedIssueWithConversationGetsNote is a regression test: a closed issue is
// still worth a note when it had conversation, and the note must actually land.
// The first implementation offered "closed" as a proposable bucket while offering
// no close-reason vocabulary, so every response proposing it was rejected and the
// note silently degraded to nothing on every settled row.
func TestClosedIssueWithConversationGetsNote(t *testing.T) {
	c := issueClassifier(fixedProvider{out: `{"bucket":"closed","priority":"neutral","companion":"implemented upstream and released","emoji":"✅"}`})

	iss := openIssue(2, issueRefNow.Add(-30*24*time.Hour))
	iss.GitHubClosed = true
	iss.CloseReason = model.IssueCloseReasonCompleted

	got := c.classifyIssue(context.Background(), iss)

	if got.Companion != "implemented upstream and released" {
		t.Errorf("companion = %q, want the inferred note on a discussed closed issue", got.Companion)
	}
	if got.Emoji != "✅" {
		t.Errorf("emoji = %q, want the inferred glyph", got.Emoji)
	}
	// The hard facts still win.
	if got.Bucket != model.IssueBucketClosed || got.CloseReason != model.IssueCloseReasonCompleted {
		t.Errorf("bucket/reason = %q/%q, want closed/completed (TDD 8.2)", got.Bucket, got.CloseReason)
	}
}

// TestClosedIssueRejectsInventedCloseReason proves the reason stays a hard fact:
// a model that supplies one anyway is rejected, so it can never overwrite
// GitHub's state_reason.
func TestClosedIssueRejectsInventedCloseReason(t *testing.T) {
	c := issueClassifier(fixedProvider{out: `{"bucket":"closed","close_reason":"duplicate","priority":"neutral","companion":"looks like a duplicate","emoji":"♻️"}`})

	iss := openIssue(2, issueRefNow.Add(-30*24*time.Hour))
	iss.GitHubClosed = true
	iss.CloseReason = model.IssueCloseReasonCompleted

	got := c.classifyIssue(context.Background(), iss)

	if got.CloseReason != model.IssueCloseReasonCompleted {
		t.Errorf("close_reason = %q, want completed — GitHub's state_reason is authoritative (TDD 8.2)", got.CloseReason)
	}
	if got.Companion != "" {
		t.Errorf("companion = %q, want empty — the response was rejected", got.Companion)
	}
}

// TestClassifyIssuesPreservesOrder proves the fan-out returns results in input
// order, as ClassifyAll does for PRs.
func TestClassifyIssuesPreservesOrder(t *testing.T) {
	c := issueClassifier(failingProvider{})

	in := make([]model.Issue, 5)
	for i := range in {
		in[i] = openIssue(0, issueRefNow.Add(-time.Hour))
		in[i].Number = i + 1
	}

	got := c.ClassifyIssues(context.Background(), in)

	if len(got) != len(in) {
		t.Fatalf("got %d results, want %d", len(got), len(in))
	}
	for i := range got {
		if got[i].Number != in[i].Number {
			t.Errorf("result %d has number %d, want %d — order not preserved", i, got[i].Number, in[i].Number)
		}
	}
}

// TestIssueStatusChangedOnOpenToClosedTransition covers TDD 9.2 for issues,
// mirroring TestStatusChangedOnOpenToClosedTransition for PRs: an issue that
// transitions from a prior stored bucket of Open to Closed this run sets
// StatusChanged, so the notification hook fires — issues must be treated
// consistently with PRs for bucket-transition notification.
func TestIssueStatusChangedOnOpenToClosedTransition(t *testing.T) {
	prior := model.Issue{Repo: "a/x", Number: 70, Role: model.IssueRoleAuthor, Bucket: model.IssueBucketOpen}
	c, _ := issueClassifierWithPrior(
		`{"bucket":"closed","priority":"neutral","companion":"nothing further to report","emoji":"✅"}`,
		map[string]model.Issue{prior.Key(): prior})

	fresh := model.Issue{
		Repo: "a/x", Number: 70, Role: model.IssueRoleAuthor, GitHubClosed: true,
		CloseReason: model.IssueCloseReasonCompleted, CommentCount: 1,
		Created: issueRefNow, LastActivity: issueRefNow,
		Events: []model.Event{{Timestamp: issueRefNow, Kind: model.EventComment, Text: "closing this out"}},
	}
	got := c.classifyIssue(context.Background(), fresh)

	if got.Bucket != model.IssueBucketClosed {
		t.Fatalf("expected closed floor, got %q", got.Bucket)
	}
	if !got.StatusChanged {
		t.Error("Open→Closed is a transition and must set StatusChanged for issues too (TDD 9.2)")
	}
}

// TestIssueStatusChangedOnOpenToStaleTransition mirrors the PR stale case: the
// operator explicitly asked for this notification.
func TestIssueStatusChangedOnOpenToStaleTransition(t *testing.T) {
	prior := model.Issue{Repo: "a/x", Number: 71, Role: model.IssueRoleAuthor, Bucket: model.IssueBucketOpen}
	c, _ := issueClassifierWithPrior(
		`{"bucket":"stale","priority":"neutral","companion":"nothing further to report","emoji":"👀"}`,
		map[string]model.Issue{prior.Key(): prior})

	fresh := model.Issue{
		Repo: "a/x", Number: 71, Role: model.IssueRoleAuthor, CommentCount: 1,
		Created: issueRefNow, LastActivity: issueRefNow,
		Events: []model.Event{{Timestamp: issueRefNow, Kind: model.EventComment, Text: "going quiet"}},
	}
	got := c.classifyIssue(context.Background(), fresh)

	if got.Bucket != model.IssueBucketStale {
		t.Fatalf("expected stale bucket, got %q", got.Bucket)
	}
	if !got.StatusChanged {
		t.Error("Open→Stale is a transition the operator asked to be notified about, for issues too (TDD 9.2)")
	}
}

// TestIssueStatusChangedOnStaleToOpenTransition mirrors the PR "someone finally
// touched a dead PR" case for issues.
func TestIssueStatusChangedOnStaleToOpenTransition(t *testing.T) {
	prior := model.Issue{Repo: "a/x", Number: 72, Role: model.IssueRoleAuthor, Bucket: model.IssueBucketStale}
	c, _ := issueClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_response","priority":"neutral","companion":"nothing further to report","emoji":"⏳"}`,
		map[string]model.Issue{prior.Key(): prior})

	fresh := model.Issue{
		Repo: "a/x", Number: 72, Role: model.IssueRoleAuthor, CommentCount: 1,
		Created: issueRefNow, LastActivity: issueRefNow,
		Events: []model.Event{{Timestamp: issueRefNow, Kind: model.EventComment, Text: "reviving this"}},
	}
	got := c.classifyIssue(context.Background(), fresh)

	if got.Bucket != model.IssueBucketOpen {
		t.Fatalf("expected open bucket, got %q", got.Bucket)
	}
	if !got.StatusChanged {
		t.Error("Stale→Open is a transition the operator asked to be notified about, for issues too (TDD 9.2)")
	}
}

// TestIssueStatusChangedFalseWhenBucketUnchanged covers the negative case for
// issues: an unchanged signature (same bucket, same disposition, same
// activity) does not set StatusChanged.
func TestIssueStatusChangedFalseWhenSignatureUnchanged(t *testing.T) {
	prior := model.Issue{
		Repo: "a/x", Number: 73, Role: model.IssueRoleAuthor, Bucket: model.IssueBucketOpen,
		Action: model.IssueActionAwaitingOthers, Priority: model.PriorityNeutral,
		Companion: "still waiting here", Emoji: "🔄", LastActivity: issueRefNow,
	}
	c, _ := issueClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_others","priority":"neutral","companion":"still waiting here","emoji":"🔄"}`,
		map[string]model.Issue{prior.Key(): prior})

	fresh := model.Issue{
		Repo: "a/x", Number: 73, Role: model.IssueRoleAuthor, CommentCount: 1,
		Created: issueRefNow, LastActivity: issueRefNow,
		Events: []model.Event{{Timestamp: issueRefNow, Kind: model.EventComment, Text: "still going"}},
	}
	got := c.classifyIssue(context.Background(), fresh)

	if got.Bucket != model.IssueBucketOpen {
		t.Fatalf("expected open bucket, got %q", got.Bucket)
	}
	if got.StatusChanged {
		t.Error("an unchanged issue signature must not set StatusChanged")
	}
}

// TestIssueStatusChangedOnWithinBucketDispositionChange mirrors the PR
// within-bucket case (TDD 9.2): an open issue whose action moves
// awaiting_others→awaiting_response, staying open, is notification-worthy.
func TestIssueStatusChangedOnWithinBucketDispositionChange(t *testing.T) {
	prior := model.Issue{
		Repo: "a/x", Number: 75, Role: model.IssueRoleAuthor, Bucket: model.IssueBucketOpen,
		Action: model.IssueActionAwaitingOthers, Priority: model.PriorityNeutral,
		Companion: "waiting on maintainer", Emoji: "⏳", LastActivity: issueRefNow.Add(-time.Hour),
	}
	c, _ := issueClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_response","priority":"neutral","companion":"maintainer replied, needs our answer","emoji":"🔄"}`,
		map[string]model.Issue{prior.Key(): prior})

	fresh := model.Issue{
		Repo: "a/x", Number: 75, Role: model.IssueRoleAuthor, CommentCount: 2,
		Created: issueRefNow.Add(-2 * time.Hour), LastActivity: issueRefNow,
		Events: []model.Event{{Timestamp: issueRefNow, Kind: model.EventComment, Text: "maintainer replied"}},
	}
	got := c.classifyIssue(context.Background(), fresh)

	if got.Bucket != model.IssueBucketOpen {
		t.Fatalf("expected bucket to stay open, got %q", got.Bucket)
	}
	if !got.StatusChanged {
		t.Error("a within-bucket issue disposition change is notification-worthy and must set StatusChanged (TDD 9.2)")
	}
}

// TestIssueStatusChangedFalseOnFirstSeenIssue covers the first-seen case for
// issues: no prior record means no transition to report.
func TestIssueStatusChangedFalseOnFirstSeenIssue(t *testing.T) {
	c := issueClassifier(fixedProvider{out: `{"bucket":"open","action":"triage","priority":"neutral","companion":"nothing further to report","emoji":"⏳"}`})
	fresh := model.Issue{
		Repo: "a/x", Number: 74, Role: model.IssueRoleAuthor, CommentCount: 1,
		Created: issueRefNow, LastActivity: issueRefNow,
		Events: []model.Event{{Timestamp: issueRefNow, Kind: model.EventComment, Text: "brand new"}},
	}
	got := c.classifyIssue(context.Background(), fresh)
	if got.StatusChanged {
		t.Error("a first-seen issue has no prior bucket to transition from and must not set StatusChanged")
	}
}

// planningJudgingClassifier builds a classifier over a countingProvider that
// returns a fixed awaiting_others verdict, with prior as the stored record.
func planningJudgingClassifier(prior model.Issue) (*Classifier, *countingProvider) {
	return issueClassifierWithPrior(
		`{"bucket":"open","action":"awaiting_others","priority":"neutral","companion":"waiting on review","emoji":"🔄"}`,
		map[string]model.Issue{prior.Key(): prior})
}

var planningEvents = []model.Event{{Timestamp: issueRefNow.Add(-time.Hour), Kind: model.EventComment, Text: "ping"}}

func withPlanning(i model.Issue, status string) model.Issue {
	i.PlanningStatus = status
	return i
}

// TDD 8.14: a status change alone, conversation unchanged, reaches the provider
// with the status; an unchanged status still skips it (8.8).
func TestPlanningStatusChangeReachesProviderForIssue(t *testing.T) {
	prior := priorUnchangedIssue(planningEvents, 3)
	prior.PlanningStatus = "Todo"
	prior.InputFingerprint = issueFingerprint(withPlanning(freshUnchangedIssue(planningEvents, 3), "Todo"))

	c, cp := planningJudgingClassifier(prior)
	c.classifyIssue(context.Background(), withPlanning(freshUnchangedIssue(planningEvents, 3), "Todo"))
	if cp.calls != 0 {
		t.Errorf("provider called %d times for an unchanged status, want 0", cp.calls)
	}

	c, cp = planningJudgingClassifier(prior)
	c.classifyIssue(context.Background(), withPlanning(freshUnchangedIssue(planningEvents, 3), "In review"))
	if cp.calls != 1 {
		t.Errorf("provider called %d times after a status change, want 1", cp.calls)
	}
}

// An issue with no status keeps the fingerprint it had before the input existed,
// so introducing it does not re-judge every issue (ANTI-PATTERNS #16).
func TestNoPlanningStatusLeavesIssueFingerprintUntouched(t *testing.T) {
	iss := freshUnchangedIssue(planningEvents, 3)
	h := issueFingerprint(iss)
	if h != issueFingerprint(withPlanning(iss, "")) {
		t.Error("an issue with no status must hash as before")
	}
	if h == issueFingerprint(withPlanning(iss, "Todo")) {
		t.Error("a status must change the fingerprint")
	}
}

// TDD 8.16: a status change on an already-recorded status notifies and carries
// the previous value; the first read, an unchanged status, and a closed issue do
// not.
func TestPlanningStatusNotifiesOnlyOnARealChange(t *testing.T) {
	judged := model.Issue{
		Repo: "a/x", Number: 80, Role: model.IssueRoleAuthor, Bucket: model.IssueBucketOpen,
		Action: model.IssueActionAwaitingOthers, Priority: model.PriorityNeutral,
		Companion: "waiting on review", Emoji: "🔄", LastActivity: issueRefNow,
	}
	fresh := func(status string) model.Issue {
		return model.Issue{
			Repo: "a/x", Number: 80, Role: model.IssueRoleAuthor, CommentCount: 1, PlanningStatus: status,
			Created: issueRefNow, LastActivity: issueRefNow,
			Events: []model.Event{{Timestamp: issueRefNow, Kind: model.EventComment, Text: "x"}},
		}
	}
	cases := []struct {
		name         string
		prior, fresh string
		want         bool
	}{
		{"moved status", "Todo", "In review", true},
		{"status removed", "Todo", "", true},
		{"first read is a baseline", "", "Todo", false},
		{"unchanged", "Todo", "Todo", false},
	}
	for _, tc := range cases {
		p := judged
		p.PlanningStatus = tc.prior
		c, _ := planningJudgingClassifier(p)
		got := c.classifyIssue(context.Background(), fresh(tc.fresh))
		if got.StatusChanged != tc.want {
			t.Errorf("%s: StatusChanged = %v, want %v", tc.name, got.StatusChanged, tc.want)
		}
		if tc.want && got.PriorPlanningStatus != tc.prior {
			t.Errorf("%s: PriorPlanningStatus = %q, want %q", tc.name, got.PriorPlanningStatus, tc.prior)
		}
	}

	// A closed issue's status is not part of its status.
	closedPrior := judged
	closedPrior.Bucket, closedPrior.Action = model.IssueBucketClosed, ""
	closedPrior.CloseReason = model.IssueCloseReasonCompleted
	closedPrior.PlanningStatus = "Todo"
	c, _ := planningJudgingClassifier(closedPrior)
	f := fresh("In review")
	f.GitHubClosed = true
	f.CloseReason = model.IssueCloseReasonCompleted
	if got := c.classifyIssue(context.Background(), f); got.StatusChanged {
		t.Error("a status change on a closed issue must not notify")
	}
}

// TDD 8.15: the status never moves an issue between sections.
func TestPlanningStatusNeverClosesAnOpenIssue(t *testing.T) {
	c, _ := planningJudgingClassifier(model.Issue{Repo: "a/x", Number: 80, Role: model.IssueRoleAuthor})
	got := c.classifyIssue(context.Background(), withPlanning(freshUnchangedIssue(planningEvents, 3), "In review"))
	if got.Bucket == model.IssueBucketClosed {
		t.Errorf("bucket = %q: a status must not close an open issue", got.Bucket)
	}
}

// Package classify applies the deterministic floors (merged, closed-unmerged)
// and orchestrates provider judgment for open-PR disposition, priority, and
// companion prose. The floors are enforced in code, independent of provider
// output (POLICY; TDD 4.1, 4.2), and stale determination layers operator
// override, an age threshold, and model inference (TDD 5.1–5.4).
package classify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/config"
	"github.com/Jonathan-Improving/githubslashboard/model"
	"github.com/Jonathan-Improving/githubslashboard/provider"
)

// Classifier judges PRs using a provider under a configuration. It holds no
// mutable per-PR state, so PRs may be classified concurrently. prior is the
// store's existing PR records keyed by PR key, and priorIssues the existing
// issue records keyed by issue key, both consulted read-only to detect an
// unchanged open item and skip the provider call for it (TDD 4.13, 8.8); they
// are never written to by the classifier.
type Classifier struct {
	prov provider.Provider
	// fallback is invoked when prov's own retry budget is exhausted (TDD 6.13).
	// Nil means no fallback is configured — exhausting prov's retries marks the
	// row unverified, unchanged from before this feature (TDD 6.12).
	fallback    provider.Provider
	cfg         config.Config
	log         *slog.Logger
	now         func() time.Time
	prior       map[string]model.PR
	priorIssues map[string]model.Issue
	// operator is the operator's own GitHub login, passed into every provider
	// request so the model can identify the operator's own events in the trail
	// when judging whose court the ball is in (SCHEMA § Request operator).
	operator string
}

// New builds a Classifier. fallback may be nil (no fallback configured,
// TDD 6.13). now is injectable for deterministic tests; pass
// time.Now in production. prior is the store's existing PR records keyed by PR
// key (TDD 4.13), and priorIssues the existing issue records keyed by issue key
// (TDD 8.8); pass nil or an empty map for either when there is no prior store
// (e.g. first run) — every item is then treated as first-seen and reaches the
// provider. operator is the operator's own GitHub login, forwarded to the
// provider so the model can identify the operator's own trail events (SCHEMA §
// Request operator); pass "" when unknown.
func New(prov, fallback provider.Provider, cfg config.Config, log *slog.Logger, now func() time.Time, prior map[string]model.PR, priorIssues map[string]model.Issue, operator string) *Classifier {
	if now == nil {
		now = time.Now
	}
	return &Classifier{prov: prov, fallback: fallback, cfg: cfg, log: log, now: now, prior: prior, priorIssues: priorIssues, operator: operator}
}

// ClassifyAll classifies every PR, bounding provider fan-out by the configured
// worker limit (TECH: concurrency model). Each PR's judgment depends only on
// its own event trail, so the calls are independent. Results are returned in
// input order.
func (c *Classifier) ClassifyAll(ctx context.Context, prs []model.PR) []model.PR {
	out := make([]model.PR, len(prs))
	sem := make(chan struct{}, c.cfg.ClassifyWorkers)
	var wg sync.WaitGroup

	for i := range prs {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			out[idx] = c.classifyOne(ctx, prs[idx])
		}(i)
	}
	wg.Wait()
	return out
}

// classifyOne classifies a single PR. Deterministic floors are applied first
// and are never overridden by provider output. StatusChanged is then set
// centrally from the one signal that matters for the notification hook: whether
// this run's status signature differs from the prior stored record's (TDD 9.1,
// 9.2) — computed here, once, after every dispatch path has already produced
// the disposition the signature reads, rather than duplicated in each path, so
// a future branch can never forget to set it correctly.
func (c *Classifier) classifyOne(ctx context.Context, pr model.PR) model.PR {
	prior, hadPrior := c.prior[pr.Key()]

	var out model.PR
	switch {
	case pr.Carried:
		out = c.classifyCarried(pr)
	case pr.GitHubState == model.GitHubStateMerged:
		out = c.classifyMerged(ctx, pr)
	case pr.GitHubState == model.GitHubStateClosed:
		out = c.classifyClosed(ctx, pr)
	default:
		out = c.classifyOpen(ctx, pr)
	}

	// A first-seen PR (no prior record at all) is not a "change" — there is
	// nothing to diff against, and TDD 9.1's first-seen handling already covers
	// a brand-new open PR. Otherwise the item notifies when any part of its
	// status moved this run, not only its bucket: a within-bucket disposition
	// change (a review request landing, a build going red, a priority raised)
	// is exactly the change the operator wants and a bucket-only predicate
	// silently dropped (TDD 9.2; ANTI-PATTERNS #13).
	out.StatusChanged = hadPrior && statusSignature(out) != statusSignature(prior)
	if hadPrior && !out.StatusChanged {
		out.ProseHeldBack = proseChange(out.Companion, out.Emoji, prior.Companion, prior.Emoji)
	}
	return out
}

// classifyMerged applies the immutable merged floor (TDD 4.1). Merged supersedes
// closed and every other state; no provider response can reclassify it. The
// provider is still consulted only for a companion note and priority, and even
// those default deterministically if judgment is unavailable.
func (c *Classifier) classifyMerged(ctx context.Context, pr model.PR) model.PR {
	pr.Bucket = model.BucketMerged
	pr.Action = ""
	pr.CloseReason = ""
	// A settled PR's check state is moot (TDD 4.10).
	pr.CIFailing = false
	if c.cfg.SkipFloorNotes {
		// Merged is a hard fact; skip the model. Companion is left empty (TDD
		// 4.5 unavailable marker) and priority defaults neutral. No judgment was
		// attempted, so Provider takes the same deterministic default as
		// Priority/CloseReason elsewhere on this floor-skip path.
		pr.Priority = model.PriorityNeutral
		pr.Companion = ""
		pr.Provider = model.ProviderSourcePrimary
		return pr
	}
	if len(pr.Events) == 0 && pr.Companion != "" {
		// Carried terminal record: no event trail to judge from, and a cached
		// verdict is already present (TDD 1.5). Keep its companion/emoji/priority
		// rather than re-judging an empty trail into an unavailable note. Provider
		// is left as whatever the carried record already has (TDD 6.16 carry-forward
		// via pr already being a copy of the stored record at this call site).
		return pr
	}
	c.applyCompanionAndPriority(ctx, &pr, model.GitHubStateMerged)
	return pr
}

// classifyClosed applies the immutable closed-unmerged floor (TDD 4.2). The
// provider may only select the close sub-reason (TDD 4.3); it cannot reclassify
// the PR as open, actionable, or stale-bucket (TDD 5.4).
func (c *Classifier) classifyClosed(ctx context.Context, pr model.PR) model.PR {
	pr.Bucket = model.BucketClosed
	pr.Action = ""
	// A settled PR's check state is moot (TDD 4.10).
	pr.CIFailing = false

	if c.cfg.SkipFloorNotes {
		// Closed-unmerged is a hard fact; skip the model. The close sub-reason
		// is not inferred (TDD 4.3) in this mode — default it deterministically
		// — and the companion is left empty (TDD 4.5 unavailable marker). This
		// is not the unverified fallback: the bucket is authoritative. No
		// judgment was attempted, so Provider takes the same deterministic
		// default as the other floor-skip fields.
		pr.CloseReason = model.CloseReasonCancelled
		pr.Priority = model.PriorityNeutral
		pr.Companion = ""
		pr.Provider = model.ProviderSourcePrimary
		return pr
	}

	if len(pr.Events) == 0 && pr.Companion != "" {
		// Carried terminal record: no event trail to judge from, and a cached
		// verdict — including its close sub-reason and Provider — is already
		// present (TDD 1.5). Keep it as-is rather than re-judging an empty
		// trail. Guard the sub-reason so a carried record missing it still
		// satisfies the schema.
		if !pr.CloseReason.Valid() {
			pr.CloseReason = model.CloseReasonCancelled
		}
		return pr
	}

	res := c.judge(ctx, pr, model.GitHubStateClosed)
	if res.Unverified {
		pr.Unverified = true
		pr.CloseReason = model.CloseReasonCancelled // conservative default flag, not authoritative
		pr.Priority = model.PriorityNeutral
		pr.Companion = ""
		// Neither provider produced a usable verdict; same deterministic
		// default as the open path's unverified branch.
		pr.Provider = model.ProviderSourcePrimary
		c.log.Warn("close classification unverified", "pr", pr.Key(), "attempts", res.Attempts, "reason", res.Err)
		return pr
	}
	// Honor only the close_reason and priority/companion from the response; the
	// bucket is fixed by the floor even if the provider proposed otherwise. The
	// response carries the reason as a plain string (the vocabulary is
	// entity-specific), so it is parsed into the PR enum here — this call site is
	// the boundary at which it becomes typed (POLICY: parsed once at the boundary).
	if reason, err := model.ParseCloseReason(res.Response.CloseReason); err == nil {
		pr.CloseReason = reason
	} else {
		pr.CloseReason = model.CloseReasonCancelled
	}
	pr.Priority = res.Response.Priority
	pr.Companion = res.Response.Companion
	pr.Emoji = res.Response.Emoji
	pr.Provider = providerSourceFor(res)
	return pr
}

// classifyOpen judges an open PR's disposition, priority, and companion from
// the event trail (TDD 4.4), then layers stale determination (TDD 5).
func (c *Classifier) classifyOpen(ctx context.Context, pr model.PR) model.PR {
	// Normalize the CI flag to its submitter scope up front, independently of any
	// action decision below. It is an orthogonal fact: nothing here reads or
	// writes pr.Action on its behalf, which is precisely what stops a red build
	// from shadowing a reviewer's actionable request (TDD 4.10, 4.11).
	pr.CIFailing = submitterCIFailing(pr)

	// Operator override wins unconditionally and short-circuits inference
	// (TDD 5.1).
	if pr.OperatorStale {
		pr.Bucket = model.BucketStale
		pr.Action = ""
		// Stale means nothing further is expected, so a red build is moot here as
		// on the floors (TDD 4.10).
		pr.CIFailing = false
		c.applyCompanionAndPriority(ctx, &pr, model.GitHubStateOpen)
		return pr
	}

	// Unchanged-since-last-run short-circuit (TDD 4.13). All deterministic
	// inputs to the judgment have already been freshly fetched above (CIFailing
	// just normalized; UnresolvedThreads, Mergeable, ReviewRequested, and the
	// trail itself came from the acquisition pass before classification ever
	// runs) — this only ever skips the provider call, never the fetch that
	// proves nothing changed. A prior record that was itself unverified is never
	// trusted as a cache: its bucket/action/companion may already be the
	// degraded fallback, not a real judgment worth repeating forever.
	fp := fingerprint(pr)
	if old, ok := c.prior[pr.Key()]; ok && !old.Unverified && fingerprintUnchanged(pr, old.InputFingerprint) {
		cached := pr
		pr := &cached
		pr.Bucket = old.Bucket
		pr.Action = old.Action
		pr.Priority = old.Priority
		pr.Companion = old.Companion
		pr.Emoji = old.Emoji
		pr.Unverified = false
		pr.InputFingerprint = old.InputFingerprint
		// Carried forward unchanged: nothing was re-judged this run, so the
		// provenance of the carried verdict is also carried forward rather than
		// re-stamped (TDD 6.16) — obvious once stated: this row's Provider
		// value has not changed just because the run happened to execute.
		pr.Provider = old.Provider
		// Reviewer ball-holding is a hard fact, not inference (TDD 4.8a): correct
		// a value cached before this rule existed rather than perpetuating it via
		// the cache. The fingerprint includes ReviewRequested, so a genuinely
		// live request that later clears already forces a re-judge; this only
		// catches the inference-cached case where the request was never live.
		demoteReviewerAwaitingReview(pr)
		// The submitter feedback disposition is likewise a hard fact, and the
		// rule that derives it can change without any input changing (the
		// fingerprint cannot see that): re-derive it rather than perpetuating a
		// cached label, except behind a cached conflict, the harder blocker.
		if a, ok := submitterFeedbackAction(*pr); ok && pr.Bucket == model.BucketOpen && pr.Action != model.ActionConflicted {
			pr.Action = a
		}
		if pr.Bucket == model.BucketOpen && submitterAwaitingReReview(*pr) && reviewVerdictAction(pr.Action) {
			pr.Action = model.ActionAwaitingReview
		}
		// StatusChanged is computed centrally in classifyOne from the
		// prior/fresh signature diff (TDD 9.1) — this carried-forward record
		// reproduces the prior stored disposition field-for-field by
		// construction, so that diff correctly finds no change here.
		// The carried note was written under the disposition it was judged
		// with. If a deterministic rule has since moved the action, the note
		// asserts a fact the row no longer shows, so it is not carried: fall
		// through to a fresh judgment (TDD 4.13b).
		if pr.Action == old.Action {
			return *pr
		}
	}

	res := c.judge(ctx, pr, model.GitHubStateOpen)
	if res.Unverified {
		pr.Unverified = true
		pr.Bucket = model.BucketOpen
		pr.Action = model.ActionAwaitingReview // raw-flag fallback, marked not authoritative
		// A merge conflict is a hard GitHub fact, not a judgment, so it still
		// surfaces even when the model couldn't be verified: prefer it over the
		// meaningless raw-flag fallback for a submitter PR. The row stays
		// unverified because its disposition was not model-judged.
		if a, ok := submitterFeedbackAction(pr); ok {
			pr.Action = a
		}
		// A merge-blocked PR (an unmet branch-protection rule) is a hard
		// GitHub fact distinct from a conflict; checked before conflicted so
		// conflicted still wins when both somehow hold (the harder blocker,
		// same precedence as the verified path).
		if submitterMergeBlocked(pr) && !authorOwesFeedback(pr.Action) {
			pr.Action = model.ActionMergeBlocked
		}
		// A merge conflict is the harder blocker, so it wins over pending
		// review feedback when both hold (same precedence as the verified path).
		if submitterConflict(pr) {
			pr.Action = model.ActionConflicted
		}
		// A pending review request is a hard GitHub fact; surface it even when
		// the model verdict was unverified (reviewer PRs).
		if reviewerAwaiting(pr) {
			pr.Action = model.ActionAwaitingReview
		}
		// A reviewer PR with no live request must not default into our court on
		// the raw-flag fallback (TDD 4.8a): the awaiting_review fallback above is
		// meaningful only for a submitter PR. Runs after the reviewerAwaiting
		// promotion so a genuine live request is preserved.
		demoteReviewerAwaitingReview(&pr)
		// Age-threshold stale is a deterministic fact (TDD 5.2), not a model
		// judgment — it depends only on how long the PR has sat without
		// activity, which is known regardless of whether the provider produced a
		// usable verdict. So it must fire on the unverified path exactly as it
		// does on the verified one below; omitting it let a down provider empty
		// the Stale bucket entirely, since every open PR fell here and none
		// could age out (ANTI-PATTERNS #6). The !reviewerAwaiting guard mirrors
		// the verified path: a live pending request means GitHub is actively
		// asking us to act, so such a PR is not stale regardless of age. When it
		// goes stale the action is cleared (nothing is awaited) — matching the
		// verified tombstone and operator-override paths.
		if pr.Bucket == model.BucketOpen && !reviewerAwaiting(pr) && c.staleByAge(pr) {
			pr.Bucket = model.BucketStale
			pr.Action = ""
			// A stale PR's check state is moot: nothing further is expected, so
			// a red build is not work owed (TDD 4.10). Mirror the verified
			// path, which clears CIFailing on every route into the stale bucket.
			pr.CIFailing = false
		}
		pr.Priority = model.PriorityNeutral
		pr.Companion = ""
		// Neither provider produced a usable verdict, so there is no real
		// provenance to record; default deterministically to primary, the same
		// pattern as CloseReason/Priority's conservative defaults above — not
		// claiming a fallback rescue that did not happen.
		pr.Provider = model.ProviderSourcePrimary
		c.log.Warn("open classification unverified", "pr", pr.Key(), "attempts", res.Attempts, "reason", res.Err)
		// Deliberately not stamping InputFingerprint here: an unverified result
		// must never be treated as a cached judgment on a later run (TDD 4.13,
		// 4.14), and old.Unverified is already checked above regardless — but
		// leaving the field empty makes the intent explicit rather than relying
		// solely on the Unverified guard.
		// StatusChanged is computed centrally in classifyOne from the
		// prior/fresh signature diff (TDD 9.1) — an unverified PR whose
		// disposition lands where it already was does not notify, even though
		// the provider was reached; only an actual change in the signature does.
		return pr
	}

	pr.Priority = res.Response.Priority
	pr.Companion = res.Response.Companion
	pr.Emoji = res.Response.Emoji
	pr.Provider = providerSourceFor(res)

	// The response carries bucket and action as plain strings, because the legal
	// vocabulary is entity-specific (SCHEMA § Response). Parse them into the PR
	// enums here — this call site is the boundary at which a PR verdict becomes
	// typed. The provider validator already checked membership against the PR
	// vocabulary, so a parse failure here means a contract breach, not a model
	// mistake; fall back to the same raw-flag default the unverified path uses.
	respBucket, bErr := model.ParseBucket(res.Response.Bucket)
	respAction, aErr := model.ParseAction(res.Response.Action)
	if bErr != nil {
		respBucket = model.BucketOpen
	}
	if aErr != nil {
		respAction = model.ActionAwaitingReview
	}

	switch respBucket {
	case model.BucketStale:
		// Inferred tombstone (TDD 5.3).
		pr.Bucket = model.BucketStale
		pr.Action = ""
	case model.BucketOpen:
		pr.Bucket = model.BucketOpen
		pr.Action = respAction
	default:
		// The provider must not move an open PR into merged/closed buckets; the
		// floors own those. Keep it open.
		pr.Bucket = model.BucketOpen
		pr.Action = respAction
	}

	// Reviewer ball-holding is a hard GitHub fact, not an inference (TDD 4.8a):
	// demote a reviewer PR's inferred `awaiting_review` to `author_active` when
	// GitHub is not actually asking us to review, so it does not wrongly land in
	// "Awaiting Our Action". Runs before the reviewerAwaiting override below,
	// which re-promotes it only when a live pending request truly exists.
	demoteReviewerAwaitingReview(&pr)

	// Deterministic review-feedback override (submitter only). Unresolved review
	// threads are outstanding line comments the author has not answered — a hard
	// GitHub fact. It overrides model inference because an approval can coexist
	// with open comments, which reads as "conditionally approved" and wrongly
	// suggests the ball is elsewhere when it is with the author (TDD 4.9). This
	// is what puts the PR in the submitter "Action Needed" reckoning
	// (render ballWithUs).
	if a, ok := submitterFeedbackAction(pr); pr.Bucket == model.BucketOpen && ok {
		pr.Action = a
	}

	// Re-requested review override (submitter only). Once the author has asked
	// every reviewer who requested changes to review again, the next move is
	// theirs, though GitHub's decision still reads changes requested until they
	// do: a verdict resting on those reviews is out of date (TDD 4.9b). A verdict
	// that the author owes something else, such as an answer to a question asked
	// since, stands.
	if pr.Bucket == model.BucketOpen && submitterAwaitingReReview(pr) && reviewVerdictAction(pr.Action) {
		pr.Action = model.ActionAwaitingReview
	}

	// Deterministic merge-blocked override (submitter only). GitHub's own
	// mergeable_state reports "blocked" for an unmet branch-protection rule —
	// a required review, check, or signature the tool cannot see the specifics
	// of. It is a hard fact distinct from a conflict (dirty and blocked are
	// mutually exclusive states GitHub reports), so it is applied before the
	// conflicted check below: if a PR is somehow both, conflicted still wins as
	// the harder blocker.
	//
	// Unresolved review threads outrank it: "blocked" does not say whose move
	// clears the block, and a reviewer left pending alongside the block would
	// send the row to Awaiting Review, hiding concrete feedback the author
	// owes an answer to (TDD 4.7a).
	if pr.Bucket == model.BucketOpen && submitterMergeBlocked(pr) && !authorOwesFeedback(pr.Action) {
		pr.Action = model.ActionMergeBlocked
	}

	// Deterministic conflicted override (submitter only). A merge conflict is a
	// hard fact from GitHub, not an inference, and needs the author to act — so
	// it overrides whatever action the model inferred for a still-open PR the
	// operator authored. It is applied after review feedback because a conflict
	// is the harder blocker (it must be resolved before merge is even possible),
	// so it wins when both hold. It does not override stale (a stale PR's
	// conflict is moot) nor the merged/closed floors (never reach here).
	if pr.Bucket == model.BucketOpen && submitterConflict(pr) {
		pr.Action = model.ActionConflicted
	}

	// Deterministic review-requested override (reviewer only). A pending review
	// request on the operator is GitHub's authoritative "please review" signal
	// (the PR surfaced from the review-requested search), a hard fact rather
	// than an inference — so it marks the PR as awaiting our review, overriding
	// whatever the model read from the trail (e.g. an earlier changes_requested
	// the author has since addressed). This is what puts the PR in the reviewer
	// "Awaiting Our Action" table (render ballWithUs).
	if pr.Bucket == model.BucketOpen && reviewerAwaiting(pr) {
		pr.Action = model.ActionAwaitingReview
	}

	// Age-threshold stale applies to open PRs only (TDD 5.2, 5.4). It overrides
	// an open disposition when the PR has seen no activity within the threshold
	// — but a live pending review request means GitHub is actively asking us to
	// act, so such a PR is not stale regardless of age.
	if pr.Bucket == model.BucketOpen && !reviewerAwaiting(pr) && c.staleByAge(pr) {
		pr.Bucket = model.BucketStale
		pr.Action = ""
	}

	// A stale PR's check state is moot for the same reason a settled one's is:
	// nothing further is expected to happen, so flagging a red build as work
	// owed would contradict the bucket (TDD 4.10). This runs after every path
	// that can reach the stale bucket — the inferred tombstone above and the
	// age threshold here.
	if pr.Bucket == model.BucketStale {
		pr.CIFailing = false
	}

	// Stamp the fingerprint of the inputs that produced this judgment, so a
	// later run can detect "unchanged" and skip the provider call (TDD 4.13).
	pr.InputFingerprint = fp
	// StatusChanged is computed centrally in classifyOne from the prior/fresh
	// signature diff (TDD 9.1) — landing in Stale this run changes the bucket
	// component of the signature, so a genuine Open→Stale move notifies (the
	// operator wants to know a PR just went quiet), as does any within-bucket
	// disposition change the old bucket-only rule missed (TDD 9.2).
	return pr
}

// classifyCarried keeps the stored verdict of a live PR acquisition did not
// crawl this run (not due under the revisit schedule, or culled by the per-run
// cap). It has no fresh trail, so neither the provider nor the trail-derived
// overrides run; only age-threshold stale is re-evaluated, since that depends on
// time alone and an idle PR must still go stale on schedule (TDD 5.2).
func (c *Classifier) classifyCarried(pr model.PR) model.PR {
	if pr.Bucket == model.BucketOpen && !reviewerAwaiting(pr) && c.staleByAge(pr) {
		pr.Bucket = model.BucketStale
		pr.Action = ""
		pr.CIFailing = false
		// The stored note was written for a live PR and, with no trail to
		// re-judge from, cannot be trusted to still describe a stale one: drop
		// it rather than let it contradict the cleared disposition (TDD 4.13b).
		pr.Companion = ""
		pr.Emoji = ""
	}
	return pr
}

// reviewerAwaiting reports whether pr is a reviewer PR with a pending review
// request on the operator — the deterministic condition (a live GitHub fact)
// for treating it as awaiting our action.
func reviewerAwaiting(pr model.PR) bool {
	return pr.Role == model.RoleReviewer && pr.ReviewRequested
}

// demoteReviewerAwaitingReview enforces TDD 4.8a: an open reviewer PR whose
// action is `awaiting_review` but which has no live pending review request must
// not sit in the operator's court, because "the ball is with us" for a reviewer
// is a hard GitHub fact (a pending request), not a value a model may infer. It
// is demoted to `author_active` (the author owes the next move) so it renders
// under "Open — Review Submitted". A PR that genuinely has a live request is
// left alone here and (re-)promoted by the reviewerAwaiting override. Applied on
// every path that can set a reviewer PR's action: the verified judgment, the
// unverified fallback, and the carried-forward cache.
func demoteReviewerAwaitingReview(pr *model.PR) {
	if pr.Bucket == model.BucketOpen && pr.Role == model.RoleReviewer &&
		pr.Action == model.ActionAwaitingReview && !reviewerAwaiting(*pr) {
		pr.Action = model.ActionAuthorActive
	}
}

// authorOwesFeedback reports whether a is an action that already says the
// author owes the next move to reviewers — feedback to answer, changes to make,
// or a question the model read as awaiting the author — which the merge-blocked
// override must not replace (TDD 4.7a): "blocked" does not say whose move it is,
// and a still-pending reviewer would otherwise bury the row under Awaiting
// Review.
func authorOwesFeedback(a model.Action) bool {
	return a == model.ActionReviewFeedback || a == model.ActionChangesRequested ||
		a == model.ActionAuthorActive
}

// submitterFeedbackAction returns the deterministic action for a submitter PR
// that owes reviewers a reply: review_feedback while unresolved threads exist,
// else changes_requested for a standing changes-requested verdict with every
// thread resolved. The two are kept apart so the rendered note never claims
// unresolved feedback that does not exist.
func submitterFeedbackAction(pr model.PR) (model.Action, bool) {
	switch {
	case pr.Role != model.RoleSubmitter:
		return "", false
	case pr.UnresolvedThreads > 0:
		return model.ActionReviewFeedback, true
	case pr.ChangesRequested:
		return model.ActionChangesRequested, true
	}
	return "", false
}

// submitterAwaitingReReview reports whether pr is a submitter-authored PR
// whose changes-requested verdicts all await a re-review the author asked for,
// with no review thread left unresolved (TDD 4.9b).
func submitterAwaitingReReview(pr model.PR) bool {
	return pr.Role == model.RoleSubmitter && pr.ReReviewRequested && pr.UnresolvedThreads == 0
}

// reviewVerdictAction reports whether a is an action that rests on reviewers'
// verdicts alone: feedback to answer or changes to make.
func reviewVerdictAction(a model.Action) bool {
	return a == model.ActionReviewFeedback || a == model.ActionChangesRequested
}

// submitterCIFailing reports whether pr is a submitter-authored PR whose head
// commit has failing checks. Submitter-scoped for the same reason as the other
// deterministic predicates: another author's broken build is not the operator's to
// fix. Unlike them it drives a *flag* rather than the action, because CI state is
// orthogonal to review state (TDD 4.10, 4.11).
func submitterCIFailing(pr model.PR) bool {
	return pr.Role == model.RoleSubmitter && pr.CIFailing
}

// submitterConflict reports whether pr is a submitter-authored PR that GitHub
// reports as conflicting with its base branch. This is the deterministic
// condition for the conflicted action: a hard fact, submitter-scoped (a
// conflict on a PR the operator only reviews is not the operator's to fix), and
// only meaningful while Mergeable is known (nil = GitHub had not computed it).
func submitterConflict(pr model.PR) bool {
	return pr.Role == model.RoleSubmitter && pr.Mergeable != nil && !*pr.Mergeable
}

// submitterMergeBlocked reports whether pr is a submitter-authored PR GitHub
// reports as mergeable_state "blocked": an unmet branch-protection requirement
// is preventing merge, distinct from a conflict (TDD 4.7a). Submitter-scoped
// for the same reason as submitterConflict — the block is not the reviewer's
// to clear.
func submitterMergeBlocked(pr model.PR) bool {
	return pr.Role == model.RoleSubmitter && pr.MergeableState == "blocked"
}

// fingerprint hashes every deterministic input to an open PR's judgment: the
// most recent trail event (its timestamp, kind, and text — not the whole
// trail, since only the latest authoritative event governs classification per
// TDD 4.4), CIFailing, UnresolvedThreads, Mergeable, and ReviewRequested. Two
// calls with the same inputs always produce the same fingerprint, so comparing
// it against a prior stored value detects "nothing worth re-judging happened"
// without trusting any single field (e.g. LastActivity) as a proxy — live
// GitHub data showed a full CI check-run cycle can complete without moving a
// PR's own last-modified signal (TDD 4.13). The result is opaque; it has no
// meaning beyond equality comparison.
func fingerprint(pr model.PR) string {
	return fingerprintWith(pr, pr.Mergeable, pr.MergeableState)
}

// fingerprintWith computes fingerprint's hash with the mergeability reading
// replaced by the given one, leaving every other input as pr carries it.
func fingerprintWith(pr model.PR, mergeableFlag *bool, state string) string {
	var last model.Event
	if n := len(pr.Events); n > 0 {
		last = pr.Events[n-1]
	}
	mergeable := "unknown"
	if mergeableFlag != nil {
		if *mergeableFlag {
			mergeable = "true"
		} else {
			mergeable = "false"
		}
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%t|%d|%s|%s|%t",
		last.Timestamp.UTC().Format(time.RFC3339Nano), last.Kind, last.Text,
		pr.CIFailing, pr.UnresolvedThreads, mergeable, state, pr.ReviewRequested)
	// Appended only when set, so every PR without a standing changes-requested
	// verdict keeps its existing fingerprint and is not needlessly re-judged.
	// Identity of the open threads, not just their count: a same-count swap
	// must change the fingerprint. Sorted copy so order never matters.
	if len(pr.UnresolvedThreadIDs) > 0 {
		ids := append([]string(nil), pr.UnresolvedThreadIDs...)
		sort.Strings(ids)
		fmt.Fprint(h, "|threads:", strings.Join(ids, ","))
	}
	if pr.ChangesRequested {
		fmt.Fprint(h, "|changes_requested")
	}
	if pr.ReReviewRequested {
		fmt.Fprint(h, "|re_review_requested")
	}
	// A blocked submitter PR once had the model's verdict discarded by the
	// merge-blocked override, so its cached action cannot be trusted; this
	// one-time salt re-judges it under the current precedence, then is stable.
	if pr.Role == model.RoleSubmitter && state == "blocked" {
		fmt.Fprint(h, "|blocked-precedence-v2")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// mergeableStateUnknown is the mergeable_state GitHub reports while it is still
// computing mergeability, which it does lazily and not on every fetch.
const mergeableStateUnknown = "unknown"

// knownMergeableStates are the mergeable_state values GitHub reports once it has
// finished computing mergeability.
var knownMergeableStates = []string{"clean", "unstable", "blocked", "behind", "dirty", "draft", "has_hooks"}

// mergeabilityKnown reports whether pr carries a finished mergeability reading.
func mergeabilityKnown(pr model.PR) bool {
	return pr.Mergeable != nil && pr.MergeableState != mergeableStateUnknown
}

// fingerprintUnchanged reports whether pr's deterministic inputs match the ones
// stored fingerprint stored was computed from (TDD 4.13). A fetch that returned
// no finished mergeability reading says nothing about mergeability, so it must
// not count as a change (TDD 4.13a): such a PR matches when stored was computed
// from the same other inputs under any finished reading, or under the same
// unfinished one. A finished reading is compared strictly, so a stored value
// taken while GitHub was still computing never masks a real reading.
func fingerprintUnchanged(pr model.PR, stored string) bool {
	if stored == "" {
		return false
	}
	if stored == fingerprint(pr) {
		return true
	}
	if mergeabilityKnown(pr) {
		return false
	}
	for _, flag := range []bool{true, false} {
		for _, state := range knownMergeableStates {
			f := flag
			if stored == fingerprintWith(pr, &f, state) {
				return true
			}
		}
	}
	return false
}

// staleByAge reports whether the PR has had no activity within the configured
// threshold (TDD 5.2).
func (c *Classifier) staleByAge(pr model.PR) bool {
	last := pr.LastActivity
	if last.IsZero() {
		last = pr.Created
	}
	return c.now().Sub(last) >= c.cfg.StaleAgeThreshold
}

// applyCompanionAndPriority consults the provider for a note and priority on a
// PR whose bucket is already fixed (merged, or operator-stale). Failure yields a
// neutral, note-less result rather than blocking; it does not mark the row
// unverified because the authoritative bucket is a hard fact, not a judgment.
func (c *Classifier) applyCompanionAndPriority(ctx context.Context, pr *model.PR, state model.GitHubState) {
	res := c.judge(ctx, *pr, state)
	if res.Unverified {
		pr.Priority = model.PriorityNeutral
		pr.Companion = ""
		pr.Emoji = ""
		// Neither provider produced a usable verdict; same deterministic
		// default used everywhere else on an unverified/skipped path.
		pr.Provider = model.ProviderSourcePrimary
		return
	}
	pr.Priority = res.Response.Priority
	pr.Companion = res.Response.Companion
	pr.Emoji = res.Response.Emoji
	pr.Provider = providerSourceFor(res)
}

// providerSourceFor translates a Result's FromFallback flag into the typed
// ProviderSource persisted on a PR or issue (TDD 6.16). Shared by every
// successful-judgment call site in this package so the translation happens in
// exactly one place.
func providerSourceFor(res provider.Result) model.ProviderSource {
	if res.FromFallback {
		return model.ProviderSourceFallback
	}
	return model.ProviderSourcePrimary
}

// judge builds the provider request and runs the bounded, self-correcting retry
// loop (TDD 6.4, 6.5).
func (c *Classifier) judge(ctx context.Context, pr model.PR, state model.GitHubState) provider.Result {
	req := provider.Request{
		Entity:      provider.EntityPR,
		Repo:        pr.Repo,
		Number:      pr.Number,
		Role:        string(pr.Role),
		Operator:    c.operator,
		State:       string(state),
		Events:      provider.CompactEvents(pr.Events),
		Constraints: provider.ConstraintsFrom(c.cfg.CompanionWordsMin, c.cfg.CompanionWordsMax),
	}
	return provider.Judge(ctx, c.prov, c.fallback, req, c.cfg.LLMRetryCap, c.cfg.ProviderTimeout, c.cfg.FallbackProviderTimeout, c.log)
}

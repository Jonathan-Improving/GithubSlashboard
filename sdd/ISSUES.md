# Known Issues

| ID | Issue | Severity |
|----|-------|----------|
| C | The CI-failing flag counts any failing check, not just required ones | Low |
| D | An inferred note can outlive the fact it asserts | Medium |
| E | The unchanged-input fingerprint cannot see a same-count thread swap | Low |
| F | A newly pinned PR produces no notification on its first appearance | Low |
| G | There is no cap on the length of event text sent to the model | Medium |
| H | A single GitHub 5xx or DNS failure aborts the whole run | Medium |
| I | A terminal PR stored unverified is never re-judged | Low |
| J | A PR blocked only by a missing required review is placed as the author's move | Medium |
| K | A review thread the author has replied to as mitigated still counts as the author's move | Medium |
| L | An assigned issue awaiting the operator is not set apart in a table of its own | Low |

## C. The CI-failing flag counts any failing check, not just required ones

**Severity**: Low (it over-reports rather than under-reports, so no failing build is
ever missed; the cost is an occasional row flagged for a check that would not block
a merge)

The deterministic CI-failing flag (TDD 4.10) is derived from the head commit's
check-runs, treating any conclusion of failure, timed_out, action_required, or
startup_failure as failing. It does not distinguish a **required** check from an
advisory one, because the check-runs response does not say which are required —
that is branch-protection configuration, a separate API call per repository.

So a repository with an optional linter, a nightly benchmark, or an experimental
matrix leg that fails routinely will show its PRs flagged even though the failure
does not block merging. The row is not wrong about the build, but it overstates the
consequence.

**Mitigation options**:
- Fetch branch protection per repository and intersect the failing set with the
  required contexts. Most accurate; costs one extra call per distinct repository
  (cacheable within a run, since the required set is per-branch not per-PR) and
  needs a token permitted to read protection settings, which a read-only token on a
  repository the operator does not administer may not be.
- Approximate with `mergeable_state`: GitHub reports `blocked` when required checks
  have not succeeded. Cheap, since it is already in the PR payload, but conflates
  several causes (missing approvals, out-of-date branch) and so is not a clean
  signal for CI specifically.
- Accept it: over-reporting a red build is the safe direction for a dashboard whose
  purpose is to stop failures being overlooked.

## D. An inferred note can outlive the fact it asserts

**Severity**: Medium (a row can read as self-contradictory — a cleared status
alongside prose still asserting the problem — and the reader has no way to tell
which half is current)

Deterministic facts are re-derived from GitHub on every run, so they self-correct:
when a build goes green the CI-failing flag clears itself, and when review threads
are resolved the review-feedback action clears itself. The model's **companion
note** has no such guarantee. It is prose written once from the event trail, and it
persists until a later run happens to produce different prose.

The two therefore drift. A note reading "CI failing, author must fix tests" can
survive on a row whose flag has already cleared, and nothing reconciles them. The
window is usually short, because a run that re-derives the fact normally re-judges
the note in the same pass — but not always: if classification falls to `unverified`
(TDD 6.4), or if floor notes are skipped, the fact updates while the prose does not.

This is the same shape as an earlier defect in which a note kept reporting a linker
error the trail had long since superseded; that instance was addressed by feeding CI
state into the trail, which improves the model's *input* but does not make its
*output* self-correcting.

**Mitigation options**:
- Have the renderer suppress or qualify note text that contradicts a deterministic
  flag. Reliable only for phrasings the renderer can recognize, so it is pattern
  matching on prose — brittle by nature.
- Record the head SHA (or the trail's last-event timestamp) that a note was inferred
  from, and mark the note stale in the render when the current value differs. Honest
  and self-maintaining, at the cost of one persisted field and a visible "note may
  be out of date" state.
- Re-judge unconditionally whenever a deterministic fact changes between runs,
  rather than relying on the ordinary refresh. Closes the window but spends model
  calls precisely on the rows that change most often.
- Accept it: the refresh interval bounds the drift, and the deterministic marks are
  the authoritative half of the row.

This is now also exposed one step further: the notification hook (TDD § 9) puts a
changed item's `companion` directly in the JSON payload it hands to a human-facing
integration (SCHEMA § Notification hook `change.companion`). A row is only ever in
the hook's payload the run its judgment was freshly produced, so the note there is
always as fresh as this issue's window already bounds elsewhere — the hook does not
widen the drift window, but it does put the same possibly-stale text in front of the
operator a second place (a toast) rather than only the status document.

## E. The unchanged-input fingerprint cannot see a same-count thread swap

**Severity**: Low (requires two independent events to land in the same run with no
other trail activity in between; the count itself is always caught)

The unchanged-input fingerprint (TDD 4.13) includes `UnresolvedThreads` as a count,
not as the identity of which threads are open. A run in which one thread is
resolved and a different one is newly opened, with the count landing on the same
number and no other trail event in between, would fingerprint identically to the
prior run and be skipped — even though which comment the author must answer has
changed.

In practice this is narrower than it first appears: opening a new review thread is
itself a comment event, which changes the "most recent trail event" component of
the fingerprint and would already force a re-judgment. The gap is real only when
the swap produces no trail event of its own in the same run, which live probing
during this feature's development could not produce or confirm a concrete case
for — the review-thread-resolution GraphQL query was found to have no accompanying
timeline entry, but every resolution observed also carried a comment.

**Mitigation options**:
- Fold the resolved thread-node IDs (not just the count) into the fingerprint via
  the GraphQL review-threads query already being made (TDD 1.6, `collectReviewThreads`
  equivalent). Closes the gap fully; costs nothing extra since the query already
  runs.
- Accept it: the scenario requires a same-run count coincidence with no other
  qualifying trail activity, which is narrower than most of the other known
  limitations in this document.

## F. A newly pinned PR produces no notification on its first appearance

**Severity**: Low (intended behavior, consistent with every other first-seen
item; surfaced only as a one-time expectation mismatch — the operator looked for
a notification about a freshly pinned PR and found none)

When a PR is pinned and then crawled for the first time, it is a first-seen item:
there is no prior stored record to diff its status against. The notification hook
deliberately excludes first-seen items (TDD § 9; SCHEMA § Notification hook — "a
first-seen item never appears, since there is nothing to diff against"), so a
newly pinned PR does not trigger a notification when it first lands in the
dashboard, exactly as a newly discovered authored/review-requested PR does not.
It will notify normally on its next status change (a bucket move, a review
request, a build going red, a merge, and so on).

This is not a defect — it is the same first-seen rule applied uniformly. It is
recorded here only because pinning is an *explicit operator action* whose
immediate effect a reader may reasonably expect to be announced, unlike a PR that
simply appears from a search. The pin's effect is instead confirmed by the PR
appearing in the rendered document (with its 📌 marker), not by a toast.

**Mitigation options**:
- Treat a first crawl of a pinned PR as notification-worthy, distinct from an
  ordinary first-seen item — the pin is an explicit signal of interest, so its
  first landing arguably *is* news. Costs a small carve-out in the first-seen
  exclusion, keyed on the presence of a matching `!pinned-pr`.
- Accept it: the rendered document is the record of what is tracked, and the
  pin/unpin command already reports success at the CLI, so the operator has
  immediate confirmation the pin took without needing a toast.

## G. There is no cap on the length of event text sent to the model

**Severity**: Medium (a cost and quota risk, not a correctness risk)

Each comment and review body in an item's event trail is sent to the model in
full. The trail is compacted first (HTML converted to Markdown, review-bot
boilerplate and decoration removed, TDD 6.19), which shrinks a typical bot-heavy
trail by roughly two thirds, but a single event is still never cut to a length.
A person's long review, a pasted log or a very large bot finding is passed
through whole, so one unusually large event can make that item's judgment cost
many times the average, and a PR with many such events can approach the model's
context window. The session harness bills every model request in a turn for the
whole trail again, so the trail's size is counted roughly twice per judgment.

Measured on the captured trails when compaction was added: a person's review
reached about 14,000 characters after compaction, and the mean compacted trail
was roughly 20,000 characters. Nothing bounds either figure.

**Mitigation options**:
- Cap each event's text, with a smaller limit for bot authors than for people, and
  mark the cut so the model knows the text is partial. Cheapest and most
  predictable; risks cutting a decisive line near the end of a long human comment.
- Cap the whole trail by dropping or shortening the oldest events first, since the
  latest authoritative event governs (TDD 4.4). Keeps recent detail intact; loses
  history the model may need to tell whose court the ball is in.
- Accept it: after compaction the average cost is low, and a cap that cuts real
  review text is a correctness risk the operator may prefer to avoid.

## H. A single GitHub 5xx or DNS failure aborts the whole run

**Severity**: Medium (the dashboard goes stale until the next scheduled run; seen
live as four aborted runs from one DNS outage and three 502/503 responses)

Acquisition returns on the first error from any per-PR fetch, so one transient
GitHub failure discards a run that had already crawled most of the tracked set.
Nothing is lost permanently — the next run retries — but a flapping GitHub can
leave the dashboard stale for hours.

**Mitigation options**:
- Retry a failed GitHub call a bounded number of times with backoff before
  failing the run.
- Skip the failing PR, carry its prior record forward, and log it, so one bad
  fetch costs one row's freshness instead of the whole run.

## I. A terminal PR stored unverified is never re-judged

**Severity**: Low (latent; no such record exists today)

A merged or closed PR already in the store is carried forward without a crawl
(TDD 1.5). If its judgment ever failed and it was stored unverified, the carry
keeps that row's missing note forever; only a deliberate deep run re-judges it.

**Mitigation options**:
- Exclude unverified terminal records from the carry-forward so the next ordinary
  run re-crawls and re-judges them.
- Accept it: terminal PRs are settled facts and the deep run is the repair path.

## J. A PR blocked only by a missing required review is placed as the author's move

**Severity**: Medium (it puts a PR in Awaiting Our Action that the operator cannot
advance, and the false entries are likeliest on the upstream projects the operator
contributes to)

A merge-blocked submitter PR with no reviewer pending counts as the author's move
(TDD 4.7a), on the reasoning that a block with nobody asked to review must be
something the author clears: a missing signature, a required check. But GitHub
also reports a PR as blocked when its only unmet rule is a required approving
review, and on an upstream repository the author often cannot request reviewers
at all. Then GitHub's review decision reads review-required, nobody is pending,
and the PR lands in Awaiting Our Action though only a maintainer can move it
(observed on `BerriAI/litellm#43882`, whose own inferred note says it still needs
a first review from a maintainer).

The likely fix is to place a merge-blocked PR whose review decision is
review-required as awaiting review, whether or not a reviewer is pending. The
review decision is read each run but not persisted, so a skipped PR's placement
would need it stored, as `pending_reviewers` is (TDD 1.28).

## K. A review thread the author has replied to as mitigated still counts as the author's move

**Severity**: Medium (it keeps PRs in Awaiting Our Action that are waiting on the
reviewer, which is the table the operator trusts to mean "your move")

A reviewer leaves soft requests for changes, the author accepts and makes them and
replies on each thread saying so, and the reviewer has not yet come back to
re-review. Reviewers conventionally resolve their own threads when they re-review,
so those threads stay unresolved, and the ball is with the reviewer. The tool
cannot tell this from feedback nobody has answered: a submitter PR with any
unresolved thread is placed as the author's move (TDD 4.9), and the model judging
the trail sees only a count and summary of unresolved threads, never whether the
author has since replied. The batched thread read takes only the first comment of
each thread (`comments(first:1)`), so a reply is not acquired at all.

The one existing way out is a re-review request, which hands the move back to the
reviewer (TDD 4.9b); an author who replies without re-requesting stays stuck.

**Mitigation options**:
- Read the last comment of each thread as well as the first, and treat a thread
  whose most recent comment is the author's as answered: not the author's move,
  though still unresolved. Deterministic, and consistent with how 4.9b reads the
  trail.
- Pass the thread's replies to the model and let it judge whether the reply claims
  the feedback was addressed. Catches a reply that asks a question instead, at the
  cost of a judgment where a fact is available (the last speaker).
- Accept it: the reviewer re-requesting review is the intended signal.

## L. An assigned issue awaiting the operator is not set apart in a table of its own

**Severity**: Low (an improvement: the information is on the page, but the operator
has to scan for it)

PRs have an Awaiting Our Action table, so the ones the operator owes a move on
stand apart from the ones waiting on someone else. Issues have no equivalent: an
assigned issue whose Action is Awaiting us sits in the Assigned table beside issues
waiting on others, distinguishable only by its Action cell. An assignment is an
explicit ask of the operator (TDD 8.10), so these are the issues most worth
surfacing.

**Mitigation options**:
- Split the Assigned issues into an Awaiting Our Action table, with the same
  purpose and placement as the PR one, for those whose Action is Awaiting us, and
  leave the rest in Assigned. Matches the request; the Summary counts would follow.
- Do the same for authored and participating issues whose Action is Awaiting us.
  Broader, and a participating issue was never an ask of the operator, so it may
  add noise.

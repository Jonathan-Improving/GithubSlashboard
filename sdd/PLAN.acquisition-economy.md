# Plan: Acquisition economy

Open questions for the operator are inline as `{>> ... <<}` annotations.

## Problem

A successful run sends roughly 500 GitHub requests (estimate, not measured: the
log records no request count). About 84 non-terminal PRs each cost at least six
calls (PR, comments, reviews, timeline, CI check-runs, GraphQL review threads);
the rest is searches and the issue crawl. At up to 21 runs a day this keeps the
account near GitHub's secondary limit, and the broad `reviewed-by` search
intermittently times out server-side. Either failure aborts the run (TDD 1.2,
1.2a) and leaves the dashboard stale. The throttle wait and incomplete-search
retry already delivered treat the symptom; this plan reduces the load itself.

### Root cause

- Every non-terminal item is fully re-crawled every run, however long it has sat
  idle. Only terminal PRs are skipped (TDD 1.5). 28 of the 84 crawled PRs are
  stale reviewer PRs, about a third of the crawl.
- Each PR is read through six separate calls where one batched query could do.
- The `reviewed-by` search has no state filter, so it spans the operator's whole
  review history on every run.

## Possible approaches

### ✅ 0. Measure first: count requests per run

Log, at the end of every run (including an aborted one), requests sent by kind
(search, per-PR read, GraphQL, issue read), throttle waits, and the remaining
quota GitHub reports in its response headers. Every later approach is judged
against this number, and it settles whether the ~500 estimate is right.

### ✅ 1. Move searches and per-item reads to GraphQL

**Scope widened after measuring.** With 2 and 5 live, a steady run sends about
40 requests and the remaining throttle waits (a 1-minute 403 per wait) land on
the ~9 REST searches, not the per-item reads. So both move to GraphQL, which
draws on its own point budget:

- **Searches**: each tracked-item search runs as a paged GraphQL `search`. It has
  no `incomplete_results` flag, so a page set whose node count falls short of the
  reported `issueCount` is treated as incomplete (same retry, then abort, as
  TDD 1.2a). A GraphQL search that errors falls back to the REST search for that
  query, logged.
- **Reads**: due items are fetched in aliased batches (configurable size), one
  query returning each PR's state, mergeability, pending reviewers, comments,
  reviews, timeline, CI check-runs on the head, review threads and decision;
  issues likewise without the PR facts. An item whose batch fails, whose alias
  comes back null, or with more than one page of any connection, is re-read
  through the REST path; GraphQL is never all-or-nothing for a run.
- Pins and unlisted-PR recovery stay on REST (few items, 404 handling).
- A bot author's login gains the `[bot]` suffix REST reports, so trail authors
  stay identical.
- Batch size 0 keeps reads on REST; a search switch keeps searches on REST.

### ✅ 2. Skip unchanged items: activity gate plus idle-age revisit schedule

Two conditions together decide whether a non-terminal item is crawled this run.

**Activity gate.** Every search result already carries the item's `updated_at`.
If that is no later than the moment the item was last crawled, nothing GitHub
stamps with activity has happened since, and the crawl can be skipped. This needs
only the new persisted property below, not a stored copy of `updated_at`.

**Revisit schedule.** Some inputs change without bumping `updated_at` (CI
outcome, mergeability when the base branch moves). So an unchanged item is still
revisited, at an interval that grows with how long it has been idle:

```
interval = clamp(factor × idle_age, min_interval, max_interval)
idle_age = now − last activity
```

With factor 1/12 (about 0.083, so a day of idleness earns a 2-hour interval) and
a 7-day maximum interval (illustrative defaults):

| Idle for | Revisited at most every |
|---|---|
| 2 hours | every run (below the minimum interval) |
| 1 day | 2 hours |
| 3 days | 6 hours |
| 7 days | 14 hours |
| 15 days | 30 hours |
| 30 days | 2.5 days |
| 45 days | 3.75 days |
| 120 days | 7 days (maximum interval; it binds from 84 days of idleness) |

An item that stays idle is crawled a number of times that grows with the
*logarithm* of its idle age, which is the shape you described. Proportional-to-age
is also stateless: no consecutive-miss counter, it resets itself the moment
activity moves `last activity`, and changing the factor takes effect at once.
The classic alternative, multiplying the interval after each unchanged poll, is
equivalent in shape but needs a counter persisted per item.

**New persisted property: `last_queried`** — when the item was last successfully
crawled (the moment the crawl began, so activity during the crawl is never
missed). Written only on a successful crawl; an aborted run leaves the store
untouched (TDD 2.4). It is optional in the store: an item without it is crawled.

A skipped item is carried forward like a terminal one, but must still be
re-evaluated for stale determination by age (TDD 5), so an open item can
cross into stale without a crawl.

**Decided.** The maximum interval is set per role: submitter PRs drift through CI
and mergeability and want a short one, reviewer PRs essentially do not and can
have a long one. Issues are in scope with their own, separate settings (factor,
minimum and maximum interval); search results carry `updated_at` for them too.

**Research check.** The model behind this rule is Cho and Garcia-Molina's work on
web-crawler refresh ([Effective page refresh policies for Web crawlers, ACM TODS
2003](https://www.springerprofessional.de/doi/10.1145/958942.958945)), which
models page changes as a Poisson process. Revisiting in proportion to an
estimated change rate, with idle age standing in as the estimate, is their
*proportional* policy, and secondary sources report that it does worse on average
freshness than a *uniform* one, with the optimum in between and the estimator
coupled to the revisit rate (found via search summaries, not the paper's text).
So the rule is a heuristic and not a derived optimum. The maximum interval pulls
the idlest items back toward uniform revisiting, which is the direction the
literature favours; the back-off factor is the knob to tune once the counter has
data. The estimator paper (*Estimating frequency of change*, ACM TOIT 2003) was
not readable here and has not been checked.

### ✅ 2a. Cap how many items one run may crawl

Approach 2 decides which items are *due*; this decides how many of them a run
may actually crawl. If more are due than the configured per-run cap allows, the
excess is culled, most idle first, and those items are carried forward unchanged
(their `last_queried` does not move, so they are simply due again next run).
A run's request volume is then bounded by the cap whatever the due set is:
roughly six requests per item today, fewer once approach 1 lands.

Ranking for the cull, best kept first:
1. Items with activity since they were last crawled (the activity gate fired),
   because something has actually changed there.
2. Remaining due items, least idle first.

A deliberate deep run (1.5) ignores the cap.

Caps are set separately for PRs and for issues.

**Decided.** A cap of 0 means no cap: every due item is crawled.

### ✅ 2b. Reserve a share of the cap for the most overdue items

**The hazard.** Culling idlest-first means that on any run where the due set
exceeds the cap, the idlest items lose. If that is every run, they are never
crawled, and the cap becomes a permanent blind spot.

**The remedy.** A culled item keeps its old `last_queried`, so the time it is
overdue only grows. Rank by **overdue-ness**, `(now − last_queried) ÷ interval`:
the number of its own revisit intervals an item has waited (1.0 = just became due;
never crawled = infinite). Reserve a configured share of the cap (default 20%)
for the highest overdue-ness among *all* due items, and give the rest of the cap
to the ranking in 2a. A ratio, not raw age, so a 120-day-idle item does not
permanently outrank a 3-day-idle one for being older.

The cap stays hard, and no due item waits longer than about ⌈D ÷ R⌉ runs (D due
items, R reserved slots). With a cap of 60 and the 20% share, a backlog of 100
clears in under 9 runs, about 4 hours at the 30-minute cadence. The first run after
deployment, when nothing has a `last_queried`, drains in batches the same way. The
20% default is a guess, not derived from anything; tune it with the counter.

Rejected: ❌ a promotion tier for items past an overdue threshold (the promoted set
can exceed the cap during a backlog and needs an overflow rule), and ❌ a max-age
exemption from the cull (the cap stops being a cap).

### ✅ 3. Skip calls whose output the reviewer judgment does not use (scope pending investigation)

Deterministic classification reads CI outcome, mergeability, unresolved threads
and changes-requested only for **submitter** PRs (`classify.go`: the
`submitterCIFailing`, mergeable, and `submitterFeedbackAction` gates). For a
reviewer PR those fetches feed only the *trail the model reads*: the CI event, the
thread summary, and the review decision (TDD 1.6 note: they distinguish "approved
and done" from "approved with comments open"). So the saving, up to two calls on
about 33 PRs, is real only if dropping them does not change the model's verdict
on reviewer PRs.

**Investigation to run before building:** re-judge a sample of reviewer PRs
with those events withheld and compare verdicts with the stored ones. If they
match, drop the calls; if the thread or decision events matter, keep those and
drop only CI, or none.

### ❌ 4. Conditional requests (ETag, 304)

Investigated. GitHub's documentation says a 304 response to a conditional request
does not count against the **primary** rate limit, and says nothing equivalent for
secondary limits; a user report in GitHub's docs issue tracker says an ETag is
tied to the token that fetched it. It also does not reduce requests, only quota
charged, and needs a cache persisted between one-shot runs (a new dependency or
about a hundred hand-written lines). The primary quota is not what fails:
about 500 requests × 2 runs an hour is far below 5,000 an hour. Parked: revisit
only if the counter shows quota pressure.

### ✅ 5. Narrow the `reviewed-by` search

**What it is.** `reviewed-by:me` returns every PR you have ever reviewed, merged
and closed included (the store holds 93 reviewer rows already merged or closed),
paged 100 at a time. It is the most expensive query of the run and the likeliest
source of the incomplete-results timeouts. Adding `is:open` would list only the
still-open ones, a single cheap page. Terminal PRs are already carried forward
from the store, so they don't need re-listing.

**What the narrowing would break, and the repair.**
1. A PR that was open last run and has since merged or closed no longer appears
   in `is:open`. It would silently vanish, or stay "open" forever. Repair: any PR
   the store records as open but the narrowed search did not return is fetched
   individually (one request each) to learn its new state.
2. Role self-correction for terminal PRs (ANTI-PATTERNS #11) re-derives the role
   from the searches every run. A narrowed search would stop correcting a terminal
   PR's role. The `author:` search still covers submitter PRs.

**Pros**: removes the heaviest search; far fewer timeouts. **Cons**: adds the
per-PR repair path; weakens a self-correction.
**Mechanism (confirmed).** Search only open PRs. Subtract that result from the
store's register of open items; what remains are candidates that may have closed
or merged, and each is checked individually.

**Second break, in plain terms.** A PR's role is not stored once and trusted: each
run re-derives it from which searches list the PR (`author:` gives submitter;
`review-requested:` and `reviewed-by:` give reviewer; submitter wins if both).
ANTI-PATTERNS #11 is why: one timed-out `author:` search once left an authored PR
stored as reviewer, and the next run's complete searches repaired it. The repair
only happens if a search lists the PR. Terminal PRs are today listed by
`reviewed-by:` (all history), so their roles are re-checked every run. With
`reviewed-by:` narrowed to `is:open`, a merged reviewer PR appears in *no* search
any more, so its stored role is simply kept and never re-checked.

That loses little. An authored PR wrongly stored as reviewer is still listed by
the unfiltered `author:` search and still corrects itself, and an incomplete
`author:` search now aborts the run instead of writing the wrong role (1.2a). What
is lost is only the re-check of a PR stored as reviewer that really is one.

**A requirement this exposes.** Today the store keeps only what a run fetched, so
a PR no search lists is dropped. That cull exists for PRs that fall out of scope
(a withdrawn review request, lost access), not because GitHub deletes PRs. A
narrowed search would drop every merged and closed reviewer PR for the wrong
reason, so the run carries **terminal** records forward from the store explicitly.
Non-terminal PRs that no search lists are still dropped, as today.

**Decided.** Losing the role re-check for terminal reviewer PRs is acceptable.

## Recommendation

Build in this order: **0** (so there is a number), then **2** with **2a/2b** (the
largest saving for the smallest risk, aimed at exactly what is failing, and the
per-run cap that bounds a run whatever happens), then **5** and
the **3** investigation, then **1** last as its own project. Re-measure after
each; stop when the run is comfortably inside the limit.

**Delivered:** 0, 2, 2a, 2b and 5. Defaults: factor 1/12 for PRs and
issues, minimum interval 0, maximum 12 hours for authored PRs and 7 days for
reviewed PRs and issues, no crawl cap, 20% reserve. A pinned PR that no search
lists has no `updated_at` to gate on, so it is still crawled every run.
Approach 1 then delivered as widened above, with the GraphQL search on and a
batch size of 10 by default.

**Open:** an observation period of some weeks for long-tail gaps before this
plan retires; the per-item audit trail below; the approach 3 investigation.

- **First accuracy check** (day one, full re-crawl compared with the live store
  over 85 live items): no bucket, action, priority, close reason or role
  differed. It found one gap, since fixed: the pending-reviewer fact that places
  a merge-blocked submitter PR was not persisted, so a skipped PR could sit in
  the wrong section (TDD 1.28).
- **Per-item audit trail (proposed).** The log records only per-run counts. For
  forensics, log one line per live item per run: crawled or skipped and why
  (new, active, changed fact, unverified, overdue, idle, culled), which path read
  it (batch, REST fallback, carried), and, when its verdict changes, the old and
  new bucket, action and priority with the verdict's source (model, cache,
  floor, carried). Keys and enums only, never trail or companion text. The
  fallback slice is built: each item a batch cannot read whole is logged with
  its key and a reason code (a paged connection, a missing or errored alias, or
  a failed batch), since the first days showed fallbacks with no visible cause.

{>> Captain: the crawl caps default to 0 (no cap), so a first run after
deploying still crawls everything once, and after that the revisit schedule
alone does the cutting. I'd set `GSB_PR_CRAWL_CAP` only if the request count
(now logged per run) shows the first-run burst still trips the secondary limit.
Is 12 hours right for authored PRs, or do you want CI and mergeability drift
picked up sooner? <<}

## Proposed TDD Rubrics

All built: R.1 to R.15 live in TDD.md as 1.8 to 1.23 (R.15 split into 1.22 and
1.23), and approach 1's R.16 to R.19 as 1.24 to 1.27. The approach 3
investigation will propose its own if it leads to a change.

## Technical details preserved

- Search results carry `updated_at` for every PR and issue, so the activity gate
  costs no extra request. The model's search mapping must carry it through to the
  gate (check `prFromIssue` and the issue equivalent).
- A 304 is exempt from the **primary** limit only as far as GitHub documents; an
  ETag is per token.
- A batched GraphQL read must preserve: mergeability and merge-state mapping
  (`mergeable_state` values `clean`, `unstable`, `blocked`, `behind`, `dirty`,
  `draft`, `has_hooks`, plus unknown while GitHub still computes it), the
  requested-reviewer flag, the CI rollup on the head commit, and per-connection
  pagination for PRs with more than one page of comments. GraphQL has its own
  point-based secondary limit; check the current numbers before sizing a batch.
- The store already skips terminal PRs and carries their record, so the carried
  path for non-terminal items should reuse it rather than add a parallel one
  (POLICY: prefer extending an existing path).

# Test-Driven Development Rubrics

Behavioral contracts for GithubSlashboard. Each rubric describes observable
system behavior in Given/When/Then form, independent of implementation.

Read the table of contents first and load only the sections relevant to the
change in front of you.

| # | Functional area | Rubrics |
|---|-----------------|---------|
| 1 | GitHub data acquisition | 1.1 – 1.29 |
| 2 | YAML store (source of truth) | 2.1 – 2.6 |
| 3 | Markdown rendering (pure sink) | 3.1 – 3.7 |
| 4 | Status classification | 4.1 – 4.14, 4.7a, 4.9b, 4.9c, 4.13a, 4.13b |
| 5 | Stale determination | 5.1 – 5.5 |
| 6 | Provider / LLM hand-off | 6.1 – 6.20 |
| 7 | Execution & portability | 7.1 – 7.2 |
| 8 | Issue tracking | 8.1 – 8.19 |
| 9 | Notification hook | 9.1 – 9.16 |

## Configurable constants referenced below

These are configuration values, not hardcoded literals (see POLICY.md). Rubrics
reference them by name.

- **`companion_words_min` / `companion_words_max`** — bounds on inferred companion
  prose. Default 3 and 14.
- **`llm_retry_cap`** — max self-correcting LLM *re-invocations* (retries) after the
  first attempt before the row is marked unverified. Default 2 — i.e. 3 total
  attempts: one initial call plus two retries.
- **`github_rate_limit_retries` / `github_rate_limit_max_wait` / `github_request_spacing`** —
  how many times a throttled GitHub request is retried (default 3), the longest
  single throttle wait honoured (default 5 minutes), and the minimum gap between
  consecutive GitHub requests (default 250 ms).
- **`github_transient_backoff`** — the first wait before retrying a transient GitHub
  failure (network error, 5xx); doubles per retry (default 2 seconds).
- **`github_incomplete_search_retries` / `github_incomplete_search_pause`** — how many
  times an incomplete search page is re-asked before aborting (default 1; 0 = no
  retry), and the wait between attempts (default 5 seconds).
- **`pr_revisit_factor` / `pr_revisit_min` / `submitter_revisit_max` /
  `reviewer_revisit_max`** — the PR revisit schedule: an idle PR is revisited at
  most every `factor × idle age`, clamped between the minimum and the role's
  maximum interval. Defaults 1/12, 0, 12 hours and 7 days. A factor of 0 turns the
  schedule off.
- **`issue_revisit_factor` / `issue_revisit_min` / `issue_revisit_max`** — the same
  schedule for issues. Defaults 1/12, 0 and 7 days.
- **`pr_crawl_cap` / `issue_crawl_cap`** — how many due items one run may crawl.
  Default 0 (no cap).
- **`crawl_reserve_share`** — the share of a crawl cap reserved for the most
  overdue items. Default 0.2.
- **`graphql_search` / `graphql_batch_size`** — whether the tracked-item searches
  run through GraphQL (default on), and how many due items one batched read
  fetches (default 10; 0 = one REST read per item).
- **`stale_age_threshold`** — duration of no activity after which a PR is Stale.
- **`issue_stale_age_threshold`** — duration of no activity after which an *issue*
  is Stale. Distinct from the PR threshold because issues legitimately sit idle far
  longer without being abandoned. Default 120 days.
- **`provider`** — the LLM provider invocation (MVP: Kiro CLI).

---

## 1. GitHub data acquisition

### 1.1 Fetch the tracked PR set
- **Given** valid GitHub authentication
- **When** the tool fetches
- **Then** it retrieves every PR the operator authored and every PR the operator
  was requested to review (past or present), scoped as the operator's PR tracking
  is scoped today

### 1.2 Acquisition failure is non-destructive
- **Given** the GitHub API is unreachable or returns an error
- **When** the tool attempts to fetch
- **Then** it aborts without modifying the YAML store, and reports the error
- **And** the Markdown output is not refreshed, but is annotated with a
  staleness banner per 3.7 — the one exception to leaving the output untouched,
  so an aborted run cannot leave a stale dashboard looking current

### 1.2a A search that times out server-side is treated as a failure, not a partial success
- **Given** a GitHub search (any of the `author:`, `review-requested:`,
  `reviewed-by:`, or issue-search equivalents) that times out server-side
- **When** the response comes back — GitHub returns HTTP 200 in this case, with
  `incomplete_results: true` and whatever partial match set it had found before
  the timeout, not an error
- **Then** the tool treats that response as a failure exactly like any other
  search error (1.2) — aborting acquisition without touching the store — rather
  than proceeding on a result set it already knows, in the moment, is not the
  whole answer
- **Note** this is ANTI-PATTERNS #11: a PR the operator authored can be briefly
  absent from an incomplete `author:` page for no reason connected to the PR
  itself, and — before this guard — would then be picked up by a later,
  complete `reviewed-by:` page instead and persisted with the wrong role, with
  no error anywhere in the run's own logs to explain why
- **And** the tool first retries that search a bounded number of times, and aborts
  only if it is still incomplete after the last retry; a retry count of 0 means no
  retry — one attempt, then give up

### 1.3 Read-only guarantee
- **Given** any operation the tool performs
- **When** it runs
- **Then** it never issues a state-mutating GitHub call — GithubSlashboard only
  ever reads GitHub

### 1.4 Per-PR event trail is assembled
- **Given** a PR in the tracked set
- **When** its data is acquired
- **Then** a single chronological, timestamped event trail is built for it,
  including issue comments, review submissions (approve / request-changes /
  comment), state transitions (opened, ready/draft, closed, merged), label
  changes, and — for an open PR — a summary of the current CI/check-run outcome
  on its head commit (passing / failing with the failing check names / pending),
  each entry carrying its author and a role indication
- **Note** the CI summary is emitted as the latest authoritative build signal so
  a stale comment mentioning an earlier, since-fixed failure no longer governs
  the inferred status

### 1.5 Terminal PRs already in the store are not re-crawled by default
- **Given** a PR the store already records as merged or closed
- **When** the tool acquires the tracked set with terminal inclusion off (the
  default)
- **Then** that PR is not crawled — no per-PR fetch, comments, reviews, or
  timeline calls are made for it — and its cached record (bucket, close reason,
  priority, companion, emoji) is carried forward unchanged, because a terminal
  PR will not change and its verdict is already cached
- **Except** a terminal PR the store holds as unverified: it has no trusted
  verdict to carry, so it is crawled and re-judged like any other (1.15)
- **And** when terminal inclusion is switched on (a deliberate deep run) every
  discovered PR is crawled afresh regardless of its stored state

### 1.6 An open PR's trail carries its unresolved review threads and review decision
- **Given** an open PR whose reviewers have left line comments
- **When** the tool assembles its event trail
- **Then** the trail carries a summary of the PR's **unresolved** review threads
  (those neither resolved nor outdated), naming who raised them, timestamped at
  the newest such thread so it sorts as a current signal, and noting separately any
  of them the author has since replied to ([4.9c](#49c-a-thread-the-author-has-replied-to-is-the-reviewers-move))
- **And** the trail carries GitHub's overall review decision (approved, changes
  requested, or review still required) as an upstream verdict
- **Note** resolution state is available only from GitHub's GraphQL API, so this
  is the only signal that distinguishes "approved and done" from "approved with
  comments still open"; a fully resolved PR contributes no thread event, and
  terminal PRs are not queried

### 1.7 A throttled GitHub request is waited out, not fatal
- **Given** GitHub throttles a request during acquisition
- **When** the throttle states how long to wait, within the configured cap
- **Then** the tool waits that long and retries, up to the configured retry count,
  and aborts non-destructively (1.2) only if the throttle persists or asks for
  longer than the cap

### 1.7a A transient GitHub failure is retried, not fatal
- **Given** a GitHub request fails with a network or DNS error, or a 500, 502, 503
  or 504 response
- **When** acquisition makes that request
- **Then** the tool retries it with a doubling backoff, within the same retry count
  as throttling (1.7), and aborts non-destructively (1.2) only if the failure
  persists past the last retry

### 1.8 A run reports how many requests it sent
- **Given** a run that completes or aborts
- **When** the run ends
- **Then** its log states how many GitHub requests it sent, by kind, how many
  throttle waits occurred, and the quota GitHub reports as remaining

### 1.9 An item with no new activity is not re-crawled before its revisit is due
- **Given** a tracked open or stale item that has not been active since it was
  last crawled, and whose revisit is not yet due
- **When** the next run acquires
- **Then** the item is carried forward from the store with no per-item GitHub
  request, and its judged verdict is unchanged

### 1.10 New activity is always crawled at once
- **Given** a tracked item with activity since it was last crawled
- **When** the next run acquires
- **Then** it is crawled that run, however recently or distantly it was last
  crawled and whatever its revisit schedule says

### 1.11 The longer an item has been idle, the less often it is revisited
- **Given** two tracked items that have each been idle, the one longer than the
  other
- **When** their revisit intervals are compared
- **Then** the longer-idle item's interval is the longer, never shorter than the
  configured minimum interval nor longer than the configured maximum interval

### 1.12 An item never crawled is crawled
- **Given** a tracked item with no record of when it was last crawled
- **When** the next run acquires
- **Then** it is crawled, whatever its idle age

### 1.13 A last-crawled time records only a successful crawl
- **Given** a run that aborts before an item is crawled, or while crawling it
- **When** the run ends
- **Then** the store, including that item's last-crawled time, is unchanged (2.4)

### 1.14 A skipped item still goes stale on schedule
- **Given** an open item skipped this run whose idle age has now passed the stale
  threshold
- **When** the run classifies
- **Then** the item is reported as stale, as if it had been crawled

### 1.15 A row without a trusted verdict is never carried forward
- **Given** a tracked item whose stored verdict is unverified
- **When** the next run acquires
- **Then** it is due again, however idle, so the row gets another chance

### 1.16 A deep run ignores the schedule
- **Given** the operator asks for a deliberate full crawl (1.5)
- **When** the run acquires
- **Then** every tracked item is crawled regardless of its revisit schedule or the
  per-run cap

### 1.17 The back-off is configurable and can be turned off
- **Given** the configured back-off factor, minimum interval, and maximum interval
- **When** the factor is zero
- **Then** every non-terminal item is crawled every run

### 1.18 A run crawls no more items than the configured cap
- **Given** more tracked items are due than the configured per-run cap allows
- **When** the run acquires
- **Then** no more than the cap are crawled, the rest are carried forward from the
  store, and the run is not aborted by the excess; a cap of zero means no cap

### 1.19 When items are culled, the idlest go first
- **Given** more items are due than the cap allows
- **When** the run chooses which to crawl outside the share reserved for the most
  overdue items (1.20)
- **Then** items with activity since their last crawl come first, then the
  remaining due items from least idle to most idle

### 1.20 No due item is starved by the cap
- **Given** a due set that exceeds the cap on every run, indefinitely
- **When** runs repeat
- **Then** every due item is nevertheless crawled within a bounded number of
  runs, however idle it is

### 1.21 A culled item stays due
- **Given** an item due this run but culled by the cap
- **When** the run ends
- **Then** its last-crawled time is unchanged, so it is considered due again next
  run

### 1.22 A PR that closed since the last run is still reflected
- **Given** a PR recorded as open that the searches no longer list because it has
  merged or closed since
- **When** the run acquires
- **Then** its row moves to the merged or closed bucket rather than vanishing or
  staying open

### 1.23 A settled PR no search lists keeps its row
- **Given** a PR the store records as merged or closed that no search lists this
  run
- **When** the run acquires
- **Then** its stored row is kept, while a PR that is still open and that no
  search lists is dropped from tracking

### 1.24 How items are read does not change what the dashboard says
- **Given** the same GitHub state for a set of tracked PRs and issues
- **When** they are read in batches instead of one at a time
- **Then** each item's event trail and hard facts (state, mergeability, pending
  reviewers, failing CI, requested changes, unresolved threads, close reason) are
  the same

### 1.25 An item a batch cannot read whole is read the old way
- **Given** a due item whose batched read fails, comes back empty, or holds only
  part of its history
- **When** the batch is processed
- **Then** that item alone is read one request at a time, and the rest of its
  batch is kept

### 1.26 A search known to be short is never used
- **Given** a search whose collected results number fewer than the total GitHub
  reports for it
- **When** the configured retries (`github_incomplete_search_retries`) are exhausted
- **Then** acquisition fails without touching the store, exactly as for 1.2a

### 1.27 A failing search falls back rather than failing the run
- **Given** a search through the preferred API that errors
- **When** the run acquires
- **Then** the same search is answered through the other API, and the fallback is
  logged

### 1.28 A skipped item is shown as it was last seen
- **Given** a live item the revisit schedule skips this run
- **When** the dashboard is rendered
- **Then** it sits in the same section, with the same markers, as on the run that
  last crawled it

### 1.29 Every read the old way says why
- **Given** a due item a batch could not read whole
- **When** it is read the old way
- **Then** the run log names the item and the reason, without any of its content

---

## 2. YAML store (source of truth)

### 2.1 One file, per-PR tagged documents
- **Given** acquired PR data
- **When** persisted
- **Then** it is written to a single YAML file as one document per PR, each tagged
  `!pr`

### 2.2 Operator-set state survives re-runs
- **Given** a PR carrying operator-set state (e.g. an operator Stale override)
- **When** the tool re-runs and re-fetches
- **Then** that operator-set state is preserved and not overwritten by fetched data

### 2.3 Idempotent updates
- **Given** an existing YAML store
- **When** the tool runs and upstream data is unchanged
- **Then** the store is unchanged apart from the run timestamp — no spurious churn

### 2.4 Malformed store is not corrupted
- **Given** a malformed or partially written YAML file
- **When** the tool reads it
- **Then** the tool refuses to proceed rather than silently repairing or
  overwriting it
- **And** the aborted run annotates the Markdown output with a staleness banner
  per 3.7; the store itself is still never written

### 2.5 Scope expansion without restructuring
- **Given** the store, holding `!pr` and `!issue` documents
- **When** a further entity type is introduced (e.g. a `!discussion` document), or
  a store written by a newer build carries a tag this build does not recognize
- **Then** it coexists with the recognized documents and is round-tripped verbatim
  rather than dropped, and the pipeline handles the addition without restructuring
  existing data

### 2.6 The operator chooses where the store and the document live
- **Given** an operator who names a data directory
- **When** the tool runs
- **Then** both the store and the rendered Markdown are kept in that directory
- **And** an explicitly named store path or output path takes precedence over the
  data directory for that one artifact
- **And** with none of these named, both artifacts are kept in the platform's
  conventional per-user application-data directory for the tool
- **And** a directory that does not yet exist is created rather than aborting
  the run

---

## 3. Markdown rendering (pure sink)

### 3.1 Reproduce the established structure
- **Given** a populated YAML store
- **When** the Markdown is rendered
- **Then** it reproduces the established document structure, with no embedded
  agent instructions:
  - a header block (including a notice that the document is generated and manual
    edits are overwritten) and a **role-based summary table** — one row per PR
    role (Submitter, Reviewer) with counts per bucket under 🟢 Open / 🟡 Stale /
    ✅ Merged / 🔴 Closed and a Total, followed by the issue rows described in 8.6
  - a **Submitter section** (`# Submitter: PRs I Authored`) whose live Open
    bucket is split by ball-holding into two tables with identical columns
    (Repo | PR | Title | Created | Age | Updated | Action Needed) —
    `Awaiting Our Action` (the author owes the next move) and
    `💡 Open — Awaiting Review` (the ball is with reviewers) — followed by the
    three single-bucket tables `☠ Stale` (… | Reason), `📦 Merged` (… | Created |
    Merged | Notes), and `⛔ Closed` (… | Created | Closed | Reason). An open
    authored PR is placed in "Awaiting Our Action" per 4.12a; Stale is never
    split, since a stale PR is one gone cold that the author cannot move
  - a **Reviewer section** (`# Reviewer: PRs I Reviewed`), preceded by a
    horizontal rule separating it from the Submitter section, split by
    ball-holding —
    `Awaiting Our Action` and `💡 Open — Review Submitted` (Repo | PR | Title |
    Updated | Our Review), and `✅ Done - Closed / Merged` (Repo | PR | Title |
    Outcome | Notes). A reviewer PR is placed in "Awaiting Our Action" only when
    its persisted disposition reflects a live pending review request on the
    operator (4.8, 4.8a) — never on a model-inferred `awaiting_review` for a PR
    GitHub is not actually asking us to review; such a PR renders under "Open —
    Review Submitted"
  - an **Updated column** on every table whose rows are still live (submitter
    Open and Stale, both reviewer open tables, and the issue active and stale
    tables), reporting whole days since the item's last trail activity in the
    same form as Age (e.g. `13d`). The terminal tables omit it: their Merged or
    Closed date already says when the item last mattered. An item with no
    recorded activity date renders `—` rather than an age computed from a zero
    timestamp
  - **note cells** (Action Needed, Reason, Notes, Our Review) are prefixed with
    the PR's model-inferred emoji when one is present; where a cell would also
    carry a structural marker (the ⏳/🔄 on submitter Action Needed, the ⏳ on
    reviewer Awaiting Our Action), the inferred emoji takes precedence and the
    structural marker is omitted rather than doubling the glyph — this applies
    to **every** marker-bearing cell, so no row ever renders two leading glyphs
    (e.g. never `⏳ ⏳ …`); the structural marker appears only when no emoji was
    inferred
  - **cell markers**: ⏳ for an action pending on someone other than us, 🔄 for
    active back-and-forth, 🚧 for a submitter PR whose build is failing, and the
    Done outcome as 🎉 MERGED or 🚪 CLOSED — a
    closed outcome carrying its close sub-reason when known, formatted
    `🚪 CLOSED / <emoji> <sub-reason>` with a deterministic per-enum emoji (not
    LLM-inferred) and the sub-reason named in words (e.g. Superseded) rather
    than its stored value, so a superseded reviewer PR is distinguishable from a plainly
    closed one
  - the 🚧 CI mark is the one marker that is **additive rather than exclusive**:
    it reports a fact orthogonal to the action, so it leads the cell *alongside*
    the action's own mark or inferred emoji instead of replacing it (TDD 4.11).
    It is suppressed only when the inferred emoji is already the same glyph, so no
    row renders it twice

### 3.2 Summary agrees with detail
- **Given** the store
- **When** rendered
- **Then** every count in the summary table equals the actual number of detail rows
  in the corresponding bucket

### 3.3 Rendering is a pure function of the store
- **Given** an unchanged store and a fixed run-time reference (the Last Updated
  value and the reference time used to compute PR ages)
- **When** the Markdown is regenerated
- **Then** the output is byte-identical except for the Last Updated value — the
  Markdown is never itself a source of truth

### 3.4 Last Updated is verbatim
- **Given** a Last Updated value supplied at run time
- **When** rendered
- **Then** it appears verbatim in the header

### 3.4a A model-written note renders on one table line
- **Given** a PR or issue whose model-written note spans several lines or
  contains table-breaking characters
- **When** rendered
- **Then** the note appears whole inside its own cell on a single table row,
  never spilling part of itself into a row of its own

### 3.5 Elevated priority is visible
- **Given** a PR whose priority is elevated
- **When** rendered
- **Then** its row is visibly distinguished from neutral-priority rows

### 3.6 Terminal rows sort newest-first by completion date
- **Given** a bucket of settled items — submitter Merged, submitter Closed,
  reviewer Done (which mixes merged and closed), or the issue Closed section
- **When** rendered
- **Then** rows are ordered by the date the item became terminal (`MergedAt` for
  a merged PR, `ClosedAt` for a closed PR or a closed issue) from most recent to
  least recent, not by repo/number
- **And** elevated priority still sorts before everything else within the
  bucket, matching every other table (3.5) — the date order applies among rows
  of the same priority
- **And** rows sharing an identical terminal date, including two records that
  both lack one (a pre-migration store), fall back to the repo/number order,
  so the sort stays total and deterministic
- **Note** every issue Closed section, and the reviewer Done table, are the
  only tables with a genuine completion date; every other live table (3.6a)
  sorts by activity instead, since neither ordering makes sense for the other
  kind of table

### 3.6a Every live PR/issue table sorts by most recent activity
- **Given** any table of items that have not reached a terminal state —
  submitter Awaiting Our Action, submitter Open — Awaiting Review, submitter
  Stale, reviewer Awaiting Our Action, reviewer Open — Review Submitted, and
  the issue Authored/Participating active and Stale sections
- **When** rendered
- **Then** rows are ordered by `LastActivity` (the Updated column's own value)
  from most recent to least recent, not by repo/number — the item that moved
  most recently is the one most likely worth a fresh look, so it leads
- **And** elevated priority still sorts before everything else, matching every
  other table (3.5) — the activity order applies among rows of the same
  priority. An elevated row therefore leads even when its own activity is
  older than a neutral row's — e.g. an elevated PR last touched 2 days ago
  still sorts above a neutral PR touched today — since elevated is a
  higher-precedence key than activity, not a tiebreak within it
- **And** rows sharing an identical activity date, including two records that
  both lack one, fall back to the repo/number order, so the sort stays total
  and deterministic
- **Note** this applies uniformly across every live table, including
  `Awaiting Our Action` — a row already needing the operator's attention by
  construction (3.1's ball-holding split) is still worth surfacing by recency
  within that set, the same as everywhere else

### 3.7 An aborted run leaves a staleness banner at the top
- **Given** a run that aborts before it can refresh the document — any failure
  in the pipeline (acquisition failure 1.2, a malformed store 2.4, a provider or
  output-write failure), as distinct from an overlapping run that cleanly skips
  its cycle
- **When** the run exits with a failure
- **Then** the Markdown output carries a prominent error banner at the very top
  stating that generation aborted prematurely, when it aborted, and why, warning
  that the dashboard below reflects a previous run and may be stale
- **And** when a prior document exists its content is preserved below the banner
  (the operator still sees the last good dashboard); when none exists a readable
  placeholder stands in its place
- **And** a second consecutive abort replaces the banner rather than stacking a
  new one on top, so repeated failures never grow a pile of banners
- **And** the next successful run overwrites the document wholesale, so the
  banner is gone once generation recovers — a successful render never carries one
- **Note** this is the one deliberate exception to 1.2 and 2.4's "does not touch
  the output" guarantee: the store is still never written on an abort, but the
  output is annotated so a stale dashboard cannot masquerade as current

---

## 4. Status classification

### 4.1 Merged is immutable and supersedes all
- **Given** GitHub reports a PR as merged
- **When** classified
- **Then** it is Merged, and no timeline event or LLM inference can reclassify it —
  merged supersedes closed and every other state

### 4.2 Closed-unmerged is immutable-closed
- **Given** GitHub reports a PR as closed and not merged
- **When** classified
- **Then** it is Closed; the LLM may only select the close sub-reason from the
  event trail and cannot reclassify it as open, actionable, or stale-bucket

### 4.3 Close sub-reason is a finite enum
- **Given** a closed-unmerged PR
- **When** its sub-reason is assigned
- **Then** it is exactly one of: Superseded | Cancelled | Stale | Invalid
- **Note** the sub-reason is *inferred* by the provider only when `classify_floor_notes`
  is enabled; in the default fast mode the provider is skipped for immutable-floor
  PRs and the sub-reason takes a deterministic default (the bucket is a hard fact
  regardless)

### 4.4 Open-PR disposition comes from the event trail
- **Given** an open PR
- **When** classified
- **Then** its Action Needed value is chosen from a finite enum by reading the
  event trail, and a later authoritative event supersedes an earlier uncleared flag
  (e.g. a "request changes" flag followed by a stakeholder comment standing it down)

### 4.5 Every status cell pairs enum with bounded companion
- **Given** a classified PR
- **When** rendered
- **Then** its status cell carries the deterministic enum value plus an inferred
  companion string of `companion_words_min`–`companion_words_max` words, prefixed
  by a single model-inferred emoji summarizing the note, or an explicit
  unavailable marker when no companion could be produced
- **Note** the emoji is inferred by the provider alongside the companion and
  validated as exactly one emoji glyph (an invalid emoji drives the same
  retry/unverified path as any other bad field); in the default fast mode the
  provider is skipped for immutable-floor PRs (merged, closed), so those rows
  carry neither companion nor emoji (the unavailable marker), unless
  `classify_floor_notes` is enabled

### 4.6 Priority is an inferred enum
- **Given** a PR's event trail
- **When** classified
- **Then** the tool assigns a priority of neutral or elevated, inferred from urgency
  signals in the trail

### 4.7 A submitter's conflicted PR is flagged deterministically
- **Given** an open PR the operator authored that GitHub reports as conflicting
  with its base branch
- **When** classified
- **Then** its Action Needed value is Conflicted — assigned deterministically from
  GitHub's mergeability, not inferred from the event trail — and this overrides
  whatever open-PR action the model inferred, because the author must resolve the
  conflict; but it never overrides the Stale bucket (a stale PR's conflict is moot)
  nor the immutable merged/closed floors, and a conflicted PR the operator only
  reviews is not flagged (the conflict is not theirs to resolve)
- **Note** because the conflict is a hard fact rather than a judgment, it surfaces
  even on a row that fell to `unverified` (TDD 6.4); the row stays unverified since
  its disposition was not model-judged

### 4.7a A submitter's merge-blocked PR is flagged deterministically
- **Given** an open PR the operator authored that GitHub reports as
  `mergeable_state: blocked` — a branch-protection requirement is unmet (a
  required review, a required status check, a required commit signature, or
  any other rule the tool cannot see the specifics of) — and the PR is not
  already conflicted (TDD 4.7)
- **When** classified
- **Then** its Action Needed value is Merge Blocked — assigned deterministically
  from GitHub's own mergeable-state computation, not inferred from the event
  trail — and this overrides whatever open-PR action the model inferred, including
  a model-inferred `merge_ready`, because GitHub itself is the authority on
  whether a PR can actually merge
- **And** the tool does not attempt to name *why* it is blocked: GitHub does not
  return that detail in the same call, and the branch-protection endpoint that
  would (ISSUES § C) is frequently unavailable to a read-only token on a
  repository the operator does not administer — the row states the fact
  ("blocked from merging") without guessing a cause
- **And** this is distinct from Conflicted (TDD 4.7): `dirty` (a textual
  conflict) and `blocked` (an unmet branch-protection rule) are mutually
  exclusive states GitHub reports, so a PR is flagged as one or the other, never
  both — Conflicted takes precedence when GitHub reports the PR as both
  unmergeable and dirty, since a conflict must be resolved before a
  protection-rule block can even be evaluated
- **And** it never overrides the Stale bucket nor the immutable merged/closed
  floors, and a merge-blocked PR the operator only reviews is not flagged (the
  block is not theirs to clear)
- **And** the Action value alone does not say whose move it is: `blocked`
  conflates several causes GitHub does not detail (ISSUES § C), and one of
  those causes — a required review GitHub is still waiting on from a reviewer
  it already asked — is not the author's to clear. So the submitter render
  split (TDD 3.1/4.12a) sends a merge-blocked PR to "Awaiting Our Action" only
  when GitHub reports no reviewer still pending and its review decision does
  not read review-required (`ReviewRequired` false: an unmet required approving
  review is a maintainer's to supply even when the author cannot request a
  reviewer, as on upstream repositories; both facts persisted, TDD 1.28; the
  pending fact is read off the same single-PR call as `MergeableState`, at no
  extra cost); with a reviewer pending or a review required it renders under "Open — Awaiting Review" instead,
  same as a plain awaiting_review PR, and its structural marker follows suit
  (⏳ pending-not-us rather than 🔄 back-and-forth) — the "blocked from
  merging" note text itself is unchanged either way, since it remains a true
  fact regardless of whose move it is
- **And** a model-inferred action saying the author owes the next move (changes
  requested, or the author active — e.g. a reviewer asked the author a question)
  likewise outranks it, since a reviewer left pending beside the block would
  otherwise hide the row from `Awaiting Our Action`; a model-inferred
  `merge_ready` does not
- **And** the author's outstanding feedback (TDD 4.9) outranks it: a blocked PR
  that also has unresolved, non-outdated threads or a standing changes-requested
  verdict keeps its feedback action, because the author owes an answer whether
  or not a reviewer is also pending
- **Note** because the block is a hard fact rather than a judgment, it surfaces
  even on a row that fell to `unverified`; a model-inferred `merge_ready` sitting
  on a row GitHub itself reports as blocked was the concrete defect motivating
  this rubric (found live, not by any test — see ANTI-PATTERNS #9)

### 4.8 A reviewer PR with a pending review request awaits our action
- **Given** an open PR the operator was asked to review that GitHub currently
  shows a pending review request on the operator for (the "please review" banner)
- **When** classified
- **Then** its Action Needed value is Awaiting Review — assigned deterministically
  from that live GitHub request, not inferred from the event trail — so the PR is
  placed in the reviewer "Awaiting Our Action" table; this overrides whatever
  open-PR action the model read from the trail (e.g. an earlier changes_requested
  the author has since addressed), and such a PR is never bucketed Stale regardless
  of age, since GitHub is actively asking us to act
- **Note** the request is a hard fact, so it surfaces even on a row that fell to
  `unverified`; a reviewer PR with no pending request keeps the model's inferred
  disposition for its note and nuance, but never lands in the "Awaiting Our
  Action" table on the strength of an inferred `awaiting_review` alone (4.8a)

### 4.8a A reviewer PR is in our court only on a live request, never on inference
- **Given** an open PR the operator was asked to review that GitHub does **not**
  currently show a pending review request on the operator for (no "please review"
  banner) — for example one the operator has already reviewed and approved, whose
  only outstanding thread is one the operator themselves raised and the author
  has yet to answer
- **When** classified and rendered
- **Then** it is **not** placed in the reviewer "Awaiting Our Action" table, even
  if the model inferred `awaiting_review` from the trail: whether the ball is in
  the operator's court as a reviewer is decided by the hard GitHub fact of a live
  pending review request (4.8), not by model inference. Absent that request the
  PR renders under "Open — Review Submitted" (the author owes the next move)
- **And** the model's inferred note and emoji are preserved, so any nuance it
  found still reaches the reader — only the ball-holding placement is corrected
- **Note** this mirrors the deterministic philosophy of 4.8/4.9: "the ball is
  with us" for a reviewer PR is a fact GitHub asserts (a pending request), not a
  disposition a model may guess. A reviewer's own unresolved thread after their
  approval is by definition waiting on the author, so surfacing it as awaiting
  *our* action inverts whose court it is in — the exact regression this guards.
  Unlike 4.9 (submitter, unresolved threads → author owes), this needs no
  per-thread authorship data: the absence of a pending request is sufficient

### 4.9 A submitter PR with unresolved review threads needs the author to act
- **Given** an open PR the operator authored that carries one or more review
  threads which are neither resolved nor outdated
- **When** classified
- **Then** its Action Needed value is Review Feedback — assigned deterministically
  from GitHub's review-thread resolution state, not inferred from the event trail
  — and the rendered cell states the outstanding feedback and reads as the author
  owing the next move, never as pending on somebody else
- **And** this overrides whatever open-PR action the model read from the trail,
  because a reviewer's approval can coexist with still-open comments, which the
  model reports as "conditionally approved" and which would otherwise give the
  false impression that the ball is in someone else's court
- **And** a standing changes-requested verdict from any reviewer other than the
  author puts the ball with the author as Changes Requested — GitHub's overall
  decision is changes-requested, or that reviewer's latest approving, changing
  or dismissing review is a changes-request (a later plain comment does not lift
  it, and the decision alone is not enough because repositories that do not
  require reviews never report it) — even when every thread is resolved, since
  the verdict holds until the reviewer re-reviews, is dismissed, or is asked to
  review again ([4.9b](#49b-a-re-requested-review-is-the-reviewers-move)); unresolved
  threads, when present, take precedence as Review Feedback, and the rendered
  note never claims unresolved feedback the PR does not have. A false positive
  costs one look at the PR; a miss leaves it ignored by both sides
- **Note** the model's inferred note and emoji are preserved — only the action is
  overridden, so any nuance the model found still reaches the reader; the override
  is submitter-scoped (unresolved comments on a PR the operator merely reviews are
  the other author's to answer), surfaces even on a row that fell to `unverified`,
  loses to a merge conflict when both hold (the harder blocker), and does not
  override the Stale bucket or the merged/closed floors

### 4.9c A thread the author has replied to is the reviewer's move
- **Given** an open PR the operator authored with a review thread that is neither
  resolved nor outdated, whose most recent comment is the author's
- **When** classified
- **Then** the thread does not count as outstanding feedback: it does not make the
  PR Review Feedback, and the trail tells the model the author has replied and the
  reviewer has yet to re-review
- **Note** the last speaker is the deterministic signal; a thread whose latest
  comment is anyone else's still counts as the author's move (4.9)

### 4.9b A re-requested review is the reviewer's move
- **Given** an open PR the operator authored, where every reviewer who requested
  changes has since been asked by the author to review again, and no review
  thread is left unresolved
- **When** classified
- **Then** it awaits review rather than Changes Requested, though GitHub's own
  decision still reads changes requested until those reviewers re-review
- **Note** only a verdict resting on those reviews gives way; one that the author
  owes something else (e.g. an answer to a question asked since) stands

### 4.10 A submitter's failing CI is flagged deterministically
- **Given** an open PR the operator authored whose head commit has one or more
  failing checks
- **When** classified
- **Then** it is flagged as having failing CI, assigned deterministically from
  GitHub's check-run conclusions rather than inferred from the event trail
- **And** a failing check counts only if GitHub reports it as required for that
  PR to merge (the check run's `isRequired` for the PR's number); an optional
  check that fails does not raise the flag, and the trail's CI event names it as
  not required
- **And** when none of the head commit's checks is required (an unprotected
  branch, or rules naming no check), or when requiredness cannot be read (a PR
  read through REST rather than the GraphQL batch), any failing check counts, so
  a red build is never missed
- **And** the flag is recorded independently of the Action Needed value, so it
  never replaces or suppresses the PR's review-derived disposition
- **And** the flag is not applied to a PR the operator merely reviews — another
  author's broken build is not the operator's to fix
- **And** a merged, closed, or stale PR is never flagged: each means nothing
  further is expected of the PR, so its check state is moot and flagging work as
  owed would contradict the bucket
- **Note** CI state and review state are *orthogonal* facts, which is why this is
  a flag rather than an Action Needed value. The action field is single-valued, so
  expressing a red build through it would force one fact to shadow the other (4.11)

### 4.11 Failing CI and a pending review request coexist without shadowing
- **Given** an open submitter PR that has both failing CI and some other
  outstanding action — unresolved review threads, or any disposition the trail
  implies
- **When** classified and rendered
- **Then** both facts appear on the row: the CI flag alongside the Action Needed
  value, each expressed by its own mark
- **And** neither fact is expressed by discarding the other, so a build failure the
  operator cannot address immediately (a flaky runner, an upstream breakage, a
  dependency not yet merged) can never conceal a reviewer's request the operator
  *could* act on now
- **And** the tool does not attempt to judge whether a failure is addressable —
  that would substitute inference for a fact; any such nuance a stakeholder stated
  in the thread reaches the reader through the inferred note instead

### 4.12 Failing CI puts the ball with the operator
- **Given** an open submitter PR flagged with failing CI
- **When** the document is rendered
- **Then** its row is visibly marked as owing the operator work whatever its Action
  Needed value, because a broken build on a PR they authored is theirs to fix
- **And** the mark is driven by the flag alone, requiring no particular Action
  Needed value, and appears in addition to (never instead of) the action's own mark
- **And** the row is placed in the submitter `Awaiting Our Action` table whatever
  its Action Needed value, since the author owes the fix; the flag alone is enough
  to put the ball with them

### 4.12a An authored PR is placed by who owes the next move
- **Given** an open PR the operator authored
- **When** the document is rendered
- **Then** it appears under `Awaiting Our Action` when the author owes the
  next move — changes requested, mid-iteration, a conflicting branch, a blocked
  merge with no reviewer still pending, unresolved review feedback, or no
  reviewer assigned — or, independently, whenever its build is red (TDD 4.12)
- **And** otherwise — awaiting review, approved and ready to merge (a
  maintainer merges, so nothing is left for the author), or blocked on
  something external the author cannot move — it appears under
  `💡 Open — Awaiting Review`
- **And** the conflict, block, feedback and changes-requested dispositions are
  hard GitHub facts, whereas the remaining dispositions are model-inferred

### 4.13 An unchanged open PR skips the provider call
- **Given** an open PR whose deterministic inputs — its most recent trail event,
  CI failing state, the identity of the unresolved review threads (not merely
  their count), and mergeability — are
  identical to what they were when the stored record was last classified, and
  that stored record was not itself unverified
- **When** the tool classifies the PR on a subsequent run
- **Then** it never calls the provider for this PR: the stored bucket, action,
  priority, companion, and emoji are carried forward verbatim
- **And** one thread resolved and a different one opened, leaving the count
  unchanged, is a change: the PR is re-judged
- **And** the GitHub fetch (including check-runs, review threads, and
  mergeability) still runs in full beforehand — only the provider call is
  skipped, never the fact-gathering that would detect a change
- **Note** this exists because the provider call is the expensive step (real
  token cost against a real budget), while the deterministic fetch is what
  proves nothing worth re-judging occurred; skipping the fetch instead would
  make the "unchanged" determination itself untrustworthy (see the CI check-run
  timing evidence behind 4.10 — a check-run cycle can complete without moving a
  PR's own last-modified signal, so the comparison must be built from freshly
  fetched deterministic facts, not a lighter proxy for them)

### 4.13a An unfinished mergeability reading is not a change
- **Given** an open PR whose stored record was last classified from a finished
  mergeability reading, and a later fetch where GitHub had not finished
  computing mergeability (it reports it lazily, so the same PR can alternate
  between a finished and an unfinished reading with no real change)
- **When** every other deterministic input (4.13) is identical
- **Then** the provider is not called, the stored verdict is carried forward
  verbatim, the stored fingerprint is kept as it was, and the PR is not reported
  as changed for the notification hook (9.1)
- **And** a finished reading that differs from the stored finished reading, a
  finished reading arriving after a record judged while unfinished, and any other
  changed input during an unfinished reading all still reach the provider (4.14)
- **Note** an unfinished reading carries no information about mergeability, so
  treating it as a value that changed re-judged the PR on every flap, and the
  model's reworded note then fired a notification for a PR that had not moved

### 4.13b A carried-forward note never outlives the disposition it described
- **Given** a stored note that would be carried forward without a provider call:
  an unchanged open PR (4.13), or a carried PR that crosses the age threshold (5.2)
- **When** a deterministic rule moves the action the note was written under (for
  example the reviewer demotion in 4.8a), or the PR goes stale with no trail to
  re-judge from
- **Then** the first case is re-judged by the provider rather than carried, and the
  second drops its note and emoji (the unavailable marker, 4.5) instead of showing
  prose that contradicts the cleared action and CI flag
- **Note** a note is only ever as current as the facts it was inferred from; an
  unverified fallback already clears it (6.4) and a changed input already forces a
  re-judge (4.14), so these two carry-forward paths were the remaining gaps

### 4.14 A first-seen, changed, or previously-unverified PR always reaches the provider
- **Given** an open PR that either has no prior stored record, or has a prior
  record whose deterministic inputs (4.13) differ from the freshly fetched
  ones, or has a prior record marked unverified
- **When** the tool classifies the PR
- **Then** the provider is called as normal — the skip in 4.13 never applies, so
  a real change is never mistaken for a repeat, and a previously degraded
  judgment is never cached forward as if it were settled

---

## 5. Stale determination

### 5.1 Operator override
- **Given** an operator Stale override on a PR
- **When** classified
- **Then** the PR is Stale regardless of activity or inference

### 5.2 Age threshold
- **Given** a PR with no activity since `stale_age_threshold`
- **When** classified
- **Then** the PR is Stale
- **Note** this is a deterministic fact of elapsed time, independent of the
  provider — so it holds even when classification fell back to unverified
  (6.4), exactly as the other hard GitHub facts (conflict, merge-blocked,
  review-feedback, a live review request) survive that fallback. The one
  exception is a reviewer PR with a live pending request: GitHub is actively
  asking us to act, so it is not staled by age regardless of elapsed time

### 5.3 Inferred tombstone
- **Given** the event trail carries clear evidence that no further action will be
  taken (e.g. a stakeholder "leave it open as a tombstone" comment)
- **When** classified
- **Then** the PR may be marked Stale on the LLM's inference

### 5.4 Stale applies to open PRs only
- **Given** a merged or closed-unmerged PR
- **When** classified
- **Then** it is never placed in the Stale bucket — those states own their own
  buckets (Merged; Closed with sub-reason)

### 5.5 Only people's actions count as activity
- **Given** an open PR whose only change since someone last acted on it comes
  from automation (e.g. a CI check re-run, or the PR's own updated time moving)
- **When** its last activity is determined
- **Then** that change does not count, so the PR ages toward stale as if it had
  not happened
- **Note** a push counts, a merge from the base branch included: it is the
  author keeping the PR alive

---

## 6. Provider / LLM hand-off

### 6.1 MVP provider is the Kiro CLI
- **Given** the MVP configuration
- **When** an inference is requested
- **Then** it is performed by invoking the Kiro CLI as a bounded subprocess, not an
  HTTP API

### 6.2 Custom providers via one interface
- **Given** a custom provider configured (e.g. a Grok, Claude, or Ollama-style
  command)
- **When** selected
- **Then** it is invoked through the same provider interface with no change to core
  logic

### 6.3 The LLM receives the event trail and returns strict structure
- **Given** a PR's chronological event trail
- **When** handed to the provider
- **Then** the provider is asked to return a strict, parse-friendly structure
  carrying the status enum, the bounded companion prose, a single summarizing
  emoji, the priority enum, and any stale or close-reason judgment

### 6.4 Self-correcting retry, then unverified fallback
- **Given** an LLM response that fails to parse, violates the status/priority
  vocabulary, or breaks the companion word bounds
- **When** received
- **Then** the tool re-invokes the provider preserving context, quoting the bad
  output and the required structure, for up to `llm_retry_cap` retries after the
  initial attempt, and if still invalid marks the row unverified rather than
  presenting a raw flag as truth

### 6.5 Hanging provider is bounded
- **Given** a provider subprocess that hangs
- **When** invoked
- **Then** a timeout bounds it and the run continues, the affected row marked
  unverified
- **Note** a hard invocation/timeout error fast-fails to unverified after a single
  retry rather than consuming the full `llm_retry_cap`: a stall costs a whole
  timeout and rarely recovers on immediate retry, so the self-correcting budget is
  reserved for *validation* failures (6.4), not stalls

### 6.6 Output is validated against a closed vocabulary
- **Given** any provider response
- **When** consumed
- **Then** its status, close-reason, and priority values are validated against their
  finite enums before use
- **And** a recoverable formatting slip does not fail the response: a raw newline
  or tab inside a JSON string is escaped, and a recognised `:name:` emoji
  shortcode is replaced by its glyph, before validation; an unrecognised
  shortcode still fails and drives the retry (TDD 6.4)

### 6.7 A session provider reuses one harness across PRs
- **Given** a provider configured as a session (a heavy CLI harness such as the
  Kiro CLI)
- **When** many PRs are classified in one run
- **Then** a single harness process is launched once and reused for every PR — the
  harness's startup cost is not paid per PR — and each PR is judged from a reset,
  a priori context with no residue from the previous PR

### 6.7a A harness's tmux session never outlives its owning process
- **Given** a session provider's tmux harness, launched under a
  `GSB-Harvester-<random>` session name
- **When** the owning run ends
- **Then** that tmux session is killed as part of ending — either normally (the
  pool's deferred `Close()`, TDD 6.7) or, when the process instead receives
  SIGTERM or SIGINT (e.g. `launchctl bootout` on a still-running job, or a
  manual Ctrl-C), by that signal cancelling the run's context so the pipeline
  unwinds through its ordinary return path and still reaches the same deferred
  `Close()` — a signal is handled as a request to shut down gracefully, not
  treated as a raw process kill
- **And** as a backstop for the one case neither of those can cover — SIGKILL,
  which no program can catch — a fresh session-kind provider sweeps and kills
  any pre-existing `GSB-Harvester-*` tmux session older than a generous age
  floor before creating its own, since this tool runs single-shot and is not
  designed to run two instances concurrently (TECH), so any such session
  already alive when a new run starts building its provider cannot legitimately
  belong to a still-active run
- **And** the sweep's age floor is generous enough that it can never mistake an
  in-progress run's own session for a stale one, even under that single-
  instance assumption already ruling out the alternative
- **Note** this is ANTI-PATTERNS #10: without any of the above, a session
  survives its owning process for as long as the machine stays up, since
  nothing else on the system knows the session exists or is safe to remove

### 6.8 A session provider returns its verdict through the verdict tool, with a failsafe
- **Given** a session harness classifying a PR
- **When** it produces its verdict
- **Then** it returns the verdict by calling the single provisioned verdict tool
  (the structured classification), not as free terminal text; and if a turn ends
  without the tool being called, the provider re-invites the harness to call it up
  to a bounded number of times before marking the row unverified (TDD 6.4) rather
  than stalling

### 6.9 Summarization is a distinct, simpler provider contract
- **Given** a request for a short free-text summary (not a classification)
- **When** the provider is asked to produce it
- **Then** it goes through a separate method from per-item classification (no
  `Request`/`Constraints` shape, no bucket/action/priority vocabulary to
  validate against, no self-correcting retry loop) — a plain prompt in, a plain
  string out
- **And** failure is handled proportionately to the stakes: since a summary is a
  notification convenience rather than an authoritative judgment, a single
  failed attempt does not retry with a quoted correction the way a
  classification does; the caller falls back to a plain non-model string
- **Note** this is Option B from the design discussion: forcing summarization
  through the classification `Request` shape would mean empty/meaningless
  `Repo`/`Number`/`Role`/`State` fields and synthetic non-GitHub entries stuffed
  into `Events`, stretching a contract that is otherwise clean and
  entity-generic in a principled way

### 6.10 A session provider lists both tools but accepts one per turn
- **Given** a session harness that can be asked either for a classification
  verdict or for a summary
- **When** the harness connects
- **Then** the tool list names both tools, and stays the same whichever kind
  of turn comes next
- **And** when either kind of turn begins, the provider itself switches which
  one tool the turn accepts, matching what was actually asked, rather than
  leaving it to the harness to infer from prompt wording alone
- **And** a call to the tool the turn is not asking for is refused with an
  error result that names the right tool, is never taken as the turn's result,
  and does not end the harness's turn
- **And** the underlying agent profile trusts both tool names from the start (a
  static pre-approval list, set once at session construction), so switching
  which one is accepted never triggers an interactive trust prompt mid-session
- **Note** the harness reads the tool list once, when it connects, and not
  again; a list that named only the tool active at that moment left the other
  tool unknown to the harness for the whole session, and every summary turn
  failed against a live kiro-cli while a test that re-listed after the switch
  stayed green (ANTI-PATTERNS #15)

### 6.11 A provider's kind is fixed by its name, never independently configured
- **Given** a provider name (`kiro`, `ollama`, or any future name)
- **When** a provider is constructed for either the primary or fallback slot
- **Then** its invocation kind (session or one-shot) is determined solely by
  that name, from one closed mapping in code — not by a separate `_KIND`
  configuration value
- **And** there is no configuration surface, environment variable, or code path
  capable of pairing a name with a kind other than its fixed one (e.g. `ollama`
  as session, `kiro` as one-shot) — the pairing is unrepresentable, not merely
  rejected at validation time
- **Note** this replaces the general `provider_kind` concept described in
  POLICY.md's Architecture rules; POLICY.md needs a matching update when this
  lands

### 6.12 Primary and fallback are the same kind of slot
- **Given** the tool is configured with a primary provider and, optionally, a
  fallback provider
- **When** either slot is constructed
- **Then** both go through the identical construction path, taking a provider
  name and a model, differing only in which configuration values feed them and
  when each is invoked
- **And** no code path treats one slot as inherently the "real" provider and
  the other as a special case — either slot may hold any supported provider
  name

### 6.13 Fallback fires only after the primary's retry budget is exhausted
- **Given** a fallback provider is configured
- **When** the primary provider's response fails validation or the primary
  times out, repeated through `llm_retry_cap` retries with no valid result
- **Then** the tool invokes the fallback provider for that same request, from
  a fresh attempt (not itself inheriting the primary's exhausted retry count)
- **And** the fallback is never invoked before the primary's full retry budget
  (including the fast-fail timeout path of 6.5) has been exhausted — attempts
  are never interleaved between the two providers
- **And** when no fallback is configured, behavior is unchanged from today:
  exhausting the primary's retries marks the row unverified (6.4)

### 6.14 Fallback exhaustion still falls back to unverified
- **Given** a fallback provider is configured and invoked (6.13)
- **When** the fallback's own response also fails validation or times out
  through its own retry budget
- **Then** the row is marked unverified, exactly as if no fallback had been
  configured — the fallback does not get a separate, larger retry budget or a
  further fallback of its own

### 6.15 Fallback applies to classification, summarization, and the Prose Diff Checker
- **Given** a fallback provider is configured
- **When** a classification (`Invoke`), a notification summary (`Summarize`),
  or a Prose Diff Checker call (9.14) to its primary provider fails
- **Then** the same fallback provider is invoked for that call, using the same
  trigger rule (6.13) appropriate to that call's own retry shape (`Invoke`'s
  multi-retry loop per 6.4, `Summarize`'s single-attempt-then-plain-fallback
  per 6.9, the Prose Diff Checker's single attempt then fail-loud per 9.15)

### 6.16 Every exhaustion and fallback outcome is logged at a level matching its severity, and a fallback verdict is persisted with provenance
- **Given** the primary provider's retry budget is exhausted (6.13)
- **When** the tool decides what to do next
- **Then** it logs that exhaustion — at WARN level when a fallback is
  configured (degraded but recoverable: another attempt is about to be made),
  or at ERROR level when no fallback is configured (the row is going straight
  to unverified)
- **And** when a fallback is then invoked and produces a valid result, the tool
  logs that outcome at INFO level, identifying the item and naming the
  fallback provider that produced it — succeeding via fallback is a normal,
  expected recovery, not a warning-worthy condition
- **And** when the fallback's own retry budget is also exhausted (6.14), the
  tool logs that at ERROR level — the row is now going to unverified with no
  further recourse
- **And** a classification result (`Invoke`) that came from the fallback
  provider is, in addition to being logged, recorded in the persisted record
  (`model.PR` / `model.Issue`): a field carries that this item's current
  judgment came from the fallback provider, round-tripped through the YAML
  store like any other field
- **And** that field is always written explicitly — every persisted item
  states plainly whether its current judgment came from the primary or the
  fallback provider; the normal primary case is never expressed by omitting
  the field, so a reader of the raw YAML never has to know an absence
  convention to tell the two apart
- **Note** a `Summarize` fallback (6.15) is not persisted — the notification
  hook payload is transient, not stored — so the persistence half of this
  rubric covers `Invoke` results only; the logging half applies to both
  `Invoke` and `Summarize` fallback attempts alike

### 6.17 The fallback provider is bounded by its own, independently configured timeout
- **Given** a fallback provider is configured
- **When** the fallback is invoked (6.13, 6.15)
- **Then** each fallback call is bounded by its own timeout value, distinct
  from the primary's `provider_timeout` (TDD 6.5) — not the same shared value
  applied to both slots
- **And** the primary's own timeout is never affected by the fallback's
  configuration; a hung primary still fails over at its existing bound
- **Note** discovered necessary by live verification, not assumed in advance
  (ANTI-PATTERNS #6): a one-shot fallback backed by a local model can
  legitimately take longer per call than a session-based primary, so forcing
  both slots through one shared timeout would either make the fallback
  unusably tight or make every ordinary primary hang take proportionally
  longer to detect

### 6.18 A session provider's prompt file survives until the harness's turn is done
- **Given** a session provider hands an item to the harness by file (TDD 6.7,
  large event trails exceed the terminal command-length limit)
- **When** the instruction naming the file's path has been sent to the
  harness
- **Then** the file is not removed until the harness's turn has actually
  concluded — either a verdict/summary was collected or the turn was given up
  on — never immediately after the instruction is sent
- **And** the harness's own asynchronous processing of the turn (reading the
  file, reasoning about it, calling the result tool) always has the file
  available to read, however long that takes within the call's own timeout
- **Note** discovered by live inspection of a harness session rather than
  from any test: sending the instruction only proves the keystrokes were
  typed, not that the harness has read the file yet, so deleting the file as
  soon as the instruction is sent races the harness's own read and can (did)
  make every large-trail item fail with "file not found" — indistinguishable
  from a model classification error until the harness's own transcript was
  read directly

### 6.19 An item's event trail is compacted before it is sent to the model
- **Given** a pull request's or an issue's event trail whose comment and review
  text carries HTML markup, decoration, or review-bot boilerplate
- **When** the trail is handed to the provider for judgment
- **Then** each comment and review body is sent as Markdown: HTML converted,
  HTML comments, images and other decoration removed, table divider rows and
  blank-line runs collapsed
- **And** for an author whose login ends in `[bot]`, collapsible boilerplate
  sections (restated walkthroughs, settings echoes, copy-paste prompts for other
  agents, share widgets) are reduced to their title line, the bot's link targets
  are dropped, and its announcement and tip regions are removed; a person's
  collapsible sections and link targets are left as written
- **And** every other event kind is sent unchanged
- **And** after compaction, a comment or review body longer than its cap (smaller
  for a `[bot]` author than for a person) is cut in the middle, keeping its head
  and its tail, with a marker between them stating how many characters were
  omitted; text within the cap is untouched, and a cut never splits a character
- **And** the item's own stored trail, and therefore the unchanged-input
  fingerprint (TDD 4.13, 8.8), are not modified by compaction
- **And** a body that cannot be converted is sent as received
- **Note** the cause was cost: review-bot comments were about two thirds of all
  trail text, almost all of it markup and boilerplate with no bearing on whose
  court the ball is in, and every byte is billed on each model request of a turn

### 6.20 A one-shot Claude provider is a bare text completion
- **Given** the provider is configured as `claude`, in either slot
- **When** an item is handed to it for judgment or summary
- **Then** the model is reached through a fresh headless invocation per request,
  with no tool, MCP server, skill, saved session, or operator or project
  setting available to it
- **And** the model is the one the slot names, and a slot that names none is
  refused rather than silently given a costlier default

---

## 7. Execution & portability

### 7.1 Headless end-to-end run
- **Given** a scheduled invocation
- **When** the binary runs without a terminal
- **Then** it completes fetch → persist → render → write with no interactive input

### 7.2 Platform-independent core
- **Given** the same binary on Linux
- **When** run under cron
- **Then** it operates with no macOS-specific dependency in its core — scheduler
  integration (launchd, cron) is isolated from the rest of the system
- **And** any host-specific path convention is resolved through that same seam
  rather than branched on in the core: the default artifact locations follow the
  running platform's own convention for per-user application data, while the
  artifact filenames stay fixed
- **And** the operator may override those locations, so no default path is load
  bearing

---

## 8. Issue tracking

Issues are a second tracked entity alongside pull requests, deliberately simpler:
there is no merge, the close reason is a hard GitHub fact rather than an inference,
and an issue with no conversation is never sent to the model.

### 8.1 Issues the operator is assigned, authored, or participates in are tracked
- **Given** the operator has authored GitHub issues, commented on issues others
  opened, or been assigned issues
- **When** the tool acquires the tracked set
- **Then** all three kinds are recorded, deduplicated, each carrying its role —
  *assignee* for issues assigned to the operator,
  *author* for issues they opened, *participant* for issues they only
  commented on
- **And** being assigned is tracked even when the operator has left no comment,
  since an assignment is itself an ask

### 8.2 A closed issue's disposition is a hard fact, never inferred
- **Given** an issue GitHub reports as closed
- **When** classified
- **Then** its bucket is Closed and its close reason is taken directly from
  GitHub's own state reason (completed, not planned, duplicate, reopened)
- **And** no model inference may reclassify it or override that reason — Closed is
  an immutable floor for issues, as Merged and Closed are for PRs (4.1, 4.2)

### 8.3 An issue with no conversation is not sent to the model
- **Given** an open issue with no comments
- **When** classified
- **Then** it is classified from hard GitHub facts alone and carries no inferred
  note — there is no discussion for a model to read
- **And** its row renders as a clean fact-only row, not as a failed or unavailable
  one; it is not marked `unverified`, since nothing was attempted

### 8.4 An issue with any conversation gets an inferred note
- **Given** an open issue with one or more comments
- **When** classified
- **Then** the model judges its disposition from the comment trail and supplies a
  short note and emoji, exactly as it does for a PR

### 8.5 A long-quiet open issue becomes stale on its own schedule
- **Given** an open issue with no activity for longer than
  `issue_stale_age_threshold`
- **When** classified
- **Then** it is bucketed Stale
- **And** that threshold is independent of the PR `stale_age_threshold`, because
  issues legitimately sit idle far longer without being abandoned

### 8.6 The status document presents issues separately from pull requests
- **Given** a store containing both PRs and issues
- **When** the document is rendered
- **Then** it ends with an Issues section, separated from the PR content by a
  horizontal rule, holding six sections, in this order: assigned issues awaiting
  the operator's response (TDD 8.18), issues assigned to the
  operator, issues they authored, issues they participate in, stale issues, and
  closed issues
- **And** the stale and closed sections are each split by the same three roles,
  so an archived issue still shows how the operator was involved; the three
  active sections are already per-role, so no table needs a Role column
- **And** the active and stale tables carry an Action column showing the issue's
  disposition as an emoji and a one- or two-word label (awaiting us, awaiting
  others, triage, or resolved; a dash where none applies, as a stale issue has
  none), so who
  owes the next move reads at a glance beside the inferred note; the closed
  tables do not, since a closed issue owes nothing
- **And** each bucket appears in exactly one place: a closed issue only under
  Closed, a stale issue only under Stale, and neither in an active section
- **And** the top-of-document summary reports issue counts alongside PR counts, so
  it remains a single at-a-glance view of everything tracked
- **And** the document title reflects that the document tracks more than PRs

### 8.7 Issues and pull requests coexist in one source of truth
- **Given** the store
- **When** issues and PRs are both persisted
- **Then** each issue is its own tagged document alongside the PR documents, and
  operator-set state on either survives a refresh (2.3)
- **And** a store written by a build that does not recognize issues preserves them
  rather than dropping them (2.5)

### 8.8 An unchanged open issue skips the provider call
- **Given** an open issue whose deterministic inputs — its comment count and its
  most recent trail event — are identical to what they were when the stored
  record was last classified, and that stored record was not itself unverified
- **When** the tool classifies the issue on a subsequent run
- **Then** it never calls the provider for this issue: the stored bucket, action,
  priority, companion, and emoji are carried forward verbatim
- **And** the GitHub fetch still runs in full beforehand — only the provider call
  is skipped, never the fact-gathering that would detect a change
- **Note** this mirrors 4.13 for the simpler issue trail, which has no CI,
  mergeability, or review-thread concepts — an issue's disposition depends only
  on how much has been said and when, so those are the only two inputs that need
  to match

### 8.9 A first-seen, changed, or previously-unverified issue always reaches the provider
- **Given** an open issue that either has no prior stored record, or has a prior
  record whose deterministic inputs (8.8) differ from the freshly fetched ones,
  or has a prior record marked unverified
- **When** the tool classifies the issue
- **Then** the provider is called as normal — the skip in 8.8 never applies, so a
  real change (a new comment, most obviously) is never mistaken for a repeat, and
  a previously degraded judgment is never cached forward as if it were settled
- **Note** an issue that was never worth judging in the first place (8.3, no
  conversation) has no fingerprint to compare — it is classified from hard facts
  alone either way, so 8.8/8.9 do not apply to it

### 8.10 An issue assigned to the operator is listed as assigned, whatever else ties them to it
- **Given** an issue assigned to the operator, which they may also have opened or
  commented on
- **When** the tool acquires the tracked set and renders the document
- **Then** the issue is listed under Assigned, in whichever of the active, stale
  or closed sections its bucket places it, and under no other role
- **And** once the assignment is removed, the next run lists it under whichever
  role still applies (Authored or Participating)

### 8.11 An open issue's own status is read and shown beside the model's note
- **Given** an open issue that has a status of its own on GitHub (Backlog, Todo,
  In progress or In review)
- **When** the tool acquires and renders the issue
- **Then** the status is shown in the issue's Status cell, as a fixed emoji for
  the status, its name, then the model's note, rendered from the fact itself
- **And** it is shown whether or not the model produced a note, including on a
  row left unverified
- **And** an issue with no status renders exactly as before

### 8.12 The status read is the issue's own, never a project board's
- **Given** an issue that also sits on a project board whose Status differs from
  the issue's own
- **When** the tool acquires the issue
- **Then** the issue's own status is the one read and shown, and no project
  board is read at all

### 8.13 A status the tool cannot read is unknown, never none
- **Given** an issue whose status cannot be read this run (GitHub returned an
  error for the read, as it could were the preview field withdrawn)
- **When** the tool completes the run
- **Then** the run succeeds and every other fact on the issue is acquired as usual
- **And** a status recorded on an earlier run is carried forward, not erased
- **And** an issue never read successfully shows no status
- **And** a successful read of an issue that now has no status clears the
  recorded one

### 8.14 A change of status is a change that reaches the provider
- **Given** an open issue whose conversation is unchanged since it was last
  classified but whose status differs from the stored one, including one that is
  otherwise idle and not yet due for a re-crawl
- **When** the tool acquires and classifies it
- **Then** it is re-crawled that run, and the provider is called as in 8.9 and
  told the status as evidence to account for when judging the action and the
  note, not as a verdict
- **And** an issue whose status is also unchanged still skips the provider (8.8)
- **And** an issue with no status is judged and cached exactly as before the
  status existed

### 8.15 The status never moves an issue between sections
- **Given** an issue whose status contradicts its GitHub state
- **When** the tool classifies and renders it
- **Then** the issue's section follows GitHub's open or closed state (8.2), and
  no rule derives its disposition from the status

### 8.16 A change of status notifies the operator
- **Given** an open issue whose status this run differs from the status stored
  when the run began, the stored value having been read successfully
- **When** the tool determines whether to notify (9.1)
- **Then** the issue is in the hook's payload, which states its previous and
  current status
- **And** the first successful read of an issue's status, an unread status
  (8.13), an unchanged status, and any status on a closed issue never put the
  issue in the set

### 8.17 A closed issue's outcome names its reason in words
- **Given** a closed issue, whatever its close reason
- **When** the tool renders its outcome
- **Then** the outcome states the reason in the words GitHub's own issue menu
  uses (e.g. Done, Not planned), led by its deterministic emoji, never the
  stored value

### 8.18 An assigned issue awaiting the operator is set apart in a table of its own
- **Given** an open issue assigned to the operator whose Action is awaiting us
- **When** the document is rendered
- **Then** it is listed under an Awaiting Our Action table that leads the active
  issue sections, ahead of Assigned, and not under Assigned
- **And** assigned issues with any other Action stay under Assigned, and authored
  or participating issues awaiting us stay in their own role sections
- **And** the Summary's Assignee row still counts every open assigned issue,
  across both tables
- **And** the Awaiting Our Action table has no Action column, since every row in
  it is awaiting us and the cell would only repeat the heading

### 8.19 An issue's labels are shown in its row, each marked with its colour
- **Given** an issue with one or more GitHub labels
- **When** the document is rendered
- **Then** every issue table shows the labels in a Labels column, in GitHub's
  order, each as the coloured dot nearest its label colour followed by its name
  in italics
- **And** a label added or removed upstream shows on the next run, even for an
  issue the tool does not re-crawl
- **And** an issue with no labels shows a dash

---

## 9. Notification hook

### 9.1 A hook fires on any status change to a tracked item
- **Given** a completed classification pass, each item compared against its own
  prior stored record (the store as read at the start of this run, before this
  run's own classification touches it)
- **When** the tool determines whether to notify
- **Then** it collects exactly the items whose status signature this run
  differs from the signature of their prior stored record, and fires the hook
  only when that set is non-empty
- **And** the signature is built from the fields that constitute the item's
  disposition — bucket, action (which fully determines the reviewer
  ball-holding a reader sees), the CI flag, priority, emoji, companion,
  close-reason, and the `LastActivity` timestamp, where a difference in only
  the emoji and companion prose is resolved by 9.9 to 9.11 rather than
  counting as a change outright — but **not** any
  `now`-relative value (Age, the rendered Updated column), which changes every
  run regardless of any judgment and would otherwise fire on every live item
- **And** an item whose signature did not change never appears in the set, even
  when the provider was freshly consulted to confirm it (an open PR re-judged
  to the same disposition, or an unverified judgment that leaves the disposition
  where it was)
- **And** a first-seen item (no prior stored record at all) never appears in
  the set either — there is nothing to diff against
- **Note** this reversed a narrower predecessor keyed on a bucket transition
  (`Bucket != priorBucket`): a reviewer PR that gained a pending review request
  changed its action, companion, and table placement while staying in the
  `open` bucket, so a bucket-only rule dropped it silently — the exact
  "someone is waiting on me" signal the operator most wanted
  (ANTI-PATTERNS #13); the bucket-transition rule had itself replaced an even
  narrower open-only rule (#12)

### 9.2 A within-bucket status change is notification-worthy
- **Given** a tracked item whose bucket did not change but whose disposition
  did — e.g. a reviewer PR that gained a pending review request (now awaiting
  our action), a submitter PR whose build went red, a priority raised to
  elevated, or an action moving changes_requested→merge_ready — for either a PR
  or an issue, treated identically
- **When** the tool determines whether to notify
- **Then** that item appears in the hook's payload, even though its bucket is
  unchanged
- **And** every bucket transition (Open→Merged, Open→Closed, Open→Stale,
  Stale→Open) still appears too, since a bucket change necessarily changes the
  signature — no transition that notified before stops
- **Note** this supersedes the prior bucket-transition-only contract; a review
  request landing on an already-open reviewer PR was the live miss that drove
  it (ANTI-PATTERNS #13), the same failure family as #12 with a distinct root
  cause — a predicate narrower than the item's whole status, rather than
  open-only-vs-any-transition

### 9.3 The hook payload carries the new state, not a diff
- **Given** a non-empty set of changed items (9.1)
- **When** the payload is built
- **Then** each entry carries the item's identity and its freshly judged
  bucket/action/companion/priority — never the item's previous state — because
  the hook exists to prompt a look at the status document, not to reconstruct
  history the document already is the record of
- **And** the payload also carries one short model-generated summary sentence
  covering the whole set, sized for a desktop notification rather than the
  document itself

### 9.4 The hook is a configured shell command receiving JSON on stdin
- **Given** `GSB_NOTIFY_HOOK` configured to a shell command
- **When** the hook fires (9.1)
- **Then** the tool writes the JSON payload (9.3) to that command's stdin and
  waits up to `GSB_NOTIFY_TIMEOUT` for it to exit
- **And** when `GSB_NOTIFY_HOOK` is unset, the hook mechanism is inert — no
  process is spawned, no summary is requested, and classification is unaffected

### 9.5 A failing or slow hook never fails the run
- **Given** the hook command exits non-zero, cannot be started, or exceeds
  `GSB_NOTIFY_TIMEOUT`
- **When** this happens
- **Then** the tool logs it and continues — the status document has already
  been written by this point, and a broken notification integration must never
  be the thing that breaks the dashboard

### 9.6 The payload's model-derived text is sanitized to natural language, never left as potential code
- **Given** the notification payload (9.3), whose `summary` and every
  `change.companion` are model-generated text ultimately traceable back to
  GitHub content the operator does not control (a PR title, description,
  comment, or issue body, potentially written by someone else)
- **When** the tool builds the payload
- **Then** both fields are stripped of every character outside natural-language
  prose and emoji before the payload is marshaled — Unicode letters, marks,
  digits, spaces, and ordinary punctuation (including quotes and apostrophes)
  are kept; the characters that actually enable command substitution or
  chaining (backtick, `$`, `\`, `;`, `|`, `&`, angle brackets, every
  bracket/brace/parenthesis) and control characters are dropped, not escaped
- **And** quotes are deliberately preserved rather than stripped: they are
  ordinary prose, and with substitution/chaining already removed, a lone
  quote cannot invoke a command on its own — a downstream consumer is
  expected to quote these fields correctly when building its own notification
  call, standard shell-scripting discipline rather than a special burden
- **And** this makes the guarantee real for the characters that matter most:
  a downstream consumer that blindly forwards the JSON to a shell, `eval`, or
  another interpreter cannot be tricked into command substitution or command
  chaining, because those characters are structurally absent from the string
- **And** the same sanitization is applied preventatively on the way in, too:
  a companion note is sanitized before it becomes part of the prompt text
  sent to the provider for the summary call, not only after the provider
  responds — narrowing the prompt-injection surface a crafted GitHub comment
  could exploit to steer that call, on top of (not instead of) sanitizing
  whatever the provider ultimately returns
- **And** `GSB_NOTIFY_HOOK` itself is trusted operator configuration, invoked
  as a fixed command; sanitization exists for the untrusted content flowing
  through that trusted command, not for the command itself (SCHEMA §
  Notification hook, trust boundary)

### 9.7 A leaked reasoning trace never reaches the hook as the summary
- **Given** a Summarize call answered by a "thinking" one-shot model (e.g.
  GLM-4.7-Flash under Ollama, the fallback slot) that narrates its reasoning
  before answering — drafting and revising candidate sentences, and
  potentially echoing summaryPrompt's own instructions back verbatim
  ("Constraint 1: exactly one short sentence...")
- **When** the response is extracted
- **Then** Ollama's own CLI convention — a literal `...done thinking.` line
  preceding the real answer — is used to discard everything before it, the
  same handling extractJSON already applies on the classification path
  (provider/parse.go); a response with no such marker (a non-thinking model,
  or the session/Kiro path, which never narrates) is considered in full,
  unchanged from before
- **And** as a backstop behind that cutoff, an extracted candidate is rejected
  — treated as a failed attempt, not returned — when it is far longer than a
  genuine "one short sentence... fit for a desktop notification toast" could
  plausibly be, or when it contains one of a small set of substrings that only
  appear in the prompt's own instructions or in a model talking about the
  prompt (e.g. "desktop notification toast", "constraint 1", "the prompt
  asks") — a real summary sentence has no reason to contain either
- **And** a rejected candidate degrades exactly like any other failed
  Summarize attempt (6.9): the fallback provider gets its own attempt if one
  is configured, and the plain non-model string is used if not — the prompt
  and a model's reasoning about the prompt are for the model's own inference
  only, never for the delivered notification, under any failure mode
- **Note** this is the live-verification-only defect class again
  (ANTI-PATTERNS #6): notify's extraction had no equivalent of
  provider/parse.go's thinking-trace handling, and every existing Summarize
  test used a clean canned response, so the gap passed a fully green suite
  and was only caught by reading an actual delivered desktop notification

### 9.8 The notify decision is visible at the default log level
- **Given** any completed run, hook configured or not
- **When** the notify step runs
- **Then** it logs one INFO line stating how many items changed this run and
  whether the hook fired, was inert because no hook is configured, or found
  nothing changed — so a run that correctly stayed quiet is distinguishable in
  the log from one that silently swallowed a change, at the default level
  without `-verbose`
- **Note** this closes the second half of ANTI-PATTERNS #13: the predecessor
  logged its skip at `Debug`, so at the default INFO level a silently-swallowed
  change was indistinguishable from a run that correctly stayed quiet — a
  change-detector that fails by *not firing* leaves no error to notice, so its
  decision must be visible where the operator will actually see it

### 9.9 A prose-only difference is not counted as a change outright
- **Given** an item whose hard fields (bucket, action, CI flag, priority,
  close-reason, `LastActivity`) are identical to its prior stored record's, and
  whose companion note or emoji differs from the prior record's
- **When** the tool determines whether to notify (9.1)
- **Then** the item is held back from the changed set and routed to the Prose
  Diff Checker (9.10) instead
- **And** an item with any hard-field difference is counted as changed
  immediately and is never routed to the Prose Diff Checker
- **Note** a re-judged item reworded its note while nothing about it had moved,
  and each reword fired a notification

### 9.10 The Prose Diff Checker judges the run's held-back items in one batch
- **Given** the items held back by 9.9 in one run
- **When** at least one item is held back
- **Then** the old and new note and emoji of every held-back item are sent to
  the Prose Diff Checker in a single call, which judges each pair on whether
  the new note differs in meaning from the old
- **And** when no item is held back, the Prose Diff Checker is not called at
  all
- **Note** the Prose Diff Checker is a small, cheap model; one call per run
  keeps its cost independent of how many items were reworded

### 9.11 Only a meaningful difference joins the changed set
- **Given** the Prose Diff Checker's verdict for a held-back item
- **When** it judges the new note meaningfully different from the old
- **Then** the item joins the changed set and appears in the hook payload
- **And** when it judges the notes equivalent, the item never notifies

### 9.12 The stored record always takes the new note
- **Given** a held-back item, whatever the Prose Diff Checker decides
- **When** the tool persists the run
- **Then** the stored record carries the freshly judged note and emoji, never
  the prior ones

### 9.13 The Prose Diff Checker is its own provider slot
- **Given** `GSB_PROSE_DIFF_PROVIDER` (default: the primary's provider name) and
  `GSB_PROSE_DIFF_MODEL` (default: `claude-haiku-4.5` for `kiro`, otherwise the
  provider's own default)
- **When** the slot is constructed
- **Then** it goes through the same construction path as the primary and
  fallback slots (6.12), and any supported provider name, including `ollama`,
  may fill it
- **And** each call is bounded by its own timeout, `GSB_PROSE_DIFF_TIMEOUT`,
  independent of the primary's and the fallback's

### 9.14 The Prose Diff Checker falls back like summarization does
- **Given** a fallback provider is configured (6.12)
- **When** the Prose Diff Checker's single attempt fails, times out, or returns
  a response that cannot be parsed
- **Then** the same fallback provider gets its own single attempt at the same
  batch (6.15), bounded by three times `GSB_PROSE_DIFF_TIMEOUT` (the same rule
  as the summary's fallback)
- **And** the outcome is logged at the levels of 6.16: WARN when the primary
  fails and the fallback will be tried, INFO when the fallback succeeds, ERROR
  when it also fails
- **Note** a local model suits this call: the prompt is a few short sentences
  per item and the answer is a one-word verdict per item

### 9.15 A checker failure notifies rather than hiding a change
- **Given** the Prose Diff Checker and its fallback (if any) both failed for
  the batch, or the batch response has no parseable verdict for an item
- **When** the tool builds the changed set
- **Then** every item without a verdict is counted as changed, the failure is
  logged at WARN naming the number of items affected, and the run continues
- **Note** a failed check must not silently swallow a change the operator
  wanted; a false alarm is the cheaper error here

### 9.16 The Prose Diff Checker's prompt carries only sanitized text
- **Given** the old and new notes of a held-back item, both derived from
  untrusted GitHub content
- **When** the batch prompt is built
- **Then** each note is sanitized as in 9.6 before it enters the prompt

---

## 10. Operator pins

An operator pin is a standing instruction to track a specific PR under a chosen
role, whether or not any GitHub search discovers it. The pin is its own
`!pinned-pr` document, separate from the `!pr` record it produces, so operator
intent and derived state stay cleanly separated. These rubrics span acquisition
(§1), the store (§2), render (§3), and a pin-mutation CLI.

### P.1 A pinned PR is force-included in the tracked set
- **Given** a `!pinned-pr` document for `owner/repo#N` with a role
- **When** the tool acquires the tracked set
- **Then** `owner/repo#N` is fetched and classified as a tracked PR even when
  none of the `author:` / `review-requested:` / `reviewed-by:` searches return
  it, and it renders in the role-split section for its pinned role

### P.2 A pinned role wins over the discovered role
- **Given** a `!pinned-pr` for `owner/repo#N` pinned as one role
- **And** the searches independently discover `owner/repo#N` under a different
  role (e.g. pinned `reviewer` but the operator authored it)
- **When** the tool classifies and renders
- **Then** the record carries the **pinned** role, and the override is logged
  (the decision, the PR identifier, discovered-vs-pinned role) so it is never
  silent
- **Note** this is the deliberate, durable operator override — distinct from the
  silent transient mis-filing ANTI-PATTERNS #11 guards against; the search-merge
  and its incomplete-results abort still run first, unchanged

### P.3 A pinned PR settles like any tracked PR and stays pinned
- **Given** a pinned PR that has since merged or closed
- **When** the tool re-runs
- **Then** it flows through the normal terminal-skip carry-forward and renders in
  the Merged/Closed (or reviewer Done) table, and the `!pinned-pr` document
  persists — the PR is not auto-unpinned and does not disappear
- **And** its pinned role is re-stamped from the pin each run (the pin, not the
  carried record, is the source of truth for role)

### P.4 `--pin` writes only the pin document, with no GitHub call
- **Given** the CLI invoked as `--pin owner/repo#N=submitter` (or `=reviewer`)
- **When** it runs
- **Then** it reads the store, adds (or updates) exactly one `!pinned-pr`
  document for `owner/repo#N` with that role, writes the store, and exits —
  making no GitHub request and touching no `!pr`/`!issue` document
- **And** a malformed target (`owner/repo#N` not parseable, or a role outside
  {submitter, reviewer}) is rejected with a non-zero exit and no store write

### P.5 `--unpin` removes only the pin document
- **Given** a `!pinned-pr` for `owner/repo#N` in the store
- **When** the CLI is invoked as `--unpin owner/repo#N`
- **Then** that `!pinned-pr` document is removed and the store written; any `!pr`
  document for `owner/repo#N` is left untouched
- **And** on the next pipeline run the PR is tracked only if a search
  independently discovers it (under its natural role); otherwise it is no longer
  force-included
- **And** `--unpin` of a PR that has no pin document exits cleanly (idempotent),
  reporting nothing to remove

### P.6 The pin document coexists and round-trips
- **Given** a store holding `!pr`, `!issue`, and `!pinned-pr` documents
- **When** the tool reads and rewrites it with upstream unchanged
- **Then** all three document types are preserved, the `!pinned-pr` documents
  validate (require repo, positive number, a valid role), and an unrecognized
  tag is still round-tripped verbatim (extends 2.5)

### P.7 A bad pin is skipped, not fatal
- **Given** a `!pinned-pr` for a PR that returns 404 on fetch (typo'd or deleted)
- **When** the tool acquires
- **Then** the bad pin is logged loudly and skipped, the rest of acquisition
  proceeds normally, and the `!pinned-pr` document is left in place for the
  operator to fix or `--unpin`
- **Note** deliberate narrow exception to 1.2 (acquisition-failure-is-fatal),
  scoped to the per-pin fetch because a pin is operator-supplied input, not a
  systemic API failure

### P.8 Pinned PRs render with a marker
- **Given** a rendered PR that originates from a `!pinned-pr`
- **When** the Markdown is rendered
- **Then** its row carries the pin marker (📌), distinguishing it from a
  naturally-tracked PR of the same role/bucket
- **And** a PR with no matching `!pinned-pr` renders without the marker,
  unchanged from today

### P.9 The store lock serializes the CLI and the pipeline
- **Given** a pipeline run holding the store lock
- **When** `--pin`/`--unpin` is invoked concurrently
- **Then** the CLI waits (bounded) for the lock, performs its mutation once the
  pipeline releases, and neither writer's changes are lost
- **And** if the bounded wait elapses, the CLI exits non-zero with a "store
  busy, retry" message rather than blocking indefinitely or clobbering
- **And** a lock left behind by a hard-killed process is reclaimed once older
  than a generous age floor, so a crash cannot wedge the store permanently

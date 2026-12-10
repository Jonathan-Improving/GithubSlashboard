# Schema Reference

Field-level contracts for the two boundaries TECH.md points at: the YAML source of
truth, and the provider hand-off. TECH.md describes where these sit in the
architecture; this document defines their exact shapes.

## Enumerated vocabularies

All status-like values are drawn from closed sets, validated before use (TDD 6.6).
An LLM response outside these sets is invalid and drives the retry/unverified path.

### `bucket`

The top-level classification of a PR.

| Value | Meaning |
|-------|---------|
| `open` | Live PR; carries an `action` (see below). |
| `stale` | No further action expected (TDD 5). Open PRs only. |
| `merged` | Immutable ground fact from GitHub (TDD 4.1). |
| `closed` | Closed unmerged; carries a `close_reason` (TDD 4.2). |

### `action` (open PRs)

The finite set of actions a live PR may be waiting on.

| Value | Meaning |
|-------|---------|
| `awaiting_review` | Waiting on a reviewer to act. |
| `changes_requested` | Author must address review feedback. Also assigned deterministically while any non-author reviewer's latest verdict is changes-requested, that reviewer has not been asked to review again since (TDD 4.9b), and no thread is unresolved. |
| `author_active` | Author is actively iterating. |
| `unassigned` | No reviewer assigned yet. |
| `blocked_external` | Waiting on something outside this PR (another PR, a decision). |
| `merge_ready` | Approved and mergeable; awaiting a maintainer to merge (not the author's move). |
| `conflicted` | The PR conflicts with its base branch and the author must resolve it. |
| `merge_blocked` | GitHub reports the PR as blocked from merging by an unmet branch-protection requirement (a required review, check, or signature) — distinct from a conflict. |
| `review_feedback` | Reviewers left line comments the author has not yet resolved. |

Unlike every other `action` — which the provider *infers* from the event trail —
`conflicted`, `merge_blocked`, and `review_feedback` are assigned
**deterministically** from hard GitHub facts, not from the trail, and only for
`role: submitter` PRs (neither a conflict, a merge block, nor unresolved feedback
on a PR the operator merely reviews is theirs to resolve). None is a value the
provider may return; the classifier applies them in code. `review_feedback` comes
from the PR's review-thread resolution state —
the count of threads that are unresolved, not outdated, and not answered by the
author (their latest comment is not the author's, TDD 4.9c) — and matters because
an approval can coexist with still-open comments: the model reads that as
"conditionally approved", which wrongly implies the ball is elsewhere when it is
with the author. `merge_blocked` comes from GitHub's own `mergeable_state`
computation (`blocked`), fetched on the same call that already provides
mergeability — GitHub does not detail *why* it is blocked in that response, and
the branch-protection endpoint that would is frequently unavailable to a
read-only token on a repository the operator does not administer (ISSUES § C), so
the row states the fact without guessing a cause. `dirty` (conflict) and
`blocked` are mutually exclusive states GitHub reports, so `conflicted` and
`merge_blocked` are never both true from the same data — but if a future GitHub
change ever made that possible, `conflicted` wins, being the harder blocker.
Neither override applies to the `stale` bucket or the merged/closed floors.

The `action` value alone does not say *whose* move clears the block — a
required review GitHub is still waiting on from a reviewer it already asked is
one of the causes `blocked` conflates, and that is not the author's to clear.
The submitter render split (render.go `ballWithSubmitter`) therefore also
consults the run-local `PendingReviewers` fact — true when GitHub's own
`requested_reviewers`/`requested_teams` on the same single-PR call list anyone
who has not yet reviewed — before placing a merge-blocked PR in "Awaiting Our
Action"; with a pending reviewer it renders under "Open — Awaiting Review"
instead, same as a plain `awaiting_review` row (TDD 4.7a). `PendingReviewers`
is a persisted `!pr` field (`pending_reviewers`). So is `review_required`,
true when GitHub's review decision reads review-required (a required approving
review is unmet): a merge-blocked PR with it set is likewise placed under
"Open — Awaiting Review", since only a maintainer can supply the review even
when the author cannot request one (TDD 4.7a).
See TDD 4.7 (conflicted), TDD 4.7a (merge blocked), and TDD 4.9 (review feedback).

A **failing build is deliberately not in this enum.** It is an equally hard
GitHub fact, but `action` holds one value while CI state and review state are
independent: expressing a red build here would force it to displace whatever
review-derived disposition the PR also carries, so an unaddressable build failure
could conceal a reviewer's request the operator *could* act on. It is therefore
carried as the separate `ci_failing` flag on the `!pr` document, and both facts
render side by side (TDD 4.10–4.12a).

`awaiting_review` may likewise be assigned **deterministically** — not only
inferred: for a `role: reviewer` PR that GitHub currently shows a pending review
request on the operator for (the "please review" banner, surfaced by the
review-requested search), the classifier sets `awaiting_review` in code,
overriding whatever the trail implied, and such a PR is never bucketed `stale`.
The provider may still return `awaiting_review` from the trail; the deterministic
path only forces it when the live request is present. See TDD 4.8.

### `close_reason` (closed-unmerged PRs)

| Value | Meaning |
|-------|---------|
| `superseded` | Replaced by another PR or plan. |
| `cancelled` | Contributor or stakeholder discarded it. |
| `stale` | Closed due to inactivity. |
| `invalid` | Opened in error. |

### `priority`

| Value | Meaning |
|-------|---------|
| `neutral` | No urgency signal in the event trail. |
| `elevated` | Event trail signals urgency (TDD 4.6). |

### `role`

| Value | Meaning |
|-------|---------|
| `submitter` | The operator authored the PR. |
| `reviewer` | The operator was requested to review it. |

### `provider`

Records which provider slot produced an item's current judgment (TDD 6.11–6.16).
Shared, unlike `bucket`/`action`, between the `!pr` and `!issue` documents —
provenance is not entity-specific.

| Value | Meaning |
|-------|---------|
| `primary` | The primary provider produced the judgment, or no judgment was attempted this run (an immutable floor with floor notes skipped, or an exhausted retry budget with no fallback rescue) — the deterministic default whenever there is no real provenance to report. |
| `fallback` | The primary provider's retry budget was exhausted and the configured fallback provider then produced a valid judgment. |

Unlike every other flag/enum on these documents (`ci_failing`, `unverified`,
`input_fingerprint`), this field is **always written explicitly** — never
`omitempty`. The operator deliberately chose full disclosure over the
absence-means-primary convention used elsewhere, so a reader of the raw YAML
never needs to know an omission convention to tell a primary-judged row from a
fallback-judged one. The one exception is a record written before this field
existed: an empty string is tolerated by validation (not rejected), but the
classifier stamps a real value on every fresh judgment going forward.

---

## Issue vocabularies

Issues are a second tracked entity with their own closed sets. The sets are
deliberately separate from the PR ones rather than a widened union: an issue has
no merge, its close reason is a hard GitHub fact rather than an inference, and it
carries none of the review machinery, so an action that is meaningless for one
entity is not even parseable for it.

### `bucket` (issues)

| Value | Meaning |
|-------|---------|
| `open` | Live issue; carries an `action` (see below). |
| `stale` | No further action expected; set by operator override or the issue age threshold (TDD 8.5). |
| `closed` | Immutable ground fact from GitHub; carries a `close_reason` (TDD 8.2). |

There is no `merged` bucket — an issue cannot be merged.

### `action` (open issues)

| Value | Meaning |
|-------|---------|
| `awaiting_response` | Someone has asked the operator something; the ball is with us. |
| `awaiting_others` | The operator is waiting on someone else. |
| `triage` | No engagement yet. Also the deterministic disposition of an issue with no comments (TDD 8.3) and the conservative fallback when judgment is unavailable. |
| `resolved_pending_close` | The substance is settled; only the close remains. |

### `close_reason` (closed issues)

Taken **verbatim from GitHub's own `state_reason`** — a hard fact, never inferred
(TDD 8.2). This is the meaningful simplification over the PR path, where the
sub-reason is a model judgment.

| Value | Meaning |
|-------|---------|
| `completed` | Closed as done. |
| `not_planned` | Closed as won't-do. |
| `duplicate` | Closed as a duplicate of another issue. |
| `reopened` | GitHub reports the issue as having been reopened. |

A closed issue for which GitHub supplies no `state_reason` (older issues predate
the field) is recorded as `completed`: it was closed deliberately, and the schema
requires a reason on a closed row.

### `role` (issues)

| Value | Meaning |
|-------|---------|
| `assignee` | The operator is assigned the issue, whether or not they opened it or commented on it: an assignment is an explicit ask (TDD 8.1, 8.10). |
| `author` | The operator opened the issue and is not assigned it. |
| `participant` | The operator commented on the issue, did not open it, and is not assigned it. |

An issue more than one search lists takes the highest-ranked role: `assignee`,
then `author`, then `participant`. The role is re-derived from each run's
searches, so a stored role is never carried over unchanged.

`priority` is shared with the PR vocabulary unchanged.

---

## YAML store

The source of truth is one YAML file containing a stream of documents, each tagged
with its entity type. Pull requests are tagged `!pr` and issues `!issue`, and an
operator pin (an explicit tracking instruction, § `!pinned-pr` document below) is
tagged `!pinned-pr`; the tag is the extension point that lets further entity
types be added later without restructuring existing data, and a document whose
tag this build does not recognize is round-tripped verbatim rather than dropped
(TDD 2.5).

### `!pr` document

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `repo` | `string` | yes | `owner/name` of the repository. |
| `number` | `int` | yes | PR number within the repo. |
| `title` | `string` | yes | PR title. |
| `url` | `string` | yes | Canonical PR URL. |
| `role` | `role` | yes | Whether the operator is submitter or reviewer. |
| `created` | `date` | yes | PR creation date (ISO-8601). |
| `bucket` | `bucket` | yes | Classification. |
| `action` | `action` | no | Present iff `bucket: open`. |
| `close_reason` | `close_reason` | no | Present iff `bucket: closed`. |
| `priority` | `priority` | yes | Inferred urgency. |
| `companion` | `string` | no | Inferred note, 3–14 words (config bounds). Absent when `unverified`. |
| `emoji` | `string` | no | Model-inferred single-glyph summary that prefixes the note cell when rendered. Absent when `unverified` or notes were skipped. |
| `unverified` | `bool` | no | `true` when model judgment could not be obtained (TDD 6.4/6.5); status then reflects raw flags and is not authoritative. |
| `ci_failing` | `bool` | no | `true` when an open submitter PR's head commit has one or more failing *required* checks (any failing check when none is required or requiredness is unknown, TDD 4.10). A hard fact from GitHub's check-run conclusions, never inferred. It is a **flag rather than an `action` value** because CI state and review state are orthogonal and `action` is single-valued — routing a red build through `action` would force it to shadow the PR's review-derived disposition (TDD 4.10, 4.11). Never set for `role: reviewer` or on the merged/closed floors. |
| `review_required` | `bool` | no | `true` when, at the PR's last crawl, GitHub's review decision read review-required. A hard fact, never inferred. Placed alongside `pending_reviewers` for merge-blocked submitter PRs (TDD 4.7a); persisted for the same reason (TDD 1.28). Only meaningful on an open PR. |
| `pending_reviewers` | `bool` | no | `true` when, at the PR's last crawl, GitHub listed one or more requested reviewers (or teams) who had not yet reviewed. A hard fact, never inferred. It decides whether a merge-blocked submitter PR is waiting on a reviewer or on the operator (TDD 4.7a), and is persisted so a PR the revisit schedule skips is still placed correctly (TDD 1.28). Only meaningful on an open PR. |
| `operator_stale` | `bool` | no | Operator's manual Stale override; preserved across runs (TDD 2.2). |
| `last_activity` | `date-time` | no | When someone last acted on the PR: its most recent trail event or push, leaving out the CI and review-decision summaries, whose times automation sets (TDD 5.5). Persisted (unlike the trail it derives from) because a terminal PR is carried forward without a re-crawl, so the stored value is the only activity date such a row has; rendered as the Updated column on live tables. Absent on a record written before the field existed, in which case it is backfilled from `merged_at`/`closed_at` for a terminal PR and rendered as a dash otherwise. |
| `last_queried` | `date-time` | no | When acquisition last crawled the PR successfully: the moment that run's acquisition began. Compared with the search result's `updated_at` (the activity gate) and with the idle-age revisit interval to decide whether an open or stale PR is crawled or carried forward (TDD 1.9 to 1.21). A carried-forward record keeps its stored value. Absent on a record never crawled since the field existed, which is therefore crawled. |
| `input_fingerprint` | `string` | no | Opaque hash of every deterministic input to an open PR's judgment (the most recent trail event, `ci_failing`, unresolved review-thread identities (node IDs), mergeability, and pending-review-request state). Not itself meaningful — used only for equality comparison on the next run to detect that nothing worth re-judging happened, so the provider call is skipped and the row's `bucket`/`action`/`priority`/`companion`/`emoji` are carried forward verbatim (TDD 4.13). An unfinished mergeability reading (GitHub still computing it) matches a fingerprint taken under any finished reading and keeps that stored value (TDD 4.13a). Never set when `unverified`, so a degraded judgment is never mistaken for a cache. Absent on a record written before the field existed or on a merged/closed/stale PR, for which the provider call is either skipped for other reasons or not this comparison's concern. |
| `provider` | `provider` | yes | Which provider slot produced this PR's current judgment (TDD 6.16). Always written explicitly (see § `provider` above) — the one exception is a record written before this field existed, which validates with an empty value. |
| `merged_at` | `date` | no | Present iff `bucket: merged`. |
| `closed_at` | `date` | no | Present iff `bucket: closed`. |

Fields the tool derives on each run are overwritten; `operator_stale` (and any
future operator-set field) is preserved on merge.

**Example:**

```yaml
--- !pr
repo: valkey-io/valkey-glide-ruby
number: 100
title: "feat(ruby): structured search builder API"
url: https://github.com/valkey-io/valkey-glide-ruby/pull/100
role: submitter
created: 2026-08-21
bucket: open
action: changes_requested
priority: elevated
companion: mitigating QA findings
emoji: 🔧
provider: primary
```

### `!issue` document

An issue is its own tagged document in the same stream (TDD 8.7). A store written
by a build that predates issues preserves these documents rather than dropping
them, and vice versa (TDD 2.5).

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `repo` | `string` | yes | `owner/name` of the repository. |
| `number` | `int` | yes | Issue number within the repo. |
| `title` | `string` | yes | Issue title. |
| `url` | `string` | yes | Canonical issue URL. |
| `role` | `role` (issue) | yes | Whether the operator is assigned, authored, or participates. |
| `created` | `date` | yes | Issue creation date (ISO-8601). |
| `bucket` | `bucket` (issue) | yes | Classification. |
| `action` | `action` (issue) | no | Present iff `bucket: open`. |
| `close_reason` | `close_reason` (issue) | no | Present iff `bucket: closed`; GitHub's `state_reason`. |
| `planning_status` | `string` | no | The issue's own status as GitHub shows it (Backlog, Todo, In progress, In review), read for an open issue. Absent when the issue has none, or none has been read yet. A status that could not be read this run keeps the stored value (TDD 8.13). Not a Projects v2 board's Status field. |
| `labels` | list of `{name: string, color: string}` | no | The issue's current GitHub labels, in GitHub's order; `color` is GitHub's six hex digits without `#`. Refreshed from the search on every run, a carried record included. Absent when the issue has none. Rendered as the Labels column, each label as its colour's nearest dot and its name in italics. |
| `priority` | `priority` | yes | Inferred urgency. |
| `companion` | `string` | no | Inferred note, 3–14 words (config bounds). Absent when the issue had no conversation to judge (TDD 8.3) or judgment was unavailable. |
| `emoji` | `string` | no | Model-inferred single-glyph summary prefixing the note cell. Absent whenever `companion` is. |
| `unverified` | `bool` | no | `true` when model judgment was attempted and could not be obtained. A note-less zero-comment issue is **not** unverified — nothing was attempted (TDD 8.3). |
| `operator_stale` | `bool` | no | Operator's manual Stale override; preserved across runs (TDD 8.7). |
| `last_activity` | `date-time` | no | Timestamp of the issue's most recent trail event; persisted and rendered as the Updated column, for the same reason as on a `!pr` document. Backfilled from `closed_at` for a closed issue when absent. |
| `last_queried` | `date-time` | no | When acquisition last crawled the issue successfully, with the same meaning and use as on a `!pr` document. |
| `provider` | `provider` | yes | Which provider slot produced this issue's current judgment (TDD 6.16). Mirrors the `!pr` document's field; see § `provider` above. |
| `closed_at` | `date` | no | Present iff `bucket: closed`. |

**Example:**

```yaml
--- !issue
repo: valkey-io/valkey-glide
number: 1234
title: "Ruby client: FT.SEARCH returns stale cursor"
url: https://github.com/valkey-io/valkey-glide/issues/1234
role: participant
created: 2026-07-14
bucket: open
action: awaiting_response
priority: neutral
companion: maintainer asked for repro steps
emoji: ❓
provider: primary
```

An issue with no conversation carries no note at all:

```yaml
--- !issue
repo: valkey-io/valkey-samples
number: 12
title: "Add a Ruby example for cluster mode"
url: https://github.com/valkey-io/valkey-samples/issues/12
role: author
created: 2026-08-02
bucket: open
action: triage
priority: neutral
provider: primary
```

### `!pinned-pr` document

An operator pin: a standing instruction to track a specific PR under a chosen
role, whether or not any GitHub search discovers it (TDD P.1). It is a distinct
document from the `!pr` it produces — the pin carries only the operator's intent
and persists independently, so unpinning removes the intent without disturbing
the derived record, and a not-yet-crawled pin never renders a blank `!pr`. It is
added or removed only by the `--pin`/`--unpin` CLI (§ CLI store mutations below),
never by the pipeline, which reads pins but does not write them.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `repo` | `string` | yes | `owner/name` of the repository. |
| `number` | `int` | yes | PR number within the repo. |
| `role` | `role` | yes | The role the PR is tracked under: `submitter` or `reviewer`. It reuses the `!pr` role vocabulary — a pin's role is exactly the role its resulting `!pr` carries. On conflict with a search-discovered role, the pin wins (TDD P.2). |

The pin holds no derived state at all — no title, bucket, or judgment. Those
live on the `!pr` record the pin produces, which is written, judged, and settled
by the normal pipeline exactly as for a search-discovered PR (TDD P.3).

**Example:**

```yaml
--- !pinned-pr
repo: valkey-io/valkey-glide
number: 100
role: reviewer
```

### CLI store mutations

`--pin` and `--unpin` are standalone store mutations, distinct from the
acquire→classify→persist→render pipeline: each reads the store, edits exactly one
`!pinned-pr` document, writes the store, and exits, making no GitHub request and
no provider call (TDD P.4, P.5). They require no `GITHUB_TOKEN`, since they touch
no network.

| Invocation | Effect |
|------------|--------|
| `--pin owner/repo#N=submitter` / `=reviewer` | Add a pin for `owner/repo#N` under the given role, or update the role if a pin for it already exists. A malformed target (unparseable `owner/repo#N`, or a role outside {submitter, reviewer}) is rejected with a non-zero exit and no store write. |
| `--unpin owner/repo#N` | Remove the pin for `owner/repo#N`, leaving every `!pr`/`!issue` untouched. Unpinning a PR with no pin is a clean no-op (idempotent). |

Both the CLI mutations and the pipeline take an exclusive lock on a sibling
lockfile (`<store>.lock`) across their whole read→write critical section, so a
pin edit and a concurrent crawl are serialized and neither loses its write (TDD
P.9). A CLI mutation waits (bounded) for a running pipeline to release; a
pipeline that finds the lock held by another pipeline exits without waiting, as
an overrun of the prior scheduled run does today. A lock orphaned by a hard kill
is reclaimed once older than a generous age floor, so a crash cannot wedge the
store permanently.

---

## Provider hand-off

Classification hands the provider one item's event trail and expects one
structured response. Transport is the provider subprocess's stdin/stdout, or the
verdict tool for a session provider (TECH.md § Provider).

### Provider construction

A provider is built from a name and a model (`provider.Options{Name, Model,
...}`) — there is no independently-configured invocation kind and no raw
command line (TDD 6.11): `provider.KindForName` is the single closed mapping
from name to kind, currently `kiro` → session, `claude` and `ollama` → oneshot, and it is
the only place in the codebase that pairs a name with a kind. Passing an
unrecognized name is a construction error; there is no way to request a name
with the "wrong" kind, since kind is never a parameter.

**Primary and fallback are the same kind of slot** (TDD 6.12): both are built
through the identical `provider.Options` shape. The fallback, when configured
(`GSB_FALLBACK_PROVIDER` non-empty), is invoked only after the primary's own
retry budget (`llm_retry_cap`, TDD 6.4) is fully exhausted, from a fresh
attempt count — never interleaved with the primary's own attempts (TDD 6.13).
If the fallback's own retry budget is also exhausted, the result is
`unverified` exactly as if no fallback were configured (TDD 6.14). The same
trigger rule applies to both the classification hand-off below and the
notification hook's `Summarize` contract (SCHEMA § Summarize contract).

| Config | Selects |
|--------|---------|
| `GSB_PROVIDER` / `GSB_PROVIDER_MODEL` | The primary provider's name and model. |
| `GSB_FALLBACK_PROVIDER` / `GSB_FALLBACK_PROVIDER_MODEL` | The fallback provider's name and model. Empty `GSB_FALLBACK_PROVIDER` (the default) disables the fallback entirely — behavior is then unchanged from before this feature existed. |
| `GSB_PROVIDER_TIMEOUT` | Bounds a single primary call (TDD 6.5). Defaults to 90 seconds, which suits a session harness; raise it when the primary is a local model that serves requests one at a time, or every call after the first in a parallel batch times out while queued. |
| `GSB_FALLBACK_PROVIDER_TIMEOUT` | Bounds a single fallback call, independently of the primary's own timeout (TDD 6.17). Defaults to three times the primary's timeout — discovered necessary by live verification: a one-shot local-model fallback can legitimately take longer per call than a session-based primary, so sharing one bound would either make the fallback unusably tight or make an ordinary primary hang take proportionally longer to detect. |

The hand-off is **generic over entity**. One request shape, one parser, and one
retry loop serve both pull requests and issues; what differs is the vocabulary,
which travels *in the request* rather than being fixed by the transport. That is
why `bucket`, `action`, and `close_reason` are plain strings in the response
below: membership is checked against the vocabulary this request supplied, and the
value is then parsed into the entity's own typed enum by the classifier
(`ParseAction` for a PR, `ParseIssueAction` for an issue). Keeping them strings at
the boundary is what lets each entity's enum stay a tight closed set instead of a
union of both.

### Request (to provider)

The provider is given the item's identifying context and its chronological event
trail. Deterministic flags are not sent separately — flag changes appear as events
in the trail, so the latest authoritative event governs (TDD 4.4).

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `entity` | `"pull_request" \| "issue"` | yes | What is being judged, so the prompt and the response vocabulary match the item's own rules. |
| `repo` | `string` | yes | `owner/name`. |
| `number` | `int` | yes | PR or issue number. |
| `role` | `string` | yes | Operator's relationship to the item. Entity-specific: `submitter`/`reviewer` for a PR, `assignee`/`author`/`participant` for an issue. Valid values are named in `constraints.roles`. |
| `operator` | `string` | no | The operator's own GitHub login. Lets the model tell which event-trail authors are the operator versus other people, so it can judge whose court the ball is in — an unresolved thread or question the operator raised waits on the other party, not on the operator, and the operator having already reviewed means the next move is not theirs unless someone has since asked them for something. Omitted when unknown, in which case the model falls back to `role` and the trail alone. |
| `github_state` | `string` | yes | Raw upstream state, so the model honors the immutable floors. `open`/`closed`/`merged` for a PR (draft is not a state here — it is an open-PR sub-attribute that flows through the trail as ready/draft transitions, TDD 4.4); `open`/`closed` for an issue, which has no merged state. |
| `planning_status` | `string` | no | The issue's own status (Backlog, Todo, In progress, In review). Evidence the judgment accounts for, not a verdict (TDD 8.14). Omitted for a PR and for an issue with none. |
| `events` | `event[]` | yes | Chronological event trail. |
| `constraints` | `object` | yes | The word bounds and the valid enum vocabularies **this entity's** response must satisfy. |

### `constraints`

| Field | Type | Description |
|-------|------|-------------|
| `companion_words_min` / `companion_words_max` | `int` | Word bounds on the inferred note. |
| `buckets` | `string[]` | Legal `bucket` values for this entity. |
| `actions` | `string[]` | Legal `action` values for this entity. Excludes any value the classifier assigns deterministically (for a PR: `conflicted`, `review_feedback`). |
| `close_reasons` | `string[]` | Legal `close_reason` values. **Empty for an issue**, whose reason is GitHub's `state_reason` and is never inferred (TDD 8.2) — so a response proposing `bucket: closed` for an issue is rejected. |
| `priorities` | `string[]` | Legal `priority` values. |
| `roles` | `string[]` | Legal `role` values for this entity, so the model can read the `role` field. |

An empty vocabulary admits nothing: a request that omits a set fails validation
loudly rather than silently accepting any value.

### `event`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `timestamp` | `date-time` | yes | ISO-8601 event time. |
| `author` | `string` | yes | Actor login. |
| `role_hint` | `string` | no | Indication of whether the author is a stakeholder. |
| `kind` | `string` | yes | Event type: comment, review (with decision), state transition, label, ci_status (a head-commit CI/check-run summary, open PRs only), review_threads (a summary of unresolved review threads, open PRs only), review_decision (GitHub's overall review verdict, open PRs only). |
| `text` | `string` | no | Body/summary for comment and review events. Sent to the provider as compacted Markdown, not as GitHub returned it: HTML converted, decoration removed, and for a `[bot]` author its boilerplate collapsible sections reduced to their titles (TDD 6.19). Capped per event after compaction (head and tail kept, an omitted-characters marker between; smaller cap for a `[bot]` author, TDD 6.19). The stored trail and the unchanged-input fingerprint use the text as fetched. |

### Response (from provider)

A single fenced JSON object. Validated against the request's supplied
vocabularies and word bounds before use (TDD 6.6); an invalid response triggers
the self-correcting retry (TDD 6.4).

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `bucket` | `string` | yes | Proposed classification; must be a member of `constraints.buckets` and may not contradict the `github_state` floors. |
| `action` | `string` | no | Required iff `bucket: open`; must be a member of `constraints.actions`. A PR's `conflicted` and `review_feedback` are never returned by the model — the classifier assigns them deterministically (see the `action` enum note above). |
| `close_reason` | `string` | no | Required iff `bucket: closed`; must be a member of `constraints.close_reasons`. An issue offers no close-reason vocabulary at all, so an issue response must not carry this field (TDD 8.2). |
| `priority` | `priority` | yes | Inferred urgency. |
| `companion` | `string` | yes | 3–14 words (config bounds). |
| `emoji` | `string` | yes | Exactly one emoji glyph summarizing the note; prefixes the rendered note cell. Not a closed enum — validated loosely (must be a single emoji character), and an invalid value drives the same retry/unverified path. |

**Example response (pull request):**

```json
{
  "bucket": "open",
  "action": "blocked_external",
  "priority": "neutral",
  "companion": "waiting on John Doe review",
  "emoji": "⏳"
}
```

**Example response (issue):**

```json
{
  "bucket": "open",
  "action": "awaiting_response",
  "priority": "neutral",
  "companion": "maintainer asked for repro steps",
  "emoji": "❓"
}
```

### Verdict tool (session provider transport)

The Response above is the contract regardless of provider strategy. A one-shot
provider returns it as a fenced JSON object on stdout. A **session** provider
receives the identical structure through a single Model Context Protocol tool the
harness calls — the verdict sink — rather than from terminal output. The tool call
*is* the completion signal.

**Input delivery (session provider).** The Request JSON is not typed into the
session (a large event trail exceeds the terminal command-length limit and would
be truncated). It is written to a temporary file; the harness is sent only a short
instruction to read that path, reads it with a read tool scoped to the prompt
directory, and the file is deleted once the verdict is collected.

**Tool:** `submit_verdict` (name is config-driven; this is the default).

**Transport:** streamable-HTTP MCP on a loopback address the provider hosts. The
harness's provisioned agent profile enables exactly two tools — this verdict sink
and a path-scoped read tool — and points the sink at its URL. The sink handles
`initialize` (returns `protocolVersion` and sets the
`Mcp-Session-Id` header), `tools/list` (advertises both tools, see Summarize contract), `tools/call`
(receives the verdict), `ping`, and the `notifications/initialized` lifecycle
notification.

**`submit_verdict` arguments** — the tool's `arguments` object is the verdict; its
fields are exactly the Response fields above:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `bucket` | `string` | yes | Proposed classification; must be a member of the request's `constraints.buckets` and may not contradict the `github_state` floors. |
| `action` | `string` | no | Required iff `bucket: open`; a member of `constraints.actions`. A PR's `conflicted` and `review_feedback` are assigned deterministically by the classifier, never returned here. |
| `close_reason` | `string` | no | Required iff `bucket: closed` and the request offers a close-reason vocabulary. An issue offers none (TDD 8.2). |
| `priority` | `priority` | yes | Inferred urgency. |
| `companion` | `string` | yes | 3–14 words (config bounds). |
| `emoji` | `string` | yes | Exactly one emoji glyph summarizing the note; prefixes the rendered note cell. Not a closed enum — validated loosely (must be a single emoji character), and an invalid value drives the same retry/unverified path. |

The tool's advertised JSON schema carries no `enum` for `bucket`, `action`, or
`close_reason`, precisely because those sets are entity-specific and arrive per
request in the prompt file's `constraints`. The sink forwards the arguments
verbatim to the same parser and validator the one-shot path uses, so the
closed-vocabulary and word-bound checks (TDD 6.6) and the self-correcting retry
(TDD 6.4) apply identically. The sink is inbound only — it never issues a GitHub
call.

**Example `tools/call` params:**

```json
{
  "name": "submit_verdict",
  "arguments": {
    "bucket": "open",
    "action": "changes_requested",
    "priority": "elevated",
    "companion": "address review feedback",
    "emoji": "🔧"
  }
}
```

---

## Notification hook

After classification, the tool identifies which PRs and issues changed status
this run (see Scope below), after the Prose Diff Checker has judged any
note-only differences. When that set is non-empty, the tool asks the provider for one short
summary sentence via a distinct, simpler contract (`Summarize`, TDD 6.9 — not
the classification `Request`/`Response` shape above), then writes a single JSON
object to the stdin of the configured hook command (`GSB_NOTIFY_HOOK`) and waits
up to `GSB_NOTIFY_TIMEOUT` for it to exit.

The hook exists to prompt the operator to look at the status document, not to
replace it — the payload carries only what changed and one human-readable line,
not a full diff or the item's history.

**Scope**: any PR or issue whose status signature this run differs from its
prior stored record's can appear in `changed`. The signature is built from the
hard fields that constitute the item's disposition — bucket, action, the CI
flag, priority, close-reason, and the raw `LastActivity` timestamp — excluding
every `now`-relative value (Age, the rendered Updated column). This
covers both a bucket transition (Open→Merged, Open→Closed, Open→Stale, and
Stale→Open are all notification-worthy) and a within-bucket disposition change
(a review request landing on an open reviewer PR, a build going red, a priority
raised, an action moving changes_requested→merge_ready; TDD 9.1, 9.2). An item
whose signature did not change never appears, even when its note call touched
the provider this run — re-confirming an unchanged disposition is not news. A
first-seen item (no prior stored record) never appears either, since there is
nothing to diff against.

**Prose-only differences**: the model-written companion note and emoji are not
part of the signature. An item whose hard fields match its prior record but whose
note or emoji differs is held back, and the run's held-back items are sent
together, with their old and new notes, to the Prose Diff Checker (TDD 9.9,
9.10): a small model, in its own provider slot (`GSB_PROSE_DIFF_PROVIDER`,
default the primary's provider; `GSB_PROSE_DIFF_MODEL`, default
`claude-haiku-4.5` for `kiro`, otherwise the provider's own default;
`GSB_PROSE_DIFF_TIMEOUT`, default `60s`). It uses the same plain
prompt-in, string-out contract as `Summarize` and answers one line of
`ID=YES` / `ID=NO` pairs, `YES` meaning the new note differs in meaning. Only
`YES` items join `changed` (TDD 9.11). If its attempt fails, the configured
fallback provider gets one attempt at the same batch, bounded by three times
`GSB_PROSE_DIFF_TIMEOUT` (TDD 9.14); an item still without a verdict is counted
as changed (TDD 9.15). The stored record takes the new note whatever the verdict
(TDD 9.12). With no hook configured the checker is never built or called.

**Firing condition**: the hook is invoked only when `changed` is non-empty. A
run where no item's status signature changed produces no notification —
silence is the expected common case at a 20-minute cadence, not an error
(TDD 9.1).

**Failure handling**: the hook is best-effort. A non-zero exit, a timeout, or a
failure to start is logged and does not fail the run — the status document has
already been written by this point, and a broken notification integration must
never be the thing that breaks the dashboard (TDD 9.5).

**Trust boundary**: `summary` and every `change.companion` are model-generated
text ultimately derived from GitHub-sourced content the operator does not
control — PR titles, descriptions, comments, issue text — some of it written by
other people. `planning_status` and `prior_planning_status` get the same treatment.
These fields are sanitized before the payload is built: every
character outside natural-language prose (Unicode letters, marks, digits,
spaces, ordinary punctuation) and emoji is stripped, deterministically removing
the characters that actually enable command injection — backtick, `$`,
backslash, `;`, `|`, `&`, angle brackets, and every bracket/brace/parenthesis —
before they ever reach JSON. Single and double quotes are deliberately not
stripped: they are ordinary prose (contractions, quoted phrases, possessives),
and with command substitution/chaining already removed, a lone quote cannot
invoke a command on its own — a downstream consumer is expected to quote these
fields correctly when building its own notification call, which is standard
shell-scripting discipline, not a special burden this payload creates. This is
enforced by the tool itself (`notify.sanitizeText`) for everything that *can* be
removed without cost to ordinary usability: a consumer that blindly forwards
these fields to a shell, `eval`, or another interpreter cannot be tricked into
command *substitution or chaining*, because those characters are never present
in the string to begin with. `GSB_NOTIFY_HOOK` itself is trusted operator
configuration, invoked as a fixed command line — sanitization exists for the
untrusted content flowing *through* that trusted command, not for the command
itself. (The provider invocation carries no equivalent operator-supplied
command line at all: POLICY blackboxes provider construction to a name and a
model, with no raw-command override for either the primary or fallback slot.)
Sanitization also
runs preventatively, before a companion note becomes part of the prompt sent
to the provider for the summary call — narrowing the same GitHub-sourced
content's prompt-injection surface on the way in, on top of (not instead of)
sanitizing whatever the provider ultimately returns on the way out.

### Payload (to the hook's stdin)

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `summary` | `string` | yes | One short, model-generated sentence summarizing everything in `changed`, sized for a desktop notification toast rather than the document — a distinct provider call from per-item classification, since no single item's companion note is written with "synthesize across N items" in mind. |
| `changed` | `change[]` | yes | Every PR/issue whose bucket this run differs from its prior stored bucket — any transition, including into or out of merged/closed/stale — in the order classification produced them. Never empty — the hook is not invoked otherwise. |

### `change`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `entity` | `"pull_request" \| "issue"` | yes | Matches the provider request's own `entity` (SCHEMA § Request), so a consumer can key off the same value used elsewhere. |
| `repo` | `string` | yes | `owner/name`. |
| `number` | `int` | yes | PR or issue number. |
| `url` | `string` | yes | Canonical GitHub URL, so a hook can build a clickable notification. |
| `role` | `string` | yes | Operator's relationship to the item (entity-specific vocabulary, SCHEMA § Request `role`). |
| `bucket` | `string` | yes | The item's freshly judged bucket. |
| `action` | `string` | no | Present iff `bucket: open`. |
| `companion` | `string` | no | The freshly inferred note. Absent if this run's judgment came back unverified — an unverified item still counts as "changed" (its inputs moved, prompting the judgment attempt) even though the judgment itself did not produce a usable note. |
| `priority` | `string` | yes | The item's freshly judged priority. |
| `planning_status` | `string` | no | An issue's current own status. Sanitized like `companion`. Omitted for a PR and for an issue with none. |
| `prior_planning_status` | `string` | no | The same, as stored when the run began, so the hook can say what moved (TDD 8.16). The one `prior_*` field: a status change moves no other field the hook carries. |

Apart from `prior_planning_status`, only the item's **new** state is carried; there is no other `previous_*` field. The
hook's purpose is to say *this needs a look*, not to reconstruct history — the
status document remains the record of what changed and why.

**Example payload:**

```json
{
  "summary": "3 PRs need review, valkey-glide-ruby#295 flagged elevated",
  "changed": [
    {
      "entity": "pull_request",
      "repo": "valkey-io/valkey-glide-ruby",
      "number": 295,
      "url": "https://github.com/valkey-io/valkey-glide-ruby/pull/295",
      "role": "submitter",
      "bucket": "open",
      "action": "review_feedback",
      "companion": "reviewer left unresolved comments",
      "priority": "elevated"
    },
    {
      "entity": "issue",
      "repo": "valkey-io/valkey-glide-ruby",
      "number": 234,
      "url": "https://github.com/valkey-io/valkey-glide-ruby/issues/234",
      "role": "participant",
      "bucket": "open",
      "action": "awaiting_others",
      "companion": "maintainer asked a follow-up question",
      "priority": "neutral"
    }
  ]
}
```

### Summarize contract (provider)

Distinct from classification's `Request`/`Response` (TDD 6.9): a plain prompt
string in, a plain string out, no vocabulary to validate against, no
self-correcting retry loop. A failed attempt falls back to a plain non-model
string rather than retrying — a wrong or missing toast sentence is a
notification inconvenience, not a misjudged PR status.

For the session provider, the sink lists both `submit_verdict` and
`submit_summary` in `tools/list` and accepts exactly one **per turn** (TDD 6.10),
the one matching the kind of request in flight. The list stays the same because a
harness reads it once, when it connects. A call to the tool the turn is not asking
for gets an error tool result (`isError: true`) naming the right tool, and is
never taken as the turn's result. The agent profile trusts both tool names from
session construction (a static pre-approval list), so switching which one is
accepted never triggers an interactive trust prompt mid-session.

**`submit_summary` tool schema:**

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `summary` | `string` | yes | The turn's short text answer, exactly as its instructions describe it. For a notification summary that is one short sentence, the same value that lands in the payload's top-level `summary` field. For the Prose Diff Checker (TDD 9.10) it is a single line of `ID=YES` / `ID=NO` pairs. |

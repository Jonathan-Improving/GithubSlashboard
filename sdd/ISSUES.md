# Known Issues

| ID | Issue | Severity |
|----|-------|----------|
| F | A newly pinned PR produces no notification on its first appearance | Low |
| M | A GitHub search that comes back short aborts the run and leaves the dashboard stale | Low |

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

## M. A GitHub search that comes back short aborts the run and leaves the dashboard stale

**Severity**: Low (each abort self-heals on a later run; the cost is a stale dashboard
for the interval, and a bad hour can stack several)

A tracked-item search whose collected nodes fall short of the count GitHub reports is
treated as incomplete, and the run aborts rather than persist a partial match set
(TDD 1.2a). Over Dec 8 and 9 this aborted five runs out of roughly 50 a day: the
`author:` search collected 123, 109 and 135 of 124, 124 and 139, and the
`reviewed-by: ... is:open` search collected 33 and 43 of 45. The two `reviewed-by`
aborts landed at 10:00 and 10:30 on Dec 9, so the narrowed search is not immune. The
cause is not established: it may be GitHub timing out mid-page, or the reported count
running ahead of the nodes returned.

**Mitigation options**:
- Re-page only the short search a bounded number of times before aborting, as the
  REST path already retries an `incomplete_results` response.
- Fall back to the REST search for that query when the GraphQL count falls short
  (today only a GraphQL error falls back).
- Log the reported count, the collected count and the page count on every short search,
  to settle the cause before choosing between the two.

# Known Issues

| ID | Issue | Severity |
|----|-------|----------|
| F | A newly pinned PR produces no notification on its first appearance | Low |
| K | A review thread the author has replied to as mitigated still counts as the author's move | Medium |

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


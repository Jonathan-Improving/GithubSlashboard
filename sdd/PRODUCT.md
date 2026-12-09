# Product Definition

## What is GithubSlashboard?

GithubSlashboard is a personal, read-only GitHub dashboard generator. It gathers
the pull requests you author and the ones you are asked to review, plus the issues
you open and take part in, records their state in a local YAML file, and renders
that file into a Markdown status document. Where an item's true status cannot be
read from GitHub's flags alone, it consults a language model to judge the status
from the item's history and to add a short human-readable note.

Issues are deliberately treated as the simpler entity they are: there is no merge,
their close reason is GitHub's own state reason rather than an inference, and an
issue with no conversation is reported from hard facts alone rather than having a
note invented for it.

## What problem does it solve?

Keeping a personal picture of "what is going on with all my PRs and issues" is
tedious and easy to get wrong. GitHub's own flags routinely lie by omission — a
reviewer requests changes, then says "actually, hold off," and never clears the
flag — so a purely mechanical summary misrepresents reality. The prior approach, a
long-lived conversational agent poked on a schedule, proved heavy and fragile.

- **Scattered status**: state is spread across repos, roles (author vs. reviewer,
  author vs. participant), and tabs; there is no single at-a-glance view.
- **Stale flags**: GitHub's review-decision and draft flags often lag the real
  situation recorded in later comments.
- **Manual upkeep**: Hand-maintaining a tracker document is repetitive work that
  should be mechanical.
- **Fragile automation**: Driving a full interactive agent on a timer is
  resource-heavy and unreliable for what is mostly a deterministic task.

## Who is it for?

- **A developer** who authors and reviews many PRs, and opens and takes part in
  issues, across multiple repositories, and wants one current status document.
- **An operator** who wants that document refreshed unattended on a schedule
  without babysitting an agent.
- **A downstream automation** that can consume the YAML source of truth, since
  every status is a value drawn from a finite, machine-readable vocabulary.

## Why does it exist?

- **GitHub's web UI and notifications** show activity, but not a consolidated,
  role-split, status-bucketed summary you can keep as a document.
- **`gh` CLI queries** return raw flags, but no judgment — they cannot tell that a
  "changes requested" PR was verbally stood down in a later comment.
- **A conversational tracking agent** can reason about status, but is expensive,
  non-deterministic in its output shape, and heavy to run on a schedule.

GithubSlashboard fills the gap: a lightweight, deterministic generator that treats
GitHub as read-only, keeps its own auditable source of truth, and uses a language
model only for the narrow judgment that genuinely needs one — reading the PR's
paper trail to determine its real status.

## How is it used?

1. On a schedule, the tool fetches your authored and review-requested PRs and your
   assigned, authored and participated-in issues from GitHub, and assembles each item's
   chronological event trail.
2. It classifies each item — deterministic facts (a PR merged or closed, an issue
   closed and why) are honored as ground truth; a live item's real disposition, its
   priority, and any short note are judged from the event trail by the configured
   model. An issue with no conversation is reported from hard facts alone, with no
   model call and no invented note.
3. It writes the result to the YAML source of truth, preserving any state you set
   by hand (such as a manual stale override).
4. It renders the YAML into the Markdown status document: a summary table covering
   both entities, then role-split, status-bucketed PR sections, then the issue
   sections.

The language-model provider is configurable (a cheap model suffices). Pull requests
were the tool's first tracked entity and issues its second; the store's tagged
documents and the provider's entity-generic hand-off are what let a further GitHub
entity be added without restructuring.

## Vocabulary

| Term | Definition |
|------|-----------|
| **source of truth** | The local YAML file; the authoritative record from which the Markdown is rendered. |
| **status document** | The rendered Markdown output — a pure view of the source of truth, never hand-edited. |
| **tracked entity** | A kind of GitHub item the tool follows. Currently pull requests and issues, each with its own status vocabulary and its own tagged document type in the source of truth. |
| **event trail** | An item's chronological, timestamped history of comments, reviews, state changes, labels, and — for an open PR — its current CI outcome, unresolved review threads, and overall review decision, used to judge its real status. An issue's trail is just its comments and state changes; it has no review machinery. |
| **status** | An item's disposition, drawn from a finite vocabulary (e.g. an Action Needed value, a Closed sub-reason, or Stale). Each entity has its own vocabulary rather than sharing one. |
| **unresolved review thread** | A reviewer's line comment the author has not yet resolved (and which is not outdated). Outstanding threads mean the author owes the next move, even when another reviewer has already approved. |
| **failing checks** | A red build on the operator's own pull request — work they owe regardless of what else the item is waiting on. Recorded as a fact separate from the item's status, precisely because the two are independent: a build failure must never hide a reviewer's request, nor the reverse. |
| **awaiting our action** | An open item on which the operator owes the next move — a pull request in each role's `Awaiting Our Action` table, or an assigned issue in the issues' `Awaiting Our Action` table (an issue is there when its disposition is awaiting the operator's response). For pull requests this is the contents of that table, and the one thing the status document most needs to get right, since a PR missing from it goes unnoticed by both sides. For a PR the operator **authored**, the move is theirs when a reviewer has asked for changes (any reviewer's standing changes-requested verdict, even with every thread resolved), review threads remain unresolved, the branch conflicts, a merge is blocked with no reviewer still pending and no review required of anyone, the build is failing, the work is mid-iteration, or no reviewer is assigned. It is **not** theirs when the PR is awaiting a reviewer, blocked on something outside the author's reach, or approved and ready to merge — a maintainer merges, so nothing is left for the author; those PRs sit under `Open — Awaiting Review`. For a PR the operator was asked to **review**, the move is theirs exactly while GitHub shows a pending review request on them. Where hard GitHub facts and the model's reading disagree, the facts win; where the cost of a wrong call is asymmetric, the table errs toward including the PR, because a false inclusion costs one look and a miss costs a PR ignored by everyone. |
| **companion** | The short (3–14 word) human-readable note that accompanies a status, inferred from the event trail. |
| **emoji** | A single glyph the model infers to summarize an item's note at a glance; it prefixes the note in the rendered document. |
| **priority** | An item's urgency, inferred from the event trail; currently neutral or elevated. |
| **stale** | An item that will see no further action — set by operator override, an age threshold, or model inference. Issues use a far longer age threshold than PRs, because they legitimately sit idle without being abandoned. |
| **state reason** | GitHub's own recorded reason a closed issue was closed (completed, not planned, duplicate, reopened). A hard fact the tool records verbatim, in contrast to a PR's closed sub-reason, which is inferred. |
| **planning status** | An issue's own status as GitHub shows it in the issue sidebar: Backlog, Todo, In progress or In review while it is open. Set by people, so the tool records it as a fact, shows it beside the model's note, and offers it to the model as evidence for the action it judges; it never decides an issue's section. Distinct from a state reason, which is how GitHub itself closed the issue, and from a project board's Status field, which the tool does not read. |
| **pinned PR** | A pull request the operator has explicitly told the tool to track under a chosen role — submitter or reviewer — whether or not GitHub's own searches surface it. It exists for a PR the operator neither authored nor was asked to review but wants to follow anyway. The pin is a standing instruction (set and cleared by the pin/unpin commands); the PR is then crawled, judged, and settled exactly like any other, and its row carries a pin marker so it is distinguishable. The pinned role wins over whatever role a search would assign. |
| **provider** | The configured language-model backend that performs inference (Kiro CLI for the MVP). |
| **unverified** | A row whose status could not be model-verified after retries or provider failure, and so is not presented as authoritative. Distinct from a row that was deliberately never judged (an issue with no conversation), which is a fact, not a failure. |
| **notification hook** | An optional configured shell command the tool runs after a run in which at least one PR or issue changed status — any part of its disposition (bucket, action, priority, a failing build, an issue's close reason) or its last-activity time, not merely a move to a different bucket. A reworded note alone does not count unless the Prose Diff Checker judges it to differ in meaning — delivering a short model-written summary and the changed items as JSON on its stdin. Exists to prompt the operator to look at the status document; an item whose status did not change, and a first-seen item, never appear in it, and it is entirely inert when unconfigured. |
| **Prose Diff Checker** | A small model, in its own provider slot, that decides whether an item's reworded note means something different from its previous note. It is asked once per run, for every item whose only change is its note or emoji, so a model rewording a note without any change in the item does not trigger a notification. |
| **operator** | The single user the tool runs for. |

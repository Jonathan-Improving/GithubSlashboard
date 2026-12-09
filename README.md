# GithubSlashboard

![Splash](assets/splash.png "Sample Output")

A read-only GitHub dashboard generator that turns your pull requests and issues
into a single, always-current Markdown status document — using a language model to
read each item's history and report its *real* status, not just its stale flags.

Read the output in your favourite Markdown editor, I recommend [Scribobulate](https://github.com/MadMartian/Scribobulate) for a pleasant experience including automatic reload.

## What it does

GithubSlashboard fetches the pull requests you author and the ones you're asked to
review, plus the issues assigned to you, opened by you, or joined by you, records
them in a local YAML file, and renders that file into a clean Markdown status
document — a summary table plus role-split, status-bucketed detail sections. Because
GitHub's own flags often lag reality (a reviewer requests changes, then says "hold
off" and never clears the flag), it hands each item's chronological event trail to a
language model to judge the true status, add a short note, and flag anything urgent.
It runs unattended on a schedule and never writes to GitHub.

Issues are treated as the simpler entity they are: no merge, a close reason taken
straight from GitHub's own state reason rather than inferred, a longer staleness
horizon, and no model call at all for an issue nobody has commented on — there is
nothing there for a model to read.

## Features

- **True status, not stale flags**: reads each item's comment and review history to
  determine what's actually going on, overriding flags nobody remembered to clear.
- **Pull requests and issues in one document**: PRs split by role and status, then
  issues split by whether they're assigned to you, you opened them, or you joined
  in, with settled issues archived under a Closed section.
  An issue's own GitHub status (Backlog, Todo, In progress, In review) is shown
  beside the model's note, and a change to it notifies you.
- **YAML source of truth**: all state lives in one auditable YAML file; the Markdown
  is a pure render of it, regenerable and diffable.
- **Read-only by design**: only ever reads GitHub — it can never comment, review,
  label, close, or merge.
- **Deterministic where it counts**: statuses come from finite, machine-readable
  vocabularies, so the YAML can feed other tooling; merged and closed states, an
  issue's close reason, and a failing build on your own PR are hard facts a model
  can't override or forget to mention.
- **Pluggable model provider**: judges items through a low-cost model CLI.  Kiro
  CLI is the default (one long-lived session); `claude` (headless Claude Code) and
  `ollama` are built in as one-shot providers, and a second provider can stand by
  as a fallback.
- **Light on GitHub's rate limits**: each run re-reads only the items with new
  activity, plus quiet ones whose revisit interval (which grows with idle age) has
  come due, and reads them in batched GraphQL queries.  A quiet run costs about
  eight requests, and a throttled run waits and retries rather than failing.
- **Priority flagging**: highlights items where the history signals urgency.
- **Honest about failure**: if a run aborts before it can refresh the dashboard,
  the document is topped with a staleness banner saying so — a failed run can
  never leave stale data masquerading as current.

## Requirements

| Requirement | Details |
|-------------|---------|
| OS | macOS (MVP, via launchd). Linux (cron) is a supported target. |
| Runtime | A single self-contained Go binary — no interpreter or virtualenv. |
| GitHub | A token with read access to the relevant repositories. |
| Provider | A model CLI on `PATH`: Kiro CLI (default), Claude Code (`claude`), or Ollama. |

Windows is not a target. The tool writes only to its local YAML store and the
Markdown output — never to GitHub.

## Quickstart

```bash
git clone <repo-url> GithubSlashboard
cd GithubSlashboard
CGO_ENABLED=0 go build -o githubslashboard .
export GITHUB_TOKEN=...        # read-only token
./githubslashboard             # fetch, classify, render
```

Schedule it (launchd on macOS, cron on Linux) to refresh the status document
unattended.

## Logs

The tool writes no log file of its own: it logs to **stderr**, as structured
`key=value` lines (Info by default, Debug with `-verbose`). Where that ends up
depends on how you run it:

| How you run it | Where the log is |
|----------------|------------------|
| Interactively | Your terminal. |
| Linux cron | Wherever your crontab line redirects it. The [example crontab](examples/scheduling/crontab.example) appends to `~/.local/state/githubslashboard.log`; without a redirect, cron mails it. |
| macOS launchd | The plist's `StandardErrorPath`. The [example plist](examples/scheduling/com.example.githubslashboard.plist) uses `~/Library/Logs/githubslashboard.err.log`. |

Every run ends with a line counting the GitHub requests it sent, by kind, with
the remaining quota.  An item that a batched read could not return whole, and had
to be read one request at a time instead, gets a line naming it and the reason.

A run that fails also writes a "generation aborted" banner at the top of the
status document, with the reason.

## Configuration

Paths and behavior are set by environment variables, with command-line flags
overriding them for a single run (flag > environment > default).

`<data dir>` is your platform's conventional per-user application-data directory,
resolved at run time — `$XDG_DATA_HOME/github-slashboard` (falling back to
`~/.local/share/github-slashboard`) on Linux, and
`~/Library/Application Support/github-slashboard` on macOS. Missing parent
directories are created automatically. The filenames are fixed; point the settings
below at any location you prefer.

| Setting | Environment variable | Flag | Default |
|---------|----------------------|------|---------|
| Data directory (holds both artifacts) | `GSB_DATA_DIR` | — | `$XDG_DATA_HOME/github-slashboard` (`~/.local/share/github-slashboard`) |
| Rendered Markdown path | `GSB_OUTPUT_PATH` | `-output` | `<data dir>/GSB-SlashBoard.md` |
| YAML store path | `GSB_STORE_PATH` | `-store` | `<data dir>/prs.pr.yaml` |
| Read-only GitHub token | `GITHUB_TOKEN` | — | _(required)_ |
| Provider selection | `GSB_PROVIDER` | — | `kiro` |
| Provider model | `GSB_PROVIDER_MODEL` | — | `claude-haiku-5.5` (a low-cost model) |
| Provider timeout (per call) | `GSB_PROVIDER_TIMEOUT` | — | `90s` |
| Fallback provider selection | `GSB_FALLBACK_PROVIDER` | — | _(unset — no fallback)_ |
| Fallback provider model | `GSB_FALLBACK_PROVIDER_MODEL` | — | _(provider's own default)_ |
| Fallback provider timeout | `GSB_FALLBACK_PROVIDER_TIMEOUT` | — | `270s` |
| Infer notes for settled items | `GSB_CLASSIFY_FLOOR_NOTES` | — | `true` (merged/closed PRs and closed issues get notes) |
| Re-crawl settled items already in the store | `GSB_INCLUDE_TERMINAL` | `-include-terminal` | `false` (skip them, reuse cached record; `true` also ignores the revisit schedule and crawl caps) |
| PR revisit back-off (interval = factor × idle age; `0` = crawl every run) | `GSB_PR_REVISIT_FACTOR` | — | `0.0833` (1/12: a day idle earns a 2-hour interval) |
| PR minimum revisit interval | `GSB_PR_REVISIT_MIN` | — | `0s` |
| Authored PR maximum revisit interval | `GSB_SUBMITTER_REVISIT_MAX` | — | `12h` |
| Reviewed PR maximum revisit interval | `GSB_REVIEWER_REVISIT_MAX` | — | `168h` (7 days) |
| Issue revisit back-off / min / max | `GSB_ISSUE_REVISIT_FACTOR` / `GSB_ISSUE_REVISIT_MIN` / `GSB_ISSUE_REVISIT_MAX` | — | `0.0833` / `0s` / `168h` |
| Most PRs / issues crawled per run | `GSB_PR_CRAWL_CAP` / `GSB_ISSUE_CRAWL_CAP` | — | `0` (no cap) |
| Search through GraphQL instead of REST | `GSB_GRAPHQL_SEARCH` | — | `true` |
| Items read per batched GraphQL query (0 = one REST read per item, max 50) | `GSB_GRAPHQL_BATCH_SIZE` | — | `10` |
| Share of a crawl cap kept for the most overdue items | `GSB_CRAWL_RESERVE_SHARE` | — | `0.2` |
| PR stale age threshold | `GSB_STALE_AGE_THRESHOLD` | — | `960h` (40 days) |
| Issue stale age threshold | `GSB_ISSUE_STALE_AGE_THRESHOLD` | — | `2880h` (120 days) |
| Notification hook command | `GSB_NOTIFY_HOOK` | — | _(unset — inert)_ |
| Notification hook timeout | `GSB_NOTIFY_TIMEOUT` | — | `10s` |
| Prose Diff Checker provider | `GSB_PROSE_DIFF_PROVIDER` | — | _(the primary provider)_ |
| Prose Diff Checker model | `GSB_PROSE_DIFF_MODEL` | — | `claude-haiku-4.5` for `kiro`, otherwise the provider's own default |
| Prose Diff Checker timeout | `GSB_PROSE_DIFF_TIMEOUT` | — | `60s` (its fallback call gets three times this) |
| Verbose logging | — | `-verbose` | off |

For example, to write the status document to a location of your choosing:

```bash
export GITHUB_TOKEN=...        # read-only token
export GSB_OUTPUT_PATH="$HOME/reports/github-status.md"
./githubslashboard
```

By default the tool infers a note (and, for closed PRs, a close sub-reason) for
every tracked item, including settled ones, so no row reads "unavailable". This
makes an unattended run longer, since every item consults the model. Set
`GSB_CLASSIFY_FLOOR_NOTES=false` to skip the model for merged and closed PRs and
closed issues — their bucket is a settled fact — classifying only live items for a
faster run at the cost of notes on those terminal rows.

One exception is not configurable: an issue with **no comments** is never sent to
the model, whatever this setting says. Its trail is just "opened", so there is
nothing for a model to read and a note would be invented rather than summarized.
Such a row reports its state as a plain fact and is not marked unverified.

## Pinning a pull request

The tool tracks the PRs you author and the ones you are asked to review. To
follow a PR you neither authored nor were asked to review, pin it under the role
you want it filed as:

```bash
./githubslashboard -pin owner/repo#123=reviewer     # track it in the Reviewer section
./githubslashboard -pin owner/repo#123=submitter    # track it in the Submitter section
./githubslashboard -unpin owner/repo#123            # stop tracking it explicitly
```

A pin is a one-line store edit — it makes no GitHub call and needs no token. On
the next scheduled run the pinned PR is fetched, judged, and moved between
Open/Stale/Merged (or Done under Reviewer) like any other, and its row carries a
📌 marker so you can tell an explicit pick from a naturally-tracked one. A pinned
role wins over whatever role the searches would assign. Pinning is permanent
until you unpin: a pinned PR stays listed even after it merges or closes.
Unpinning removes only the pin — if the searches still find the PR, it stays
tracked under its natural role.

## Examples

The [`examples/`](examples/) directory has a rendered
[sample document](examples/sample-output.md) showing what the tool produces, a
[provider setup guide](examples/README.md) covering the two invocation strategies,
and [scheduling artifacts](examples/scheduling/) for launchd and cron.

## Documentation

Detailed documentation lives in the `sdd/` directory:

- `sdd/PRODUCT.md` — Product definition, rationale, and vocabulary
- `sdd/TECH.md` — Technical architecture and system diagram
- `sdd/TDD.md` — Behavioral test rubrics
- `sdd/POLICY.md` — Development rules and constraints

## License

Licensed under the [MIT License](LICENSE).

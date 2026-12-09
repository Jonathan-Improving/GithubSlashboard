# Anti-Patterns

Lessons from costly trial-and-error while building the session provider and its
unattended deployment. Each entry is a trap specific to *this* project; tooling
quirks that would bite any kiro-cli project are surfaced to the operator instead.

| # | Anti-pattern | Severity |
|---|--------------|----------|
| 1 | Sending input to an interactive harness without turn synchronization | High |
| 2 | Typing a large payload into a terminal session instead of handing off a file | High |
| 3 | Writing the output into a macOS-protected or foreign-owned file unattended | High |
| 4 | Over-tight companion word bounds reject valid classifications | Medium |
| 5 | Advertising a status the response vocabulary cannot satisfy | Medium |
| 6 | Trusting unit tests to validate a deterministic fact's plumbing | Medium |
| 7 | Sharing one timeout bound across two structurally different providers | Medium |
| 8 | Deleting a handed-off file before the harness's asynchronous read of it | High |
| 9 | Free-text model output extracted with only TrimSpace, no thinking-trace guard | Medium |
| 10 | A killed (not returned) process orphans its tmux harness session | Medium |
| 11 | A timed-out GitHub search returns 200 with a silently partial result set | Medium |
| 12 | A narrower-than-intended notification rule shipped as if it were the full design | Medium |
| 13 | A notification predicate narrower than the item's status notifies silently-never | Medium |
| 14 | A store edit made while a pre-lock run is in flight is silently clobbered | Low |
| 15 | Hiding a tool from an MCP client by changing the list after it connected | Medium |
| 16 | A changed deterministic rule cannot reach rows served from the unchanged-input cache | Medium |
| 17 | Reusing one action for a second fact leaks its rendered claim onto rows it is false for | Medium |

## 1. Sending input to an interactive harness without turn synchronization

**Symptom**: A long classify run slowed, then effectively hung; the harness pane
showed "Compacting conversation…" with dozens of messages queued and context
climbing toward its limit.

**What was tried**:
- Sending `/clear` then the prompt back-to-back between PRs — context never reset.
- Assuming the model was just slow — it wasn't; input was piling up.

**Root cause**: An interactive agent harness only executes a slash command when it
is idle. Sent mid-turn, `/clear` (and the next prompt) is *queued as chat text*,
not executed, so the conversation is never reset and context grows unbounded until
the harness auto-compacts — which is very slow — and the run stalls.

**Resolution**: Gate every between-turn action on a pane-detected idle state
(idle-marker present, busy-marker absent, held stable for a settle window), bounded
by a short timeout so a missed idle fails fast into retry. After collecting the
result, send an interrupt to end the turn deterministically before the next PR.

**Lesson**: Driving an interactive TUI programmatically is a request/response
protocol with no framing — you must detect readiness yourself before every send,
never fire-and-forget.

**Cost**: A ~25-minute run wasted plus several diagnosis iterations before the
queued-input root cause was found — Severity: High.

## 2. Typing a large payload into a terminal session instead of handing off a file

**Symptom**: A subset of PRs — always the ones with long event trails — failed
classification on every retry and fell to `unverified`. First misdiagnosed as an
inference/word-bound problem.

**What was tried**:
- Widening the companion word bounds (helped a little, wrong root cause).
- Retrying — every attempt failed identically for the same PRs.

**Root cause**: `tmux send-keys` rejects a single payload above ~16–20 KB with
"command too long", silently truncating or dropping large event trails so the
harness never received a well-formed request.

**Resolution**: Hand the prompt to the harness by *file*: write it to a temp file
in a directory the harness's read tool is scoped to, and send only a short
instruction to read that path. Keep small prompts inline (one round-trip) below a
conservative size threshold; use the file path only above it. Delete the file after
the verdict.

**Lesson**: A terminal is not a data channel — anything that can grow past a few KB
must be passed out-of-band (a file), not typed into the session.

**Cost**: A full misdiagnosis loop (chased word bounds first) before the
send-keys length limit surfaced in the logs — Severity: High.

## 3. Writing the output into a macOS-protected or foreign-owned file unattended

**Symptom**: The output file never updated. Each full run finished classification
and persisted the store, then the final write to `~/Documents/…` hung for 60+
seconds and failed — after ~20 minutes of work, with an opaque stall, not a clear
error.

**What was tried**:
- Atomic temp-write + rename into the output dir — still stalled.
- Staging the temp file outside the synced tree, then renaming in — still stalled.
- Granting Full Disk Access — new files could be created, but the specific target
  file still could not be replaced.

**Root cause**: macOS TCC guards `~/Documents` (and Desktop/Downloads/iCloud). An
unattended launchd process is denied there, and the denial surfaces as a *hang*,
not a fast error. Worse, the target file was created by another app and carried a
per-file `com.apple.macl` ACL, so it could not be overwritten even with Full Disk
Access.

**Resolution**: Preflight the *actual* output path at startup (open-for-write if it
exists, else create+rename+cleanup), bounded by a short timeout, and fail fast with
a message naming Full Disk Access and the exact binary. Write to a filename this
tool owns rather than one another app created.

**Lesson**: For unattended writes on macOS, verify writability of the real target
up front and fail fast; never assume a protected-folder write will error promptly,
and never plan to overwrite a file another app owns.

**Cost**: Hours — three full ~20-minute runs plus isolated launchd probes before
the TCC-plus-foreign-ACL root cause was pinned down — Severity: High.

## 4. Over-tight companion word bounds reject valid classifications

**Symptom**: A steady fraction of PRs came back `unverified` after exhausting all
retries, with correct bucket/action but a rejected response.

**What was tried**:
- Re-running — the same PRs failed each time on the retry cap.
- Reading the retry reason once it was logged: the companion note failed the word
  count, nothing else.

**Root cause**: The companion word bound was 3–8, but the model naturally writes a
one-line note of ~10–12 words. Every retry produced another slightly-too-long note,
so valid classifications rode the retry cap into `unverified`.

**Resolution**: Widen the default bound to 3–14 (config-driven), comfortably
covering a natural one-line note while still keeping it concise.

**Lesson**: A validation bound on model prose must fit what the model actually
produces; too tight a bound turns correct answers into failures, and the cost is
paid on every retry.

**Cost**: One misdiagnosis pass (initially attributed to a deeper systemic failure)
before the logged reason showed it was purely the word count — Severity: Medium.

## 5. Advertising a status the response vocabulary cannot satisfy

**Symptom**: Every settled row of a newly added entity type silently lost its
inferred note. No warning, no `unverified` flag — the rows simply rendered a dash,
which read as "nothing to say" rather than "the model was asked and rejected".

**What was tried**: Nothing, initially — the defect was invisible from the logs and
surfaced only when a live run's output was read row by row against the upstream
data, which showed that items *with* conversation had no note while a genuinely
empty one correctly had none.

**Root cause**: Two independently reasonable rules combined into a contradiction.
The status vocabulary offered to the model listed a terminal status as a legal
choice, while the coupling rule for that status demanded a sub-reason from a
vocabulary that was deliberately empty (the sub-reason being a hard upstream fact
the code fills in, never an inference). So the model was invited to choose a status
it could never validly return: every response proposing it failed validation, rode
out the retry budget, and degraded to the no-note fallback. The fallback did not
log, because on that path the row's status is a hard fact and *is* authoritative —
so the failure was correctly non-fatal and therefore completely silent.

**Resolution**: Make the coupling conditional on the vocabulary actually being
offered — require the sub-reason only when there is a set to draw it from, and
reject one when there is not. Separately, log the degraded path even though the row
stays authoritative, so a systematic failure cannot hide again.

**Lesson**: When a validator's required-field rules and the vocabulary it advertises
are configured independently, they can contradict each other and produce a status
that is offered but unreachable. Cross-check them: any value you advertise must be
satisfiable under the same constraints. And a fallback that is deliberately silent
because its result is still correct is exactly where a systematic fault hides — log
it anyway.

**Cost**: Caught by end-to-end verification rather than by tests, which all passed;
one diagnostic pass to trace the silent degradation to the coupling rule. Had the
live output not been read closely, it would have shipped — Severity: Medium.

## 6. Trusting unit tests to validate a deterministic fact's plumbing

**Symptom**: A newly added deterministic fact (one sourced from GitHub and applied
in code rather than inferred) passed a full green test suite, then behaved wrongly
on the first real run — once by silently degrading a whole class of rows, once by
being set on rows whose bucket made it meaningless.

**What was tried**: Relying on the unit tests written alongside the feature. They
covered each rule in isolation and all passed, because each rule *was* individually
correct; the defect lived in how a rule combined with state the test fixtures did
not reproduce.

**Root cause**: A deterministic fact threads through acquisition, classification,
persistence, and render, and its correctness depends on which real-world
combinations actually occur — a settled item with conversation, an item that aged
into a different bucket, a record written by an earlier build. Fixtures encode the
combinations the author thought of, so they systematically miss the ones they did
not; and because these facts are deliberately non-fatal (a wrong flag or a missing
note does not fail anything), nothing surfaces the miss.

**Resolution**: Treat an end-to-end run against real data as a required gate for
any deterministic fact, not an optional extra, and read the rendered output row by
row against upstream rather than scanning it. Both defects were found that way and
neither would have been found otherwise. Then add the missing combination as a
regression test, so the fixture set grows toward reality.

**Lesson**: Unit tests prove each rule right in isolation; only real data proves
the combinations right. For a fact that is plumbed across every stage and fails
silently by design, a green suite is evidence of nothing much — verify live before
believing it, and mine each live defect for the fixture it reveals.

**Recurrence (pin cycle)**: The same shape reappeared beyond deterministic facts,
in store plumbing: writing an *empty* store — a state unreachable until `--unpin`
could remove the last document — errored on the YAML encoder, and no unit fixture
exercised it because no prior code path produced an empty store. A single CLI
smoke test (`--pin` then `--unpin` to empty) surfaced it immediately. The lesson
generalizes: any newly *reachable* state, not only a new deterministic fact,
wants one real exercise before it is believed. Fixed with an empty-file write
guard and a regression test.

**Recurrence (unverified stale path)**: The same shape bit a *third* time, and
this one shipped and ran. The deterministic age-threshold stale fact (TDD 5.2)
was applied only on the verified classification path; the unverified fallback
branch returned before reaching it. Each rule was individually correct and the
suite was green, but the defect lived in the combination "aged PR + provider
produced no usable verdict" — which no fixture reproduced, because the existing
stale test used a *valid* fake response and so only ever exercised the verified
path. The visible effect: whenever the provider was degraded enough that open
PRs fell to unverified, the Stale bucket emptied entirely, since no open PR could
age out. It was found by reading a live dashboard against the store, not by the
suite. Fixed by applying the same age override (with the same live-request
precedence guard) on the unverified path, and backed by a regression test that
drives the unverified path specifically — the fixture the live defect revealed.

**Cost**: Three separate defects now, each after a fully green suite, each found
only by live inspection — Severity: Medium.

## 7. Sharing one timeout bound across two structurally different providers

**Symptom**: A live run with a fallback provider configured behaved exactly as
designed — primary exhausted, fallback invoked fresh — but every fallback attempt
still ended in `unverified`, logged as a timeout rather than a validation failure.

**What was tried**:
- Hypothesized the primary itself was timing out and simply needed a longer bound
  applied everywhere. Checked the log first: no primary timeout occurred: all of
  the primary's failures were content-validation errors, answered well within
  budget. Only the fallback timed out, on every attempt.
- Ran the fallback model directly against a prompt smaller than a real event
  trail. It took 77 seconds wall-clock — already close to the shared 90-second
  bound before accounting for a full-size real prompt.

**Root cause**: The primary (a session-based harness) and the fallback (a
one-shot local model) were bound by the same single timeout value. The value was
sized for the primary's response profile; the fallback's genuinely different
profile — slower per call on this hardware/model — had no bound of its own to be
sized correctly, so it inherited a number that was never chosen with it in mind.

**Resolution**: Give the fallback its own independently configured timeout,
distinct from the primary's, defaulting to a multiple of it. Leave the primary's
own bound untouched, so an ordinary hung primary session still fails over at its
existing speed.

**Lesson**: When two structurally different backends sit behind one interface,
a shared numeric bound (timeout, retry cap, size limit) is an assumption that one
of them was sized for — verify it against both, not just the one it was
originally tuned for, before trusting it to serve either.

**Cost**: One live run's classify phase (~5 minutes) spent entirely on repeated
fallback timeouts, plus a round of log analysis and a direct manual timing test to
separate "primary hung" from "fallback is just slower than budgeted" before the
real, narrower fix was implemented and re-verified live — Severity: Medium.

## 8. Deleting a handed-off file before the harness's asynchronous read of it

**Symptom**: A large fraction of open PRs across many runs came back with
malformed or empty classification fields from the primary provider — an empty
`action`, an invalid enum value — misattributed at first to model unreliability
or session degradation, since the responses looked like ordinary bad LLM
output rather than a systematic bug.

**What was tried**:
- Investigated as a fallback-timeout problem (ANTI-PATTERNS #7) — real, but
  independent, and fixing it did not stop the primary's own failures.
- Assumed the failures were the known cost of a heavyweight session harness
  degrading mid-run, since the tool already has machinery (retry, fallback,
  `unverified`) built to absorb exactly that.
- Root cause was found only by attaching directly to the harness's own `tmux`
  session and reading its transcript: it showed the harness's `Read` tool
  reporting the prompt file did not exist, moments after being told to read
  it — first evidence this was a file-handoff defect, not a model judgment
  problem.

**Root cause**: The prompt file was deleted by a `defer os.Remove(...)` scoped
to the function that *sends* the file-handoff instruction, which returns as
soon as the instruction is typed into the terminal — not once the harness has
actually processed the turn. But the harness's own read of that file happens
asynchronously afterward, as the model works through the turn at its own
pace. So the file was reliably gone by the time the harness got around to
reading it, and the harness reported a fact ("no such file") the code then
treated as an ordinary bad classification.

**Resolution**: Move the file's removal out of the send step entirely. The
send step now returns the file's path instead of deleting it; the caller
removes it only after the turn has fully concluded — the verdict/summary was
collected or the turn was given up on — so the file survives for exactly as
long as the harness might still be reading it.

**Lesson**: When one step hands a resource to an asynchronous consumer and a
later, separate step is what proves the consumer is done with it, tie the
resource's cleanup to that later step — never to the hand-off step's own
return, which only proves the hand-off was *sent*, not *consumed*. A `defer`
placed for tidiness at the point something is created is exactly how this
kind of premature cleanup hides: it reads as correct locally and only fails
against the real asynchronous timing.

**Cost**: The defect was live for the whole session before discovery — every
live-verification run in that window mischaracterized its own primary
failures as model/session unreliability rather than a plumbing bug, which in
turn justified building and tuning the fallback feature's trigger conditions
around a partly wrong picture of why primary was failing. Found only by an
operator directly inspecting the harness's raw transcript, not by any test or
log analysis — the logged error was truthful ("file not found") and gave no
hint that the caller's own code had deleted the file that fast — Severity:
High.

## 9. Free-text model output extracted with only TrimSpace, no thinking-trace guard

**Symptom**: A live desktop notification showed a chunk of a model's step-by-step
reasoning about the notification prompt itself — restating its own constraints
("Constraint 1: exactly one short sentence...") — instead of a one-line summary.
Reported by the operator as "sending the prompt to me as the notification."

**What was tried**: Nothing needed trying — the mechanism was reproducible in one
shot by piping the exact prompt text notify.go sends into the fallback model
(`ollama run glm-4.7-flash:latest`) and reading its raw stdout directly.

**Root cause**: notify.Summarize's fallback slot is the same one-shot "thinking"
model whose narration-before-answering behavior provider/parse.go's `extractJSON`
already has dedicated handling for on the classification path (search for Ollama's
own `...done thinking.` convention). `notify.extractSummary` was written
independently and never got that handling — it only tried a JSON parse, then fell
back to `strings.TrimSpace` on the *entire* raw response. Every earlier Summarize
test used a clean canned string, so nothing exercised what a real thinking model's
stdout actually looks like.

**Resolution**: Give `extractSummary` the same `...done thinking.` cutoff
`extractJSON` uses, and add a `plausibleSummary` backstop behind it (length cap,
plus a small set of prompt-echo fingerprint substrings) so a candidate that still
looks like leaked reasoning — marker present but the model kept narrating past it,
or the marker absent entirely — is rejected as a failed attempt rather than
returned, falling through to the fallback provider or the plain non-model string
exactly as any other Summarize failure does.

**Lesson**: A one-shot "thinking" model's raw-stdout quirk is a property of the
*model*, not of the call site — every extraction function reading that model's
output needs the same guard, and adding a second call site (here, a summary
prompt, distinct from the classification prompt `extractJSON` was built for)
without carrying the guard along re-opens a bug that was already fixed once
elsewhere in the same codebase. When two functions parse output from the same
kind of model, that handling belongs in one place both can reach, or each new
call site needs an explicit reminder to check whether the existing handling
already covers its case.

**Cost**: Live in production notifications for an unknown number of prior runs
before the operator noticed and reported it (the log evidence shows the fallback
path — and therefore this extraction code — firing on essentially every run this
session, each one a chance to leak). Severity: Medium (cosmetic/confusing, not a
data-integrity defect — the underlying classification and store were never
affected, only the best-effort notification text).

## 10. A killed (not returned) process orphans its tmux harness session

**Symptom**: `tmux list-sessions` showed `GSB-Harvester-*` sessions days old — one
run's worth, all created within the same second, matching a `ClassifyWorkers`
pool. The tool itself was not running at the time (`launchctl print` showed

## 11. A timed-out GitHub search returns 200 with a silently partial result set

**Symptom**: `valkey-io/valkey-glide-ruby#295` — a PR the operator authored —
was persisted with `role: reviewer` instead of `role: submitter`. The
misclassification followed from there: a reviewer-role row on a PR with no
pending review request read as an odd, out-of-place "awaiting our review" note
on the operator's own work. No error appeared anywhere in the run's logs;
every phase logged success.

**What was tried**: Read every step of the role-assignment path top to bottom
(the three-search fetch, the "submitter wins" dedup, `store.Merge`,
classification) and could not find a defect — each step, read in isolation,
handles role correctly. Wrote a throwaway debug test calling `searchPRs` and
`FetchTracked` directly against live GitHub: it returned the *correct* role
both times, contradicting the bad data actually on disk. That contradiction —
code proven correct in isolation, data proven wrong on disk — was the signal
that the defect was not in any function's logic, but in an assumption about
what a successful call from that function could return.

**Root cause**: GitHub's search API can return HTTP 200 with
`incomplete_results: true` when a query times out server-side, returning only
the partial match set found before the timeout — not an error `go-github`
surfaces on its own; the caller has to check the flag itself.
`searchPRs`/`searchIssues` never checked it. On the one run that produced the
bad record, the `is:pr author:<login>` search most likely timed out mid-scan
and came back missing PR #295 (a fact impossible to reproduce on demand,
since search timeouts are load-dependent and intermittent) — so `authored`
never contained it, the "submitter wins" dedup never got a chance to run for
it, and the later `reviewed-by:` search (which does regularly return it,
since the operator has left review comments on their own PR) inserted it
fresh as `reviewer`. Every function behaved exactly as its own logic says it
should; the actual input just was not what every other run's input happens to

## 12. A narrower-than-intended notification rule shipped as if it were the full design

**Symptom**: The operator reported "the hook is working, but I never got a
notification when a PR merged this afternoon." The hook's mechanism (GSB
firing it, SSH, `notify-send`, D-Bus session routing) all tested out fine live
— two manual test notifications delivered successfully during the
investigation. The actual PR's own record showed a fresh, correct merged-floor
judgment (`merged_at` inside the reported window), and the run's classify
phase completed in under half a millisecond — too fast to have called the
provider even once for 130 PRs, let alone produced the note this newly-merged
PR now carried, which was itself proof a fresh judgment DID happen.

**What was tried**: Verified the delivery pipeline end to end first (SSH
reachability, `notify-send` manually, `DBUS_SESSION_BUS_ADDRESS` on the remote
host) before suspecting GSB's own code, since the operator explicitly said
"the hook" was the suspect. Only after every external link checked out
correctly did the investigation turn to `classify.go`, where `WasJudged`'s
assignment (`pr.Bucket == model.BucketOpen`) was found unconditionally false
for any merged/closed outcome — a hardcoded rule, not a coding slip, matching
a rubric (old TDD 9.2) that documented it as a deliberate choice with a stated
rationale: "a settled item is not something the operator is expected to act on
further."

**Root cause**: The original design's rationale was reasonable in isolation,
but it was never actually validated against what the operator wanted
end-to-end — it shipped, got documented as intentional, and then sat
unquestioned for weeks because nothing about it looks like a bug: no error, no
log line, a fully green test suite (which had zero tests on `WasJudged` at
all, a second, compounding gap). The operator's real expectation only surfaced
when a live merge produced silence they noticed and asked about.

**Resolution**: Rebuilt `WasJudged` around a fundamentally different question
— not "did the provider run and land on open" but "does this run's bucket
differ from the prior stored bucket" — computed once, centrally, in
`classifyOne`/`classifyIssue` right after their dispatch switch, rather than
scattered per-branch (the original scattering is exactly what let three
different branches each get their own slightly-different, all-wrong rule).
Confirmed the intended scope explicitly with the operator before
implementing: every transition (Open→Merged, Open→Closed, Open→Stale,
Stale→Open) now notifies, for both PRs and issues identically; a same-bucket
re-judgment and a first-seen item still do not.

**Lesson**: A design decision documented with a plausible-sounding rationale
is not the same as a design decision the operator actually agreed to — "the
operator is not expected to act on a settled item further" turned out to be
someone's (the agent's) assumption about what the operator wants, presented
with enough confidence in the rubric's prose that it read as settled. When a
rule's entire justification is an inference about user intent rather than
something the user stated, that inference needs to be checked against reality
before it hardens into "the design," and it needs an actual test — not just a
comment — proving the rule does what the comment claims, so a change to it
later doesn't silently regress in one branch while getting fixed in another.

**Cost**: Live in production for an unknown number of merges/closures/stale
transitions before the operator happened to notice one specific silence and
ask about it — every prior transition of this kind produced no notification
and left no trace distinguishing "correctly quiet" from "silently swallowed."
Severity: Medium (the underlying classification and store were never wrong —
only the best-effort notification's trigger rule was too narrow, and the fix
required an explicit product conversation, not just a code read, to get
right).
be.

**Resolution**: Check `IncompleteResults` on every page of both search
functions and return a hard error immediately, mirroring how any other search
failure already aborts acquisition before touching the store (TDD 1.2, now
1.2a) — a known-partial result set is treated as no better than an outright
API error, not accepted as a best-effort answer.

**Lesson**: A function can be provably correct against every input it is ever
fed and still produce a wrong answer, when what actually varies between a
correct run and an incorrect one is which inputs the *upstream* call is
capable of returning — including a "successful" (200, no error) response that
is silently less complete than every other response the same call has ever
produced. When a defect resists explanation despite each step checking out
individually, the next place to look is whether the API contract itself has a
partial-success shape the code never considered, not whether the code's own
logic has a subtle flaw. GitHub's REST client library exposes the flag; it
does not raise it as an error, so nothing forces a caller to notice it exists.

**Cost**: Unknown how many prior runs this affected before the specific report
that triggered this investigation — search timeouts are intermittent and this
defect left no log trace, so there is no way to retroactively audit how often
it fired. Severity: Medium (a wrong deterministic fact — role — persisted
indefinitely once written, since nothing else in the pipeline re-derives or
corrects it once acquisition has set it, but confined to the rare timeout
window rather than a systemic every-run defect).
`state = not running`); nothing currently alive had any relationship to those
sessions.

**What was tried**: Nothing needed trying to find them — `tmux list-sessions`
plus each session's own creation timestamp was enough to see they predated the
current run by days. The real work was tracing *why* the pool's own `Close()`
(TDD 6.7), which does correctly `tmux kill-session` every member, had not run
for that particular invocation. Checking the operator's own action log for that
timestamp found a `launchctl bootout` issued minutes into that run, to reload
the launchd agent after an unrelated schedule-config edit.

**Root cause**: `defer`-based cleanup — `main`'s `defer closer.Close()` on the
provider, and the pool's own concurrent `Close()` on each member — only runs
when the function it is scoped to actually returns. `launchctl bootout` on a
still-running job sends it a kill signal; the process had no signal handling of
any kind, so it died immediately wherever it happened to be (mid-classification,
in this case), and every `defer` between that point and `main` never got a
chance to run. The tmux sessions those `defer`s would have killed were left
exactly as they were, with no other code anywhere aware they existed once their
owning process was gone.

**Resolution**: Two layers, aimed at the two different ways a process can stop
without returning normally.
1. `main` now installs `signal.NotifyContext` for SIGTERM/SIGINT, cancelling the
   run's context instead of leaving the process to die on the signal outright —
   a caught signal becomes a normal (if early) return through the same path
   that already reaches every `defer`, `launchctl bootout` included.
2. SIGKILL cannot be caught by any program, so as a backstop, a fresh
   session-kind provider now sweeps and kills any pre-existing
   `GSB-Harvester-*` tmux session older than a generous age floor before
   creating its own (this tool is single-shot and not designed to run two
   instances at once, so any such session already alive at that point cannot
   legitimately belong to a still-active run).

**Lesson**: `defer`-based cleanup is only as reliable as the assumption that the
function it is attached to gets to return — true for a normal error path, false
for anything that kills the process out from under it, and an unattended
scheduled job is exactly the context where an operator (or the scheduler
itself, reloading its own config) is most likely to do that without warning.
A resource whose lifetime is tied to an external, unmanaged process (a tmux
session, in this case) needs either signal handling to make "killed" behave
like "returned," or an independent sweep that can clean up after the case
signal handling cannot cover — ideally both, since neither alone is complete.

**Cost**: Found by operator inspection of `tmux list-sessions`, not by any log
or test — the orphaned sessions produced no error, no log line, and no visible
symptom in the tool's own output; they were simply idle processes consuming
resources indefinitely until someone happened to list tmux sessions and notice
the stale timestamps. Severity: Medium (resource leak, not a data-integrity or
classification-correctness defect — but unbounded over time on a job that runs
every 20 minutes for hours a day).

## 13. A notification predicate narrower than the item's status notifies silently-never

**Symptom**: No desktop notification arrived when a reviewer PR gained a "please
review" request. Delivery was healthy (notifications had worked for weeks) and
the store correctly recorded the request — `action: awaiting_review`, a fresh
companion note, moved into the reviewer "Awaiting Our Action" table. The run
that judged it logged nothing about notify at all.

**What was tried**:
- Suspected the first-seen exclusion — ruled out, the item had a prior record.
- Suspected the bucket-transition rule (#12) — but the operator reported the row
  *did* visibly change, so a bucket-only miss seemed wrong at first.
- Read the live store and run logs: the PR's bucket was `open` before and after;
  only its action/companion/table-placement moved. The notify step took the
  `Debug`-level "nothing changed, skipping" path, invisible at the default INFO
  level.

**Root cause**: The notify trigger keyed on a **bucket** transition
(`Bucket != priorBucket`), but an item's status — and the operator's notion of
"changed" — is action/companion/reviewer-ball-holding/CI/priority-inclusive. A
within-`open` change that alters the item's disposition (a review request making
it await our action) is not a bucket change, so it never entered the payload.
The gating flag was still named `WasJudged` while encoding "the bucket moved",
compounding the mismatch. Because the skip logged at `Debug`, a silently
swallowed change was indistinguishable at INFO from a run that correctly stayed
quiet.

**Resolution**: Gate notification on a diff of the item's **status signature** —
a value over its disposition-bearing fields (bucket, action and the ball-holding
derived from it, CI flag, priority, emoji, companion, close-reason, and the raw
`LastActivity` timestamp), excluding every `now`-relative value. It is one
shared definition of "same status", so a new status dimension is added in one
place and cannot be missed field-by-field. Renamed the flag to `StatusChanged`,
and raised the per-run notify decision to INFO so a silent skip can never hide.

**Lesson**: When a notification exists to prompt a look at an item's status, its
"did something change" predicate must cover the item's *whole* status, defined
once in a shared place — not a hand-picked subset. Any narrower predicate —
bucket-only here, open-only in #12 — silently misses the changes it does not
name, and a change-detector that fails by *not firing* leaves no error to
notice, so it must also log its decision at the default level. Same failure
family as #12, distinct root cause: predicate-vs-whole-status, not
open-only-vs-any-transition.

**Cost**: Live for an unknown span before the operator noticed the specific
silence and asked; every within-bucket status change in that window notified
silently-never, with no INFO-level trace. Severity: Medium (best-effort
notification only — classification and store stayed correct — but the operator's
core "someone is waiting on me" signal was the exact thing dropped).


---

## 14. A store edit made while a pre-lock run is in flight is silently clobbered

**Symptom**: A pin added via `--pin` was confirmed present in the store (a diff
against a backup showed exactly the one added `!pinned-pr` document, nothing
else), the job was redeployed and kickstarted, the run finished with exit 0 —
and the pinned PR was absent from the output. Worse, the pin document itself had
vanished from the store, though the CLI mutation and its round-trip were both
provably correct in isolation.

**What was tried**:
- Verified the installed binary had the pin feature and preserved a pin across a
  read→write cycle — it did.
- Checked the run log for the pin-override / pin-skipped lines — neither
  appeared, and the acquire count had not grown, so the pin never reached the
  acquisition pass.
- Reconstructed the run timeline from the log timestamps.

**Root cause**: A *scheduled* pipeline run on the **old** (pre-lock) binary was
already in flight when the pin was added — it had read the store into memory
before the pin existed, and it wrote its stale in-memory copy back afterward,
overwriting the pin. The store lockfile introduced by this very feature is
exactly what serializes a CLI edit against a concurrent run, but the in-flight
run's binary predated the lock and so could not participate in it. The pin then
looked lost to the next run, which read an already-clobbered store. The earlier
backup-diff passed only because it ran *before* the in-flight run's clobbering
write landed.

**Resolution**: For this incident, re-add the edit once no run is in flight and
the lock-aware binary is the one deployed, then kickstart — the new binary locks
correctly and the edit is stable. The general lesson: a change that introduces a
lock (or any new store-coordination invariant) does not take effect for a run
that is *already executing* under the old binary. When deploying such a change,
either confirm no run is in flight before making a coordinated store edit, or
make the edit only after the first full cycle on the new binary has completed —
the protection a lock provides begins with the first run that has it, not with
the deploy. Severity: Low (one-time migration race, self-correcting once the
lock-aware binary is live on both writers; no data beyond the single pin was at
risk, and the store round-trip was never itself faulty).


---

## 15. Hiding a tool from an MCP client by changing the list after it connected

**Symptom**: Every notification summary requested from the kiro session provider
failed after 5 to 10 seconds with `harness ended turn without calling the tool`,
and the Ollama fallback silently produced every summary instead. The run log
showed `summarize: primary failed, trying fallback` on essentially every run that
fired the hook, from the first one onward. Classification on the same provider
worked throughout.

**What was tried**:
- Reproduced it against two models and two prompts, which ruled out one model's
  habits or one prompt's wording.
- Logged every request the sink received during a live `Summarize`. The harness
  sent `tools/list` once, at connect, and never again. When asked for a summary
  it called `submit_verdict` with placeholder arguments, and the sink answered
  `unknown tool` because the active tool was `submit_summary`.

**Root cause**: The sink advertised only the active tool in `tools/list` and
declared `listChanged: false`, intending that the harness never see two callable
tools at once. A harness reads the tool list once when it connects, while the
verdict tool is active, and has no reason to read it again. The summary tool was
therefore never known to it, and the protocol error the sink returned for the
wrong-tool call ended the harness's turn with nothing recorded. The unit test
passed because it called `tools/list` again after switching the active tool,
which a real client does not do.

**Resolution**: List both tools every time, and enforce one-per-turn at the call:
a call to the tool the turn is not asking for returns an error tool result that
names the right tool, so the model can correct itself, and is never taken as the
result (TDD 6.10). Verified live: classify, summarize, classify, summarize in one
session all succeeded.

**Lesson**: A client's view of a server's tool list is fixed at connect time unless
the server both declares and sends list-change notifications. State that must
change per turn belongs in what the server accepts, not in what it lists. Test a
protocol server with the sequence a real client performs, listing once and then
calling, not with a client written to match the server's design.

**Cost**: Every summary since the notification hook shipped took a failed kiro
attempt and an Ollama call, adding 15 to 40 seconds to each firing run, and the
summary wording came from the fallback model. Nothing was lost, because the
fallback covered it, which is why it went unnoticed. Severity: Medium.

---

## 16. A changed deterministic rule cannot reach rows served from the unchanged-input cache

**Symptom**: After a fix to how an authored PR's disposition is derived was built,
installed and run, the rows it was meant to correct kept their old label. The run
was clean, the logs showed no error, and the document still carried the previous
run's wording on exactly the PRs the fix targeted.

**What was tried**:
- Confirmed the new binary was the one installed and that the run used it.
- Re-queried GitHub live to check the facts the rule reads — they were right.
- Read the cache-hit path in classification.

**Root cause**: An open PR whose fingerprint matches its stored one skips both the
provider call and the deterministic overrides, and copies the stored action
verbatim. The fingerprint hashes the rule's *inputs*; a change to the rule itself
alters no input, so the hash is identical and every cached row is served stale
until something unrelated moves it. The same cache is why a rule that adds a *new*
input must fold it into the fingerprint (only when set, so unaffected PRs keep
their hash and are not needlessly re-judged).

**Resolution**: Any deterministic disposition derived from hard GitHub facts is
re-derived on the cache-hit path as well, not only on the judged path. When
changing such a rule, test the cached path explicitly — a test that classifies a
fresh PR passes while the deployed rows stay wrong. Severity: Medium (silent; the
fix looks deployed and is not).

**Recurrence (a new fact on the crawl)**: The same shape, one layer up. A new
per-item fact read only while an item is crawled was acquired for just the
handful of items due that run, because the crawl skips idle items on a schedule
and carries their stored row. The rest showed nothing until each came due, and a
change to the fact on an idle item went unseen for days, since it did not reliably
touch the item's updated time. Reading it for every live item ahead of the crawl
decision, and treating a change as a reason to crawl, fixed it. The tell: a run
logging zero items crawled while the new fact is supposed to be visible.


---

## 17. Reusing one action for a second fact leaks its rendered claim onto rows it is false for

**Symptom**: Rows in "Awaiting Our Action" read "unresolved review feedback —"
on PRs the operator had checked by hand and found to have no unresolved feedback
at all.

**What was tried**:
- Queried the review threads live for each flagged PR — zero unresolved.
- Suspected the threads had been resolved after the run, which the timing allowed.

**Root cause**: A standing changes-requested verdict was made to reuse the
`review_feedback` action so it would land in the author's table for free. That
action's renderer prefixes its note with the claim that unresolved feedback
exists, which is true of the fact the action was named for and false of the new
one. Placement and wording are both driven by the action, so borrowing an action
for a placement borrows its sentence too.

**Resolution**: One action per fact. The verdict got its own `changes_requested`
action, which places the row identically and carries no unresolved-feedback claim.
Before pointing a new condition at an existing action, read every place that
renders or sorts by it. Severity: Medium (a false statement in the one place the
operator trusts).

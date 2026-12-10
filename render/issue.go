package render

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// Issue section headings and markers. Issues reuse the PR bucket glyphs where
// the bucket means the same thing, so the two halves of the document read
// consistently.
const (
	secIssues        = "🗒"
	secIssueAssigned = "📌"
	secIssueAuthored = "✍"
	secIssuePart     = "💬"
	secIssueStale    = "☠"
	secIssueClosed   = "⛔"

	// headingAwaitingOurAction titles the table of assigned issues awaiting the
	// operator, the same wording as the PR tables of that purpose.
	headingAwaitingOurAction = "Awaiting Our Action"

	// markIssueBallWithUs flags an issue awaiting a response from the operator,
	// used only when the model supplied no emoji of its own.
	markIssueBallWithUs = "⏳"
)

// issueCloseReasonEmoji maps each issue close reason to a deterministic glyph.
// Like the PR close-reason map it is not LLM-inferred: the reason is GitHub's own
// state_reason, a finite set, so a fixed emoji per value stays consistent run to
// run (TDD 8.2).
var issueCloseReasonEmoji = map[model.IssueCloseReason]string{
	model.IssueCloseReasonCompleted:  "✅",
	model.IssueCloseReasonNotPlanned: "🚫",
	model.IssueCloseReasonDuplicate:  "♻️",
	model.IssueCloseReasonReopened:   "🔁",
}

// planningStatusEmoji maps each planning status to a deterministic glyph, keyed
// by the lower-cased name. Like the close-reason map it is not model-inferred.
// The status is GitHub preview text that may gain values, so one this map does
// not know renders with planningStatusFallbackEmoji rather than failing.
var planningStatusEmoji = map[string]string{
	"backlog":     "📥",
	"todo":        "📋",
	"in progress": "🚧",
	"in review":   "👀",
}

const planningStatusFallbackEmoji = "🏷️"

// issueCloseReasonLabel is the human-readable name of each close reason, the
// wording GitHub's own issue status menu uses (completed shows as Done).
var issueCloseReasonLabel = map[model.IssueCloseReason]string{
	model.IssueCloseReasonCompleted:  "Done",
	model.IssueCloseReasonNotPlanned: "Not planned",
	model.IssueCloseReasonDuplicate:  "Duplicate",
	model.IssueCloseReasonReopened:   "Reopened",
}

// issueRoleSection is one per-role grouping of the Issues half: its glyph and
// label, in the order the sections appear. Assigned comes first because an
// assignment is an explicit ask of the operator (TDD 8.6, 8.10).
type issueRoleSection struct {
	role  model.IssueRole
	glyph string
	label string
}

var issueRoleSections = []issueRoleSection{
	{model.IssueRoleAssignee, secIssueAssigned, "Assigned"},
	{model.IssueRoleAuthor, secIssueAuthored, "Authored"},
	{model.IssueRoleParticipant, secIssuePart, "Participating"},
}

// writeIssuesSection emits the Issues half of the document: one active section
// per role (assigned, authored, participating), then Stale and Closed, each
// split by the same roles so an archived issue still shows how the operator was
// involved (TDD 8.6). Each bucket appears in exactly one place: a closed issue
// only under Closed, a stale one only under Stale.
func writeIssuesSection(b *strings.Builder, issues []model.Issue, now time.Time) {
	b.WriteString(fmt.Sprintf("# %s Issues\n\n", secIssues))

	if len(issues) == 0 {
		b.WriteString("_No issues._\n\n")
		return
	}

	active := map[model.IssueRole][]model.Issue{}
	stale := map[model.IssueRole][]model.Issue{}
	closed := map[model.IssueRole][]model.Issue{}
	for _, i := range issues {
		switch i.Bucket {
		case model.IssueBucketClosed:
			closed[i.Role] = append(closed[i.Role], i)
		case model.IssueBucketStale:
			stale[i.Role] = append(stale[i.Role], i)
		default:
			active[i.Role] = append(active[i.Role], i)
		}
	}
	var staleN, closedN int
	for _, sec := range issueRoleSections {
		sortIssueRowsByLastActivity(active[sec.role])
		sortIssueRowsByLastActivity(stale[sec.role])
		sortClosedIssueRows(closed[sec.role])
		staleN += len(stale[sec.role])
		closedN += len(closed[sec.role])
	}

	// Awaiting Our Action leads the active sections: the assigned issues whose
	// disposition is awaiting a response, set apart so the explicit asks of the
	// operator are not scanned for (TDD 8.18). Assigned keeps the rest.
	awaitingUs, assigned := splitAwaitingUs(active[model.IssueRoleAssignee])
	active[model.IssueRoleAssignee] = assigned
	writeOpenIssueTable(b, fmt.Sprintf("## %s (%d)", headingAwaitingOurAction, len(awaitingUs)), awaitingUs, now, "Status", issueStatusCell, false)
	for _, sec := range issueRoleSections {
		writeActiveIssueTable(b, fmt.Sprintf("## %s %s (%d)", sec.glyph, sec.label, len(active[sec.role])), active[sec.role], now)
	}

	b.WriteString(fmt.Sprintf("## %s Stale (%d)\n\n", secIssueStale, staleN))
	for _, sec := range issueRoleSections {
		writeStaleIssueTable(b, fmt.Sprintf("### %s %s (%d)", sec.glyph, sec.label, len(stale[sec.role])), stale[sec.role], now)
	}

	b.WriteString(fmt.Sprintf("## %s Closed (%d)\n\n", secIssueClosed, closedN))
	for _, sec := range issueRoleSections {
		writeClosedIssueTable(b, fmt.Sprintf("### %s %s (%d)", sec.glyph, sec.label, len(closed[sec.role])), closed[sec.role])
	}
}

// splitAwaitingUs partitions assigned open issues into those awaiting a response
// from the operator and the rest, preserving order.
func splitAwaitingUs(rows []model.Issue) (awaitingUs, rest []model.Issue) {
	for _, i := range rows {
		if i.Action == model.IssueActionAwaitingResponse {
			awaitingUs = append(awaitingUs, i)
		} else {
			rest = append(rest, i)
		}
	}
	return awaitingUs, rest
}

// writeActiveIssueTable emits one open-issue table.
func writeActiveIssueTable(b *strings.Builder, heading string, issues []model.Issue, now time.Time) {
	writeOpenIssueTable(b, heading, issues, now, "Status", issueStatusCell, true)
}

// writeStaleIssueTable emits one stale-issue table. Its shape matches the active
// table — a stale issue is still open upstream, so the same columns apply; the
// Reason column carries whatever note explains the quiet.
func writeStaleIssueTable(b *strings.Builder, heading string, issues []model.Issue, now time.Time) {
	writeOpenIssueTable(b, heading, issues, now, "Reason", issueNoteCell, true)
}

// writeOpenIssueTable emits a table of open issues whose last column is the
// note column named lastCol, rendered by lastCell. The issue's own planning
// status leads that cell, rendered from the fact and never from the model's
// note (TDD 8.11).
func writeOpenIssueTable(b *strings.Builder, heading string, issues []model.Issue, now time.Time, lastCol string, lastCell func(model.Issue) string, showAction bool) {
	b.WriteString(heading + "\n\n")
	if len(issues) == 0 {
		b.WriteString("_None._\n\n")
		return
	}
	// The Awaiting Our Action table omits the Action column: every row in it is
	// awaiting us, so the cell would only repeat the heading (TDD 8.18).
	hdr, sep := "| Repo | Issue | Title | Labels | Created | Age | Updated | ", "|------|-------|-------|--------|---------|-----|---------|"
	if showAction {
		hdr, sep = hdr+"Action | ", sep+"--------|"
	}
	b.WriteString(hdr + lastCol + " |\n")
	b.WriteString(sep + "--------|\n")
	for _, i := range issues {
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %s | ",
			escapePipes(i.Repo), issueNumLink(i), escapePipes(i.Title), labelsCell(i.Labels),
			i.Created.Format(dateLayout), age(now, i.Created), updated(now, i.LastActivity)))
		if showAction {
			b.WriteString(issueActionCell(i) + " | ")
		}
		b.WriteString(withPlanningStatus(i, lastCell(i)) + " |\n")
	}
	b.WriteString("\n")
}

// withPlanningStatus leads a note cell with the issue's own planning status,
// `👀 In review / <note>`, when it has one: a fixed emoji for the status, its
// name, then the model's cell. It is added after the note is built, so it shows
// whether or not the model produced a note, and an unverified or note-less row
// still states it; with no note there is nothing to follow the slash. The text
// is GitHub's, flattened to one table-safe line all the same.
func withPlanningStatus(i model.Issue, cell string) string {
	if i.PlanningStatus == "" {
		return cell
	}
	emoji, ok := planningStatusEmoji[strings.ToLower(strings.TrimSpace(i.PlanningStatus))]
	if !ok {
		emoji = planningStatusFallbackEmoji
	}
	lead := emoji + " " + companionText(i.PlanningStatus)
	if cell == "—" {
		return lead
	}
	return lead + " / " + cell
}

// writeClosedIssueTable emits one closed issue table. The outcome carries
// GitHub's own state reason with its deterministic glyph (TDD 8.2).
func writeClosedIssueTable(b *strings.Builder, heading string, issues []model.Issue) {
	b.WriteString(heading + "\n\n")
	if len(issues) == 0 {
		b.WriteString("_None._\n\n")
		return
	}
	b.WriteString("| Repo | Issue | Title | Labels | Closed | Outcome | Notes |\n")
	b.WriteString("|------|-------|-------|--------|--------|---------|-------|\n")
	for _, i := range issues {
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %s |\n",
			escapePipes(i.Repo), issueNumLink(i), escapePipes(i.Title), labelsCell(i.Labels),
			dateOrDash(i.ClosedAt), issueOutcome(i), issueNoteCell(i)))
	}
	b.WriteString("\n")
}

// issueOutcome renders the closed outcome: GitHub's state reason with its
// deterministic emoji.
func issueOutcome(i model.Issue) string {
	reason := string(i.CloseReason)
	if reason == "" {
		return "🚪 CLOSED"
	}
	if label := issueCloseReasonLabel[i.CloseReason]; label != "" {
		reason = label
	}
	if e := issueCloseReasonEmoji[i.CloseReason]; e != "" {
		reason = e + " " + reason
	}
	return "🚪 CLOSED / " + reason
}

// issueStatusCell renders the active-issue Status cell: the inferred note led by
// the model's emoji, or — for an issue with no conversation to judge — the bare
// action, which is a fact rather than a failure and so carries no unavailable
// marker (TDD 8.3).
func issueStatusCell(i model.Issue) string {
	note := companionText(i.Companion)
	if note == "" {
		// No note: either nothing was judged (zero-comment issue) or judgment
		// failed. Render the disposition itself so the row reads as a fact.
		note = issueActionLabel(i.Action)
	} else {
		note = withIssueEmoji(i, note)
	}
	if i.Emoji == "" && i.Action == model.IssueActionAwaitingResponse {
		// The ball is with us and the model supplied no emoji: lead with the
		// structural pending marker so the row still stands out.
		note = markIssueBallWithUs + " " + note
	}
	if i.Unverified {
		note += " ⚠️ unverified"
	}
	return withIssuePriority(i, note)
}

// issueActionCell renders the Action column of an open or stale issue table:
// the deterministic disposition as an emoji and a one- or two-word label, so
// who owes the next move reads at a glance. An issue with no action
// (a stale issue has none: nothing is awaited) renders a dash.
func issueActionCell(i model.Issue) string {
	switch i.Action {
	case model.IssueActionAwaitingResponse:
		return markIssueBallWithUs + " Awaiting us"
	case model.IssueActionAwaitingOthers:
		return "💤 Awaiting others"
	case model.IssueActionTriage:
		return "🆕 Triage"
	case model.IssueActionResolvedPendingClose:
		return "✅ Resolved"
	}
	return "—"
}

// issueActionLabel renders an issue action as human-readable prose for a row
// with no inferred note.
func issueActionLabel(a model.IssueAction) string {
	switch a {
	case model.IssueActionAwaitingResponse:
		return "awaiting our response"
	case model.IssueActionAwaitingOthers:
		return "awaiting others"
	case model.IssueActionTriage:
		return "no engagement yet"
	case model.IssueActionResolvedPendingClose:
		return "resolved, pending close"
	}
	return "—"
}

// issueNoteCell renders a plain note cell for an issue. An absent note on a
// closed issue is expected (nothing was judged), so it renders as a dash rather
// than the unavailable marker, which would read as a failure.
func issueNoteCell(i model.Issue) string {
	note := companionText(i.Companion)
	if note == "" {
		note = "—"
	} else {
		note = withIssueEmoji(i, note)
	}
	if i.Unverified {
		note += " ⚠️ unverified"
	}
	return withIssuePriority(i, note)
}

// withIssueEmoji prefixes the model-inferred emoji to a note when present.
func withIssueEmoji(i model.Issue, note string) string {
	if i.Emoji == "" {
		return note
	}
	return i.Emoji + " " + note
}

// withIssuePriority prefixes the elevated-priority marker so elevated issue rows
// are visibly distinguished, as PR rows are (TDD 3.5).
func withIssuePriority(i model.Issue, cell string) string {
	if i.Priority == model.PriorityElevated {
		return elevatedMarker + cell
	}
	return cell
}

// issueNumLink renders the "[#N](url)" Issue column.
func issueNumLink(i model.Issue) string {
	return fmt.Sprintf("[#%d](%s)", i.Number, i.URL)
}

// sortIssueRowsByLastActivity orders issue rows by LastActivity descending
// (most recently updated first), mirroring sortByLastActivity for PRs. It is
// used for the active and stale sections, which have no terminal date.
func sortIssueRowsByLastActivity(rows []model.Issue) {
	sort.SliceStable(rows, func(a, b int) bool {
		ea := rows[a].Priority == model.PriorityElevated
		eb := rows[b].Priority == model.PriorityElevated
		if ea != eb {
			return ea
		}
		aa, ab := rows[a].LastActivity, rows[b].LastActivity
		if !aa.Equal(ab) {
			return aa.After(ab) // most recently updated first
		}
		if rows[a].Repo != rows[b].Repo {
			return rows[a].Repo < rows[b].Repo
		}
		return rows[a].Number < rows[b].Number
	})
}

// sortClosedIssueRows orders the Closed section by most-recent-first ClosedAt
// (TDD 3.6), mirroring sortTerminalRows for PRs. Elevated priority still sorts
// first. Rows sharing a closed date (including two unset dates on
// pre-migration records) fall back to the repo/number order.
func sortClosedIssueRows(rows []model.Issue) {
	sort.SliceStable(rows, func(a, b int) bool {
		ea := rows[a].Priority == model.PriorityElevated
		eb := rows[b].Priority == model.PriorityElevated
		if ea != eb {
			return ea
		}
		ta, tb := issueClosedDate(rows[a]), issueClosedDate(rows[b])
		if !ta.Equal(tb) {
			return ta.After(tb) // most recent first
		}
		if rows[a].Repo != rows[b].Repo {
			return rows[a].Repo < rows[b].Repo
		}
		return rows[a].Number < rows[b].Number
	})
}

// issueClosedDate returns an issue's ClosedAt, or the zero time if unset (a
// record written before the field existed).
func issueClosedDate(i model.Issue) time.Time {
	if i.ClosedAt != nil {
		return *i.ClosedAt
	}
	return time.Time{}
}

// issueBucketCounts counts issues per bucket for the summary table.
func issueBucketCounts(issues []model.Issue) (open, stale, closed int) {
	for _, i := range issues {
		switch i.Bucket {
		case model.IssueBucketOpen:
			open++
		case model.IssueBucketStale:
			stale++
		case model.IssueBucketClosed:
			closed++
		}
	}
	return
}

// filterIssueRole selects issues by role.
func filterIssueRole(issues []model.Issue, role model.IssueRole) []model.Issue {
	var out []model.Issue
	for _, i := range issues {
		if i.Role == role {
			out = append(out, i)
		}
	}
	return out
}

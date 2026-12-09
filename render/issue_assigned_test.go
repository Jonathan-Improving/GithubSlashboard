package render

import (
	"strings"
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// assignedSampleIssues holds one issue per role in each of the three buckets,
// so every role's active, stale and closed table has exactly one row.
func assignedSampleIssues() []model.Issue {
	created := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	closed := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	recent := issueNow.Add(-3 * 24 * time.Hour)
	var out []model.Issue
	n := 0
	for _, role := range []model.IssueRole{model.IssueRoleAssignee, model.IssueRoleAuthor, model.IssueRoleParticipant} {
		for _, bucket := range []model.IssueBucket{model.IssueBucketOpen, model.IssueBucketStale, model.IssueBucketClosed} {
			n++
			iss := model.Issue{
				Repo: "a/x", Number: n, Title: string(role) + " " + string(bucket), URL: "u",
				Role: role, Bucket: bucket, Created: created, LastActivity: recent,
			}
			if bucket == model.IssueBucketClosed {
				iss.ClosedAt = &closed
				iss.CloseReason = model.IssueCloseReasonCompleted
			}
			out = append(out, iss)
		}
	}
	return out
}

// TestAssignedIssuesSectionComesFirst covers TDD 8.6 and 8.10: assigned issues
// get an active section of their own, ahead of Authored and Participating, and
// the Stale and Closed sections split by the same three roles in that order.
func TestAssignedIssuesSectionComesFirst(t *testing.T) {
	md := Render(nil, assignedSampleIssues(), nil, "x", issueNow)
	issues := md[strings.Index(md, "# 🗒 Issues"):]

	order := []string{
		"## 📌 Assigned (1)", "## ✍ Authored (1)", "## 💬 Participating (1)",
		"## ☠ Stale (3)", "### 📌 Assigned (1)", "### ✍ Authored (1)", "### 💬 Participating (1)",
		"## ⛔ Closed (3)", "### 📌 Assigned (1)", "### ✍ Authored (1)", "### 💬 Participating (1)",
	}
	rest := issues
	for _, want := range order {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("heading %q missing or out of order (TDD 8.6, 8.10)\n%s", want, issues)
		}
		rest = rest[i+len(want):]
	}
}

// TestAssignedIssueRowsLandUnderAssigned covers TDD 8.10: each assigned issue
// is listed under Assigned in its bucket's section and nowhere else.
func TestAssignedIssueRowsLandUnderAssigned(t *testing.T) {
	md := Render(nil, assignedSampleIssues(), nil, "x", issueNow)
	issues := md[strings.Index(md, "# 🗒 Issues"):]

	for _, c := range []struct{ title, under string }{
		{"assignee open", "## 📌 Assigned"},
		{"assignee stale", "### 📌 Assigned"},
		{"assignee closed", "### 📌 Assigned"},
	} {
		if strings.Count(issues, c.title) != 1 {
			t.Errorf("%q should appear exactly once, got %d", c.title, strings.Count(issues, c.title))
			continue
		}
		row := strings.Index(issues, c.title)
		heading := strings.LastIndex(issues[:row], "\n#") + 1
		if !strings.HasPrefix(issues[heading:], c.under) {
			t.Errorf("%q is not listed under %q", c.title, c.under)
		}
	}
}

// TestSummaryCarriesAssigneeRow covers TDD 8.6: the summary has a row for
// assigned issues, ahead of the author and participant rows.
func TestSummaryCarriesAssigneeRow(t *testing.T) {
	md := Render(nil, assignedSampleIssues(), nil, "x", issueNow)
	a := strings.Index(md, "| Assignee (issue) | 1 | 1 | — | 1 | 3 |")
	b := strings.Index(md, "| Author (issue) | 1 | 1 | — | 1 | 3 |")
	if a < 0 || b < 0 || a > b {
		t.Errorf("summary should list Assignee (issue) before Author (issue)\n%s", md)
	}
}

// TestAssignedAwaitingUsGetsOwnTable covers TDD 8.18: an open assigned issue
// awaiting a response is listed under Awaiting Our Action, ahead of Assigned,
// and only there; other assigned issues and other roles are unaffected.
func TestAssignedAwaitingUsGetsOwnTable(t *testing.T) {
	created := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	mk := func(n int, role model.IssueRole, a model.IssueAction) model.Issue {
		return model.Issue{Repo: "a/x", Number: n, Title: "T" + string(rune('A'+n)), URL: "u",
			Role: role, Bucket: model.IssueBucketOpen, Action: a, Created: created, LastActivity: issueNow}
	}
	issues := []model.Issue{
		mk(1, model.IssueRoleAssignee, model.IssueActionAwaitingResponse),
		mk(2, model.IssueRoleAssignee, model.IssueActionAwaitingOthers),
		mk(3, model.IssueRoleAuthor, model.IssueActionAwaitingResponse),
	}
	md := Render(nil, issues, nil, "x", issueNow)
	sec := md[strings.Index(md, "# 🗒 Issues"):]
	aw := strings.Index(sec, "## Awaiting Our Action (1)")
	as := strings.Index(sec, "## 📌 Assigned (1)")
	au := strings.Index(sec, "## ✍ Authored (1)")
	if aw < 0 || as < aw || au < as {
		t.Fatalf("want Awaiting Our Action (1) before Assigned (1) before Authored (1) (TDD 8.18)\n%s", sec)
	}
	if !strings.Contains(sec[aw:as], "[#1]") || strings.Contains(sec[aw:as], "[#2]") {
		t.Fatalf("awaiting table must hold only issue 1\n%s", sec[aw:as])
	}
	if !strings.Contains(sec[as:au], "[#2]") || strings.Contains(sec[as:au], "[#1]") {
		t.Fatalf("assigned table must hold only issue 2\n%s", sec[as:au])
	}
	if strings.Contains(sec[:au], "[#3]") {
		t.Fatalf("authored awaiting issue must stay under Authored")
	}
	if strings.Contains(sec[aw:as], "| Action |") || strings.Contains(sec[aw:as], "Awaiting us") {
		t.Fatalf("awaiting table must have no Action column\n%s", sec[aw:as])
	}
	if !strings.Contains(sec[as:au], "| Action |") {
		t.Fatalf("assigned table keeps its Action column\n%s", sec[as:au])
	}
}

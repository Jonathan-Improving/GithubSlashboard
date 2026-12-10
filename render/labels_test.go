package render

import (
	"strings"
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

func TestLabelDotMapsColourToNearestDot(t *testing.T) {
	cases := map[string]string{
		"d73a4a":  dotRed,    // GitHub's default "bug"
		"#ff0000": dotRed,    // leading '#' tolerated
		"e99695":  dotRed,    // a pale red is still red
		"d93f0b":  dotOrange, //
		"fbca04":  dotYellow, //
		"0e8a16":  dotGreen,  //
		"0075ca":  dotBlue,   // GitHub's default "documentation"
		"a2eeef":  dotBlue,   // cyan falls to blue
		"5319e7":  dotPurple, //
		"e4669e":  dotPurple, // pink falls to purple
		"7d4a1a":  dotBrown,  // a dark orange
		"000000":  dotBlack,
		"444444":  dotBlack, // a dark grey
		"ffffff":  dotWhite, // GitHub's default "invalid" is near this
		"cfd3d7":  dotWhite, // a light grey
		"":        dotWhite, // unparseable colours fall to the neutral dot
		"zzzzzz":  dotWhite,
	}
	for hex, want := range cases {
		if got := labelDot(hex); got != want {
			t.Errorf("labelDot(%q) = %s, want %s", hex, got, want)
		}
	}
}

func TestLabelsCell(t *testing.T) {
	got := labelsCell([]model.IssueLabel{{Name: "bug 🐞", Color: "d73a4a"}, {Name: "python 🐍", Color: "5319e7"}})
	if want := "🔴 *bug 🐞* 🟣 *python 🐍*"; got != want {
		t.Errorf("labelsCell = %q, want %q", got, want)
	}
	if got := labelsCell(nil); got != "—" {
		t.Errorf("no labels = %q, want a dash", got)
	}
	// Markdown in a name must not end the italics early or break the row.
	if got := labelsCell([]model.IssueLabel{{Name: "a*b_c|d\n e", Color: "0e8a16"}}); got != `🟢 *a\*b\_c\|d e*` {
		t.Errorf("escaped = %q", got)
	}
}

// Every issue table, open, stale and closed, carries the Labels column.
func TestIssueTablesCarryLabels(t *testing.T) {
	closedAt := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	bug := []model.IssueLabel{{Name: "bug 🐞", Color: "d73a4a"}}
	issues := []model.Issue{
		{Repo: "a/x", Number: 1, Title: "open", Role: model.IssueRoleAuthor, Bucket: model.IssueBucketOpen,
			Action: model.IssueActionAwaitingOthers, Labels: bug},
		{Repo: "a/x", Number: 2, Title: "stale", Role: model.IssueRoleAuthor, Bucket: model.IssueBucketStale, Labels: bug},
		{Repo: "a/x", Number: 3, Title: "closed", Role: model.IssueRoleAuthor, Bucket: model.IssueBucketClosed,
			ClosedAt: &closedAt, Labels: bug},
	}
	var b strings.Builder
	writeIssuesSection(&b, issues, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	md := b.String()
	for _, row := range []string{"| open | 🔴 *bug 🐞* |", "| stale | 🔴 *bug 🐞* |", "| closed | 🔴 *bug 🐞* |"} {
		if !strings.Contains(md, row) {
			t.Errorf("missing %q in:\n%s", row, md)
		}
	}
}

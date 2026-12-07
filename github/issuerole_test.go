package github

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// searchIssueItemsResponse renders a search/issues body of plain issues (no
// pull_request link), all closed so FetchIssues carries a stored closed record
// without a per-issue read.
func searchIssueItemsResponse(numbers ...int) string {
	var items []string
	for _, n := range numbers {
		items = append(items, fmt.Sprintf(`{
			"number": %d,
			"title": "issue %d",
			"html_url": "https://github.com/octo/example/issues/%d",
			"state": "closed",
			"state_reason": "completed",
			"created_at": "2026-01-01T00:00:00Z",
			"closed_at": "2026-02-01T00:00:00Z",
			"updated_at": "2026-02-01T00:00:00Z"
		}`, n, n, n))
	}
	return fmt.Sprintf(`{"total_count": %d, "incomplete_results": false, "items": [%s]}`,
		len(numbers), strings.Join(items, ","))
}

// TestFetchIssuesRolePrecedence covers TDD 8.1 and 8.10: an issue more than one
// search lists takes the highest-ranked role, assignee over author over
// participant, and the role is re-derived even for a closed issue carried
// forward from the store, whose stored role predates the change.
//
//	#1 authored and assigned          -> assignee
//	#2 commented on and assigned      -> assignee
//	#3 authored only                  -> author
//	#4 commented on only              -> participant
//	#5 assigned only                  -> assignee
func TestFetchIssuesRolePrecedence(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "assignee:"):
			_, _ = w.Write([]byte(searchIssueItemsResponse(1, 2, 5)))
		case strings.Contains(q, "commenter:"):
			_, _ = w.Write([]byte(searchIssueItemsResponse(2, 4)))
		case strings.Contains(q, "author:"):
			_, _ = w.Write([]byte(searchIssueItemsResponse(1, 3)))
		default:
			t.Errorf("unexpected search %q", q)
			_, _ = w.Write([]byte(searchIssueItemsResponse()))
		}
	}))
	defer ts.Close()

	c := newTestSearchClient(t, ts)
	prior := map[string]model.Issue{}
	for n := 1; n <= 5; n++ {
		// Stored before the assignee role existed: everything not authored
		// was participant.
		role := model.IssueRoleParticipant
		if n == 1 || n == 3 {
			role = model.IssueRoleAuthor
		}
		iss := model.Issue{Repo: "octo/example", Number: n, Role: role, Bucket: model.IssueBucketClosed}
		prior[iss.Key()] = iss
	}

	out, err := c.FetchIssues(t.Context(), prior, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("FetchIssues: %v", err)
	}
	want := map[int]model.IssueRole{
		1: model.IssueRoleAssignee, 2: model.IssueRoleAssignee, 3: model.IssueRoleAuthor,
		4: model.IssueRoleParticipant, 5: model.IssueRoleAssignee,
	}
	if len(out) != len(want) {
		t.Fatalf("want %d issues, got %d", len(want), len(out))
	}
	for _, iss := range out {
		if iss.Role != want[iss.Number] {
			t.Errorf("#%d role = %q, want %q", iss.Number, iss.Role, want[iss.Number])
		}
		if iss.Bucket != model.IssueBucketClosed {
			t.Errorf("#%d carried bucket = %q, want closed", iss.Number, iss.Bucket)
		}
	}
}

package github

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// planningServer answers every issue-status GraphQL request with body and
// counts the requests.
func planningServer(t *testing.T, body string) (*Client, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), "fragment planning on") {
			http.NotFound(w, r)
			return
		}
		n.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	c := newTestSearchClient(t, ts)
	c.http = ts.Client()
	c.graphqlURL = ts.URL + "/graphql"
	c.SetGraphQLPolicy(GraphQLPolicy{BatchSize: 10})
	return c, &n
}

func planningIssue() *model.Issue {
	return &model.Issue{Repo: "o/n", Number: 9, Role: model.IssueRoleAuthor}
}

// TDD 8.11: an open issue's own status is read; one with none reads as empty.
func TestReadPlanningStatusRecordsTheIssuesOwnStatus(t *testing.T) {
	c, _ := planningServer(t, `{"data":{"i0":{"issue":{"status":{"name":"In review"}}},"i1":{"issue":{"status":null}}}}`)
	a, b := planningIssue(), planningIssue()
	b.Number = 10
	c.readPlanningStatus(t.Context(), []*model.Issue{a, b}, nil, quietLog)
	if a.PlanningStatus != "In review" {
		t.Errorf("PlanningStatus = %q, want In review", a.PlanningStatus)
	}
	if b.PlanningStatus != "" {
		t.Errorf("an issue with no status reads %q, want empty", b.PlanningStatus)
	}
}

// TDD 8.13: a successful read of an issue that now has no status clears the
// stored one.
func TestReadPlanningStatusClearsWhenIssueHasNone(t *testing.T) {
	c, _ := planningServer(t, `{"data":{"i0":{"issue":{"status":null}}}}`)
	iss := planningIssue()
	prior := map[string]model.Issue{iss.Key(): {PlanningStatus: "Todo"}}
	c.readPlanningStatus(t.Context(), []*model.Issue{iss}, prior, quietLog)
	if iss.PlanningStatus != "" {
		t.Errorf("PlanningStatus = %q, want cleared by a successful read", iss.PlanningStatus)
	}
}

// TDD 8.13: a read GitHub refuses is unknown, not none: the stored value
// survives, nothing fails, and later batches are not tried.
func TestReadPlanningStatusKeepsStoredValueWhenUnreadable(t *testing.T) {
	c, n := planningServer(t, `{"data":null,"errors":[{"message":"Field 'status' doesn't exist on type 'Issue'","path":["query","i0","issue","status"]}]}`)
	a, b := planningIssue(), planningIssue()
	b.Number = 10
	prior := map[string]model.Issue{a.Key(): {PlanningStatus: "Todo"}}
	c.SetGraphQLPolicy(GraphQLPolicy{BatchSize: 1})
	c.readPlanningStatus(t.Context(), []*model.Issue{a, b}, prior, quietLog)

	if a.PlanningStatus != "Todo" {
		t.Errorf("PlanningStatus = %q, want the stored Todo carried forward", a.PlanningStatus)
	}
	if b.PlanningStatus != "" {
		t.Errorf("an issue never read successfully must show none, got %q", b.PlanningStatus)
	}
	if n.Load() != 1 {
		t.Errorf("%d requests after a failure, want 1 (no per-batch retry storm)", n.Load())
	}
}

// A closed issue no longer shows a status, so none is read for it.
func TestReadPlanningStatusSkipsClosedIssues(t *testing.T) {
	c, n := planningServer(t, `{"data":{}}`)
	iss := planningIssue()
	iss.GitHubClosed = true
	c.readPlanningStatus(t.Context(), []*model.Issue{iss}, nil, quietLog)
	if n.Load() != 0 {
		t.Errorf("%d requests for a closed issue, want 0", n.Load())
	}
}

// TDD 8.14, 8.16: a status change on an issue that is otherwise idle and not
// due makes it due, so it is re-judged and notified without waiting its turn;
// an unchanged status leaves it on its schedule.
func TestPlanningStatusChangeMakesAnIdleIssueDue(t *testing.T) {
	now := mustTime("2026-12-09T12:00:00Z")
	old := model.Issue{
		Repo: "o/n", Number: 9, Role: model.IssueRoleAuthor,
		LastActivity: now.Add(-90 * 24 * time.Hour), LastQueried: now.Add(-time.Minute),
		PlanningStatus: "Todo",
	}
	policy := RevisitPolicy{Factor: 0.5, Min: time.Hour, Max: 24 * time.Hour}

	if assess(issueCrawlState(old, old), policy, now).due {
		t.Fatal("an idle issue just crawled, with its status unchanged, must not be due")
	}
	moved := old
	moved.PlanningStatus = "In review"
	if !assess(issueCrawlState(old, moved), policy, now).due {
		t.Error("a status change must make the issue due")
	}
}

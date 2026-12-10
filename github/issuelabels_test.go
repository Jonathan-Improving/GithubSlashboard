package github

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// A carried closed issue takes the labels this run's search reports, not the
// stored ones: labels change without the issue being re-crawled, and the
// rendered column must not lag them.
func TestFetchIssuesRefreshesLabelsOnCarriedRecord(t *testing.T) {
	body := strings.Replace(searchIssueItemsResponse(1), `"state": "closed"`,
		`"state": "closed", "labels": [{"name": "bug 🐞", "color": "d73a4a"}, {"name": "python 🐍", "color": "5319e7"}]`, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Query().Get("q"), "author:") {
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte(searchIssueItemsResponse()))
	}))
	defer ts.Close()

	stored := model.Issue{Repo: "octo/example", Number: 1, Role: model.IssueRoleAuthor,
		Bucket: model.IssueBucketClosed, Labels: []model.IssueLabel{{Name: "stale-label", Color: "000000"}}}
	out, err := newTestSearchClient(t, ts).FetchIssues(t.Context(), map[string]model.Issue{stored.Key(): stored},
		false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("FetchIssues: %v", err)
	}
	want := []model.IssueLabel{{Name: "bug 🐞", Color: "d73a4a"}, {Name: "python 🐍", Color: "5319e7"}}
	if len(out) != 1 || !reflect.DeepEqual(out[0].Labels, want) {
		t.Fatalf("labels = %+v, want %+v", out, want)
	}
}

// The GraphQL search carries an issue's labels into the same shape as REST.
func TestGraphQLSearchMapsIssueLabels(t *testing.T) {
	body := `{"data":{"search":{"issueCount":1,"pageInfo":{"hasNextPage":false},"nodes":[
		{"__typename":"Issue","number":9,"title":"t","url":"https://github.com/o/n/issues/9",
		"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z","state":"OPEN",
		"comments":{"totalCount":0},"labels":{"nodes":[{"name":"bug 🐞","color":"d73a4a"}]}}]}}}`
	s := &searchStub{gqlBody: body}
	issues, err := newSearchStubClient(t, s).searchIssues(ctx(), "is:issue author:x", model.IssueRoleAuthor)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.IssueLabel{{Name: "bug 🐞", Color: "d73a4a"}}
	if len(issues) != 1 || !reflect.DeepEqual(issues[0].Labels, want) {
		t.Fatalf("issues = %+v, want labels %+v", issues, want)
	}
}

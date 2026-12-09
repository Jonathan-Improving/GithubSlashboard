package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// One rich open PR (o/n#7) and one closed issue (o/n#9), served identically
// through REST and through GraphQL, so the two read paths can be compared.

const restPull7 = `{"number":7,"title":"Add thing","html_url":"https://github.com/o/n/pull/7",
 "state":"open","merged":false,"mergeable":false,"mergeable_state":"blocked",
 "user":{"login":"alice"},"requested_reviewers":[{"login":"carol"}],
 "head":{"sha":"abc"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-05T00:00:00Z"}`

const restComments7 = `[
 {"user":{"login":"lint-bot[bot]"},"body":"style nit","created_at":"2026-01-02T00:00:00Z"},
 {"user":{"login":"bob"},"body":"looks close","created_at":"2026-01-03T00:00:00Z"}]`

const restReviews7 = `[
 {"user":{"login":"bob"},"state":"CHANGES_REQUESTED","body":"fix the test","submitted_at":"2026-01-03T12:00:00Z"}]`

const restTimeline7 = `[
 {"event":"labeled","actor":{"login":"alice"},"created_at":"2026-01-01T01:00:00Z","label":{"name":"bug"}},
 {"event":"committed","sha":"abc","committer":{"date":"2026-01-03T18:00:00Z"}},
 {"event":"review_requested","actor":{"login":"alice"},"created_at":"2026-01-01T03:00:00Z"}]`

const restChecks7 = `{"total_count":2,"check_runs":[
 {"name":"lint","status":"completed","conclusion":"failure","completed_at":"2026-01-04T00:00:00Z"},
 {"name":"test","status":"in_progress"}]}`

const threadsBody7 = `{"data":{"repository":{"pullRequest":{"reviewDecision":"REVIEW_REQUIRED",
 "reviewThreads":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[
  {"isResolved":false,"isOutdated":false,"comments":{"nodes":[{"author":{"login":"bob"},"createdAt":"2026-01-03T13:00:00Z"}]}}]}}}}}`

// gqlPR7 is the same PR as the batched read returns it. commentsNext marks a
// second page of comments, which must send the PR to REST.
func gqlPR7(commentsNext bool) string {
	return fmt.Sprintf(`{"pullRequest":{"title":"Add thing","url":"https://github.com/o/n/pull/7",
 "createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-05T00:00:00Z","state":"OPEN","merged":false,
 "mergedAt":null,"closedAt":null,"author":{"__typename":"User","login":"alice"},
 "mergeable":"CONFLICTING","mergeStateStatus":"BLOCKED","reviewRequests":{"totalCount":1,"pageInfo":{"hasNextPage":false},"nodes":[{"requestedReviewer":{"__typename":"User","login":"carol"}}]},"headRefOid":"abc",
 "comments":{"totalCount":2,"pageInfo":{"hasNextPage":%t,"endCursor":"x"},"nodes":[
  {"author":{"__typename":"Bot","login":"lint-bot"},"createdAt":"2026-01-02T00:00:00Z","body":"style nit"},
  {"author":{"__typename":"User","login":"bob"},"createdAt":"2026-01-03T00:00:00Z","body":"looks close"}]},
 "reviews":{"pageInfo":{"hasNextPage":false},"nodes":[
  {"author":{"__typename":"User","login":"bob"},"state":"CHANGES_REQUESTED","body":"fix the test","submittedAt":"2026-01-03T12:00:00Z"}]},
 "timelineItems":{"pageInfo":{"hasNextPage":false},"nodes":[
  {"__typename":"LabeledEvent","createdAt":"2026-01-01T01:00:00Z","actor":{"__typename":"User","login":"alice"},"label":{"name":"bug"}},
  {"__typename":"ReviewRequestedEvent","createdAt":"2026-01-01T03:00:00Z","actor":{"__typename":"User","login":"alice"}}]},
 "reviewDecision":"REVIEW_REQUIRED",
 "reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[
  {"isResolved":false,"isOutdated":false,"comments":{"nodes":[{"author":{"login":"bob"},"createdAt":"2026-01-03T13:00:00Z"}]}}]},
 "commits":{"nodes":[{"commit":{"oid":"abc","committedDate":"2026-01-03T18:00:00Z","checkSuites":{"pageInfo":{"hasNextPage":false},"nodes":[
  {"checkRuns":{"pageInfo":{"hasNextPage":false},"nodes":[
   {"name":"lint","status":"COMPLETED","conclusion":"FAILURE","completedAt":"2026-01-04T00:00:00Z","isRequired":true},
   {"name":"test","status":"IN_PROGRESS","conclusion":null,"completedAt":null}]}}]}}}]}}}`, commentsNext)
}

const restIssue9 = `{"number":9,"title":"Broken","html_url":"https://github.com/o/n/issues/9","state":"closed",
 "state_reason":"not_planned","closed_at":"2026-02-02T00:00:00Z","comments":1,"user":{"login":"carol"},
 "created_at":"2026-02-01T00:00:00Z"}`

const restComments9 = `[{"user":{"login":"dave"},"body":"me too","created_at":"2026-02-01T05:00:00Z"}]`

const restTimeline9 = `[{"event":"closed","actor":{"login":"carol"},"created_at":"2026-02-02T00:00:00Z"}]`

const gqlIssue9 = `{"issue":{"author":{"__typename":"User","login":"carol"},"state":"CLOSED","stateReason":"NOT_PLANNED",
 "closedAt":"2026-02-02T00:00:00Z",
 "comments":{"totalCount":1,"pageInfo":{"hasNextPage":false},"nodes":[
  {"author":{"__typename":"User","login":"dave"},"createdAt":"2026-02-01T05:00:00Z","body":"me too"}]},
 "timelineItems":{"pageInfo":{"hasNextPage":false},"nodes":[
  {"__typename":"ClosedEvent","createdAt":"2026-02-02T00:00:00Z","actor":{"__typename":"User","login":"carol"}}]}}}`

// readStub serves both read paths and counts what each was asked.
type readStub struct {
	mu           sync.Mutex
	commentsNext bool // the batch reports a second page of PR comments
	nullIssue    bool // the batch reports the issue alias null, with an error
	restGets     map[string]int
	batches      int
}

func (s *readStub) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	if p == "/graphql" {
		b, _ := io.ReadAll(r.Body)
		q := string(b)
		switch {
		case strings.Contains(q, "on PullRequest"):
			s.batches++
			_, _ = fmt.Fprintf(w, `{"data":{"i0":%s}}`, gqlPR7(s.commentsNext))
		case strings.Contains(q, "fragment issue on"):
			s.batches++
			if s.nullIssue {
				_, _ = w.Write([]byte(`{"data":{"i0":null},"errors":[{"message":"nope","path":["i0"]}]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"data":{"i0":%s}}`, gqlIssue9)
		default:
			_, _ = w.Write([]byte(threadsBody7))
		}
		return
	}
	s.restGets[p]++
	body := map[string]string{
		"/repos/o/n/pulls/7":                restPull7,
		"/repos/o/n/issues/7/comments":      restComments7,
		"/repos/o/n/pulls/7/reviews":        restReviews7,
		"/repos/o/n/issues/7/timeline":      restTimeline7,
		"/repos/o/n/commits/abc/check-runs": restChecks7,
		"/repos/o/n/issues/9":               restIssue9,
		"/repos/o/n/issues/9/comments":      restComments9,
		"/repos/o/n/issues/9/timeline":      restTimeline9,
	}[p]
	if body == "" {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write([]byte(body))
}

func newReadStubClient(t *testing.T, s *readStub, batch int) *Client {
	t.Helper()
	s.restGets = map[string]int{}
	ts := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(ts.Close)
	c := newTestSearchClient(t, ts)
	c.http = ts.Client()
	c.graphqlURL = ts.URL + "/graphql"
	c.SetGraphQLPolicy(GraphQLPolicy{BatchSize: batch})
	return c
}

func searchedPR7() *model.PR {
	p, _ := prFromIssue(searchNode{Typename: "PullRequest", Number: 7, Title: "Add thing",
		URL: "https://github.com/o/n/pull/7", State: "OPEN"}.asIssue(), model.RoleSubmitter)
	p.Created = mustTime("2026-01-01T00:00:00Z")
	return &p
}

func searchedIssue9() *model.Issue {
	return &model.Issue{Repo: "o/n", Number: 9, Title: "Broken", Role: model.IssueRoleAuthor,
		Created: mustTime("2026-02-01T00:00:00Z")}
}

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// TDD 1.24: the batched read yields the same trail and hard facts as REST.
func TestBatchedReadMatchesREST(t *testing.T) {
	viaREST, viaBatch := searchedPR7(), searchedPR7()
	if err := newReadStubClient(t, &readStub{}, 0).readPRs(ctx(), []*model.PR{viaREST}, quietLog); err != nil {
		t.Fatal(err)
	}
	s := &readStub{}
	if err := newReadStubClient(t, s, 10).readPRs(ctx(), []*model.PR{viaBatch}, quietLog); err != nil {
		t.Fatal(err)
	}
	if len(s.restGets) != 0 {
		t.Fatalf("batched read fell back to REST: %v", s.restGets)
	}
	if !reflect.DeepEqual(viaREST, viaBatch) {
		t.Errorf("PR differs between read paths:\nREST:  %+v\nbatch: %+v", *viaREST, *viaBatch)
	}
	// The fixture exercises every hard fact, so equality is not vacuous.
	if !viaBatch.CIFailing || !viaBatch.ChangesRequested || viaBatch.UnresolvedThreads != 1 ||
		!viaBatch.PendingReviewers || viaBatch.MergeableState != "blocked" || viaBatch.Mergeable == nil ||
		*viaBatch.Mergeable || !hasAuthor(viaBatch.Events, "lint-bot[bot]") {
		t.Errorf("fixture facts not as served: %+v", *viaBatch)
	}
	// Last activity is the push, after every human event; the later CI
	// completion and updated time are automation's and do not count (TDD 5.5).
	if want := mustTime("2026-01-03T18:00:00Z"); !viaBatch.LastActivity.Equal(want) {
		t.Errorf("last activity = %v, want the push at %v", viaBatch.LastActivity, want)
	}

	issREST, issBatch := searchedIssue9(), searchedIssue9()
	if err := newReadStubClient(t, &readStub{}, 0).readIssues(ctx(), []*model.Issue{issREST}, quietLog); err != nil {
		t.Fatal(err)
	}
	if err := newReadStubClient(t, &readStub{}, 10).readIssues(ctx(), []*model.Issue{issBatch}, quietLog); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(issREST, issBatch) {
		t.Errorf("issue differs between read paths:\nREST:  %+v\nbatch: %+v", *issREST, *issBatch)
	}
	if !issBatch.GitHubClosed || issBatch.CloseReason == "" || issBatch.CommentCount != 1 {
		t.Errorf("issue fixture facts not as served: %+v", *issBatch)
	}
}

// TDD 1.25, 1.29: an item the batch cannot read whole is read through REST,
// and the log says which item and why.
func TestBatchedReadFallsBackPerItem(t *testing.T) {
	s := &readStub{commentsNext: true}
	p := searchedPR7()
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))
	if err := newReadStubClient(t, s, 10).readPRs(ctx(), []*model.PR{p}, log); err != nil {
		t.Fatal(err)
	}
	if s.restGets["/repos/o/n/pulls/7"] != 1 {
		t.Errorf("paged PR not re-read through REST: %v", s.restGets)
	}
	if len(p.Events) == 0 {
		t.Error("fallback left the PR without a trail")
	}

	s = &readStub{nullIssue: true}
	iss := searchedIssue9()
	if err := newReadStubClient(t, s, 10).readIssues(ctx(), []*model.Issue{iss}, log); err != nil {
		t.Fatal(err)
	}
	if s.batches != 1 || s.restGets["/repos/o/n/issues/9"] != 1 || !iss.GitHubClosed {
		t.Errorf("null alias not re-read through REST: batches=%d gets=%v", s.batches, s.restGets)
	}
	// Each fallback is logged with the item and why, so its cause is visible
	// from the run log alone.
	for _, want := range []string{
		"kind=pr item=" + p.Key() + " reason=comments_paged",
		"kind=issue item=" + iss.Key() + " reason=item_error",
	} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("fallback log lacks %q:\n%s", want, logged.String())
		}
	}
}

// --- GraphQL search ---

type searchStub struct {
	mu        sync.Mutex
	gqlBody   string
	gqlCalls  int
	restCalls int
}

func (s *searchStub) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/graphql" {
		s.gqlCalls++
		_, _ = w.Write([]byte(s.gqlBody))
		return
	}
	s.restCalls++
	_, _ = w.Write([]byte(searchIssuesResponse(false, 5)))
}

func newSearchStubClient(t *testing.T, s *searchStub) *Client {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(ts.Close)
	c := newTestSearchClient(t, ts)
	c.http = ts.Client()
	c.graphqlURL = ts.URL + "/graphql"
	c.SetGraphQLPolicy(GraphQLPolicy{Search: true})
	return c
}

func gqlSearchBody(total int, numbers ...int) string {
	var nodes []string
	for _, n := range numbers {
		nodes = append(nodes, fmt.Sprintf(`{"__typename":"PullRequest","number":%d,"title":"PR %d",
			"url":"https://github.com/o/n/pull/%d","createdAt":"2026-01-01T00:00:00Z",
			"updatedAt":"2026-01-02T00:00:00Z","state":"MERGED","mergedAt":"2026-01-02T00:00:00Z",
			"closedAt":"2026-01-02T00:00:00Z"}`, n, n, n))
	}
	return fmt.Sprintf(`{"data":{"search":{"issueCount":%d,"pageInfo":{"hasNextPage":false},"nodes":[%s]}}}`,
		total, strings.Join(nodes, ","))
}

func TestGraphQLSearchMapsLikeREST(t *testing.T) {
	s := &searchStub{gqlBody: gqlSearchBody(1, 4)}
	prs, err := newSearchStubClient(t, s).searchPRs(ctx(), "is:pr author:x", model.RoleSubmitter)
	if err != nil {
		t.Fatal(err)
	}
	if s.restCalls != 0 || len(prs) != 1 {
		t.Fatalf("rest=%d prs=%d", s.restCalls, len(prs))
	}
	p := prs[0]
	if p.Repo != "o/n" || p.Number != 4 || p.GitHubState != model.GitHubStateMerged || p.MergedAt == nil ||
		p.SearchUpdated.IsZero() {
		t.Errorf("mapped PR: %+v", p)
	}
}

// TDD 1.26: a GraphQL search short of its reported total aborts after retries.
func TestGraphQLSearchShortOfTotalAborts(t *testing.T) {
	s := &searchStub{gqlBody: gqlSearchBody(3, 4)}
	c := newSearchStubClient(t, s)
	c.searchRetry = IncompleteSearchPolicy{Retries: 1}
	c.sleep = noSleep
	_, err := c.searchPRs(ctx(), "is:pr author:x", model.RoleSubmitter)
	if !errors.Is(err, errIncompleteSearch) {
		t.Fatalf("want incomplete-search abort, got %v", err)
	}
	if s.gqlCalls != 2 || s.restCalls != 0 {
		t.Errorf("gql=%d rest=%d, want 2 GraphQL attempts and no REST fallback", s.gqlCalls, s.restCalls)
	}
}

// TDD 1.27: a GraphQL search that errors is answered by the REST search.
func TestGraphQLSearchErrorFallsBackToREST(t *testing.T) {
	s := &searchStub{gqlBody: `{"data":null,"errors":[{"message":"boom"}]}`}
	prs, err := newSearchStubClient(t, s).searchPRs(ctx(), "is:pr author:x", model.RoleSubmitter)
	if err != nil {
		t.Fatal(err)
	}
	if s.restCalls != 1 || len(prs) != 1 || prs[0].Number != 5 {
		t.Errorf("rest=%d prs=%+v", s.restCalls, prs)
	}
}

func ctx() context.Context { return context.Background() }

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func noSleep(context.Context, time.Duration) error { return nil }

func hasAuthor(events []model.Event, login string) bool {
	for _, e := range events {
		if e.Author == login {
			return true
		}
	}
	return false
}

// An issue's timeline admits only issue events; asking for a PR-only event
// makes GitHub reject the whole query (TDD 1.25).
func TestIssueBatchAsksOnlyForIssueEvents(t *testing.T) {
	for _, prOnly := range []string{"MergedEvent", "ReadyForReviewEvent", "ConvertToDraftEvent", "ReviewRequestedEvent",
		"MERGED_EVENT", "REVIEW_REQUESTED_EVENT"} {
		if strings.Contains(issueFragment, prOnly) {
			t.Errorf("issue batch asks for PR-only %s", prOnly)
		}
	}
	if got := itemTypeFilter([]string{"ClosedEvent", "ReadyForReviewEvent"}); got != "CLOSED_EVENT,READY_FOR_REVIEW_EVENT" {
		t.Errorf("itemTypeFilter = %q", got)
	}
}

// An error that names no item fails the whole batch rather than silently
// sending every item to REST.
func TestBatchErrorNamingNoItemFailsTheBatch(t *testing.T) {
	env := graphQLEnvelope{Data: []byte(`null`), Errors: []graphQLError{
		{Message: "Fragment on X can't be spread", Path: []any{"fragment issue", "timelineItems"}}}}
	if _, _, err := batchAliases(env, 3); err == nil {
		t.Error("a query-level error was taken as an item error")
	}
	env = graphQLEnvelope{Data: []byte(`{"i0":{},"i1":null}`), Errors: []graphQLError{
		{Message: "not found", Type: "NOT_FOUND", Path: []any{"i1", "issue"}}}}
	got, failed, err := batchAliases(env, 2)
	if err != nil || len(got) != 1 || failed["i1"] != fallbackItemNotFound {
		t.Errorf("item error: got %v, failed %v, %v", got, failed, err)
	}
}

// TestBatchReadsReRequestedReviewers checks the batch path names the pending
// reviewers as REST does: users and bots by REST login, teams left out, since
// a re-requested reviewer decides whose move a PR is (TDD 4.9b).
func TestBatchReadsReRequestedReviewers(t *testing.T) {
	var wrap struct {
		PullRequest prNode `json:"pullRequest"`
	}
	if err := json.Unmarshal([]byte(gqlPR7(false)), &wrap); err != nil {
		t.Fatal(err)
	}
	wrap.PullRequest.ReviewRequests.Nodes = append(wrap.PullRequest.ReviewRequests.Nodes,
		struct {
			RequestedReviewer *graphQLActor `json:"requestedReviewer"`
		}{&graphQLActor{Typename: "Bot", Login: "copilot"}},
		struct {
			RequestedReviewer *graphQLActor `json:"requestedReviewer"`
		}{&graphQLActor{Typename: "Team"}})
	parts, why := wrap.PullRequest.parts()
	if why != readWhole {
		t.Fatal("fixture not read whole")
	}
	if want := []string{"carol", "copilot[bot]"}; !reflect.DeepEqual(parts.facts.RequestedReviewers, want) {
		t.Errorf("requested reviewers = %v, want %v", parts.facts.RequestedReviewers, want)
	}
}

// TestPRQueryAsksRequiredPerItem proves each PR alias gets a fragment bound to
// its own number variable, since a check's required-ness is per pull request.
func TestPRQueryAsksRequiredPerItem(t *testing.T) {
	q, _, err := batchQuery("pullRequest", "pr", prFragment, []string{"o/a", "o/b"}, []int{1, 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"...pr0", "...pr1", "fragment pr0 on", "fragment pr1 on",
		"isRequired(pullRequestNumber:$n0)", "isRequired(pullRequestNumber:$n1)",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query lacks %q", want)
		}
	}
}

package github

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// graphQLEndpoint is GitHub's GraphQL v4 endpoint. Review-thread resolution
// state (isResolved) is not exposed by the REST v3 API, so it is the only way
// to distinguish "approved and done" from "approved with comments still open".
const graphQLEndpoint = "https://api.github.com/graphql"

// reviewThreadsQuery fetches the review decision and review threads for one PR.
// It is a read-only query; the client issues no mutations (POLICY).
const reviewThreadsQuery = `query($owner:String!,$name:String!,$number:Int!,$cursor:String){
  repository(owner:$owner,name:$name){
    pullRequest(number:$number){
      reviewDecision
      reviewThreads(first:100,after:$cursor){
        pageInfo{ hasNextPage endCursor }
        nodes{
          id
          isResolved
          isOutdated
          comments(first:1){ nodes{ author{ login } createdAt } }
          latest: comments(last:1){ nodes{ author{ login } } }
        }
      }
    }
  }
}`

// reviewThread is one review thread reduced to the facts we judge on.
type reviewThread struct {
	ID       string
	Resolved bool
	Outdated bool
	Author   string
	Created  time.Time
	// LastAuthor is who wrote the thread's most recent comment: the last
	// speaker, which says whose move the thread is (TDD 4.9c).
	LastAuthor string
}

// reviewThreadsResult is the outcome of a review-thread query for one PR.
type reviewThreadsResult struct {
	Decision string
	Threads  []reviewThread
}

// reviewThreadNode is one review thread as GraphQL returns it.
type reviewThreadNode struct {
	ID         string `json:"id"`
	IsResolved bool   `json:"isResolved"`
	IsOutdated bool   `json:"isOutdated"`
	Comments   struct {
		Nodes []struct {
			Author struct {
				Login string `json:"login"`
			} `json:"author"`
			CreatedAt time.Time `json:"createdAt"`
		} `json:"nodes"`
	} `json:"comments"`
	Latest struct {
		Nodes []struct {
			Author struct {
				Login string `json:"login"`
			} `json:"author"`
		} `json:"nodes"`
	} `json:"latest"`
}

// reviewThreadConn is a page of review threads.
type reviewThreadConn struct {
	PageInfo pageInfo           `json:"pageInfo"`
	Nodes    []reviewThreadNode `json:"nodes"`
}

// pageInfo is a GraphQL connection's paging state.
type pageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

// reviewThreadsData mirrors the reviewThreadsQuery response data.
type reviewThreadsData struct {
	Repository struct {
		PullRequest struct {
			ReviewDecision string           `json:"reviewDecision"`
			ReviewThreads  reviewThreadConn `json:"reviewThreads"`
		} `json:"pullRequest"`
	} `json:"repository"`
}

// threadsFromNodes reduces thread nodes to the facts the trail judges on.
func threadsFromNodes(nodes []reviewThreadNode) []reviewThread {
	out := make([]reviewThread, 0, len(nodes))
	for _, n := range nodes {
		t := reviewThread{ID: n.ID, Resolved: n.IsResolved, Outdated: n.IsOutdated}
		if len(n.Comments.Nodes) > 0 {
			t.Author = n.Comments.Nodes[0].Author.Login
			t.Created = n.Comments.Nodes[0].CreatedAt
		}
		if len(n.Latest.Nodes) > 0 {
			t.LastAuthor = n.Latest.Nodes[0].Author.Login
		}
		out = append(out, t)
	}
	return out
}

// collectReviewThreads fetches the review decision and every review thread for
// a PR, paginating until exhausted.
func (c *Client) collectReviewThreads(ctx context.Context, owner, name string, number int) (reviewThreadsResult, error) {
	var out reviewThreadsResult
	cursor := ""
	ctx = withRequestKind(ctx, requestKindGraphQL)
	for {
		vars := map[string]any{"owner": owner, "name": name, "number": number}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		var data reviewThreadsData
		if err := c.queryGraphQL(ctx, reviewThreadsQuery, vars, &data); err != nil {
			return out, fmt.Errorf("review-threads query: %w", err)
		}
		pr := data.Repository.PullRequest
		out.Decision = pr.ReviewDecision
		out.Threads = append(out.Threads, threadsFromNodes(pr.ReviewThreads.Nodes)...)
		if !pr.ReviewThreads.PageInfo.HasNextPage {
			return out, nil
		}
		cursor = pr.ReviewThreads.PageInfo.EndCursor
	}
}

// answered reports whether the PR author wrote the thread's latest comment:
// they have replied and the reviewer has not come back, so the ball is with
// the reviewer though the thread stays unresolved (TDD 4.9c).
func (t reviewThread) answered(prAuthor string) bool {
	return prAuthor != "" && strings.EqualFold(t.LastAuthor, prAuthor)
}

// countUnresolved returns the number of threads that are genuinely outstanding
// for the PR author: unresolved, not outdated, and not already answered by the
// author. An outdated thread points at a line the author has already
// rewritten, so it no longer represents pending work.
func countUnresolved(threads []reviewThread, prAuthor string) int {
	n := 0
	for _, t := range threads {
		if !t.Resolved && !t.Outdated && !t.answered(prAuthor) {
			n++
		}
	}
	return n
}

// countAnswered returns the unresolved, non-outdated threads whose latest
// comment is the author's.
func countAnswered(threads []reviewThread, prAuthor string) int {
	n := 0
	for _, t := range threads {
		if !t.Resolved && !t.Outdated && t.answered(prAuthor) {
			n++
		}
	}
	return n
}

// unresolvedIDs returns the node IDs of the genuinely outstanding threads (same
// predicate as countUnresolved), sorted so the result is order-independent.
func unresolvedIDs(threads []reviewThread) []string {
	var ids []string
	for _, t := range threads {
		if !t.Resolved && !t.Outdated {
			ids = append(ids, t.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// summarizeReviewThreads reduces threads to one event describing the
// outstanding review comments, naming who raised them so the model can weigh
// them. The timestamp is the newest unresolved thread so it sorts late in the
// trail as a current signal. Returns nil when nothing is outstanding.
func summarizeReviewThreads(threads []reviewThread, prAuthor string) *model.Event {
	unresolved := countUnresolved(threads, prAuthor)
	answered := countAnswered(threads, prAuthor)
	if unresolved == 0 && answered == 0 {
		return nil
	}
	authors := map[string]int{}
	var latest time.Time
	for _, t := range threads {
		if t.Resolved || t.Outdated || t.answered(prAuthor) {
			continue
		}
		if t.Author != "" {
			authors[t.Author]++
		}
		if t.Created.After(latest) {
			latest = t.Created
		}
	}
	if latest.IsZero() {
		latest = time.Now()
	}
	var text string
	if unresolved > 0 {
		noun := "threads"
		if unresolved == 1 {
			noun = "thread"
		}
		text = fmt.Sprintf("%d unresolved review %s outstanding", unresolved, noun)
		if by := formatAuthors(authors); by != "" {
			text += " from " + by
		}
		text += " — the author has not yet resolved this feedback"
	}
	if answered > 0 {
		if text != "" {
			text += "; "
		}
		text += fmt.Sprintf("%d further unresolved review thread(s) the author has replied to, awaiting the reviewer's re-review", answered)
	}
	return &model.Event{
		Timestamp: latest,
		Author:    "github-review",
		RoleHint:  "reviewer",
		Kind:      model.EventReviewThreads,
		Text:      text,
	}
}

// formatAuthors renders thread authors deterministically (sorted) with counts.
func formatAuthors(authors map[string]int) string {
	if len(authors) == 0 {
		return ""
	}
	names := make([]string, 0, len(authors))
	for n := range authors {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		if authors[n] > 1 {
			parts = append(parts, fmt.Sprintf("%s (%d)", n, authors[n]))
		} else {
			parts = append(parts, n)
		}
	}
	return strings.Join(parts, ", ")
}

// summarizeReviewDecision turns GitHub's overall review decision into a trail
// event. This is an upstream verdict, so it contradicts a model guess such as
// "conditionally approved" when GitHub still says review is required. Returns
// nil when GitHub reports no decision.
// reRequested says the author has since asked every reviewer who requested
// changes to review again, so the verdict awaits their re-review.
func summarizeReviewDecision(decision string, at time.Time, reRequested bool) *model.Event {
	var text string
	switch decision {
	case "APPROVED":
		text = "GitHub review decision: approved"
	case "CHANGES_REQUESTED":
		text = "GitHub review decision: changes requested"
		if reRequested {
			text += ", but the author has since re-requested review from those reviewers, so the PR awaits their re-review"
		}
	case "REVIEW_REQUIRED":
		text = "GitHub review decision: review still required (not yet approved)"
	default:
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	return &model.Event{
		Timestamp: at,
		Author:    "github-review",
		RoleHint:  "reviewer",
		Kind:      model.EventReviewDecision,
		Text:      text,
	}
}

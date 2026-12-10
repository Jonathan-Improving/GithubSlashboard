package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	gh "github.com/google/go-github/v66/github"
)

// searchResultCap is the most results GitHub's search returns for one query,
// whichever API asks. A reported total above it can never be collected whole.
const searchResultCap = 1000

// searchPageSize is the largest page either search API serves.
const searchPageSize = 100

// errIncompleteSearch marks a search whose results were known to be partial.
// It aborts acquisition rather than falling back (ANTI-PATTERNS #11, TDD 1.26).
var errIncompleteSearch = errors.New("incomplete search results")

// issueLabelLimit is the most labels read per issue from a GraphQL search; it
// is the GraphQL connection's page size, well above any label set an issue
// carries in practice.
const issueLabelLimit = 25

// searchQuery is one page of a GraphQL search. Pull requests and issues map
// onto the fields the REST search returns, so both read paths share one
// mapping into the model.
var searchQuery = `query($q:String!,$first:Int!,$cursor:String){
  search(query:$q,type:ISSUE,first:$first,after:$cursor){
    issueCount
    pageInfo{ hasNextPage endCursor }
    nodes{
      __typename
      ... on PullRequest{ number title url createdAt updatedAt state mergedAt closedAt }
      ... on Issue{ number title url createdAt updatedAt state stateReason closedAt comments{ totalCount } labels(first:` + fmt.Sprint(issueLabelLimit) + `){ nodes{ name color } } }
    }
  }
}`

type searchNode struct {
	Typename    string     `json:"__typename"`
	Number      int        `json:"number"`
	Title       string     `json:"title"`
	URL         string     `json:"url"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	State       string     `json:"state"`
	StateReason string     `json:"stateReason"`
	MergedAt    *time.Time `json:"mergedAt"`
	ClosedAt    *time.Time `json:"closedAt"`
	Comments    struct {
		TotalCount int `json:"totalCount"`
	} `json:"comments"`
	Labels struct {
		Nodes []struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		} `json:"nodes"`
	} `json:"labels"`
}

type searchData struct {
	Search struct {
		IssueCount int          `json:"issueCount"`
		PageInfo   pageInfo     `json:"pageInfo"`
		Nodes      []searchNode `json:"nodes"`
	} `json:"search"`
}

// searchAll returns every search result for query in REST's shape. With the
// GraphQL search on, a GraphQL error falls back to the REST search for this
// query (TDD 1.27); a GraphQL search known to be partial does not, it aborts
// (TDD 1.26).
func (c *Client) searchAll(ctx context.Context, query string) ([]*gh.Issue, error) {
	if c.gql.Search {
		issues, err := c.searchGraphQL(ctx, query)
		if err == nil {
			return issues, nil
		}
		if errors.Is(err, errIncompleteSearch) || ctx.Err() != nil {
			return nil, err
		}
		slog.Warn("graphql search failed, falling back to REST search", "err", err)
	}
	return c.searchREST(ctx, query)
}

// searchREST pages through a REST issue search.
func (c *Client) searchREST(ctx context.Context, query string) ([]*gh.Issue, error) {
	opts := &gh.SearchOptions{ListOptions: gh.ListOptions{PerPage: searchPageSize}}
	var out []*gh.Issue
	for {
		res, resp, err := c.searchPage(ctx, query, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, res.Issues...)
		if resp.NextPage == 0 {
			return out, nil
		}
		opts.Page = resp.NextPage
	}
}

// searchGraphQL runs query as a paged GraphQL search. GraphQL reports no
// incomplete_results flag, so a collection that falls short of the reported
// total is treated as incomplete: the whole search is asked again up to the
// configured retries, then abandoned with errIncompleteSearch (TDD 1.2a, TDD 1.26).
func (c *Client) searchGraphQL(ctx context.Context, query string) ([]*gh.Issue, error) {
	ctx = withRequestKind(ctx, requestKindGraphQLSearch)
	sleep := c.sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	for attempt := 0; ; attempt++ {
		nodes, total, err := c.searchGraphQLOnce(ctx, query)
		if err != nil {
			return nil, err
		}
		if len(nodes) >= min(total, searchResultCap) {
			out := make([]*gh.Issue, 0, len(nodes))
			for _, n := range nodes {
				// A result the token cannot see comes back null: it counts
				// toward the total but carries nothing to track.
				if n.Typename != "" {
					out = append(out, n.asIssue())
				}
			}
			return out, nil
		}
		if attempt >= c.searchRetry.Retries {
			return nil, fmt.Errorf("search %q collected %d of %d results — aborting rather than persisting a partial match set: %w",
				query, len(nodes), total, errIncompleteSearch)
		}
		slog.Warn("github search incomplete, retrying",
			"attempt", attempt+1, "of", c.searchRetry.Retries, "pause", c.searchRetry.Pause.String())
		if err := sleep(ctx, c.searchRetry.Pause); err != nil {
			return nil, fmt.Errorf("waiting to retry incomplete search: %w", err)
		}
	}
}

func (c *Client) searchGraphQLOnce(ctx context.Context, query string) ([]searchNode, int, error) {
	var nodes []searchNode
	total := 0
	cursor := ""
	for {
		vars := map[string]any{"q": query, "first": searchPageSize}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		var data searchData
		if err := c.queryGraphQL(ctx, searchQuery, vars, &data); err != nil {
			return nil, 0, fmt.Errorf("graphql search %q: %w", query, err)
		}
		nodes = append(nodes, data.Search.Nodes...)
		total = data.Search.IssueCount
		if !data.Search.PageInfo.HasNextPage {
			return nodes, total, nil
		}
		cursor = data.Search.PageInfo.EndCursor
	}
}

// asIssue renders a GraphQL search node in the REST search's shape, so the
// existing mapping into the model serves both paths.
func (n searchNode) asIssue() *gh.Issue {
	issue := &gh.Issue{
		Number:    gh.Int(n.Number),
		Title:     gh.String(n.Title),
		HTMLURL:   gh.String(n.URL),
		CreatedAt: &gh.Timestamp{Time: n.CreatedAt},
		UpdatedAt: &gh.Timestamp{Time: n.UpdatedAt},
		Comments:  gh.Int(n.Comments.TotalCount),
	}
	// GraphQL reports MERGED as a state of its own; REST reports it closed.
	state := strings.ToLower(n.State)
	if state == "merged" {
		state = "closed"
	}
	issue.State = gh.String(state)
	if n.StateReason != "" {
		issue.StateReason = gh.String(strings.ToLower(n.StateReason))
	}
	if n.ClosedAt != nil {
		issue.ClosedAt = &gh.Timestamp{Time: *n.ClosedAt}
	}
	for _, l := range n.Labels.Nodes {
		issue.Labels = append(issue.Labels, &gh.Label{Name: gh.String(l.Name), Color: gh.String(l.Color)})
	}
	if n.Typename == "PullRequest" {
		issue.PullRequestLinks = &gh.PullRequestLinks{}
		if n.MergedAt != nil {
			issue.PullRequestLinks.MergedAt = &gh.Timestamp{Time: *n.MergedAt}
		}
	}
	return issue
}

package github

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	gh "github.com/google/go-github/v66/github"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// connPage is the size of each connection a batched read asks for. An item
// with more than one page of any connection is read through REST instead
// (TDD 1.25), so the batch never pages.
const connPage = 100

// checkSuitePage bounds the check suites read on a PR's head commit; one more
// than this falls back to REST like any other overflowing connection.
const checkSuitePage = 20

const actorFields = `{ __typename login }`

// fallbackReason says why one item was read through REST instead of from its
// batch (TDD 1.25). It is logged per item, so a fallback's cause is visible
// without re-running; the empty value means the batch read the item whole.
type fallbackReason string

const (
	readWhole                  fallbackReason = ""
	fallbackBatchFailed        fallbackReason = "batch_failed"
	fallbackAliasMissing       fallbackReason = "alias_missing"
	fallbackUndecodable        fallbackReason = "undecodable"
	fallbackNullNode           fallbackReason = "null_node"
	fallbackItemNotFound       fallbackReason = "item_not_found"
	fallbackItemForbidden      fallbackReason = "item_forbidden"
	fallbackItemError          fallbackReason = "item_error"
	fallbackCommentsPaged      fallbackReason = "comments_paged"
	fallbackReviewsPaged       fallbackReason = "reviews_paged"
	fallbackTimelinePaged      fallbackReason = "timeline_paged"
	fallbackThreadsPaged       fallbackReason = "review_threads_paged"
	fallbackReviewRequestsPage fallbackReason = "review_requests_paged"
	fallbackHeadNotLastCommit  fallbackReason = "head_not_last_commit"
	fallbackCheckSuitesPaged   fallbackReason = "check_suites_paged"
	fallbackCheckRunsPaged     fallbackReason = "check_runs_paged"
	fallbackNoCommits          fallbackReason = "no_commits"
)

// pagedConn pairs whether a connection has a further page with the reason
// that page forces.
type pagedConn struct {
	next   bool
	reason fallbackReason
}

// GitHub's GraphQL error types that name why one item could not be read.
const (
	graphQLErrorNotFound  = "NOT_FOUND"
	graphQLErrorForbidden = "FORBIDDEN"
)

// firstPaged returns the reason for the first connection in order that has a
// further page, or readWhole when none does.
func firstPaged(conns ...pagedConn) fallbackReason {
	for _, c := range conns {
		if c.next {
			return c.reason
		}
	}
	return readWhole
}

// itemReason is why the item at index i of a batch fell back: the whole
// batch failed, or the batch said why it could not read that item.
func itemReason(why map[int]fallbackReason, i int, batchErr error) fallbackReason {
	if batchErr != nil {
		return fallbackBatchFailed
	}
	if r, ok := why[i]; ok {
		return r
	}
	return fallbackAliasMissing
}

// logFallback records one item read through REST and why. Keys and enums
// only, never trail content.
func logFallback(log *slog.Logger, kind, key string, why fallbackReason) {
	log.Info("item read through REST instead of the batch", "kind", kind, "item", key, "reason", string(why))
}

// prTimelineTypes and issueTimelineTypes are the timeline events the trail
// keeps (timelineEvent), so a batch reads nothing it would discard.
var (
	prTimelineTypes = []string{"ClosedEvent", "MergedEvent", "ReopenedEvent", "ReadyForReviewEvent",
		"ConvertToDraftEvent", "ReviewRequestedEvent", "LabeledEvent", "UnlabeledEvent"}
	issueTimelineTypes = []string{"ClosedEvent", "ReopenedEvent", "LabeledEvent", "UnlabeledEvent"}
)

// itemTypeFilter renders type names as the timelineItems itemTypes filter
// (ClosedEvent -> CLOSED_EVENT).
func itemTypeFilter(types []string) string {
	out := make([]string, len(types))
	for i, t := range types {
		var b strings.Builder
		for j, r := range t {
			if j > 0 && r >= 'A' && r <= 'Z' {
				b.WriteByte('_')
			}
			b.WriteRune(r)
		}
		out[i] = strings.ToUpper(b.String())
	}
	return strings.Join(out, ",")
}

// timelineSelection selects the given item types; each must belong to the
// connection's own union, or GitHub rejects the whole query.
func timelineSelection(types ...string) string {
	var b strings.Builder
	b.WriteString("nodes{ __typename")
	for _, t := range types {
		fmt.Fprintf(&b, "\n      ... on %s{ createdAt actor%s", t, actorFields)
		if t == "LabeledEvent" || t == "UnlabeledEvent" {
			b.WriteString(" label{ name }")
		}
		b.WriteString(" }")
	}
	b.WriteString(" }")
	return b.String()
}

var commentSelection = fmt.Sprintf(`comments(first:%d){ totalCount pageInfo{ hasNextPage endCursor } nodes{ author%s createdAt body } }`,
	connPage, actorFields)

// prFragment reads everything the REST path reads for one PR (TDD 1.24).
//
// A check run's required-ness is asked of one pull request by number, so the
// fragment carries numberMarker and fragmentNameMarker, which batchQuery
// instantiates once per alias (TDD 4.10).
var prFragment = fmt.Sprintf(`fragment `+fragmentNameMarker+` on PullRequest {
  title url createdAt updatedAt state merged mergedAt closedAt
  author%[2]s
  mergeable mergeStateStatus
  reviewRequests(first:%[1]d){ totalCount pageInfo{ hasNextPage endCursor }
    nodes{ requestedReviewer{ __typename ... on User{ login } ... on Bot{ login } ... on Mannequin{ login } } } }
  headRefOid
  %[3]s
  reviews(first:%[1]d){ pageInfo{ hasNextPage endCursor } nodes{ author%[2]s state body submittedAt } }
  timelineItems(first:%[1]d, itemTypes:[%[4]s]){ pageInfo{ hasNextPage endCursor } %[5]s }
  reviewDecision
  reviewThreads(first:%[1]d){ pageInfo{ hasNextPage endCursor }
    nodes{ id isResolved isOutdated comments(first:1){ nodes{ author{ login } createdAt } } latest: comments(last:1){ nodes{ author{ login } } } } }
  commits(last:1){ nodes{ commit{ oid committedDate
    checkSuites(first:%[6]d){ pageInfo{ hasNextPage }
      nodes{ checkRuns(first:%[1]d, filterBy:{checkType:LATEST}){ pageInfo{ hasNextPage }
        nodes{ name status conclusion completedAt isRequired(pullRequestNumber:`+numberMarker+`) } } } } } } }
}`, connPage, actorFields, commentSelection, itemTypeFilter(prTimelineTypes), timelineSelection(prTimelineTypes...), checkSuitePage)

// issueFragment reads everything the REST path reads for one issue (TDD 1.24).
var issueFragment = fmt.Sprintf(`fragment issue on Issue {
  author%[1]s state stateReason closedAt
  %[2]s
  timelineItems(first:%[3]d, itemTypes:[%[4]s]){ pageInfo{ hasNextPage endCursor } %[5]s }
}`, actorFields, commentSelection, connPage, itemTypeFilter(issueTimelineTypes), timelineSelection(issueTimelineTypes...))

const (
	// numberMarker stands for the item's number variable inside a fragment
	// that needs it; fragmentNameMarker for the fragment's own name.
	numberMarker       = "@NUMBER@"
	fragmentNameMarker = "@FRAGMENT@"
)

// batchQuery builds one aliased query reading each (repo, number) through
// field (pullRequest or issue) with fragment. Alias i<n> is item n.
func batchQuery(field, fragmentName, fragment string, repos []string, numbers []int) (string, map[string]any, error) {
	var decl, body, frags []string
	vars := map[string]any{}
	perItem := strings.Contains(fragment, numberMarker)
	for i := range repos {
		spread := fragmentName
		if perItem {
			// The fragment varies by item number, so each alias gets its own.
			spread = fmt.Sprintf("%s%d", fragmentName, i)
			frags = append(frags, strings.NewReplacer(
				fragmentNameMarker, spread, numberMarker, fmt.Sprintf("$n%d", i)).Replace(fragment))
		}
		owner, name, err := splitRepo(repos[i])
		if err != nil {
			return "", nil, err
		}
		decl = append(decl, fmt.Sprintf("$o%[1]d:String!,$r%[1]d:String!,$n%[1]d:Int!", i))
		body = append(body, fmt.Sprintf("i%[1]d: repository(owner:$o%[1]d,name:$r%[1]d){ %[2]s(number:$n%[1]d){ ...%[3]s } }",
			i, field, spread))
		vars[fmt.Sprintf("o%d", i)] = owner
		vars[fmt.Sprintf("r%d", i)] = name
		vars[fmt.Sprintf("n%d", i)] = numbers[i]
	}
	if !perItem {
		frags = []string{fragment}
	}
	q := fmt.Sprintf("query(%s){\n%s\n}\n%s", strings.Join(decl, ","), strings.Join(body, "\n"), strings.Join(frags, "\n"))
	return q, vars, nil
}

// batchAliases decodes a batch envelope into each alias's raw value, leaving
// out every item alias a GraphQL error names, so that item is read through
// REST; failed maps each such alias to why. An error that names no item (a
// query that failed validation, or one with no path) may affect every item, so
// it fails the whole batch, loudly.
func batchAliases(env graphQLEnvelope, items int) (data map[string]json.RawMessage, failed map[string]fallbackReason, err error) {
	data, failed = map[string]json.RawMessage{}, map[string]fallbackReason{}
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return nil, nil, fmt.Errorf("decode batch data: %w", err)
		}
	}
	for _, e := range env.Errors {
		alias := ""
		if len(e.Path) > 0 {
			alias, _ = e.Path[0].(string)
		}
		if !isItemAlias(alias, items) {
			return nil, nil, fmt.Errorf("batch query: %s", e.Message)
		}
		delete(data, alias)
		failed[alias] = itemErrorReason(e.Type)
	}
	return data, failed, nil
}

// itemErrorReason names an item-level GraphQL error by GitHub's error type,
// the one part of the error that is a fixed vocabulary.
func itemErrorReason(errType string) fallbackReason {
	switch errType {
	case graphQLErrorNotFound:
		return fallbackItemNotFound
	case graphQLErrorForbidden:
		return fallbackItemForbidden
	}
	return fallbackItemError
}

// isItemAlias reports whether alias names one of a batch's items (i0 to
// i<items-1>).
func isItemAlias(alias string, items int) bool {
	for i := 0; i < items; i++ {
		if alias == fmt.Sprintf("i%d", i) {
			return true
		}
	}
	return false
}

// --- shared node shapes ---

type commentConn struct {
	TotalCount int      `json:"totalCount"`
	PageInfo   pageInfo `json:"pageInfo"`
	Nodes      []struct {
		Author    *graphQLActor `json:"author"`
		CreatedAt time.Time     `json:"createdAt"`
		Body      string        `json:"body"`
	} `json:"nodes"`
}

func (c commentConn) asREST() []*gh.IssueComment {
	out := make([]*gh.IssueComment, 0, len(c.Nodes))
	for _, n := range c.Nodes {
		out = append(out, &gh.IssueComment{
			User:      &gh.User{Login: gh.String(n.Author.restLogin())},
			Body:      gh.String(n.Body),
			CreatedAt: &gh.Timestamp{Time: n.CreatedAt},
		})
	}
	return out
}

type timelineConn struct {
	PageInfo pageInfo `json:"pageInfo"`
	Nodes    []struct {
		Typename  string        `json:"__typename"`
		CreatedAt time.Time     `json:"createdAt"`
		Actor     *graphQLActor `json:"actor"`
		Label     *struct {
			Name string `json:"name"`
		} `json:"label"`
	} `json:"nodes"`
}

// timelineEventNames maps a GraphQL timeline item type to the REST event name
// timelineEvent keys on.
var timelineEventNames = map[string]string{
	"ClosedEvent":          "closed",
	"MergedEvent":          "merged",
	"ReopenedEvent":        "reopened",
	"ReadyForReviewEvent":  "ready_for_review",
	"ConvertToDraftEvent":  "convert_to_draft",
	"ReviewRequestedEvent": "review_requested",
	"LabeledEvent":         "labeled",
	"UnlabeledEvent":       "unlabeled",
}

func (c timelineConn) asREST() []*gh.Timeline {
	out := make([]*gh.Timeline, 0, len(c.Nodes))
	for _, n := range c.Nodes {
		ev := &gh.Timeline{
			Event:     gh.String(timelineEventNames[n.Typename]),
			CreatedAt: &gh.Timestamp{Time: n.CreatedAt},
			Actor:     &gh.User{Login: gh.String(n.Actor.restLogin())},
		}
		if n.Label != nil {
			ev.Label = &gh.Label{Name: gh.String(n.Label.Name)}
		}
		out = append(out, ev)
	}
	return out
}

// --- pull requests ---

type prNode struct {
	Title            string        `json:"title"`
	URL              string        `json:"url"`
	CreatedAt        time.Time     `json:"createdAt"`
	UpdatedAt        time.Time     `json:"updatedAt"`
	State            string        `json:"state"`
	Merged           bool          `json:"merged"`
	MergedAt         *time.Time    `json:"mergedAt"`
	ClosedAt         *time.Time    `json:"closedAt"`
	Author           *graphQLActor `json:"author"`
	Mergeable        string        `json:"mergeable"`
	MergeStateStatus string        `json:"mergeStateStatus"`
	ReviewRequests   struct {
		TotalCount int      `json:"totalCount"`
		PageInfo   pageInfo `json:"pageInfo"`
		Nodes      []struct {
			RequestedReviewer *graphQLActor `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	HeadRefOid string      `json:"headRefOid"`
	Comments   commentConn `json:"comments"`
	Reviews    struct {
		PageInfo pageInfo `json:"pageInfo"`
		Nodes    []struct {
			Author      *graphQLActor `json:"author"`
			State       string        `json:"state"`
			Body        string        `json:"body"`
			SubmittedAt *time.Time    `json:"submittedAt"`
		} `json:"nodes"`
	} `json:"reviews"`
	TimelineItems  timelineConn     `json:"timelineItems"`
	ReviewDecision string           `json:"reviewDecision"`
	ReviewThreads  reviewThreadConn `json:"reviewThreads"`
	Commits        struct {
		Nodes []struct {
			Commit struct {
				Oid           string    `json:"oid"`
				CommittedDate time.Time `json:"committedDate"`
				CheckSuites   struct {
					PageInfo pageInfo `json:"pageInfo"`
					Nodes    []struct {
						CheckRuns struct {
							PageInfo pageInfo `json:"pageInfo"`
							Nodes    []struct {
								Name        string     `json:"name"`
								Status      string     `json:"status"`
								Conclusion  string     `json:"conclusion"`
								CompletedAt *time.Time `json:"completedAt"`
								IsRequired  bool       `json:"isRequired"`
							} `json:"nodes"`
						} `json:"checkRuns"`
					} `json:"nodes"`
				} `json:"checkSuites"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

// parts renders the node as the REST path's parts. The reason is not
// readWhole when the node does not hold the whole of anything the trail
// reads, so the item must be read through REST (TDD 1.25).
func (n prNode) parts() (prParts, fallbackReason) {
	if why := firstPaged(
		pagedConn{n.Comments.PageInfo.HasNextPage, fallbackCommentsPaged},
		pagedConn{n.Reviews.PageInfo.HasNextPage, fallbackReviewsPaged},
		pagedConn{n.TimelineItems.PageInfo.HasNextPage, fallbackTimelinePaged},
		pagedConn{n.ReviewThreads.PageInfo.HasNextPage, fallbackThreadsPaged},
		pagedConn{n.ReviewRequests.PageInfo.HasNextPage, fallbackReviewRequestsPage},
	); why != readWhole {
		return prParts{}, why
	}
	f := pullFacts{
		Title:            n.Title,
		URL:              n.URL,
		Author:           n.Author.restLogin(),
		Created:          n.CreatedAt,
		Updated:          n.UpdatedAt,
		Merged:           n.Merged,
		Closed:           n.State != "OPEN",
		MergedAt:         n.MergedAt,
		ClosedAt:         n.ClosedAt,
		MergeableState:   strings.ToLower(n.MergeStateStatus),
		PendingReviewers: n.ReviewRequests.TotalCount > 0,
		HeadSHA:          n.HeadRefOid,
	}
	for _, r := range n.ReviewRequests.Nodes {
		// A team request has no login; REST lists teams apart from users.
		if r.RequestedReviewer != nil && r.RequestedReviewer.Typename != "Team" && r.RequestedReviewer.Login != "" {
			f.RequestedReviewers = append(f.RequestedReviewers, r.RequestedReviewer.restLogin())
		}
	}
	switch n.Mergeable {
	case "MERGEABLE":
		f.Mergeable = gh.Bool(true)
	case "CONFLICTING":
		f.Mergeable = gh.Bool(false)
	}
	parts := prParts{
		facts:    f,
		comments: n.Comments.asREST(),
		timeline: n.TimelineItems.asREST(),
		threads: reviewThreadsResult{
			Decision: n.ReviewDecision,
			Threads:  threadsFromNodes(n.ReviewThreads.Nodes),
		},
	}
	for _, r := range n.Reviews.Nodes {
		rv := &gh.PullRequestReview{
			User:  &gh.User{Login: gh.String(r.Author.restLogin())},
			State: gh.String(r.State),
			Body:  gh.String(r.Body),
		}
		if r.SubmittedAt != nil {
			rv.SubmittedAt = &gh.Timestamp{Time: *r.SubmittedAt}
		}
		parts.reviews = append(parts.reviews, rv)
	}
	// CI is read on the head commit; a last commit that is not the head, or
	// more check suites or runs than one page, goes to REST.
	if len(n.Commits.Nodes) > 0 {
		commit := n.Commits.Nodes[0].Commit
		if commit.Oid != n.HeadRefOid {
			return prParts{}, fallbackHeadNotLastCommit
		}
		if commit.CheckSuites.PageInfo.HasNextPage {
			return prParts{}, fallbackCheckSuitesPaged
		}
		parts.headCommitted = commit.CommittedDate
		for _, s := range commit.CheckSuites.Nodes {
			if s.CheckRuns.PageInfo.HasNextPage {
				return prParts{}, fallbackCheckRunsPaged
			}
			for _, r := range s.CheckRuns.Nodes {
				run := &gh.CheckRun{
					Name:       gh.String(r.Name),
					Status:     gh.String(strings.ToLower(r.Status)),
					Conclusion: gh.String(strings.ToLower(r.Conclusion)),
				}
				if r.CompletedAt != nil {
					run.CompletedAt = &gh.Timestamp{Time: *r.CompletedAt}
				}
				parts.checkRuns = append(parts.checkRuns, run)
				if r.IsRequired {
					if parts.requiredChecks == nil {
						parts.requiredChecks = map[string]bool{}
					}
					parts.requiredChecks[r.Name] = true
				}
			}
		}
		parts.requiredKnown = true
	} else if n.HeadRefOid != "" {
		return prParts{}, fallbackNoCommits
	}
	return parts, readWhole
}

// readPRs fills in each PR's trail. With batching on, PRs are read in aliased
// GraphQL batches; any PR a batch cannot read whole is read through REST
// (TDD 1.25). A REST failure aborts, as it always has (TDD 1.2).
func (c *Client) readPRs(ctx context.Context, prs []*model.PR, log *slog.Logger) error {
	size := c.gql.BatchSize
	if size <= 0 {
		for _, p := range prs {
			if err := c.attachEventTrail(ctx, p); err != nil {
				return fmt.Errorf("assemble event trail for %s: %w", p.Key(), err)
			}
		}
		return nil
	}
	fellBack := 0
	for start := 0; start < len(prs); start += size {
		batch := prs[start:min(start+size, len(prs))]
		got, why, err := c.batchReadPRs(ctx, batch)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			log.Warn("batched PR read failed, reading its PRs through REST", "prs", len(batch), "err", err)
		}
		for i, p := range batch {
			if parts, ok := got[i]; ok {
				applyPull(p, parts.facts)
				assemblePRTrail(p, parts)
				continue
			}
			fellBack++
			logFallback(log, "pr", p.Key(), itemReason(why, i, err))
			if err := c.attachEventTrail(ctx, p); err != nil {
				return fmt.Errorf("assemble event trail for %s: %w", p.Key(), err)
			}
		}
	}
	if fellBack > 0 {
		log.Info("PRs read through REST instead of the batch", "count", fellBack)
	}
	return nil
}

// batchReadPRs reads one batch, returning the parts of each PR (by index in
// batch) that came back whole, and why each other PR did not.
func (c *Client) batchReadPRs(ctx context.Context, batch []*model.PR) (map[int]prParts, map[int]fallbackReason, error) {
	repos, numbers := make([]string, len(batch)), make([]int, len(batch))
	for i, p := range batch {
		repos[i], numbers[i] = p.Repo, p.Number
	}
	q, vars, err := batchQuery("pullRequest", "pr", prFragment, repos, numbers)
	if err != nil {
		return nil, nil, err
	}
	env, err := c.postGraphQL(withRequestKind(ctx, requestKindGraphQLRead), q, vars)
	if err != nil {
		return nil, nil, err
	}
	aliases, failed, err := batchAliases(env, len(batch))
	if err != nil {
		return nil, nil, err
	}
	out, why := map[int]prParts{}, map[int]fallbackReason{}
	for i := range batch {
		alias := fmt.Sprintf("i%d", i)
		raw, ok := aliases[alias]
		if !ok {
			why[i] = fallbackAliasMissing
			if r, errored := failed[alias]; errored {
				why[i] = r
			}
			continue
		}
		var repo struct {
			PullRequest *prNode `json:"pullRequest"`
		}
		if err := json.Unmarshal(raw, &repo); err != nil {
			why[i] = fallbackUndecodable
			continue
		}
		if repo.PullRequest == nil {
			why[i] = fallbackNullNode
			continue
		}
		if parts, reason := repo.PullRequest.parts(); reason == readWhole {
			out[i] = parts
		} else {
			why[i] = reason
		}
	}
	return out, why, nil
}

// --- issues ---

type issueNode struct {
	Author        *graphQLActor `json:"author"`
	State         string        `json:"state"`
	StateReason   string        `json:"stateReason"`
	ClosedAt      *time.Time    `json:"closedAt"`
	Comments      commentConn   `json:"comments"`
	TimelineItems timelineConn  `json:"timelineItems"`
}

func (n issueNode) parts() (issueParts, fallbackReason) {
	if why := firstPaged(
		pagedConn{n.Comments.PageInfo.HasNextPage, fallbackCommentsPaged},
		pagedConn{n.TimelineItems.PageInfo.HasNextPage, fallbackTimelinePaged},
	); why != readWhole {
		return issueParts{}, why
	}
	return issueParts{
		author:       n.Author.restLogin(),
		closed:       n.State == "CLOSED",
		closedAt:     n.ClosedAt,
		stateReason:  strings.ToLower(n.StateReason),
		commentCount: n.Comments.TotalCount,
		comments:     n.Comments.asREST(),
		timeline:     n.TimelineItems.asREST(),
	}, readWhole
}

// readIssues fills in each issue's trail, batched like readPRs.
func (c *Client) readIssues(ctx context.Context, issues []*model.Issue, log *slog.Logger) error {
	size := c.gql.BatchSize
	if size <= 0 {
		for _, iss := range issues {
			if err := c.attachIssueTrail(ctx, iss); err != nil {
				return fmt.Errorf("assemble event trail for %s: %w", iss.Key(), err)
			}
		}
		return nil
	}
	fellBack := 0
	for start := 0; start < len(issues); start += size {
		batch := issues[start:min(start+size, len(issues))]
		got, why, err := c.batchReadIssues(ctx, batch)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			log.Warn("batched issue read failed, reading its issues through REST", "issues", len(batch), "err", err)
		}
		for i, iss := range batch {
			if parts, ok := got[i]; ok {
				assembleIssueTrail(iss, parts)
				continue
			}
			fellBack++
			logFallback(log, "issue", iss.Key(), itemReason(why, i, err))
			if err := c.attachIssueTrail(ctx, iss); err != nil {
				return fmt.Errorf("assemble event trail for %s: %w", iss.Key(), err)
			}
		}
	}
	if fellBack > 0 {
		log.Info("issues read through REST instead of the batch", "count", fellBack)
	}
	return nil
}

func (c *Client) batchReadIssues(ctx context.Context, batch []*model.Issue) (map[int]issueParts, map[int]fallbackReason, error) {
	repos, numbers := make([]string, len(batch)), make([]int, len(batch))
	for i, iss := range batch {
		repos[i], numbers[i] = iss.Repo, iss.Number
	}
	q, vars, err := batchQuery("issue", "issue", issueFragment, repos, numbers)
	if err != nil {
		return nil, nil, err
	}
	env, err := c.postGraphQL(withRequestKind(ctx, requestKindGraphQLRead), q, vars)
	if err != nil {
		return nil, nil, err
	}
	aliases, failed, err := batchAliases(env, len(batch))
	if err != nil {
		return nil, nil, err
	}
	out, why := map[int]issueParts{}, map[int]fallbackReason{}
	for i := range batch {
		alias := fmt.Sprintf("i%d", i)
		raw, ok := aliases[alias]
		if !ok {
			why[i] = fallbackAliasMissing
			if r, errored := failed[alias]; errored {
				why[i] = r
			}
			continue
		}
		var repo struct {
			Issue *issueNode `json:"issue"`
		}
		if err := json.Unmarshal(raw, &repo); err != nil {
			why[i] = fallbackUndecodable
			continue
		}
		if repo.Issue == nil {
			why[i] = fallbackNullNode
			continue
		}
		if parts, reason := repo.Issue.parts(); reason == readWhole {
			out[i] = parts
		} else {
			why[i] = reason
		}
	}
	return out, why, nil
}

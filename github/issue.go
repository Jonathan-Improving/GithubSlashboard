package github

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	gh "github.com/google/go-github/v66/github"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// FetchIssues retrieves every issue the operator authored, commented on, or was
// assigned, deduplicated, and assembles a chronological event trail for each
// (TDD 8.1). Any API error aborts with a non-nil error so the caller can leave
// the store and output untouched (TDD 1.2).
//
// prior is the store's existing issue records keyed by issue key;
// includeTerminal controls the terminal-skip optimization. When includeTerminal
// is false (default), an issue the store already records as closed is not
// crawled: a closed issue is settled, so the cached record is carried forward and
// no per-issue GitHub calls are spent on it (TDD 1.5 applied to issues). A live
// issue the store already tracks is crawled only when due, under the issue
// revisit schedule and cap, exactly as FetchTracked does for PRs. log carries
// the crawl decision counts; nil means the default logger.
//
// Issues carry none of the PR review machinery, so there is no mergeability,
// check-run, review-thread, or review-decision fetch here. Due issues are read
// in GraphQL batches when batching is on, as PRs are.
func (c *Client) FetchIssues(ctx context.Context, prior map[string]model.Issue, includeTerminal bool, log *slog.Logger) ([]model.Issue, error) {
	authored, err := c.searchIssues(ctx, fmt.Sprintf("is:issue author:%s", c.login), model.IssueRoleAuthor)
	if err != nil {
		return nil, fmt.Errorf("fetch authored issues: %w", err)
	}
	// Commented-on issues the operator did not open are participation. -author
	// excludes self-authored so the author search stays the authoritative
	// source for those.
	commented, err := c.searchIssues(ctx,
		fmt.Sprintf("is:issue commenter:%s -author:%s", c.login, c.login), model.IssueRoleParticipant)
	if err != nil {
		return nil, fmt.Errorf("fetch commented issues: %w", err)
	}
	// Being assigned is an explicit ask of the operator, so an assigned issue
	// carries the assignee role, self-authored ones included: assignment
	// outranks authorship (TDD 8.1, 8.10).
	assigned, err := c.searchIssues(ctx,
		fmt.Sprintf("is:issue assignee:%s", c.login), model.IssueRoleAssignee)
	if err != nil {
		return nil, fmt.Errorf("fetch assigned issues: %w", err)
	}

	// Merge, deduplicating by key. An issue more than one search lists takes
	// the highest-ranked role: assignee over author over participant.
	byKey := make(map[string]*model.Issue)
	var order []string
	add := func(issues []model.Issue) {
		for i := range issues {
			iss := issues[i]
			if existing, ok := byKey[iss.Key()]; ok {
				if iss.Role.Outranks(existing.Role) {
					existing.Role = iss.Role
				}
				continue
			}
			cp := iss
			byKey[iss.Key()] = &cp
			order = append(order, iss.Key())
		}
	}
	add(authored)
	add(commented)
	add(assigned)

	// Planning status is read for every live issue, ahead of the crawl decision
	// and apart from it: a status change does not reliably touch the issue's
	// updated time, so an idle issue's change would otherwise wait for its next
	// scheduled crawl. A changed status makes the issue due (below).
	var live []*model.Issue
	for _, k := range order {
		if old, ok := prior[k]; ok && !includeTerminal && old.Bucket == model.IssueBucketClosed {
			continue
		}
		live = append(live, byKey[k])
	}
	if log == nil {
		log = slog.Default()
	}
	c.readPlanningStatus(ctx, live, prior, log)

	runStart := c.clock()
	out := make([]model.Issue, 0, len(order))
	var pending []*model.Issue
	var cands []crawlCandidate
	scheduled := map[string]bool{}
	for _, k := range order {
		iss := byKey[k]
		if !includeTerminal {
			if old, ok := prior[k]; ok && old.Bucket == model.IssueBucketClosed {
				// Carry the cached record forward: it already holds the judged
				// verdict and a closed issue will not change. GitHubClosed is not
				// persisted, so restore it from the cached bucket, or the carried
				// record would be routed to the open path on classify.
				// The role is re-derived from this run's searches, as for a carried
				// terminal PR (ANTI-PATTERNS #11), so a role the store recorded
				// before the role set changed is not carried forever.
				carried := old
				carried.Role = iss.Role
				carried.Labels = iss.Labels
				carried.GitHubClosed = true
				out = append(out, carried)
				continue
			}
			// A live issue the store already tracks is crawled only when due.
			if old, ok := prior[k]; ok && !iss.GitHubClosed {
				cands = append(cands, assess(issueCrawlState(old, *iss), c.acq.Issue, runStart))
				scheduled[k] = true
			}
		}
		pending = append(pending, iss)
	}

	chosen := selectCrawl(cands, c.acq.IssueCap)
	var idle, culled int
	var toCrawl []*model.Issue
	var crawlAt []int
	for _, iss := range pending {
		k := iss.Key()
		if scheduled[k] && !chosen[k] {
			if isDue(cands, k) {
				culled++
			} else {
				idle++
			}
			carried := prior[k]
			carried.Role = iss.Role
			carried.PlanningStatus = iss.PlanningStatus
			carried.Labels = iss.Labels
			carried.GitHubClosed = false
			carried.Carried = true
			out = append(out, carried)
			continue
		}
		iss.LastQueried = runStart
		crawlAt = append(crawlAt, len(out))
		toCrawl = append(toCrawl, iss)
		out = append(out, model.Issue{}) // filled once read, keeping search order
	}
	if err := c.readIssues(ctx, toCrawl, log); err != nil {
		return nil, err
	}
	for i, iss := range toCrawl {
		out[crawlAt[i]] = *iss
	}
	log.Info("issue crawl decision", "crawled", len(toCrawl), "skipped_idle", idle, "culled_by_cap", culled,
		"cap", c.acq.IssueCap.Cap)
	return out, nil
}

// issueCrawlState gathers what the crawl decision reads for a stored live
// issue the searches listed again. A role change or a planning status change
// forces a crawl, the latter so the issue is re-judged with its new status
// (TDD 8.14).
func issueCrawlState(old, searched model.Issue) crawlState {
	last := old.LastActivity
	if last.IsZero() {
		last = old.Created
	}
	return crawlState{
		key:          old.Key(),
		lastQueried:  old.LastQueried,
		lastActivity: last,
		updated:      searched.SearchUpdated,
		untrusted:    old.Unverified,
		changed:      searched.Role != old.Role || searched.PlanningStatus != old.PlanningStatus,
	}
}

// searchIssues runs a read-only issue search and maps each result into a base
// issue record (without its event trail). Pull requests are excluded: the search
// API returns both from the same endpoint, and `is:issue` is honored server-side,
// but the PullRequestLinks check makes the exclusion explicit rather than
// trusting the qualifier alone.
//
// Guards against the same GitHub search-timeout defect searchPRs guards
// against (ANTI-PATTERNS #11): a search that times out server-side still
// returns 200 with only a partial match set, flagged via IncompleteResults —
// not an error go-github surfaces on its own. Treated as a hard error here
// too, aborting acquisition without touching the store (TDD 1.2), rather than
// silently persisting a role or bucket derived from a known-partial result.
func (c *Client) searchIssues(ctx context.Context, query string, role model.IssueRole) ([]model.Issue, error) {
	found, err := c.searchAll(ctx, query)
	if err != nil {
		return nil, err
	}
	var out []model.Issue
	for _, issue := range found {
		if issue.PullRequestLinks != nil {
			continue // a PR, not an issue
		}
		iss, err := issueFromSearch(issue, role)
		if err != nil {
			return nil, err
		}
		out = append(out, iss)
	}
	return out, nil
}

// issueFromSearch maps a search result into a base issue record. The closed
// state and GitHub's own state_reason are captured here because they are hard
// facts that drive the deterministic closed floor (TDD 8.2), and the comment
// count is captured because it gates whether the provider is consulted at all
// (TDD 8.3).
func issueFromSearch(issue *gh.Issue, role model.IssueRole) (model.Issue, error) {
	repo, err := repoFromURL(issue.GetHTMLURL())
	if err != nil {
		return model.Issue{}, err
	}
	iss := model.Issue{
		Repo:         repo,
		Number:       issue.GetNumber(),
		Title:        issue.GetTitle(),
		URL:          issue.GetHTMLURL(),
		Role:         role,
		Created:      issue.GetCreatedAt().Time,
		CommentCount: issue.GetComments(),
		// updated_at feeds the activity gate at no extra request.
		SearchUpdated: issue.GetUpdatedAt().Time,
	}
	for _, l := range issue.Labels {
		if name := strings.TrimSpace(l.GetName()); name != "" {
			iss.Labels = append(iss.Labels, model.IssueLabel{Name: name, Color: l.GetColor()})
		}
	}
	if strings.EqualFold(issue.GetState(), "closed") {
		iss.GitHubClosed = true
		t := issue.GetClosedAt().Time
		iss.ClosedAt = &t
		iss.CloseReason = issueCloseReason(issue.GetStateReason())
	}
	return iss, nil
}

// issueCloseReason maps GitHub's state_reason to the typed issue close reason.
// GitHub spells not-planned with an underscore already, but older issues report
// no reason at all; an unrecognized or absent value yields the empty reason and
// the classifier supplies the default, so an upstream addition to the vocabulary
// never aborts a run.
func issueCloseReason(stateReason string) model.IssueCloseReason {
	r, err := model.ParseIssueCloseReason(strings.ToLower(strings.TrimSpace(stateReason)))
	if err != nil {
		return ""
	}
	return r
}

// issueParts is everything an issue's trail is assembled from, as either the
// REST reads or a batched GraphQL read gathered it.
type issueParts struct {
	author       string
	closed       bool
	closedAt     *time.Time
	stateReason  string
	commentCount int
	comments     []*gh.IssueComment
	timeline     []*gh.Timeline
}

// attachIssueTrail assembles the issue's chronological, timestamped event trail:
// the opening, its comments, and the state transitions and label changes from its
// timeline. Issue timelines carry no review, mergeable, check-run, or
// review-thread events, so none of the PR determinism helpers apply here.
func (c *Client) attachIssueTrail(ctx context.Context, iss *model.Issue) error {
	ctx = withRequestKind(ctx, requestKindIssue)
	owner, name, err := splitRepo(iss.Repo)
	if err != nil {
		return err
	}

	// Authoritative issue resource: the search result's state can lag, and the
	// comment count and state_reason both gate deterministic behavior.
	issue, _, err := c.rest.Issues.Get(ctx, owner, name, iss.Number)
	if err != nil {
		return fmt.Errorf("get issue: %w", err)
	}
	parts := issueParts{
		author:       issue.GetUser().GetLogin(),
		closed:       strings.EqualFold(issue.GetState(), "closed"),
		stateReason:  issue.GetStateReason(),
		commentCount: issue.GetComments(),
	}
	if issue.ClosedAt != nil {
		t := issue.GetClosedAt().Time
		parts.closedAt = &t
	}
	if parts.comments, err = c.listComments(ctx, owner, name, iss.Number); err != nil {
		return err
	}
	if parts.timeline, err = c.listTimeline(ctx, owner, name, iss.Number); err != nil {
		return err
	}
	assembleIssueTrail(iss, parts)
	return nil
}

// assembleIssueTrail records the issue's state and builds its trail from parts.
// It is the one place both read paths meet, so they cannot drift.
func assembleIssueTrail(iss *model.Issue, parts issueParts) {
	iss.CommentCount = parts.commentCount
	if parts.closed {
		iss.GitHubClosed = true
		if parts.closedAt != nil {
			iss.ClosedAt = parts.closedAt
		}
		iss.CloseReason = issueCloseReason(parts.stateReason)
	} else {
		iss.GitHubClosed = false
		iss.ClosedAt = nil
		iss.CloseReason = ""
	}

	events := []model.Event{{
		Timestamp: iss.Created,
		Author:    parts.author,
		RoleHint:  "author",
		Kind:      model.EventStateTransition,
		Text:      "opened",
	}}
	events = append(events, commentEvents(parts.comments)...)
	events = append(events, timelineEvents(parts.timeline)...)

	sort.SliceStable(events, func(i, j int) bool {
		return events[i].Timestamp.Before(events[j].Timestamp)
	})
	iss.Events = events
	iss.LastActivity = events[len(events)-1].Timestamp
}

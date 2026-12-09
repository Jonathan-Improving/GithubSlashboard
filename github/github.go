// Package github owns all GitHub access. It fetches the tracked PR set (PRs the
// operator authored and PRs the operator was requested to review) and assembles
// each PR's chronological event trail (TDD 1.1, 1.4). It exposes read-only
// operations only — no method here issues a state-mutating GitHub call
// (TDD 1.3), which is the architectural enforcement of the read-only guarantee.
package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	gh "github.com/google/go-github/v66/github"
	"golang.org/x/oauth2"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// Client is a read-only GitHub acquisition client. It wraps the go-github REST
// client and deliberately exposes no mutating operation. It also issues
// read-only GraphQL queries (for review-thread resolution state, which the REST
// API does not expose) over the same authenticated transport.
type Client struct {
	rest  *gh.Client
	http  *http.Client
	login string

	// searchRetry governs re-asking for a search page GitHub reports as
	// incomplete (TDD 1.2a). The zero value retries nothing.
	searchRetry IncompleteSearchPolicy
	sleep       func(ctx context.Context, d time.Duration) error

	// acq is the revisit schedule and crawl caps (zero: crawl everything).
	acq AcquisitionPolicy
	// gql chooses which reads go through GraphQL (zero: all REST).
	gql GraphQLPolicy
	// graphqlURL overrides the GraphQL endpoint; empty means GitHub's.
	graphqlURL string

	// stats counts every request the transport sends (TDD 1.8). nil in tests
	// that build a Client without NewClient.
	stats *requestStats
	// now is injectable for tests; nil means time.Now.
	now func() time.Time
}

// NewClient builds an authenticated read-only client from a bearer token and
// resolves the authenticated operator's login (used to scope authored vs.
// review-requested queries).
func NewClient(ctx context.Context, token string, policy RateLimitPolicy, search IncompleteSearchPolicy, log *slog.Logger) (*Client, error) {
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	// The throttle sits outside the auth transport so a replayed request is
	// re-authenticated, and every request (REST and GraphQL) shares one pacing.
	throttle := newThrottleTransport(
		&oauth2.Transport{Source: ts, Base: http.DefaultTransport}, policy, log)
	httpClient := &http.Client{Transport: throttle}
	rest := gh.NewClient(httpClient)

	user, _, err := rest.Users.Get(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("resolve authenticated user: %w", err)
	}
	if user.Login == nil {
		return nil, fmt.Errorf("authenticated user has no login")
	}
	return &Client{rest: rest, http: httpClient, login: user.GetLogin(), searchRetry: search, stats: throttle.stats}, nil
}

// Login returns the authenticated operator's login.
func (c *Client) Login() string { return c.login }

// FetchTracked retrieves every PR the operator authored and every PR the
// operator was requested to review, past or present (TDD 1.1), and assembles a
// chronological event trail for each (TDD 1.4). Any API error aborts with a
// non-nil error so the caller can leave the store and output untouched
// (TDD 1.2).
//
// prior is the store's existing records keyed by PR key; includeTerminal
// controls the terminal-skip optimization. When includeTerminal is false
// (default), a PR that the store already records as merged or closed is not
// crawled: its judged result is cached in the store and a terminal PR will not
// change, so the prior record is carried forward verbatim and no per-PR GitHub
// calls are spent on it (TDD 1.5). When true, every discovered PR is crawled
// afresh regardless of its stored state (a deliberate deep run).
//
// A live PR the store already tracks is crawled only when due: when its search
// updated_at is newer than its last_queried, when a hard fact the searches
// show (role, a pending review request) differs from the store, when its stored
// verdict is unverified, or when its idle-age revisit interval has elapsed. At
// most the configured cap of due PRs is crawled; the rest are carried. Carried
// records keep their stored verdict and last_queried. A deep run ignores both
// the schedule and the cap.
//
// Outside a deep run the reviewed-by search lists only open PRs. A stored
// terminal PR no search lists is carried forward; a stored live one is fetched
// individually and kept only if it has since merged or closed.
//
// pins are the operator's standing pin instructions. After the search-derived
// set is assembled, each pin is applied (decisions P.1–P.3): a pinned PR the
// searches already found has its role forced to the pinned value (pin wins,
// logged when it changes a discovered role), and a pinned PR no search returned
// is fetched and added under its pinned role. A pin whose PR 404s is logged and
// skipped, never fatal (P.7). log carries these decisions; it must be non-nil.
func (c *Client) FetchTracked(ctx context.Context, prior map[string]model.PR, includeTerminal bool, pins []model.PinnedPR, log *slog.Logger) ([]model.PR, error) {
	// Every item crawled this run records the moment acquisition began, so any
	// activity during the crawl is still newer than its last_queried next run.
	runStart := c.clock()

	authored, err := c.searchPRs(ctx, fmt.Sprintf("is:pr author:%s", c.login), model.RoleSubmitter)
	if err != nil {
		return nil, fmt.Errorf("fetch authored PRs: %w", err)
	}
	// review-requested covers pending requests, reviewed-by acted-on ones.
	reviewReq, err := c.searchPRs(ctx, fmt.Sprintf("is:pr review-requested:%s", c.login), model.RoleReviewer)
	if err != nil {
		return nil, fmt.Errorf("fetch review-requested PRs: %w", err)
	}
	// reviewed-by is narrowed to open PRs: unfiltered it spans the operator's
	// whole review history and is the search likeliest to time out. Terminal
	// PRs are carried from the store instead, and a stored open PR this search
	// no longer lists is checked individually below. A deep run keeps the full
	// history, which also re-checks every terminal reviewer PR's role.
	reviewedQuery := fmt.Sprintf("is:pr reviewed-by:%s", c.login)
	narrowed := !includeTerminal
	if narrowed {
		reviewedQuery += " is:open"
	}
	reviewed, err := c.searchPRs(ctx, reviewedQuery, model.RoleReviewer)
	if err != nil {
		return nil, fmt.Errorf("fetch reviewed PRs: %w", err)
	}

	// The review-requested search returns exactly the PRs with a pending review
	// request on the operator — GitHub's authoritative "please review" signal.
	// Mark them so classification can deterministically treat them as awaiting
	// our action (a live request is a hard fact, not an inference).
	for i := range reviewReq {
		reviewReq[i].ReviewRequested = true
	}

	// Merge, deduplicating by key. Submitter role wins over reviewer if a PR
	// somehow appears in both (the operator authored it).
	byKey := make(map[string]*model.PR)
	order := []string{}
	add := func(prs []model.PR) {
		for i := range prs {
			p := prs[i]
			if existing, ok := byKey[p.Key()]; ok {
				if existing.Role != model.RoleSubmitter && p.Role == model.RoleSubmitter {
					existing.Role = model.RoleSubmitter
				}
				// Preserve a pending review request seen from any source slice.
				if p.ReviewRequested {
					existing.ReviewRequested = true
				}
				continue
			}
			cp := p
			byKey[p.Key()] = &cp
			order = append(order, p.Key())
		}
	}
	add(authored)
	add(reviewReq)
	add(reviewed)

	pinRole := make(map[string]model.Role, len(pins))
	for _, pin := range pins {
		pinRole[pin.Key()] = pin.Role
	}

	out := make([]model.PR, 0, len(order))
	var pending []*model.PR
	var cands []crawlCandidate
	scheduled := map[string]bool{}
	for _, k := range order {
		p := byKey[k]
		// Terminal-skip: if the store already has this PR as merged or closed
		// and we are not doing a deliberate deep run, carry the cached record
		// forward without any per-PR GitHub crawl. The record already holds the
		// judged verdict (bucket, close_reason, priority, companion, emoji) and
		// the terminal state will not change (TDD 1.5).
		if !includeTerminal {
			if old, ok := prior[k]; ok && isSettled(old) {
				// The prior record is authoritative for the judged verdict and
				// skips GitHub, but role is re-derived every run from the fresh
				// searches (submitter wins), not carried from the stored record.
				// A terminal PR whose stored role is stale — e.g. one written as
				// reviewer during a timed-out author: search (ANTI-PATTERNS #11),
				// which the searches now correctly resolve as submitter — must
				// self-correct rather than stay wrong forever behind the skip.
				out = append(out, carryTerminal(old, p.Role))
				continue
			}
			// A live item the store already tracks is crawled only when due
			// (activity gate plus idle-age revisit schedule).
			if old, ok := prior[k]; ok && p.GitHubState == model.GitHubStateOpen {
				role := p.Role
				if r, pinned := pinRole[k]; pinned {
					role = r
				}
				cands = append(cands, assess(prCrawlState(old, *p, role), c.acq.revisitFor(role), runStart))
				scheduled[k] = true
			}
		}
		pending = append(pending, p)
	}

	chosen := selectCrawl(cands, c.acq.PRCap)
	var idle, culled int
	var toCrawl []*model.PR
	var crawlAt []int
	for _, p := range pending {
		k := p.Key()
		if scheduled[k] && !chosen[k] {
			if isDue(cands, k) {
				culled++
			} else {
				idle++
			}
			out = append(out, carryOpen(prior[k], *p))
			continue
		}
		p.LastQueried = runStart
		crawlAt = append(crawlAt, len(out))
		toCrawl = append(toCrawl, p)
		out = append(out, model.PR{}) // filled once read, keeping search order
	}
	if err := c.readPRs(ctx, toCrawl, log); err != nil {
		return nil, err
	}
	for i, p := range toCrawl {
		out[crawlAt[i]] = *p
	}
	crawled := len(toCrawl)

	if narrowed {
		recovered, err := c.recoverUnlisted(ctx, prior, byKey, pinRole, runStart, log)
		if err != nil {
			return nil, err
		}
		out = append(out, recovered...)
	}

	log.Info("pr crawl decision", "crawled", crawled, "skipped_idle", idle, "culled_by_cap", culled,
		"cap", c.acq.PRCap.Cap)
	return c.applyPins(ctx, out, prior, includeTerminal, pins, log)
}

// isTerminal reports whether a stored PR is merged or closed.
func isTerminal(p model.PR) bool {
	return p.Bucket == model.BucketMerged || p.Bucket == model.BucketClosed
}

// isSettled reports whether a stored PR may be carried forward without a crawl:
// terminal and holding a trusted verdict. A terminal PR stored unverified is
// not settled, so the next ordinary run re-crawls and re-judges it (TDD 1.5).
func isSettled(p model.PR) bool {
	return isTerminal(p) && !p.Unverified
}

// carryTerminal returns a stored terminal record to pass through this run
// unchanged under role. GitHubState is not persisted; it is restored from the
// cached bucket so classification routes the record to the correct
// immutable-floor handler (not the open path).
func carryTerminal(old model.PR, role model.Role) model.PR {
	carried := old
	carried.Role = role
	if carried.Bucket == model.BucketMerged {
		carried.GitHubState = model.GitHubStateMerged
	} else {
		carried.GitHubState = model.GitHubStateClosed
	}
	return carried
}

// carryOpen returns a stored live record that this run does not crawl. Its
// verdict and last_queried stay as stored; the facts the searches supplied
// fresh (role, a pending review request) are taken from this run. Carried
// tells classification to keep the stored verdict rather than re-judge an
// empty trail, while still letting it age into stale.
func carryOpen(old model.PR, searched model.PR) model.PR {
	carried := old
	carried.Role = searched.Role
	carried.ReviewRequested = searched.ReviewRequested
	carried.GitHubState = model.GitHubStateOpen
	carried.Carried = true
	return carried
}

// prCrawlState gathers what the crawl decision reads for a stored live PR the
// searches listed again. A role change, or a pending review request that does
// not match the stored disposition, is a changed hard fact and forces a crawl.
func prCrawlState(old, searched model.PR, role model.Role) crawlState {
	last := old.LastActivity
	if last.IsZero() {
		last = old.Created
	}
	changed := role != old.Role
	if role == model.RoleReviewer && old.Bucket == model.BucketOpen {
		storedRequested := old.Action == model.ActionAwaitingReview
		changed = changed || storedRequested != searched.ReviewRequested
	}
	return crawlState{
		key:          old.Key(),
		lastQueried:  old.LastQueried,
		lastActivity: last,
		updated:      searched.SearchUpdated,
		untrusted:    old.Unverified,
		changed:      changed,
	}
}

// isDue reports whether the candidate keyed k was due this run.
func isDue(cands []crawlCandidate, k string) bool {
	for _, c := range cands {
		if c.key == k {
			return c.due
		}
	}
	return false
}

// recoverUnlisted handles the stored PRs no search listed this run, which the
// narrowed reviewed-by search makes routine. A stored terminal PR is carried
// forward under its stored role. A stored live PR may have merged or closed
// since: it is fetched individually, crawled if it has, and dropped if it is
// still open (it has left the tracked scope) or no longer visible. Pinned PRs
// are left to applyPins.
func (c *Client) recoverUnlisted(ctx context.Context, prior map[string]model.PR, listed map[string]*model.PR, pinned map[string]model.Role, runStart time.Time, log *slog.Logger) ([]model.PR, error) {
	keys := make([]string, 0, len(prior))
	for k := range prior {
		if _, ok := listed[k]; ok {
			continue
		}
		if _, ok := pinned[k]; ok {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var out []model.PR
	for _, k := range keys {
		old := prior[k]
		if isSettled(old) {
			out = append(out, carryTerminal(old, old.Role))
			continue
		}
		p := model.PR{Repo: old.Repo, Number: old.Number, Title: old.Title, URL: old.URL,
			Role: old.Role, Created: old.Created}
		facts, err := c.getPull(ctx, &p)
		if err != nil {
			if isNotFound(err) {
				log.Info("dropping unlisted PR GitHub no longer shows", "pr", k)
				continue
			}
			return nil, fmt.Errorf("check unlisted %s: %w", k, err)
		}
		if p.GitHubState == model.GitHubStateOpen {
			log.Debug("dropping unlisted open PR, out of tracked scope", "pr", k)
			continue
		}
		p.LastQueried = runStart
		if err := c.attachTrailFrom(ctx, &p, facts); err != nil {
			return nil, fmt.Errorf("assemble event trail for %s: %w", k, err)
		}
		log.Info("unlisted PR has closed since last run", "pr", k, "state", p.GitHubState)
		out = append(out, p)
	}
	return out, nil
}

// clock returns the client's current time.
func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// SetAcquisitionPolicy sets the revisit schedule and per-run crawl caps. The
// zero policy crawls every live item every run.
func (c *Client) SetAcquisitionPolicy(p AcquisitionPolicy) { c.acq = p }

// applyPins force-applies each operator pin onto the search-derived set. Role is
// decided in this one place, after the search-merge and its incomplete-results
// abort have already run on the search set (P.2 note): for a PR a search also
// found (Case A) the pinned role is stamped over the discovered one and the
// override logged when it actually changes the role; for a PR no search found
// (Case B) the PR is fetched and added under its pinned role. A pin whose PR
// 404s is logged and skipped, not fatal (P.7). The pinned role is (re-)stamped
// regardless of whether the matching record was freshly crawled or carried
// forward as terminal, so the pin — not the carried !pr — is the source of
// truth for role every run (P.3).
func (c *Client) applyPins(ctx context.Context, out []model.PR, prior map[string]model.PR, includeTerminal bool, pins []model.PinnedPR, log *slog.Logger) ([]model.PR, error) {
	if len(pins) == 0 {
		return out, nil
	}

	index := make(map[string]int, len(out))
	for i := range out {
		index[out[i].Key()] = i
	}

	for _, pin := range pins {
		if i, ok := index[pin.Key()]; ok {
			// Case A: already in the set from a search (or a carried terminal
			// record). Force the role, logging only when it changes what a
			// search discovered so the override is never silent (P.2).
			if out[i].Role != pin.Role {
				log.Info("pin override: forcing role",
					"pr", pin.Key(), "discovered_role", out[i].Role, "pinned_role", pin.Role)
				out[i].Role = pin.Role
			}
			continue
		}

		// Case B: no search returned this PR — fetch and add it under the
		// pinned role. A carried terminal record would already be in prior and
		// in out; a pin for a terminal PR not in the search set still needs a
		// fetch here unless prior holds it as terminal and terminal-skip is on.
		if !includeTerminal {
			if old, ok := prior[pin.Key()]; ok && isTerminal(old) {
				out = append(out, carryTerminal(old, pin.Role))
				index[pin.Key()] = len(out) - 1
				continue
			}
		}

		p := model.PR{Repo: pin.Repo, Number: pin.Number, Role: pin.Role}
		if err := c.attachEventTrail(ctx, &p); err != nil {
			if isNotFound(err) {
				// A typo'd or deleted pin must not take down the unattended
				// dashboard: log loudly, skip, leave the pin in place (P.7).
				log.Warn("pin skipped: PR not found on GitHub (fix the pin or --unpin it)",
					"pr", pin.Key(), "err", err)
				continue
			}
			return nil, fmt.Errorf("assemble event trail for pinned %s: %w", pin.Key(), err)
		}
		out = append(out, p)
		index[pin.Key()] = len(out) - 1
	}

	return out, nil
}

// isNotFound reports whether err is (or wraps) a GitHub 404 — the signal that a
// pinned PR was typo'd or deleted, which is skipped rather than fatal (P.7).
func isNotFound(err error) bool {
	var ge *gh.ErrorResponse
	if errors.As(err, &ge) {
		return ge.Response != nil && ge.Response.StatusCode == http.StatusNotFound
	}
	return false
}

// searchPRs runs a read-only issue search and maps each result into a base PR
// record (without its event trail).
//
// A GitHub search that times out server-side still returns 200 with whatever
// partial match set it had found so far, flagged via IncompleteResults — not
// an error go-github surfaces on its own. Silently accepting that partial set
// here caused a real, hard-to-reproduce defect: an author's own PR briefly
// missing from the author: search (mid-timeout) fell through to the
// reviewed-by: search instead and was persisted with the wrong role, with no
// error anywhere in the run's logs (ANTI-PATTERNS #11). Role is exactly the
// kind of deterministic, SCHEMA-level fact this tool's own design principle
// says must never be silently wrong, so an incomplete page is treated as a
// hard error — aborting acquisition without touching the store (TDD 1.2),
// same as any other search failure — rather than proceeding on a result set
// that is known, in the moment, to not be the whole answer.
func (c *Client) searchPRs(ctx context.Context, query string, role model.Role) ([]model.PR, error) {
	issues, err := c.searchAll(ctx, query)
	if err != nil {
		return nil, err
	}
	var out []model.PR
	for _, issue := range issues {
		if issue.PullRequestLinks == nil {
			continue // not a PR
		}
		pr, err := prFromIssue(issue, role)
		if err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, nil
}

// prFromIssue maps a search result issue (representing a PR) into a base PR
// record. The raw GitHub state (open/closed/merged) is recorded so the
// classifier can enforce the immutable floors.
func prFromIssue(issue *gh.Issue, role model.Role) (model.PR, error) {
	repo, err := repoFromURL(issue.GetHTMLURL())
	if err != nil {
		return model.PR{}, err
	}
	p := model.PR{
		Repo:    repo,
		Number:  issue.GetNumber(),
		Title:   issue.GetTitle(),
		URL:     issue.GetHTMLURL(),
		Role:    role,
		Created: issue.GetCreatedAt().Time,
		// updated_at feeds the activity gate at no extra request.
		SearchUpdated: issue.GetUpdatedAt().Time,
	}

	// Determine raw state. The issue search reports state open/closed; merged is
	// distinguished by the pull-request links' merged-at.
	switch {
	case issue.PullRequestLinks != nil && issue.PullRequestLinks.MergedAt != nil:
		p.GitHubState = model.GitHubStateMerged
		t := issue.PullRequestLinks.GetMergedAt().Time
		p.MergedAt = &t
	case strings.EqualFold(issue.GetState(), "closed"):
		p.GitHubState = model.GitHubStateClosed
		t := issue.GetClosedAt().Time
		p.ClosedAt = &t
	default:
		p.GitHubState = model.GitHubStateOpen
	}
	return p, nil
}

// repoFromURL extracts "owner/name" from a PR HTML URL of the form
// https://github.com/owner/name/pull/N.
func repoFromURL(htmlURL string) (string, error) {
	const marker = "github.com/"
	i := strings.Index(htmlURL, marker)
	if i < 0 {
		return "", fmt.Errorf("cannot parse repo from URL %q", htmlURL)
	}
	rest := htmlURL[i+len(marker):]
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("cannot parse repo from URL %q", htmlURL)
	}
	return parts[0] + "/" + parts[1], nil
}

// attachEventTrail assembles the PR's chronological, timestamped event trail
// (TDD 1.4): issue comments, review submissions, state transitions, and label
// changes, each carrying its author and a role hint. It also records the raw
// merged/closed state from the PR resource as authoritative.
func (c *Client) attachEventTrail(ctx context.Context, p *model.PR) error {
	facts, err := c.getPull(ctx, p)
	if err != nil {
		return err
	}
	return c.attachTrailFrom(ctx, p, facts)
}

// reviewDecisionRequired is GitHub's review decision when a required approving
// review has not been given.
const reviewDecisionRequired = "REVIEW_REQUIRED"

// pullFacts is what the trail needs from the PR resource itself, whichever API
// supplied it.
type pullFacts struct {
	Title, URL, Author string
	Created, Updated   time.Time
	Merged             bool
	Closed             bool
	MergedAt, ClosedAt *time.Time
	Mergeable          *bool
	MergeableState     string
	PendingReviewers   bool
	// RequestedReviewers are the users GitHub has a pending review request
	// on. A reviewer here has been asked again since their last review.
	RequestedReviewers []string
	HeadSHA            string
}

func pullFactsFromREST(pull *gh.PullRequest) pullFacts {
	f := pullFacts{
		Title:          pull.GetTitle(),
		URL:            pull.GetHTMLURL(),
		Author:         pull.GetUser().GetLogin(),
		Created:        pull.GetCreatedAt().Time,
		Updated:        pull.GetUpdatedAt().Time,
		Merged:         pull.GetMerged(),
		Closed:         strings.EqualFold(pull.GetState(), "closed"),
		Mergeable:      pull.Mergeable,
		MergeableState: pull.GetMergeableState(),
		// RequestedReviewers/RequestedTeams list who GitHub currently has a
		// pending request on.
		PendingReviewers: len(pull.RequestedReviewers) > 0 || len(pull.RequestedTeams) > 0,
		HeadSHA:          pull.GetHead().GetSHA(),
	}
	for _, u := range pull.RequestedReviewers {
		f.RequestedReviewers = append(f.RequestedReviewers, u.GetLogin())
	}
	if pull.MergedAt != nil {
		t := pull.GetMergedAt().Time
		f.MergedAt = &t
	}
	if pull.ClosedAt != nil {
		t := pull.GetClosedAt().Time
		f.ClosedAt = &t
	}
	return f
}

// getPull fetches the authoritative PR resource and records its identifying
// fields and raw state (and, for an open PR, mergeability) on p.
func (c *Client) getPull(ctx context.Context, p *model.PR) (pullFacts, error) {
	ctx = withRequestKind(ctx, requestKindPR)
	owner, name, err := splitRepo(p.Repo)
	if err != nil {
		return pullFacts{}, err
	}
	pull, _, err := c.rest.PullRequests.Get(ctx, owner, name, p.Number)
	if err != nil {
		return pullFacts{}, fmt.Errorf("get PR: %w", err)
	}
	f := pullFactsFromREST(pull)
	applyPull(p, f)
	return f, nil
}

// applyPull records the PR resource's identifying fields and raw state on p
// (merged supersedes closed).
func applyPull(p *model.PR, f pullFacts) {
	// Backfill identifying fields a search result would normally supply. A
	// pinned PR that no search discovered (Case B) arrives here with only
	// repo/number/role set, so populate title, URL, and created date from the
	// authoritative PR resource. For a search-derived PR these are already set
	// and left untouched.
	if p.Title == "" {
		p.Title = f.Title
	}
	if p.URL == "" {
		p.URL = f.URL
	}
	if p.Created.IsZero() {
		p.Created = f.Created
	}
	switch {
	case f.Merged:
		p.GitHubState = model.GitHubStateMerged
		if f.MergedAt != nil {
			p.MergedAt = f.MergedAt
		}
	case f.Closed:
		p.GitHubState = model.GitHubStateClosed
		if f.ClosedAt != nil {
			p.ClosedAt = f.ClosedAt
		}
	default:
		p.GitHubState = model.GitHubStateOpen
		// Mergeable is populated by the single-PR read (not by search); it is
		// nil while GitHub is still computing it. false means the PR conflicts
		// with its base branch, which drives the conflicted action for
		// submitter PRs (classify). Only meaningful for open PRs.
		if f.Mergeable != nil {
			m := *f.Mergeable
			p.Mergeable = &m
		}
		// MergeableState is GitHub's own richer verdict: "blocked" means an
		// unmet branch-protection requirement, distinct from "dirty"
		// (conflicts, mirrors Mergeable), and drives the deterministic
		// merge-blocked action (classify).
		p.MergeableState = f.MergeableState
		// A pending review request disambiguates a submitter PR's merge-blocked
		// state (classify/render ballWithSubmitter): the block is not the
		// author's to clear while a requested reviewer has not yet acted.
		p.PendingReviewers = f.PendingReviewers
	}
}

// prParts is everything a PR's trail is assembled from, as either the REST
// reads or a batched GraphQL read gathered it.
type prParts struct {
	facts     pullFacts
	comments  []*gh.IssueComment
	reviews   []*gh.PullRequestReview
	timeline  []*gh.Timeline
	checkRuns []*gh.CheckRun
	// requiredChecks names the check runs GitHub reports as required for the
	// PR to merge. requiredKnown is false on the REST path, which cannot say.
	requiredChecks map[string]bool
	requiredKnown  bool
	threads        reviewThreadsResult
	// headCommitted is when the head commit was committed: the latest push,
	// merges from the base branch included. Zero when unknown.
	headCommitted time.Time
}

// attachTrailFrom assembles p's event trail around an already-fetched PR
// resource, reading the rest through REST.
func (c *Client) attachTrailFrom(ctx context.Context, p *model.PR, f pullFacts) error {
	ctx = withRequestKind(ctx, requestKindPR)
	owner, name, err := splitRepo(p.Repo)
	if err != nil {
		return err
	}
	parts := prParts{facts: f}
	if parts.comments, err = c.listComments(ctx, owner, name, p.Number); err != nil {
		return err
	}
	if parts.reviews, err = c.listReviews(ctx, owner, name, p.Number); err != nil {
		return err
	}
	if parts.timeline, err = c.listTimeline(ctx, owner, name, p.Number); err != nil {
		return err
	}
	parts.headCommitted = headCommitTime(parts.timeline, f.HeadSHA)
	if p.GitHubState == model.GitHubStateOpen {
		if f.HeadSHA != "" {
			if parts.checkRuns, err = c.listCheckRuns(ctx, owner, name, f.HeadSHA); err != nil {
				return err
			}
		}
		if parts.threads, err = c.collectReviewThreads(ctx, owner, name, p.Number); err != nil {
			return err
		}
	}
	assemblePRTrail(p, parts)
	return nil
}

// assemblePRTrail builds p's trail and the hard facts derived with it from
// parts. It is the one place both read paths meet, so they cannot drift.
func assemblePRTrail(p *model.PR, parts prParts) {
	f := parts.facts
	events := []model.Event{{
		Timestamp: p.Created,
		Author:    f.Author,
		RoleHint:  "author",
		Kind:      model.EventStateTransition,
		Text:      "opened",
	}}
	events = append(events, commentEvents(parts.comments)...)
	events = append(events, reviewEvents(parts.reviews)...)
	events = append(events, timelineEvents(parts.timeline)...)

	// CI status: only meaningful for an open PR with a head SHA. Summarized as
	// one latest-authoritative event so a stale comment mentioning an earlier
	// failure no longer governs (TDD 1.4).
	if p.GitHubState == model.GitHubStateOpen && f.HeadSHA != "" {
		ciEvent, failing := summarizeChecks(parts.checkRuns, parts.requiredKnown, parts.requiredChecks)
		// Record the failing state as a fact in its own right, not only as
		// trail prose: the classifier acts on it deterministically rather
		// than trusting the model to read it out of the trail (TDD 4.10).
		p.CIFailing = failing
		if ciEvent != nil {
			events = append(events, *ciEvent)
		}
	}

	// Review threads and the overall review decision: only meaningful for an
	// open PR. Unresolved threads are outstanding line comments the author must
	// address, and GitHub exposes their resolution state only via GraphQL — an
	// approval can coexist with open comments, so without this the trail cannot
	// tell "approved and done" from "approved, feedback pending" (TDD 1.6).
	if p.GitHubState == model.GitHubStateOpen {
		res := parts.threads
		p.UnresolvedThreads = countUnresolved(res.Threads, f.Author)
		p.UnresolvedThreadIDs = unresolvedIDs(res.Threads)
		p.ReviewRequired = res.Decision == reviewDecisionRequired
		// A reviewer asked to review again since requesting changes holds the
		// next move, though GitHub's decision still reads changes requested
		// until they re-review (TDD 4.9b).
		standing, reRequested := standingChangesRequested(parts.reviews, f.Author, f.RequestedReviewers)
		p.ChangesRequested = standing || (res.Decision == "CHANGES_REQUESTED" && !reRequested)
		p.ReReviewRequested = reRequested && !p.ChangesRequested
		if ev := summarizeReviewThreads(res.Threads, f.Author); ev != nil {
			events = append(events, *ev)
		}
		if ev := summarizeReviewDecision(res.Decision, f.Updated, p.ReReviewRequested); ev != nil {
			events = append(events, *ev)
		}
	}

	sort.SliceStable(events, func(i, j int) bool {
		return events[i].Timestamp.Before(events[j].Timestamp)
	})
	p.Events = events
	p.LastActivity = lastActivity(events, parts.headCommitted)
}

// lastActivity is when someone last acted on the PR: the newest trail event or
// push. The CI and review-decision summaries are left out, because their times
// are set by GitHub's automation (a check re-run, any change bumping the PR's
// updated time) rather than by anyone acting, and would otherwise keep an
// abandoned PR from ever going stale (TDD 5.5).
func lastActivity(events []model.Event, headCommitted time.Time) time.Time {
	last := headCommitted
	for _, e := range events {
		if e.Kind == model.EventCIStatus || e.Kind == model.EventReviewDecision {
			continue
		}
		if e.Timestamp.After(last) {
			last = e.Timestamp
		}
	}
	return last
}

// headCommitTime finds the head commit's committed time among the REST
// timeline's committed entries; zero when it is not there.
func headCommitTime(timeline []*gh.Timeline, sha string) time.Time {
	for _, ev := range timeline {
		if ev.GetEvent() == "committed" && sha != "" && ev.GetSHA() == sha && ev.Committer != nil {
			return ev.Committer.GetDate().Time
		}
	}
	return time.Time{}
}

func (c *Client) listComments(ctx context.Context, owner, name string, number int) ([]*gh.IssueComment, error) {
	opts := &gh.IssueListCommentsOptions{ListOptions: gh.ListOptions{PerPage: 100}}
	var out []*gh.IssueComment
	for {
		comments, resp, err := c.rest.Issues.ListComments(ctx, owner, name, number, opts)
		if err != nil {
			return nil, fmt.Errorf("list comments: %w", err)
		}
		out = append(out, comments...)
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

func commentEvents(comments []*gh.IssueComment) []model.Event {
	var out []model.Event
	for _, cm := range comments {
		out = append(out, model.Event{
			Timestamp: cm.GetCreatedAt().Time,
			Author:    cm.GetUser().GetLogin(),
			Kind:      model.EventComment,
			Text:      cm.GetBody(),
		})
	}
	return out
}

// standingChangesRequested reports whether any reviewer other than the PR's
// author still stands on a changes-requested verdict: their latest verdict
// requests changes and they have not been asked to review again since.
// reRequested reports whether some reviewer's changes-requested verdict was
// set aside that way. A pending request names a reviewer GitHub is waiting on;
// GitHub clears it when they review, so it always postdates their last review.
func standingChangesRequested(reviews []*gh.PullRequestReview, author string, requested []string) (standing, reRequested bool) {
	latest := map[string]string{}
	for _, rv := range reviews { // ListReviews is chronological
		login := rv.GetUser().GetLogin()
		if login == "" || strings.EqualFold(login, author) {
			continue
		}
		switch s := strings.ToUpper(rv.GetState()); s {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			latest[login] = s
		}
	}
	for login, s := range latest {
		if s != "CHANGES_REQUESTED" {
			continue
		}
		if slices.ContainsFunc(requested, func(r string) bool { return strings.EqualFold(r, login) }) {
			reRequested = true
		} else {
			standing = true
		}
	}
	return standing, reRequested
}

func (c *Client) listReviews(ctx context.Context, owner, name string, number int) ([]*gh.PullRequestReview, error) {
	opts := &gh.ListOptions{PerPage: 100}
	var all []*gh.PullRequestReview
	for {
		reviews, resp, err := c.rest.PullRequests.ListReviews(ctx, owner, name, number, opts)
		if err != nil {
			return nil, fmt.Errorf("list reviews: %w", err)
		}
		all = append(all, reviews...)
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

func reviewEvents(reviews []*gh.PullRequestReview) []model.Event {
	var out []model.Event
	for _, rv := range reviews {
		out = append(out, model.Event{
			Timestamp: rv.GetSubmittedAt().Time,
			Author:    rv.GetUser().GetLogin(),
			RoleHint:  "reviewer",
			Kind:      model.EventReview,
			Text:      fmt.Sprintf("%s: %s", strings.ToLower(rv.GetState()), rv.GetBody()),
		})
	}
	return out
}

// listCheckRuns fetches the check-runs on the given head SHA. It is read-only.
func (c *Client) listCheckRuns(ctx context.Context, owner, name, sha string) ([]*gh.CheckRun, error) {
	opts := &gh.ListCheckRunsOptions{ListOptions: gh.ListOptions{PerPage: 100}}
	var runs []*gh.CheckRun
	for {
		res, resp, err := c.rest.Checks.ListCheckRunsForRef(ctx, owner, name, sha, opts)
		if err != nil {
			return nil, fmt.Errorf("list check runs: %w", err)
		}
		runs = append(runs, res.CheckRuns...)
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return runs, nil
}

// summarizeChecks reduces a set of check-runs to one CI event and a failing flag.
// Overall outcome: failure if any completed run failed
// (failure/timed_out/action_required), else pending if any run is not yet
// completed, else success. The event text names the failing checks so the model
// can judge relevance, and the timestamp is the latest completion (or zero-safe
// fallback) so it sorts as the most recent authoritative signal in the trail. The
// returned bool is true exactly when at least one check failed — the same
// determination, surfaced separately so the classifier can act on it as a fact
// rather than relying on the model to read it out of the trail. Returns a nil
// event when there are no runs.
//
// When requiredKnown, a failing check counts toward the flag only if it is in
// required; but if none of the runs is required (an unprotected branch, or one
// whose rules name no check) every failure counts, so a red build is never
// missed. Failures that do not count are named in the text as not required.
func summarizeChecks(runs []*gh.CheckRun, requiredKnown bool, required map[string]bool) (*model.Event, bool) {
	if len(runs) == 0 {
		return nil, false
	}
	var failing, optional []string
	anyPending := false
	counted := func(name string) bool { return !requiredKnown || len(required) == 0 || required[name] }
	var latest time.Time
	for _, r := range runs {
		status := strings.ToLower(r.GetStatus())
		concl := strings.ToLower(r.GetConclusion())
		if r.CompletedAt != nil && r.GetCompletedAt().Time.After(latest) {
			latest = r.GetCompletedAt().Time
		}
		if status != "completed" {
			anyPending = true
			continue
		}
		switch concl {
		case "failure", "timed_out", "action_required", "startup_failure":
			if counted(r.GetName()) {
				failing = append(failing, r.GetName())
			} else {
				optional = append(optional, r.GetName())
			}
		}
	}

	var text string
	switch {
	case len(failing) > 0:
		text = "ci: failing — " + strings.Join(failing, ", ")
	case anyPending:
		text = "ci: pending"
	default:
		text = "ci: passing"
	}
	if len(failing) == 0 && len(optional) > 0 {
		text += " (not required, failing: " + strings.Join(optional, ", ") + ")"
	}
	if latest.IsZero() {
		latest = time.Now()
	}
	return &model.Event{
		Timestamp: latest,
		Author:    "github-ci",
		RoleHint:  "ci",
		Kind:      model.EventCIStatus,
		Text:      text,
	}, len(failing) > 0
}

func (c *Client) listTimeline(ctx context.Context, owner, name string, number int) ([]*gh.Timeline, error) {
	opts := &gh.ListOptions{PerPage: 100}
	var out []*gh.Timeline
	for {
		timeline, resp, err := c.rest.Issues.ListIssueTimeline(ctx, owner, name, number, opts)
		if err != nil {
			return nil, fmt.Errorf("list timeline: %w", err)
		}
		out = append(out, timeline...)
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

func timelineEvents(timeline []*gh.Timeline) []model.Event {
	var out []model.Event
	for _, ev := range timeline {
		if e, ok := timelineEvent(ev); ok {
			out = append(out, e)
		}
	}
	return out
}

// timelineEvent maps a timeline entry to a trail event, keeping only the state
// transitions and label changes relevant to classification (TDD 1.4).
func timelineEvent(ev *gh.Timeline) (model.Event, bool) {
	kind := ev.GetEvent()
	at := timelineTime(ev)
	base := model.Event{Timestamp: at, Author: timelineActor(ev)}

	switch kind {
	case "closed":
		base.Kind = model.EventStateTransition
		base.Text = "closed"
	case "merged":
		base.Kind = model.EventStateTransition
		base.Text = "merged"
	case "reopened":
		base.Kind = model.EventStateTransition
		base.Text = "reopened"
	case "ready_for_review":
		base.Kind = model.EventReadyForReview
		base.Text = "ready_for_review"
	case "convert_to_draft", "converted_to_draft":
		base.Kind = model.EventConvertedToDraft
		base.Text = "converted_to_draft"
	case "review_requested":
		base.Kind = model.EventReviewRequested
		base.Text = "review_requested"
	case "labeled":
		base.Kind = model.EventLabel
		base.Text = "labeled: " + ev.GetLabel().GetName()
	case "unlabeled":
		base.Kind = model.EventLabel
		base.Text = "unlabeled: " + ev.GetLabel().GetName()
	default:
		return model.Event{}, false
	}
	return base, true
}

func timelineTime(ev *gh.Timeline) time.Time {
	if ev.CreatedAt != nil {
		return ev.GetCreatedAt().Time
	}
	if ev.SubmittedAt != nil {
		return ev.GetSubmittedAt().Time
	}
	return time.Time{}
}

func timelineActor(ev *gh.Timeline) string {
	if ev.Actor != nil {
		return ev.Actor.GetLogin()
	}
	if ev.User != nil {
		return ev.User.GetLogin()
	}
	return ""
}

func splitRepo(repo string) (owner, name string, err error) {
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid repo %q, want owner/name", repo)
	}
	return parts[0], parts[1], nil
}

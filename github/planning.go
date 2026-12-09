package github

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// planningFragment reads an issue's own status (Backlog, Todo, In progress,
// In review). It is a query of its own, apart from issueFragment, on purpose:
// the field is in public preview, and were GitHub to change or withdraw it an
// error in a shared query would discard the whole issue read and push it to
// REST. Apart, it can only cost the planning status.
const planningFragment = `fragment planning on Issue { status{ name } }`

type planningNode struct {
	Status *struct {
		Name string `json:"name"`
	} `json:"status"`
}

// name is the status, or empty for an issue that has none.
func (n planningNode) name() string {
	if n.Status == nil {
		return ""
	}
	return n.Status.Name
}

// readPlanningStatus sets each crawled issue's PlanningStatus. Every issue
// starts from the stored value, and only a successful read replaces it, so a
// status that could not be read is unknown rather than none (TDD 8.13). It
// never fails the run: planning status is context for the dashboard, not a fact
// acquisition depends on. A closed issue's status is not read, since it no
// longer shows (its close reason already says how it ended). After the first
// failed batch the rest are skipped, so an unsupported field costs one request,
// not one per batch.
func (c *Client) readPlanningStatus(ctx context.Context, issues []*model.Issue, prior map[string]model.Issue, log *slog.Logger) {
	var open []*model.Issue
	for _, iss := range issues {
		iss.PlanningStatus = prior[iss.Key()].PlanningStatus
		if !iss.GitHubClosed {
			open = append(open, iss)
		}
	}
	size := c.gql.BatchSize
	if size <= 0 {
		return
	}
	for start := 0; start < len(open); start += size {
		batch := open[start:min(start+size, len(open))]
		got, err := c.batchReadPlanningStatus(ctx, batch)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("issue status unreadable, keeping the stored values", "issues", len(open)-start, "err", err)
			}
			return
		}
		for i, iss := range batch {
			if status, ok := got[i]; ok {
				iss.PlanningStatus = status
			}
		}
	}
}

// batchReadPlanningStatus reads one batch's statuses. Any GraphQL error fails
// the whole batch: which issues it touched is not worth sorting out for a value
// that is only context.
func (c *Client) batchReadPlanningStatus(ctx context.Context, batch []*model.Issue) (map[int]string, error) {
	repos, numbers := make([]string, len(batch)), make([]int, len(batch))
	for i, iss := range batch {
		repos[i], numbers[i] = iss.Repo, iss.Number
	}
	q, vars, err := batchQuery("issue", "planning", planningFragment, repos, numbers)
	if err != nil {
		return nil, err
	}
	env, err := c.postGraphQL(withRequestKind(ctx, requestKindGraphQLRead), q, vars)
	if err != nil {
		return nil, err
	}
	if len(env.Errors) > 0 {
		return nil, fmt.Errorf("graphql query: %s", env.Errors[0].Message)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, fmt.Errorf("decode issue status data: %w", err)
	}
	out := map[int]string{}
	for i := range batch {
		raw, ok := data[fmt.Sprintf("i%d", i)]
		if !ok {
			continue
		}
		var repo struct {
			Issue *planningNode `json:"issue"`
		}
		if json.Unmarshal(raw, &repo) != nil || repo.Issue == nil {
			continue
		}
		out[i] = repo.Issue.name()
	}
	return out, nil
}

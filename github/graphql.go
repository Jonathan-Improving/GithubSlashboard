package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// GraphQLPolicy chooses which acquisition reads go through GraphQL. The zero
// value keeps everything on REST.
type GraphQLPolicy struct {
	// Search runs the tracked-item searches as GraphQL searches.
	Search bool
	// BatchSize is how many items one batched read fetches; 0 reads each item
	// through REST.
	BatchSize int
}

// SetGraphQLPolicy sets which reads go through GraphQL.
func (c *Client) SetGraphQLPolicy(p GraphQLPolicy) { c.gql = p }

// mergeInfoPreview is the media type GitHub documents for a pull request's
// mergeStateStatus, which the batched read maps to mergeable_state.
const mergeInfoPreview = "application/vnd.github.merge-info-preview+json"

// graphQLError is one entry of a GraphQL response's errors list. Path names
// the field (its first element, the alias) the error belongs to.
type graphQLError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Path    []any  `json:"path"`
}

// graphQLEnvelope is a GraphQL response before its data is decoded.
type graphQLEnvelope struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphQLError  `json:"errors"`
}

// endpoint is where GraphQL requests go; tests point it at a stub.
func (c *Client) endpoint() string {
	if c.graphqlURL != "" {
		return c.graphqlURL
	}
	return graphQLEndpoint
}

// postGraphQL sends one read-only query and returns its envelope. A transport
// failure or non-200 status is an error; GraphQL-level errors are left in the
// envelope for the caller to judge, since a batched read can keep the aliases
// that did resolve.
func (c *Client) postGraphQL(ctx context.Context, query string, vars map[string]any) (graphQLEnvelope, error) {
	var env graphQLEnvelope
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return env, fmt.Errorf("marshal graphql query: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return env, fmt.Errorf("build graphql request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", mergeInfoPreview)

	resp, err := c.http.Do(req)
	if err != nil {
		return env, fmt.Errorf("graphql query: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return env, fmt.Errorf("graphql query: unexpected status %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return env, fmt.Errorf("decode graphql response: %w", err)
	}
	return env, nil
}

// queryGraphQL sends a query that must succeed whole and decodes its data into
// out. Any GraphQL-level error fails the call.
func (c *Client) queryGraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	env, err := c.postGraphQL(ctx, query, vars)
	if err != nil {
		return err
	}
	if len(env.Errors) > 0 {
		return fmt.Errorf("graphql query: %s", env.Errors[0].Message)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("decode graphql data: %w", err)
	}
	return nil
}

// graphQLActor is an author or actor as GraphQL reports it.
type graphQLActor struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
}

// restLogin is the login REST would report for the same account: a GitHub App
// carries a "[bot]" suffix REST includes and GraphQL omits, and a deleted
// account, absent in GraphQL, is REST's "ghost". Trail authors must not depend
// on which API read them (TDD 1.24).
func (a *graphQLActor) restLogin() string {
	if a == nil {
		return ghostLogin
	}
	if a.Typename == "Bot" {
		return a.Login + botLoginSuffix
	}
	return a.Login
}

const (
	ghostLogin     = "ghost"
	botLoginSuffix = "[bot]"
)

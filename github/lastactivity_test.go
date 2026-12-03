package github

import (
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// TestLastActivityIgnoresAutomation pins TDD 5.5: a check re-run or an updated
// time moved by automation does not reset an item's activity clock, while a
// comment or a push (a merge from the base branch included) does.
func TestLastActivityIgnoresAutomation(t *testing.T) {
	opened := mustTime("2026-01-01T00:00:00Z")
	comment := mustTime("2026-01-02T00:00:00Z")
	rerun := mustTime("2026-02-01T00:00:00Z")
	events := []model.Event{
		{Timestamp: opened, Kind: model.EventStateTransition},
		{Timestamp: comment, Kind: model.EventComment},
		{Timestamp: rerun, Kind: model.EventCIStatus},
		{Timestamp: rerun, Kind: model.EventReviewDecision},
	}
	cases := []struct {
		name string
		push time.Time
		want time.Time
	}{
		{"automation only after the comment", time.Time{}, comment},
		{"push before the comment", mustTime("2026-01-01T12:00:00Z"), comment},
		{"push after the comment", mustTime("2026-01-10T00:00:00Z"), mustTime("2026-01-10T00:00:00Z")},
	}
	for _, c := range cases {
		if got := lastActivity(events, c.push); !got.Equal(c.want) {
			t.Errorf("%s: last activity = %v, want %v", c.name, got, c.want)
		}
	}
}

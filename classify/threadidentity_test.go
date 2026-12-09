package classify

import (
	"testing"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// TDD 4.13: the fingerprint sees which threads are open, not just how many.
func TestFingerprintSeesSameCountThreadSwap(t *testing.T) {
	base := model.PR{
		Repo: "o/r", Number: 1, GitHubState: model.GitHubStateOpen,
		Events:              []model.Event{{Timestamp: time.Unix(1, 0), Kind: model.EventComment, Text: "x"}},
		UnresolvedThreads:   2,
		UnresolvedThreadIDs: []string{"T_a", "T_b"},
	}
	swapped := base
	swapped.UnresolvedThreadIDs = []string{"T_a", "T_c"}
	if fingerprint(base) == fingerprint(swapped) {
		t.Error("same-count thread swap produced an identical fingerprint")
	}
	reordered := base
	reordered.UnresolvedThreadIDs = []string{"T_b", "T_a"}
	if fingerprint(base) != fingerprint(reordered) {
		t.Error("thread order changed the fingerprint")
	}
	none := base
	none.UnresolvedThreads, none.UnresolvedThreadIDs = 0, nil
	other := none
	other.UnresolvedThreadIDs = []string{}
	if fingerprint(none) != fingerprint(other) {
		t.Error("nil and empty thread ID sets must fingerprint identically")
	}
}

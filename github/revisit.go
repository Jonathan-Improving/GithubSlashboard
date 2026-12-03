package github

import (
	"math"
	"sort"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// RevisitPolicy is the idle-age revisit schedule for one kind of tracked item
// (an authored PR, a reviewed PR, or an issue). An item with no activity since
// its last crawl is revisited no more often than every
//
//	clamp(Factor × idle_age, Min, Max)
//
// so the longer it has sat idle, the less often it is re-crawled. A Factor of 0
// turns the schedule off: every non-terminal item is crawled every run.
type RevisitPolicy struct {
	Factor float64
	Min    time.Duration
	Max    time.Duration
}

// Enabled reports whether the schedule may skip anything at all.
func (p RevisitPolicy) Enabled() bool { return p.Factor > 0 }

// Interval is how long an item idle for idle waits between revisits.
func (p RevisitPolicy) Interval(idle time.Duration) time.Duration {
	if idle < 0 {
		idle = 0
	}
	d := time.Duration(p.Factor * float64(idle))
	if d < p.Min {
		d = p.Min
	}
	if p.Max > 0 && d > p.Max {
		d = p.Max
	}
	return d
}

// CrawlCap bounds how many due items one run may crawl. Cap 0 means no cap.
// ReserveShare of the cap goes to the most overdue items, so the cull cannot
// starve the idlest ones forever.
type CrawlCap struct {
	Cap          int
	ReserveShare float64
}

// AcquisitionPolicy is everything the per-item crawl decision needs. The zero
// value crawls every non-terminal item every run, as before the schedule
// existed.
type AcquisitionPolicy struct {
	Submitter RevisitPolicy
	Reviewer  RevisitPolicy
	Issue     RevisitPolicy
	PRCap     CrawlCap
	IssueCap  CrawlCap
}

// crawlCandidate is one non-terminal item's standing for this run's crawl.
type crawlCandidate struct {
	key string
	// due: the item must be crawled this run, unless the cap culls it.
	due bool
	// active: something GitHub records has changed since the last crawl, so it
	// ranks ahead of merely scheduled revisits when the cap culls.
	active bool
	// idle is how long the item has gone without activity.
	idle time.Duration
	// overdue is how many of its own revisit intervals the item has waited;
	// +Inf when it has never been crawled.
	overdue float64
}

// crawlState is the stored and searched facts the decision reads.
type crawlState struct {
	key          string
	lastQueried  time.Time // zero: never crawled
	lastActivity time.Time // stored trail's newest event
	updated      time.Time // the search result's updated_at
	untrusted    bool      // stored verdict unverified: crawl again
	changed      bool      // a hard fact the search shows differs from the store
}

// assess decides whether one item is due, and how it ranks if the cap culls.
func assess(s crawlState, p RevisitPolicy, now time.Time) crawlCandidate {
	c := crawlCandidate{key: s.key, idle: now.Sub(s.lastActivity)}
	if c.idle < 0 {
		c.idle = 0
	}
	if s.lastQueried.IsZero() {
		c.due, c.overdue = true, math.Inf(1)
		return c
	}
	c.active = s.changed || s.updated.After(s.lastQueried)
	interval := p.Interval(c.idle)
	waited := now.Sub(s.lastQueried)
	if interval > 0 {
		c.overdue = float64(waited) / float64(interval)
	} else {
		c.overdue = math.Inf(1)
	}
	c.due = !p.Enabled() || c.active || s.untrusted || waited >= interval
	return c
}

// selectCrawl returns the keys of the due candidates this run crawls. With no
// cap, or no more due than the cap, every due item is crawled. Otherwise a
// reserved share of the cap goes to the most overdue items, and the rest to
// items with fresh activity first, then the least idle.
func selectCrawl(cands []crawlCandidate, cap CrawlCap) map[string]bool {
	var due []crawlCandidate
	for _, c := range cands {
		if c.due {
			due = append(due, c)
		}
	}
	chosen := make(map[string]bool, len(due))
	if cap.Cap <= 0 || len(due) <= cap.Cap {
		for _, c := range due {
			chosen[c.key] = true
		}
		return chosen
	}

	reserved := int(math.Ceil(cap.ReserveShare * float64(cap.Cap)))
	if reserved > cap.Cap {
		reserved = cap.Cap
	}
	if reserved < 0 {
		reserved = 0
	}

	byOverdue := append([]crawlCandidate(nil), due...)
	sort.SliceStable(byOverdue, func(i, j int) bool {
		a, b := byOverdue[i], byOverdue[j]
		if a.overdue != b.overdue {
			return a.overdue > b.overdue
		}
		if a.idle != b.idle {
			return a.idle < b.idle
		}
		return a.key < b.key
	})
	for _, c := range byOverdue[:reserved] {
		chosen[c.key] = true
	}

	byRank := append([]crawlCandidate(nil), due...)
	sort.SliceStable(byRank, func(i, j int) bool {
		a, b := byRank[i], byRank[j]
		if a.active != b.active {
			return a.active
		}
		if a.idle != b.idle {
			return a.idle < b.idle
		}
		return a.key < b.key
	})
	for _, c := range byRank {
		if len(chosen) >= cap.Cap {
			break
		}
		chosen[c.key] = true
	}
	return chosen
}

// revisitFor returns the schedule for a PR in role. An authored PR drifts
// through CI and mergeability without new activity, so it is typically given
// a shorter maximum interval than a reviewed one.
func (p AcquisitionPolicy) revisitFor(role model.Role) RevisitPolicy {
	if role == model.RoleSubmitter {
		return p.Submitter
	}
	return p.Reviewer
}

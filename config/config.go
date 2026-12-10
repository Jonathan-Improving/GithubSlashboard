// Package config loads and validates configuration and owns the named
// constants that carry domain meaning (POLICY: word bounds, retry cap, stale
// age threshold, provider selection live in config, never as literals in
// logic). Rubrics reference these by name (TDD § Configurable constants).
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Jonathan-Improving/githubslashboard/schedule"
)

// Default constant values (TDD § Configurable constants referenced below).
const (
	// DefaultCompanionWordsMin / Max bound inferred companion prose (TDD 4.5).
	// Max is set with headroom (not a tight 8) because the model naturally
	// writes a one-line note of ~10-12 words; too tight a cap makes valid
	// classifications fail the word-bound check on every retry and fall to
	// unverified — an over-constraint, not an inference failure.
	DefaultCompanionWordsMin = 3
	DefaultCompanionWordsMax = 14

	// DefaultLLMRetryCap is the max self-correcting re-invocations after the
	// first attempt before a row is marked unverified (TDD 6.4). Default 2 =
	// 3 total attempts.
	DefaultLLMRetryCap = 2

	// DefaultStaleAgeThreshold is the no-activity duration after which a PR is
	// Stale (TDD 5.2).
	DefaultStaleAgeThreshold = 40 * 24 * time.Hour // 40 days

	// DefaultIssueStaleAgeThreshold is the no-activity duration after which an
	// issue is Stale (TDD 8.5). It is deliberately far longer than the PR
	// threshold: an issue legitimately sits idle for months without being
	// abandoned, whereas a PR that quiet has usually been dropped.
	DefaultIssueStaleAgeThreshold = 120 * 24 * time.Hour // 120 days

	// DefaultProviderTimeout bounds a single provider subprocess call (TDD 6.5).
	// It suits a session harness; a local model serving parallel requests from one
	// process needs GSB_PROVIDER_TIMEOUT raised.
	DefaultProviderTimeout = 90 * time.Second

	// DefaultFallbackProviderTimeout bounds a single fallback provider call
	// independently of the primary's own timeout (TDD 6.17). Set higher than
	// DefaultProviderTimeout: live verification against real prompts (not
	// synthetic ones) showed a one-shot local-model fallback (Ollama) can
	// legitimately take well over 90s per call, while the primary's own
	// timeout must stay tight to fail over promptly on a genuinely hung
	// session. Three times the primary's default gives real headroom without
	// making a stuck fallback block a run indefinitely.
	DefaultFallbackProviderTimeout = 3 * DefaultProviderTimeout

	// DefaultProvider is the MVP provider selection (TDD 6.1).
	DefaultProvider = "kiro"

	// DefaultProviderModel is used when neither GSB_PROVIDER_MODEL nor
	// GSB_FALLBACK_PROVIDER_MODEL is set (TDD 6.12). It is a low-cost model on
	// purpose: a deployment that falls back to the default must not run a
	// costlier model than it chose.
	DefaultProviderModel = "claude-haiku-5.5"

	// DefaultProviderReadyTimeout bounds how long a session provider waits for
	// the harness to become interactive after launch before giving up.
	DefaultProviderReadyTimeout = 90 * time.Second

	// DefaultProviderIdleSettle is the quiet period a session provider waits for
	// after a complete response appears in the pane, to confirm the harness has
	// finished emitting before the capture is taken as final.
	DefaultProviderIdleSettle = 800 * time.Millisecond

	// DefaultClassifySkipFloorNotes controls whether the provider is skipped for
	// immutable-floor PRs (merged, closed-unmerged). Their bucket is a hard fact
	// from GitHub, but the model still adds value on those rows: a companion
	// note and, for closed PRs, an inferred close sub-reason. The default is
	// false — classify every PR so all rows carry inferential detail — because a
	// dashboard whose terminal rows read "(unavailable)" is of little use. Set
	// GSB_CLASSIFY_FLOOR_NOTES=false to skip floor PRs when run time matters more
	// than notes on settled rows.
	DefaultClassifySkipFloorNotes = false

	// DefaultClassifyWorkers bounds parallel provider fan-out in classify
	// (TECH: concurrency model). A session provider serializes on one session,
	// so fan-out applies to one-shot providers; see ClassifyWorkers use.
	DefaultClassifyWorkers = 4

	// DefaultGitHubRateLimitRetries is how many times a GitHub request that was
	// throttled (secondary rate limit, or primary quota exhausted) is retried
	// after waiting out the server's Retry-After before the run aborts.
	DefaultGitHubRateLimitRetries = 3

	// DefaultGitHubRateLimitMaxWait caps a single throttle wait. A server-asked
	// delay longer than this aborts the run (TDD 1.2) instead of stalling an
	// unattended schedule.
	DefaultGitHubRateLimitMaxWait = 5 * time.Minute

	// DefaultGitHubIncompleteSearchRetries is how many times a search page
	// GitHub reports as incomplete (a server-side timeout) is re-asked before
	// the run aborts (TDD 1.2a). 0 disables the retry: try once, then give up.
	DefaultGitHubIncompleteSearchRetries = 1

	// DefaultGitHubIncompleteSearchPause is the wait between those attempts.
	DefaultGitHubIncompleteSearchPause = 5 * time.Second

	// DefaultGitHubTransientBackoff is the first wait before retrying a GitHub
	// request that failed transiently (network or DNS error, 500/502/503/504);
	// it doubles per retry, within the same retry count as throttling.
	DefaultGitHubTransientBackoff = 2 * time.Second

	// DefaultGitHubRequestSpacing is the minimum gap between consecutive GitHub
	// requests, keeping the sequential crawl below the burst pattern that
	// triggers secondary limits.
	DefaultGitHubRequestSpacing = 250 * time.Millisecond

	// DefaultRevisitFactor is the idle-age back-off for the revisit schedule: an
	// item with no activity since its last crawl is revisited at most every
	// factor × idle age (clamped to the min and max intervals). 1/12 gives a
	// day-idle item a 2-hour interval. 0 turns the schedule off. Applies to PRs
	// and issues alike unless set separately. Illustrative, not derived; tune it
	// against the per-run request count.
	DefaultRevisitFactor = 1.0 / 12

	// DefaultRevisitMin is the shortest revisit interval. 0 lets a recently
	// active item be revisited every run.
	DefaultRevisitMin = time.Duration(0)

	// DefaultSubmitterRevisitMax caps an authored PR's revisit interval short:
	// CI outcome and mergeability change without bumping a PR's updated_at.
	DefaultSubmitterRevisitMax = 12 * time.Hour

	// DefaultReviewerRevisitMax caps a reviewed PR's revisit interval long: its
	// verdict rarely moves without new activity.
	DefaultReviewerRevisitMax = 7 * 24 * time.Hour

	// DefaultIssueRevisitMax caps an issue's revisit interval.
	DefaultIssueRevisitMax = 7 * 24 * time.Hour

	// DefaultGraphQLSearch runs the tracked-item searches through GraphQL,
	// which draws on its own point budget rather than the REST search
	// limit that throttled runs.
	DefaultGraphQLSearch = true

	// DefaultGraphQLBatchSize is how many due items one batched GraphQL read
	// fetches; 0 reads each item through REST. Kept modest so one query stays
	// well inside GitHub's per-query node and timeout limits.
	DefaultGraphQLBatchSize = 10

	// MaxGraphQLBatchSize bounds the batch: each PR can ask for a few
	// thousand nodes (comments, reviews, timeline, threads, check runs), and
	// GitHub refuses a query over 500,000.
	MaxGraphQLBatchSize = 50

	// DefaultCrawlCap is how many due items one run may crawl, per entity.
	// 0 means no cap: every due item is crawled.
	DefaultCrawlCap = 0

	// DefaultCrawlReserveShare is the share of a crawl cap reserved for the
	// most overdue items, so a cap exceeded on every run cannot starve the
	// idlest ones. A guess, not derived; tune it against the request count.
	DefaultCrawlReserveShare = 0.2

	// DefaultNotifyTimeout bounds the notification hook subprocess (TDD 9.4,
	// 9.5). Short by design: the hook is a fire-and-forget desktop notification
	// trigger, not a task the run should wait long on, and a slow/hung hook
	// must not meaningfully delay the next scheduled run.
	DefaultNotifyTimeout = 10 * time.Second

	// DefaultProseDiffTimeout bounds one Prose Diff Checker call (TDD 9.13).
	// The call is a short batch answered in one line, so it is far tighter than
	// a classification call.
	DefaultProseDiffTimeout = 60 * time.Second

	// DefaultProseDiffKiroModel is the Prose Diff Checker's model when its slot
	// resolves to the kiro provider and GSB_PROSE_DIFF_MODEL is unset (TDD 9.13):
	// a small, cheap model, since the verdict is one word per item.
	DefaultProseDiffKiroModel = "claude-haiku-4.5"

	// ProseDiffKiroProvider names the provider whose checker model defaults to
	// DefaultProseDiffKiroModel.
	ProseDiffKiroProvider = "kiro"

	// StoreFileName / OutputFileName are the artifact filenames. They are fixed,
	// not configurable: the *location* is the operator's choice (see
	// DefaultStorePath / DefaultOutputPath and the path overrides), while the
	// names identify the tool's own artifacts and gain nothing from varying.
	StoreFileName  = "prs.pr.yaml"
	OutputFileName = "GSB-SlashBoard.md"
)

// DefaultStorePath and DefaultOutputPath are the local artifact paths, resolved
// per platform under the host's conventional per-user application-data directory
// (XDG on Linux, Application Support on macOS). They are functions rather than
// constants because the location depends on the running host.
//
// The platform knowledge itself lives in the schedule package — the codebase's
// platform seam — so this package stays free of OS branching (TECH: the core is
// platform-independent).
func DefaultStorePath() string {
	return filepath.Join(schedule.UserDataDir(), StoreFileName)
}

// StorePathFromEnv resolves the store path from the environment alone:
// GSB_STORE_PATH, else GSB_DATA_DIR joined with the store file name, else the
// platform default. The pipeline and the standalone --pin/--unpin mutations
// (which load no full config) both resolve through it, so the two can never
// disagree about which store they act on.
func StorePathFromEnv(getenv func(string) string) string {
	if v := getenv(EnvStorePath); v != "" {
		return v
	}
	if v := getenv(EnvDataDir); v != "" {
		return filepath.Join(v, StoreFileName)
	}
	return DefaultStorePath()
}

// DefaultOutputPath returns the default rendered-document path.
func DefaultOutputPath() string {
	return filepath.Join(schedule.UserDataDir(), OutputFileName)
}

// Environment variable names (no magic strings in logic).
const (
	EnvGitHubToken             = "GITHUB_TOKEN"
	EnvProvider                = "GSB_PROVIDER"
	EnvProviderModel           = "GSB_PROVIDER_MODEL"
	EnvProviderTimeout         = "GSB_PROVIDER_TIMEOUT"
	EnvFallbackProvider        = "GSB_FALLBACK_PROVIDER"
	EnvFallbackProviderModel   = "GSB_FALLBACK_PROVIDER_MODEL"
	EnvFallbackProviderTimeout = "GSB_FALLBACK_PROVIDER_TIMEOUT"
	EnvDataDir                 = "GSB_DATA_DIR"
	EnvStorePath               = "GSB_STORE_PATH"
	EnvOutputPath              = "GSB_OUTPUT_PATH"
	EnvStaleAgeThreshold       = "GSB_STALE_AGE_THRESHOLD"
	EnvIssueStaleAgeThreshold  = "GSB_ISSUE_STALE_AGE_THRESHOLD"
	EnvClassifyFloorNotes      = "GSB_CLASSIFY_FLOOR_NOTES"
	EnvIncludeTerminal         = "GSB_INCLUDE_TERMINAL"
	EnvNotifyHook              = "GSB_NOTIFY_HOOK"
	EnvNotifyTimeout           = "GSB_NOTIFY_TIMEOUT"
	EnvProseDiffProvider       = "GSB_PROSE_DIFF_PROVIDER"
	EnvProseDiffModel          = "GSB_PROSE_DIFF_MODEL"
	EnvProseDiffTimeout        = "GSB_PROSE_DIFF_TIMEOUT"
	EnvPRRevisitFactor         = "GSB_PR_REVISIT_FACTOR"
	EnvPRRevisitMin            = "GSB_PR_REVISIT_MIN"
	EnvSubmitterRevisitMax     = "GSB_SUBMITTER_REVISIT_MAX"
	EnvReviewerRevisitMax      = "GSB_REVIEWER_REVISIT_MAX"
	EnvIssueRevisitFactor      = "GSB_ISSUE_REVISIT_FACTOR"
	EnvIssueRevisitMin         = "GSB_ISSUE_REVISIT_MIN"
	EnvIssueRevisitMax         = "GSB_ISSUE_REVISIT_MAX"
	EnvGraphQLSearch           = "GSB_GRAPHQL_SEARCH"
	EnvGraphQLBatchSize        = "GSB_GRAPHQL_BATCH_SIZE"
	EnvPRCrawlCap              = "GSB_PR_CRAWL_CAP"
	EnvIssueCrawlCap           = "GSB_ISSUE_CRAWL_CAP"
	EnvCrawlReserveShare       = "GSB_CRAWL_RESERVE_SHARE"
)

// Config is the validated runtime configuration for one invocation.
type Config struct {
	// GitHubToken is read from the environment and never stored (TECH). It is
	// carried in memory only for the duration of the run.
	GitHubToken string

	// Provider selects the primary LLM backend by name (e.g. "kiro", "ollama").
	// Model selects the model within that name's fixed kind (TDD 6.11, 6.12) —
	// there is no ProviderKind or raw-command field: the invocation kind is
	// derived solely from Provider's name (provider.KindForName), and the
	// harness/subprocess shape is fixed per name, parameterized only by Model.
	Provider string
	Model    string

	// FallbackProvider and FallbackModel describe the fallback slot, built
	// through the identical construction path as the primary (TDD 6.12).
	// FallbackProvider empty means no fallback is configured — the current
	// unverified-after-exhaustion behavior is unchanged (TDD 6.13).
	FallbackProvider string
	FallbackModel    string

	ProviderTimeout time.Duration
	// FallbackProviderTimeout bounds a fallback call independently of the
	// primary's own ProviderTimeout (TDD 6.17) — see DefaultFallbackProviderTimeout
	// for why the two must not share one value.
	FallbackProviderTimeout time.Duration

	// ProviderReadyTimeout bounds startup of a session-kind harness. Applies to
	// whichever slot (primary or fallback) is session kind by name.
	// ProviderIdleSettle is the quiet window that confirms a session response
	// is complete.
	ProviderReadyTimeout time.Duration
	ProviderIdleSettle   time.Duration

	CompanionWordsMin int
	CompanionWordsMax int
	LLMRetryCap       int
	StaleAgeThreshold time.Duration
	// IssueStaleAgeThreshold is the issue counterpart of StaleAgeThreshold and
	// is independently configurable, because issues legitimately sit idle far
	// longer than PRs without being abandoned (TDD 8.5).
	IssueStaleAgeThreshold time.Duration
	ClassifyWorkers        int

	// GitHubRateLimitRetries, GitHubRateLimitMaxWait and GitHubRequestSpacing
	// govern how acquisition survives GitHub throttling (TDD 1.7).
	GitHubRateLimitRetries int
	GitHubRateLimitMaxWait time.Duration
	GitHubRequestSpacing   time.Duration
	// GitHubTransientBackoff is the first backoff for transient failures.
	GitHubTransientBackoff time.Duration

	// GitHubIncompleteSearchRetries and GitHubIncompleteSearchPause govern
	// re-asking an incomplete search page (TDD 1.2a). Retries 0 = no retry.
	GitHubIncompleteSearchRetries int
	GitHubIncompleteSearchPause   time.Duration

	// SkipFloorNotes, when true, skips the provider call for immutable-floor
	// PRs (merged, closed-unmerged): their bucket is a hard fact, so the model
	// is consulted only for a cosmetic companion and (for closed) a sub-reason.
	// Skipping trades those for run time (see DefaultClassifySkipFloorNotes).
	SkipFloorNotes bool

	// IncludeTerminal, when true, forces a full GitHub crawl even for PRs the
	// store already records as merged or closed. By default (false) such PRs are
	// skipped during acquisition — their judged result is already cached in the
	// store and a terminal PR will not change — so no GitHub calls are spent
	// re-crawling them. Set for a one-off deliberate deep run.
	IncludeTerminal bool

	StorePath  string
	OutputPath string

	// The revisit schedule: a live item with no activity since its last crawl
	// is re-crawled at most every clamp(factor × idle age, min, max). PRs share
	// a factor and minimum, with a maximum per role; issues have their own.
	// A factor of 0 turns the schedule off for that entity.
	PRRevisitFactor     float64
	PRRevisitMin        time.Duration
	SubmitterRevisitMax time.Duration
	ReviewerRevisitMax  time.Duration
	IssueRevisitFactor  float64
	IssueRevisitMin     time.Duration
	IssueRevisitMax     time.Duration

	// GraphQLSearch runs the searches through GraphQL; GraphQLBatchSize is
	// how many due items one batched GraphQL read fetches (0 = REST reads).
	GraphQLSearch    bool
	GraphQLBatchSize int

	// PRCrawlCap and IssueCrawlCap bound how many due items one run crawls
	// (0 = no cap); CrawlReserveShare of each cap goes to the most overdue.
	PRCrawlCap        int
	IssueCrawlCap     int
	CrawlReserveShare float64

	// NotifyHook, when non-empty, is a shell command the tool writes a JSON
	// change payload to on stdin after a run in which at least one open PR or
	// issue required a fresh provider judgment (TDD 9.1, 9.4). Empty (the
	// default) leaves the notification mechanism entirely inert — no process is
	// spawned, no summary is requested (TDD 9.4).
	NotifyHook string
	// NotifyTimeout bounds how long the hook command is given to exit (TDD 9.4,
	// 9.5). Exceeding it, a non-zero exit, or a failure to start are all
	// logged and non-fatal to the run.
	NotifyTimeout time.Duration

	// ProseDiffProvider and ProseDiffModel describe the Prose Diff Checker's own
	// provider slot (TDD 9.13), built through the same path as the primary and
	// fallback slots. Empty values mean "use the default": see ProseDiffSlot.
	ProseDiffProvider string
	ProseDiffModel    string
	// ProseDiffTimeout bounds one Prose Diff Checker call, independently of the
	// primary's and the fallback's timeouts (TDD 9.13). Its fallback call is
	// bounded by three times this value (TDD 9.14).
	ProseDiffTimeout time.Duration
}

// ProseDiffSlot resolves the Prose Diff Checker's provider name and model
// (TDD 9.13): the name defaults to the primary's, and the model defaults to a
// small cheap one for kiro and to the provider's own default (empty) otherwise.
func (c Config) ProseDiffSlot() (name, model string) {
	name = c.ProseDiffProvider
	if name == "" {
		name = c.Provider
	}
	model = c.ProseDiffModel
	if model == "" && name == ProseDiffKiroProvider {
		model = DefaultProseDiffKiroModel
	}
	return name, model
}

// Default returns a Config populated with the default constants. The GitHub
// token and any environment overrides are layered on by Load.
func Default() Config {
	return Config{
		Provider:               DefaultProvider,
		Model:                  DefaultProviderModel,
		ProviderTimeout:        DefaultProviderTimeout,
		ProviderReadyTimeout:   DefaultProviderReadyTimeout,
		ProviderIdleSettle:     DefaultProviderIdleSettle,
		CompanionWordsMin:      DefaultCompanionWordsMin,
		CompanionWordsMax:      DefaultCompanionWordsMax,
		LLMRetryCap:            DefaultLLMRetryCap,
		StaleAgeThreshold:      DefaultStaleAgeThreshold,
		IssueStaleAgeThreshold: DefaultIssueStaleAgeThreshold,
		ClassifyWorkers:        DefaultClassifyWorkers,
		GitHubRateLimitRetries: DefaultGitHubRateLimitRetries,
		GitHubRateLimitMaxWait: DefaultGitHubRateLimitMaxWait,
		GitHubRequestSpacing:   DefaultGitHubRequestSpacing,
		GitHubTransientBackoff: DefaultGitHubTransientBackoff,

		GitHubIncompleteSearchRetries: DefaultGitHubIncompleteSearchRetries,
		GitHubIncompleteSearchPause:   DefaultGitHubIncompleteSearchPause,
		SkipFloorNotes:                DefaultClassifySkipFloorNotes,
		StorePath:                     DefaultStorePath(),
		OutputPath:                    DefaultOutputPath(),
		NotifyTimeout:                 DefaultNotifyTimeout,
		FallbackProviderTimeout:       DefaultFallbackProviderTimeout,
		ProseDiffTimeout:              DefaultProseDiffTimeout,
		PRRevisitFactor:               DefaultRevisitFactor,
		PRRevisitMin:                  DefaultRevisitMin,
		SubmitterRevisitMax:           DefaultSubmitterRevisitMax,
		ReviewerRevisitMax:            DefaultReviewerRevisitMax,
		IssueRevisitFactor:            DefaultRevisitFactor,
		IssueRevisitMin:               DefaultRevisitMin,
		IssueRevisitMax:               DefaultIssueRevisitMax,
		GraphQLSearch:                 DefaultGraphQLSearch,
		GraphQLBatchSize:              DefaultGraphQLBatchSize,
		PRCrawlCap:                    DefaultCrawlCap,
		IssueCrawlCap:                 DefaultCrawlCap,
		CrawlReserveShare:             DefaultCrawlReserveShare,
	}
}

// Load builds a Config from defaults, then applies environment overrides, then
// validates. The GitHub token is required. getenv is injectable for testing;
// pass os.Getenv in production (see LoadFromEnv).
func Load(getenv func(string) string) (Config, error) {
	c := Default()

	c.GitHubToken = getenv(EnvGitHubToken)

	if v := getenv(EnvProvider); v != "" {
		c.Provider = v
	}
	if v := getenv(EnvProviderModel); v != "" {
		c.Model = v
	}
	if v := getenv(EnvProviderTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid duration %q: %w", EnvProviderTimeout, v, err)
		}
		c.ProviderTimeout = d
	}
	if v := getenv(EnvFallbackProvider); v != "" {
		c.FallbackProvider = v
	}
	if v := getenv(EnvFallbackProviderModel); v != "" {
		c.FallbackModel = v
	}
	if v := getenv(EnvFallbackProviderTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid duration %q: %w", EnvFallbackProviderTimeout, v, err)
		}
		c.FallbackProviderTimeout = d
	}
	// The data directory relocates both artifacts at once; the individual path
	// overrides below still take precedence over it.
	c.StorePath = StorePathFromEnv(getenv)
	if v := getenv(EnvDataDir); v != "" {
		c.OutputPath = filepath.Join(v, OutputFileName)
	}
	if v := getenv(EnvOutputPath); v != "" {
		c.OutputPath = v
	}
	if v := getenv(EnvStaleAgeThreshold); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid duration %q: %w", EnvStaleAgeThreshold, v, err)
		}
		c.StaleAgeThreshold = d
	}
	if v := getenv(EnvIssueStaleAgeThreshold); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid duration %q: %w", EnvIssueStaleAgeThreshold, v, err)
		}
		c.IssueStaleAgeThreshold = d
	}
	if v := getenv(EnvClassifyFloorNotes); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid bool %q: %w", EnvClassifyFloorNotes, v, err)
		}
		// The env names the positive behavior (produce floor notes); the config
		// field names the skip, so invert.
		c.SkipFloorNotes = !b
	}
	if v := getenv(EnvGraphQLSearch); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid bool %q: %w", EnvGraphQLSearch, v, err)
		}
		c.GraphQLSearch = b
	}
	if v := getenv(EnvIncludeTerminal); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid bool %q: %w", EnvIncludeTerminal, v, err)
		}
		c.IncludeTerminal = b
	}
	if v := getenv(EnvNotifyHook); v != "" {
		c.NotifyHook = v
	}
	if v := getenv(EnvNotifyTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid duration %q: %w", EnvNotifyTimeout, v, err)
		}
		c.NotifyTimeout = d
	}
	if v := getenv(EnvProseDiffProvider); v != "" {
		c.ProseDiffProvider = v
	}
	if v := getenv(EnvProseDiffModel); v != "" {
		c.ProseDiffModel = v
	}
	if v := getenv(EnvProseDiffTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: invalid duration %q: %w", EnvProseDiffTimeout, v, err)
		}
		c.ProseDiffTimeout = d
	}

	for _, f := range []struct {
		env string
		dst *float64
	}{
		{EnvPRRevisitFactor, &c.PRRevisitFactor},
		{EnvIssueRevisitFactor, &c.IssueRevisitFactor},
		{EnvCrawlReserveShare, &c.CrawlReserveShare},
	} {
		if v := getenv(f.env); v != "" {
			x, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return Config{}, fmt.Errorf("%s: invalid number %q: %w", f.env, v, err)
			}
			*f.dst = x
		}
	}
	for _, f := range []struct {
		env string
		dst *time.Duration
	}{
		{EnvPRRevisitMin, &c.PRRevisitMin},
		{EnvSubmitterRevisitMax, &c.SubmitterRevisitMax},
		{EnvReviewerRevisitMax, &c.ReviewerRevisitMax},
		{EnvIssueRevisitMin, &c.IssueRevisitMin},
		{EnvIssueRevisitMax, &c.IssueRevisitMax},
	} {
		if v := getenv(f.env); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				return Config{}, fmt.Errorf("%s: invalid duration %q: %w", f.env, v, err)
			}
			*f.dst = d
		}
	}
	for _, f := range []struct {
		env string
		dst *int
	}{
		{EnvPRCrawlCap, &c.PRCrawlCap},
		{EnvIssueCrawlCap, &c.IssueCrawlCap},
		{EnvGraphQLBatchSize, &c.GraphQLBatchSize},
	} {
		if v := getenv(f.env); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return Config{}, fmt.Errorf("%s: invalid integer %q: %w", f.env, v, err)
			}
			*f.dst = n
		}
	}

	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// LoadFromEnv loads configuration from the process environment.
func LoadFromEnv() (Config, error) {
	return Load(os.Getenv)
}

// Validate checks the configuration is internally consistent and usable.
func (c Config) Validate() error {
	if c.GitHubToken == "" {
		return fmt.Errorf("%s is required", EnvGitHubToken)
	}
	if c.Provider == "" {
		return fmt.Errorf("provider selection is empty")
	}
	if c.ProviderReadyTimeout <= 0 {
		return fmt.Errorf("provider ready timeout must be positive, got %s", c.ProviderReadyTimeout)
	}
	if c.ProviderIdleSettle <= 0 {
		return fmt.Errorf("provider idle settle must be positive, got %s", c.ProviderIdleSettle)
	}
	if c.CompanionWordsMin < 1 {
		return fmt.Errorf("companion_words_min must be >= 1, got %d", c.CompanionWordsMin)
	}
	if c.CompanionWordsMax < c.CompanionWordsMin {
		return fmt.Errorf("companion_words_max (%d) must be >= companion_words_min (%d)",
			c.CompanionWordsMax, c.CompanionWordsMin)
	}
	if c.LLMRetryCap < 0 {
		return fmt.Errorf("llm_retry_cap must be >= 0, got %d", c.LLMRetryCap)
	}
	if c.GitHubRateLimitRetries < 0 {
		return fmt.Errorf("github rate-limit retries must be >= 0, got %d", c.GitHubRateLimitRetries)
	}
	if c.GitHubIncompleteSearchRetries < 0 || c.GitHubIncompleteSearchPause < 0 {
		return fmt.Errorf("github incomplete-search retries and pause must be >= 0")
	}
	if c.GitHubRateLimitMaxWait < 0 || c.GitHubRequestSpacing < 0 || c.GitHubTransientBackoff < 0 {
		return fmt.Errorf("github rate-limit max wait and request spacing must be >= 0")
	}
	if c.StaleAgeThreshold <= 0 {
		return fmt.Errorf("stale_age_threshold must be positive, got %s", c.StaleAgeThreshold)
	}
	if c.IssueStaleAgeThreshold <= 0 {
		return fmt.Errorf("issue_stale_age_threshold must be positive, got %s", c.IssueStaleAgeThreshold)
	}
	if c.ProviderTimeout <= 0 {
		return fmt.Errorf("provider timeout must be positive, got %s", c.ProviderTimeout)
	}
	if c.FallbackProviderTimeout <= 0 {
		return fmt.Errorf("fallback provider timeout must be positive, got %s", c.FallbackProviderTimeout)
	}
	if c.ProseDiffTimeout <= 0 {
		return fmt.Errorf("prose diff timeout must be positive, got %s", c.ProseDiffTimeout)
	}
	if c.ClassifyWorkers < 1 {
		return fmt.Errorf("classify workers must be >= 1, got %d", c.ClassifyWorkers)
	}
	if c.StorePath == "" {
		return fmt.Errorf("store path is empty")
	}
	if c.OutputPath == "" {
		return fmt.Errorf("output path is empty")
	}
	if c.PRRevisitFactor < 0 || c.IssueRevisitFactor < 0 {
		return fmt.Errorf("revisit factors must be >= 0")
	}
	if c.PRRevisitMin < 0 || c.IssueRevisitMin < 0 {
		return fmt.Errorf("revisit minimum intervals must be >= 0")
	}
	if c.SubmitterRevisitMax < c.PRRevisitMin || c.ReviewerRevisitMax < c.PRRevisitMin || c.IssueRevisitMax < c.IssueRevisitMin {
		return fmt.Errorf("each revisit maximum interval must be >= its minimum interval")
	}
	if c.GraphQLBatchSize < 0 || c.GraphQLBatchSize > MaxGraphQLBatchSize {
		return fmt.Errorf("graphql batch size must be between 0 and %d, got %d", MaxGraphQLBatchSize, c.GraphQLBatchSize)
	}
	if c.PRCrawlCap < 0 || c.IssueCrawlCap < 0 {
		return fmt.Errorf("crawl caps must be >= 0 (0 = no cap)")
	}
	if c.CrawlReserveShare < 0 || c.CrawlReserveShare > 1 {
		return fmt.Errorf("crawl reserve share must be between 0 and 1, got %v", c.CrawlReserveShare)
	}
	if c.NotifyHook != "" && c.NotifyTimeout <= 0 {
		return fmt.Errorf("notify timeout must be positive when a notify hook is configured, got %s", c.NotifyTimeout)
	}
	return nil
}

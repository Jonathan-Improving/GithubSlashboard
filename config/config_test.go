package config

import (
	"testing"
	"time"
)

func fakeEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.CompanionWordsMin != DefaultCompanionWordsMin || c.CompanionWordsMax != DefaultCompanionWordsMax {
		t.Errorf("word bounds = %d-%d", c.CompanionWordsMin, c.CompanionWordsMax)
	}
	if c.LLMRetryCap != DefaultLLMRetryCap {
		t.Errorf("retry cap = %d", c.LLMRetryCap)
	}
	if c.Provider != DefaultProvider {
		t.Errorf("provider = %q", c.Provider)
	}
}

func TestLoadRequiresToken(t *testing.T) {
	if _, err := Load(fakeEnv(map[string]string{})); err == nil {
		t.Error("Load without token should error")
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{
		EnvGitHubToken:       "tok",
		EnvProvider:          "grok",
		EnvStorePath:         "/tmp/s.yaml",
		EnvOutputPath:        "/tmp/o.md",
		EnvStaleAgeThreshold: "24h",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Provider != "grok" || c.StorePath != "/tmp/s.yaml" || c.OutputPath != "/tmp/o.md" {
		t.Errorf("overrides not applied: %+v", c)
	}
	if c.StaleAgeThreshold != 24*time.Hour {
		t.Errorf("stale threshold = %s", c.StaleAgeThreshold)
	}
}

func TestLoadBadDuration(t *testing.T) {
	if _, err := Load(fakeEnv(map[string]string{
		EnvGitHubToken:       "tok",
		EnvStaleAgeThreshold: "notaduration",
	})); err == nil {
		t.Error("bad duration should error")
	}
}

func TestProviderModelDefaultAndOverride(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Model != DefaultProviderModel {
		t.Errorf("default model = %q, want %q", c.Model, DefaultProviderModel)
	}

	c, err = Load(fakeEnv(map[string]string{
		EnvGitHubToken:   "tok",
		EnvProviderModel: "glm-4.7-flash",
	}))
	if err != nil {
		t.Fatalf("Load with model override: %v", err)
	}
	if c.Model != "glm-4.7-flash" {
		t.Errorf("model = %q, want glm-4.7-flash", c.Model)
	}
}

func TestFallbackProviderUnsetByDefault(t *testing.T) {
	// TDD 6.13: an unset fallback means today's exhaustion-to-unverified
	// behavior, unchanged.
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.FallbackProvider != "" || c.FallbackModel != "" {
		t.Errorf("fallback should default unset, got provider=%q model=%q", c.FallbackProvider, c.FallbackModel)
	}
}

func TestFallbackProviderOverride(t *testing.T) {
	// TDD 6.12: the fallback slot takes a name and model, symmetric with the
	// primary — the same two knobs, just under the GSB_FALLBACK_* names.
	c, err := Load(fakeEnv(map[string]string{
		EnvGitHubToken:           "tok",
		EnvFallbackProvider:      "ollama",
		EnvFallbackProviderModel: "glm-4.7-flash",
	}))
	if err != nil {
		t.Fatalf("Load with fallback: %v", err)
	}
	if c.FallbackProvider != "ollama" {
		t.Errorf("fallback provider = %q, want ollama", c.FallbackProvider)
	}
	if c.FallbackModel != "glm-4.7-flash" {
		t.Errorf("fallback model = %q, want glm-4.7-flash", c.FallbackModel)
	}
}

func TestFallbackProviderTimeoutDefaultAndOverride(t *testing.T) {
	// TDD 6.17: the fallback gets its own timeout, distinct from and by
	// default longer than the primary's.
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.FallbackProviderTimeout != DefaultFallbackProviderTimeout {
		t.Errorf("default fallback provider timeout = %s, want %s", c.FallbackProviderTimeout, DefaultFallbackProviderTimeout)
	}
	if c.FallbackProviderTimeout <= c.ProviderTimeout {
		t.Errorf("default fallback timeout (%s) should exceed the primary's (%s)", c.FallbackProviderTimeout, c.ProviderTimeout)
	}

	c, err = Load(fakeEnv(map[string]string{
		EnvGitHubToken:             "tok",
		EnvFallbackProviderTimeout: "5m",
	}))
	if err != nil {
		t.Fatalf("Load with fallback timeout override: %v", err)
	}
	if c.FallbackProviderTimeout != 5*time.Minute {
		t.Errorf("fallback provider timeout = %s, want 5m", c.FallbackProviderTimeout)
	}
}

func TestClassifyFloorNotesToggle(t *testing.T) {
	// Default: skip floor notes (fast).
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.SkipFloorNotes != DefaultClassifySkipFloorNotes {
		t.Errorf("SkipFloorNotes default = %v, want %v", c.SkipFloorNotes, DefaultClassifySkipFloorNotes)
	}
	// Env names the positive behavior (produce floor notes) -> SkipFloorNotes false.
	c, err = Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvClassifyFloorNotes: "true"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.SkipFloorNotes {
		t.Error("GSB_CLASSIFY_FLOOR_NOTES=true should set SkipFloorNotes=false")
	}
	// The opposite override: false means skip floor notes (favor run time).
	c, err = Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvClassifyFloorNotes: "false"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.SkipFloorNotes {
		t.Error("GSB_CLASSIFY_FLOOR_NOTES=false should set SkipFloorNotes=true")
	}
	if _, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvClassifyFloorNotes: "maybe"})); err == nil {
		t.Error("invalid bool should error")
	}
}

func TestIncludeTerminalToggle(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.IncludeTerminal {
		t.Error("IncludeTerminal should default false (skip terminal PRs)")
	}
	c, err = Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvIncludeTerminal: "true"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.IncludeTerminal {
		t.Error("GSB_INCLUDE_TERMINAL=true should set IncludeTerminal")
	}
	if _, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvIncludeTerminal: "nope"})); err == nil {
		t.Error("invalid bool should error")
	}
}

func TestValidate(t *testing.T) {
	c := Default()
	c.GitHubToken = "tok"
	if err := c.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	bad := c
	bad.CompanionWordsMax = 1
	bad.CompanionWordsMin = 5
	if err := bad.Validate(); err == nil {
		t.Error("max<min should error")
	}

	bad = c
	bad.StaleAgeThreshold = 0
	if err := bad.Validate(); err == nil {
		t.Error("zero stale threshold should error")
	}
}

func TestProseDiffDefaults(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	name, model := c.ProseDiffSlot()
	if name != DefaultProvider || model != DefaultProseDiffKiroModel {
		t.Errorf("slot = %q/%q, want the primary's name with the small kiro model (TDD 9.13)", name, model)
	}
	if c.ProseDiffTimeout != DefaultProseDiffTimeout {
		t.Errorf("timeout = %s, want %s", c.ProseDiffTimeout, DefaultProseDiffTimeout)
	}
}

func TestProseDiffOverrides(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{
		EnvGitHubToken:       "tok",
		EnvProseDiffProvider: "ollama",
		EnvProseDiffModel:    "tiny",
		EnvProseDiffTimeout:  "20s",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	name, model := c.ProseDiffSlot()
	if name != "ollama" || model != "tiny" || c.ProseDiffTimeout != 20*time.Second {
		t.Errorf("slot = %q/%q timeout = %s, want ollama/tiny and 20s", name, model, c.ProseDiffTimeout)
	}
}

func TestProseDiffNonKiroProviderUsesItsOwnDefaultModel(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvProseDiffProvider: "ollama"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, model := c.ProseDiffSlot(); model != "" {
		t.Errorf("model = %q, want empty (the provider's own default) for a non-kiro slot (TDD 9.13)", model)
	}
}

func TestProseDiffRejectsBadTimeout(t *testing.T) {
	if _, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvProseDiffTimeout: "soon"})); err == nil {
		t.Error("an unparseable GSB_PROSE_DIFF_TIMEOUT must be rejected")
	}
	if _, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvProseDiffTimeout: "0s"})); err == nil {
		t.Error("a non-positive GSB_PROSE_DIFF_TIMEOUT must be rejected")
	}
}

func TestProviderTimeoutDefaultAndOverride(t *testing.T) {
	// TDD 6.5: the primary's per-call bound is configurable, so a deployment
	// whose provider is a local model serving one request at a time can raise it.
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.ProviderTimeout != DefaultProviderTimeout {
		t.Errorf("default provider timeout = %s, want %s", c.ProviderTimeout, DefaultProviderTimeout)
	}

	c, err = Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvProviderTimeout: "4m"}))
	if err != nil {
		t.Fatalf("Load with provider timeout override: %v", err)
	}
	if c.ProviderTimeout != 4*time.Minute {
		t.Errorf("provider timeout = %s, want 4m", c.ProviderTimeout)
	}

	if _, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvProviderTimeout: "soon"})); err == nil {
		t.Error("an unparseable provider timeout should fail Load")
	}
}

func TestLoadDataDirRelocatesArtifactsButPathOverridesWin(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{
		EnvGitHubToken: "tok",
		EnvDataDir:     "/data/ghsb",
		EnvOutputPath:  "/elsewhere/o.md",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.StorePath != "/data/ghsb/"+StoreFileName {
		t.Errorf("store path = %q", c.StorePath)
	}
	if c.OutputPath != "/elsewhere/o.md" {
		t.Errorf("output path = %q, want explicit override", c.OutputPath)
	}
}

func TestLoadRevisitAndCapOverrides(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{
		EnvGitHubToken:        "tok",
		EnvPRRevisitFactor:    "0",
		EnvReviewerRevisitMax: "240h",
		EnvIssueRevisitMin:    "1h",
		EnvPRCrawlCap:         "60",
		EnvCrawlReserveShare:  "0.25",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.PRRevisitFactor != 0 || c.ReviewerRevisitMax != 240*time.Hour || c.IssueRevisitMin != time.Hour ||
		c.PRCrawlCap != 60 || c.CrawlReserveShare != 0.25 {
		t.Errorf("overrides not applied: %+v", c)
	}
	if c.IssueRevisitFactor != DefaultRevisitFactor || c.SubmitterRevisitMax != DefaultSubmitterRevisitMax || c.IssueCrawlCap != 0 {
		t.Errorf("defaults disturbed: %+v", c)
	}
}

func TestLoadRejectsBadRevisitSettings(t *testing.T) {
	for _, bad := range []map[string]string{
		{EnvPRRevisitFactor: "-1"},
		{EnvPRCrawlCap: "-1"},
		{EnvCrawlReserveShare: "1.5"},
		{EnvIssueRevisitMin: "2h", EnvIssueRevisitMax: "1h"},
		{EnvGraphQLBatchSize: "-1"},
		{EnvGraphQLBatchSize: "51"},
		{EnvGraphQLSearch: "maybe"},
	} {
		bad[EnvGitHubToken] = "tok"
		if _, err := Load(fakeEnv(bad)); err == nil {
			t.Errorf("%v should be rejected", bad)
		}
	}
}

func TestLoadGraphQLSettings(t *testing.T) {
	c, err := Load(fakeEnv(map[string]string{EnvGitHubToken: "tok"}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.GraphQLSearch || c.GraphQLBatchSize != DefaultGraphQLBatchSize {
		t.Errorf("defaults: search=%v batch=%d", c.GraphQLSearch, c.GraphQLBatchSize)
	}
	c, err = Load(fakeEnv(map[string]string{EnvGitHubToken: "tok", EnvGraphQLSearch: "false", EnvGraphQLBatchSize: "0"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.GraphQLSearch || c.GraphQLBatchSize != 0 {
		t.Errorf("overrides: search=%v batch=%d", c.GraphQLSearch, c.GraphQLBatchSize)
	}
}

func TestStorePathFromEnvPrecedence(t *testing.T) {
	if got := StorePathFromEnv(fakeEnv(map[string]string{EnvDataDir: "/d"})); got != "/d/"+StoreFileName {
		t.Errorf("data dir: got %q", got)
	}
	if got := StorePathFromEnv(fakeEnv(map[string]string{EnvDataDir: "/d", EnvStorePath: "/s.yaml"})); got != "/s.yaml" {
		t.Errorf("store path must win: got %q", got)
	}
	if got := StorePathFromEnv(fakeEnv(nil)); got != DefaultStorePath() {
		t.Errorf("default: got %q", got)
	}
}

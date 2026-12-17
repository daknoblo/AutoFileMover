package engine

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daknoblo/AutoFileMover/internal/config"
	"github.com/daknoblo/AutoFileMover/internal/foundry"
	"github.com/daknoblo/AutoFileMover/internal/store"
)

func aiTestEngine(t *testing.T, identity foundry.Identity) (*Engine, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(st, config.Config{MediaRoot: dir, Foundry: identity}, log), st
}

func TestAIClientUsesTheStoredEndpointWithoutFoundry(t *testing.T) {
	eng, _ := aiTestEngine(t, foundry.Identity{})
	if eng.Foundry().Enabled() {
		t.Fatal("Foundry mode must stay off without an identity")
	}
	settings := store.AppSettings{AIBaseURL: "https://api.openai.com/v1", AIModel: "gpt-4o-mini", AIAPIKey: "k"}
	client, err := eng.AIClient(t.Context(), settings)
	if err != nil || !client.Configured() {
		t.Fatalf("AIClient = %v, configured = %v", err, client.Configured())
	}
}

func TestManualModeSkipsTheTemperatureForKnownReasoningModels(t *testing.T) {
	eng, _ := aiTestEngine(t, foundry.Identity{})
	cases := map[string]bool{
		"gpt-6.3-astra":          true,
		"gpt-5.6-sol-2026-05-01": true,
		"gpt-4o-mini":            false,
		"custom-deployment-name": false,
	}
	for model, want := range cases {
		cfg, err := eng.aiConfig(t.Context(), store.AppSettings{AIBaseURL: "https://api.openai.com/v1", AIModel: model, AIAPIKey: "k"})
		if err != nil {
			t.Fatalf("aiConfig(%s): %v", model, err)
		}
		if cfg.Reasoning != want {
			t.Errorf("%s reasoning = %v, want %v", model, cfg.Reasoning, want)
		}
	}
}

func TestAIClientReportsAnUnavailableFoundryDiscovery(t *testing.T) {
	eng, st := aiTestEngine(t, foundry.Identity{ResourceID: "nonsense", TenantID: "x",
		ClientID: "y", ClientSecret: "z"})
	if !eng.Foundry().Enabled() {
		t.Fatal("a supplied identity must enable Foundry mode")
	}
	if _, err := eng.AIClient(t.Context(), store.AppSettings{AIModel: "gpt"}); err == nil {
		t.Fatal("an unusable identity must be reported instead of silently falling back")
	}

	// A failing discovery must not abort a scan: detection keeps working and
	// every candidate simply goes to manual review.
	sc, err := eng.newScanContext(t.Context())
	if err != nil {
		t.Fatalf("newScanContext: %v", err)
	}
	if sc.client == nil || sc.client.Configured() {
		t.Fatal("the scan must continue with an unconfigured AI client")
	}
	if _, err := st.ListLibraries(t.Context()); err != nil {
		t.Fatalf("store still usable: %v", err)
	}
}

func TestAIClientRequiresASelectedDeployment(t *testing.T) {
	eng, _ := aiTestEngine(t, foundry.Identity{ResourceID: "nonsense"})
	_, err := eng.AIClient(t.Context(), store.AppSettings{})
	if err == nil || !strings.Contains(err.Error(), "Cognitive Services") {
		t.Fatalf("err = %v; want the identity validation error", err)
	}
}

const (
	anchorEndpoint   = "https://anchor.openai.azure.com/openai/v1"
	neighbourV1      = "https://neighbour.services.ai.azure.com/openai/v1"
	secondNeighbourV = "https://second.openai.azure.com/openai/v1"
)

// groupSnapshot mirrors a resource group in which the anchor account holds no
// chat model: the usable deployments live in neighbouring accounts.
func groupSnapshot() foundry.Snapshot {
	return foundry.Snapshot{
		ResourceID: "/anchor-id",
		Accounts: []foundry.Account{
			{Name: "anchor", Endpoint: anchorEndpoint, Anchor: true,
				Deployments: []foundry.Deployment{{Name: "chat", Account: "anchor", ModelName: "gpt-4o"}}},
			{Name: "neighbour", Endpoint: neighbourV1, Deployments: []foundry.Deployment{
				{Name: "gpt-6.3-astra", Account: "neighbour", ModelName: "gpt-6.3-astra", Reasoning: true},
				{Name: "chat", Account: "neighbour", ModelName: "gpt-4o"},
				{Name: "shared", Account: "neighbour", ModelName: "gpt-4o"},
			}},
			{Name: "second", Endpoint: secondNeighbourV, Deployments: []foundry.Deployment{
				{Name: "shared", Account: "second", ModelName: "gpt-4o"},
				{Name: "only-second", Account: "second", ModelName: "o3-mini", Reasoning: true},
			}},
		},
	}
}

func TestFoundryConfigSendsTheRequestToTheAccountOfTheDeployment(t *testing.T) {
	snapshot := groupSnapshot()
	cases := []struct {
		name, account, selected, wantURL string
		wantReasoning                    bool
	}{
		{"deployment only in a neighbour", "neighbour", "gpt-6.3-astra", neighbourV1, true},
		{"same name on the anchor", "anchor", "chat", anchorEndpoint, false},
		{"same name in the neighbour", "neighbour", "chat", neighbourV1, false},
		{"same name in two other accounts", "second", "shared", secondNeighbourV, false},
		{"account name is case-insensitive", "NEIGHBOUR", "gpt-6.3-astra", neighbourV1, true},
		{"surrounding whitespace", " second ", "  only-second  ", secondNeighbourV, true},
		// A listing can be stale; the account is still known, so its endpoint is used.
		{"listed nowhere in a known account", "neighbour", "gpt-6-astra", neighbourV1, true},
		// A selection stored before accounts were tracked.
		{"legacy selection on the anchor", "", "chat", anchorEndpoint, false},
		{"legacy selection found by unique name", "", "gpt-6.3-astra", neighbourV1, true},
		{"legacy selection listed nowhere", "", "gpt-6-astra", anchorEndpoint, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := foundryConfig(snapshot, tc.account, tc.selected)
			if err != nil {
				t.Fatalf("foundryConfig: %v", err)
			}
			if cfg.Model != strings.TrimSpace(tc.selected) {
				t.Errorf("model = %q", cfg.Model)
			}
			if cfg.BaseURL != tc.wantURL {
				t.Errorf("base url = %q, want %q", cfg.BaseURL, tc.wantURL)
			}
			if cfg.Reasoning != tc.wantReasoning {
				t.Errorf("reasoning = %v, want %v", cfg.Reasoning, tc.wantReasoning)
			}
			if cfg.APIKey != "" || cfg.APIVersion != "" {
				t.Errorf("foundry mode must not carry a key or api version: %+v", cfg)
			}
		})
	}
}

func TestFoundryConfigRefusesAnUnknownOrAmbiguousAccount(t *testing.T) {
	snapshot := groupSnapshot()
	if _, err := foundryConfig(snapshot, "removed-account", "chat"); err == nil ||
		!strings.Contains(err.Error(), "removed-account") {
		t.Fatalf("err = %v; an account outside the group has no verified endpoint", err)
	}
	// "shared" exists in two neighbours and not on the anchor, so a selection
	// without an account cannot be attributed.
	if _, err := foundryConfig(snapshot, "", "shared"); err == nil ||
		!strings.Contains(err.Error(), "several") {
		t.Fatalf("err = %v; want the ambiguity hint", err)
	}
}

func TestFoundryConfigNeedsASelectionAndAnEndpoint(t *testing.T) {
	if _, err := foundryConfig(groupSnapshot(), "", "   "); err == nil ||
		!strings.Contains(err.Error(), "select") {
		t.Fatalf("err = %v; want the missing-selection hint", err)
	}
	// An empty discovery result leaves no endpoint to talk to, which must be
	// reported instead of producing a client with an empty base URL.
	if _, err := foundryConfig(foundry.Snapshot{}, "", "chat"); err == nil ||
		!strings.Contains(err.Error(), "endpoint") {
		t.Fatalf("err = %v; want the missing-endpoint hint", err)
	}
}

package management

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The Fable window caps the models whose canonical identity is Fable, not the models whose public
// ID happens to contain "fable": a unified alias backed by Fable has no such word in its name, and
// a model named like Fable but backed by Opus is not capped by it.
func TestModelCapacityFableWindowFollowsCanonicalIdentity(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	signals := claudeSignals(map[string]claudeTestWindow{
		"5h":    {0.1, time.Now().Add(3 * time.Hour)},
		"7d_oi": {0.9, time.Now().Add(72 * time.Hour)},
	})
	registerClaudeAuth(t, manager, "claude-a", false, time.Now(), signals)
	registry.GetGlobalRegistry().RegisterClient("claude-a", "claude", []*registry.ModelInfo{
		{ID: "cap-wire-claude-fable-5-2"},
		{ID: "cliproxy/cap-best"},                                              // unified alias of the Fable wire model
		{ID: "cap-fable-lookalike", MetadataModelID: "cap-wire-claude-opus-5"}, // Opus under a Fable-like name
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("claude-a") })
	h := newModelsHandler(manager, func(c *config.AllowancesConfig) { c.PlanOverrides = map[string]string{"claude-a": "pro"} })
	h.cfg.Routing.UnifiedModels = config.UnifiedModels{Enabled: true, Models: []config.UnifiedModel{{ID: "cap-best", Routes: []config.UnifiedModelRoute{
		{Provider: "claude", Source: "cap-wire-claude-fable-5-2", Model: "cap-wire-claude-fable-5-2", Plan: "included"},
	}}}}

	report := mustModels(t, h)
	for _, name := range []string{"cap-wire-claude-fable-5-2", "cliproxy/cap-best"} {
		if m := modelNamed(t, report, name); m.BindingWindow != "weekly_fable" || !closeTo(m.Units, 0.1) {
			t.Fatalf("%s must be capped by the Fable window: %+v", name, m)
		}
	}
	if m := modelNamed(t, report, "cap-fable-lookalike"); m.BindingWindow == "weekly_fable" || !closeTo(m.Units, 0.9) {
		t.Fatalf("a model backed by Opus must not take the Fable window: %+v", m)
	}
}

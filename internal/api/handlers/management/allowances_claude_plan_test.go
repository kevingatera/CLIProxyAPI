package management

import (
	"context"
	"testing"
	"time"

	"github.com/kevingatera/model-capacity/capacity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func claudePlanOf(t *testing.T, metadata map[string]any, overrides map[string]string) capacity.Account {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	metadata["access_token"] = "synthetic-access-token"
	a := &coreauth.Auth{ID: "claude-plan", FileName: "claude-plan.json", Provider: "claude", Status: coreauth.StatusActive, Metadata: metadata,
		Quota: coreauth.QuotaState{ObservedAt: time.Now(), Signals: claudeSignals(map[string]claudeTestWindow{"5h": {0.2, time.Now().Add(time.Hour)}})}}
	if _, err := manager.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Routing.Allowances.CollectorKey = "synthetic-collector-token-at-least-32-characters"
	cfg.Routing.Allowances.PlanOverrides = overrides
	h := &Handler{cfg: cfg, authManager: manager}
	snapshot, err := h.allowanceSnapshotFor(context.Background())
	if err != nil || len(snapshot.Accounts) != 1 {
		t.Fatalf("snapshot: %v %+v", err, snapshot)
	}
	return snapshot.Accounts[0]
}

func TestClaudeAccountPlan(t *testing.T) {
	for name, test := range map[string]struct {
		metadata  map[string]any
		overrides map[string]string
		want      string
	}{
		"tier names Max":            {map[string]any{"rate_limit_tier": "default_claude_max_5x"}, nil, "claude max"},
		"tier names Ultra":          {map[string]any{"rate_limit_tier": "default_claude_max_20x"}, nil, "claude ultra"},
		"tier names Pro":            {map[string]any{"rate_limit_tier": "default_claude_pro"}, nil, "claude pro"},
		"organization type only":    {map[string]any{"organization_type": "claude_max"}, nil, "claude max"},
		"tier outranks type":        {map[string]any{"organization_type": "claude_max", "rate_limit_tier": "default_claude_max_20x"}, nil, "claude ultra"},
		"no plan stays unknown":     {map[string]any{}, nil, "unknown"},
		"unrecognised tier unknown": {map[string]any{"rate_limit_tier": "some_future_tier"}, nil, "unknown"},
		"override beats profile":    {map[string]any{"rate_limit_tier": "default_claude_pro"}, map[string]string{"claude-plan": "Claude  Max"}, "claude max"},
		"override by file name":     {map[string]any{}, map[string]string{"claude-plan.json": "claude ultra"}, "claude ultra"},
		"malformed override ignored": {map[string]any{"rate_limit_tier": "default_claude_pro"}, map[string]string{"claude-plan": "<b>max</b>"},
			"claude pro"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := claudePlanOf(t, test.metadata, test.overrides).Plan; got != test.want {
				t.Fatalf("plan = %q, want %q", got, test.want)
			}
		})
	}
}

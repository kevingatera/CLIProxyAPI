package auth

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Open WebUI's cliproxy/terra-with-backup relies on this: the higher-priority route is
// tried first, and a 429 from it moves the same request to the lower-priority route.
func TestUnifiedBackupRouteTakesOverAfterRateLimit(t *testing.T) {
	m, goExec, paidExec, cfg := setupUnified(t)
	cfg.Routing.UnifiedModels.Models[0].Routes[0].Priority = 2
	cfg.Routing.UnifiedModels.Models[0].Routes[1].Priority = 1
	cfg.Routing.UnifiedModels.Models[0].Routes[1].Plan = "included"
	cfg.Routing.Policy = config.RoutingPolicy{Enabled: true, Fallback: config.RoutingFallbackPolicy{On: []string{"exhausted", "transport_error", "rate_limited"}}}
	m.SetConfig(cfg)
	providers := []string{"unified-go", "unified-paid"}
	req := executor.Request{Model: "cliproxy/unified-test"}

	if _, err := m.Execute(context.Background(), providers, req, executor.Options{}); err != nil {
		t.Fatal(err)
	}
	if len(goExec.models) != 1 || len(paidExec.models) != 0 {
		t.Fatalf("healthy primary not preferred: primary=%v backup=%v", goExec.models, paidExec.models)
	}

	goExec.fail = true
	if _, err := m.Execute(context.Background(), providers, req, executor.Options{}); err != nil {
		t.Fatalf("backup did not take over: %v", err)
	}
	if len(paidExec.models) != 1 || paidExec.models[0] != "paid-wire" {
		t.Fatalf("backup route not used with its own model: %v", paidExec.models)
	}
}

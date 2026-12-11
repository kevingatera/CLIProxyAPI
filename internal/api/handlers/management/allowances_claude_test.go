package management

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kevingatera/model-capacity/capacity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// claudeSignals builds the unified rate-limit snapshot Claude responses leave in Quota.Signals.
func claudeSignals(windows map[string]claudeTestWindow) map[string]string {
	signals := map[string]string{"Anthropic-Ratelimit-Unified-Status": "allowed"}
	for name, w := range windows {
		prefix := "Anthropic-Ratelimit-Unified-" + name + "-"
		signals[prefix+"Utilization"] = strconv.FormatFloat(w.utilization, 'f', -1, 64)
		signals[prefix+"Reset"] = strconv.FormatInt(w.reset.Unix(), 10)
		signals[prefix+"Status"] = "allowed"
	}
	return signals
}

type claudeTestWindow struct {
	utilization float64
	reset       time.Time
}

// registerClaudeAuth registers a Claude OAuth credential carrying secrets the collector must never emit.
func registerClaudeAuth(t *testing.T, manager *coreauth.Manager, id string, disabled bool, observedAt time.Time, signals map[string]string, models ...string) {
	t.Helper()
	a := &coreauth.Auth{ID: id, Provider: "claude", Disabled: disabled, Status: coreauth.StatusActive, Label: "person@example.com",
		Metadata: map[string]any{"access_token": "synthetic-access-token", "account_uuid": "synthetic-account-uuid", "organization_uuid": "synthetic-org-uuid",
			"organization_name": "Synthetic Org", "email": "person@example.com"},
		Quota: coreauth.QuotaState{ObservedAt: observedAt, Signals: signals}}
	if _, err := manager.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if len(models) > 0 {
		infos := make([]*registry.ModelInfo, len(models))
		for i, model := range models {
			infos[i] = &registry.ModelInfo{ID: model}
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", infos)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
}

func closeTo(got, want float64) bool { return math.Abs(got-want) < 1e-6 }

func TestCollectAllowancesReportsClaudeWindows(t *testing.T) {
	observed := time.Now().Add(-3 * time.Minute).UTC().Truncate(time.Second)
	reset5h := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	resetWeek := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second)
	manager := coreauth.NewManager(nil, nil, nil)
	registerClaudeAuth(t, manager, "claude-live", false, observed, claudeSignals(map[string]claudeTestWindow{
		"5h":    {0.3, reset5h},
		"7d":    {0.1, resetWeek},
		"7d_oi": {0.9, resetWeek},
	}), "claude-opus-5", "claude-fable-5-2")
	registerClaudeAuth(t, manager, "claude-idle", false, time.Time{}, nil)
	registerClaudeAuth(t, manager, "claude-off", true, observed, claudeSignals(map[string]claudeTestWindow{"5h": {0.3, reset5h}}))

	snapshot := collectAllowancesForTest(t, manager)
	if len(snapshot.Accounts) != 2 {
		t.Fatalf("want live and idle Claude accounts only, got %+v", snapshot.Accounts)
	}
	var live, idle capacity.Account
	for _, account := range snapshot.Accounts {
		if account.Provider != "claude" || account.Source != "cliproxy-claude" || strings.HasPrefix(account.ID, "claude-") {
			t.Fatalf("account not an opaque Claude entry: %+v", account)
		}
		if account.Status == "ok" {
			live = account
		} else {
			idle = account
		}
	}
	if len(idle.Report.Groups) != 0 {
		t.Fatalf("Claude credential without signals must not advertise allowance: %+v", idle)
	}
	if !live.ObservedAt.Equal(observed) || !live.ExpiresAt.Equal(observed.Add(15*time.Minute)) {
		t.Fatalf("lifetime must follow the signal time: observed %v expires %v", live.ObservedAt, live.ExpiresAt)
	}
	buckets := bucketsByWindow(t, live.Report.Groups[0].Buckets)
	if len(buckets) != 3 {
		t.Fatalf("buckets: %+v", buckets)
	}
	if b := buckets["fiveHour"]; b.Scope != "account" || !closeTo(b.RemainingFraction, 0.7) || b.ResetTime != reset5h.Format(time.RFC3339) {
		t.Fatalf("5h bucket: %+v", b)
	}
	if b := buckets["weekly"]; b.Scope != "account" || !closeTo(b.RemainingFraction, 0.9) || b.ResetTime != resetWeek.Format(time.RFC3339) {
		t.Fatalf("weekly bucket: %+v", b)
	}
	if b := buckets["weekly_fable"]; b.Scope != "model" || len(b.Models) != 1 || b.Models[0] != "claude-fable-5-2" || !closeTo(b.RemainingFraction, 0.1) {
		t.Fatalf("Fable weekly bucket must name only Fable models: %+v", b)
	}
}

// bucketsByWindow indexes buckets by window name, so a test does not depend on their order.
func bucketsByWindow(t *testing.T, buckets []capacity.Bucket) map[string]capacity.Bucket {
	t.Helper()
	byWindow := map[string]capacity.Bucket{}
	for _, b := range buckets {
		if _, dup := byWindow[b.Window]; dup {
			t.Fatalf("window %q reported twice: %+v", b.Window, buckets)
		}
		byWindow[b.Window] = b
	}
	return byWindow
}

// The collector's own Claude report is up to 15 minutes old, so it must not overwrite the
// quota observations unified routing already holds for that credential.
func TestObserveAllowanceSnapshotSkipsClaude(t *testing.T) {
	cfg := &config.Config{Routing: config.RoutingConfig{UnifiedModels: config.UnifiedModels{Enabled: true, Models: []config.UnifiedModel{{ID: "allow-claude-test", Routes: []config.UnifiedModelRoute{
		{Provider: "allow-claude-src", Source: "allow-claude-wire", Model: "allow-claude-wire", Plan: "included"},
	}}}}}}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	a := &coreauth.Auth{ID: "allow-claude", Provider: "allow-claude-src", Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: "allow-claude-wire"}, {ID: "cliproxy/allow-claude-test"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })

	now := time.Now()
	report := capacity.Report{Groups: []capacity.Group{{DisplayName: "Claude", Buckets: []capacity.Bucket{{Scope: "account", Window: "fiveHour", RemainingFraction: 0.5, ResetTime: now.Add(time.Hour).Format(time.RFC3339)}}}}}
	snapshot := capacity.Snapshot{Version: capacity.Version, GeneratedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	for _, listed := range manager.List() {
		listed.EnsureIndex()
		snapshot.Accounts = append(snapshot.Accounts, capacity.Account{ID: listed.Index, CredentialIndexes: []string{listed.Index}, Provider: "claude", Status: "ok", ObservedAt: now, ExpiresAt: now.Add(10 * time.Minute), Source: claudeAllowanceSource, AdapterVersion: "1", Report: report})
	}
	observeAllowanceSnapshot(manager, snapshot, now)
	for _, route := range manager.UnifiedRoutes("cliproxy/allow-claude-test", now) {
		if route.QuotaKnown {
			t.Fatalf("route took the collector's Claude report: %+v", route)
		}
	}
}

// A rejected window with no utilization figure must read as spent, not as spare quota.
func TestCollectAllowancesClaudeRejectedWindowIsEmpty(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	signals := map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
		"Anthropic-Ratelimit-Unified-5h-Reset":  strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
	}
	registerClaudeAuth(t, manager, "claude-blocked", false, time.Now(), signals)
	snapshot := collectAllowancesForTest(t, manager)
	if len(snapshot.Accounts) != 1 || snapshot.Accounts[0].Status != "ok" {
		t.Fatalf("accounts: %+v", snapshot.Accounts)
	}
	b := bucketsByWindow(t, snapshot.Accounts[0].Report.Groups[0].Buckets)
	if fiveHour, ok := b["fiveHour"]; len(b) != 1 || !ok || fiveHour.RemainingFraction != 0 {
		t.Fatalf("rejected window advertises room: %+v", b)
	}
}

package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kevingatera/model-capacity/capacity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func collectAllowancesForTest(t *testing.T, manager *coreauth.Manager) capacity.Snapshot {
	t.Helper()
	key := "synthetic-collector-token-at-least-32-characters"
	cfg := &config.Config{}
	cfg.Routing.Allowances.CollectorKey = key
	h := &Handler{cfg: cfg, authManager: manager}
	router := gin.New()
	router.GET("/capacity/v1/collect", h.CollectAllowances)
	r := httptest.NewRequest(http.MethodGet, "/capacity/v1/collect", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	for _, secret := range []string{"synthetic-access-token", "synthetic-account-id", "person@example.com"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("collector output leaked %q", secret)
		}
	}
	var snapshot capacity.Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if err := snapshot.Validate(time.Now()); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
	return snapshot
}

func registerCodexAuth(t *testing.T, manager *coreauth.Manager, id string, disabled bool) {
	t.Helper()
	a := &coreauth.Auth{ID: id, Provider: "codex", Disabled: disabled, Status: coreauth.StatusActive, Label: "person@example.com",
		Metadata: map[string]any{"access_token": "synthetic-access-token", "account_id": "synthetic-account-id", "email": "person@example.com"}}
	if _, err := manager.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func TestCollectAllowancesReportsCodexWindows(t *testing.T) {
	reset5h := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	resetWeek := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second)
	original := codexAllowanceProbe
	t.Cleanup(func() { codexAllowanceProbe = original })
	var probedMu sync.Mutex
	probed := map[string]bool{}
	codexAllowanceProbe = func(ctx context.Context, _ *http.Client, a *coreauth.Auth) (coreauth.CodexUsageReport, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("probe has no deadline")
		}
		probedMu.Lock()
		probed[a.ID] = true
		probedMu.Unlock()
		switch a.ID {
		case "codex-team":
			return coreauth.CodexUsageReport{PlanType: "Team", Windows: []coreauth.CodexUsageWindow{
				{UsedPercent: 25, WindowSeconds: 18000, ResetAt: reset5h},
				{UsedPercent: 140, WindowSeconds: 604800, ResetAt: resetWeek},
			}}, nil
		case "codex-plus":
			// Some plans have only a weekly window, and it arrives as the primary one.
			return coreauth.CodexUsageReport{PlanType: "plus", Windows: []coreauth.CodexUsageWindow{
				{UsedPercent: 60, WindowSeconds: 604800, ResetAt: resetWeek},
			}}, nil
		default:
			return coreauth.CodexUsageReport{}, errors.New("codex usage: status 401")
		}
	}
	manager := coreauth.NewManager(nil, nil, nil)
	registerCodexAuth(t, manager, "codex-team", false)
	registerCodexAuth(t, manager, "codex-plus", false)
	registerCodexAuth(t, manager, "codex-broken", false)
	registerCodexAuth(t, manager, "codex-off", true)

	snapshot := collectAllowancesForTest(t, manager)
	if probed["codex-off"] {
		t.Fatal("disabled credential was probed")
	}
	if len(snapshot.Accounts) != 3 {
		t.Fatalf("want 3 accounts, got %+v", snapshot.Accounts)
	}
	byPlan := map[string]capacity.Account{}
	for _, account := range snapshot.Accounts {
		if account.Provider != "codex" || strings.HasPrefix(account.ID, "codex-") {
			t.Fatalf("account not opaque codex: %+v", account)
		}
		byPlan[account.Plan] = account
	}
	broken := byPlan[""]
	if broken.Status != "unavailable" || len(broken.Report.Groups) != 0 {
		t.Fatalf("probe failure must be unavailable without allowance: %+v", broken)
	}
	team := byPlan["team"]
	if team.Status != "ok" || len(team.Report.Groups) != 1 || team.Report.Groups[0].DisplayName != "Codex team" {
		t.Fatalf("team report: %+v", team)
	}
	buckets := team.Report.Groups[0].Buckets
	if len(buckets) != 2 || buckets[0].Window != "fiveHour" || buckets[0].RemainingFraction != 0.75 || buckets[0].Scope != "account" ||
		buckets[0].ResetTime != reset5h.Format(time.RFC3339) || buckets[1].Window != "weekly" || buckets[1].RemainingFraction != 0 {
		t.Fatalf("team buckets: %+v", buckets)
	}
	plus := byPlan["plus"].Report.Groups[0].Buckets
	if len(plus) != 1 || plus[0].Window != "weekly" || plus[0].RemainingFraction != 0.4 || plus[0].ResetTime != resetWeek.Format(time.RFC3339) {
		t.Fatalf("plus buckets: %+v", plus)
	}
}

func TestCodexWindowName(t *testing.T) {
	for seconds, want := range map[int64]string{18000: "fiveHour", 21600: "fiveHour", 604800: "weekly", 86400: "86400s", 2592000: "2592000s"} {
		if got := codexWindowName(seconds); got != want {
			t.Fatalf("codexWindowName(%d) = %q, want %q", seconds, got, want)
		}
	}
}

// The service snapshot must not replace Codex routing's own live observations.
func TestObserveAllowanceSnapshotSkipsCodex(t *testing.T) {
	cfg := &config.Config{Routing: config.RoutingConfig{UnifiedModels: config.UnifiedModels{Enabled: true, Models: []config.UnifiedModel{{ID: "allow-test", Routes: []config.UnifiedModelRoute{
		{Provider: "codex", Source: "allow-codex-wire", Model: "allow-codex-wire", Plan: "included"},
		{Provider: "allow-other", Source: "allow-other-wire", Model: "allow-other-wire", Plan: "included"},
	}}}}}}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	for _, a := range []*coreauth.Auth{{ID: "allow-codex", Provider: "codex", Status: coreauth.StatusActive}, {ID: "allow-other", Provider: "allow-other", Status: coreauth.StatusActive}} {
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: a.ID + "-wire"}, {ID: "cliproxy/allow-test"}})
		id := a.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	now := time.Now()
	report := capacity.Report{Groups: []capacity.Group{{DisplayName: "plan", Buckets: []capacity.Bucket{{Scope: "account", Window: "weekly", RemainingFraction: 0.5, ResetTime: now.Add(time.Hour).Format(time.RFC3339)}}}}}
	snapshot := capacity.Snapshot{Version: capacity.Version, GeneratedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	for _, a := range manager.List() {
		a.EnsureIndex()
		source := "cliproxy-plugin"
		if a.Provider == "codex" {
			source = codexAllowanceSource
		}
		snapshot.Accounts = append(snapshot.Accounts, capacity.Account{ID: a.Index, CredentialIndexes: []string{a.Index}, Provider: a.Provider, Status: "ok", ObservedAt: now, ExpiresAt: now.Add(10 * time.Minute), Source: source, AdapterVersion: "1", Report: report})
	}
	observeAllowanceSnapshot(manager, snapshot, now)
	routes := manager.UnifiedRoutes("cliproxy/allow-test", now)
	if len(routes) != 2 {
		t.Fatalf("routes: %+v", routes)
	}
	for _, route := range routes {
		if route.AuthID == "allow-codex" && route.QuotaKnown {
			t.Fatalf("codex route took the service snapshot: %+v", route)
		}
		if route.AuthID == "allow-other" && !route.QuotaKnown {
			t.Fatalf("non-codex route lost the service snapshot: %+v", route)
		}
	}
}

func TestCollectAllowancesCodexBlockPlanAndParallelProbes(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	original := codexAllowanceProbe
	t.Cleanup(func() { codexAllowanceProbe = original })
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	codexAllowanceProbe = func(ctx context.Context, _ *http.Client, a *coreauth.Auth) (coreauth.CodexUsageReport, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return coreauth.CodexUsageReport{}, ctx.Err()
		}
		windows := []coreauth.CodexUsageWindow{{UsedPercent: 80, WindowSeconds: 18000, ResetAt: reset}}
		if a.ID == "codex-blocked" {
			return coreauth.CodexUsageReport{PlanType: "Team", LimitReached: true, Windows: windows}, nil
		}
		return coreauth.CodexUsageReport{PlanType: "<b>pro</b>", Windows: windows}, nil
	}
	go func() {
		// Both probes must be in flight at once before either may finish.
		<-started
		<-started
		close(release)
	}()
	manager := coreauth.NewManager(nil, nil, nil)
	registerCodexAuth(t, manager, "codex-blocked", false)
	registerCodexAuth(t, manager, "codex-odd-plan", false)
	snapshot := collectAllowancesForTest(t, manager)
	plans := map[string]capacity.Bucket{}
	for _, account := range snapshot.Accounts {
		if account.Source != codexAllowanceSource || account.Status != "ok" {
			t.Fatalf("account: %+v", account)
		}
		plans[account.Plan] = account.Report.Groups[0].Buckets[0]
	}
	if b, ok := plans["team"]; !ok || b.RemainingFraction != 0 || b.ResetTime != reset.Format(time.RFC3339) {
		t.Fatalf("blocked account advertises room: %+v", plans)
	}
	if b, ok := plans["unknown"]; !ok || b.RemainingFraction < 0.19 || b.RemainingFraction > 0.21 {
		t.Fatalf("unexpected plan label passed through: %+v", plans)
	}
}

func TestCollectAllowancesCanceledCallerIsNotCached(t *testing.T) {
	original := codexAllowanceProbe
	t.Cleanup(func() { codexAllowanceProbe = original })
	ctx, cancel := context.WithCancel(context.Background())
	codexAllowanceProbe = func(probeCtx context.Context, _ *http.Client, _ *coreauth.Auth) (coreauth.CodexUsageReport, error) {
		cancel()
		<-probeCtx.Done()
		return coreauth.CodexUsageReport{}, probeCtx.Err()
	}
	manager := coreauth.NewManager(nil, nil, nil)
	registerCodexAuth(t, manager, "codex-team", false)
	key := "synthetic-collector-token-at-least-32-characters"
	cfg := &config.Config{}
	cfg.Routing.Allowances.CollectorKey = key
	h := &Handler{cfg: cfg, authManager: manager}
	router := gin.New()
	router.GET("/capacity/v1/collect", h.CollectAllowances)
	r := httptest.NewRequest(http.MethodGet, "/capacity/v1/collect", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+key)
	router.ServeHTTP(httptest.NewRecorder(), r)
	if h.allowanceSnapshot != nil {
		t.Fatal("snapshot from a canceled collection was cached")
	}
}

// A Codex API key is not probed and keeps the plugin path (none here, so it is not reported).
func TestCollectAllowancesSkipsCodexAPIKey(t *testing.T) {
	original := codexAllowanceProbe
	t.Cleanup(func() { codexAllowanceProbe = original })
	codexAllowanceProbe = func(context.Context, *http.Client, *coreauth.Auth) (coreauth.CodexUsageReport, error) {
		t.Error("API-key credential was probed")
		return coreauth.CodexUsageReport{}, errors.New("unexpected")
	}
	manager := coreauth.NewManager(nil, nil, nil)
	a := &coreauth.Auth{ID: "codex-key", Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "synthetic-access-token"}}
	if _, err := manager.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if snapshot := collectAllowancesForTest(t, manager); len(snapshot.Accounts) != 0 {
		t.Fatalf("API-key credential reported: %+v", snapshot.Accounts)
	}
}

// Probes that outlive the Codex budget report unavailable instead of holding the collection.
func TestCollectAllowancesCodexBudget(t *testing.T) {
	originalProbe, originalBudget, originalTimeout := codexAllowanceProbe, codexAllowanceBudget, codexAllowanceTimeout
	t.Cleanup(func() {
		codexAllowanceProbe, codexAllowanceBudget, codexAllowanceTimeout = originalProbe, originalBudget, originalTimeout
	})
	codexAllowanceBudget, codexAllowanceTimeout = 200*time.Millisecond, time.Second
	codexAllowanceProbe = func(ctx context.Context, _ *http.Client, _ *coreauth.Auth) (coreauth.CodexUsageReport, error) {
		<-ctx.Done()
		return coreauth.CodexUsageReport{}, ctx.Err()
	}
	manager := coreauth.NewManager(nil, nil, nil)
	for _, id := range []string{"codex-1", "codex-2", "codex-3", "codex-4", "codex-5", "codex-6"} {
		registerCodexAuth(t, manager, id, false)
	}
	start := time.Now()
	snapshot := collectAllowancesForTest(t, manager)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("collection took %v", elapsed)
	}
	if len(snapshot.Accounts) != 6 {
		t.Fatalf("accounts: %+v", snapshot.Accounts)
	}
	for _, account := range snapshot.Accounts {
		if account.Status != "unavailable" {
			t.Fatalf("slow probe advertised allowance: %+v", account)
		}
	}
}

// A collection that finishes after a newer one was cached returns and keeps the newer one.
func TestCollectAllowancesKeepsNewerSnapshot(t *testing.T) {
	original := codexAllowanceProbe
	t.Cleanup(func() { codexAllowanceProbe = original })
	key := "synthetic-collector-token-at-least-32-characters"
	cfg := &config.Config{}
	cfg.Routing.Allowances.CollectorKey = key
	manager := coreauth.NewManager(nil, nil, nil)
	registerCodexAuth(t, manager, "codex-team", false)
	h := &Handler{cfg: cfg, authManager: manager}
	newer := &capacity.Snapshot{Version: capacity.Version, GeneratedAt: time.Now().Add(time.Second).UTC(), ExpiresAt: time.Now().Add(10 * time.Minute).UTC(), Accounts: []capacity.Account{}}
	codexAllowanceProbe = func(context.Context, *http.Client, *coreauth.Auth) (coreauth.CodexUsageReport, error) {
		h.allowanceMu.Lock()
		h.allowanceSnapshot = newer
		h.allowanceMu.Unlock()
		return coreauth.CodexUsageReport{}, errors.New("codex usage: status 500")
	}
	router := gin.New()
	router.GET("/capacity/v1/collect", h.CollectAllowances)
	r := httptest.NewRequest(http.MethodGet, "/capacity/v1/collect", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	var got capacity.Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if h.allowanceSnapshot != newer || len(got.Accounts) != 0 {
		t.Fatalf("older collection replaced the newer snapshot: %+v", got)
	}
}

package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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
	for _, secret := range []string{"synthetic-access-token", "synthetic-account-id", "person@example.com", "synthetic-account-uuid", "synthetic-org-uuid", "Synthetic Org"} {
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
	codexAllowanceProbe = func(ctx context.Context, a *coreauth.Auth, _ string) (coreauth.CodexUsageReport, error) {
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
	buckets := bucketsByWindow(t, team.Report.Groups[0].Buckets)
	fiveHour, weekly := buckets["fiveHour"], buckets["weekly"]
	if len(buckets) != 2 || fiveHour.RemainingFraction != 0.75 || fiveHour.Scope != "account" ||
		fiveHour.ResetTime != reset5h.Format(time.RFC3339) || weekly.RemainingFraction != 0 {
		t.Fatalf("team buckets: %+v", buckets)
	}
	plus := bucketsByWindow(t, byPlan["plus"].Report.Groups[0].Buckets)
	if len(plus) != 1 || plus["weekly"].RemainingFraction != 0.4 || plus["weekly"].ResetTime != resetWeek.Format(time.RFC3339) {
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
	codexAllowanceProbe = func(ctx context.Context, a *coreauth.Auth, _ string) (coreauth.CodexUsageReport, error) {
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

// A Codex API key is not probed and keeps the plugin path (none here, so it is not reported).
func TestCollectAllowancesSkipsCodexAPIKey(t *testing.T) {
	original := codexAllowanceProbe
	t.Cleanup(func() { codexAllowanceProbe = original })
	codexAllowanceProbe = func(context.Context, *coreauth.Auth, string) (coreauth.CodexUsageReport, error) {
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

// A slow account times out on its own; the others still report, and accounts that never
// got a turn before the collection budget ended report unavailable.
func TestCollectAllowancesSlowAccountDoesNotStarveOthers(t *testing.T) {
	originalProbe, originalBudget, originalTimeout, originalSlots := codexAllowanceProbe, allowanceCollectBudget, allowanceProbeTimeout, allowanceConcurrency
	t.Cleanup(func() {
		codexAllowanceProbe, allowanceCollectBudget, allowanceProbeTimeout, allowanceConcurrency = originalProbe, originalBudget, originalTimeout, originalSlots
	})
	allowanceCollectBudget, allowanceProbeTimeout, allowanceConcurrency = 2*time.Second, 100*time.Millisecond, 2
	codexAllowanceProbe = func(ctx context.Context, a *coreauth.Auth, _ string) (coreauth.CodexUsageReport, error) {
		if a.ID == "codex-slow" {
			<-ctx.Done()
			return coreauth.CodexUsageReport{}, ctx.Err()
		}
		return coreauth.CodexUsageReport{PlanType: "plus", Windows: []coreauth.CodexUsageWindow{{UsedPercent: 50, WindowSeconds: 604800, ResetAt: time.Now().Add(time.Hour)}}}, nil
	}
	manager := coreauth.NewManager(nil, nil, nil)
	for _, id := range []string{"codex-slow", "codex-a", "codex-b", "codex-c"} {
		registerCodexAuth(t, manager, id, false)
	}
	start := time.Now()
	snapshot := collectAllowancesForTest(t, manager)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("collection took %v", elapsed)
	}
	ok := 0
	for _, account := range snapshot.Accounts {
		if account.Status == "ok" {
			ok++
		}
	}
	if len(snapshot.Accounts) != 4 || ok != 3 {
		t.Fatalf("want 3 of 4 accounts ok: %+v", snapshot.Accounts)
	}

	// Budget exhausted: every probe blocks, so queued accounts never get a turn.
	allowanceCollectBudget, allowanceProbeTimeout, allowanceConcurrency = 150*time.Millisecond, time.Second, 1
	codexAllowanceProbe = func(ctx context.Context, _ *coreauth.Auth, _ string) (coreauth.CodexUsageReport, error) {
		<-ctx.Done()
		return coreauth.CodexUsageReport{}, ctx.Err()
	}
	h := newCollectorHandler(manager)
	w := collectRequest(h, context.Background())
	var got capacity.Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Accounts) != 4 {
		t.Fatalf("budget collection: %d %v %+v", w.Code, err, got.Accounts)
	}
	for _, account := range got.Accounts {
		if account.Status != "unavailable" {
			t.Fatalf("account advertised allowance without a probe: %+v", account)
		}
	}
}

func collectRequest(h *Handler, ctx context.Context) *httptest.ResponseRecorder {
	key := h.cfg.Routing.Allowances.CollectorKey
	router := gin.New()
	router.GET("/capacity/v1/collect", h.CollectAllowances)
	r := httptest.NewRequest(http.MethodGet, "/capacity/v1/collect", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func newCollectorHandler(manager *coreauth.Manager) *Handler {
	cfg := &config.Config{}
	cfg.Routing.Allowances.CollectorKey = "synthetic-collector-token-at-least-32-characters"
	return &Handler{cfg: cfg, authManager: manager}
}

// Callers that miss the cache together share one collection, and a caller that gives up
// gets 503 while the collection still finishes and is cached for the next caller.
func TestCollectAllowancesSharesOneCollection(t *testing.T) {
	original, originalJoined := codexAllowanceProbe, allowanceFlightJoined
	t.Cleanup(func() { codexAllowanceProbe, allowanceFlightJoined = original, originalJoined })
	type ctxKey struct{}
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	joined := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	allowanceFlightJoined = func() { joined <- struct{}{} }
	codexAllowanceProbe = func(ctx context.Context, _ *coreauth.Auth, _ string) (coreauth.CodexUsageReport, error) {
		calls.Add(1)
		if ctx.Value(ctxKey{}) != "host-transport" {
			t.Error("collection lost the starting request's context values")
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return coreauth.CodexUsageReport{}, ctx.Err()
		}
		return coreauth.CodexUsageReport{PlanType: "team", Windows: []coreauth.CodexUsageWindow{{UsedPercent: 10, WindowSeconds: 18000, ResetAt: time.Now().Add(time.Hour)}}}, nil
	}
	manager := coreauth.NewManager(nil, nil, nil)
	registerCodexAuth(t, manager, "codex-team", false)
	h := newCollectorHandler(manager)

	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	impatient, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "host-transport"))
	first := make(chan int, 1)
	second := make(chan *httptest.ResponseRecorder, 1)
	var callers sync.WaitGroup
	// Registered after the hook restore above, so it runs first: unblock the probe and let both
	// callers finish before the global hooks are restored, even when the test fails early.
	t.Cleanup(func() {
		cancel()
		unblock()
		callers.Wait()
		// Let a collection still in flight finish before the probe stub is restored.
		h.allowanceMu.Lock()
		flight := h.allowanceFlight
		h.allowanceMu.Unlock()
		if flight != nil {
			<-flight.done
		}
	})
	callers.Add(1)
	go func() { defer callers.Done(); first <- collectRequest(h, impatient).Code }()
	wait(started, "the probe to start")
	callers.Add(1)
	go func() { defer callers.Done(); second <- collectRequest(h, context.Background()) }()
	wait(joined, "the second caller to join the flight")
	cancel()
	select {
	case code := <-first:
		if code != http.StatusServiceUnavailable {
			t.Fatalf("impatient caller got %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("impatient caller kept waiting")
	}
	unblock()
	var w *httptest.ResponseRecorder
	select {
	case w = <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting caller never got the shared result")
	}
	var got capacity.Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("waiting caller: %d %v", w.Code, err)
	}
	if len(got.Accounts) != 1 || got.Accounts[0].Status != "ok" {
		t.Fatalf("shared collection result: %+v", got.Accounts)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("probe ran %d times, want 1", n)
	}
	if third := collectRequest(h, context.Background()); third.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatal("cached snapshot not reused")
	}
}

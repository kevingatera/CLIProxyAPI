package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const modelsTestKey = "synthetic-collector-token-at-least-32-characters"

func registerModels(t *testing.T, id, provider string, models ...string) {
	t.Helper()
	infos := make([]*registry.ModelInfo, len(models))
	for i, model := range models {
		infos[i] = &registry.ModelInfo{ID: model}
	}
	registry.GetGlobalRegistry().RegisterClient(id, provider, infos)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
}

func newModelsHandler(manager *coreauth.Manager, configure func(*config.AllowancesConfig)) *Handler {
	cfg := &config.Config{}
	cfg.Routing.Allowances.CollectorKey = modelsTestKey
	if configure != nil {
		configure(&cfg.Routing.Allowances)
	}
	return &Handler{cfg: cfg, authManager: manager}
}

func getModels(t *testing.T, h *Handler) (modelCapacityReport, string) {
	t.Helper()
	router := gin.New()
	router.GET("/capacity/v1/models", h.CollectModelCapacity)
	r := httptest.NewRequest(http.MethodGet, "/capacity/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+modelsTestKey)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	var report modelCapacityReport
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	return report, w.Body.String()
}

func modelNamed(t *testing.T, report modelCapacityReport, name string) modelCapacity {
	t.Helper()
	for _, m := range report.Models {
		if m.Model == name {
			return m
		}
	}
	t.Fatalf("model %q missing from %+v", name, report.Models)
	return modelCapacity{}
}

func TestModelCapacityEndpointUsesCollectorKey(t *testing.T) {
	h := newModelsHandler(coreauth.NewManager(nil, nil, nil), nil)
	router := gin.New()
	router.GET("/capacity/v1/models", h.CollectModelCapacity)
	for token, want := range map[string]int{"": 401, "management-token": 401, modelsTestKey: 200} {
		r := httptest.NewRequest(http.MethodGet, "/capacity/v1/models", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("token %q: status %d cache %q, want %d no-store", token, w.Code, w.Header().Get("Cache-Control"), want)
		}
	}
	h.cfg.Routing.Allowances.CollectorKey = ""
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/capacity/v1/models", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unconfigured key: status %d, want 404", w.Code)
	}
}

// Plus (weight 1, half spent) and prolite (weight 5, 20% spent) pool into one Codex model.
func TestModelCapacityPoolsPlusAndProliteByWeight(t *testing.T) {
	original := codexAllowanceProbe
	t.Cleanup(func() { codexAllowanceProbe = original })
	resetWeek := time.Now().Add(72 * time.Hour)
	codexAllowanceProbe = func(_ context.Context, a *coreauth.Auth, _ string) (coreauth.CodexUsageReport, error) {
		plan, used := "plus", 50.0
		if a.ID == "codex-prolite" {
			plan, used = "self_serve_business_prolite", 20
		}
		return coreauth.CodexUsageReport{PlanType: plan, Windows: []coreauth.CodexUsageWindow{{UsedPercent: used, WindowSeconds: 604800, ResetAt: resetWeek}}}, nil
	}
	manager := coreauth.NewManager(nil, nil, nil)
	for _, id := range []string{"codex-plus", "codex-prolite"} {
		registerCodexAuth(t, manager, id, false)
		registerModels(t, id, "codex", "cap-test-codex-model")
	}
	report, body := getModels(t, newModelsHandler(manager, nil))
	m := modelNamed(t, report, "cap-test-codex-model")
	// 0.5 x 1 + 0.8 x 5
	if m.Signal != "ok" || !closeTo(m.Units, 4.5) || m.Pool != "codex" || m.BindingWindow != "weekly" {
		t.Fatalf("pool: %+v", m)
	}
	if m.BindingFraction == nil || !closeTo(*m.BindingFraction, 0.8) {
		t.Fatalf("binding fraction should be that of the largest contributor: %+v", m)
	}
	assertNoLeak(t, body)
}

// assertNoLeak fails when a response carries any identity the test credentials hold: tokens, the
// account and organization identifiers, the organization name, the email and the file name.
func assertNoLeak(t *testing.T, body string) {
	t.Helper()
	for _, secret := range []string{"synthetic-access-token", "synthetic-account-id", "person@example.com", "synthetic-account-uuid", "synthetic-org-uuid", "Synthetic Org"} {
		if strings.Contains(body, secret) {
			t.Fatalf("response leaked %q", secret)
		}
	}
}

// The models endpoint names credentials by neither identifier nor file name, whichever provider.
func TestModelCapacityDoesNotLeakClaudeIdentity(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	signals := claudeSignals(map[string]claudeTestWindow{"5h": {0.5, time.Now().Add(3 * time.Hour)}})
	registerClaudeAuth(t, manager, "claude-person-example-com.json", false, time.Now(), signals, "cap-test-leak")
	_, body := getModels(t, newModelsHandler(manager, nil))
	assertNoLeak(t, body)
	if strings.Contains(body, "claude-person-example-com") {
		t.Fatalf("response leaked the credential file name: %s", body)
	}
}

// plan-weights replaces a default; a plan the table does not name weighs as unknown.
func TestModelCapacityHonoursConfiguredPlanWeights(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	signals := claudeSignals(map[string]claudeTestWindow{"5h": {0.5, time.Now().Add(3 * time.Hour)}})
	registerClaudeAuth(t, manager, "claude-a", false, time.Now(), signals, "cap-test-weighted")
	registerClaudeAuth(t, manager, "claude-b", false, time.Now(), signals, "cap-test-weighted")
	h := newModelsHandler(manager, func(c *config.AllowancesConfig) {
		c.PlanOverrides = map[string]string{"claude-a": "max"}
		c.PlanWeights = map[string]float64{"Claude  Max": 7, "unknown": 2}
	})
	m := modelNamed(t, mustModels(t, h), "cap-test-weighted")
	// a: 0.5 x 7 (override of the max weight); b has no plan: 0.5 x 2
	if !closeTo(m.Units, 4.5) {
		t.Fatalf("units = %v, want 4.5: %+v", m.Units, m)
	}
}

func mustModels(t *testing.T, h *Handler) modelCapacityReport {
	t.Helper()
	report, _ := getModels(t, h)
	return report
}

// An account disabled after the snapshot was cached stops counting without a new collection.
func TestModelCapacityExcludesDisabledAuth(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	signals := claudeSignals(map[string]claudeTestWindow{"5h": {0.5, time.Now().Add(3 * time.Hour)}})
	registerClaudeAuth(t, manager, "claude-on", false, time.Now(), signals, "cap-test-disabled")
	registerClaudeAuth(t, manager, "claude-later-off", false, time.Now(), signals, "cap-test-disabled")
	h := newModelsHandler(manager, func(c *config.AllowancesConfig) {
		c.PlanOverrides = map[string]string{"claude-on": "pro", "claude-later-off": "pro"}
	})
	if m := modelNamed(t, mustModels(t, h), "cap-test-disabled"); !closeTo(m.Units, 1.0) {
		t.Fatalf("both accounts should count: %+v", m)
	}
	off, _ := manager.GetByID("claude-later-off")
	off.Disabled, off.Status = true, coreauth.StatusDisabled
	if _, err := manager.Update(context.Background(), off); err != nil {
		t.Fatal(err)
	}
	if m := modelNamed(t, mustModels(t, h), "cap-test-disabled"); !closeTo(m.Units, 0.5) {
		t.Fatalf("disabled account still counted: %+v", m)
	}
}

// Fable's weekly window caps Fable only; the same account stays nearly full for Opus.
func TestModelCapacityFableWindowAppliesOnlyToFable(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	signals := claudeSignals(map[string]claudeTestWindow{
		"5h":    {0.1, time.Now().Add(3 * time.Hour)},
		"7d":    {0.1, time.Now().Add(72 * time.Hour)},
		"7d_oi": {0.9, time.Now().Add(72 * time.Hour)},
	})
	registerClaudeAuth(t, manager, "claude-a", false, time.Now(), signals, "cap-test-opus-5", "claude-fable-5-2")
	h := newModelsHandler(manager, func(c *config.AllowancesConfig) { c.PlanOverrides = map[string]string{"claude-a": "max"} })
	report := mustModels(t, h)
	opus, fable := modelNamed(t, report, "cap-test-opus-5"), modelNamed(t, report, "claude-fable-5-2")
	if !closeTo(opus.Units, 0.9*5) || opus.BindingWindow == "weekly_fable" {
		t.Fatalf("Fable window leaked into Opus: %+v", opus)
	}
	if !closeTo(fable.Units, 0.1*5) || fable.BindingWindow != "weekly_fable" {
		t.Fatalf("Fable not bound by its own window: %+v", fable)
	}
}

func TestModelCapacityWithoutSignalReportsNone(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	registerClaudeAuth(t, manager, "claude-idle", false, time.Time{}, nil, "cap-test-quiet")
	// A provider with no allowance adapter at all.
	other := &coreauth.Auth{ID: "other-provider", Provider: "unmetered", Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	registerModels(t, "other-provider", "unmetered", "cap-test-unmetered")
	report := mustModels(t, newModelsHandler(manager, nil))
	for _, name := range []string{"cap-test-quiet", "cap-test-unmetered"} {
		m := modelNamed(t, report, name)
		if m.Signal != "none" || m.Units != 0 || m.BindingFraction != nil || m.BindingWindow != "" || m.ObservedAt != nil {
			t.Fatalf("%s must report no signal: %+v", name, m)
		}
	}
}

// Claude headers are only as old as the last response, so an old entry reads stale, not ok.
func TestModelCapacityOldClaudeSignalIsStale(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	signals := claudeSignals(map[string]claudeTestWindow{"5h": {0.1, time.Now().Add(3 * time.Hour)}})
	registerClaudeAuth(t, manager, "claude-old", false, time.Now().Add(-40*time.Minute), signals, "cap-test-stale")
	m := modelNamed(t, mustModels(t, newModelsHandler(manager, nil)), "cap-test-stale")
	if m.Signal != "stale" || m.Units != 0 {
		t.Fatalf("expired signal must not count: %+v", m)
	}
}

// 90% spent but resetting in six minutes is nearly full; 90% spent resetting in a day is not.
func TestModelCapacityWindowResettingSoonCountsAsNearlyFull(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	registerClaudeAuth(t, manager, "claude-soon", false, time.Now(), claudeSignals(map[string]claudeTestWindow{"5h": {0.9, time.Now().Add(6 * time.Minute)}}), "cap-test-soon")
	registerClaudeAuth(t, manager, "claude-late", false, time.Now(), claudeSignals(map[string]claudeTestWindow{"5h": {0.9, time.Now().Add(24 * time.Hour)}}), "cap-test-late")
	h := newModelsHandler(manager, func(c *config.AllowancesConfig) {
		c.PlanOverrides = map[string]string{"claude-soon": "pro", "claude-late": "pro"}
	})
	report := mustModels(t, h)
	soon, late := modelNamed(t, report, "cap-test-soon"), modelNamed(t, report, "cap-test-late")
	if soon.Units < 0.9 || soon.Units > 0.92 {
		t.Fatalf("0.1 + 0.9 x 0.9 expected, got %+v", soon)
	}
	if !closeTo(late.Units, 0.1) {
		t.Fatalf("a distant reset earns no credit: %+v", late)
	}
}

func TestEffectiveRemaining(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) *time.Time { r := now.Add(d); return &r }
	for name, test := range map[string]struct {
		remaining float64
		reset     *time.Time
		want      float64
	}{
		"resets now":                {0.2, at(0), 1},
		"already past":              {0.2, at(-time.Minute), 1},
		"half an hour out":          {0.2, at(30 * time.Minute), 0.6},
		"an hour out earns nothing": {0.2, at(time.Hour), 0.2},
		"days out":                  {0.1, at(5 * 24 * time.Hour), 0.1},
		"no reset time":             {0.3, nil, 0.3},
	} {
		if got := effectiveRemaining(test.remaining, test.reset, now); !closeTo(got, test.want) {
			t.Errorf("%s: got %v, want %v", name, got, test.want)
		}
	}
}

package auth

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// claudeSignals builds the unified rate-limit observation Claude sends: utilization
// fractions with absolute resets for the five-hour and seven-day windows.
func claudeSignals(status string, fiveHour float64, fiveHourReset time.Time, weekly float64, weeklyReset time.Time) map[string]string {
	return map[string]string{
		"Anthropic-Ratelimit-Unified-Status":         status,
		"Anthropic-Ratelimit-Unified-5h-Utilization": strconv.FormatFloat(fiveHour, 'f', -1, 64),
		"Anthropic-Ratelimit-Unified-5h-Reset":       strconv.FormatInt(fiveHourReset.Unix(), 10),
		"Anthropic-Ratelimit-Unified-7d-Utilization": strconv.FormatFloat(weekly, 'f', -1, 64),
		"Anthropic-Ratelimit-Unified-7d-Reset":       strconv.FormatInt(weeklyReset.Unix(), 10),
	}
}

func claudeAuth(id string) *Auth {
	return &Auth{ID: id, Provider: "claude", Status: StatusActive}
}

func claudePickCounts(t *testing.T, s *QuotaAwareSelector, provider string, auths []*Auth, n int) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	for i := 0; i < n; i++ {
		picked, err := s.Pick(context.Background(), provider, "claude-opus", cliproxyexecutor.Options{}, auths)
		if err != nil {
			t.Fatalf("Pick() error = %v", err)
		}
		counts[picked.ID]++
	}
	return counts
}

// The live case on 2026-12-14: one account near its five-hour limit, the other fresh.
func TestQuotaAwareClaudePrefersHeadroom(t *testing.T) {
	clock := &quotaTestClock{now: time.Unix(1_800_000_000, 0)}
	s := newQuotaTestSelector(clock, nil)
	now := clock.Now()
	auths := []*Auth{
		observed(claudeAuth("busy"), now, claudeSignals("allowed_warning", .96, now.Add(30*time.Minute), .83, now.Add(5*24*time.Hour))),
		observed(claudeAuth("fresh"), now, claudeSignals("allowed", .05, now.Add(4*time.Hour), .02, now.Add(6*24*time.Hour))),
	}
	for _, provider := range []string{"claude", "mixed"} {
		counts := claudePickCounts(t, s, provider, auths, 10)
		if counts["fresh"] != 10 {
			t.Fatalf("%s picks = %v, want only the account with headroom", provider, counts)
		}
	}
}

// Accounts with similar headroom share the load.
func TestQuotaAwareClaudeBalancesSimilarHeadroom(t *testing.T) {
	clock := &quotaTestClock{now: time.Unix(1_800_000_000, 0)}
	s := newQuotaTestSelector(clock, nil)
	now := clock.Now()
	auths := []*Auth{
		observed(claudeAuth("a"), now, claudeSignals("allowed", .20, now.Add(4*time.Hour), .40, now.Add(5*24*time.Hour))),
		observed(claudeAuth("b"), now, claudeSignals("allowed", .21, now.Add(4*time.Hour), .40, now.Add(5*24*time.Hour))),
	}
	counts := claudePickCounts(t, s, "claude", auths, 10)
	if counts["a"] != 5 || counts["b"] != 5 {
		t.Fatalf("picks = %v, want an even split", counts)
	}
}

// A full window ranks last but is never excluded here: Claude rejections can be model,
// overage or family specific, and the Claude cooldown path owns exclusion.
func TestQuotaAwareClaudeFullWindowRanksLast(t *testing.T) {
	clock := &quotaTestClock{now: time.Unix(1_800_000_000, 0)}
	s := newQuotaTestSelector(clock, nil)
	now := clock.Now()
	spent := observed(claudeAuth("spent"), now, claudeSignals("rejected", 1, now.Add(2*time.Hour), .70, now.Add(5*24*time.Hour)))
	ok := observed(claudeAuth("ok"), now, claudeSignals("allowed", .50, now.Add(2*time.Hour), .50, now.Add(5*24*time.Hour)))
	counts := claudePickCounts(t, s, "claude", []*Auth{spent, ok}, 6)
	if counts["ok"] != 6 {
		t.Fatalf("picks = %v, want the account with headroom", counts)
	}
	alone := claudePickCounts(t, s, "claude", []*Auth{spent}, 1)
	if alone["spent"] != 1 {
		t.Fatalf("picks = %v, want a full window still served when it is the only account", alone)
	}
}

// A family-only rejection (Sonnet weekly cap) sets the top-level status to rejected while
// the shared windows stay allowed. Other models on that account must still be served.
func TestQuotaAwareClaudeFamilyRejectionDoesNotBlockAccount(t *testing.T) {
	clock := &quotaTestClock{now: time.Unix(1_800_000_000, 0)}
	s := newQuotaTestSelector(clock, nil)
	now := clock.Now()
	signals := func() map[string]string {
		m := claudeSignals("rejected", .30, now.Add(3*time.Hour), .40, now.Add(5*24*time.Hour))
		m["Anthropic-Ratelimit-Unified-5h-Status"] = "allowed"
		m["Anthropic-Ratelimit-Unified-7d-Status"] = "allowed"
		m["Anthropic-Ratelimit-Unified-7d_sonnet-Status"] = "rejected"
		return m
	}
	auths := []*Auth{observed(claudeAuth("a"), now, signals()), observed(claudeAuth("b"), now, signals())}
	counts := claudePickCounts(t, s, "claude", auths, 4)
	if counts["a"]+counts["b"] != 4 {
		t.Fatalf("picks = %v, want opus served", counts)
	}
}

// After its weekly reset an idle account's old observation is obsolete. It must rejoin
// the rotation rather than stay ranked by the usage it had before the reset.
func TestQuotaAwareClaudePassedResetRejoins(t *testing.T) {
	clock := &quotaTestClock{now: time.Unix(1_800_000_000, 0)}
	s := newQuotaTestSelector(clock, nil)
	now := clock.Now()
	auths := []*Auth{
		observed(claudeAuth("busy"), now, claudeSignals("allowed_warning", .50, now.Add(2*time.Hour), .83, now.Add(5*24*time.Hour))),
		observed(claudeAuth("reset"), now.Add(-10*time.Minute), map[string]string{
			"Anthropic-Ratelimit-Unified-Status":         "allowed_warning",
			"Anthropic-Ratelimit-Unified-7d-Utilization": "0.99",
			"Anthropic-Ratelimit-Unified-7d-Reset":       strconv.FormatInt(now.Add(-time.Minute).Unix(), 10),
		}),
	}
	counts := claudePickCounts(t, s, "claude", auths, 10)
	if counts["reset"] == 0 {
		t.Fatalf("picks = %v, want the reset account back in rotation", counts)
	}
}

func TestUnifiedClaudeRanksByObservedHeadroom(t *testing.T) {
	clock := &quotaTestClock{now: time.Unix(1_800_000_000, 0)}
	now := clock.Now()
	s := newQuotaTestSelector(clock, nil)
	busy := observed(claudeAuth("claude-busy"), now, claudeSignals("allowed_warning", .96, now.Add(30*time.Minute), .83, now.Add(5*24*time.Hour)))
	fresh := observed(claudeAuth("claude-fresh"), now, claudeSignals("allowed", .05, now.Add(4*time.Hour), .02, now.Add(6*24*time.Hour)))
	cfg := &config.Config{Routing: config.RoutingConfig{UnifiedModels: config.UnifiedModels{Enabled: true, Models: []config.UnifiedModel{{ID: "unified-claude", Routes: []config.UnifiedModelRoute{
		{Provider: "claude", Source: "claude/src", Model: "claude-wire", Plan: "included"},
	}}}}}}
	m := NewManager(nil, s, nil)
	m.SetConfig(cfg)
	m.RegisterExecutor(&routingPolicyTestExecutor{provider: "claude"})
	m.mu.Lock()
	m.auths[busy.ID], m.auths[fresh.ID] = busy, fresh
	m.mu.Unlock()
	for _, id := range []string{busy.ID, fresh.ID} {
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: "claude/src"}, {ID: "cliproxy/unified-claude"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	got := m.UnifiedRoutes("cliproxy/unified-claude", now)
	if len(got) != 2 || got[0].AuthID != "claude-fresh" {
		t.Fatalf("order = %+v, want claude-fresh first", got)
	}
	if !got[1].QuotaKnown || got[1].Remaining == nil || *got[1].Remaining > .05 {
		t.Fatalf("busy route = %+v, want known with about 4%% left", got[1])
	}
	if got[0].Reason != "fresh claude usage; plan and capacity ranked" {
		t.Fatalf("reason = %q", got[0].Reason)
	}
}

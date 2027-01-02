package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

// claudeRecoveryFixture registers one Claude OAuth credential with a movable clock.
func claudeRecoveryFixture(t *testing.T) (*Manager, string, *time.Time) {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	auth := &Auth{
		ID:         "claude-quota-recovery",
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
		Metadata:   map[string]any{"access_token": "claude-token-1"},
	}
	if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	clock := time.Date(2026, time.December, 10, 21, 0, 0, 0, time.UTC)
	manager.creditRecovery.now = func() time.Time { return clock }
	return manager, auth.ID, &clock
}

// setClaudeQuotaCooldown puts the credential into credential_quota cooldown on
// the credential and a propagated quota cooldown on claude-opus-5-5, plus an
// unrelated rate_limit cooldown on another model that must stay untouched.
func setClaudeQuotaCooldown(t *testing.T, manager *Manager, id string, recoverAt time.Time) {
	t.Helper()
	manager.mu.Lock()
	defer manager.mu.Unlock()
	auth := manager.auths[id]
	if auth == nil {
		t.Fatalf("auth %s not registered", id)
	}
	auth.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: recoverAt, BackoffLevel: 1}
	auth.Unavailable = true
	auth.NextRetryAfter = recoverAt
	auth.Status = StatusError
	auth.StatusMessage = "quota exhausted"
	auth.ModelStates = map[string]*ModelState{
		"claude-opus-5-5": {
			Unavailable:               true,
			NextRetryAfter:            recoverAt,
			Quota:                     QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: recoverAt},
			credentialQuotaPropagated: true,
		},
		"claude-sonnet-5-5": {
			Unavailable:    true,
			NextRetryAfter: recoverAt,
			Quota:          QuotaState{Exceeded: true, Reason: "rate_limit", NextRecoverAt: recoverAt},
		},
	}
}

func TestClaudeQuotaRecoveryReleasesCooldownWhenUsageShowsCapacity(t *testing.T) {
	manager, id, clock := claudeRecoveryFixture(t)
	ctx := context.Background()
	setClaudeQuotaCooldown(t, manager, id, clock.Add(time.Hour))

	fetches := 0
	manager.creditRecovery.claudeFetch = func(context.Context, claudeUsageCredential) (bool, error) {
		fetches++
		return true, nil
	}

	if due := manager.sweepCreditQuotaRecovery(ctx); len(due) != 0 {
		t.Fatalf("first sweep scheduled %d probes, want none", len(due))
	}
	*clock = clock.Add(creditQuotaRecoveryTick)
	due := manager.sweepCreditQuotaRecovery(ctx)
	if len(due) != 1 || due[0].provider != "claude" {
		t.Fatalf("second sweep scheduled %+v, want one claude probe", due)
	}
	manager.runCreditQuotaProbe(ctx, due[0])
	if fetches != 1 {
		t.Fatalf("fetches = %d, want 1", fetches)
	}

	updated, ok := manager.GetByID(id)
	if !ok || updated == nil {
		t.Fatal("auth missing after recovery")
	}
	// The remaining rate_limit model legitimately re-aggregates an auth-level
	// quota state; what must be gone is the credential_quota block itself.
	if updated.Quota.Reason == "credential_quota" || updated.Unavailable || !updated.NextRetryAfter.IsZero() {
		t.Fatalf("credential cooldown not released: quota=%+v unavailable=%v next=%v", updated.Quota, updated.Unavailable, updated.NextRetryAfter)
	}
	if state := updated.ModelStates["claude-opus-5-5"]; state.Unavailable || state.Quota.Exceeded {
		t.Fatal("propagated model quota cooldown was not released")
	}
	if state := updated.ModelStates["claude-sonnet-5-5"]; !state.Unavailable || state.Quota.Reason != "rate_limit" {
		t.Fatal("unrelated model cooldown was released")
	}
	if updated.Status != StatusActive || updated.StatusMessage != "" {
		t.Fatalf("status = %q message = %q, want active and empty", updated.Status, updated.StatusMessage)
	}
	if blocked, _, _ := isAuthBlockedForModel(updated, "claude-opus-5-5", *clock); blocked {
		t.Fatal("credential still blocked for the released model after recovery")
	}
	if blocked, _, _ := isAuthBlockedForModel(updated, "claude-sonnet-5-5", *clock); !blocked {
		t.Fatal("model with an unrelated cooldown became schedulable")
	}
	// Once released, the sweep must not keep probing for the aggregated state.
	manager.creditRecovery.claudeFetch = func(context.Context, claudeUsageCredential) (bool, error) {
		t.Fatal("probe scheduled after release for the aggregated quota state")
		return false, nil
	}
	*clock = clock.Add(creditQuotaRecoveryTick)
	if due := manager.sweepCreditQuotaRecovery(ctx); len(due) != 0 {
		t.Fatalf("sweep after release scheduled %d probes, want none", len(due))
	}
	if len(manager.creditRecovery.entries) != 0 {
		t.Fatalf("recovery entries = %d after release, want 0", len(manager.creditRecovery.entries))
	}
}

func TestClaudeQuotaRecoveryKeepsCooldownWhileUsageExhausted(t *testing.T) {
	manager, id, clock := claudeRecoveryFixture(t)
	ctx := context.Background()
	deadline := clock.Add(time.Hour)
	setClaudeQuotaCooldown(t, manager, id, deadline)

	manager.creditRecovery.claudeFetch = func(context.Context, claudeUsageCredential) (bool, error) {
		return false, nil
	}

	manager.sweepCreditQuotaRecovery(ctx)
	*clock = clock.Add(creditQuotaRecoveryTick)
	due := manager.sweepCreditQuotaRecovery(ctx)
	if len(due) != 1 {
		t.Fatalf("scheduled %d probes, want 1", len(due))
	}
	manager.runCreditQuotaProbe(ctx, due[0])

	updated, _ := manager.GetByID(id)
	if !updated.Quota.Exceeded || updated.Quota.Reason != "credential_quota" || !updated.Quota.NextRecoverAt.Equal(deadline) {
		t.Fatalf("exhausted usage released the cooldown: %+v", updated.Quota)
	}
	if state := updated.ModelStates["claude-opus-5-5"]; !state.Unavailable || !state.Quota.Exceeded {
		t.Fatal("exhausted usage released the model cooldown")
	}

	*clock = clock.Add(creditQuotaRecoveryTick)
	if due := manager.sweepCreditQuotaRecovery(ctx); len(due) != 0 {
		t.Fatalf("probe repeated before refresh interval: %d", len(due))
	}
	*clock = clock.Add(quotaRefreshInterval)
	if due := manager.sweepCreditQuotaRecovery(ctx); len(due) != 1 {
		t.Fatalf("probe after refresh interval scheduled %d, want 1", len(due))
	}
}

func TestClaudeQuotaRecoveryBacksOffAfterFetchFailure(t *testing.T) {
	manager, id, clock := claudeRecoveryFixture(t)
	ctx := context.Background()
	setClaudeQuotaCooldown(t, manager, id, clock.Add(time.Hour))

	manager.creditRecovery.claudeFetch = func(context.Context, claudeUsageCredential) (bool, error) {
		return false, errors.New("usage endpoint unavailable")
	}

	manager.sweepCreditQuotaRecovery(ctx)
	*clock = clock.Add(creditQuotaRecoveryTick)
	due := manager.sweepCreditQuotaRecovery(ctx)
	if len(due) != 1 {
		t.Fatalf("scheduled %d probes, want 1", len(due))
	}
	manager.runCreditQuotaProbe(ctx, due[0])

	updated, _ := manager.GetByID(id)
	if !updated.Quota.Exceeded {
		t.Fatal("fetch failure released the cooldown")
	}
	entry := manager.creditRecovery.entries[id]
	if entry == nil || entry.failures != 1 || !entry.nextAttempt.After(*clock) {
		t.Fatalf("expected a failure backoff, got %+v", entry)
	}
}

func TestClaudeQuotaRecoveryIgnoresProbeAfterTokenChange(t *testing.T) {
	manager, id, clock := claudeRecoveryFixture(t)
	ctx := context.Background()
	deadline := clock.Add(time.Hour)
	setClaudeQuotaCooldown(t, manager, id, deadline)

	probe := creditQuotaProbe{
		id:           id,
		provider:     "claude",
		claudeCred:   claudeUsageCredential{token: "stale-token"},
		coolingSince: *clock,
		recoverAt:    deadline,
	}
	*clock = clock.Add(time.Minute)
	if manager.applyClaudeQuotaProbe(ctx, probe, *clock) {
		t.Fatal("probe taken with a replaced token released the cooldown")
	}
	updated, _ := manager.GetByID(id)
	if !updated.Quota.Exceeded {
		t.Fatal("cooldown released after token change")
	}
}

func TestClaudeQuotaRecoverySkipsCredentialWithoutToken(t *testing.T) {
	manager, id, clock := claudeRecoveryFixture(t)
	ctx := context.Background()
	setClaudeQuotaCooldown(t, manager, id, clock.Add(time.Hour))

	manager.mu.Lock()
	manager.auths[id].Metadata = map[string]any{}
	manager.mu.Unlock()

	manager.sweepCreditQuotaRecovery(ctx)
	*clock = clock.Add(creditQuotaRecoveryTick)
	if due := manager.sweepCreditQuotaRecovery(ctx); len(due) != 0 {
		t.Fatalf("credential without a token scheduled %d probes", len(due))
	}
}

func TestClaudeUsageAvailable(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{name: "refill with display thresholds", body: `{"five_hour":null,"seven_day":{"utilization":0},"limits":[{"percent":0},{"percent":0}],"meter":{"show_from":70,"warning":75,"critical":90}}`, want: true},
		{name: "exhausted with display thresholds", body: `{"five_hour":null,"seven_day":{"utilization":100},"meter":{"show_from":70,"warning":75,"critical":90}}`, want: false},
		{name: "unexpected meter restriction", body: `{"five_hour":null,"seven_day":{"utilization":0},"meter":{"show_from":70,"warning":75,"critical":90,"utilization":100}}`, want: false},
		{name: "capacity in windows and limits", body: `{"five_hour":{"utilization":10.5,"resets_at":"2026-12-10T22:00:00Z"},"seven_day":{"utilization":20},"limits":[{"kind":"weekly_scoped","percent":50}]}`, want: true},
		{name: "five hour at limit", body: `{"five_hour":{"utilization":100},"seven_day":{"utilization":20}}`, want: false},
		{name: "seven day at limit", body: `{"five_hour":{"utilization":0},"seven_day":{"utilization":100}}`, want: false},
		{name: "scoped limit at limit", body: `{"five_hour":{"utilization":0},"seven_day":{"utilization":20},"limits":[{"kind":"weekly_scoped","percent":100}]}`, want: false},
		{name: "missing seven day", body: `{"five_hour":{"utilization":0}}`, want: false},
		{name: "null five hour with seven day room", body: `{"five_hour":null,"seven_day":{"utilization":20}}`, want: true},
		{name: "extra usage ignored", body: `{"five_hour":{"utilization":0},"seven_day":{"utilization":20},"extra_usage":{"is_enabled":true,"monthly_limit":100,"used_credits":100}}`, want: true},
		{name: "locked window", body: `{"five_hour":{"utilization":0,"locked_reason":"cap"},"seven_day":{"utilization":20}}`, want: false},
		{name: "window without utilization", body: `{"five_hour":{"utilization":0},"seven_day":{"resets_at":"2026-12-17T00:00:00Z"}}`, want: false},
		{name: "malformed json", body: `{"five_hour":`, want: false},
		{name: "not an object", body: `[1,2,3]`, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := claudeUsageAvailable([]byte(tt.body)); got != tt.want {
				t.Fatalf("claudeUsageAvailable(%s) = %v, want %v", tt.body, got, tt.want)
			}
		})
	}
}

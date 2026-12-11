package management

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// markClaudeResponse feeds one upstream response through the manager the way the executor does:
// the response headers ride on the context and MarkResult records them.
func markClaudeResponse(t *testing.T, manager *coreauth.Manager, authID, model string, headers http.Header, failure *coreauth.Error, credentialScope bool) {
	t.Helper()
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, headers)
	manager.MarkResult(ctx, coreauth.Result{
		AuthID: authID, Provider: "claude", Model: model, RouteModel: model,
		Success: failure == nil, CompletedResponse: failure == nil, CredentialScope: credentialScope, Error: failure,
	})
}

var rateLimited = &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"}

// fableRejected is the 429 from upstream issue #5915: 7d_oi rejected, 5h and 7d still allowed.
func fableRejected() http.Header {
	return http.Header{
		"Anthropic-Ratelimit-Unified-Status":                  {"rejected"},
		"Anthropic-Ratelimit-Unified-Representative-Claim":    {"seven_day_overage_included"},
		"Anthropic-Ratelimit-Unified-5h-Utilization":          {"0.00"},
		"Anthropic-Ratelimit-Unified-7d-Status":               {"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Utilization":          {"0.69"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status":            {"rejected"},
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization":       {"1.02"},
		"Anthropic-Ratelimit-Unified-Overage-Status":          {"rejected"},
		"Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": {"org_spend_cap_reached"},
		"Retry-After": {"121180"},
	}
}

// opusAllowed is a healthy Opus response; it carries no Fable window at all.
func opusAllowed() http.Header {
	return http.Header{
		"Anthropic-Ratelimit-Unified-Status":         {"allowed"},
		"Anthropic-Ratelimit-Unified-5h-Status":      {"allowed"},
		"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.10"},
		"Anthropic-Ratelimit-Unified-7d-Status":      {"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.69"},
	}
}

func fiveHourRejected(reset time.Time) http.Header {
	return http.Header{
		"Anthropic-Ratelimit-Unified-Status":         {"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Status":      {"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Utilization": {"1.0"},
		"Anthropic-Ratelimit-Unified-5h-Reset":       {strconv.FormatInt(reset.Unix(), 10)},
	}
}

func newClaudeModelsHandler(t *testing.T, id, plan string, models ...string) (*coreauth.Manager, *Handler) {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	registerClaudeAuth(t, manager, id, false, time.Time{}, nil, models...)
	return manager, newModelsHandler(manager, func(c *config.AllowancesConfig) { c.PlanOverrides = map[string]string{id: plan} })
}

// A Fable-only 429 must survive the next healthy Opus response, which replaces the credential's
// header snapshot and says nothing about Fable.
func TestModelCapacityFableRejectionSurvivesOpusSuccess(t *testing.T) {
	manager, h := newClaudeModelsHandler(t, "claude-a", "max", "cap-test-opus-5", "claude-fable-5-2")
	markClaudeResponse(t, manager, "claude-a", "claude-fable-5-2", fableRejected(), rateLimited, false)
	markClaudeResponse(t, manager, "claude-a", "cap-test-opus-5", opusAllowed(), nil, false)

	report := mustModels(t, h)
	fable, opus := modelNamed(t, report, "claude-fable-5-2"), modelNamed(t, report, "cap-test-opus-5")
	if fable.Units != 0 || fable.BindingWindow != "weekly_fable" {
		t.Fatalf("Fable rejection was forgotten: %+v", fable)
	}
	if !closeTo(opus.Units, 0.31*5) || opus.BindingWindow == "weekly_fable" {
		t.Fatalf("Fable rejection penalised Opus: %+v", opus)
	}
}

// A newer Fable observation replaces the rejection.
func TestModelCapacityFableRejectionEndsWithNewerFableSignal(t *testing.T) {
	manager, h := newClaudeModelsHandler(t, "claude-a", "max", "claude-fable-5-2")
	markClaudeResponse(t, manager, "claude-a", "claude-fable-5-2", fableRejected(), rateLimited, false)
	healthy := opusAllowed()
	healthy.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "allowed")
	healthy.Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "0.20")
	markClaudeResponse(t, manager, "claude-a", "claude-fable-5-2", healthy, nil, false)

	if fable := modelNamed(t, mustModels(t, h), "claude-fable-5-2"); fable.Units == 0 {
		t.Fatalf("a newer healthy Fable response must clear the rejection: %+v", fable)
	}
}

// The 5h window is shared. An old rejection left in one model's observations must lose to a
// newer healthy response that came through another model.
func TestModelCapacityNewerHealthyResponseOverridesOlderRejectionInAnotherModel(t *testing.T) {
	manager, h := newClaudeModelsHandler(t, "claude-a", "pro", "cap-test-opus-5", "cap-test-sonnet-5")
	markClaudeResponse(t, manager, "claude-a", "cap-test-opus-5", fiveHourRejected(time.Now().Add(3*time.Hour)), rateLimited, true)
	time.Sleep(2 * time.Millisecond) // observation times must differ
	markClaudeResponse(t, manager, "claude-a", "cap-test-sonnet-5", opusAllowed(), nil, false)

	for _, name := range []string{"cap-test-opus-5", "cap-test-sonnet-5"} {
		if m := modelNamed(t, mustModels(t, h), name); m.Units == 0 {
			t.Fatalf("%s: the newer healthy response must win over the older rejection: %+v", name, m)
		}
	}
}

// A 429 that arrives after a healthy snapshot was cached overrides it at once.
func TestModelCapacityNewerRateLimitOverridesCachedHealthySnapshot(t *testing.T) {
	manager, h := newClaudeModelsHandler(t, "claude-a", "pro", "cap-test-shared")
	markClaudeResponse(t, manager, "claude-a", "cap-test-shared", opusAllowed(), nil, false)
	if m := modelNamed(t, mustModels(t, h), "cap-test-shared"); !closeTo(m.Units, 0.31) {
		t.Fatalf("healthy baseline: %+v", m)
	}

	markClaudeResponse(t, manager, "claude-a", "cap-test-shared", fiveHourRejected(time.Now().Add(3*time.Hour)), rateLimited, true)
	if m := modelNamed(t, mustModels(t, h), "cap-test-shared"); m.Units != 0 {
		t.Fatalf("cached healthy snapshot hid a newer 429: %+v", m)
	}
}

// A rejected window gets no recovery credit for resetting soon: it is closed until the reset passes.
func TestModelCapacityRejectedWindowResettingSoonStaysZero(t *testing.T) {
	manager, h := newClaudeModelsHandler(t, "claude-a", "pro", "cap-test-soon-rejected")
	markClaudeResponse(t, manager, "claude-a", "cap-test-soon-rejected", fiveHourRejected(time.Now().Add(6*time.Minute)), rateLimited, true)

	if m := modelNamed(t, mustModels(t, h), "cap-test-soon-rejected"); m.Units != 0 || m.BindingWindow != "fiveHour" {
		t.Fatalf("rejected window earned reset credit: %+v", m)
	}
}

// Once the reset has passed the window is open again, even though the last response said rejected.
func TestModelCapacityRejectedWindowReopensAfterReset(t *testing.T) {
	manager, h := newClaudeModelsHandler(t, "claude-a", "pro", "cap-test-reopened")
	markClaudeResponse(t, manager, "claude-a", "cap-test-reopened", fiveHourRejected(time.Now().Add(-time.Minute)), rateLimited, true)

	if m := modelNamed(t, mustModels(t, h), "cap-test-reopened"); m.Units == 0 {
		t.Fatalf("window past its reset must not stay closed: %+v", m)
	}
}

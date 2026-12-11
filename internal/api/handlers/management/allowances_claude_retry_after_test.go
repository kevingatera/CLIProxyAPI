package management

import (
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The Fable 429 of upstream issue #5915 names no reset time for the window, only Retry-After
// (121180 s, about 33.7 h). The window stays closed for that long, not for the 15 minutes a
// header snapshot normally lives.
func TestClaudeClosedWindowLastsForRetryAfterWhenWindowHasNoReset(t *testing.T) {
	observed := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	auth := &coreauth.Auth{ModelStates: map[string]*coreauth.ModelState{"claude-fable-5-2": {Quota: coreauth.QuotaState{
		ObservedAt: observed,
		Signals: map[string]string{
			"Anthropic-Ratelimit-Unified-7d_oi-Status": "rejected",
			"Retry-After": "121180",
		},
	}}}}
	models := claudeModels{"claude-fable-5-2": "claude-fable-5-2"}

	if closed := claudeClosedWindows(auth, models, observed.Add(2*time.Hour)); len(closed) != 1 || closed[0].name != "weekly_fable" {
		t.Fatalf("two hours into a 33 h Retry-After the window must be closed: %+v", closed)
	}
	if closed := claudeClosedWindows(auth, models, observed.Add(34*time.Hour)); len(closed) != 0 {
		t.Fatalf("past Retry-After the window must be open again: %+v", closed)
	}
}

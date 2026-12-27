package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// A busy Claude Code session must keep its account when the quota ranking changes, because
// each account has its own prompt cache. New sessions still follow headroom, and a quota
// rejection still moves the session.
func TestClaudeSessionKeepsAccountWhenRankingChanges(t *testing.T) {
	ctx := context.Background()
	model := "claude-affinity-ranking-model"
	now := time.Now()
	roomy := func() map[string]string {
		return claudeSignals("allowed", .05, now.Add(4*time.Hour), .05, now.Add(48*time.Hour))
	}
	tight := func() map[string]string {
		return claudeSignals("allowed", .80, now.Add(4*time.Hour), .80, now.Add(48*time.Hour))
	}

	var reject string
	quota := NewQuotaAwareSelector()
	quota.manualRefresh = true
	affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: quota, TTL: time.Hour, RebindOn: SessionAffinityRebindOnQuota,
	})
	defer affinity.Stop()
	m := NewManager(nil, affinity, nil)
	m.SetConfig(&config.Config{Routing: config.RoutingConfig{Policy: config.RoutingPolicy{
		Enabled:  true,
		Defaults: config.RoutingPolicyRule{Route: []config.RoutingPolicyRoute{{Provider: "claude"}}},
	}}})
	m.RegisterExecutor(scriptedFailoverExecutor{
		provider: "claude",
		execute: func(_ context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			if a.ID == reject {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota"}
			}
			return cliproxyexecutor.Response{Payload: []byte(a.ID)}, nil
		},
	})
	for _, id := range []string{"claude-a", "claude-b"} {
		if _, err := m.Register(WithSkipPersist(ctx), claudeAuth(id)); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	rank := func(a, b map[string]string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		observed(m.auths["claude-a"], time.Now(), a)
		observed(m.auths["claude-b"], time.Now(), b)
	}
	send := func(session string) string {
		t.Helper()
		resp, err := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{
			Headers: http.Header{"X-Claude-Code-Session-Id": []string{session}},
		})
		if err != nil {
			t.Fatalf("Execute(%s): %v", session, err)
		}
		return string(resp.Payload)
	}

	rank(roomy(), tight())
	if got := send("busy"); got != "claude-a" {
		t.Fatalf("first request = %s, want the roomier claude-a", got)
	}
	rank(tight(), roomy())
	for i := 0; i < 5; i++ {
		if got := send("busy"); got != "claude-a" {
			t.Fatalf("busy session moved to %s when the ranking changed", got)
		}
	}
	if got := send("new"); got != "claude-b" {
		t.Fatalf("new session = %s, want the roomier claude-b", got)
	}
	reject = "claude-a"
	if got := send("busy"); got != "claude-b" {
		t.Fatalf("after 429 = %s, want claude-b", got)
	}
	reject = ""
	rank(roomy(), tight())
	if got := send("busy"); got != "claude-b" {
		t.Fatalf("after failover = %s, want to stay on claude-b", got)
	}
}

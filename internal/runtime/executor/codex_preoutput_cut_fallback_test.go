package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const codexPreoutputCutModel = "gpt-preoutput-cut-test"
const codexPreoutputCutUnified = "cliproxy/preoutput-cut-test"

// preoutputFallbackExecutor serves the second unified route.
type preoutputFallbackExecutor struct {
	mu       sync.Mutex
	attempts []string
}

func (e *preoutputFallbackExecutor) Identifier() string { return "preoutput-fallback" }

func (e *preoutputFallbackExecutor) Execute(_ context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.attempts = append(e.attempts, auth.ID+"/"+req.Model)
	e.mu.Unlock()
	return cliproxyexecutor.Response{Payload: []byte(`{"choices":[{"message":{"content":"FALLBACK_OK"}}]}`)}, nil
}

func (e *preoutputFallbackExecutor) ExecuteStream(_ context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.attempts = append(e.attempts, auth.ID+"/"+req.Model)
	e.mu.Unlock()
	ch := make(chan cliproxyexecutor.StreamChunk, 2)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"id\":\"chatcmpl-fallback\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"FALLBACK_OK\"},\"finish_reason\":null}]}\n\n")}
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *preoutputFallbackExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	return auth, nil
}

func (e *preoutputFallbackExecutor) CountTokens(_ context.Context, _ *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{}`)}, nil
}

func (e *preoutputFallbackExecutor) HttpRequest(_ context.Context, _ *cliproxyauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("not supported")
}

func (e *preoutputFallbackExecutor) recorded() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.attempts...)
}

// A Codex stream that sends only keepalives and then closes cleanly (or aborts) well before
// any output must fall back to the next route of the unified model, without cooling the
// Codex credential. The 76s advance mirrors the field failure; it stays under the held
// threshold, so the too-long path must not trigger.
func TestCodexPreoutputCutFallsBackToNextUnifiedRoute(t *testing.T) {
	cases := []struct {
		name   string
		suffix string
		buffer bool
		abort  bool
	}{
		{"unbuffered clean close", "unbuffered-clean", false, false},
		{"buffered clean close", "buffered-clean", true, false},
		{"unbuffered abort", "unbuffered-abort", false, true},
		{"buffered abort", "buffered-abort", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
			clock, started := withSignalledMockClock(t, t0)
			var mu sync.Mutex
			var codexAttempts []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				mu.Lock()
				codexAttempts = append(codexAttempts, account)
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				for range 2 {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", codexKeepaliveEvent)
				}
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-started:
				case <-time.After(10 * time.Second):
				case <-r.Context().Done():
					return
				}
				clock.advance(76 * time.Second)
				if tc.abort {
					panic(http.ErrAbortHandler)
				}
			}))
			t.Cleanup(server.Close)

			cfg := &config.Config{}
			cfg.Codex.StreamBootstrapBuffering = tc.buffer
			cfg.Routing.UnifiedModels = config.UnifiedModels{
				Enabled: true,
				Models: []config.UnifiedModel{{
					ID: "preoutput-cut-test",
					Routes: []config.UnifiedModelRoute{
						{Provider: "codex", Source: codexPreoutputCutModel, Model: codexPreoutputCutModel, Plan: "included", Priority: 20},
						{Provider: "preoutput-fallback", Source: "fallback-native-cut", Model: "fallback-wire-cut", Plan: "included", Priority: 10},
					},
				}},
			}
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
			manager.SetRetryConfig(0, 0, 2)
			manager.SetConfig(cfg)
			fallback := &preoutputFallbackExecutor{}
			manager.RegisterExecutor(NewCodexExecutor(cfg))
			manager.RegisterExecutor(fallback)

			codexAuthID := "codex-preoutput-cut-" + tc.suffix
			fallbackAuthID := "preoutput-fallback-" + tc.suffix
			registry.GetGlobalRegistry().RegisterClient(codexAuthID, "codex", []*registry.ModelInfo{{ID: codexPreoutputCutModel}, {ID: codexPreoutputCutUnified}})
			registry.GetGlobalRegistry().RegisterClient(fallbackAuthID, "preoutput-fallback", []*registry.ModelInfo{{ID: "fallback-native-cut"}, {ID: codexPreoutputCutUnified}})
			t.Cleanup(func() {
				registry.GetGlobalRegistry().UnregisterClient(codexAuthID)
				registry.GetGlobalRegistry().UnregisterClient(fallbackAuthID)
			})
			if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{
				ID: codexAuthID, Provider: "codex", Status: cliproxyauth.StatusActive,
				Attributes: map[string]string{"priority": "100", "base_url": server.URL, "api_key": "account-a"},
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{
				ID: fallbackAuthID, Provider: "preoutput-fallback", Status: cliproxyauth.StatusActive,
			}); errRegister != nil {
				t.Fatal(errRegister)
			}

			payload := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":true}`, codexPreoutputCutUnified))
			req := cliproxyexecutor.Request{Model: codexPreoutputCutUnified, Payload: payload}
			opts := cliproxyexecutor.Options{
				Stream:          true,
				SourceFormat:    sdktranslator.FormatOpenAI,
				ResponseFormat:  sdktranslator.FormatOpenAI,
				OriginalRequest: payload,
			}
			result, errStream := manager.ExecuteStream(context.Background(), []string{"codex", "preoutput-fallback"}, req, opts)
			if errStream != nil {
				t.Fatalf("pre-output cut must fall back to the next unified route, got error: %v", errStream)
			}
			body, chunkErr := drainChunks(result)
			if chunkErr != nil {
				t.Fatalf("pre-output cut must fall back to the next unified route, got chunk error: %v (body %s)", chunkErr, body)
			}
			if !strings.Contains(body, "FALLBACK_OK") {
				t.Fatalf("stream body missing second-route answer: %s", body)
			}

			mu.Lock()
			gotCodexAttempts := append([]string(nil), codexAttempts...)
			mu.Unlock()
			if len(gotCodexAttempts) != 1 || gotCodexAttempts[0] != "account-a" {
				t.Fatalf("codex attempts = %v, want [account-a] only", gotCodexAttempts)
			}
			attempts := fallback.recorded()
			if len(attempts) != 1 || attempts[0] != fallbackAuthID+"/fallback-wire-cut" {
				t.Fatalf("fallback attempts = %v, want [%s/fallback-wire-cut]", attempts, fallbackAuthID)
			}

			updated, ok := manager.GetByID(codexAuthID)
			if !ok {
				t.Fatalf("codex auth %s not found after stream", codexAuthID)
			}
			if updated.Unavailable || !updated.NextRetryAfter.IsZero() || updated.Quota.Exceeded {
				t.Fatalf("codex credential was cooled for a pre-output cut (unavailable=%v nextRetryAfter=%v quotaExceeded=%v), want no cooldown",
					updated.Unavailable, updated.NextRetryAfter, updated.Quota.Exceeded)
			}
		})
	}
}

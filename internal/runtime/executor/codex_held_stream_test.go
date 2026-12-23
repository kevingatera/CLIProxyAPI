package executor

import (
	"context"
	"errors"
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

const codexHeldStreamModel = "gpt-6-held-test"
const codexHeldStreamMessage = "The answer was too long to finish in one go. Ask for it in smaller parts."

const (
	heldShapeBare = iota
	heldShapeKeepalive
	heldShapeCustomTool
	heldShapeDoneOnlyTool
	heldShapeUnannouncedText
)

// withSignalledMockClock installs the mock bootstrap clock and signals once the executor's
// response-start timestamp has been taken, so a test server can advance time from that point.
func withSignalledMockClock(t *testing.T, start time.Time) (*mockClock, <-chan struct{}) {
	t.Helper()
	clock := withMockClock(t, start)
	started := make(chan struct{})
	var once sync.Once
	cleanup := setCodexBootstrapNowForTest(func() time.Time {
		now := clock.now()
		once.Do(func() { close(started) })
		return now
	})
	t.Cleanup(cleanup)
	return clock, started
}

// codexHeldStreamServer stalls account-a in the given shape, advances the mock clock, then ends
// the stream. With abort it panics with http.ErrAbortHandler, so the client sees a connection
// error rather than a clean close. Account-b completes normally.
func codexHeldStreamServer(t *testing.T, clock *mockClock, started <-chan struct{}, advance time.Duration, shape int, abort bool, mu *sync.Mutex, attempts *[]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		*attempts = append(*attempts, account)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if account == "account-a" {
			switch shape {
			case heldShapeKeepalive:
				_, _ = fmt.Fprintf(w, "data: %s\n\n", codexKeepaliveEvent)
			case heldShapeCustomTool:
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"ct_1\",\"type\":\"custom_tool_call\",\"call_id\":\"call_1\",\"name\":\"apply_patch\",\"input\":\"\"}}\n\n")
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.custom_tool_call_input.delta\",\"output_index\":0,\"item_id\":\"ct_1\",\"delta\":\"*** Begin Patch\\n*** Update File: notes.txt\\n\"}\n\n")
			case heldShapeDoneOnlyTool:
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"lookup\",\"arguments\":\"{}\"}}\n\n")
			case heldShapeUnannouncedText:
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"item_id\":\"msg_1\",\"delta\":\"hello\"}\n\n")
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
			clock.advance(advance)
			if abort {
				panic(http.ErrAbortHandler)
			}
			return
		}
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_b\",\"model\":%q}}\n\n", codexHeldStreamModel)
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"item_id\":\"msg_b\",\"delta\":\"MOCK_B\"}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_b\",\"status\":\"completed\",\"output\":[]}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func codexHeldStreamManager(t *testing.T, server *httptest.Server, suffix string, buffering bool) (*cliproxyauth.Manager, string) {
	t.Helper()
	manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 2)
	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = buffering
	manager.RegisterExecutor(NewCodexExecutor(cfg))

	authA := "codex-held-a-" + suffix
	authB := "codex-held-b-" + suffix
	registry.GetGlobalRegistry().RegisterClient(authA, "codex", []*registry.ModelInfo{{ID: codexHeldStreamModel}})
	registry.GetGlobalRegistry().RegisterClient(authB, "codex", []*registry.ModelInfo{{ID: codexHeldStreamModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authA)
		registry.GetGlobalRegistry().UnregisterClient(authB)
	})
	if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{
		ID: authA, Provider: "codex", Status: cliproxyauth.StatusActive,
		Attributes: map[string]string{"priority": "100", "base_url": server.URL, "api_key": "account-a"},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{
		ID: authB, Provider: "codex", Status: cliproxyauth.StatusActive,
		Attributes: map[string]string{"priority": "0", "base_url": server.URL, "api_key": "account-b"},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	return manager, authA
}

func codexHeldStreamRequest(chat bool) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	if chat {
		req := cliproxyexecutor.Request{
			Model:   codexHeldStreamModel,
			Payload: []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":true}`, codexHeldStreamModel)),
		}
		return req, cliproxyexecutor.Options{
			Stream:          true,
			SourceFormat:    sdktranslator.FormatOpenAI,
			ResponseFormat:  sdktranslator.FormatOpenAI,
			OriginalRequest: req.Payload,
		}
	}
	req := cliproxyexecutor.Request{
		Model:   codexHeldStreamModel,
		Payload: []byte(fmt.Sprintf(`{"model":%q,"input":"hello","stream":true}`, codexHeldStreamModel)),
	}
	return req, cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FromString("openai-response"),
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: req.Payload,
	}
}

func codexHeldStreamTerminalError(result *cliproxyexecutor.StreamResult, errStream error) (error, string) {
	if errStream != nil {
		return errStream, ""
	}
	if result == nil {
		return nil, ""
	}
	body, chunkErr := drainChunks(result)
	return chunkErr, body
}

// A stream upstream holds past ten minutes and then cuts without any output item starting must
// fail the request with the too-long message, without trying account-b and without cooling
// account-a. The mock aborts the connection, so the executor sees a read error, not a clean
// close. The error arrives as the ExecuteStream error before the stream commits, or as a chunk
// error after keepalive frames already reached the client.
func TestCodexHeldStreamTooLongStopsWithoutRetry(t *testing.T) {
	cases := []struct {
		name   string
		suffix string
		buffer bool
		shape  int
		chat   bool
	}{
		{"unbuffered bare", "unbuffered-bare", false, heldShapeBare, false},
		{"unbuffered keepalive", "unbuffered-keepalive", false, heldShapeKeepalive, false},
		{"buffered bare", "buffered-bare", true, heldShapeBare, false},
		{"buffered keepalive", "buffered-keepalive", true, heldShapeKeepalive, false},
		{"chat unbuffered bare", "chat-unbuffered-bare", false, heldShapeBare, true},
		{"chat buffered keepalive", "chat-buffered-keepalive", true, heldShapeKeepalive, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
			clock, started := withSignalledMockClock(t, t0)
			var mu sync.Mutex
			var attempts []string
			server := codexHeldStreamServer(t, clock, started, 11*time.Minute, tc.shape, true, &mu, &attempts)
			manager, authA := codexHeldStreamManager(t, server, tc.suffix, tc.buffer)

			req, opts := codexHeldStreamRequest(tc.chat)
			result, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, req, opts)
			terminalErr, body := codexHeldStreamTerminalError(result, errStream)
			if terminalErr == nil {
				t.Fatalf("expected held-stream error, stream succeeded with: %s", body)
			}
			if !strings.Contains(terminalErr.Error(), codexHeldStreamMessage) {
				t.Fatalf("error = %q, want it to carry %q", terminalErr.Error(), codexHeldStreamMessage)
			}
			var statusCoder interface{ StatusCode() int }
			if !errors.As(terminalErr, &statusCoder) || statusCoder.StatusCode() != http.StatusUnprocessableEntity {
				t.Fatalf("error status = %v, want 422", terminalErr)
			}

			mu.Lock()
			gotAttempts := append([]string(nil), attempts...)
			mu.Unlock()
			if len(gotAttempts) != 1 || gotAttempts[0] != "account-a" {
				t.Fatalf("attempts = %v, want [account-a] only", gotAttempts)
			}

			updated, ok := manager.GetByID(authA)
			if !ok {
				t.Fatalf("auth %s not found after stream", authA)
			}
			if updated.Unavailable || !updated.NextRetryAfter.IsZero() || updated.Quota.Exceeded {
				t.Fatalf("account-a was cooled (unavailable=%v nextRetryAfter=%v quotaExceeded=%v), want no cooldown",
					updated.Unavailable, updated.NextRetryAfter, updated.Quota.Exceeded)
			}
		})
	}
}

// A stream that started a custom tool call and is then cut after a long hold produced output,
// so it must not be reported as too long: the client keeps the incomplete-stream error.
func TestCodexCustomToolStreamCutAfterLongHoldIsNotTooLong(t *testing.T) {
	for _, buffering := range []bool{false, true} {
		name := "unbuffered"
		suffix := "custom-unbuffered"
		if buffering {
			name = "buffered"
			suffix = "custom-buffered"
		}
		t.Run(name, func(t *testing.T) {
			t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
			clock, started := withSignalledMockClock(t, t0)
			var mu sync.Mutex
			var attempts []string
			server := codexHeldStreamServer(t, clock, started, 14*time.Minute, heldShapeCustomTool, true, &mu, &attempts)
			manager, _ := codexHeldStreamManager(t, server, suffix, buffering)

			req, opts := codexHeldStreamRequest(false)
			result, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, req, opts)
			terminalErr, body := codexHeldStreamTerminalError(result, errStream)
			if terminalErr == nil {
				t.Fatalf("expected incomplete-stream error, stream succeeded with: %s", body)
			}
			if strings.Contains(terminalErr.Error(), codexHeldStreamMessage) {
				t.Fatalf("error = %q, must not report a started tool call as too long", terminalErr.Error())
			}
			if !strings.Contains(terminalErr.Error(), "stream closed before response.completed") {
				t.Fatalf("error = %q, want the incomplete-stream error", terminalErr.Error())
			}

			mu.Lock()
			gotAttempts := append([]string(nil), attempts...)
			mu.Unlock()
			if len(gotAttempts) != 1 || gotAttempts[0] != "account-a" {
				t.Fatalf("attempts = %v, want [account-a] only", gotAttempts)
			}
		})
	}
}

// A payload-free close well under the threshold keeps today's behaviour: fail over to account-b.
func TestCodexShortStreamCloseStillFailsOver(t *testing.T) {
	for _, buffering := range []bool{false, true} {
		name := "unbuffered"
		suffix := "short-unbuffered"
		if buffering {
			name = "buffered"
			suffix = "short-buffered"
		}
		t.Run(name, func(t *testing.T) {
			t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
			clock, started := withSignalledMockClock(t, t0)
			var mu sync.Mutex
			var attempts []string
			server := codexHeldStreamServer(t, clock, started, 5*time.Minute, heldShapeBare, false, &mu, &attempts)
			manager, _ := codexHeldStreamManager(t, server, suffix, buffering)

			req, opts := codexHeldStreamRequest(false)
			result, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, req, opts)
			if errStream != nil {
				t.Fatalf("short close must fail over, got error: %v", errStream)
			}
			body, chunkErr := drainChunks(result)
			if chunkErr != nil {
				t.Fatalf("short close must fail over, got chunk error: %v", chunkErr)
			}
			if !strings.Contains(body, "MOCK_B") || !strings.Contains(body, "response.completed") {
				t.Fatalf("stream body missing account-b completion: %s", body)
			}

			mu.Lock()
			gotAttempts := append([]string(nil), attempts...)
			mu.Unlock()
			if len(gotAttempts) != 2 || gotAttempts[0] != "account-a" || gotAttempts[1] != "account-b" {
				t.Fatalf("attempts = %v, want [account-a account-b]", gotAttempts)
			}
		})
	}
}

// Output that skipped its output_item.added announcement is still output: a cut after a long
// hold must not be reported as a too-long answer.
func TestCodexUnannouncedOutputCutAfterLongHoldIsNotTooLong(t *testing.T) {
	shapes := []struct {
		name  string
		shape int
	}{
		{"done-only tool call", heldShapeDoneOnlyTool},
		{"text delta without added", heldShapeUnannouncedText},
	}
	for _, sh := range shapes {
		for _, buffering := range []bool{false, true} {
			name := sh.name + " unbuffered"
			suffix := fmt.Sprintf("unannounced-%d-unbuffered", sh.shape)
			if buffering {
				name = sh.name + " buffered"
				suffix = fmt.Sprintf("unannounced-%d-buffered", sh.shape)
			}
			t.Run(name, func(t *testing.T) {
				t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
				clock, started := withSignalledMockClock(t, t0)
				var mu sync.Mutex
				var attempts []string
				server := codexHeldStreamServer(t, clock, started, 11*time.Minute, sh.shape, true, &mu, &attempts)
				manager, _ := codexHeldStreamManager(t, server, suffix, buffering)

				req, opts := codexHeldStreamRequest(false)
				result, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, req, opts)
				terminalErr, _ := codexHeldStreamTerminalError(result, errStream)
				if terminalErr != nil && strings.Contains(terminalErr.Error(), codexHeldStreamMessage) {
					t.Fatalf("error = %q, must not report delivered output as too long", terminalErr.Error())
				}
			})
		}
	}
}

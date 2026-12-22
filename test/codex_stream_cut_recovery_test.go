package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	openaihandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// These tests drive the real /v1/chat/completions handler, the conductor and the Codex executor
// against an upstream that ends its HTTP 200 stream cleanly without response.completed. That is
// what the ChatGPT Codex backend did to a long Open WebUI agent run: the client had already
// received a complete tool call, then got "stream closed before response.completed" and the run
// stopped.

const streamCutModel = "gpt-6-astra"

var (
	cutHandshake = []string{
		`{"type":"response.created","response":{"id":"resp_cut","model":"gpt-6-astra","status":"in_progress","output":[]}}`,
		`{"type":"response.in_progress","response":{"id":"resp_cut","model":"gpt-6-astra","status":"in_progress","output":[]}}`,
	}
	cutToolCall = []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"lookup","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"q\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"\"x\"}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":1,"arguments":"{\"q\":\"x\"}"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"x\"}","status":"completed"}}`,
	}
	cutMidText = []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"partial"}`,
	}
	completeText = []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_b","type":"message","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","item_id":"msg_b","output_index":0,"content_index":0,"delta":"FROM_B"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_b","type":"message","role":"assistant","content":[{"type":"output_text","text":"FROM_B"}]}}`,
		`{"type":"response.completed","response":{"id":"resp_b","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
	}
)

type streamCutHarness struct {
	mu       sync.Mutex
	attempts []string
	server   *httptest.Server
	engine   *gin.Engine
	logs     *logtest.Hook
}

// newStreamCutHarness serves events[account] to each account and registers one Codex credential per
// account, tried in the order given.
func newStreamCutHarness(t *testing.T, buffering bool, accounts []string, events map[string][]string) *streamCutHarness {
	t.Helper()
	h := &streamCutHarness{}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		h.mu.Lock()
		h.attempts = append(h.attempts, account)
		h.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, event := range events[account] {
			if _, errWrite := fmt.Fprintf(w, "data: %s\n\n", event); errWrite != nil {
				t.Errorf("write SSE: %v", errWrite)
				return
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
		// Return without response.completed unless the events carry it: the body ends cleanly.
	}))
	t.Cleanup(h.server.Close)

	manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, len(accounts))
	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = buffering
	manager.RegisterExecutor(runtimeexecutor.NewCodexExecutor(cfg))
	for i, account := range accounts {
		authID := fmt.Sprintf("%s-%s", strings.ReplaceAll(t.Name(), "/", "-"), account)
		registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: streamCutModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{
			ID: authID, Provider: "codex", Status: cliproxyauth.StatusActive,
			Attributes: map[string]string{"priority": fmt.Sprint(100 - i), "base_url": h.server.URL, "api_key": account},
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
	}

	gin.SetMode(gin.TestMode)
	h.logs = logtest.NewGlobal()
	t.Cleanup(h.logs.Reset)
	h.engine = gin.New()
	h.engine.Use(logging.GinLogrusLogger())
	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	h.engine.POST("/v1/chat/completions", openaihandlers.NewOpenAIAPIHandler(base).ChatCompletions)
	h.engine.POST("/v1/responses", openaihandlers.NewOpenAIResponsesAPIHandler(base).Responses)
	return h
}

func (h *streamCutHarness) chat(t *testing.T, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}]}`, streamCutModel, stream)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	h.engine.ServeHTTP(recorder, req)
	return recorder
}

func (h *streamCutHarness) gotAttempts() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.attempts...)
}

// logLine returns the first log entry containing marker, or nil.
func (h *streamCutHarness) logLine(marker string) *log.Entry {
	for _, entry := range h.logs.AllEntries() {
		if strings.Contains(entry.Message, marker) {
			return entry
		}
	}
	return nil
}

// chatDataFrames returns the JSON payloads of an SSE chat completions body and whether it ended
// with [DONE].
func chatDataFrames(t *testing.T, body string) ([]map[string]any, bool) {
	t.Helper()
	var frames []map[string]any
	done := false
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var frame map[string]any
		if errUnmarshal := json.Unmarshal([]byte(data), &frame); errUnmarshal != nil {
			t.Fatalf("invalid SSE frame %q: %v", data, errUnmarshal)
		}
		frames = append(frames, frame)
	}
	return frames, done
}

func finishReasons(frames []map[string]any) []string {
	var reasons []string
	for _, frame := range frames {
		choices, _ := frame["choices"].([]any)
		for _, choice := range choices {
			if reason, ok := choice.(map[string]any)["finish_reason"].(string); ok && reason != "" {
				reasons = append(reasons, reason)
			}
		}
	}
	return reasons
}

func errorFrames(frames []map[string]any) []map[string]any {
	var out []map[string]any
	for _, frame := range frames {
		if errorObj, ok := frame["error"].(map[string]any); ok {
			out = append(out, errorObj)
		}
	}
	return out
}

// Nothing reached the chat client before the cut, so the conductor treats it as an empty stream
// and runs the request on the next credential; the client sees only the second, complete answer.
func TestCodexChatStreamCutBeforeOutputRetries(t *testing.T) {
	for _, buffering := range []bool{false, true} {
		t.Run(fmt.Sprintf("buffering=%t", buffering), func(t *testing.T) {
			h := newStreamCutHarness(t, buffering, []string{"account-a", "account-b"}, map[string][]string{
				"account-a": cutHandshake,
				"account-b": append(append([]string(nil), cutHandshake...), completeText...),
			})
			recorder := h.chat(t, true)

			frames, done := chatDataFrames(t, recorder.Body.String())
			if errs := errorFrames(frames); len(errs) > 0 {
				t.Fatalf("client got an error frame %v, want the retried answer:\n%s", errs[0], recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), "FROM_B") || !done {
				t.Fatalf("client did not get the complete answer from the second credential:\n%s", recorder.Body.String())
			}
			if got := finishReasons(frames); len(got) != 1 || got[0] != "stop" {
				t.Fatalf("finish reasons = %v, want [stop]", got)
			}
			if got := h.gotAttempts(); len(got) != 2 || got[0] != "account-a" || got[1] != "account-b" {
				t.Fatalf("upstream attempts = %v, want [account-a account-b]", got)
			}
		})
	}
}

// The client already holds a complete tool call when the stream is cut. Replaying would repeat it
// and an error ends the agent run, so the turn is closed as a tool-call turn from what upstream
// sent, and the cut is still logged as a warning.
func TestCodexChatStreamCutAfterCompleteToolCallFinishesTurn(t *testing.T) {
	for _, buffering := range []bool{false, true} {
		t.Run(fmt.Sprintf("buffering=%t", buffering), func(t *testing.T) {
			h := newStreamCutHarness(t, buffering, []string{"account-a", "account-b"}, map[string][]string{
				"account-a": append(append([]string(nil), cutHandshake...), cutToolCall...),
				"account-b": append(append([]string(nil), cutHandshake...), completeText...),
			})
			recorder := h.chat(t, true)

			frames, done := chatDataFrames(t, recorder.Body.String())
			if errs := errorFrames(frames); len(errs) > 0 {
				t.Fatalf("client got an error frame %v after a complete tool call:\n%s", errs[0], recorder.Body.String())
			}
			if !done {
				t.Fatalf("stream did not end with [DONE]:\n%s", recorder.Body.String())
			}
			if got := finishReasons(frames); len(got) != 1 || got[0] != "tool_calls" {
				t.Fatalf("finish reasons = %v, want [tool_calls]", got)
			}
			if !strings.Contains(recorder.Body.String(), `"name":"lookup"`) {
				t.Fatalf("tool call missing from the stream:\n%s", recorder.Body.String())
			}
			if got := h.gotAttempts(); len(got) != 1 || got[0] != "account-a" {
				t.Fatalf("upstream attempts = %v, want only [account-a]: output had reached the client", got)
			}
			entry := h.logLine("codex stream cut")
			if entry == nil || entry.Level != log.WarnLevel {
				t.Fatalf("missing warning for the cut stream, got %v", entry)
			}
			for _, want := range []string{"outcome=finished the turn", "upstream_end=clean close", "last_event=response.output_item.done", "last_done_item=function_call", "open_items=[]"} {
				if !strings.Contains(entry.Message, want) {
					t.Fatalf("cut warning %q lacks %q", entry.Message, want)
				}
			}
			if strings.Contains(entry.Message, `"q"`) || strings.Contains(entry.Message, "lookup") {
				t.Fatalf("cut warning leaks generated content: %q", entry.Message)
			}
		})
	}
}

// A cut in the middle of text cannot be finished or replayed: the client gets the error, and the
// access log reports the failure instead of a plain 200.
func TestCodexChatStreamCutMidTextReportsFailure(t *testing.T) {
	h := newStreamCutHarness(t, false, []string{"account-a", "account-b"}, map[string][]string{
		"account-a": append(append([]string(nil), cutHandshake...), cutMidText...),
		"account-b": append(append([]string(nil), cutHandshake...), completeText...),
	})
	recorder := h.chat(t, true)

	frames, done := chatDataFrames(t, recorder.Body.String())
	errs := errorFrames(frames)
	if len(errs) != 1 || done {
		t.Fatalf("want exactly one error frame and no [DONE], got errors=%v done=%t:\n%s", errs, done, recorder.Body.String())
	}
	if got := errs[0]["code"]; got != "request_timeout" {
		t.Fatalf("error code = %v, want request_timeout", got)
	}
	if strings.Contains(recorder.Body.String(), "FROM_B") {
		t.Fatal("a cut after output reached the client must not be replayed on another credential")
	}
	if got := h.gotAttempts(); len(got) != 1 {
		t.Fatalf("upstream attempts = %v, want one", got)
	}
	cut := h.logLine("codex stream cut")
	if cut == nil || !strings.Contains(cut.Message, "outcome=sent the error to the client") || !strings.Contains(cut.Message, "open_items=[message]") {
		t.Fatalf("cut warning = %v, want the client-error outcome with the open message item", cut)
	}
	access := h.logLine(`"/v1/chat/completions"`)
	if access == nil {
		t.Fatal("no access log line")
	}
	if access.Level != log.WarnLevel || !strings.Contains(access.Message, "stream failed 408") {
		t.Fatalf("access log = [%s] %q, want a warning that says the stream failed with 408", access.Level, access.Message)
	}
}

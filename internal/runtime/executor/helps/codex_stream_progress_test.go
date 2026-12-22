package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func observeAll(events ...string) *CodexStreamProgress {
	progress := NewCodexStreamProgress()
	for _, event := range events {
		progress.Observe([]byte(event))
	}
	return progress
}

const (
	progressCreated     = `{"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra","status":"in_progress","usage":{"input_tokens":3}}}`
	progressCallAdded   = `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","name":"lookup","arguments":""}}`
	progressCallDone    = `{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","name":"lookup","arguments":"{\"q\":\"secret\"}"}}`
	progressMsgAdded    = `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`
	progressMsgDone     = `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"secret"}]}}`
	progressSearchAdded = `{"type":"response.output_item.added","output_index":2,"item":{"id":"ws_1","type":"web_search_call"}}`
	progressSearchDone  = `{"type":"response.output_item.done","output_index":2,"item":{"id":"ws_1","type":"web_search_call"}}`
)

func TestCodexStreamProgressToolTurnComplete(t *testing.T) {
	cases := []struct {
		name   string
		events []string
		want   bool
	}{
		{name: "finished tool call", events: []string{progressCreated, progressMsgAdded, progressMsgDone, progressCallAdded, progressCallDone}, want: true},
		{name: "tool call still streaming", events: []string{progressCreated, progressCallAdded}},
		{name: "text finished but a tool call could follow", events: []string{progressCreated, progressMsgAdded, progressMsgDone}},
		{name: "tool call finished, next item open", events: []string{progressCreated, progressCallAdded, progressCallDone, progressMsgAdded}},
		{name: "server-side tool last", events: []string{progressCreated, progressCallAdded, progressCallDone, progressSearchAdded, progressSearchDone}},
		{name: "handshake only", events: []string{progressCreated}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := observeAll(tc.events...).ToolTurnComplete(); got != tc.want {
				t.Fatalf("ToolTurnComplete() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCodexStreamProgressSynthesizeCompletedKeepsEnvelopeWithoutUsage(t *testing.T) {
	completed := observeAll(progressCreated, progressCallAdded, progressCallDone).SynthesizeCompleted()
	if got := ojson.GetBytes(completed, "type").String(); got != "response.completed" {
		t.Fatalf("type = %q", got)
	}
	if got := ojson.GetBytes(completed, "response.id").String(); got != "resp_1" {
		t.Fatalf("response.id = %q, want the upstream id", got)
	}
	if got := ojson.GetBytes(completed, "response.status").String(); got != "completed" {
		t.Fatalf("response.status = %q", got)
	}
	if ojson.GetBytes(completed, "response.usage").Exists() {
		t.Fatalf("synthesized completion must not claim usage upstream never reported: %s", completed)
	}
	if got := ojson.GetBytes(completed, "response.output").Raw; got != "[]" {
		t.Fatalf("response.output = %s, want [] for the caller to fill", got)
	}
}

func TestCodexStreamProgressSummaryHasNoContent(t *testing.T) {
	summary := observeAll(progressCreated, progressMsgAdded, progressMsgDone, progressCallAdded).Summary()
	want := "events=4 last_event=response.output_item.added done_items=1 last_done_item=message open_items=[function_call]"
	if summary != want {
		t.Fatalf("Summary() = %q, want %q", summary, want)
	}
	if strings.Contains(summary, "secret") || strings.Contains(summary, "lookup") {
		t.Fatalf("summary leaks content: %q", summary)
	}
}

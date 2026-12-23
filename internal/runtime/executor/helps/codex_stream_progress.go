package helps

import (
	"fmt"
	"sort"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// CodexStreamProgress follows the shape of one upstream Responses stream so a stream that ends
// without a terminal event can be explained in logs and, when it is safe, finished.
//
// It records event types, output item boundaries and the response envelope only. It never keeps
// text, arguments or any other generated content, so its summary is safe to log.
type CodexStreamProgress struct {
	events    int
	lastEvent string
	// envelope is the latest response object from response.created or response.in_progress.
	envelope []byte
	// open holds the output indexes of items that were added and have not finished yet.
	open map[int64]string
	// unindexedOpen counts added items that carried no output_index.
	unindexedOpen int
	doneItems     int
	// outputEvents counts events other than the response lifecycle and keepalives. Unknown
	// event types count as output, so a new upstream event can only make the held-stream
	// check more cautious.
	outputEvents int
	lastDoneType string
}

// NewCodexStreamProgress returns an empty tracker.
func NewCodexStreamProgress() *CodexStreamProgress {
	return &CodexStreamProgress{open: make(map[int64]string)}
}

// Observe records one upstream data payload (the JSON after "data:").
func (p *CodexStreamProgress) Observe(data []byte) {
	if p == nil {
		return
	}
	eventType := ojson.GetBytesNoCopy(data, "type").String()
	if eventType == "" {
		return
	}
	p.events++
	p.lastEvent = eventType
	if !isCodexLifecycleEvent(eventType) {
		p.outputEvents++
	}
	switch eventType {
	case "response.created", "response.in_progress":
		if envelope := ojson.GetBytesNoCopy(data, "response"); envelope.Exists() && envelope.Type == ojson.JSON {
			p.envelope = []byte(envelope.Raw)
		}
	case "response.output_item.added":
		itemType := ojson.GetBytesNoCopy(data, "item.type").String()
		if index := ojson.GetBytesNoCopy(data, "output_index"); index.Exists() {
			p.open[index.Int()] = itemType
		} else {
			p.unindexedOpen++
		}
	case "response.output_item.done":
		p.doneItems++
		p.lastDoneType = ojson.GetBytesNoCopy(data, "item.type").String()
		if index := ojson.GetBytesNoCopy(data, "output_index"); index.Exists() {
			delete(p.open, index.Int())
		} else if p.unindexedOpen > 0 {
			p.unindexedOpen--
		}
	}
}

// isClientToolCallItem reports item types the client runs itself. After such an item the
// model waits for the tool result, so the turn has nothing left to say.
func isClientToolCallItem(itemType string) bool {
	switch itemType {
	case "function_call", "custom_tool_call":
		return true
	}
	return false
}

// isCodexLifecycleEvent reports events that carry no generated output: the response
// envelope, rate-limit and moderation metadata, and keepalives.
func isCodexLifecycleEvent(eventType string) bool {
	switch eventType {
	case "response.created", "response.in_progress", "response.queued", "codex.rate_limits",
		"codex.response.metadata", "response.metadata", "keepalive":
		return true
	}
	return false
}

// NoOutputStarted reports whether upstream sent nothing but lifecycle events and keepalives,
// so no output of any kind reached the gateway.
func (p *CodexStreamProgress) NoOutputStarted() bool {
	return p == nil || p.outputEvents == 0
}

// ToolTurnComplete reports whether the stream had delivered a finished turn when it was cut:
// every output item that started also finished, and the last one is a tool call the client
// runs. Upstream only had response.completed left to send, apart from a possible further
// parallel tool call, which the model can issue again after it sees this call's result.
func (p *CodexStreamProgress) ToolTurnComplete() bool {
	if p == nil {
		return false
	}
	return p.doneItems > 0 && len(p.open) == 0 && p.unindexedOpen == 0 && isClientToolCallItem(p.lastDoneType)
}

// SynthesizeCompleted builds the response.completed event upstream did not send, from the
// response envelope it did send. The caller fills response.output from the finished items.
// It carries no usage, because upstream never reported any.
func (p *CodexStreamProgress) SynthesizeCompleted() []byte {
	doc := ojson.NewDocString(`{"type":"response.completed","response":{}}`)
	if p != nil && len(p.envelope) > 0 {
		_ = doc.SetRawBytes("response", p.envelope)
	}
	_ = doc.Set("response.status", "completed")
	_ = doc.SetRawBytes("response.output", []byte("[]"))
	_ = doc.Delete("response.usage")
	return doc.Bytes()
}

// Summary describes the stream for a log line, without any of its content.
func (p *CodexStreamProgress) Summary() string {
	if p == nil {
		return "events=0"
	}
	openTypes := make([]string, 0, len(p.open)+p.unindexedOpen)
	for _, itemType := range p.open {
		openTypes = append(openTypes, itemType)
	}
	for i := 0; i < p.unindexedOpen; i++ {
		openTypes = append(openTypes, "unindexed")
	}
	sort.Strings(openTypes)
	return fmt.Sprintf("events=%d last_event=%s done_items=%d last_done_item=%s open_items=[%s]",
		p.events, valueOrNone(p.lastEvent), p.doneItems, valueOrNone(p.lastDoneType), strings.Join(openTypes, ","))
}

func valueOrNone(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

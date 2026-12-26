package logging

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestStreamRequestBodyStorage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  int
		spool bool
	}{
		{"ordinary", 900 << 10, false},
		{"large", 3 << 20, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logger := NewFileRequestLogger(true, dir, "", 10)
			body := bytes.Repeat([]byte("x"), tc.size)
			want := bytes.Clone(body)
			stream, err := logger.LogStreamingRequest("/v1/responses", "POST", nil, body, "storage")
			if err != nil {
				t.Fatal(err)
			}
			body[0] = 'z'
			files, err := filepath.Glob(filepath.Join(dir, "request-body-*.tmp"))
			if err != nil || (len(files) > 0) != tc.spool {
				t.Errorf("spooled %d request bodies, want spool=%t: %v", len(files), tc.spool, err)
			}
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected one final log, got %d: %v", len(entries), err)
			}
			data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
			if err != nil || !bytes.Contains(data, want) {
				t.Fatalf("original body missing: %v", err)
			}
		})
	}
}

func TestStreamBodyOverflowAndDiscard(t *testing.T) {
	logger := NewFileRequestLogger(true, t.TempDir(), "", 10)
	open := func() *FileStreamingLogWriter {
		t.Helper()
		stream, err := logger.LogStreamingRequest("/v1/responses", "POST", nil, []byte("payload"), "slot")
		if err != nil {
			t.Fatal(err)
		}
		writer := stream.(*FileStreamingLogWriter)
		t.Cleanup(func() {
			if writer.chunkChan != nil {
				_ = writer.Discard()
			}
		})
		return writer
	}
	var first *FileStreamingLogWriter
	for i := 0; i < cap(requestBodySlots); i++ {
		w := open()
		if w.requestBodyPath != "" {
			t.Fatal("spooled before reaching limit")
		}
		if i == 0 {
			first = w
		}
	}
	if open().requestBodyPath == "" {
		t.Fatal("overflow retained in memory")
	}
	if err := first.Discard(); err != nil {
		t.Fatal(err)
	}
	if open().requestBodyPath != "" {
		t.Fatal("discard did not return a slot")
	}
}

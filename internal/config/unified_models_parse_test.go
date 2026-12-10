package config

import (
	"strings"
	"testing"
)

// Management writes parse through ParseConfigBytes; they must reject what file loading rejects,
// or an API-accepted config fails at the next restart.
func TestParseConfigBytesRejectsInvalidUnifiedModels(t *testing.T) {
	if _, err := ParseConfigBytes([]byte("routing:\n  unified-models:\n    enabled: true\n")); err == nil {
		t.Fatal("enabled unified models without models were accepted")
	}
}

func TestParseConfigBytesValidatesUnifiedFreePlan(t *testing.T) {
	const settings = `routing:
  unified-models:
    enabled: true
    models:
      - id: muse-ember-1.1
        routes:
          - provider: opencode-go
            source: opencode-go/muse-ember-1.1-free
            model: muse-ember-1.1-free
            plan: `

	cfg, err := ParseConfigBytes([]byte(settings + "free\n"))
	if err != nil {
		t.Errorf("free plan rejected: %v", err)
	} else if got := cfg.Routing.UnifiedModels.Models[0].Routes[0].Plan; got != "free" {
		t.Errorf("plan = %q, want free", got)
	}
	if _, err := ParseConfigBytes([]byte(settings + "unknown\n")); err == nil || !strings.Contains(err.Error(), "plan must be") {
		t.Errorf("unknown plan validation error = %v", err)
	}
}

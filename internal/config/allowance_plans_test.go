package config

import (
	"strings"
	"testing"
)

func TestPlanWeightsDefaultsAndOverrides(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte("routing:\n  allowances:\n    plan-weights:\n      Claude  Max: 6\n      codex plus: 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	weights := cfg.Routing.Allowances.EffectivePlanWeights()
	for plan, want := range map[string]float64{
		"claude max":                        6,  // replaced, whatever its case or spacing
		"codex plus":                        2,  // replaced
		"claude pro":                        1,  // default kept
		"claude ultra":                      10, // default kept
		"codex self_serve_business_prolite": 5,
		"unknown":                           1,
	} {
		if weights[plan] != want {
			t.Errorf("%q = %v, want %v", plan, weights[plan], want)
		}
	}
}

func TestPlanWeightsRejectNonPositiveAndDuplicates(t *testing.T) {
	for name, yaml := range map[string]string{
		"zero":      "plan-weights:\n      claude pro: 0\n",
		"negative":  "plan-weights:\n      claude pro: -1\n",
		"duplicate": "plan-weights:\n      claude pro: 1\n      Claude Pro: 2\n",
	} {
		_, err := ParseConfigBytes([]byte("routing:\n  allowances:\n    " + yaml))
		if err == nil || !strings.Contains(err.Error(), "plan-weights") {
			t.Errorf("%s: err = %v, want a plan-weights error", name, err)
		}
	}
}

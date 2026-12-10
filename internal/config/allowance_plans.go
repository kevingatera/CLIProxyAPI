package config

import (
	"fmt"
	"math"
	"strings"
)

// NormalizePlanName lowercases a plan name and collapses whitespace, so config keys, per-auth
// overrides and the plans in an allowance snapshot compare equal.
func NormalizePlanName(name string) string {
	return strings.Join(strings.Fields(strings.ToLower(name)), " ")
}

// DefaultPlanWeights is the capacity of one account of each plan, in Claude Pro accounts. A key
// is "<provider> <plan>", the way the allowance snapshot names an account; "unknown" covers any
// plan without an entry. Every entry can be replaced through routing.allowances.plan-weights.
//
// Documented by the vendors: claude max is five times claude pro, and claude ultra (formerly
// Max 20x) is ten times claude pro per week; standard Business seats have plus-sized limits.
// Everything marked "guess" has no published multiple: codex plus equals claude pro only because
// both cost the same, and the three Pro tiers are assumed to be the 100, 200 and 500 dollar plans.
func DefaultPlanWeights() map[string]float64 {
	return map[string]float64{
		"claude pro":   1,
		"claude max":   5,
		"claude ultra": 10,

		"codex plus":     1, // guess
		"codex team":     1, // guess: standard Business seat, documented as plus-sized
		"codex business": 1, // guess: standard Business seat, documented as plus-sized

		"codex self_serve_business_prolite": 5,  // guess: weekly-only window, like a Pro tier
		"codex prolite":                     5,  // guess: the 100 dollar Pro tier
		"codex pro":                         10, // guess: the 200 dollar Pro tier
		"codex promax":                      20, // guess: the 500 dollar Pro tier

		"unknown": 1, // guess: conservative
	}
}

// EffectivePlanWeights is the default table with the configured weights laid over it.
func (a AllowancesConfig) EffectivePlanWeights() map[string]float64 {
	weights := DefaultPlanWeights()
	for plan, weight := range a.PlanWeights {
		weights[NormalizePlanName(plan)] = weight
	}
	return weights
}

// ValidatePlanWeights rejects a weight that would zero out, invert or hide an account's
// capacity, and two plan names that normalize to the same key.
func (a AllowancesConfig) ValidatePlanWeights() error {
	seen := map[string]bool{}
	for plan, weight := range a.PlanWeights {
		key := NormalizePlanName(plan)
		if key == "" {
			return fmt.Errorf("routing.allowances.plan-weights: empty plan name")
		}
		if seen[key] {
			return fmt.Errorf("routing.allowances.plan-weights: %q is listed twice", key)
		}
		seen[key] = true
		if math.IsNaN(weight) || math.IsInf(weight, 0) || weight <= 0 {
			return fmt.Errorf("routing.allowances.plan-weights: %q must have a positive weight", key)
		}
	}
	return nil
}

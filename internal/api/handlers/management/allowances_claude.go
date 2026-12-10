package management

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kevingatera/model-capacity/capacity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	claudeAllowanceSource = "cliproxy-claude"
	// claudeAllowanceTTL is how long a response's rate-limit headers stay usable. Claude
	// is only measured when it carries traffic, so the entry ages from the signal time.
	claudeAllowanceTTL  = 15 * time.Minute
	claudeUnifiedPrefix = "anthropic-ratelimit-unified-"
)

var errNoClaudeSignals = errors.New("claude: no rate-limit signals observed")

// isClaudeAllowanceAuth selects Claude OAuth credentials; their allowance comes from the
// unified rate-limit headers of responses already received, never from a new upstream call.
func isClaudeAllowanceAuth(a *coreauth.Auth) bool {
	return a != nil && !a.Disabled && strings.EqualFold(a.Provider, "claude") && a.AuthKind() == coreauth.AuthKindOAuth
}

// claudeWindowFields holds the raw header values of one unified window.
type claudeWindowFields struct{ utilization, status, reset string }

// claudeWindowFieldsOf groups the unified headers by window name (5h, 7d, 7d_oi, ...).
// The overage pseudo-window is not an allowance and is left out.
func claudeWindowFieldsOf(signals map[string]string) map[string]*claudeWindowFields {
	windows := map[string]*claudeWindowFields{}
	for key, value := range signals {
		rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(key)), claudeUnifiedPrefix)
		if !ok {
			continue
		}
		for _, field := range []string{"utilization", "status", "reset"} {
			name, ok := strings.CutSuffix(rest, "-"+field)
			if !ok || name == "overage" {
				continue
			}
			w := windows[name]
			if w == nil {
				w = &claudeWindowFields{}
				windows[name] = w
			}
			switch field {
			case "utilization":
				w.utilization = value
			case "status":
				w.status = strings.ToLower(strings.TrimSpace(value))
			case "reset":
				w.reset = value
			}
		}
	}
	return windows
}

// claudeModelFamily names the model family a per-model weekly window (7d_<suffix>) caps.
// Anthropic's 7d_oi window is the Fable cap; other suffixes are the family name itself.
func claudeModelFamily(suffix string) string {
	if suffix == "oi" {
		return "fable"
	}
	return suffix
}

// claudeAllowanceReport turns one credential's received headers into allowance buckets with
// remainingFraction = 1 - utilization. A window the upstream rejected is empty whatever its
// utilization says. A per-model weekly window names the credential's registered models of that
// family, and is dropped when it has none, since it could not be scoped.
func claudeAllowanceReport(signals map[string]string, models []string) (capacity.Report, error) {
	fields := claudeWindowFieldsOf(signals)
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	group := capacity.Group{DisplayName: "Claude"}
	for _, name := range names {
		w := fields[name]
		remaining := 0.0
		if w.status != "rejected" {
			utilization, err := strconv.ParseFloat(strings.TrimSpace(w.utilization), 64)
			if err != nil || math.IsNaN(utilization) || math.IsInf(utilization, 0) {
				continue
			}
			remaining = min(max(1-utilization, 0), 1)
		}
		bucket := capacity.Bucket{Scope: "account", RemainingFraction: remaining}
		switch family, perModel := strings.CutPrefix(name, "7d_"); {
		case name == "5h":
			bucket.Window = "fiveHour"
		case name == "7d":
			bucket.Window = "weekly"
		case perModel:
			family = claudeModelFamily(family)
			bucket.Scope, bucket.Window = "model", "weekly_"+family
			for _, model := range models {
				if strings.Contains(strings.ToLower(model), family) {
					bucket.Models = append(bucket.Models, model)
				}
			}
			if len(bucket.Models) == 0 {
				continue
			}
		default:
			continue
		}
		if seconds, err := strconv.ParseFloat(strings.TrimSpace(w.reset), 64); err == nil && seconds > 0 {
			bucket.ResetTime = time.Unix(int64(seconds), 0).UTC().Format(time.RFC3339)
		}
		group.Buckets = append(group.Buckets, bucket)
	}
	if len(group.Buckets) == 0 {
		return capacity.Report{}, errNoClaudeSignals
	}
	return capacity.Report{Groups: []capacity.Group{group}}, nil
}

// unknownPlan is the plan of an account whose plan is not named anywhere. It is never guessed.
const unknownPlan = "unknown"

// claudePlanPattern bounds an operator-supplied plan name before it reaches the snapshot.
var claudePlanPattern = regexp.MustCompile(`^[a-z0-9 _-]{1,32}$`)

// claudePlan names the credential's plan the way the snapshot names Codex plans: the bare tier
// (pro, max, ultra), which the weight table keys as "claude <plan>". A config override wins; the
// OAuth profile's rate-limit tier comes next, then its organization type. Only values seen in
// profile responses are named, and anything else stays unknown.
func claudePlan(a *coreauth.Auth, overrides map[string]string) string {
	for _, key := range []string{a.ID, a.FileName} {
		if plan := config.NormalizePlanName(overrides[key]); claudePlanPattern.MatchString(plan) {
			return plan
		}
	}
	switch strings.ToLower(strings.TrimSpace(metadataString(a, "rate_limit_tier"))) {
	case "default_claude_pro":
		return "pro"
	case "default_claude_max_5x":
		return "max"
	case "default_claude_max_20x":
		return "ultra"
	}
	switch strings.ToLower(strings.TrimSpace(metadataString(a, "organization_type"))) {
	case "claude_pro":
		return "pro"
	case "claude_max":
		return "max"
	}
	return unknownPlan
}

func metadataString(a *coreauth.Auth, key string) string {
	value, _ := a.Metadata[key].(string)
	return value
}

// claudeAllowance builds the account entry from the credential's last observed headers.
// Tokens, emails and organisation identifiers never leave it.
func (h *Handler) claudeAllowance(a *coreauth.Auth) allowanceResult {
	if len(a.Quota.Signals) == 0 || a.Quota.ObservedAt.IsZero() {
		return allowanceResult{err: errNoClaudeSignals}
	}
	h.mu.Lock()
	overrides := h.cfg.Routing.Allowances.PlanOverrides
	h.mu.Unlock()
	models := modelIDs(registry.GetGlobalRegistry().GetModelsForClient(a.ID))
	report, err := claudeAllowanceReport(a.Quota.Signals, models)
	if err != nil {
		return allowanceResult{err: err}
	}
	plan := claudePlan(a, overrides)
	report.Groups[0].DisplayName = "Claude " + plan
	return allowanceResult{report: report, plan: plan, handled: true, observedAt: a.Quota.ObservedAt.UTC()}
}

func modelIDs(infos []*registry.ModelInfo) []string {
	ids := make([]string, 0, len(infos))
	for _, info := range infos {
		if info != nil && !slices.Contains(ids, info.ID) {
			ids = append(ids, info.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

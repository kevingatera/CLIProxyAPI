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

// claudeWindow is one unified window as a single response described it.
type claudeWindow struct {
	name      string     // snapshot window name: fiveHour, weekly or weekly_<family>
	family    string     // model family a per-model window caps; empty for account windows
	remaining float64    // 1 - utilization; 0 when rejected
	reset     *time.Time // from the -reset header
	// rejected is the upstream refusing requests on this window, which is different from a
	// window whose allowance is used up: a rejected window stays closed until its reset passes.
	rejected bool
}

// claudeWindows reads the windows one response's headers carry, ordered by name. A window the
// upstream rejected is empty whatever its utilization says.
func claudeWindows(signals map[string]string) []claudeWindow {
	fields := claudeWindowFieldsOf(signals)
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	var windows []claudeWindow
	for _, name := range names {
		w := fields[name]
		window := claudeWindow{rejected: w.status == "rejected"}
		if !window.rejected {
			utilization, err := strconv.ParseFloat(strings.TrimSpace(w.utilization), 64)
			if err != nil || math.IsNaN(utilization) || math.IsInf(utilization, 0) {
				continue
			}
			window.remaining = min(max(1-utilization, 0), 1)
		}
		switch family, perModel := strings.CutPrefix(name, "7d_"); {
		case name == "5h":
			window.name = "fiveHour"
		case name == "7d":
			window.name = "weekly"
		case perModel:
			window.family = claudeModelFamily(family)
			window.name = "weekly_" + window.family
		default:
			continue
		}
		if seconds, err := strconv.ParseFloat(strings.TrimSpace(w.reset), 64); err == nil && seconds > 0 {
			reset := time.Unix(int64(seconds), 0).UTC()
			window.reset = &reset
		}
		windows = append(windows, window)
	}
	return windows
}

// claudeModels maps each model ID a credential serves to the canonical model behind it. A
// per-model window caps the canonical model, however the public ID spells it: a unified alias
// backed by Fable has no "fable" in its name, and a model named like Fable may be backed by Opus.
type claudeModels map[string]string

func newClaudeModels(infos []*registry.ModelInfo, unified config.UnifiedModels) claudeModels {
	models := claudeModels{}
	for _, info := range infos {
		if info != nil {
			models[info.ID] = canonicalClaudeModelID(info, unified)
		}
	}
	return models
}

// canonicalClaudeModelID is the registry's canonical ID where it has one, the Claude route of a
// unified alias otherwise, and the ID itself for a model that is not an alias.
func canonicalClaudeModelID(info *registry.ModelInfo, unified config.UnifiedModels) string {
	if id := strings.TrimSpace(info.MetadataModelID); id != "" {
		return id
	}
	if model := unified.Find(info.ID); model != nil {
		for _, route := range model.Routes {
			if route.Matches("claude", "") {
				return route.Source
			}
		}
	}
	return info.ID
}

// family lists, sorted, the public IDs of the models in a family: a per-model weekly window caps
// those models.
func (m claudeModels) family(family string) []string {
	var named []string
	for id, canonical := range m {
		if strings.Contains(strings.ToLower(canonical), family) {
			named = append(named, id)
		}
	}
	sort.Strings(named)
	return named
}

// claudeAllowanceReport turns one credential's received headers into allowance buckets. A
// per-model weekly window names the credential's registered models of that family, and is
// dropped when it has none, since it could not be scoped.
func claudeAllowanceReport(signals map[string]string, models claudeModels) (capacity.Report, error) {
	group := capacity.Group{DisplayName: "Claude"}
	for _, window := range claudeWindows(signals) {
		bucket := capacity.Bucket{Scope: "account", Window: window.name, RemainingFraction: window.remaining}
		if window.family != "" {
			bucket.Scope, bucket.Models = "model", models.family(window.family)
			if len(bucket.Models) == 0 {
				continue
			}
		}
		if window.reset != nil {
			bucket.ResetTime = window.reset.Format(time.RFC3339)
		}
		group.Buckets = append(group.Buckets, bucket)
	}
	if len(group.Buckets) == 0 {
		return capacity.Report{}, errNoClaudeSignals
	}
	return capacity.Report{Groups: []capacity.Group{group}}, nil
}

// closedWindow is a window the upstream rejected and that has not reset yet.
type closedWindow struct {
	name   string
	models []string // nil: the window caps every model
	until  time.Time
}

func (c closedWindow) appliesTo(model string) bool {
	return c.models == nil || slices.ContainsFunc(c.models, func(m string) bool { return strings.EqualFold(m, model) })
}

// claudeClosedWindows lists the windows the credential's responses still report as rejected.
// A response replaces the credential's header snapshot, and a healthy Opus response carries no
// Fable window, so the rejection a Fable 429 left would vanish. The per-model observations the
// manager already keeps hold it: each window is decided by the newest observation that carries
// it, and that observation is read live because the cached snapshot can be minutes old.
func claudeClosedWindows(a *coreauth.Auth, models claudeModels, now time.Time) []closedWindow {
	type observation struct {
		window  claudeWindow
		signals map[string]string
		at      time.Time
	}
	newest := map[string]observation{}
	observe := func(quota coreauth.QuotaState) {
		if len(quota.Signals) == 0 || quota.ObservedAt.IsZero() {
			return
		}
		for _, window := range claudeWindows(quota.Signals) {
			if current, ok := newest[window.name]; !ok || quota.ObservedAt.After(current.at) {
				newest[window.name] = observation{window, quota.Signals, quota.ObservedAt}
			}
		}
	}
	observe(a.Quota)
	for _, state := range a.ModelStates {
		if state != nil {
			observe(state.Quota)
		}
	}

	var closed []closedWindow
	for _, o := range newest {
		if !o.window.rejected {
			continue
		}
		// Its own reset, else the Retry-After of the response, else the life of the signal.
		until := o.at.Add(claudeAllowanceTTL)
		if o.window.reset != nil {
			until = *o.window.reset
		} else if seconds, err := strconv.ParseFloat(strings.TrimSpace(o.signals["Retry-After"]), 64); err == nil && seconds > 0 {
			until = o.at.Add(time.Duration(seconds * float64(time.Second)))
		}
		if !until.After(now) {
			continue
		}
		window := closedWindow{name: o.window.name, until: until}
		if o.window.family != "" {
			if window.models = models.family(o.window.family); len(window.models) == 0 {
				continue
			}
		}
		closed = append(closed, window)
	}
	sort.Slice(closed, func(i, j int) bool { return closed[i].name < closed[j].name })
	return closed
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
	overrides, unified := h.cfg.Routing.Allowances.PlanOverrides, h.cfg.Routing.UnifiedModels
	h.mu.Unlock()
	models := newClaudeModels(registry.GetGlobalRegistry().GetModelsForClient(a.ID), unified)
	report, err := claudeAllowanceReport(a.Quota.Signals, models)
	if err != nil {
		return allowanceResult{err: err}
	}
	plan := claudePlan(a, overrides)
	report.Groups[0].DisplayName = "Claude " + plan
	return allowanceResult{report: report, plan: plan, handled: true, observedAt: a.Quota.ObservedAt.UTC()}
}

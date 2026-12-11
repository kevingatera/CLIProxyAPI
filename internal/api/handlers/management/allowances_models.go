package management

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kevingatera/model-capacity/capacity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// capacityRecoveryHorizon is how far ahead of a window's reset its unspent allowance starts to
// count as recovered: a window that resets within the hour is nearly full, one that resets later
// is worth only what is left.
const capacityRecoveryHorizon = time.Hour

const (
	signalOK    = "ok"
	signalNone  = "none"
	signalStale = "stale"
)

// modelCapacityReport is the body of GET /capacity/v1/models. It is a separate shape from
// capacity.Snapshot, which the model-capacity module owns.
type modelCapacityReport struct {
	GeneratedAt time.Time       `json:"generated_at"`
	ExpiresAt   time.Time       `json:"expires_at"`
	Models      []modelCapacity `json:"models"`
}

// modelCapacity is the capacity of the accounts that can serve one model. Units are Claude Pro
// accounts. The binding fields describe the account contributing the most units; they are
// omitted when no account has a usable signal.
type modelCapacity struct {
	Model           string     `json:"model"`
	Pool            string     `json:"pool"`
	Units           float64    `json:"units"`
	BindingWindow   string     `json:"binding_window,omitempty"`
	BindingFraction *float64   `json:"binding_fraction,omitempty"`
	ResetAt         *time.Time `json:"reset_at,omitempty"`
	Signal          string     `json:"signal"`
	ObservedAt      *time.Time `json:"observed_at,omitempty"`
}

// CollectModelCapacity reports, per model, how much capacity the enabled accounts that can serve
// it have left. It uses the collector key and the snapshot cache of CollectAllowances.
func (h *Handler) CollectModelCapacity(c *gin.Context) {
	snapshot := h.collectorSnapshot(c)
	if snapshot == nil {
		return
	}
	c.JSON(http.StatusOK, h.modelCapacityReport(snapshot, time.Now()))
}

// modelCandidate is one account (or one credential with no account entry) that can serve a model.
type modelCandidate struct {
	provider string
	account  *capacity.Account // nil when the snapshot has no entry for the credential
	// closed holds the windows the upstream rejected and that have not reset, read from the live
	// auth: the cached snapshot can be minutes older than the 429 that closed them.
	closed []closedWindow
}

// modelCapacityReport derives the per-model pools from the model registry (the enabled auths that
// support each model), not from the unified-models config, so legacy model IDs are covered.
func (h *Handler) modelCapacityReport(snapshot *capacity.Snapshot, now time.Time) modelCapacityReport {
	h.mu.Lock()
	weights, unified, manager := h.cfg.Routing.Allowances.EffectivePlanWeights(), h.cfg.Routing.UnifiedModels, h.authManager
	h.mu.Unlock()

	accountByIndex := map[string]*capacity.Account{}
	for i := range snapshot.Accounts {
		for _, index := range snapshot.Accounts[i].CredentialIndexes {
			accountByIndex[index] = &snapshot.Accounts[i]
		}
	}
	// Disabled is read from the live auth, not the cached snapshot, so a credential disabled
	// since the last collection stops counting at once.
	candidates := map[string]map[string]modelCandidate{}
	for _, a := range manager.List() {
		if a == nil || a.Disabled {
			continue
		}
		a.EnsureIndex()
		candidate, key := modelCandidate{provider: a.Provider, account: accountByIndex[a.Index]}, a.ID
		if candidate.account != nil {
			// Credentials sharing one account count once.
			candidate.provider, key = candidate.account.Provider, candidate.account.ID
		}
		infos := registry.GetGlobalRegistry().GetModelsForClient(a.ID)
		if isClaudeAllowanceAuth(a) {
			candidate.closed = claudeClosedWindows(a, newClaudeModels(infos, unified), now)
		}
		for _, info := range infos {
			if candidates[info.ID] == nil {
				candidates[info.ID] = map[string]modelCandidate{}
			}
			candidates[info.ID][key] = candidate
		}
	}

	models := make([]string, 0, len(candidates))
	for model := range candidates {
		models = append(models, model)
	}
	sort.Strings(models)
	report := modelCapacityReport{GeneratedAt: snapshot.GeneratedAt, ExpiresAt: snapshot.ExpiresAt, Models: make([]modelCapacity, 0, len(models))}
	for _, model := range models {
		report.Models = append(report.Models, poolCapacity(model, candidates[model], weights, now))
	}
	return report
}

// poolCapacity sums binding fraction x plan weight over the candidates that have a fresh signal
// for the model.
func poolCapacity(model string, candidates map[string]modelCandidate, weights map[string]float64, now time.Time) modelCapacity {
	keys := make([]string, 0, len(candidates))
	for key := range candidates {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	providers := map[string]bool{}
	result := modelCapacity{Model: model, Signal: signalNone}
	var topUnits float64
	var observedAt time.Time
	stale := false
	for _, key := range keys {
		candidate := candidates[key]
		providers[candidate.provider] = true
		if candidate.account == nil || candidate.account.Status != "ok" {
			continue
		}
		binding, found := accountBinding(candidate.account, candidate.closed, model, now)
		if !found {
			continue
		}
		if !candidate.account.ExpiresAt.After(now) {
			stale = true
			continue
		}
		units := binding.fraction * planWeight(weights, candidate.account)
		result.Units += units
		if observedAt.IsZero() || candidate.account.ObservedAt.Before(observedAt) {
			observedAt = candidate.account.ObservedAt
		}
		if result.Signal != signalOK || units > topUnits {
			topUnits = units
			result.BindingWindow, result.BindingFraction, result.ResetAt = binding.window, &binding.fraction, binding.reset
		}
		result.Signal = signalOK
	}
	if result.Signal == signalNone && stale {
		result.Signal = signalStale
	}
	if !observedAt.IsZero() {
		observedAt = observedAt.UTC()
		result.ObservedAt = &observedAt
	}
	names := make([]string, 0, len(providers))
	for provider := range providers {
		names = append(names, provider)
	}
	sort.Strings(names)
	result.Pool = strings.Join(names, "+")
	return result
}

// planWeight looks up "<provider> <plan>", and falls back to the unknown-plan weight. A plan
// that is not named is never guessed.
func planWeight(weights map[string]float64, account *capacity.Account) float64 {
	plan := config.NormalizePlanName(account.Plan)
	if plan == "" {
		plan = unknownPlan
	}
	if weight, ok := weights[config.NormalizePlanName(account.Provider)+" "+plan]; ok {
		return weight
	}
	return weights[unknownPlan]
}

// windowBinding is the scarcest window of one account for one model.
type windowBinding struct {
	window   string
	fraction float64
	reset    *time.Time
}

// accountBinding returns the lowest effective fraction across the account's windows that apply to
// the model: every account-scoped window, and a model-scoped window only for the models it names.
// A closed window (rejected, not yet reset) is empty: it earns no recovery credit, whatever the
// cached buckets say.
func accountBinding(account *capacity.Account, closed []closedWindow, model string, now time.Time) (windowBinding, bool) {
	var binding windowBinding
	found := false
	for _, group := range account.Report.Groups {
		for _, bucket := range group.Buckets {
			if bucket.Scope == "model" && !slices.ContainsFunc(bucket.Models, func(m string) bool { return strings.EqualFold(m, model) }) {
				continue
			}
			var reset *time.Time
			if parsed, err := time.Parse(time.RFC3339Nano, bucket.ResetTime); err == nil {
				reset = &parsed
			}
			fraction := effectiveRemaining(bucket.RemainingFraction, reset, now)
			if !found || fraction < binding.fraction {
				binding, found = windowBinding{window: bucket.Window, fraction: fraction, reset: reset}, true
			}
		}
	}
	for _, window := range closed {
		if window.appliesTo(model) && (!found || binding.fraction > 0) {
			until := window.until
			binding, found = windowBinding{window: window.name, reset: &until}, true
		}
	}
	return binding, found
}

// effectiveRemaining is remaining + (1 - remaining) * max(0, 1 - reset_in / 1h). A window with no
// reset time gets no credit for recovery.
func effectiveRemaining(remaining float64, reset *time.Time, now time.Time) float64 {
	if reset == nil {
		return remaining
	}
	recovered := min(max(1-reset.Sub(now).Seconds()/capacityRecoveryHorizon.Seconds(), 0), 1)
	return remaining + (1-remaining)*recovered
}

package auth

import (
	"context"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const unifiedQuotaFreshness = 10 * time.Minute

type unifiedQuotaSnapshot struct {
	Report    pluginapi.QuotaFetchResponse
	At        time.Time
	ExpiresAt time.Time
	Depletion map[string]float64
}

// fresh honors the earlier of the reporter's expiry and the local freshness window.
func (s unifiedQuotaSnapshot) fresh(now time.Time) bool {
	if s.At.IsZero() || now.Before(s.At) || now.Sub(s.At) > unifiedQuotaFreshness {
		return false
	}
	return s.ExpiresAt.IsZero() || now.Before(s.ExpiresAt)
}

type unifiedTokenWindow struct {
	Minutes [10]int64
	Epochs  [10]int64
}

func unifiedRouteForAuth(cfg *config.Config, a *Auth, model string) *config.UnifiedModelRoute {
	if cfg == nil || a == nil {
		return nil
	}
	unified := cfg.Routing.UnifiedModels.Find(thinking.ParseSuffix(model).ModelName)
	if unified == nil {
		return nil
	}
	for i := range unified.Routes {
		route := &unified.Routes[i]
		if MatchesUnifiedRoute(*route, a) && registry.GetGlobalRegistry().ClientSupportsModel(a.ID, route.Source) {
			return route
		}
	}
	return nil
}

// MatchesUnifiedRoute checks declared credential and subscription requirements.
func MatchesUnifiedRoute(route config.UnifiedModelRoute, a *Auth) bool {
	if a == nil || !route.Matches(a.Provider, a.Attributes["compat_name"]) || (route.AuthKind != "" && route.AuthKind != a.AuthKind()) {
		return false
	}
	if route.SubscriptionOnly {
		active, _ := a.Metadata["is_subs_active"].(bool)
		return a.AuthKind() == AuthKindOAuth && active
	}
	return true
}

// PresentModels changes discovery only; legacy routes remain registered and usable.
func (m *Manager) PresentModels(models []map[string]any) []map[string]any {
	if m == nil {
		return models
	}
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	if cfg == nil || !cfg.Routing.UnifiedModels.Enabled || cfg.Routing.UnifiedModels.ExposeLegacy {
		return models
	}
	out := make([]map[string]any, 0, len(cfg.Routing.UnifiedModels.Models))
	for _, model := range models {
		id, _ := model["id"].(string)
		if id == "" {
			id, _ = model["name"].(string)
			id = strings.TrimPrefix(id, "models/")
		}
		if cfg.Routing.UnifiedModels.Find(id) != nil {
			out = append(out, model)
		}
	}
	return out
}

// SetUnifiedQuotaFetcher lets the host reuse its native account quota adapters.
func (m *Manager) SetUnifiedQuotaFetcher(fetch func(context.Context, *Auth) (pluginapi.QuotaFetchResponse, error)) {
	m.unifiedMu.Lock()
	defer m.unifiedMu.Unlock()
	m.unifiedQuotaFetcher = fetch
}

// SetUnifiedAllowanceRefresher installs an optional background snapshot reader.
// Credentials it leaves without a fresh report are refreshed through the quota fetcher.
func (m *Manager) SetUnifiedAllowanceRefresher(refresh func(context.Context)) {
	m.unifiedMu.Lock()
	defer m.unifiedMu.Unlock()
	m.unifiedAllowanceRefresher = refresh
}

// StartUnifiedRouting refreshes outside inference requests. No network work occurs in selection.
func (m *Manager) StartUnifiedRouting(ctx context.Context) {
	m.unifiedMu.Lock()
	if m.unifiedWake != nil {
		m.unifiedMu.Unlock()
		return
	}
	m.unifiedWake = make(chan struct{}, 1)
	wake := m.unifiedWake
	m.unifiedMu.Unlock()
	coreusage.RegisterNamedPlugin("unified-routing", m)
	go func() {
		m.refreshUnifiedQuotas(ctx)
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.refreshUnifiedQuotas(ctx)
			case <-wake:
				m.refreshUnifiedQuotas(ctx)
			}
		}
	}()
}
func (m *Manager) refreshUnifiedQuotas(ctx context.Context) {
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	if cfg == nil || !cfg.Routing.UnifiedModels.Enabled {
		return
	}
	m.unifiedMu.Lock()
	fetch := m.unifiedQuotaFetcher
	refresh := m.unifiedAllowanceRefresher
	m.unifiedMu.Unlock()
	if refresh != nil {
		m.startUnifiedAllowanceRefresh(ctx, refresh)
	}
	auths := m.List()
	m.watchUnifiedCodex(cfg, auths)
	if fetch == nil {
		return
	}
	for _, a := range auths {
		if a.Disabled || m.unifiedQuotaFresh(a.ID, time.Now()) || !unifiedParticipates(cfg, a) {
			continue
		}
		// Fetches are never joined, so a stalled provider cannot hold back later ticks.
		if m.beginUnifiedFetch(a.ID, time.Now()) {
			go m.runUnifiedFetch(ctx, fetch, a)
		}
	}
}

const (
	unifiedFetchBackoffBase = 30 * time.Second
	unifiedFetchBackoffMax  = 5 * time.Minute
)

// unifiedFetchState is one credential's native quota fetch slot. At most one call is in flight per
// credential, and consecutive failures push the next attempt out with exponential backoff.
type unifiedFetchState struct {
	inFlight bool
	failures int
	retryAt  time.Time
}

// beginUnifiedFetch claims the credential's slot unless a call is in flight or backoff is pending.
func (m *Manager) beginUnifiedFetch(authID string, now time.Time) bool {
	m.unifiedMu.Lock()
	defer m.unifiedMu.Unlock()
	if m.unifiedFetches == nil {
		m.unifiedFetches = make(map[string]*unifiedFetchState)
	}
	st := m.unifiedFetches[authID]
	if st == nil {
		st = &unifiedFetchState{}
		m.unifiedFetches[authID] = st
	}
	if st.inFlight || now.Before(st.retryAt) {
		return false
	}
	st.inFlight = true
	return true
}

func (m *Manager) runUnifiedFetch(ctx context.Context, fetch func(context.Context, *Auth) (pluginapi.QuotaFetchResponse, error), a *Auth) {
	report, err := fetch(ctx, a)
	now := time.Now()
	m.unifiedMu.Lock()
	st := m.unifiedFetches[a.ID]
	st.inFlight = false
	if err != nil {
		st.failures++
		st.retryAt = now.Add(unifiedFetchBackoff(st.failures))
	} else {
		st.failures = 0
		st.retryAt = time.Time{}
	}
	m.unifiedMu.Unlock()
	if err == nil {
		m.ObserveUnifiedQuota(a.ID, report, now)
	}
}

// unifiedFetchBackoff doubles the delay per consecutive failure, capped at the refresh interval.
func unifiedFetchBackoff(failures int) time.Duration {
	delay := unifiedFetchBackoffBase
	for i := 1; i < failures && delay < unifiedFetchBackoffMax; i++ {
		delay *= 2
	}
	return min(delay, unifiedFetchBackoffMax)
}

// startUnifiedAllowanceRefresh runs the allowance read beside native fetches, so a stalled
// service cannot delay them. A call still in flight is not repeated, which bounds the goroutines.
func (m *Manager) startUnifiedAllowanceRefresh(ctx context.Context, refresh func(context.Context)) {
	m.unifiedMu.Lock()
	if m.unifiedAllowanceRunning {
		m.unifiedMu.Unlock()
		return
	}
	m.unifiedAllowanceRunning = true
	m.unifiedMu.Unlock()
	go func() {
		defer func() {
			m.unifiedMu.Lock()
			m.unifiedAllowanceRunning = false
			m.unifiedMu.Unlock()
		}()
		refresh(ctx)
	}()
}

func (m *Manager) unifiedQuotaFresh(authID string, now time.Time) bool {
	m.unifiedMu.Lock()
	defer m.unifiedMu.Unlock()
	return m.unifiedQuota[authID].fresh(now)
}

// ObserveUnifiedQuota records provider reports. Unknown and stale capacity never become unlimited capacity.
func (m *Manager) ObserveUnifiedQuota(authID string, report pluginapi.QuotaFetchResponse, now time.Time) {
	m.ObserveUnifiedQuotaUntil(authID, report, now, time.Time{})
}

// ObserveUnifiedQuotaUntil records a report that its source declared valid only until expiresAt.
func (m *Manager) ObserveUnifiedQuotaUntil(authID string, report pluginapi.QuotaFetchResponse, now, expiresAt time.Time) {
	m.unifiedMu.Lock()
	defer m.unifiedMu.Unlock()
	if m.unifiedQuota == nil {
		m.unifiedQuota = make(map[string]unifiedQuotaSnapshot)
	}
	old := m.unifiedQuota[authID]
	// A late arrival carrying an older observation must not replace a newer report.
	if now.Before(old.At) {
		return
	}
	next := unifiedQuotaSnapshot{Report: report, At: now, ExpiresAt: expiresAt, Depletion: make(map[string]float64)}
	hours := now.Sub(old.At).Hours()
	if hours >= 1.0/60 && hours <= 1 {
		for _, group := range report.Groups {
			for _, b := range group.Buckets {
				key := group.DisplayName + "/" + b.Window
				for _, og := range old.Report.Groups {
					if og.DisplayName != group.DisplayName {
						continue
					}
					for _, ob := range og.Buckets {
						if ob.Window == b.Window && ob.ResetTime == b.ResetTime && b.RemainingFraction <= ob.RemainingFraction {
							next.Depletion[key] = math.Max(0, (ob.RemainingFraction-b.RemainingFraction)/hours)
						}
					}
				}
			}
		}
	}
	m.unifiedQuota[authID] = next
}

// HandleUsage observes real generation tokens in a bounded ten-minute window per route.
func (m *Manager) HandleUsage(_ context.Context, record coreusage.Record) {
	if record.Failed || !coreusage.GenerateEnabled(record.Generate) || record.AuthID == "" {
		return
	}
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	if cfg == nil || cfg.Routing.UnifiedModels.Find(thinking.ParseSuffix(record.Alias).ModelName) == nil {
		return
	}
	tokens := record.Detail.TotalTokens
	if tokens <= 0 {
		tokens = record.Detail.InputTokens + record.Detail.OutputTokens
	}
	if tokens <= 0 {
		return
	}
	at := record.RequestedAt
	if at.IsZero() {
		at = time.Now()
	}
	minute := at.Unix() / 60
	slot := minute % 10
	if slot < 0 {
		return
	}
	m.unifiedMu.Lock()
	defer m.unifiedMu.Unlock()
	if m.unifiedBurn == nil {
		m.unifiedBurn = make(map[string]*unifiedTokenWindow)
	}
	key := record.AuthID + "/" + thinking.ParseSuffix(record.Alias).ModelName
	window := m.unifiedBurn[key]
	if window == nil {
		window = &unifiedTokenWindow{}
		m.unifiedBurn[key] = window
	}
	if window.Epochs[slot] != minute {
		window.Minutes[slot] = 0
		window.Epochs[slot] = minute
	}
	window.Minutes[slot] += tokens
}

type UnifiedRouteStatus struct {
	Priority         int        `json:"priority,omitempty"`
	Provider         string     `json:"provider"`
	AuthID           string     `json:"auth_id"`
	Model            string     `json:"upstream_model"`
	Plan             string     `json:"plan"`
	Eligible         bool       `json:"eligible"`
	Reason           string     `json:"reason"`
	QuotaKnown       bool       `json:"quota_known"`
	ObservedAt       *time.Time `json:"observed_at,omitempty"`
	Remaining        *float64   `json:"remaining_fraction,omitempty"`
	CapacityScore    float64    `json:"capacity_score"`
	DepletionPerHour float64    `json:"quota_fraction_per_hour"`
	TokensPerMinute  float64    `json:"model_tokens_per_minute"`
	ResetTime        string     `json:"reset_time,omitempty"`
}

func (m *Manager) UnifiedRoutes(model string, now time.Time) []UnifiedRouteStatus {
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	out := []UnifiedRouteStatus{}
	if cfg == nil || cfg.Routing.UnifiedModels.Find(thinking.ParseSuffix(model).ModelName) == nil {
		return out
	}
	for _, a := range m.List() {
		route := unifiedRouteForAuth(cfg, a, model)
		if route == nil {
			continue
		}
		freePlan := route.Plan == "free"
		status := UnifiedRouteStatus{Priority: route.Priority, Provider: a.Provider, AuthID: a.ID, Model: route.Model, Plan: route.Plan, Eligible: !a.Disabled, Reason: "quota unknown"}
		if _, ok := m.Executor(a.Provider); !ok {
			status.Eligible = false
			status.Reason = "executor unavailable"
		}
		blocked, _, _ := isAuthBlockedForModel(a, model, now)
		upstreamBlocked, _, _ := isAuthBlockedForModel(a, route.Model, now)
		if a.Disabled || blocked || upstreamBlocked {
			status.Eligible = false
			status.Reason = "disabled or cooling down"
		}
		m.unifiedMu.Lock()
		snapshot := m.unifiedQuota[a.ID]
		if burn := m.unifiedBurn[a.ID+"/"+thinking.ParseSuffix(model).ModelName]; burn != nil {
			minute := now.Unix() / 60
			for i, epoch := range burn.Epochs {
				if epoch <= minute && epoch > minute-10 {
					status.TokensPerMinute += float64(burn.Minutes[i]) / 10
				}
			}
		}
		m.unifiedMu.Unlock()
		if !snapshot.At.IsZero() {
			at := snapshot.At
			status.ObservedAt = &at
		}
		if snapshot.fresh(now) {
			for _, group := range snapshot.Report.Groups {
				for _, bucket := range group.Buckets {
					if bucket.Scope == "model" && !slices.Contains(bucket.Models, route.Model) {
						continue
					}
					reset, err := time.Parse(time.RFC3339Nano, bucket.ResetTime)
					if err == nil && !reset.After(now) {
						continue
					}
					remaining := bucket.RemainingFraction
					if math.IsNaN(remaining) || math.IsInf(remaining, 0) || remaining < 0 || remaining > 1 {
						continue
					}
					depletion := snapshot.Depletion[group.DisplayName+"/"+bucket.Window]
					pressure := 0.0
					if err == nil && remaining > 0 {
						pressure = depletion * reset.Sub(now).Hours() / remaining
					}
					score := remaining / (1 + pressure)
					if !status.QuotaKnown || score < status.CapacityScore {
						status.Remaining = &remaining
						status.CapacityScore = score
						status.ResetTime = bucket.ResetTime
						status.DepletionPerHour = depletion
					}
					status.QuotaKnown = true
					if !freePlan && remaining <= 0 {
						status.Eligible = false
						status.Reason = "provider allowance exhausted"
					}
				}
			}
		}
		if !freePlan && snapshot.fresh(now) {
			credits, count := 0.0, 0
			for _, metric := range snapshot.Report.Summary {
				if metric.Key == "monthlyCredits" || metric.Key == "purchasedCredits" || metric.Key == "freeCredits" {
					credits += metric.Value
					count++
				}
			}
			if count == 3 && credits <= 0 {
				status.Eligible = false
				status.Reason = "provider credit exhausted"
			}
		}
		codexObserved := false
		if passive := passiveQuotaSnapshotOf(a, now); !snapshot.fresh(now) && (isCodexQuotaAuth(a) || isClaudeQuotaAuth(a)) {
			state, remaining, reset := snapshotUnifiedQuota(passive, now)
			switch state {
			case quotaExhausted:
				zero := 0.0
				status.QuotaKnown, status.Remaining = true, &zero
				if !freePlan {
					if status.Eligible {
						status.Reason = "provider allowance exhausted"
					}
					status.Eligible = false
				}
				if !reset.IsZero() {
					status.ResetTime = reset.Format(time.RFC3339)
				}
			case quotaKnown:
				status.QuotaKnown = true
				status.Remaining = &remaining
				status.CapacityScore = remaining
				status.ResetTime = reset.Format(time.RFC3339Nano)
				codexObserved = true
				if status.Eligible {
					status.Reason = "fresh " + strings.ToLower(a.Provider) + " usage; plan and capacity ranked"
				}
			}
			if state != quotaUnknown {
				observedAt := a.Quota.ObservedAt
				status.ObservedAt = &observedAt
			}
		}
		if status.Eligible && freePlan {
			status.Reason = "free plan (provider quota does not block routing)"
		} else if status.Eligible && status.QuotaKnown && !codexObserved {
			status.Reason = "fresh provider quota; plan and capacity ranked"
		}
		out = append(out, status)
	}
	authRank := unifiedAuthOrderRanks(cfg.Routing.Policy, model)
	for i := range out {
		if rank, ok := authRank[strings.ToLower(strings.TrimSpace(out[i].Provider))]; ok && out[i].Eligible {
			if _, listed := rank.index[out[i].AuthID]; !listed && !rank.includeRemaining {
				out[i].Eligible = false
				out[i].Reason = "not in routing policy auth-order"
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Eligible != b.Eligible {
			return a.Eligible
		}
		preferredA, preferredB := unifiedPreferred(a), unifiedPreferred(b)
		if preferredA != preferredB {
			return preferredA
		}
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if a.QuotaKnown != b.QuotaKnown {
			return a.QuotaKnown
		}
		// Quantization avoids changing providers for insignificant quota fluctuations.
		scoreA, scoreB := int(a.CapacityScore*20), int(b.CapacityScore*20)
		if scoreA != scoreB {
			return scoreA > scoreB
		}
		return a.AuthID < b.AuthID
	})
	applyUnifiedAuthOrder(out, authRank)
	return out
}

// unifiedPreferred reports whether a route sits in the preferred plan tier. A binding
// window below five percent only demotes included plans.
func unifiedPreferred(s UnifiedRouteStatus) bool {
	return s.Plan == "free" || (s.Plan == "included" && (s.Remaining == nil || *s.Remaining >= .05))
}

type unifiedAuthRank struct {
	index            map[string]int
	includeRemaining bool
}

// unifiedAuthOrderRanks maps each provider to its policy auth-order for model. It is empty
// when the policy is disabled, so unified ranking then stays purely capacity based.
func unifiedAuthOrderRanks(policy config.RoutingPolicy, model string) map[string]unifiedAuthRank {
	if !policy.Enabled {
		return nil
	}
	ranks := make(map[string]unifiedAuthRank)
	for _, route := range effectiveRoutingRule(policy, model).Route {
		provider := strings.ToLower(strings.TrimSpace(route.Provider))
		if _, dup := ranks[provider]; dup {
			continue
		}
		rank := unifiedAuthRank{index: make(map[string]int, len(route.AuthOrder)), includeRemaining: route.IncludeRemainingAuth}
		for _, raw := range route.AuthOrder {
			if id := strings.TrimSpace(raw); id != "" {
				if _, dup := rank.index[id]; !dup {
					rank.index[id] = len(rank.index)
				}
			}
		}
		if len(rank.index) > 0 {
			ranks[provider] = rank
		}
	}
	return ranks
}

// applyUnifiedAuthOrder reorders same-provider routes by policy auth-order after the plan,
// priority and capacity sort. Within each run of routes sharing eligibility, plan tier and
// priority, a provider's routes keep the slots they already hold and only swap among them.
// Cross-provider order is therefore unchanged, and the result stays a consistent ordering.
// Routes missing from the auth-order rank after listed ones.
func applyUnifiedAuthOrder(out []UnifiedRouteStatus, ranks map[string]unifiedAuthRank) {
	if len(ranks) == 0 {
		return
	}
	for start := 0; start < len(out); {
		end := start + 1
		for end < len(out) && out[end].Eligible == out[start].Eligible &&
			unifiedPreferred(out[end]) == unifiedPreferred(out[start]) && out[end].Priority == out[start].Priority {
			end++
		}
		slots := make(map[string][]int)
		for i := start; i < end; i++ {
			provider := strings.ToLower(strings.TrimSpace(out[i].Provider))
			if _, ok := ranks[provider]; ok {
				slots[provider] = append(slots[provider], i)
			}
		}
		for provider, idx := range slots {
			rank := ranks[provider]
			group := make([]UnifiedRouteStatus, len(idx))
			for k, i := range idx {
				group[k] = out[i]
			}
			position := func(id string) int {
				if p, ok := rank.index[id]; ok {
					return p
				}
				return len(rank.index)
			}
			sort.SliceStable(group, func(a, b int) bool { return position(group[a].AuthID) < position(group[b].AuthID) })
			for k, i := range idx {
				out[i] = group[k]
			}
		}
		start = end
	}
}

// unifiedRoutingPlan turns eligible routes into pinned steps in preference order.
// Each step runs through the normal execution path, so a failed step falls back
// by the policy's failure classes (HTTP 402 counts as exhausted).
func (m *Manager) unifiedRoutingPlan(cfg *config.Config, providers []string, model string) *routingPlan {
	plan := &routingPlan{
		fallbackOn: routingFallbackTriggers(cfg.Routing.Policy.Fallback),
		traceLimit: routingTraceLimit(cfg.Routing.Policy.Observability),
	}
	allowed := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		allowed[strings.ToLower(strings.TrimSpace(provider))] = struct{}{}
	}
	m.watchUnifiedCodex(cfg, m.List())
	for _, route := range m.UnifiedRoutes(model, time.Now()) {
		provider := strings.ToLower(strings.TrimSpace(route.Provider))
		if _, ok := allowed[provider]; !route.Eligible || !ok {
			continue
		}
		plan.steps = append(plan.steps, routingStep{
			providers: []string{provider}, authID: route.AuthID, freePlan: route.Plan == "free",
		})
		if !slices.Contains(plan.providers, provider) {
			plan.providers = append(plan.providers, provider)
		}
	}
	return plan
}

// unifiedParticipates reports whether a is a route target of any unified model.
func unifiedParticipates(cfg *config.Config, a *Auth) bool {
	for _, model := range cfg.Routing.UnifiedModels.Models {
		for _, route := range model.Routes {
			if MatchesUnifiedRoute(route, a) {
				return true
			}
		}
	}
	return false
}

// watchUnifiedCodex asks the quota-aware selector to keep participating Codex observations
// warm. Unified plans pin auth IDs, so the selector's own Pick would never see these credentials.
func (m *Manager) watchUnifiedCodex(cfg *config.Config, auths []*Auth) {
	quota := quotaSelectorOf(m.Selector())
	if quota == nil {
		return
	}
	var codex []*Auth
	for _, a := range auths {
		if !a.Disabled && isCodexQuotaAuth(a) && unifiedParticipates(cfg, a) {
			codex = append(codex, a)
		}
	}
	quota.watch(codex)
}

func unifiedUpstreamModel(route *config.UnifiedModelRoute, requested string) string {
	parsed := thinking.ParseSuffix(requested)
	if parsed.HasSuffix {
		return route.Model + "(" + parsed.RawSuffix + ")"
	}
	return route.Model
}

func (m *Manager) wakeUnifiedRouting() {
	m.unifiedMu.Lock()
	wake := m.unifiedWake
	m.unifiedMu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

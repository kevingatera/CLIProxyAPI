package auth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// claudeUsageEndpoint reports Claude OAuth usage windows. A manual reset on
// claude.ai (or a reset grant redeemed elsewhere) only becomes visible here:
// the gateway otherwise learns Claude quota from response headers on live
// requests, and a cooled-down credential never receives one.
const claudeUsageEndpoint = "https://api.anthropic.com/api/oauth/usage"

type claudeUsageCredential struct {
	token    string
	proxyURL string
}

func isClaudeQuotaAuth(a *Auth) bool {
	return a != nil && strings.EqualFold(strings.TrimSpace(executorKeyFromAuth(a)), "claude")
}

func isClaudeQuotaReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case "credential_quota", "quota":
		return true
	default:
		return false
	}
}

// claudeQuotaRecoverAt reports whether a Claude OAuth credential is blocked by
// a quota cooldown that has not expired yet, and the latest such deadline.
func claudeQuotaRecoverAt(a *Auth, now time.Time) (time.Time, bool) {
	if a == nil || a.Disabled || !isClaudeQuotaAuth(a) || a.AuthKind() != AuthKindOAuth {
		return time.Time{}, false
	}
	recoverAt := time.Time{}
	// An auth-level "quota" reason with model states present is only the
	// aggregation of those states (see updateAggregatedAvailability); the
	// model loop below judges the source states by their own reasons. A real
	// credential-wide block carries credential_quota, or quota with no model
	// states to aggregate from.
	if a.Quota.Exceeded && a.Quota.NextRecoverAt.After(now) &&
		(a.Quota.Reason == "credential_quota" || (isClaudeQuotaReason(a.Quota.Reason) && len(a.ModelStates) == 0)) {
		recoverAt = a.Quota.NextRecoverAt
	}
	for _, state := range a.ModelStates {
		if state == nil || !(state.credentialQuotaPropagated || isClaudeQuotaReason(state.Quota.Reason)) {
			continue
		}
		deadline := state.Quota.NextRecoverAt
		if deadline.IsZero() {
			deadline = state.NextRetryAfter
		}
		if !state.NextRetryAfter.After(now) || deadline.IsZero() || !deadline.After(now) {
			continue
		}
		if deadline.After(recoverAt) {
			recoverAt = deadline
		}
	}
	return recoverAt, !recoverAt.IsZero()
}

func claudeCredentialOf(a *Auth, hostProxyURL string) claudeUsageCredential {
	cred := claudeUsageCredential{proxyURL: strings.TrimSpace(a.ProxyURL)}
	if cred.proxyURL == "" {
		cred.proxyURL = hostProxyURL
	}
	cred.token = authMetadataString(a, "access_token")
	return cred
}

// fetchClaudeUsage probes the Claude OAuth usage endpoint and reports whether
// every present window shows capacity. It sets no timeout; the sweep context
// cancels it on Stop.
func fetchClaudeUsage(ctx context.Context, cred claudeUsageCredential) (bool, error) {
	if cred.token == "" {
		return false, fmt.Errorf("claude usage: missing access token")
	}
	client, cleanup, errClient := codexUsageClient(cred.proxyURL)
	if errClient != nil {
		return false, errClient
	}
	defer cleanup()
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, claudeUsageEndpoint, nil)
	if errReq != nil {
		return false, errReq
	}
	req.Header.Set("Authorization", "Bearer "+cred.token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", "CLIProxyAPI")
	resp, errDo := client.Do(req)
	if errDo != nil {
		return false, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("claude quota recovery: close usage body: %v", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("claude usage: status %d", resp.StatusCode)
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, quotaUsageBodyLimit+1))
	if errRead != nil {
		return false, errRead
	}
	if len(body) > quotaUsageBodyLimit {
		return false, fmt.Errorf("claude usage: body too large")
	}
	return claudeUsageAvailable(body), nil
}

// claudeUsageAvailable reports whether a usage payload proves capacity. Only a
// complete report with room in every present window counts: seven_day must be
// an object, every other populated top-level field must be a window with a
// numeric utilization below 100, and every limits entry must be below 100
// percent. Extra usage credits are not evidence of recovery.
func claudeUsageAvailable(body []byte) bool {
	if !ojson.ValidBytes(body) {
		return false
	}
	root := ojson.ParseBytes(body)
	if !root.IsObject() {
		return false
	}
	five, week := root.Get("five_hour"), root.Get("seven_day")
	if !five.Exists() && five.Raw != "null" {
		return false
	}
	if !week.IsObject() {
		return false
	}
	available := true
	root.ForEach(func(k, v ojson.Result) bool {
		name := k.String()
		switch name {
		case "extra_usage", "spend", "member_dashboard_available", "seven_day_breakdown":
			return true
		case "meter":
			// These percentages control the usage display, not the account limit.
			if v.Raw == "null" {
				return true
			}
			fields := v.Map()
			if len(fields) != 3 {
				available = false
				return false
			}
			for _, key := range []string{"show_from", "warning", "critical"} {
				value := fields[key]
				if value.Type != ojson.Number || value.Float() < 0 || value.Float() > 100 {
					available = false
					return false
				}
			}
			return true
		case "weekly_scoped_shares":
			if v.IsArray() && len(v.Array()) > 0 && !root.Get("limits").IsArray() {
				available = false
				return false
			}
			if v.Raw != "null" && !v.IsArray() {
				available = false
				return false
			}
			return true
		case "limits":
			if v.Raw == "null" {
				return true
			}
			if !v.IsArray() {
				available = false
				return false
			}
			for _, limit := range v.Array() {
				percent := limit.Get("percent")
				if !limit.IsObject() || percent.Type != ojson.Number || percent.Float() < 0 || percent.Float() >= 100 {
					available = false
					return false
				}
			}
			return true
		}
		// Missing/null optional model windows carry no additional restriction.
		// Unknown populated fields must look like a validated quota window.
		if v.Raw == "null" {
			return true
		}
		locked := v.Get("locked_reason")
		if locked.Exists() && locked.Raw != "null" && locked.String() != "" {
			available = false
			return false
		}
		u := v.Get("utilization")
		if !v.IsObject() || u.Type != ojson.Number || u.Float() < 0 || u.Float() >= 100 {
			available = false
			return false
		}
		return true
	})
	return available
}

// applyClaudeQuotaProbe ends a Claude quota cooldown when a probe that started
// after the cooldown was first seen proves capacity, using the same credential
// and token the probe ran with. It reports whether it did.
func (m *Manager) applyClaudeQuotaProbe(ctx context.Context, probe creditQuotaProbe, probedAt time.Time) bool {
	r := m.creditRecovery
	now := r.now()

	releaseMutation := m.lockAuthMutation(probe.id)
	defer releaseMutation()
	m.mu.Lock()
	auth := m.auths[probe.id]
	if auth == nil || auth.Disabled {
		m.mu.Unlock()
		return false
	}
	recoverAt, cooling := claudeQuotaRecoverAt(auth, now)
	if !cooling || !recoverAt.Equal(probe.recoverAt) {
		m.mu.Unlock()
		return false
	}
	if !probedAt.After(probe.coolingSince) {
		m.mu.Unlock()
		return false
	}
	if authMetadataString(auth, "access_token") != probe.claudeCred.token {
		m.mu.Unlock()
		return false
	}
	if hasUnauthorizedAuthFailure(auth) {
		m.mu.Unlock()
		return false
	}

	cooldownStateChanged := false
	trackCooldownState := m.cooldownStore != nil
	var cooldownRecordsBefore []CooldownStateRecord
	if trackCooldownState {
		cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
	}
	if !clearClaudeQuotaCooldownForAuth(auth, now) {
		m.mu.Unlock()
		return false
	}
	if trackCooldownState {
		cooldownStateChanged = !cooldownStateRecordsEqual(cooldownRecordsBefore, m.cooldownStateRecordsForAuthLocked(auth, now))
	}
	snapshot := auth.Clone()
	errPersist := m.persistLocked(ctx, auth)
	m.mu.Unlock()
	releaseMutation()

	if cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
	m.publishAuthSchedulingState(probe.id, snapshot, now)
	if errPersist != nil {
		log.Warnf("claude quota recovery: persist auth %s: %v", probe.id, errPersist)
	}
	log.Infof("claude quota recovery: usage probe shows capacity, ended quota cooldown for auth %s", probe.id)
	return true
}

// clearClaudeQuotaCooldownForAuth ends quota cooldowns (credential_quota and
// quota) on the credential and the model states they propagated to. Other
// cooldowns and disabled model states stay. It reports whether anything changed.
func clearClaudeQuotaCooldownForAuth(auth *Auth, now time.Time) bool {
	if auth == nil || hasUnauthorizedAuthFailure(auth) {
		return false
	}
	changed := false
	if auth.Quota.Exceeded && isClaudeQuotaReason(auth.Quota.Reason) {
		if auth.NextRetryAfter.IsZero() || !auth.NextRetryAfter.After(auth.Quota.NextRecoverAt) {
			auth.Unavailable = false
			auth.NextRetryAfter = time.Time{}
		}
		applyCooldownFields(&auth.Quota, QuotaState{})
		changed = true
	}
	for _, state := range auth.ModelStates {
		if state == nil || !(state.credentialQuotaPropagated || isClaudeQuotaReason(state.Quota.Reason)) {
			continue
		}
		if state.NextRetryAfter.IsZero() || !state.NextRetryAfter.After(state.Quota.NextRecoverAt) {
			state.Unavailable = false
			state.NextRetryAfter = time.Time{}
		}
		applyCooldownFields(&state.Quota, QuotaState{})
		state.credentialQuotaShadow = nil
		state.credentialQuotaPropagated = false
		state.UpdatedAt = now
		changed = true
	}
	if !changed {
		return false
	}
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
	}
	if !auth.Disabled && auth.Status != StatusDisabled && !hasModelError(auth, now) {
		auth.LastError = nil
		auth.StatusMessage = ""
		auth.Status = StatusActive
	}
	auth.Generation++
	auth.UpdatedAt = now
	return true
}

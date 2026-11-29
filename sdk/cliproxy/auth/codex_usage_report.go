package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	gjson "github.com/MoeForge/moego/ojson"
)

// CodexUsageWindow is one Codex rate-limit window from wham/usage.
type CodexUsageWindow struct {
	UsedPercent   float64
	WindowSeconds int64
	ResetAt       time.Time
}

// CodexUsageReport is the plan and the usage windows of one Codex account.
// LimitReached is the account-level block (limit_reached, or allowed=false), which names no window.
type CodexUsageReport struct {
	PlanType     string
	LimitReached bool
	Windows      []CodexUsageWindow
}

// IsCodexQuotaAuth reports whether a credential is served by the Codex executor.
func IsCodexQuotaAuth(a *Auth) bool { return isCodexQuotaAuth(a) }

// FetchCodexUsageReport probes wham/usage for a Codex credential with the same proxy
// precedence as the quota-aware selector: the credential's proxy, then hostProxyURL, then
// environment proxies. The caller owns the timeout.
func FetchCodexUsageReport(ctx context.Context, a *Auth, hostProxyURL string) (CodexUsageReport, error) {
	if a == nil {
		return CodexUsageReport{}, fmt.Errorf("codex usage: no credential")
	}
	cred := codexCredentialOf(a, strings.TrimSpace(hostProxyURL))
	client, cleanup, err := codexUsageClient(cred.proxyURL)
	if err != nil {
		return CodexUsageReport{}, err
	}
	defer cleanup()
	body, err := readCodexUsage(ctx, client, cred)
	if err != nil {
		return CodexUsageReport{}, err
	}
	report, err := ParseCodexUsageReport(body, time.Now())
	if err == nil && report.PlanType == "" && a.Attributes != nil {
		report.PlanType = strings.TrimSpace(a.Attributes["plan_type"])
	}
	return report, err
}

// ParseCodexUsageReport reads the plan, the account-level block and every window. An absent
// or null window is skipped; a window that is present but lacks a valid usage figure, length
// or reset fails the whole report, so a malformed window never reads as spare quota.
// Relative resets are resolved against now.
func ParseCodexUsageReport(body []byte, now time.Time) (CodexUsageReport, error) {
	// The extractor is permissive (a bare "1e" reads as 0), so reject invalid JSON first.
	if !json.Valid(body) {
		return CodexUsageReport{}, fmt.Errorf("codex usage: invalid JSON")
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return CodexUsageReport{}, fmt.Errorf("codex usage: payload is not an object")
	}
	rl := firstResult(root, "rate_limit", "rateLimit")
	if !rl.IsObject() {
		return CodexUsageReport{}, fmt.Errorf("codex usage: no rate_limit object")
	}
	report := CodexUsageReport{}
	if plan := firstResult(root, "plan_type", "planType"); plan.Type == gjson.String {
		report.PlanType = strings.TrimSpace(plan.Str)
	}
	allowed, okAllowed := codexUsageBool(firstResult(rl, "allowed"), true)
	reached, okReached := codexUsageBool(firstResult(rl, "limit_reached", "limitReached"), false)
	if !okAllowed || !okReached {
		return CodexUsageReport{}, fmt.Errorf("codex usage: invalid block flag")
	}
	report.LimitReached = !allowed || reached
	for _, w := range []gjson.Result{firstResult(rl, "primary_window", "primaryWindow"), firstResult(rl, "secondary_window", "secondaryWindow")} {
		if !w.Exists() || w.Type == gjson.Null {
			continue
		}
		if !w.IsObject() {
			return CodexUsageReport{}, fmt.Errorf("codex usage: window is not an object")
		}
		used, okUsed := codexUsageNumber(firstResult(w, "used_percent", "usedPercent"))
		length, okLength := codexUsageSeconds(firstResult(w, "limit_window_seconds", "limitWindowSeconds"), codexMaxWindowSeconds)
		if !okUsed || !okLength || used < 0 || used > 100 {
			return CodexUsageReport{}, fmt.Errorf("codex usage: window lacks usage or length")
		}
		window := CodexUsageWindow{UsedPercent: used, WindowSeconds: length}
		if at, ok := codexUsageSeconds(firstResult(w, "reset_at", "resetAt"), codexMaxUnixSeconds); ok {
			window.ResetAt = time.Unix(at, 0).UTC()
		} else if after, ok := codexUsageSeconds(firstResult(w, "reset_after_seconds", "resetAfterSeconds"), codexMaxWindowSeconds); ok {
			window.ResetAt = now.Add(time.Duration(after) * time.Second).UTC()
		} else {
			return CodexUsageReport{}, fmt.Errorf("codex usage: window lacks a reset")
		}
		report.Windows = append(report.Windows, window)
	}
	if len(report.Windows) == 0 {
		return CodexUsageReport{}, fmt.Errorf("codex usage: no usage windows")
	}
	return report, nil
}

// codexUsageBool reads a JSON boolean or boolean string. An absent or null value gives the
// fallback; any other value is invalid.
func codexUsageBool(v gjson.Result, fallback bool) (bool, bool) {
	switch v.Type {
	case gjson.True:
		return true, true
	case gjson.False:
		return false, true
	case gjson.Null:
		return fallback, true
	case gjson.String:
		if b, err := strconv.ParseBool(strings.TrimSpace(v.Str)); err == nil {
			return b, true
		}
		return false, false
	}
	return fallback, !v.Exists()
}

const (
	codexMaxWindowSeconds = 366 * 24 * 3600 // no usage window is longer than a year
	codexMaxUnixSeconds   = 1 << 40         // far past any real reset, well inside int64 and time.Duration
)

// codexUsageSeconds accepts a whole number of seconds in 1..limit.
func codexUsageSeconds(v gjson.Result, limit int64) (int64, bool) {
	f, ok := codexUsageNumber(v)
	if !ok || f != math.Trunc(f) || f < 1 || f > float64(limit) {
		return 0, false
	}
	return int64(f), true
}

// codexUsageNumber accepts a finite JSON number or numeric string and nothing else.
func codexUsageNumber(v gjson.Result) (float64, bool) {
	var f float64
	switch v.Type {
	case gjson.Number:
		f = v.Float()
	case gjson.String:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v.Str), 64)
		if err != nil {
			return 0, false
		}
		f = parsed
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

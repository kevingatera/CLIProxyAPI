package auth

import (
	"context"
	"fmt"
	"math"
	"net/http"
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
type CodexUsageReport struct {
	PlanType string
	Windows  []CodexUsageWindow
}

// IsCodexQuotaAuth reports whether a credential is served by the Codex executor.
func IsCodexQuotaAuth(a *Auth) bool { return isCodexQuotaAuth(a) }

// FetchCodexUsageReport probes wham/usage for a Codex credential with the given client.
// The caller owns the timeout and the transport (proxy selection).
func FetchCodexUsageReport(ctx context.Context, client *http.Client, a *Auth) (CodexUsageReport, error) {
	if a == nil {
		return CodexUsageReport{}, fmt.Errorf("codex usage: no credential")
	}
	if client == nil {
		client = &http.Client{}
	}
	body, err := readCodexUsage(ctx, client, codexCredentialOf(a, ""))
	if err != nil {
		return CodexUsageReport{}, err
	}
	report, err := ParseCodexUsageReport(body, time.Now())
	if err == nil && report.PlanType == "" && a.Attributes != nil {
		report.PlanType = strings.TrimSpace(a.Attributes["plan_type"])
	}
	return report, err
}

// ParseCodexUsageReport reads the plan and each window that has a usage figure, a window
// length and a reset time. Relative resets are resolved against now.
func ParseCodexUsageReport(body []byte, now time.Time) (CodexUsageReport, error) {
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return CodexUsageReport{}, fmt.Errorf("codex usage: payload is not an object")
	}
	rl := firstResult(root, "rate_limit", "rateLimit")
	if !rl.IsObject() {
		return CodexUsageReport{}, fmt.Errorf("codex usage: no rate_limit object")
	}
	report := CodexUsageReport{PlanType: strings.TrimSpace(firstResult(root, "plan_type", "planType").String())}
	for _, w := range []gjson.Result{firstResult(rl, "primary_window", "primaryWindow"), firstResult(rl, "secondary_window", "secondaryWindow")} {
		if !w.IsObject() {
			continue
		}
		used := firstResult(w, "used_percent", "usedPercent")
		length := firstResult(w, "limit_window_seconds", "limitWindowSeconds").Int()
		if !used.Exists() || length <= 0 {
			continue
		}
		window := CodexUsageWindow{UsedPercent: used.Float(), WindowSeconds: length}
		if math.IsNaN(window.UsedPercent) || math.IsInf(window.UsedPercent, 0) {
			continue
		}
		if at := firstResult(w, "reset_at", "resetAt").Int(); at > 0 {
			window.ResetAt = time.Unix(at, 0).UTC()
		} else if after := firstResult(w, "reset_after_seconds", "resetAfterSeconds").Int(); after > 0 {
			window.ResetAt = now.Add(time.Duration(after) * time.Second).UTC()
		}
		if window.ResetAt.IsZero() {
			continue
		}
		report.Windows = append(report.Windows, window)
	}
	if len(report.Windows) == 0 {
		return CodexUsageReport{}, fmt.Errorf("codex usage: no usage windows")
	}
	return report, nil
}

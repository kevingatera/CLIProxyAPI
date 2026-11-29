package management

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kevingatera/model-capacity/capacity"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// CollectAllowances grants only read access to normalized, opaque account balances.
func (h *Handler) CollectAllowances(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	h.mu.Lock()
	key := h.cfg.Routing.Allowances.CollectorKey
	h.mu.Unlock()
	if len(key) < 32 {
		c.Status(http.StatusNotFound)
		return
	}
	header := c.GetHeader("Authorization")
	want := sha256.Sum256([]byte(key))
	got := sha256.Sum256([]byte(strings.TrimPrefix(header, "Bearer ")))
	if !strings.HasPrefix(header, "Bearer ") || subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		c.Status(http.StatusUnauthorized)
		return
	}
	if h.authManager == nil {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	snapshot, err := h.allowanceSnapshotFor(c.Request.Context())
	if err != nil {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	c.JSON(http.StatusOK, snapshot)
}

// allowanceFlight is one collection shared by every caller that misses the cache meanwhile.
type allowanceFlight struct {
	done     chan struct{}
	snapshot *capacity.Snapshot
}

// allowanceSnapshotFor returns the cached snapshot, or joins (or starts) the one collection in
// flight. The collection does not depend on any caller: a caller that gives up stops waiting,
// and the result is still cached for the next one.
func (h *Handler) allowanceSnapshotFor(ctx context.Context) (*capacity.Snapshot, error) {
	h.allowanceMu.Lock()
	if cached := h.allowanceSnapshot; cached != nil && time.Since(cached.GeneratedAt) < 5*time.Minute {
		h.allowanceMu.Unlock()
		return cached, nil
	}
	flight := h.allowanceFlight
	if flight == nil {
		flight = &allowanceFlight{done: make(chan struct{})}
		h.allowanceFlight = flight
		go h.runAllowanceFlight(flight)
	}
	h.allowanceMu.Unlock()
	select {
	case <-flight.done:
		return flight.snapshot, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *Handler) runAllowanceFlight(flight *allowanceFlight) {
	// model-capacity waits 30 s; the whole collection must finish before that.
	ctx, cancel := context.WithTimeout(context.Background(), allowanceCollectBudget)
	defer cancel()
	snapshot := h.collectAllowanceSnapshot(ctx)
	h.allowanceMu.Lock()
	h.allowanceSnapshot = snapshot
	h.allowanceFlight = nil
	flight.snapshot = snapshot
	h.allowanceMu.Unlock()
	close(flight.done)
}

// collectAllowanceSnapshot asks every enabled credential's provider for its allowance.
func (h *Handler) collectAllowanceSnapshot(ctx context.Context) *capacity.Snapshot {
	now := time.Now().UTC()
	auths := h.authManager.List()
	// Codex probes run alongside the provider loop below, within a shorter budget.
	codexDone := make(chan map[string]codexAllowanceResult, 1)
	go func() { codexDone <- h.probeCodexAllowances(ctx, auths) }()
	var codexPending []int
	snapshot := capacity.Snapshot{Version: capacity.Version, GeneratedAt: now, ExpiresAt: now.Add(10 * time.Minute), Accounts: []capacity.Account{}}
	groups := map[string]int{}
	for _, a := range auths {
		if a == nil || a.Disabled {
			continue
		}
		a.EnsureIndex()
		provider := nativeQuotaProvider(a)
		groupKey := a.ID
		if provider != "" && a.Attributes["api_key"] != "" {
			groupKey = provider + "\x00" + a.Attributes["api_key"]
		}
		if index, exists := groups[groupKey]; exists {
			snapshot.Accounts[index].CredentialIndexes = append(snapshot.Accounts[index].CredentialIndexes, a.Index)
			continue
		}
		account := capacity.Account{ID: a.Index, CredentialIndexes: []string{a.Index}, Provider: a.Provider, Status: "unavailable", ObservedAt: now, ExpiresAt: snapshot.ExpiresAt, Source: "cliproxy-native", AdapterVersion: "1"}
		var report pluginapi.QuotaFetchResponse
		var err error
		codex := isCodexAllowanceAuth(a)
		if codex {
			// Filled in after the loop, once the parallel probes finish.
			account.Provider = "codex"
			account.Source = codexAllowanceSource
			codexPending = append(codexPending, len(snapshot.Accounts))
			groups[groupKey] = len(snapshot.Accounts)
			snapshot.Accounts = append(snapshot.Accounts, account)
			continue
		} else if provider != "" {
			report, _, err = h.fetchNativeQuota(ctx, a)
			account.Provider = provider
		} else {
			h.mu.Lock()
			host := h.pluginHost
			h.mu.Unlock()
			if host == nil {
				continue
			}
			var handled bool
			report, handled, err = host.FetchQuota(ctx, pluginapi.QuotaFetchRequest{AuthIndex: a.Index, AuthID: a.ID, Provider: a.Provider, Metadata: a.Metadata, Attributes: a.Attributes})
			if !handled {
				continue
			}
			account.Source = "cliproxy-plugin"
		}
		if err == nil {
			data, marshalErr := json.Marshal(report)
			if marshalErr == nil && json.Unmarshal(data, &account.Report) == nil {
				for gi := range account.Report.Groups {
					for bi := range account.Report.Groups[gi].Buckets {
						bucket := &account.Report.Groups[gi].Buckets[bi]
						if bucket.Scope == "" {
							bucket.Scope = "account"
						}
					}
				}
				account.Status = "ok"
			}
		}
		groups[groupKey] = len(snapshot.Accounts)
		snapshot.Accounts = append(snapshot.Accounts, validAllowanceAccount(account, snapshot, now))
	}
	codexReports := <-codexDone
	for _, i := range codexPending {
		account := &snapshot.Accounts[i]
		for _, a := range auths {
			if a != nil && a.Index == account.ID {
				if result, ok := codexReports[a.ID]; ok && result.err == nil {
					account.Report, account.Plan, account.Status = result.report, result.plan, "ok"
				}
				break
			}
		}
		*account = validAllowanceAccount(*account, snapshot, now)
	}
	return &snapshot
}

// validAllowanceAccount rejects malformed adapter data without discarding other providers' reports.
func validAllowanceAccount(account capacity.Account, snapshot capacity.Snapshot, now time.Time) capacity.Account {
	probe := capacity.Snapshot{Version: capacity.Version, GeneratedAt: now, ExpiresAt: snapshot.ExpiresAt, Accounts: []capacity.Account{account}}
	if probe.Validate(now) != nil {
		account.Status = "unavailable"
		account.Report = capacity.Report{}
	}
	return account
}

// refreshAllowanceService records each fresh account from the service snapshot with its own expiry.
// Credentials it does not cover are left for the native refresh.
func (h *Handler) refreshAllowanceService(ctx context.Context) {
	h.mu.Lock()
	cfg := h.cfg.Routing.Allowances
	h.mu.Unlock()
	if cfg.ServiceURL == "" || len(cfg.ServiceKey) < 32 || h.authManager == nil {
		return
	}
	snapshot, err := capacity.Fetch(ctx, &http.Client{}, cfg.ServiceURL, cfg.ServiceKey)
	if err != nil {
		return
	}
	observeAllowanceSnapshot(h.authManager, snapshot, time.Now())
}

func observeAllowanceSnapshot(manager *coreauth.Manager, snapshot capacity.Snapshot, now time.Time) {
	byIndex := map[string]*coreauth.Auth{}
	for _, a := range manager.List() {
		a.EnsureIndex()
		byIndex[a.Index] = a
	}
	for _, account := range snapshot.Accounts {
		expires := account.ExpiresAt
		if !snapshot.ExpiresAt.IsZero() && snapshot.ExpiresAt.Before(expires) {
			expires = snapshot.ExpiresAt
		}
		if account.Status != "ok" || !expires.After(now) || account.ObservedAt.After(now) {
			continue
		}
		data, marshalErr := json.Marshal(account.Report)
		if marshalErr != nil {
			continue
		}
		var report pluginapi.QuotaFetchResponse
		if json.Unmarshal(data, &report) != nil {
			continue
		}
		for _, index := range account.CredentialIndexes {
			// Codex routing keeps its own live usage observations; this collector's Codex
			// report, up to ten minutes old, must not replace them.
			if a := byIndex[index]; a != nil && account.Source != codexAllowanceSource {
				manager.ObserveUnifiedQuotaUntil(a.ID, report, account.ObservedAt, expires)
			}
		}
	}
}

// codexAllowanceProbe is the wham/usage probe; tests replace it.
var codexAllowanceProbe = coreauth.FetchCodexUsageReport

const codexAllowanceSource = "cliproxy-codex"

// Budgets are variables so tests can shorten them.
var (
	// allowanceCollectBudget keeps a collection inside model-capacity's 30 s request timeout.
	allowanceCollectBudget = 25 * time.Second
	// Codex probes share codexAllowanceBudget, each bounded by codexAllowanceTimeout; a probe
	// still queued or running when the budget ends reports the account unavailable.
	codexAllowanceBudget      = 20 * time.Second
	codexAllowanceTimeout     = 8 * time.Second
	codexAllowanceConcurrency = 4
)

var codexPlanPattern = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

type codexAllowanceResult struct {
	report capacity.Report
	plan   string
	err    error
}

// isCodexAllowanceAuth selects Codex OAuth credentials. Codex API keys keep the plugin path.
func isCodexAllowanceAuth(a *coreauth.Auth) bool {
	return a != nil && !a.Disabled && nativeQuotaProvider(a) == "" && coreauth.IsCodexQuotaAuth(a) && a.AuthKind() == coreauth.AuthKindOAuth
}

// probeCodexAllowances probes every enabled Codex credential in parallel, keyed by auth ID.
func (h *Handler) probeCodexAllowances(ctx context.Context, auths []*coreauth.Auth) map[string]codexAllowanceResult {
	ctx, cancel := context.WithTimeout(ctx, codexAllowanceBudget)
	defer cancel()
	results := map[string]codexAllowanceResult{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, codexAllowanceConcurrency)
	for _, a := range auths {
		if !isCodexAllowanceAuth(a) {
			continue
		}
		wg.Add(1)
		go func(a *coreauth.Auth) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				mu.Lock()
				results[a.ID] = codexAllowanceResult{err: ctx.Err()}
				mu.Unlock()
				return
			}
			report, plan, err := h.fetchCodexAllowance(ctx, a)
			mu.Lock()
			results[a.ID] = codexAllowanceResult{report: report, plan: plan, err: err}
			mu.Unlock()
		}(a)
	}
	wg.Wait()
	return results
}

// fetchCodexAllowance reports one bucket per Codex usage window, named by the window length,
// and the plan type for the account and group name. Tokens and emails never leave it.
func (h *Handler) fetchCodexAllowance(ctx context.Context, a *coreauth.Auth) (capacity.Report, string, error) {
	// Same proxy precedence as the quota-aware selector's own probes.
	h.mu.Lock()
	hostProxyURL := h.cfg.ProxyURL
	h.mu.Unlock()
	probeCtx, cancel := context.WithTimeout(ctx, codexAllowanceTimeout)
	defer cancel()
	usage, err := codexAllowanceProbe(probeCtx, a, hostProxyURL)
	if err != nil {
		return capacity.Report{}, "", err
	}
	plan := strings.ToLower(strings.TrimSpace(usage.PlanType))
	if !codexPlanPattern.MatchString(plan) {
		plan = "unknown"
	}
	group := capacity.Group{DisplayName: "Codex " + plan}
	for _, w := range usage.Windows {
		remaining := min(max(1-w.UsedPercent/100, 0), 1)
		// The upstream block names no window, and the account cannot spend in any of them
		// until it lifts, so no window advertises room. Each keeps its own reset.
		if usage.LimitReached {
			remaining = 0
		}
		group.Buckets = append(group.Buckets, capacity.Bucket{
			Scope:             "account",
			Window:            codexWindowName(w.WindowSeconds),
			RemainingFraction: remaining,
			ResetTime:         w.ResetAt.UTC().Format(time.RFC3339),
		})
	}
	return capacity.Report{Groups: []capacity.Group{group}}, plan, nil
}

// codexWindowName names a window by its length, since some plans have only a weekly primary window.
func codexWindowName(seconds int64) string {
	switch {
	case seconds <= 6*3600:
		return "fiveHour"
	case seconds >= 6*86400 && seconds <= 8*86400:
		return "weekly"
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

func sameNativeAccount(a, b *coreauth.Auth) bool {
	if a == nil || b == nil {
		return false
	}
	if a.ID == b.ID {
		return true
	}
	return a.Attributes["api_key"] != "" && a.Attributes["api_key"] == b.Attributes["api_key"] && nativeQuotaProvider(a) != "" && nativeQuotaProvider(a) == nativeQuotaProvider(b)
}

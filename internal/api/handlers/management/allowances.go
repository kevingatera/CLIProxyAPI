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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// CollectAllowances grants only read access to normalized, opaque account balances.
func (h *Handler) CollectAllowances(c *gin.Context) {
	if snapshot := h.collectorSnapshot(c); snapshot != nil {
		c.JSON(http.StatusOK, snapshot)
	}
}

// collectorSnapshot answers the collector-key checks shared by every capacity endpoint and returns
// the cached or freshly collected snapshot. It returns nil once it has written the error response.
func (h *Handler) collectorSnapshot(c *gin.Context) *capacity.Snapshot {
	c.Header("Cache-Control", "no-store")
	h.mu.Lock()
	key := h.cfg.Routing.Allowances.CollectorKey
	h.mu.Unlock()
	if len(key) < 32 {
		c.Status(http.StatusNotFound)
		return nil
	}
	header := c.GetHeader("Authorization")
	want := sha256.Sum256([]byte(key))
	got := sha256.Sum256([]byte(strings.TrimPrefix(header, "Bearer ")))
	if !strings.HasPrefix(header, "Bearer ") || subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		c.Status(http.StatusUnauthorized)
		return nil
	}
	if h.manager() == nil {
		c.Status(http.StatusServiceUnavailable)
		return nil
	}
	snapshot, err := h.allowanceSnapshotFor(c.Request.Context())
	if err != nil {
		c.Status(http.StatusServiceUnavailable)
		return nil
	}
	return snapshot
}

// manager returns the auth manager under the lock SetAuthManager takes to swap it.
func (h *Handler) manager() *coreauth.Manager {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.authManager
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
		// Keep request values (such as a host-supplied round tripper) but not its cancellation.
		go h.runAllowanceFlight(context.WithoutCancel(ctx), flight)
	} else {
		allowanceFlightJoined()
	}
	h.allowanceMu.Unlock()
	select {
	case <-flight.done:
		return flight.snapshot, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// allowanceFlightJoined runs when a caller joins a collection already in flight; tests replace it.
var allowanceFlightJoined = func() {}

func (h *Handler) runAllowanceFlight(parent context.Context, flight *allowanceFlight) {
	// model-capacity waits 30 s; the whole collection must finish before that.
	ctx, cancel := context.WithTimeout(parent, allowanceCollectBudget)
	defer cancel()
	snapshot := h.collectAllowanceSnapshot(ctx)
	h.allowanceMu.Lock()
	h.allowanceSnapshot = snapshot
	h.allowanceFlight = nil
	flight.snapshot = snapshot
	h.allowanceMu.Unlock()
	close(flight.done)
}

// allowanceJob is one account to probe; its result fills snapshot.Accounts[index].
type allowanceJob struct {
	index int
	auth  *coreauth.Auth
	kind  string // "codex", "claude", "native" or "plugin"
}

type allowanceResult struct {
	report  capacity.Report
	plan    string
	handled bool
	err     error
	// observedAt is when the report was measured, for reports that were not fetched just now.
	observedAt time.Time
}

// collectAllowanceSnapshot asks every enabled credential's provider for its allowance. Accounts
// are probed in parallel, each with its own timeout, so one slow provider cannot starve the rest.
func (h *Handler) collectAllowanceSnapshot(ctx context.Context) *capacity.Snapshot {
	now := time.Now().UTC()
	snapshot := capacity.Snapshot{Version: capacity.Version, GeneratedAt: now, ExpiresAt: now.Add(10 * time.Minute), Accounts: []capacity.Account{}}
	h.mu.Lock()
	host, manager := h.pluginHost, h.authManager
	h.mu.Unlock()
	groups := map[string]int{}
	var jobs []allowanceJob
	for _, a := range manager.List() {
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
		job := allowanceJob{index: len(snapshot.Accounts), auth: a}
		switch {
		case isCodexAllowanceAuth(a):
			job.kind = "codex"
			account.Provider = "codex"
			account.Source = codexAllowanceSource
		case isClaudeAllowanceAuth(a):
			job.kind = "claude"
			account.Provider = "claude"
			account.Source = claudeAllowanceSource
		case provider != "":
			job.kind = "native"
			account.Provider = provider
		case host != nil:
			job.kind = "plugin"
			account.Source = "cliproxy-plugin"
		default:
			continue
		}
		jobs = append(jobs, job)
		groups[groupKey] = len(snapshot.Accounts)
		snapshot.Accounts = append(snapshot.Accounts, account)
	}

	results := make([]allowanceResult, len(snapshot.Accounts))
	var wg sync.WaitGroup
	// Each provider has its own lane, so many slow accounts of one provider cannot starve
	// another. Plugin calls stay serial on the collection context, as before: a plugin call can
	// outlive its context, so a per-call timeout would let stuck calls pile up in the plugin.
	lanes := map[string]chan struct{}{}
	var pluginJobs []allowanceJob
	for _, job := range jobs {
		if job.kind == "plugin" {
			pluginJobs = append(pluginJobs, job)
			continue
		}
		lane := snapshot.Accounts[job.index].Provider
		slots := lanes[lane]
		if slots == nil {
			slots = make(chan struct{}, allowanceConcurrency)
			lanes[lane] = slots
		}
		wg.Add(1)
		go func(job allowanceJob, slots chan struct{}) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				// The collection ran out of time before this account's turn.
				results[job.index] = allowanceResult{err: ctx.Err()}
				return
			}
			probeCtx, cancel := context.WithTimeout(ctx, allowanceProbeTimeout)
			defer cancel()
			results[job.index] = h.probeAllowance(probeCtx, host, job)
		}(job, slots)
	}
	if len(pluginJobs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			skipped := 0
			for _, job := range pluginJobs {
				if ctx.Err() != nil {
					skipped++
					continue
				}
				results[job.index] = h.probeAllowance(ctx, host, job)
			}
			if skipped > 0 {
				log.Warnf("allowances: collection budget ended before %d plugin credential(s) were checked", skipped)
			}
		}()
	}
	wg.Wait()

	kept := snapshot.Accounts[:0]
	for i, account := range snapshot.Accounts {
		result := results[i]
		// A plugin that does not handle the credential reports nothing, as before.
		if account.Source == "cliproxy-plugin" && !result.handled {
			continue
		}
		if result.err == nil {
			account.Report, account.Status = result.report, "ok"
			if result.plan != "" {
				account.Plan = result.plan
			}
			if !result.observedAt.IsZero() {
				account.ObservedAt = result.observedAt
				account.ExpiresAt = result.observedAt.Add(claudeAllowanceTTL)
			}
		}
		kept = append(kept, validAllowanceAccount(account, snapshot, now))
	}
	snapshot.Accounts = kept
	return &snapshot
}

// probeAllowance runs one account's provider probe and normalizes the report.
func (h *Handler) probeAllowance(ctx context.Context, host *pluginhost.Host, job allowanceJob) allowanceResult {
	a := job.auth
	if job.kind == "codex" {
		report, plan, err := h.fetchCodexAllowance(ctx, a)
		return allowanceResult{report: report, plan: plan, handled: true, err: err}
	}
	if job.kind == "claude" {
		return h.claudeAllowance(a)
	}
	var report pluginapi.QuotaFetchResponse
	var err error
	handled := true
	if job.kind == "native" {
		report, _, err = h.fetchNativeQuota(ctx, a)
	} else {
		report, handled, err = host.FetchQuota(ctx, pluginapi.QuotaFetchRequest{AuthIndex: a.Index, AuthID: a.ID, Provider: a.Provider, Metadata: a.Metadata, Attributes: a.Attributes})
	}
	if err != nil {
		return allowanceResult{handled: handled, err: err}
	}
	var normalized capacity.Report
	data, err := json.Marshal(report)
	if err == nil {
		err = json.Unmarshal(data, &normalized)
	}
	if err != nil {
		return allowanceResult{handled: handled, err: err}
	}
	for gi := range normalized.Groups {
		for bi := range normalized.Groups[gi].Buckets {
			if bucket := &normalized.Groups[gi].Buckets[bi]; bucket.Scope == "" {
				bucket.Scope = "account"
			}
		}
	}
	return allowanceResult{report: normalized, handled: handled}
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
	cfg, manager := h.cfg.Routing.Allowances, h.authManager
	h.mu.Unlock()
	if cfg.ServiceURL == "" || len(cfg.ServiceKey) < 32 || manager == nil {
		return
	}
	snapshot, err := capacity.Fetch(ctx, &http.Client{}, cfg.ServiceURL, cfg.ServiceKey)
	if err != nil {
		return
	}
	observeAllowanceSnapshot(manager, snapshot, time.Now())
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
			// Codex and Claude routing keep their own live observations; this collector's
			// own reports, minutes old by the time they come back, must not replace them.
			if a := byIndex[index]; a != nil && account.Source != codexAllowanceSource && account.Source != claudeAllowanceSource {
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
	// Each native and Codex probe has its own timeout and each provider its own slots; an
	// account still queued or running when the collection budget ends reports unavailable.
	allowanceProbeTimeout = 10 * time.Second
	allowanceConcurrency  = 4
)

var codexPlanPattern = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// isCodexAllowanceAuth selects Codex OAuth credentials. Codex API keys keep the plugin path.
func isCodexAllowanceAuth(a *coreauth.Auth) bool {
	return a != nil && !a.Disabled && nativeQuotaProvider(a) == "" && coreauth.IsCodexQuotaAuth(a) && a.AuthKind() == coreauth.AuthKindOAuth
}

// fetchCodexAllowance reports one bucket per Codex usage window, named by the window length,
// and the plan type for the account and group name. Tokens and emails never leave it.
func (h *Handler) fetchCodexAllowance(ctx context.Context, a *coreauth.Auth) (capacity.Report, string, error) {
	// Same proxy precedence as the quota-aware selector's own probes.
	h.mu.Lock()
	hostProxyURL := h.cfg.ProxyURL
	h.mu.Unlock()
	usage, err := codexAllowanceProbe(ctx, a, hostProxyURL)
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

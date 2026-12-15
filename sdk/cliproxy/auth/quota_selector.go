package auth

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gjson "github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

const (
	codexUsageEndpoint = "https://chatgpt.com/backend-api/wham/usage"
	// codexCLIUserAgent makes the usage endpoint answer with the shape it returns to the codex CLI.
	codexCLIUserAgent = "codex_cli_rs/0.76.0 (Debian 13.0.0; x86_64) WindowsTerminal"

	quotaRefreshInterval = 60 * time.Second
	quotaMaxStaleness    = 5 * time.Minute
	// Claude has no usage probe; its headers carry absolute resets, so a passive
	// observation stays useful longer than a Codex one.
	claudeQuotaMaxStaleness = 30 * time.Minute
	quotaRefreshTick        = 15 * time.Second
	quotaRefreshBackoff     = 30 * time.Second
	quotaRefreshBackoffMax  = 10 * time.Minute
	quotaMaxConcurrent      = 4
	quotaTrackedTTL         = 30 * time.Minute
	quotaMaxTracked         = 4096
	quotaShortlistRatio     = 0.95
	quotaUsageBodyLimit     = 512 * 1024
)

// Passive observation names, as upstream stores them in Auth.Quota.Signals
// (sdk/cliproxy/auth/quota_signals.go, internal/runtime/executor/helps/codex_quota.go).
const (
	codexSignalAllowed      = "X-Codex-Allowed"
	codexSignalLimitReached = "X-Codex-Limit-Reached"
	codexSignalPrimary      = "X-Codex-Primary-"
	codexSignalSecondary    = "X-Codex-Secondary-"
)

// QuotaAwareSelector ranks Codex credentials by remaining usage window and
// round-robins among the best of them. Other providers use round-robin.
//
// Quota input is the passive observation the Manager keeps on each auth
// (Auth.Quota, filled from Codex response headers and websocket quota events).
// Pick never performs I/O. A credential whose observation is missing or older
// than quotaRefreshInterval is marked, and a background loop probes wham/usage
// for it. The probe result is stored as that same observation, so there is one
// source. Each candidate is in exactly one state:
//   - exhausted: a fresh observation says the limit is reached. Never picked.
//   - known: a fresh observation with a score. Only the best scores are shortlisted.
//   - unknown: no observation, one older than quotaMaxStaleness, one whose reset
//     time has passed, or one without usable windows. Always shortlisted next to
//     the best known candidates, so it is neither starved nor preferred over them.
type QuotaAwareSelector struct {
	rr RoundRobinSelector

	now   func() time.Time
	fetch func(context.Context, codexUsageCredential) (http.Header, error)
	// observe stores a successful probe as the credential's observation. The Manager sets it.
	observe func(authID string, headers http.Header, observedAt time.Time)
	// manualRefresh keeps Pick from starting the background loop (tests drive refreshDue).
	manualRefresh bool
	// hostProxyURL is the global proxy-url, used by probes when an auth has no override.
	hostProxyURL string

	mu       sync.Mutex
	entries  map[string]*quotaEntry
	inflight int

	startOnce sync.Once
	stopOnce  sync.Once
	stopped   bool
	cancel    context.CancelFunc
	wake      chan struct{}
	wg        sync.WaitGroup
}

// quotaEntry is probe scheduling for one credential. It holds no quota data.
type quotaEntry struct {
	cred        codexUsageCredential
	lastSeen    time.Time
	needsProbe  bool
	failures    int
	nextAttempt time.Time
	fetching    bool
}

type codexUsageCredential struct {
	token     string
	accountID string
	proxyURL  string
}

type codexUsageSnapshot struct {
	allowed         bool
	limitReached    bool
	primaryWindow   codexUsageWindow
	secondaryWindow codexUsageWindow
}

type codexUsageWindow struct {
	usedPercent    float64
	hasUsedPercent bool
	resetAt        time.Time
}

type quotaState int

const (
	quotaUnknown quotaState = iota
	quotaKnown
	quotaExhausted
)

// NewQuotaAwareSelector returns a selector that probes Codex usage in the background.
func NewQuotaAwareSelector() *QuotaAwareSelector {
	return NewQuotaAwareSelectorWithProxy("")
}

// NewQuotaAwareSelectorWithProxy sets the global proxy-url that probes use when an auth
// has no proxy override. Changing it requires a new selector.
func NewQuotaAwareSelectorWithProxy(hostProxyURL string) *QuotaAwareSelector {
	return &QuotaAwareSelector{
		now:          time.Now,
		fetch:        fetchCodexUsage,
		entries:      make(map[string]*quotaEntry),
		wake:         make(chan struct{}, 1),
		hostProxyURL: strings.TrimSpace(hostProxyURL),
	}
}

func (s *QuotaAwareSelector) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Pick selects a Codex or Claude credential from passive observations only.
func (s *QuotaAwareSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	// The Manager selects with "mixed" for every Execute, so Codex and Claude
	// candidates must be ranked on that path too.
	if provider != "codex" && provider != "claude" && provider != "mixed" {
		return s.rr.Pick(ctx, provider, model, opts, auths)
	}
	// The unified plan has already checked eligibility for this pinned free route.
	if ctx != nil && ctx.Value(freeUnifiedRouteContextKey{}) == pinnedAuthIDFromMetadata(opts.Metadata) {
		return s.rr.Pick(ctx, provider, model, opts, auths)
	}
	now := s.clock()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	if !s.manualRefresh {
		s.startOnce.Do(s.start)
	}

	type scoredAuth struct {
		auth  *Auth
		score float64
	}
	var known []scoredAuth
	var unknown []*Auth
	var earliest time.Time
	needProbe := false

	s.mu.Lock()
	for _, a := range available {
		var snapshot *codexUsageSnapshot
		switch {
		case isCodexQuotaAuth(a):
			entry := s.trackLocked(a, now)
			if entry != nil {
				entry.needsProbe = !observedWithin(a.Quota, now, quotaRefreshInterval)
				if entry.needsProbe && !entry.fetching && !now.Before(entry.nextAttempt) {
					needProbe = true
				}
			}
			snapshot = codexSnapshotOf(a.Quota, now)
		case isClaudeQuotaAuth(a):
			snapshot = claudeSnapshotOf(a.Quota, now)
		default:
			// Other credentials in a mixed pool have no quota to rank. They are
			// unknown, so they share the shortlist with the best known ones.
			unknown = append(unknown, a)
			continue
		}
		state, score, next := classifyCodexSnapshot(snapshot, now)
		switch state {
		case quotaExhausted:
			if !next.IsZero() && (earliest.IsZero() || next.Before(earliest)) {
				earliest = next
			}
		case quotaKnown:
			known = append(known, scoredAuth{auth: a, score: score})
		default:
			unknown = append(unknown, a)
		}
	}
	s.mu.Unlock()
	if needProbe {
		s.signal()
	}

	if len(known) == 0 && len(unknown) == 0 {
		if earliest.IsZero() {
			return nil, &Error{Code: "auth_unavailable", Message: "all " + quotaProviderLabel(provider) + " credentials report an exhausted usage limit", HTTPStatus: http.StatusTooManyRequests}
		}
		return nil, newModelCooldownError(model, provider, earliest.Sub(now))
	}

	best := 0.0
	for _, k := range known {
		best = math.Max(best, k.score)
	}
	threshold := best * quotaShortlistRatio
	shortlist := make([]*Auth, 0, len(known)+len(unknown))
	for _, k := range known {
		if k.score >= threshold {
			shortlist = append(shortlist, k.auth)
		}
	}
	shortlist = append(shortlist, unknown...)
	if len(shortlist) == 1 {
		return shortlist[0], nil
	}
	sort.Slice(shortlist, func(i, j int) bool { return shortlist[i].ID < shortlist[j].ID })
	// The shortlist is already filtered against the injected clock; skip revalidation.
	if ctx == nil {
		ctx = context.Background()
	}
	return s.rr.Pick(context.WithValue(ctx, prevalidatedAuthCandidatesKey{}, true), provider, model, opts, shortlist)
}

func isCodexQuotaAuth(a *Auth) bool {
	return a != nil && strings.EqualFold(strings.TrimSpace(executorKeyFromAuth(a)), "codex")
}

// observedWithin reports whether a passive observation is younger than d.
func observedWithin(q QuotaState, now time.Time, d time.Duration) bool {
	return !q.ObservedAt.IsZero() && now.Sub(q.ObservedAt) < d
}

// trackLocked records the credential so the refresher can probe it. Caller holds s.mu.
func (s *QuotaAwareSelector) trackLocked(a *Auth, now time.Time) *quotaEntry {
	if a == nil || a.ID == "" {
		return nil
	}
	if s.entries == nil {
		s.entries = make(map[string]*quotaEntry)
	}
	entry, ok := s.entries[a.ID]
	if !ok {
		if len(s.entries) >= quotaMaxTracked {
			s.pruneLocked(now)
			if len(s.entries) >= quotaMaxTracked {
				return nil
			}
		}
		entry = &quotaEntry{}
		s.entries[a.ID] = entry
	}
	entry.cred = codexCredentialOf(a, s.hostProxyURL)
	entry.lastSeen = now
	return entry
}

// watch marks Codex credentials that a request path or refresh tick is about to rely on,
// so the background loop keeps their observations warm. Unified plans pin auth IDs, so
// Pick never sees these credentials. It performs no I/O.
func (s *QuotaAwareSelector) watch(auths []*Auth) {
	now := s.clock()
	due := false
	s.mu.Lock()
	for _, a := range auths {
		if !isCodexQuotaAuth(a) {
			continue
		}
		entry := s.trackLocked(a, now)
		if entry == nil {
			continue
		}
		entry.needsProbe = !observedWithin(a.Quota, now, quotaRefreshInterval)
		if entry.needsProbe && !entry.fetching && !now.Before(entry.nextAttempt) {
			due = true
		}
	}
	s.mu.Unlock()
	if !s.manualRefresh {
		s.startOnce.Do(s.start)
	}
	if due {
		s.signal()
	}
}

func (s *QuotaAwareSelector) pruneLocked(now time.Time) {
	for id, entry := range s.entries {
		if !entry.fetching && now.Sub(entry.lastSeen) > quotaTrackedTTL {
			delete(s.entries, id)
		}
	}
}

func (s *QuotaAwareSelector) signal() {
	if s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *QuotaAwareSelector) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go s.run(ctx)
}

func (s *QuotaAwareSelector) run(ctx context.Context) {
	ticker := time.NewTicker(quotaRefreshTick)
	defer ticker.Stop()
	for {
		s.refreshDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

// Stop cancels the refresher and any in-flight usage probes.
func (s *QuotaAwareSelector) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		cancel := s.cancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
}

// refreshDue starts probes for credentials that Pick marked as lacking a fresh
// observation, skipping any still in failure backoff. It does not wait for them,
// so one slow probe cannot stall the others.
func (s *QuotaAwareSelector) refreshDue(ctx context.Context) {
	if ctx.Err() != nil || s.fetch == nil {
		return
	}
	now := s.clock()
	type job struct {
		id   string
		cred codexUsageCredential
	}
	var jobs []job
	s.mu.Lock()
	s.pruneLocked(now)
	for id, entry := range s.entries {
		if s.inflight+len(jobs) >= quotaMaxConcurrent {
			break
		}
		if !entry.needsProbe || entry.fetching || now.Before(entry.nextAttempt) {
			continue
		}
		entry.fetching = true
		jobs = append(jobs, job{id: id, cred: entry.cred})
	}
	s.inflight += len(jobs)
	s.mu.Unlock()

	for _, j := range jobs {
		s.wg.Add(1)
		go func(j job) {
			defer s.wg.Done()
			headers, errFetch := s.fetch(ctx, j.cred)
			s.record(j.id, now, headers, errFetch)
		}(j)
	}
}

// record hands a successful probe to observe, which stores it as the credential's
// passive observation. Failures back off per credential.
func (s *QuotaAwareSelector) record(id string, observedAt time.Time, headers http.Header, errFetch error) {
	now := s.clock()
	s.mu.Lock()
	s.inflight--
	entry, ok := s.entries[id]
	if ok {
		entry.fetching = false
	}
	if errFetch != nil || len(headers) == 0 {
		if ok {
			entry.failures++
			backoff := quotaRefreshBackoff << min(entry.failures-1, 8)
			entry.nextAttempt = now.Add(min(backoff, quotaRefreshBackoffMax))
		}
		s.mu.Unlock()
		if errFetch != nil {
			log.WithField("auth", id).Debugf("quota-aware: codex usage probe failed: %v", errFetch)
		}
		return
	}
	if ok {
		entry.failures = 0
		entry.nextAttempt = time.Time{}
		entry.needsProbe = false
	}
	observe := s.observe
	s.mu.Unlock()
	if observe != nil {
		observe(id, headers, observedAt)
	}
}

func (s *QuotaAwareSelector) setObserver(observe func(string, http.Header, time.Time)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observe = observe
}

// quotaSelectorOf returns the quota selector behind selector, looking through a
// session-affinity wrapper, or nil.
func quotaSelectorOf(selector Selector) *QuotaAwareSelector {
	if affinity, ok := selector.(*SessionAffinitySelector); ok {
		selector = affinity.fallback
	}
	quota, _ := selector.(*QuotaAwareSelector)
	return quota
}

// observeQuotaProbe stores a probe as the credential's passive observation. A
// newer observation from a live response wins. Caller must not hold m.mu.
func (m *Manager) observeQuotaProbe(authID string, headers http.Header, observedAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[authID]
	if auth == nil || (!auth.Quota.ObservedAt.IsZero() && auth.Quota.ObservedAt.After(observedAt)) {
		return
	}
	auth.Quota.ObserveResponseHeadersForProvider("codex", headers, observedAt)
}

// codexSnapshotOf reads Codex usage windows from a passive observation. It returns
// nil when there is no observation or it is older than quotaMaxStaleness. Reset
// offsets are relative to the observation time, not to the read.
func codexSnapshotOf(q QuotaState, now time.Time) *codexUsageSnapshot {
	if q.ObservedAt.IsZero() || len(q.Signals) == 0 || now.Sub(q.ObservedAt) > quotaMaxStaleness {
		return nil
	}
	return &codexUsageSnapshot{
		allowed:         signalBool(q.Signals, codexSignalAllowed, true),
		limitReached:    signalBool(q.Signals, codexSignalLimitReached, false),
		primaryWindow:   codexSignalWindow(q.Signals, codexSignalPrimary, q.ObservedAt),
		secondaryWindow: codexSignalWindow(q.Signals, codexSignalSecondary, q.ObservedAt),
	}
}

// claudeSignalPrefix names Claude's anthropic-ratelimit-unified-* response headers.
const claudeSignalPrefix = "Anthropic-Ratelimit-Unified-"

// claudeRankFloorPercent keeps a full Claude window rankable. Claude rejections can be
// model-, overage- or family-specific and are cleared by recovery probes, which the Claude
// cooldown path already models per model, so this snapshot only ranks and never excludes.
const claudeRankFloorPercent = 99

// claudeSnapshotOf maps Claude's unified rate-limit headers onto the Codex window shape:
// the five-hour window as primary and the seven-day window as secondary. Utilization is a
// fraction of the window. Exhaustion is left to the Claude cooldown path.
func claudeSnapshotOf(q QuotaState, now time.Time) *codexUsageSnapshot {
	if q.ObservedAt.IsZero() || len(q.Signals) == 0 || now.Sub(q.ObservedAt) > claudeQuotaMaxStaleness {
		return nil
	}
	snap := &codexUsageSnapshot{
		allowed:         true,
		primaryWindow:   claudeSignalWindow(q.Signals, claudeSignalPrefix+"5h-"),
		secondaryWindow: claudeSignalWindow(q.Signals, claudeSignalPrefix+"7d-"),
	}
	if !snap.primaryWindow.hasUsedPercent && !snap.secondaryWindow.hasUsedPercent {
		return nil
	}
	return snap
}

func claudeSignalWindow(signals map[string]string, prefix string) codexUsageWindow {
	var w codexUsageWindow
	if f, err := strconv.ParseFloat(strings.TrimSpace(signals[prefix+"Utilization"]), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		w.usedPercent = min(max(f*100, 0), claudeRankFloorPercent)
		w.hasUsedPercent = true
	}
	if sec, err := strconv.ParseInt(strings.TrimSpace(signals[prefix+"Reset"]), 10, 64); err == nil && sec > 0 {
		w.resetAt = time.Unix(sec, 0)
	}
	return w
}

// passiveQuotaSnapshotOf returns the passive usage snapshot for credentials whose
// responses carry usage windows, or nil for every other credential.
func passiveQuotaSnapshotOf(a *Auth, now time.Time) *codexUsageSnapshot {
	switch {
	case isCodexQuotaAuth(a):
		return codexSnapshotOf(a.Quota, now)
	case isClaudeQuotaAuth(a):
		return claudeSnapshotOf(a.Quota, now)
	}
	return nil
}

func quotaProviderLabel(provider string) string {
	if provider == "mixed" || provider == "" {
		return "ranked"
	}
	return provider
}

func signalBool(signals map[string]string, name string, fallback bool) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(signals[name]))
	if err != nil {
		return fallback
	}
	return v
}

func codexSignalWindow(signals map[string]string, prefix string, observedAt time.Time) codexUsageWindow {
	var w codexUsageWindow
	if f, err := strconv.ParseFloat(strings.TrimSpace(signals[prefix+"Used-Percent"]), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		w.usedPercent = f
		w.hasUsedPercent = true
	}
	if sec, err := strconv.ParseInt(strings.TrimSpace(signals[prefix+"Reset-At"]), 10, 64); err == nil && sec > 0 {
		w.resetAt = time.Unix(sec, 0)
	} else if sec, err := strconv.ParseInt(strings.TrimSpace(signals[prefix+"Reset-After-Seconds"]), 10, 64); err == nil && sec > 0 {
		w.resetAt = observedAt.Add(time.Duration(sec) * time.Second)
	}
	return w
}

// classifyCodexSnapshot maps a fresh snapshot (or nil) to a selection state.
// A higher score means the credential can afford to spend quota faster.
// Each window expires on its own: a passed reset makes that window's usage
// obsolete, but a live window that is still exhausted keeps the credential out.
func classifyCodexSnapshot(snapshot *codexUsageSnapshot, now time.Time) (quotaState, float64, time.Time) {
	if snapshot == nil {
		return quotaUnknown, 0, time.Time{}
	}
	var live []codexUsageWindow
	expired := false
	for _, w := range []codexUsageWindow{snapshot.primaryWindow, snapshot.secondaryWindow} {
		if !w.resetAt.IsZero() && !w.resetAt.After(now) {
			expired = true
			continue
		}
		live = append(live, w)
	}
	var next time.Time
	windowExhausted := false
	score := math.Inf(1)
	for _, w := range live {
		if !w.hasUsedPercent || w.resetAt.IsZero() {
			continue
		}
		remaining := min(max(1-w.usedPercent/100, 0), 1)
		if remaining <= 0 {
			windowExhausted = true
			if next.IsZero() || w.resetAt.Before(next) {
				next = w.resetAt
			}
			continue
		}
		// Clamp so a reset a few minutes away does not dominate the ranking.
		hours := math.Max(w.resetAt.Sub(now).Hours(), 0.25)
		rate := remaining / hours
		if remaining < 0.05 {
			rate *= remaining / 0.05
		}
		score = math.Min(score, rate)
	}
	// The snapshot-level flags name no window. Once a window has reset, the flags
	// most likely belong to it, so they expire with it. A live exhausted window
	// still keeps the credential out.
	flagged := !snapshot.allowed || snapshot.limitReached
	if expired && !windowExhausted {
		flagged = false
	}
	if windowExhausted || flagged {
		if next.IsZero() {
			// The snapshot-level flag names no window, so report the nearest live reset.
			for _, w := range live {
				if !w.resetAt.IsZero() && (next.IsZero() || w.resetAt.Before(next)) {
					next = w.resetAt
				}
			}
		}
		return quotaExhausted, 0, next
	}
	// An expired window's usage is unknown until the next probe.
	if expired || math.IsInf(score, 1) {
		return quotaUnknown, 0, time.Time{}
	}
	return quotaKnown, score, time.Time{}
}

// codexUnifiedQuota derives unified-route quota from a Codex passive observation.
// For quotaKnown it returns the binding remaining fraction over live windows and the
// binding window's reset. For quotaExhausted it returns the nearest reset.
func codexUnifiedQuota(q QuotaState, now time.Time) (quotaState, float64, time.Time) {
	return snapshotUnifiedQuota(codexSnapshotOf(q, now), now)
}

// snapshotUnifiedQuota derives unified-route quota from any passive usage snapshot.
func snapshotUnifiedQuota(snap *codexUsageSnapshot, now time.Time) (quotaState, float64, time.Time) {
	state, _, next := classifyCodexSnapshot(snap, now)
	switch state {
	case quotaExhausted:
		return quotaExhausted, 0, next
	case quotaKnown:
	default:
		return quotaUnknown, 0, time.Time{}
	}
	remaining := math.Inf(1)
	var reset time.Time
	for _, w := range []codexUsageWindow{snap.primaryWindow, snap.secondaryWindow} {
		if !w.hasUsedPercent || w.resetAt.IsZero() || !w.resetAt.After(now) {
			continue
		}
		r := min(max(1-w.usedPercent/100, 0), 1)
		if r < remaining {
			remaining, reset = r, w.resetAt
		}
	}
	if math.IsInf(remaining, 1) {
		return quotaUnknown, 0, time.Time{}
	}
	return quotaKnown, remaining, reset
}

func codexCredentialOf(a *Auth, hostProxyURL string) codexUsageCredential {
	cred := codexUsageCredential{proxyURL: strings.TrimSpace(a.ProxyURL)}
	if cred.proxyURL == "" {
		cred.proxyURL = hostProxyURL
	}
	if a.Attributes != nil {
		cred.token = strings.TrimSpace(a.Attributes["api_key"])
	}
	if a.Metadata != nil {
		if cred.token == "" {
			if v, ok := a.Metadata["access_token"].(string); ok {
				cred.token = strings.TrimSpace(v)
			}
		}
		if v, ok := a.Metadata["account_id"].(string); ok {
			cred.accountID = strings.TrimSpace(v)
		}
	}
	return cred
}

// fetchCodexUsage probes wham/usage and returns the result in observation form.
// It sets no timeout; the refresher's context cancels it on Stop.
func fetchCodexUsage(ctx context.Context, cred codexUsageCredential) (http.Header, error) {
	client, cleanup, err := codexUsageClient(cred.proxyURL)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	body, err := readCodexUsage(ctx, client, cred)
	if err != nil {
		return nil, err
	}
	return parseCodexUsage(body)
}

// codexUsageClient builds the probe client for a proxy setting. An empty or inherit setting
// uses the default transport (environment proxies); an invalid one is an error, never direct.
func codexUsageClient(proxyURL string) (*http.Client, func(), error) {
	client := &http.Client{}
	if proxyURL == "" {
		return client, func() {}, nil
	}
	transport, _, errProxy := proxyutil.BuildHTTPTransport(proxyURL)
	if errProxy != nil {
		return nil, nil, fmt.Errorf("codex usage: proxy: %w", errProxy)
	}
	if transport == nil {
		return client, func() {}, nil
	}
	client.Transport = transport
	return client, transport.CloseIdleConnections, nil
}

// readCodexUsage sends one wham/usage request and returns the bounded body of a 2xx reply.
func readCodexUsage(ctx context.Context, client *http.Client, cred codexUsageCredential) ([]byte, error) {
	if cred.token == "" || cred.accountID == "" {
		return nil, fmt.Errorf("codex usage: missing access token or account_id")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, codexUsageEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cred.token)
	req.Header.Set("Chatgpt-Account-Id", cred.accountID)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", codexCLIUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("quota-aware: close usage body: %v", errClose)
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("codex usage: status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, quotaUsageBodyLimit))
}

// parseCodexUsage converts a wham/usage payload into the X-Codex-* observation
// names that upstream stores for response headers, so probe results and passive
// observations share one representation. Reset offsets stay relative and are
// resolved against the observation time.
func parseCodexUsage(body []byte) (http.Header, error) {
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return nil, fmt.Errorf("codex usage: payload is not an object")
	}
	rl := firstResult(root, "rate_limit", "rateLimit")
	if !rl.IsObject() {
		return nil, fmt.Errorf("codex usage: no rate_limit object")
	}
	headers := make(http.Header)
	setCodexUsageScalar(headers, codexSignalAllowed, firstResult(rl, "allowed"))
	setCodexUsageScalar(headers, codexSignalLimitReached, firstResult(rl, "limit_reached", "limitReached"))
	setCodexUsageWindow(headers, codexSignalPrimary, firstResult(rl, "primary_window", "primaryWindow"))
	setCodexUsageWindow(headers, codexSignalSecondary, firstResult(rl, "secondary_window", "secondaryWindow"))
	if headers.Get(codexSignalPrimary+"Used-Percent") == "" && headers.Get(codexSignalSecondary+"Used-Percent") == "" {
		return nil, fmt.Errorf("codex usage: no usage windows")
	}
	return headers, nil
}

func setCodexUsageWindow(headers http.Header, prefix string, window gjson.Result) {
	if !window.IsObject() {
		return
	}
	setCodexUsageScalar(headers, prefix+"Used-Percent", firstResult(window, "used_percent", "usedPercent"))
	setCodexUsageScalar(headers, prefix+"Reset-At", firstResult(window, "reset_at", "resetAt"))
	setCodexUsageScalar(headers, prefix+"Reset-After-Seconds", firstResult(window, "reset_after_seconds", "resetAfterSeconds"))
}

func setCodexUsageScalar(headers http.Header, name string, value gjson.Result) {
	switch value.Type {
	case gjson.Number, gjson.True, gjson.False:
		headers.Set(name, strings.TrimSpace(value.Raw))
	case gjson.String:
		if s := strings.TrimSpace(value.Str); s != "" {
			headers.Set(name, s)
		}
	}
}

func firstResult(node gjson.Result, paths ...string) gjson.Result {
	for _, p := range paths {
		if v := node.Get(p); v.Exists() {
			return v
		}
	}
	return gjson.Result{}
}

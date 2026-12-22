package accountpool

import (
	"container/heap"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// sessionKeyBound keeps derived session keys bounded and printable.
	sessionKeyBound = 128
	// tokenBudgetPerAuth bounds tracked window bookkeeping per account.
	tokenBudgetPerAuth = 1 << 20
	// defaultSessionIdleTTL is how long a session may stay silent before its
	// binding expires and re-selection becomes allowed. Explicit pool or
	// account reassignment can also release a stale binding on the next pick.
	defaultSessionIdleTTL = 2 * time.Hour
	// recentRecoverySerialDuration protects an account immediately after it
	// returns from a degraded or frozen scheduler state. A short serial window
	// lets the account prove stability before configured parallelism resumes.
	recentRecoverySerialDuration = 10 * time.Minute
)

// sessionBinding tracks the selected account, its pool assignment, and the
// last request time used for idle expiry.
type sessionBinding struct {
	AuthID        string
	LastSeen      time.Time
	PoolID        string
	Borrowed      bool
	MemberPoolIDs []string
}

type sessionExpiryEntry struct {
	key      string
	lastSeen time.Time
	index    int
}

type sessionExpiryQueue []*sessionExpiryEntry

func (q sessionExpiryQueue) Len() int { return len(q) }
func (q sessionExpiryQueue) Less(i, j int) bool {
	return q[i].lastSeen.Before(q[j].lastSeen)
}
func (q sessionExpiryQueue) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].index, q[j].index = i, j
}
func (q *sessionExpiryQueue) Push(value any) {
	entry := value.(*sessionExpiryEntry)
	entry.index = len(*q)
	*q = append(*q, entry)
}
func (q *sessionExpiryQueue) Pop() any {
	old := *q
	last := len(old) - 1
	entry := old[last]
	old[last] = nil
	entry.index = -1
	*q = old[:last]
	return entry
}

// Limit configures per-account concurrency admission. Zero Max and Max15s mean
// the account is not concurrency-managed: it is picked and reserved but never gated.
type Limit struct {
	Max    int
	Max15s int
	Window time.Duration
}

// candidateLoad describes the admission pressure of one auth candidate.
type candidateLoad struct {
	AuthID   string
	Pressure uint64
	Load     uint64
}

// Engine owns reservation, session stickiness, pressure selection, and bounded
// admission for pool accounts. All state is guarded by one mutex.
type Engine struct {
	mu sync.Mutex

	limits             map[string]Limit
	lastHealth         map[string]string
	thawedAt           map[string]time.Time
	recovery           map[string]int
	serialUntil        map[string]time.Time
	active             map[string]int
	waiting            map[string]int
	requests           map[string]admissionRecord
	pending            map[string]bool // requestID -> completed while waiting for admission
	pendingSessions    map[string]admissionRecord
	inFlight           map[string]int
	history            map[string]*occupancyHistory
	reserved           map[string][]pickReservation
	sessions           map[string]sessionBinding // sessionKey -> binding + last request time
	sessionExpiry      sessionExpiryQueue        // ordered by last request time for bounded idle cleanup
	sessionExpiryByKey map[string]*sessionExpiryEntry
	busyRejections     map[string]int // sessionKey -> consecutive queue timeouts
	window             map[string][]time.Time
	epoch              uint64
	cursor             uint64
	maxBusy            int
	sessionIdleTTL     time.Duration

	now   func() time.Time
	sleep func(time.Duration)
	cfg   engineOptions
}

type engineOptions struct {
	Reserve time.Duration
	MaxWait time.Duration
	Session func(schedulerPickRequest) string
}

type admissionRecord struct {
	CallerHash string
	AuthID     string
	SessionKey string
	BindingKey string
}

type pickReservation struct {
	At        time.Time
	RequestID string
}

// NewEngine creates an engine with the given options.
func NewEngine(reserve, maxWait time.Duration, sessionFn func(schedulerPickRequest) string) *Engine {
	if reserve <= 0 {
		reserve = 10 * time.Second
	}
	if maxWait <= 0 {
		maxWait = 30 * time.Second
	}
	return &Engine{
		limits:             map[string]Limit{},
		lastHealth:         map[string]string{},
		thawedAt:           map[string]time.Time{},
		serialUntil:        map[string]time.Time{},
		active:             map[string]int{},
		waiting:            map[string]int{},
		requests:           map[string]admissionRecord{},
		pending:            map[string]bool{},
		pendingSessions:    map[string]admissionRecord{},
		inFlight:           map[string]int{},
		history:            map[string]*occupancyHistory{},
		reserved:           map[string][]pickReservation{},
		sessions:           map[string]sessionBinding{},
		sessionExpiryByKey: map[string]*sessionExpiryEntry{},
		busyRejections:     map[string]int{},
		window:             map[string][]time.Time{},
		now:                time.Now,
		sleep:              time.Sleep,
		maxBusy:            3,
		sessionIdleTTL:     defaultSessionIdleTTL,
		cfg:                engineOptions{Reserve: reserve, MaxWait: maxWait, Session: sessionFn},
	}
}

// SetMaxBusy overrides the consecutive queue-timeout budget before PickPool
// defers a pool session to the api-key provider layer. Values below 1 ignored.
func (e *Engine) SetMaxBusy(n int) {
	if e == nil || n < 1 {
		return
	}
	e.mu.Lock()
	e.maxBusy = n
	e.mu.Unlock()
}

// SetSessionIdleTTL overrides the idle gap that expires a session binding.
// Values below one second are ignored.
func (e *Engine) SetSessionIdleTTL(d time.Duration) {
	if e == nil || d < time.Second {
		return
	}
	e.mu.Lock()
	e.sessionIdleTTL = d
	e.mu.Unlock()
}

// SetTimings updates reservation and admission-wait windows in place.
// Existing in-flight state (active, waiters, sessions) is preserved so a
// hot reconfigure never drops counters or unbinds sessions.
func (e *Engine) SetTimings(reserve, maxWait time.Duration) {
	if e == nil {
		return
	}
	if reserve <= 0 {
		reserve = 10 * time.Second
	}
	if maxWait <= 0 {
		maxWait = 30 * time.Second
	}
	e.mu.Lock()
	e.cfg.Reserve = reserve
	e.cfg.MaxWait = maxWait
	e.mu.Unlock()
}

// Configure atomically replaces limits and invalidates in-flight waiters.
func (e *Engine) Configure(limits map[string]Limit) {
	if e == nil {
		return
	}
	e.mu.Lock()
	next := make(map[string]Limit, len(limits))
	for authID, limit := range limits {
		if strings.TrimSpace(authID) != "" {
			next[authID] = limit
		}
	}
	now := e.now().UTC()
	for authID := range e.limits {
		e.observeLocked(authID, now)
	}
	e.limits = next
	for authID := range next {
		e.observeLocked(authID, now)
	}
	e.epoch++
	e.mu.Unlock()
}

// ObserveCandidateStates records scheduler health transitions. An account
// that returns to active after a degraded state is admitted serially for a
// bounded recovery window, while healthy accounts retain their configured
// concurrency.
func (e *Engine) ObserveCandidateStates(candidates []schedulerAuthCandidate) {
	if e == nil || len(candidates) == 0 {
		return
	}
	now := e.now().UTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, candidate := range candidates {
		authID := strings.TrimSpace(candidate.ID)
		if authID == "" {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(candidate.Status))
		previous, seen := e.lastHealth[authID]
		if seen && isHealthyCandidateStatus(status) && !isHealthyCandidateStatus(previous) && previous != "" {
			e.recordThawLocked(authID, now)
		}
		if status != "" {
			e.lastHealth[authID] = status
		}
	}
}

func isHealthyCandidateStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "active", "enabled", "ready", "ok", "healthy":
		return true
	default:
		return false
	}
}

// Shared credentials must satisfy every enabled pool's protection window.
func (e *Engine) configureRecovery(p Policy) {
	durations := map[string]int{"": p.affinity().RecoveryMinutes}
	pools := map[string]int{}
	for _, pool := range p.Pools {
		if pool.Enabled {
			pools[pool.ID] = durations[""]
			if pool.Affinity != nil {
				pools[pool.ID] = pool.Affinity.RecoveryMinutes
			}
		}
	}
	for _, m := range p.Members {
		if m.Enabled && pools[m.PoolID] > 0 {
			durations[m.AuthID] = max(durations[m.AuthID], pools[m.PoolID])
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recovery = durations
	for id, t := range e.thawedAt {
		e.recordThawLocked(id, t)
	}
}
func (e *Engine) recoveryMinutes(id string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.minutesLocked(id)
}
func (e *Engine) minutesLocked(id string) int {
	if v := e.recovery[id]; v > 0 {
		return v
	}
	if v := e.recovery[""]; v > 0 {
		return v
	}
	return int(recentRecoverySerialDuration / time.Minute)
}
func (e *Engine) recordThawLocked(id string, t time.Time) {
	e.thawedAt[id] = t
	e.serialUntil[id] = t.Add(time.Duration(e.minutesLocked(id)) * time.Minute)
}

// The host reports actual freeze deadlines even if a frozen credential
// disappeared from the candidate list throughout its cooldown.
func (e *Engine) dispatchCapacities(candidates []schedulerAuthCandidate, serial map[string]any, raw any) map[string]int {
	thawed, _ := raw.(map[string]any)
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	capacities := make(map[string]int, len(candidates))
	for _, c := range candidates {
		if stamp, ok := thawed[c.ID].(string); ok {
			if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil && t.After(e.thawedAt[c.ID]) {
				e.recordThawLocked(c.ID, t)
			}
		} else if stamp, ok := serial[c.ID].(string); ok {
			if until, err := time.Parse(time.RFC3339Nano, stamp); err == nil && until.After(e.serialUntil[c.ID]) {
				e.serialUntil[c.ID] = until
			}
		}
		capacities[c.ID] = max(1, e.effectiveLimitLocked(c.ID, now).Max)
	}
	return capacities
}

func (e *Engine) serialRecoveryLocked(authID string, now time.Time) bool {
	until := e.serialUntil[authID]
	if until.IsZero() {
		return false
	}
	if !until.After(now) {
		delete(e.serialUntil, authID)
		return false
	}
	return true
}

// SetClock overrides the internal clock and sleep for deterministic tests. It
// must be called before any concurrent access.
func (e *Engine) SetClock(now func() time.Time, sleep func(time.Duration)) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if now != nil {
		e.now = now
	}
	if sleep != nil {
		e.sleep = sleep
	}
	e.mu.Unlock()
}

// Pick selects the least-pressure candidate with reservation and session
// stickiness. It returns "" when no candidate is eligible.
// Pick selects an account for lenient layers (global/unbound OAuth routing and
// the provider api-key layer): a session sticks while its account stays
// eligible, and silently rebinds when the account leaves the candidate set.
// Idle sessions expire after sessionIdleTTL.
func (e *Engine) Pick(request schedulerPickRequest) string {
	authID, _ := e.pick(request, false, nil)
	return authID
}

// PickPool is the strict selector for pool-bound sessions without an active
// policy-membership snapshot. A binding survives temporary candidate loss or a
// persistent busy streak and yields a coded decline instead of hopping to a
// sibling OAuth account. The service's policy-aware pick path additionally
// invalidates affinity after an explicit pool/account reassignment.
func (e *Engine) PickPool(request schedulerPickRequest) (string, string) {
	return e.pick(request, true, nil)
}

func (e *Engine) pickPool(request schedulerPickRequest, primary map[string]struct{}, borrow bool, poolID string, memberPools map[string][]string) (string, string, []string) {
	selection := &poolSelection{
		primary:     primary,
		borrow:      borrow,
		poolID:      poolID,
		memberPools: memberPools,
	}
	id, decline := e.pick(request, true, selection)
	return id, decline, selection.cooldownScope
}

func (p AffinityPolicy) canSwitch(meta map[string]any, id, retry string, busy, frozen map[string]any) bool {
	quota, _ := meta["pool_quota_accounts"].(map[string]any)
	if retry == id && retry != "" {
		switch meta["pool_retry_reason"] {
		case "disabled":
			return p.SwitchDisabled
		case "quota":
			return p.SwitchQuota
		case "frozen":
			return p.SwitchFrozen
		}
	}
	if quota[id] == true {
		return p.SwitchQuota
	}
	if frozen[id] == true {
		return p.SwitchFrozen
	}
	if retry == id && retry != "" {
		return true
	}
	if busy[id] != true {
		return p.SwitchDisabled
	}
	switch elapsed := meta["pool_wait_ms"].(type) {
	case float64:
		return elapsed >= float64(1000*p.BusySeconds)
	case int:
		return elapsed >= 1000*p.BusySeconds
	case int64:
		return elapsed >= int64(1000*p.BusySeconds)
	default:
		return p.BusySeconds == 0 || meta["pool_grace_elapsed"] == true
	}
}

func (e *Engine) pick(request schedulerPickRequest, strict bool, selection *poolSelection) (string, string) {
	if e == nil || len(request.Candidates) == 0 && selection == nil && !strict {
		return "", ""
	}
	now := e.now().UTC()
	e.mu.Lock()
	e.pruneLocked(now)

	retrySource := metadataString(request.Options.Metadata, "pool_retry_source_auth")
	sessionKey := ""
	if e.cfg.Session != nil {
		sessionKey = e.cfg.Session(request)
	}
	frozen, _ := request.Options.Metadata["pool_frozen_accounts"].(map[string]any)
	bound := e.sessions[sessionKey]
	portable, classified := request.Options.Metadata["pool_portable"].(bool)
	primaryRetry := !classified && selection != nil && (retrySource != "" || sessionKey != "" && frozen[bound.AuthID] == true && !selection.needsRebind(bound))
	if primaryRetry {
		sessionKey = ""
	}
	loads := make([]candidateLoad, 0, len(request.Candidates))
	seen := make(map[string]struct{}, len(request.Candidates))
	for _, candidate := range request.Candidates {
		authID := strings.TrimSpace(candidate.ID)
		if authID == "" {
			continue
		}
		if _, duplicate := seen[authID]; duplicate {
			continue
		}
		seen[authID] = struct{}{}
		e.observeLocked(authID, now)
		limit := e.effectiveLimitLocked(authID, now)
		reserved := len(e.reserved[authID])
		activeLoad := e.active[authID] + e.waiting[authID] + reserved
		windowUse := e.windowCountLocked(authID, now)
		if primaryRetry {
			_, member := selection.primary[authID]
			if !member || authID == retrySource || e.waiting[authID] > 0 || (limit.Max > 0 && activeLoad >= limit.Max) || (limit.Max15s > 0 && windowUse+reserved >= limit.Max15s) {
				continue
			}
		}
		load := uint64(activeLoad + windowUse)
		var pressure uint64
		if limit.Max > 0 {
			pressure = uint64(activeLoad) * uint64(1_000_000) / uint64(limit.Max)
		}
		if limit.Max15s > 0 {
			if windowPressure := uint64(windowUse) * uint64(1_000_000) / uint64(limit.Max15s); windowPressure > pressure {
				pressure = windowPressure
			}
		}
		loads = append(loads, candidateLoad{AuthID: authID, Pressure: pressure, Load: load})
	}
	if len(loads) == 0 && selection == nil && (!strict || bound.AuthID == "") {
		e.mu.Unlock()
		return "", ""
	}

	// Only a host-verified, self-contained turn may change an established
	// binding. A missing credential cannot drain, so it needs no busy grace.
	busy, _ := request.Options.Metadata["pool_busy_accounts"].(map[string]any)
	_, eligible := seen[bound.AuthID]
	// The host snapshot includes busy, cooling and model-ineligible accounts.
	// Only a disabled/deleted account or a membership change invalidates affinity.
	enabled, snapshot := request.Options.Metadata["pool_enabled_auths"].(map[string]any)
	retired := classified && snapshot && bound.AuthID != "" && !eligible && enabled[bound.AuthID] != true
	moved := retired || selection != nil && selection.needsRebind(bound)
	unavailable := !eligible || retrySource != "" && bound.AuthID == retrySource || frozen[bound.AuthID] == true
	policy := request.affinity
	if policy.Mode == "" {
		policy = Policy{}.affinity()
	}
	rebalance := portable && policy.Mode == "off"
	switchNow := portable && (rebalance || policy.Mode == "smart" && policy.canSwitch(request.Options.Metadata, bound.AuthID, retrySource, busy, frozen))
	migrate := strict && bound.AuthID != "" && !bound.Borrowed && !moved && (unavailable || rebalance) && switchNow
	if strict && unavailable && !migrate && !moved && bound.AuthID != "" && classified {
		delete(seen, bound.AuthID)
	}
	if migrate {
		// Do not release the old binding until an eligible same-pool slot
		// has been reserved. A failed move must never grant borrowing rights.
		if selection != nil {
			selection.borrow = false
		}
		spare := loads[:0]
		for _, load := range loads {
			if load.AuthID == bound.AuthID && unavailable || load.AuthID == retrySource || !rebalance && (load.Pressure >= 1_000_000 || e.waiting[load.AuthID] > 0 || e.serialRecoveryLocked(load.AuthID, now)) {
				continue
			}
			if selection != nil {
				if _, primary := selection.primary[load.AuthID]; !primary {
					continue
				}
			}
			spare = append(spare, load)
		}
		loads = spare
	}
	if strict && moved && bound.AuthID != "" {
		if classified && !portable {
			e.mu.Unlock()
			return "", "session_restart_required"
		}
		// Reserve a replacement in the primary pool before overwriting affinity.
		if selection != nil {
			selection.borrow = false
		}
	}
	if sessionKey != "" && !migrate && !(strict && moved) {
		if binding, ok := e.sessions[sessionKey]; ok && binding.AuthID != "" {
			// The request just proved the session is alive: refresh the idle
			// clock before any decline so an active session never expires.
			binding.LastSeen = now
			if strict && selection != nil {
				binding.PoolID = selection.poolID
				if _, primary := selection.primary[binding.AuthID]; primary {
					binding.Borrowed = false
					binding.MemberPoolIDs = nil
				}
			}
			e.rememberSessionLocked(sessionKey, binding)
			if _, eligible := seen[binding.AuthID]; eligible {
				streak := e.busyRejections[sessionKey]
				saturated := streak >= e.maxBusy && e.saturatedLocked(binding.AuthID, now)
				if strict {
					// Persistent saturation under strict pool routing defers to
					// the api-key provider; the binding itself is kept. Once the
					// account drains, the session probes it again and a successful
					// admission clears the streak.
					if saturated {
						e.mu.Unlock()
						return "", "account_busy"
					}
					e.reserveLocked(binding.AuthID, reservationRequestID(request), now)
					e.mu.Unlock()
					return binding.AuthID, ""
				}
				if saturated {
					// Lenient layers (api-key entries, unbound global OAuth) keep
					// the original hysteresis: a persistent saturated streak
					// releases the binding so the session reaches a free account.
					e.deleteSessionLocked(sessionKey)
					// Fall through to load-balanced rebind below.
				} else {
					e.reserveLocked(binding.AuthID, reservationRequestID(request), now)
					e.mu.Unlock()
					return binding.AuthID, ""
				}
			} else if strict {
				// A temporarily ineligible bound account (for example, cooled
				// for this model) still declines instead of hopping to a sibling.
				if selection != nil {
					selection.cooldownScope = []string{binding.AuthID}
				}
				e.mu.Unlock()
				return "", "account_pool_unavailable"
			}
			// Lenient layers rebind silently when their account disappears.
		}
	}

	if selection != nil {
		// Without a stable session identity borrowing cannot promise affinity.
		permissions := *selection
		permissions.borrow = permissions.borrow && sessionKey != "" && reservationRequestID(request) != ""
		loads = e.poolLoadsLocked(loads, &permissions, now)
		if len(loads) == 0 {
			e.mu.Unlock()
			if !permissions.borrow {
				for id := range permissions.primary {
					selection.cooldownScope = append(selection.cooldownScope, id)
				}
			}
			return "", "account_pool_no_candidates"
		}
	}

	if len(loads) == 0 {
		e.mu.Unlock()
		return "", "account_pool_no_candidates"
	}
	// Keep recovering accounts for their current sessions whenever a green
	// account has capacity. Apply this only after pool isolation is enforced.
	if slices.ContainsFunc(loads, func(l candidateLoad) bool { return l.Pressure < 1_000_000 && !e.serialRecoveryLocked(l.AuthID, now) }) {
		loads = slices.DeleteFunc(loads, func(l candidateLoad) bool { return e.serialRecoveryLocked(l.AuthID, now) })
	}
	// New session: load-balance across equal-pressure candidates.
	best := loads[0]
	for _, candidate := range loads {
		if candidate.Pressure < best.Pressure || candidate.Pressure == best.Pressure && candidate.Load < best.Load {
			best = candidate
		}
	}
	equal := make([]string, 0, len(loads))
	for _, candidate := range loads {
		if candidate.Pressure == best.Pressure && candidate.Load == best.Load {
			equal = append(equal, candidate.AuthID)
		}
	}
	var selected string
	if len(equal) == 1 {
		selected = equal[0]
	} else {
		selected = equal[e.cursor%uint64(len(equal))]
		e.cursor++
	}
	e.reserveLocked(selected, reservationRequestID(request), now)
	if sessionKey != "" {
		binding := sessionBinding{AuthID: selected, LastSeen: now}
		if strict && selection != nil {
			binding.PoolID = selection.poolID
			_, primary := selection.primary[selected]
			binding.Borrowed = !primary
			if binding.Borrowed {
				binding.MemberPoolIDs = append([]string(nil), selection.memberPools[selected]...)
			}
		}
		delete(e.busyRejections, sessionKey)
		e.rememberSessionLocked(sessionKey, binding)
	}
	e.mu.Unlock()
	return selected, ""
}

// saturatedLocked reports whether the account currently has no admission
// budget left, using the same conditions Admit queues on.
func (e *Engine) saturatedLocked(authID string, now time.Time) bool {
	limit := e.effectiveLimitLocked(authID, now)
	if limit.Max > 0 && e.active[authID] >= limit.Max {
		return true
	}
	if limit.Max15s > 0 && e.windowCountLocked(authID, now) >= limit.Max15s {
		return true
	}
	return false
}

// Touch refreshes the idle clock of an existing session binding without
// selecting anything, so a session whose requests are currently being served
// by the deferred api-key layer still counts as active. An already-expired
// binding is dropped so the next selection treats the session as fresh.
func (e *Engine) Touch(request schedulerPickRequest) {
	if e == nil {
		return
	}
	sessionKey := ""
	if e.cfg.Session != nil {
		sessionKey = e.cfg.Session(request)
	}
	if sessionKey == "" {
		return
	}
	now := e.now().UTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	binding, ok := e.sessions[sessionKey]
	if !ok || binding.AuthID == "" {
		return
	}
	if binding.LastSeen.Before(now.Add(-e.sessionIdleTTL)) && e.inFlight[sessionKey] == 0 {
		e.deleteSessionLocked(sessionKey)
		return
	}
	binding.LastSeen = now
	e.rememberSessionLocked(sessionKey, binding)
}

// Admit enters bounded admission for an already-selected auth. It blocks up to
// MaxWait when the account is saturated, then rejects retryably. admitted is
// true when the request may proceed (empty rejection). Transient rejections
// keep the session on its account. Persistent busy permits provider API-key
// fallback under PickPool, but never releases an active OAuth binding.
func (e *Engine) Admit(requestID, authID, sessionKey string, bindingKeys ...string) (code string, status int, retryable bool, admitted bool) {
	return e.admit(requestID, authID, sessionKey, "", true, bindingKeys...)
}

func (e *Engine) admit(requestID, authID, sessionKey, callerHash string, enforce bool, bindingKeys ...string) (code string, status int, retryable bool, admitted bool) {
	if e == nil {
		return "account_pool_unavailable", 503, true, false
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return "", 0, false, true // no account identity to gate
	}
	now := e.now().UTC()
	deadline := now.Add(e.cfg.MaxWait)
	record := admissionRecord{AuthID: authID, SessionKey: sessionKey, CallerHash: callerHash}
	if len(bindingKeys) > 0 {
		record.BindingKey = bindingKeys[0]
	}

	for {
		e.mu.Lock()
		e.pruneLocked(now)
		limit := e.effectiveLimitLocked(authID, now)

		if record, exists := e.requests[requestID]; exists {
			if record.AuthID == authID {
				// A same-account retry may have made another pick. Consume only
				// its fresh reservation without recounting the held execution.
				e.consumeReservationLocked(authID, requestID)
				e.mu.Unlock()
				return "", 0, false, true // duplicate admission for the same request
			}
			e.releaseAuthLocked(record.AuthID)
			e.releaseAdmissionSessionsLocked(record, now)
			delete(e.requests, requestID)
		}
		if canceled, exists := e.pending[requestID]; exists && canceled {
			e.finishPendingLocked(requestID, now, true)
			e.mu.Unlock()
			return "request_canceled", 499, false, false
		}
		if _, exists := e.pending[requestID]; !exists {
			e.pending[requestID] = false
			e.pendingSessions[requestID] = record
			e.holdAdmissionSessionsLocked(record)
			// An expired or unselected request must not consume another pick.
			e.consumeReservationLocked(authID, requestID)
		}

		windowUse := 0
		if limit.Max15s > 0 {
			windowUse = e.windowCountLocked(authID, now)
		}
		// The concurrency budget governs executing requests only. Counting
		// queued waiters would block admission once the queue reaches the limit,
		// leaving an idle account unable to drain its queue until timeouts fire.
		busyConcurrent := limit.Max > 0 && e.active[authID] >= limit.Max
		busyWindow := limit.Max15s > 0 && windowUse >= limit.Max15s
		if !enforce || (!busyConcurrent && !busyWindow) {
			e.active[authID]++
			e.observeLocked(authID, now)
			if limit.Max15s > 0 {
				e.appendWindowLocked(authID, now)
			}
			// The caller's own namespaced session key is provided by the service;
			// never scan the shared sessions map (it can hold other callers'
			// sessions bound to this account and misattribute streaks).
			if binding, tracked := e.sessions[sessionKey]; sessionKey != "" && tracked && binding.AuthID == authID {
				e.busyRejections[sessionKey] = 0 // only the current account clears its streak
			}
			e.finishPendingLocked(requestID, now, false)
			e.requests[requestID] = record
			e.mu.Unlock()
			return "", 0, false, true
		}

		if !now.Before(deadline) {
			// Count one full queue timeout for the caller's session. The
			// binding is never released here anymore: a session stays pinned
			// to its account through any number of failures (single-account
			// realism). The streak only tells PickPool to defer the OAuth
			// layer to the api-key provider while the account stays saturated.
			if binding, tracked := e.sessions[sessionKey]; sessionKey != "" && tracked && binding.AuthID == authID {
				e.busyRejections[sessionKey]++
			}
			e.finishPendingLocked(requestID, now, true)
			e.mu.Unlock()
			return "account_busy", 503, true, false
		}
		e.waiting[authID]++
		e.observeLocked(authID, now)
		waiterEpoch := e.epoch
		e.mu.Unlock()

		e.waitForSlot(requestID, authID, waiterEpoch, deadline)
		now = e.now().UTC()
	}
}

func (e *Engine) waitForSlot(requestID, authID string, waiterEpoch uint64, deadline time.Time) {
	for {
		e.mu.Lock()
		if canceled, exists := e.pending[requestID]; exists && canceled {
			e.lowerWaitingLocked(authID)
			e.mu.Unlock()
			return
		}
		if e.epoch != waiterEpoch {
			e.lowerWaitingLocked(authID)
			e.mu.Unlock()
			return
		}
		now := e.now()
		limit := e.effectiveLimitLocked(authID, now)
		windowUse := 0
		if limit.Max15s > 0 {
			windowUse = e.windowCountLocked(authID, now)
		}
		busyConcurrent := limit.Max > 0 && e.active[authID] >= limit.Max
		busyWindow := limit.Max15s > 0 && windowUse >= limit.Max15s
		slotFree := !busyConcurrent && !busyWindow
		e.mu.Unlock()
		if slotFree || !now.Before(deadline) {
			e.mu.Lock()
			e.lowerWaitingLocked(authID)
			e.mu.Unlock()
			return
		}
		remaining := deadline.Sub(now)
		if remaining > 50*time.Millisecond {
			remaining = 50 * time.Millisecond
		}
		e.sleep(remaining)
	}
}

// Complete releases an admitted request or cancels a queued one when its caller
// finishes before admission returns.
func (e *Engine) Complete(requestID string) {
	if e == nil || requestID == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if record, exists := e.requests[requestID]; exists {
		delete(e.requests, requestID)
		e.releaseAuthLocked(record.AuthID)
		e.releaseAdmissionSessionsLocked(record, e.now().UTC())
		return
	}
	if _, exists := e.pending[requestID]; exists {
		e.pending[requestID] = true
	}
}

// StateSnapshot returns per-auth diagnostics.
type StateSnapshot struct {
	Active         int     `json:"active"`
	Waiting        int     `json:"waiting"`
	Reserved       int     `json:"reserved"`
	WindowHit      int     `json:"windowHit"`
	AverageActive  float64 `json:"averageActive"`
	BorrowReady    bool    `json:"borrowReady"`
	Borrowable     bool    `json:"borrowable"`
	SerialRecovery bool    `json:"serialRecovery"`
	SerialUntil    string  `json:"serialUntil,omitempty"`
	// Only canonical key prefixes are returned, never session IDs.
	ActiveCallers  map[string]int `json:"activeCallers,omitempty"`
	WaitingCallers map[string]int `json:"waitingCallers,omitempty"`
	Limit          Limit          `json:"-"`
}

// Snapshot returns per-auth concurrency diagnostics for management display.
func (e *Engine) Snapshot(authID string) StateSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked(authID)
}

func (e *Engine) snapshots() map[string]StateSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneLocked(e.now())
	ids := map[string]bool{}
	for id := range e.limits {
		ids[id] = true
	}
	for id := range e.active {
		ids[id] = true
	}
	for id := range e.waiting {
		ids[id] = true
	}
	for id := range e.reserved {
		ids[id] = true
	}
	for id := range e.serialUntil {
		ids[id] = true
	}
	states := make(map[string]StateSnapshot, len(ids))
	for id := range ids {
		states[id] = e.snapshotLocked(id)
	}
	return states
}

func (e *Engine) snapshotLocked(authID string) StateSnapshot {
	now := e.now()
	e.pruneLocked(now)
	mean, ready := e.observeLocked(authID, now).mean(now)
	callers := func(records map[string]admissionRecord) map[string]int {
		var counts map[string]int
		for _, r := range records {
			if r.AuthID == authID && r.CallerHash != "" {
				if counts == nil {
					counts = map[string]int{}
				}
				counts[r.CallerHash]++
			}
		}
		return counts
	}
	serialRecovery := e.serialRecoveryLocked(authID, now)
	serialUntil := ""
	if serialRecovery {
		serialUntil = e.serialUntil[authID].UTC().Format(time.RFC3339)
	}
	return StateSnapshot{
		Active:         e.active[authID],
		Waiting:        e.waiting[authID],
		Reserved:       len(e.reserved[authID]),
		WindowHit:      e.windowCountLocked(authID, now),
		AverageActive:  mean,
		BorrowReady:    ready,
		Borrowable:     e.borrowableLocked(authID, now),
		SerialRecovery: serialRecovery,
		SerialUntil:    serialUntil,
		ActiveCallers:  callers(e.requests),
		WaitingCallers: callers(e.pendingSessions),
		Limit:          e.effectiveLimitLocked(authID, now),
	}
}

// limitOf returns the configured limit or an empty (ungated) limit when the
// account is not explicitly managed.
func (e *Engine) limitOf(authID string) Limit {
	return e.limits[authID]
}

func (e *Engine) effectiveLimitLocked(authID string, now time.Time) Limit {
	limit := e.limitOf(authID)
	if e.serialRecoveryLocked(authID, now) {
		limit.Max = 1
	}
	return limit
}

func (e *Engine) reserveLocked(authID, requestID string, now time.Time) {
	if requestID != "" {
		for _, reservation := range e.reserved[authID] {
			if reservation.RequestID == requestID {
				return
			}
		}
	}
	e.reserved[authID] = append(e.reserved[authID], pickReservation{At: now, RequestID: requestID})
}

func (e *Engine) consumeReservationLocked(authID, requestID string) {
	if requestID == "" {
		return
	}
	queue := e.reserved[authID]
	for index, reservation := range queue {
		if reservation.RequestID != requestID {
			continue
		}
		queue = append(queue[:index], queue[index+1:]...)
		if len(queue) == 0 {
			delete(e.reserved, authID)
		} else {
			e.reserved[authID] = queue
		}
		return
	}
}

// releaseReservation drops an unused selection from the losing provider layer.
func (e *Engine) releaseReservation(authID, requestID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.consumeReservationLocked(authID, requestID)
}

func (e *Engine) finishPendingLocked(requestID string, now time.Time, release bool) {
	if release {
		e.releaseAdmissionSessionsLocked(e.pendingSessions[requestID], now)
	}
	delete(e.pendingSessions, requestID)
	delete(e.pending, requestID)
}

func (e *Engine) holdAdmissionSessionsLocked(record admissionRecord) {
	if record.SessionKey != "" {
		e.inFlight[record.SessionKey]++
	}
	if record.BindingKey != "" && record.BindingKey != record.SessionKey {
		e.inFlight[record.BindingKey]++
	}
}

func (e *Engine) releaseAdmissionSessionsLocked(record admissionRecord, now time.Time) {
	e.releaseSessionLocked(record.SessionKey, now)
	if record.BindingKey != record.SessionKey {
		e.releaseSessionLocked(record.BindingKey, now)
	}
}

func (e *Engine) releaseSessionLocked(key string, now time.Time) {
	if key == "" || e.inFlight[key] == 0 {
		return
	}
	e.inFlight[key]--
	if e.inFlight[key] == 0 {
		delete(e.inFlight, key)
	}
	if binding, ok := e.sessions[key]; ok {
		binding.LastSeen = now
		e.rememberSessionLocked(key, binding)
	}
}

func (e *Engine) releaseAuthLocked(authID string) {
	if e.active[authID] > 0 {
		e.active[authID]--
		e.observeLocked(authID, e.now().UTC())
	}
}

func (e *Engine) lowerWaitingLocked(authID string) {
	if e.waiting[authID] > 0 {
		e.waiting[authID]--
		e.observeLocked(authID, e.now().UTC())
	}
}

func (e *Engine) rememberSessionLocked(key string, binding sessionBinding) {
	e.sessions[key] = binding
	if entry := e.sessionExpiryByKey[key]; entry != nil {
		entry.lastSeen = binding.LastSeen
		heap.Fix(&e.sessionExpiry, entry.index)
		return
	}
	entry := &sessionExpiryEntry{key: key, lastSeen: binding.LastSeen}
	e.sessionExpiryByKey[key] = entry
	heap.Push(&e.sessionExpiry, entry)
}

func (e *Engine) deleteSessionLocked(key string) {
	if entry := e.sessionExpiryByKey[key]; entry != nil {
		heap.Remove(&e.sessionExpiry, entry.index)
		delete(e.sessionExpiryByKey, key)
	}
	delete(e.sessions, key)
	delete(e.busyRejections, key)
}

func (e *Engine) pruneLocked(now time.Time) {
	cutoff := now.Add(-e.cfg.Reserve)
	// The heap keeps idle cleanup proportional to expired sessions instead
	// of scanning every binding while the engine lock is held.
	sessionCutoff := now.Add(-e.sessionIdleTTL)
	for len(e.sessionExpiry) > 0 && e.sessionExpiry[0].lastSeen.Before(sessionCutoff) {
		key := e.sessionExpiry[0].key
		if e.inFlight[key] > 0 {
			binding := e.sessions[key]
			binding.LastSeen = now
			e.rememberSessionLocked(key, binding)
		} else {
			e.deleteSessionLocked(key)
		}
	}
	for authID, queue := range e.reserved {
		if len(queue) == 0 {
			continue
		}
		kept := queue[:0]
		for _, reservation := range queue {
			if !reservation.At.Before(cutoff) {
				kept = append(kept, reservation)
			}
		}
		if len(kept) == 0 {
			delete(e.reserved, authID)
		} else {
			e.reserved[authID] = kept
		}
	}
}

func (e *Engine) windowCountLocked(authID string, now time.Time) int {
	window := e.limits[authID].Window
	if window <= 0 {
		window = 15 * time.Second
	}
	cutoff := now.Add(-window)
	queue := e.window[authID]
	count := 0
	kept := queue[:0]
	for _, at := range queue {
		if at.Before(cutoff) {
			continue
		}
		kept = append(kept, at)
		count++
	}
	if len(kept) == 0 {
		delete(e.window, authID)
	} else {
		e.window[authID] = kept
	}
	return count
}

func (e *Engine) appendWindowLocked(authID string, now time.Time) {
	queue := e.window[authID]
	if len(queue) >= tokenBudgetPerAuth {
		queue = queue[len(queue)-tokenBudgetPerAuth/2:]
	}
	e.window[authID] = append(queue, now)
}

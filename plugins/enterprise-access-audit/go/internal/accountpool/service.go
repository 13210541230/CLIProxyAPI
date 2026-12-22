package accountpool

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Path constants for the account-pool Management API (relative to /v0/management).
const (
	// PluginSegment is the plugin-relative prefix shared with the audit routes.
	PluginSegment     = "/enterprise-access-audit"
	Prefix            = "/account-pool"
	SnapshotPath      = Prefix
	PolicyPath        = Prefix + "/policy"
	ConcurrencyPath   = Prefix + "/concurrency-limits"
	DiagnosticsPath   = Prefix + "/state"
	ExclusiveProvider = ProviderCodex
)

// RoutePrefix returns the full account-pool route prefix under the given CPA management base path.
func RoutePrefix(basePath string) string {
	basePath = strings.TrimRight(strings.TrimSpace(basePath), "/")
	if basePath == "" {
		basePath = "/v0/management"
	}
	return basePath + PluginSegment + Prefix
}

// Options carries construction settings for the Service.
type Options struct {
	DataDir string
	Reserve time.Duration
	MaxWait time.Duration
	// MaxBusy is the number of consecutive queue timeouts before the pool
	// layer defers a bound session to the api-key provider. Zero uses the
	// engine default.
	MaxBusy int
	// SessionIdleTTL is the idle gap that releases a session binding and
	// allows re-selection. Zero uses the engine default (2 hours).
	SessionIdleTTL time.Duration
	Enabled        bool
}

// Service routes codex scheduler picks by caller pool binding and enforces
// per-account concurrency. Unbound callers delegate to the host builtin.
type Service struct {
	mu      sync.RWMutex
	policy  Policy
	ready   bool
	lastErr string

	persist *persistence
	engine  *Engine
	enabled bool
}

// New creates a Service with the given options. Options.Enabled gates both
// pool scheduling and per-account concurrency admission.
func New(opts Options) *Service {
	service := &Service{
		persist: newPersistence(opts.DataDir),
		engine:  NewEngine(opts.Reserve, opts.MaxWait, sessionKey),
		enabled: opts.Enabled,
	}
	if opts.MaxBusy > 0 {
		service.engine.SetMaxBusy(opts.MaxBusy)
	}
	if opts.SessionIdleTTL > 0 {
		service.engine.SetSessionIdleTTL(opts.SessionIdleTTL)
	}
	return service
}

// Enabled reports whether account-pool scheduling is active.
func (s *Service) Enabled() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.enabled
}

// Reload loads the persisted policy and limits after (re)configuration.
func (s *Service) Reload() error {
	if s == nil {
		return nil
	}
	p, errLoadPolicy := s.persist.loadPolicy()
	if errLoadPolicy != nil {
		return errLoadPolicy
	}
	limits, errLoadLimits := s.persist.loadLimits()
	if errLoadLimits != nil {
		return errLoadLimits
	}
	s.configureLimits(limits)
	s.mu.Lock()
	s.engine.configureRecovery(p)
	if p.Version > 0 {
		s.policy = p
		s.ready = true
		s.lastErr = ""
	} else {
		s.policy = Policy{}
		s.ready = false
	}
	s.mu.Unlock()
	return nil
}

// Reconfigure applies new options in place while preserving live engine
// state (active requests, waiters, reservations, session bindings). A hot
// reconfigure must never drop counters or rebind sessions; only persisted
// inputs (data dir, policy, limits) and timing budgets are refreshed.
func (s *Service) Reconfigure(opts Options) error {
	if s == nil {
		return errors.New("account pool service is unavailable")
	}
	s.mu.Lock()
	changedDir := opts.DataDir != "" && (s.persist == nil || s.persist.dataDir != opts.DataDir)
	if changedDir {
		s.persist = newPersistence(opts.DataDir)
	}
	s.enabled = opts.Enabled
	s.mu.Unlock()
	s.engine.SetTimings(opts.Reserve, opts.MaxWait)
	if opts.MaxBusy > 0 {
		s.engine.SetMaxBusy(opts.MaxBusy)
	}
	if opts.SessionIdleTTL > 0 {
		s.engine.SetSessionIdleTTL(opts.SessionIdleTTL)
	}
	return s.Reload()
}

// EnabledWithDataDir is a convenience for tests: enable and re-root the service.
func (s *Service) EnabledWithDataDir(enabled bool, dataDir string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.enabled = enabled
	s.persist = newPersistence(dataDir)
	s.mu.Unlock()
	_ = s.Reload()
}

// Apply normalizes, validates, persists, and activates a policy snapshot.
func (s *Service) Apply(raw []byte) (Status, error) {
	if s == nil {
		return Status{}, errors.New("account pool service is unavailable")
	}
	var envelope Envelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Status{}, fmt.Errorf("decode account pool policy: %w", err)
	}
	if envelope.Policy.Version == 0 && len(raw) > 0 {
		var direct Policy
		if err := json.Unmarshal(raw, &direct); err == nil {
			envelope.Policy = direct
		}
	}
	next, errNormalize := Normalize(envelope.Policy)
	if errNormalize != nil {
		s.setError(errNormalize)
		return Status{}, errNormalize
	}
	if next.Hash == "" {
		// The management UI publishes without a precomputed digest; the plugin
		// canonicalizes it so version/conflict matching stays authoritative.
		next.Hash = Hash(next)
	} else if errValidate := ValidateHash(next); errValidate != nil {
		s.setError(errValidate)
		return Status{}, errValidate
	}
	// Hold the write lock across check + persist + activate so concurrent
	// publishers cannot interleave (an older version must never overwrite a
	// newer one on disk, and memory/disk cannot diverge).
	s.mu.Lock()
	current, ready := s.policy, s.ready
	failLocked := func(err error) (Status, error) {
		s.lastErr = err.Error()
		s.mu.Unlock()
		return Status{}, err
	}
	if ready && next.Version < current.Version {
		_, errStale := failLocked(fmt.Errorf("stale account pool policy version %d; active version is %d", next.Version, current.Version))
		return Status{}, errStale
	}
	if ready && next.Version == current.Version {
		if next.Hash != current.Hash {
			_, errConflict := failLocked(errors.New("conflicting account pool policy for the active version"))
			return Status{}, errConflict
		}
		status := policyStatus(s.policy, s.ready, s.lastErr)
		status.Enabled = s.enabled
		s.mu.Unlock()
		return status, nil
	}
	if errPersist := s.persist.savePolicy(next); errPersist != nil {
		_, errSave := failLocked(errPersist)
		return Status{}, errSave
	}
	s.engine.configureRecovery(next)
	s.policy = next
	s.ready = true
	s.lastErr = ""
	status := policyStatus(s.policy, s.ready, s.lastErr)
	status.Enabled = s.enabled
	s.mu.Unlock()
	// Keep session records across publication; the next pick validates the
	// current caller pool and account membership before reusing the affinity.
	return status, nil
}

// PutLimits replaces the per-account concurrency limits and persists them.
func (s *Service) PutLimits(items []AccountLimit) error {
	if s == nil {
		return errors.New("account pool service is unavailable")
	}
	persisted := make(map[string]AccountLimit, len(items))
	for _, item := range items {
		authID := strings.TrimSpace(item.AuthID)
		if authID == "" {
			continue
		}
		if item.Limit < 0 || item.Limit > 1000 {
			return fmt.Errorf("account limit for %q must be between 0 and 1000", authID)
		}
		if item.Limit15s < 0 || item.Limit15s > 100000 {
			return fmt.Errorf("account window limit for %q must be between 0 and 100000", authID)
		}
		window := item.WindowSeconds
		if window <= 0 {
			window = 15
		}
		item.WindowSeconds = window
		// Persist under the trimmed id: the memory map key is already trimmed,
		// so a spaced AuthID field would restart as an unconfigured account.
		item.AuthID = authID
		persisted[authID] = item
	}
	if errPersist := s.persist.saveLimits(persisted); errPersist != nil {
		return errPersist
	}
	s.configureLimits(persisted)
	return nil
}

// LimitsView returns the persisted per-account limits for diagnostics.
func (s *Service) LimitsView() map[string]AccountLimit {
	limits, err := s.persist.loadLimits()
	if err != nil || limits == nil {
		return map[string]AccountLimit{}
	}
	return limits
}

// Pick implements the codex scheduler pick.
//
// The host routes every codex scheduler request to this plugin when an
// exclusive claim is active. With the pool disabled, the plugin delegates
// selection back to CPA's builtin round-robin scheduler; otherwise it routes
// candidates according to policy.
func (s *Service) Pick(request SchedulerPickRequest) SchedulerPickResponse {
	if s == nil {
		return notHandled()
	}
	if !requestIsCodex(request) {
		return notHandled()
	}
	// Track degraded-to-active transitions before selecting, including while
	// pool scheduling is temporarily disabled.
	serial, _ := request.Options.Metadata["pool_serial_until"].(map[string]any)
	if serial == nil {
		s.engine.ObserveCandidateStates(request.Candidates)
	}
	capacities := s.engine.dispatchCapacities(request.Candidates, serial, request.Options.Metadata["pool_thawed_at"])
	if !s.Enabled() {
		return SchedulerPickResponse{Decision: "delegate_builtin", DelegateBuiltin: "round-robin", Handled: true}
	}

	// Candidate layers (binding decision): provider-configured api-key
	// credentials are never constrained by pool membership; pool semantics
	// apply only to OAuth authentication-file credentials.
	apiKeyCands, oauthCands := splitSchedulerCandidates(request.Candidates)
	caller := callerNamespace(request.Options.Metadata)

	// Keep the bound session's idle clock ticking on every request, even
	// when the api-key layer ends up serving it: the idle window measures
	// time since the session's last request, not its last OAuth success.
	s.touchBoundSession(request, caller)

	oauthResp, poolRetry := s.pickOAuthLayer(request, oauthCands, capacities)
	if oauthResp != nil && oauthResp.AuthID != "" {
		oauthResp.RecoveryMinutes = s.engine.recoveryMinutes(oauthResp.AuthID)
		oauthResp.ExecutionLimit = capacities[oauthResp.AuthID]
	}
	if oauthResp != nil && (poolRetry || request.Options.Metadata["pool_portable"] == false && oauthResp.Decision == "reject" || len(oauthResp.QueueBusy) > 0 && request.Options.Metadata["pool_portable"] == true) {
		return *oauthResp
	}
	var apiKeyResp *SchedulerPickResponse
	if len(apiKeyCands) > 0 {
		scoped := withSessionNamespace(request, nsJoin("apikey", caller))
		scoped.Candidates = apiKeyCands
		if authID := s.engine.Pick(scoped); authID != "" {
			resp := selected(authID)
			apiKeyResp = &resp
		}
	}

	result := decideLayeredPick(request, oauthResp, apiKeyResp)
	for _, resp := range []*SchedulerPickResponse{oauthResp, apiKeyResp} {
		if resp != nil && resp.Decision == "selected" && resp.AuthID != result.AuthID {
			s.engine.releaseReservation(resp.AuthID, reservationRequestID(request))
		}
	}
	return result
}

func restartSessionResponse() *SchedulerPickResponse {
	resp := reject("session_restart_required", http.StatusBadRequest, false, "原会话所用账号已停用、删除或移出账号池，无法继续使用原上下文。请新建会话并重新发送任务。")
	return &resp
}

// pickOAuthLayer applies pool semantics to OAuth candidates: disabled or
// unconfigured pools fall back to global selection so a stale exclusive
// registration keeps serving requests instead of failing closed.
func (s *Service) pickOAuthLayer(request SchedulerPickRequest, candidates []schedulerAuthCandidate, capacities map[string]int) (*SchedulerPickResponse, bool) {
	scoped := request
	busy, _ := request.Options.Metadata["pool_busy_accounts"].(map[string]any)
	counts, _ := request.Options.Metadata["pool_active_counts"].(map[string]any)
	waiting := map[string]bool{}
	scoped.Candidates = nil
	for _, c := range candidates {
		n, _ := counts[c.ID].(float64)
		if integer, ok := counts[c.ID].(int); ok {
			n = float64(integer)
		}
		if busy[c.ID] == true && (n <= 0 || n >= float64(capacities[c.ID])) {
			waiting[c.ID] = true
		} else {
			scoped.Candidates = append(scoped.Candidates, c)
		}
	}
	caller := callerNamespace(request.Options.Metadata)
	globalPick := func(namespace string) *SchedulerPickResponse {
		scoped = withSessionNamespace(scoped, namespace)
		_, classified := scoped.Options.Metadata["pool_portable"].(bool)
		authID, decline := s.engine.pick(scoped, classified, nil)
		if decline == "session_restart_required" {
			return restartSessionResponse()
		}
		if authID != "" {
			resp := selected(authID)
			return &resp
		}
		if len(waiting) > 0 {
			resp := reject("account_pool_unavailable", 503, true, "accounts occupied")
			for id := range waiting {
				resp.QueueBusy = append(resp.QueueBusy, id)
			}
			return &resp
		}
		if classified && decline != "" {
			resp := reject("account_pool_unavailable", 503, true, "bound account unavailable")
			return &resp
		}
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Keep publication ordered with the affinity update: an older snapshot
	// must not overwrite a binding selected under a newer pool assignment.
	enabled, p, ready := s.enabled, s.policy, s.ready
	scoped.affinity = p.affinity()
	// A concurrent disable after Pick's initial check is treated as a
	// pass-through for this in-flight selection; subsequent picks delegate
	// directly to the host builtin.
	if !enabled {
		return globalPick(oauthNamespace(false, false, "", caller)), false
	}

	// A management-authorized probe targets a single credential rather than
	// an employee's pool binding. Still use the same engine and AdmitIntercept
	// so reservations, concurrency and request-window limits remain enforced.
	probe, _ := request.Options.Metadata["management_credential_probe"].(bool)
	pin := metadataString(request.Options.Metadata, "pinned_auth_id")
	if probe && metadataString(request.Options.Metadata, "source") == "plugin_host_model_callback" &&
		strings.TrimSpace(pin) != "" && len(request.Candidates) == 1 && request.Candidates[0].ID == pin {
		return globalPick("management-probe:" + pin), false
	}

	// Empty policy: nothing to enforce. Pass codex through to the global
	// selector so the service stays usable before any pool is configured.
	globalOAuth := func(ready bool) (*SchedulerPickResponse, bool) {
		resp := globalPick(oauthNamespace(true, ready, "", caller))
		return resp, resp != nil && resp.Decision == "reject" && request.Options.Metadata["pool_portable"] == true
	}
	if !ready || len(p.Pools) == 0 {
		return globalOAuth(false)
	}

	callerHash := callerHashOf(request)
	if callerHash == "" {
		resp := reject("identity_missing", http.StatusBadRequest, false, "caller hash is required for Codex pool routing")
		return &resp, false
	}
	binding, bound := CallerBinding(p, callerHash)
	if !bound {
		return globalOAuth(true)
	}
	poolRetry := metadataString(request.Options.Metadata, "pool_retry_source_auth") != ""
	poolID := binding.PoolID
	pool, ok := PoolByID(p, poolID)
	if !ok || !pool.Enabled {
		resp := reject("account_pool_disabled", http.StatusServiceUnavailable, true, "assigned pool is disabled or missing")
		return &resp, poolRetry
	}
	if pool.Affinity != nil {
		scoped.affinity = *pool.Affinity
	}
	primary := make(map[string]struct{})
	allowed := make(map[string]struct{})
	memberPools := make(map[string][]string)
	enabledPools := make(map[string]bool, len(p.Pools))
	for _, item := range p.Pools {
		enabledPools[item.ID] = item.Enabled
	}
	for _, member := range p.Members {
		if !member.Enabled || !enabledPools[member.PoolID] {
			continue
		}
		allowed[member.AuthID] = struct{}{}
		memberPools[member.AuthID] = append(memberPools[member.AuthID], member.PoolID)
		if member.PoolID == poolID {
			primary[member.AuthID] = struct{}{}
		}
	}
	// Existing bindings can remain on a previously borrowed enabled member
	// after exemption revocation. New-session permissions are checked inside
	// the engine, under the same lock as account reservation.
	filtered := make([]schedulerAuthCandidate, 0, len(candidates))
	for _, candidate := range scoped.Candidates {
		if _, ok := allowed[candidate.ID]; ok {
			filtered = append(filtered, candidate)
		}
	}
	scoped.Candidates = filtered
	scoped = withSessionNamespace(scoped, oauthNamespace(true, true, poolID, caller))
	// The engine revalidates membership and any permitted same-pool move
	// under the reservation lock.
	authID, decline, scope := s.engine.pickPool(scoped, primary, binding.CrossPoolExempt, poolID, memberPools)
	if decline == "session_restart_required" {
		return restartSessionResponse(), true
	}
	if authID != "" {
		resp := selected(authID)
		for id := range primary {
			resp.CooldownScope = append(resp.CooldownScope, id)
		}
		return &resp, poolRetry
	}
	if len(waiting) > 0 {
		targets := scope
		if decline == "account_pool_no_candidates" {
			targets = nil
			for id := range primary {
				targets = append(targets, id)
			}
		}
		resp := reject("account_pool_unavailable", 503, true, "eligible pool accounts occupied")
		for _, id := range targets {
			if waiting[id] && id != metadataString(request.Options.Metadata, "pool_retry_source_auth") {
				resp.QueueBusy = append(resp.QueueBusy, id)
			}
		}
		if len(resp.QueueBusy) > 0 {
			resp.QueuePool = poolID
			resp.QueueSeconds = pool.QueueSeconds
			resp.QueueOff = pool.QueueOff
			resp.QueueMax = pool.QueueMax
			resp.QueueKeyMax = pool.QueueKeyMax
			return &resp, poolRetry
		}
	}
	if decline == "account_busy" {
		resp := reject("account_busy", http.StatusServiceUnavailable, true, "bound account is saturated; deferring to the api-key provider if configured")
		return &resp, poolRetry
	}
	if decline == "account_pool_no_candidates" {
		resp := reject("account_pool_unavailable", http.StatusServiceUnavailable, true, "assigned account pool has no eligible candidates for this request; deferring to the api-key provider if configured")
		resp.CooldownScope = scope
		return &resp, poolRetry
	}
	resp := reject("account_pool_unavailable", http.StatusServiceUnavailable, true, "bound account is not an eligible candidate for this request")
	if request.Options.Metadata["pool_portable"] == true {
		resp.CooldownScope = scope
		return &resp, true
	}
	resp.CooldownScope = scope
	if len(scope) > 0 && request.Options.Metadata["pool_account_switch_allowed"] == true {
		resp.CooldownScope = nil
		for id := range primary {
			resp.CooldownScope = append(resp.CooldownScope, id)
		}
	}
	return &resp, poolRetry
}

// touchBoundSession refreshes the idle clock of the caller's pool binding
// without selecting anything, so sessions served by the deferred api-key
// layer still count as active.
func (s *Service) touchBoundSession(request SchedulerPickRequest, caller string) {
	if s == nil || caller == "" {
		return
	}
	s.mu.RLock()
	enabled, ready, p := s.enabled, s.ready, s.policy
	s.mu.RUnlock()
	if !enabled || !ready {
		return
	}
	poolID, bound := BindingPool(p, caller)
	if !bound || poolID == "" {
		return
	}
	s.engine.Touch(withSessionNamespace(request, oauthNamespace(true, true, poolID, caller)))
}

// splitSchedulerCandidates separates provider-configured api-key credentials
// from OAuth authentication-file credentials using source/auth-kind markers
// that survive the host's sensitive-attribute redaction.
func splitSchedulerCandidates(candidates []schedulerAuthCandidate) (apiKey []schedulerAuthCandidate, oauth []schedulerAuthCandidate) {
	for _, candidate := range candidates {
		if candidateIsProviderAPIKey(candidate) {
			apiKey = append(apiKey, candidate)
		} else {
			oauth = append(oauth, candidate)
		}
	}
	return apiKey, oauth
}

func candidateIsProviderAPIKey(candidate schedulerAuthCandidate) bool {
	attrs := candidate.Attributes
	if attrs == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(attrs["auth_kind"]), "apikey") {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(attrs["source"])), "config:") {
		return true
	}
	return strings.TrimSpace(attrs["config_index"]) != ""
}

// isProviderAPIKeyAuthID reports whether a selected auth id belongs to the
// provider-configured api-key layer (synthesized ids embed ":apikey:").
func isProviderAPIKeyAuthID(authID string) bool {
	return strings.Contains(authID, ":apikey:")
}

// nsJoin builds a bounded printable namespace fragment sequence.
func nsJoin(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if value == "" {
			continue
		}
		out = append(out, value)
	}
	return strings.Join(out, ":")
}

// withSessionNamespace returns a pick request whose metadata carries the
// routing-layer namespace (metadata map is cloned, never mutated in place).
func withSessionNamespace(request schedulerPickRequest, namespace string) schedulerPickRequest {
	scoped := request
	if namespace == "" {
		return scoped
	}
	metadata := make(map[string]any, len(request.Options.Metadata)+1)
	for key, value := range request.Options.Metadata {
		metadata[key] = value
	}
	metadata[sessionNamespaceKey] = namespace
	scoped.Options.Metadata = metadata
	return scoped
}

// oauthNamespace is mirrored by admissionNamespace. Bound OAuth sessions are
// keyed by caller, not department pool or exemption status: policy changes
// must never create a new identity for an active conversation.
func oauthNamespace(enabled, ready bool, poolID, boundCaller string) string {
	caller := normalizeNamespace(boundCaller)
	switch {
	case !enabled:
		return nsJoin("oauth-off", caller)
	case !ready:
		return nsJoin("oauth-empty", caller)
	case poolID != "":
		return nsJoin("pool", caller)
	default:
		return nsJoin("oauth-glob", caller)
	}
}

// admissionNamespace recomputes the pick-time namespace from execution
// metadata. It intentionally mirrors Pick's branch order.
func (s *Service) admissionNamespace(authID string, metadata map[string]any) string {
	probe, _ := metadata["management_credential_probe"].(bool)
	if probe && metadataString(metadata, "source") == "plugin_host_model_callback" &&
		metadataString(metadata, "pinned_auth_id") == authID {
		return "management-probe:" + authID
	}
	caller := callerNamespace(metadata)
	if isProviderAPIKeyAuthID(authID) {
		return nsJoin("apikey", caller)
	}
	s.mu.RLock()
	enabled, ready, p := s.enabled, s.ready, s.policy
	s.mu.RUnlock()
	poolID, bound := "", false
	if enabled && ready && caller != "" {
		poolID, bound = BindingPool(p, caller)
	}
	if !bound {
		poolID = ""
	}
	return oauthNamespace(enabled, ready && len(p.Pools) > 0, poolID, caller)
}

// decideLayeredPick merges both layers by provider priority: the higher
// priority layer wins, an empty layer fails over to the other, and pool
// rejections surface only when the api-key layer cannot serve the request.
func decideLayeredPick(request SchedulerPickRequest, oauthResp, apiKeyResp *SchedulerPickResponse) SchedulerPickResponse {
	switch {
	case oauthResp != nil && oauthResp.Decision == "selected" && apiKeyResp != nil && apiKeyResp.Decision == "selected":
		oauthPriority := priorityOfCandidate(request, oauthResp.AuthID)
		apiKeyPriority := priorityOfCandidate(request, apiKeyResp.AuthID)
		if apiKeyPriority > oauthPriority {
			return *apiKeyResp
		}
		return *oauthResp
	case apiKeyResp != nil:
		// OAuth layer produced nothing or rejected: pool-bound failures fail
		// over to the provider-configured api-key layer.
		return *apiKeyResp
	case oauthResp != nil:
		return *oauthResp
	default:
		return reject("account_pool_unavailable", http.StatusServiceUnavailable, true, "no candidates available for Codex scheduling")
	}
}

func priorityOfCandidate(request SchedulerPickRequest, authID string) int {
	for _, candidate := range request.Candidates {
		if candidate.ID == authID {
			return candidate.Priority
		}
	}
	return 0
}

// AdmitIntercept gates an already-selected request at the after-auth stage.
//
// Pool disablement bypasses both per-account limits and admission accounting;
// limits remain persisted and apply again if the pool is re-enabled. It returns
// nil when the request may proceed; otherwise a termination result.
func (s *Service) AdmitIntercept(requestID string, headers map[string][]string, metadata map[string]any) *AdmitResult {
	if s == nil || requestID == "" {
		return nil
	}
	authID := strings.TrimSpace(metadataString(metadata, metadataSelectedAuthID))
	if authID == "" {
		return nil
	}
	// Recompute the caller's own namespaced session key exactly like Pick does
	// (headers first, then metadata) so streak accounting never borrows
	// another caller's session.
	sessionKey := sessionKeyFrom(headers, metadata, s.admissionNamespace(authID, metadata))
	hash := callerNamespace(metadata)
	if _, err := hex.DecodeString(hash); err != nil || (len(hash) != 8 && len(hash) != 64) {
		hash = ""
	} else {
		hash = strings.ToLower(hash[:8])
	}
	if !s.Enabled() {
		// Keep off-period executions visible: re-enabling scheduling must not
		// mistake still-running requests for sustained spare capacity.
		s.engine.admit(requestID, authID, sessionKey, hash, false)
		return nil
	}
	bindingKey := ""
	if isProviderAPIKeyAuthID(authID) {
		// API fallback execution is activity in the same conversation. Keep
		// its original OAuth binding alive even if the call lasts past TTL.
		bindingKey = sessionKeyFrom(headers, metadata, s.admissionNamespace("", metadata))
	}
	code, status, retryable, admitted := s.engine.admit(requestID, authID, sessionKey, hash, true, bindingKey)
	if admitted {
		return nil
	}
	return admissionRejected(code, status, retryable)
}

// Complete releases an admitted request or cancels one still waiting for admission.
func (s *Service) Complete(requestID string) {
	if s == nil || requestID == "" {
		return
	}
	s.engine.Complete(requestID)
}

// StateSnapshot returns per-auth concurrency diagnostics.
func (s *Service) StateSnapshot(authID string) StateSnapshot {
	return s.engine.Snapshot(authID)
}

// Status returns the current policy status.
func (s *Service) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	status := policyStatus(s.policy, s.ready, s.lastErr)
	status.Enabled = s.enabled
	return status
}

// Policy returns the active policy snapshot.
func (s *Service) Policy() Policy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Clone(s.policy)
}

// Snapshot returns the combined {policy, status} used by management routes.
func (s *Service) Snapshot() map[string]any {
	return map[string]any{"policy": s.Policy(), "status": s.Status()}
}

// HandleManagement dispatches one authenticated account-pool management request.
func (s *Service) HandleManagement(req managementRequest) managementResponse {
	if s == nil {
		return jsonResponse(http.StatusServiceUnavailable, map[string]any{"error": "account pool service is unavailable"})
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	path := normalizeManagementPath(req.Path)
	switch {
	case method == http.MethodGet && (path == SnapshotPath || path == PolicyPath):
		return jsonResponse(http.StatusOK, s.Snapshot())
	case (method == http.MethodPut || method == http.MethodPost) && path == PolicyPath:
		status, err := s.Apply(req.Body)
		if err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]any{"error": err.Error(), "status": status})
		}
		return jsonResponse(http.StatusOK, map[string]any{"status": status})
	case method == http.MethodGet && path == ConcurrencyPath:
		return jsonResponse(http.StatusOK, map[string]any{"items": s.LimitsView()})
	case method == http.MethodPut && path == ConcurrencyPath:
		var body struct {
			Items []AccountLimit `json:"items"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]any{"error": "decode concurrency limits: " + err.Error()})
		}
		if err := s.PutLimits(body.Items); err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		return jsonResponse(http.StatusOK, map[string]any{"items": s.LimitsView()})
	case method == http.MethodGet && path == DiagnosticsPath:
		if req.Query.Get("all") == "1" {
			return jsonResponse(http.StatusOK, map[string]any{"states": s.engine.snapshots(), "enabled": s.Enabled()})
		}
		authID := strings.TrimSpace(req.Query.Get("authId"))
		if authID == "" {
			return jsonResponse(http.StatusBadRequest, map[string]any{"error": "authId is required"})
		}
		return jsonResponse(http.StatusOK, map[string]any{"authId": authID, "state": s.StateSnapshot(authID)})
	default:
		return jsonResponse(http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func (s *Service) configureLimits(limits map[string]AccountLimit) {
	converted := make(map[string]Limit, len(limits))
	for authID, item := range limits {
		window := item.WindowSeconds
		if window <= 0 {
			window = 15
		}
		converted[authID] = Limit{Max: item.Limit, Max15s: item.Limit15s, Window: time.Duration(window) * time.Second}
	}
	s.engine.Configure(converted)
}

func (s *Service) setError(err error) {
	s.mu.Lock()
	s.lastErr = err.Error()
	s.mu.Unlock()
}

func (s *Service) status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	status := policyStatus(s.policy, s.ready, s.lastErr)
	status.Enabled = s.enabled
	return status
}

func policyStatus(p Policy, ready bool, lastErr string) Status {
	return Status{
		Version:         p.Version,
		Hash:            p.Hash,
		Ready:           ready,
		LastError:       lastErr,
		ConfiguredPools: len(p.Pools),
		BoundCallers:    len(p.Bindings),
	}
}

// normalizeManagementPath strips the CPA management/resource base prefixes.
func normalizeManagementPath(path string) string {
	path = strings.TrimSpace(path)
	if strings.HasPrefix(path, "/v0/management") {
		path = strings.TrimPrefix(path, "/v0/management")
	} else if strings.HasPrefix(path, "/v0/resource/plugins/") {
		segments := strings.SplitN(strings.TrimPrefix(path, "/v0/resource/plugins/"), "/", 2)
		if len(segments) == 2 {
			path = "/" + segments[1]
		}
	}
	// Strip any plugin-id prefix (with or without the /plugins segment) so the
	// handler matches the short /account-pool paths.
	path = strings.TrimPrefix(path, "/plugins"+PluginSegment)
	path = strings.TrimPrefix(path, PluginSegment)
	return strings.TrimRight(path, "/")
}

func callerHashOf(request schedulerPickRequest) string {
	return strings.ToLower(strings.TrimSpace(metadataString(request.Options.Metadata, metadataKeyHash)))
}

func requestIsCodex(request schedulerPickRequest) bool {
	provider := strings.ToLower(strings.TrimSpace(request.Provider))
	if provider != "" && provider != "mixed" {
		return provider == ProviderCodex || provider == ProviderBasisPoints
	}
	for _, candidate := range request.Providers {
		candidate = strings.ToLower(strings.TrimSpace(candidate))
		if candidate == ProviderCodex || candidate == ProviderBasisPoints {
			return true
		}
	}
	return false
}

// SchedulerPickUnavailable is returned when the account-pool service is not loaded.
func SchedulerPickUnavailable() SchedulerPickResponse {
	return reject("policy_unavailable", http.StatusServiceUnavailable, true, "account pool service is unavailable")
}

func selected(authID string) SchedulerPickResponse {
	return schedulerPickResponse{Decision: "selected", AuthID: authID, Handled: true}
}
func notHandled() SchedulerPickResponse {
	return SchedulerPickResponse{}
}

func reject(code string, status int, retryable bool, reason string) SchedulerPickResponse {
	return SchedulerPickResponse{Decision: "reject", ErrorCode: code, HTTPStatus: status, Retryable: retryable, Reason: reason, Handled: true}
}

func admissionRejected(code string, status int, retryable bool) *AdmitResult {
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"type":      "account_busy",
		"code":      code,
		"message":   "account credential is temporarily saturated",
		"retryable": retryable,
	}})
	return &AdmitResult{Terminate: true, StatusCode: status, Body: body}
}

func jsonResponse(status int, payload any) managementResponse {
	body, err := json.Marshal(payload)
	if err != nil {
		body = []byte(`{"error":"encode response"}`)
		status = http.StatusInternalServerError
	}
	headers := http.Header{"Content-Type": []string{"application/json"}}
	return managementResponse{StatusCode: status, Headers: headers, Body: body}
}

// PrimaryPoolID snapshots the caller's configured pool without cloning policy.
func (s *Service) PrimaryPoolID(key string) *string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, _ := BindingPool(s.policy, key)
	return &id
}

package intercept

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/cyberpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/extract"
	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/model"
	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/state"
	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/store"
)

const (
	KeyHashMetadataKey          = "quota_key_hash"
	RequestPathMetadataKey      = "request_path"
	ExecutionSessionMetadataKey = "execution_session_id"
)

var (
	geminiPath          = regexp.MustCompile(`^/v1beta/models/[^/:]+:(generateContent|streamGenerateContent)$`)
	safeAuditErrorLabel = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// Request mirrors the public interceptor envelope without importing CPA's root module.
type Request struct {
	AfterAuth             bool           `json:"-"`
	RequestID             string         `json:"RequestID"`
	TraceID               string         `json:"TraceID"`
	SourceFormat          string         `json:"SourceFormat"`
	ToFormat              string         `json:"ToFormat"`
	Model                 string         `json:"Model"`
	RequestedModel        string         `json:"RequestedModel"`
	AuthID                string         `json:"AuthID"`
	UpstreamAccount       string         `json:"UpstreamAccount"`
	AuthIndex             string         `json:"AuthIndex"`
	AuthProvider          string         `json:"AuthProvider"`
	AllowExecutorOverride bool           `json:"AllowExecutorOverride"`
	Stream                bool           `json:"Stream"`
	Headers               http.Header    `json:"Headers"`
	Body                  []byte         `json:"Body"`
	Metadata              map[string]any `json:"Metadata"`
}

// Completion mirrors the public lifecycle completion envelope.
type Completion struct {
	StartedAt         time.Time `json:"StartedAt"`
	Stages            map[string]int64
	RequestID         string `json:"RequestID"`
	TraceID           string `json:"TraceID"`
	SourceFormat      string `json:"SourceFormat"`
	Model             string `json:"Model"`
	RequestedModel    string `json:"RequestedModel"`
	Stream            bool   `json:"Stream"`
	Outcome           string `json:"Outcome"`
	StatusCode        int    `json:"StatusCode"`
	Error             string `json:"Error"`
	ErrorCode         string `json:"ErrorCode"`
	ErrorType         string `json:"ErrorType"`
	RetryAt           string
	RetryAfterSeconds int64
	ErrorSummary      string         `json:"ErrorSummary"` // Sanitized by CPA before it is sent to the plugin.
	Metadata          map[string]any `json:"Metadata"`
}

// Response mirrors the public interceptor response and keeps pass-through bytes unchanged.
type Response struct {
	Headers          http.Header `json:"Headers"`
	Body             []byte      `json:"Body"`
	ExecutorProvider string      `json:"ExecutorProvider,omitempty"`
	ClearHeaders     []string    `json:"ClearHeaders,omitempty"`
	Terminate        bool        `json:"Terminate,omitempty"`
	StatusCode       int         `json:"StatusCode,omitempty"`
	ResponseHeaders  http.Header `json:"ResponseHeaders,omitempty"`
	ResponseBody     []byte      `json:"ResponseBody,omitempty"`
}

// Handler applies phase-1 scope, policy enforcement, extraction, and lifecycle correlation.
type Handler struct {
	Limits  *KeyLimiter
	state   *state.Manager
	cfg     config.Config
	skipMu  sync.Mutex
	skipped map[string]struct{}
}

// New creates a request handler using T1's validated defaults.
func New(manager *state.Manager, cfg config.Config) *Handler {
	return &Handler{Limits: &KeyLimiter{}, state: manager, cfg: cfg, skipped: make(map[string]struct{})}
}

// Intercept performs the same policy check at both before-auth and after-auth stages.
func (h *Handler) Intercept(ctx context.Context, req Request) (Response, error) {
	response := Response{Headers: req.Headers, Body: req.Body}
	path, auditPath := phaseOnePath(req.SourceFormat, req.Metadata)
	if req.RequestID == "" {
		return response, nil
	}
	keyHash, errHash := metadataHash(req.Metadata)
	if errHash != nil {
		return response, nil
	}
	text, errExtract := extract.ForAudit(req.SourceFormat, path, req.Body)
	if errExtract != nil {
		// Keep a metadata-only row for a valid identity, but never store malformed bytes.
		text.Text = ""
		text.TextAvailable = false
		if text.TextUnavailableReason == "" {
			text.TextUnavailableReason = "malformed_json"
		}
	}
	poolID := h.state.AccountPool().PrimaryPoolID(keyHash)
	modelName := firstModel(req.Model, req.RequestedModel)
	var denied bool
	var limit model.Limit
	errStore := h.state.WithStore(ctx, func(active *store.Store) error {
		settings, errSettings := active.GetSettings(ctx, store.SettingsFromConfig(h.cfg))
		if errSettings != nil {
			return fmt.Errorf("load audit settings: %w", errSettings)
		}
		policy, errPolicy := active.GetPolicyWithDefault(ctx, keyHash, settings.DefaultAuditEnabled)
		if errPolicy != nil {
			return fmt.Errorf("load policy: %w", errPolicy)
		}
		limit = settings.Limit
		if policy.Limit.Mode != "" {
			limit = policy.Limit
		}
		if !auditPath {
			return nil
		}
		denied = deniedModel(policy, req.RequestedModel) || deniedModel(policy, req.Model)
		if !settings.AuditEnabled {
			h.markAuditSkipped(req.RequestID)
			return nil
		}
		if !policy.AuditEnabled {
			return nil
		}
		record := store.AuditRecord{
			PrimaryPoolID:         poolID,
			KeyHash:               keyHash,
			Model:                 modelName,
			SourceFormat:          req.SourceFormat,
			RequestID:             req.RequestID,
			Outcome:               "pending",
			Text:                  text.Text,
			TextAvailable:         text.TextAvailable,
			TextFromHistory:       text.FromHistory,
			TextUnavailableReason: text.TextUnavailableReason,
		}
		if req.UpstreamAccount != "" {
			record.UpstreamAccounts = []string{req.UpstreamAccount}
		}
		if denied {
			record.Outcome = string("rejected")
			record.StatusCode = http.StatusForbidden
		}
		if errDraft := active.UpsertAuditDraft(ctx, record); errDraft != nil {
			return fmt.Errorf("persist audit draft: %w", errDraft)
		}
		return nil
	})
	if errStore != nil {
		return Response{}, errStore
	}
	if denied {
		return rejectedResponse(), nil
	}
	if !req.AfterAuth {
		scope, _ := metadataString(req.Metadata, "caller_scope")
		if scope == "" {
			scope = keyHash
		}
		if code := h.Limits.acquire(ctx, scope, req.RequestID, limit); code != "" {
			return limitRejection(code), nil
		}
	}
	return response, nil
}

// Complete finalizes an existing draft and records terminal outcomes without request bodies.
func (h *Handler) Complete(ctx context.Context, completion Completion) error {
	limit := h.Limits.finish(completion.RequestID, completion.Outcome == "succeeded" && completion.StatusCode == http.StatusOK)
	_, ok := phaseOnePath(completion.SourceFormat, completion.Metadata)
	if !ok || completion.RequestID == "" {
		return nil
	}
	keyHash, errHash := metadataHash(completion.Metadata)
	if errHash != nil {
		return nil
	}
	if !validOutcome(completion.Outcome) {
		return fmt.Errorf("unsupported request completion outcome %q", completion.Outcome)
	}
	if h.consumeAuditSkipped(completion.RequestID) {
		return nil
	}
	securitySignal := ""
	securityMessage := ""
	if completion.Outcome != "succeeded" && completion.Outcome != "rejected" {
		var detected bool
		securityMessage, detected = cyberpolicy.Extract(completion.Error)
		if detected {
			securitySignal = cyberpolicy.UpstreamCyberPolicyCode
		}
	}
	poolID := h.state.AccountPool().PrimaryPoolID(keyHash)
	errorCode, errorType, errorSummary := safeCompletionErrorDetails(completion)
	if limit != nil && strings.HasPrefix(limit.Decision, "client_key_") {
		errorCode = limit.Decision
		errorType = "rate_limit_error"
		errorSummary = "当前 API Key 请求过于频繁，请在 5 秒后重试。"
		completion.RetryAfterSeconds = 5
		completion.RetryAt = time.Now().Add(5 * time.Second).UTC().Format(time.RFC3339Nano)
	}
	return h.state.WithStore(ctx, func(active *store.Store) error {
		settings, errSettings := active.GetSettings(ctx, store.SettingsFromConfig(h.cfg))
		if errSettings != nil {
			return fmt.Errorf("load audit settings for completion: %w", errSettings)
		}
		if !settings.AuditEnabled {
			return nil
		}
		policy, errPolicy := active.GetPolicyWithDefault(ctx, keyHash, settings.DefaultAuditEnabled)
		if errPolicy != nil {
			return fmt.Errorf("load policy for completion: %w", errPolicy)
		}
		return active.FinalizeAudit(ctx, store.AuditRecord{
			PrimaryPoolID: poolID,
			CreatedAt:     completion.StartedAt,
			Stages:        completion.Stages, Limit: limit,
			KeyHash:      keyHash,
			Model:        firstModel(completion.Model, completion.RequestedModel),
			SourceFormat: completion.SourceFormat,
			RequestID:    completion.RequestID,
			Outcome:      completion.Outcome,
			StatusCode:   completion.StatusCode,
			ErrorCode:    errorCode,
			ErrorType:    errorType,
			ErrorSummary: errorSummary, RetryAt: completion.RetryAt, RetryAfterSeconds: completion.RetryAfterSeconds,
			SecuritySignal:  securitySignal,
			SecurityMessage: securityMessage,
		}, policy.AuditEnabled)
	})
}

func safeCompletionErrorDetails(completion Completion) (string, string, string) {
	return safeDiagnosticLabel(completion.ErrorCode), safeDiagnosticLabel(completion.ErrorType), strings.TrimSpace(completion.ErrorSummary)
}

func safeDiagnosticLabel(value string) string {
	value = strings.TrimSpace(value)
	if len(value) == 0 || len(value) > 128 || !safeAuditErrorLabel.MatchString(value) {
		return ""
	}
	lower := strings.ToLower(value)
	if strings.HasPrefix(lower, "sk-") || strings.HasPrefix(lower, "ghp_") {
		return ""
	}
	return value
}

func (h *Handler) markAuditSkipped(requestID string) {
	if requestID == "" {
		return
	}
	h.skipMu.Lock()
	defer h.skipMu.Unlock()
	h.skipped[requestID] = struct{}{}
}

func (h *Handler) consumeAuditSkipped(requestID string) bool {
	h.skipMu.Lock()
	defer h.skipMu.Unlock()
	if _, ok := h.skipped[requestID]; !ok {
		return false
	}
	delete(h.skipped, requestID)
	return true
}

func phaseOnePath(sourceFormat string, metadata map[string]any) (string, bool) {
	path, ok := metadataString(metadata, RequestPathMetadataKey)
	if !ok || path == "" {
		return "", false
	}
	switch path {
	case "/v1/chat/completions", "/v1/completions":
		return path, sourceFormat == "openai"
	case "/v1/responses", "/backend-api/codex/responses":
		return path, sourceFormat == "openai-response" || sourceFormat == "codex"
	case "/v1/messages":
		return path, sourceFormat == "claude"
	default:
		return path, sourceFormat == "gemini" && geminiPath.MatchString(path)
	}
}

func metadataHash(metadata map[string]any) (string, error) {
	value, ok := metadataString(metadata, KeyHashMetadataKey)
	if !ok {
		return "", fmt.Errorf("missing canonical API-key hash")
	}
	return model.NormalizeKeyHash(value)
}

func metadataString(metadata map[string]any, key string) (string, bool) {
	value, ok := metadata[key]
	if !ok {
		return "", false
	}
	text, ok := value.(string)
	return strings.TrimSpace(text), ok
}

func metadataValuePresent(metadata map[string]any, key string) bool {
	_, ok := metadata[key]
	return ok
}

func deniedModel(policy model.Policy, modelID string) bool {
	if strings.TrimSpace(modelID) == "" {
		return false
	}
	allowed, errAllow := policy.Allows(modelID)
	return errAllow == nil && !allowed
}

func firstModel(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func validOutcome(outcome string) bool {
	switch outcome {
	case "succeeded", "failed", "rejected", "canceled":
		return true
	default:
		return false
	}
}

func rejectedResponse() Response {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{
		"type":    "model_not_allowed",
		"code":    "model_not_allowed",
		"message": "model is not allowed for this API key",
	}})
	return Response{
		Terminate:       true,
		StatusCode:      http.StatusForbidden,
		ResponseHeaders: http.Header{"Content-Type": []string{"application/json"}},
		ResponseBody:    body,
	}
}

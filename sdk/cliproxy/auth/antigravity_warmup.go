package auth

import (
	"context"
	"github.com/MoeForge/moego/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	// AntigravityWarmupDefaultModel is the default model used to start an idle
	// Antigravity account's 7-day quota window after a weekly reset.
	AntigravityWarmupDefaultModel = "gemini-4-neon"
	// AntigravityWarmupDefaultMessage is the synthetic chat message sent during
	// weekly-reset warmup.
	AntigravityWarmupDefaultMessage = "Hi Neon!"
)

// ExecuteAntigravityWarmup sends a single lightweight Antigravity ACP chat
// message directly on authID so Google starts its next 7-day quota countdown.
// It intentionally bypasses single-account isolation (without disturbing the
// active account's lastUsed timestamp) while still respecting TOS halts and
// refreshing expired OAuth tokens. Returns the active access token on success.
func (m *Manager) ExecuteAntigravityWarmup(ctx context.Context, authID, routeModel, message string) (string, error) {
	if m == nil || strings.TrimSpace(authID) == "" {
		return "", errors.New("antigravity warmup: missing auth manager or credential id")
	}
	if m.antigravitySingleAccountEnabled() {
		g := &m.antigravityGuard
		g.mu.Lock()
		halted := g.halted != ""
		var errHalt error
		if halted {
			errHalt = g.haltedErrorLocked()
		}
		g.mu.Unlock()
		if halted {
			return "", errHalt
		}
	}

	auth, ok := m.GetByID(authID)
	if !ok || auth == nil || isAuthDisabled(auth) {
		return "", fmt.Errorf("antigravity warmup: credential %s not available", authID)
	}
	if canonicalSchedulingProvider(executorKeyFromAuth(auth)) != "antigravity" {
		return "", fmt.Errorf("antigravity warmup: credential %s is not an antigravity credential", authID)
	}
	now := time.Now()
	if endsAt, okEnd := SubscriptionEndsAt(auth); okEnd && !now.Before(endsAt) {
		return "", fmt.Errorf("antigravity warmup: credential %s subscription ended at %s", authID, endsAt.UTC().Format(time.RFC3339))
	}
	if hasQuotaCooldown(auth, now) {
		return "", fmt.Errorf("antigravity warmup: credential %s is currently in quota cooldown", authID)
	}

	m.mu.RLock()
	baseExec := m.executors["antigravity"]
	m.mu.RUnlock()
	if baseExec == nil {
		return "", errors.New("antigravity warmup: antigravity executor is not registered")
	}

	model := strings.TrimSpace(routeModel)
	if model == "" {
		model = AntigravityWarmupDefaultModel
	}
	text := strings.TrimSpace(message)
	if text == "" {
		text = AntigravityWarmupDefaultMessage
	}

	execCtx := m.newUpstreamAttemptContext(ctx)
	preparedAuth, errPrepare := m.prepareRequestAuth(execCtx, baseExec, auth)
	if errPrepare != nil {
		m.haltAntigravitySingleAccountOnRefreshError("antigravity", auth.ID, errPrepare)
		return "", errPrepare
	}
	if preparedAuth != nil {
		auth = preparedAuth
	}
	executor := executorForAuth(baseExec, auth)

	upstreamModel := strings.TrimSpace(m.selectionModelForAuth(auth, model))
	if upstreamModel == "" {
		upstreamModel = model
	}

	payload, errPayload := json.Marshal(map[string]any{
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]any{{"text": text}},
			},
		},
	})
	if errPayload != nil {
		return "", errPayload
	}

	headers := http.Header{}
	headers.Set("X-ACP-Conversation-ID", uuid.NewString())
	headers.Set("X-ACP-Step", "0")

	req := cliproxyexecutor.Request{
		Model:   upstreamModel,
		Payload: payload,
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: payload,
		Headers:         headers,
		Metadata: map[string]any{
			cliproxyexecutor.RequestedModelMetadataKey: model,
		},
	}

	var activeAuth atomic.Pointer[Auth]
	activeAuth.Store(auth)
	runOnce := func(attemptAuth *Auth) error {
		callCtx := withUpstreamAttemptProvider(m.newUpstreamAttemptContext(ctx), "antigravity")
		callCtx = m.withExecutionAuthRefresh(callCtx, executionAuthRefreshOptions{
			onAuthUpdated: func(updated *Auth) {
				if updated != nil {
					activeAuth.Store(updated.Clone())
				}
			},
		})
		_, errExec := executor.Execute(callCtx, attemptAuth, req, opts)
		if cur := activeAuth.Load(); cur != nil {
			auth = cur
		}
		return errExec
	}

	errExec := runOnce(auth)
	if errExec != nil && ctx.Err() == nil {
		refreshCtx := m.newUpstreamAttemptContext(ctx)
		if refreshed, okRefresh, errRefresh := m.refreshAfterUnauthorizedForRequest(refreshCtx, auth, errExec, false, opts.Headers); errRefresh == nil && okRefresh && refreshed != nil {
			auth = refreshed
			activeAuth.Store(auth)
			errExec = runOnce(auth)
		}
	}
	if errExec != nil {
		m.observeAntigravitySingleAccountResult(Result{
			AuthID:   auth.ID,
			Provider: "antigravity",
			Model:    upstreamModel,
			Success:  false,
			Error:    resultErrorFromError(errExec),
		})
		return "", errExec
	}

	if latest, found := m.GetByID(auth.ID); found && latest != nil {
		auth = latest
	}
	token := ""
	if auth.Metadata != nil {
		if raw, ok := auth.Metadata["access_token"].(string); ok {
			token = strings.TrimSpace(raw)
		}
	}
	return token, nil
}

package handlers

import (
	"context"
	"net/http"
	"sync"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue7658BootstrapTOSExecutor struct {
	mu           sync.Mutex
	normalCalls  []string
	creditsCalls []string
}

func (e *issue7658BootstrapTOSExecutor) Identifier() string { return "antigravity" }

func (e *issue7658BootstrapTOSExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, &coreauth.Error{Code: "not_implemented", Message: "Execute not implemented"}
}

func (e *issue7658BootstrapTOSExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	creditsRequested := coreauth.AntigravityCreditsRequested(ctx)
	e.mu.Lock()
	if creditsRequested {
		e.creditsCalls = append(e.creditsCalls, auth.ID)
	} else {
		e.normalCalls = append(e.normalCalls, auth.ID)
	}
	e.mu.Unlock()

	chunks := make(chan coreexecutor.StreamChunk, 1)
	if !creditsRequested {
		chunks <- coreexecutor.StreamChunk{Err: &coreauth.Error{HTTPStatus: http.StatusServiceUnavailable, Message: "MODEL_CAPACITY_EXHAUSTED"}}
		close(chunks)
		return &coreexecutor.StreamResult{
			Headers: http.Header{"Content-Type": {"text/event-stream"}},
			Chunks:  chunks,
		}, nil
	}
	chunks <- coreexecutor.StreamChunk{Err: &coreauth.Error{
		HTTPStatus: http.StatusForbidden,
		Code:       "tos_violation",
		Message:    "TOS_VIOLATION",
	}}
	close(chunks)
	return &coreexecutor.StreamResult{
		Headers: http.Header{"Content-Type": {"text/event-stream"}},
		Chunks:  chunks,
	}, nil
}

func (e *issue7658BootstrapTOSExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue7658BootstrapTOSExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, &coreauth.Error{Code: "not_implemented", Message: "CountTokens not implemented"}
}

func (e *issue7658BootstrapTOSExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "HttpRequest not implemented"}
}

func (e *issue7658BootstrapTOSExecutor) snapshot() ([]string, []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	normal := append([]string(nil), e.normalCalls...)
	credits := append([]string(nil), e.creditsCalls...)
	return normal, credits
}

type issue7658IncompleteSSEValidationExecutor struct {
	mu           sync.Mutex
	normalCalls  []string
	creditsCalls []string
	secondAuthID string
	secondData   []byte
	errStatus    int
	errBody      string
}

func (e *issue7658IncompleteSSEValidationExecutor) Identifier() string { return "antigravity" }

func (e *issue7658IncompleteSSEValidationExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, &coreauth.Error{Code: "not_implemented", Message: "Execute not implemented"}
}

func (e *issue7658IncompleteSSEValidationExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	creditsRequested := coreauth.AntigravityCreditsRequested(ctx)
	e.mu.Lock()
	if creditsRequested {
		e.creditsCalls = append(e.creditsCalls, auth.ID)
	} else {
		e.normalCalls = append(e.normalCalls, auth.ID)
	}
	e.mu.Unlock()

	if e.secondAuthID != "" && auth.ID == e.secondAuthID {
		chunks := make(chan coreexecutor.StreamChunk, 1)
		chunks <- coreexecutor.StreamChunk{Payload: e.secondData}
		close(chunks)
		return &coreexecutor.StreamResult{
			Headers: http.Header{"Content-Type": {"text/event-stream"}},
			Chunks:  chunks,
		}, nil
	}
	if !creditsRequested {
		return nil, &coreauth.Error{HTTPStatus: http.StatusServiceUnavailable, Message: "MODEL_CAPACITY_EXHAUSTED"}
	}
	errStatus := e.errStatus
	if errStatus == 0 {
		errStatus = http.StatusForbidden
	}
	errMsg := e.errBody
	if errMsg == "" {
		errMsg = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`
	}
	chunks := make(chan coreexecutor.StreamChunk, 2)
	chunks <- coreexecutor.StreamChunk{Payload: []byte(`data: {"type":"response.created"`)}
	chunks <- coreexecutor.StreamChunk{Err: &coreauth.Error{
		HTTPStatus: errStatus,
		Message:    errMsg,
	}}
	close(chunks)
	return &coreexecutor.StreamResult{
		Headers: http.Header{"Content-Type": {"text/event-stream"}},
		Chunks:  chunks,
	}, nil
}

func (e *issue7658IncompleteSSEValidationExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue7658IncompleteSSEValidationExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, &coreauth.Error{Code: "not_implemented", Message: "CountTokens not implemented"}
}

func (e *issue7658IncompleteSSEValidationExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "HttpRequest not implemented"}
}

func (e *issue7658IncompleteSSEValidationExecutor) snapshot() ([]string, []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	normal := append([]string(nil), e.normalCalls...)
	credits := append([]string(nil), e.creditsCalls...)
	return normal, credits
}

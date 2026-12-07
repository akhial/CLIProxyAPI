package handlers

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue7740HandlerStreamExecutor struct {
	id       string
	calls    atomic.Int32
	streamFn func(ctx context.Context, auth *coreauth.Auth) (*coreexecutor.StreamResult, error)
}

func (e *issue7740HandlerStreamExecutor) Identifier() string { return e.id }

func (e *issue7740HandlerStreamExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *issue7740HandlerStreamExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.calls.Add(1)
	coreexecutor.MarkUpstreamAttempt(ctx)
	return e.streamFn(ctx, auth)
}

func (e *issue7740HandlerStreamExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue7740HandlerStreamExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *issue7740HandlerStreamExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

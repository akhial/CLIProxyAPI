package executor

import (
	"errors"
	"net/http"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func assertZeroOutputTransientTransportError(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected non-nil 502 error", label)
	}
	var sc interface{ StatusCode() int }
	if !errors.As(err, &sc) || sc.StatusCode() != http.StatusBadGateway {
		t.Fatalf("%s: StatusCode() = %v (err=%T %v), want 502", label, sc, err, err)
	}
	var ec interface{ ErrorCode() string }
	if !errors.As(err, &ec) || ec.ErrorCode() != cliproxyauth.ErrorCodeTransientTransport {
		t.Fatalf("%s: ErrorCode() = %q (err=%T %v), want %q", label, func() string {
			if ec == nil {
				return ""
			}
			return ec.ErrorCode()
		}(), err, err, cliproxyauth.ErrorCodeTransientTransport)
	}
}

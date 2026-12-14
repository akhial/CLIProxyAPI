package executor

import (
	"net/http"
	"testing"
)

func TestNewAntigravityStatusErrWithHeaders_NotFoundIsRequestScoped(t *testing.T) {
	body := []byte(`{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`)
	err := newAntigravityStatusErrWithHeaders(http.StatusNotFound, http.Header{}, body)
	if err.StatusCode() != http.StatusNotFound {
		t.Fatalf("StatusCode() = %d, want %d", err.StatusCode(), http.StatusNotFound)
	}
	if !err.IsRequestScoped() {
		t.Fatal("IsRequestScoped() = false, want true for Antigravity 404")
	}
	if err.IsCredentialScoped() {
		t.Fatal("IsCredentialScoped() = true, want false for Antigravity 404")
	}
}

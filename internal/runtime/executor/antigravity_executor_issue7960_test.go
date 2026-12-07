package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravitySignatureCacheScopeUsesCredentialIdentity(t *testing.T) {
	sharedProject := func(refreshToken string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{Metadata: map[string]any{
			"project_id":    "shared-project",
			"refresh_token": refreshToken,
		}}
	}
	accountA := sharedProject("refresh-a")
	accountB := sharedProject("refresh-b")
	if antigravitySignatureCacheScope(accountA) == antigravitySignatureCacheScope(accountB) {
		t.Fatal("credentials in the same project shared a signature cache scope")
	}

	sameID := func(token string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{ID: "same-record", Metadata: map[string]any{
			"project_id":    "shared-project",
			"refresh_token": token,
		}}
	}
	if antigravitySignatureCacheScope(sameID("refresh-a")) == antigravitySignatureCacheScope(sameID("refresh-b")) {
		t.Fatal("replacement credential reused the prior signature cache scope")
	}
	replaced := sameID("refresh-b")
	replaced.Metadata[antigravitySignatureGrantScopeMetadataKey] = antigravityCredentialScope("grant:", "refresh-a\x00")
	replaced.Metadata[antigravitySignatureGrantBindingMetadataKey] = antigravityCredentialScope("grant:", "refresh-a\x00")
	priorScope := antigravitySignatureCacheScope(sameID("refresh-a"))
	if antigravitySignatureCacheScope(replaced) == priorScope {
		t.Fatal("replacement credential inherited a stale persisted signature scope")
	}
	oldBinding := replaced.AntigravitySignatureGrant("").Binding
	delete(replaced.Metadata, antigravitySignatureGrantScopeMetadataKey)
	replaced.Metadata[antigravitySignatureGrantBindingMetadataKey] = oldBinding
	if antigravitySignatureCacheScope(replaced) == priorScope {
		t.Fatal("replacement credential rebound stale signature scope after refresh")
	}
	refreshed := sameID("refresh-old")
	refreshed.Metadata["email"] = "person@example.com"
	beforeRefresh := antigravitySignatureCacheScope(refreshed)
	refreshed.Metadata[antigravitySignatureGrantScopeMetadataKey] = refreshed.AntigravitySignatureGrant("").Identity
	refreshed.Metadata[antigravitySignatureGrantBindingMetadataKey] = refreshed.AntigravitySignatureGrant("").Binding
	refreshed.Metadata["access_token"] = "access-new"
	refreshed.Metadata[antigravitySignatureGrantBindingMetadataKey] = refreshed.AntigravitySignatureGrant("").Binding
	if afterAccessRefresh := antigravitySignatureCacheScope(refreshed); afterAccessRefresh != beforeRefresh {
		t.Fatalf("access refresh changed scope: before=%q after=%q", beforeRefresh, afterAccessRefresh)
	}
	refreshed.Metadata["refresh_token"] = "refresh-new"
	refreshed.Metadata[antigravitySignatureGrantBindingMetadataKey] = refreshed.AntigravitySignatureGrant("").Binding
	if afterRefreshGrant := antigravitySignatureCacheScope(refreshed); afterRefreshGrant != beforeRefresh {
		t.Fatalf("adopted grant rotation changed scope: before=%q after=%q", beforeRefresh, afterRefreshGrant)
	}
	if scope := antigravitySignatureCacheScope(&cliproxyauth.Auth{Metadata: map[string]any{"project_id": "shared-project"}}); scope != "" {
		t.Fatalf("anonymous credential scope = %q, want empty", scope)
	}
}

func containsSignature(payload []byte, signature string) bool {
	found := false
	var visit func(ojson.Result) bool
	visit = func(value ojson.Result) bool {
		if value.IsArray() || value.IsObject() {
			value.ForEach(func(_, child ojson.Result) bool { return visit(child) })
			return !found
		}
		if value.Type == ojson.String && value.String() == signature {
			found = true
			return false
		}
		return !found
	}
	visit(ojson.ParseBytes(payload))
	return found
}

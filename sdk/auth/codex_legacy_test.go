package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type codexLegacyListStore struct {
	records []*coreauth.Auth
}

func (s *codexLegacyListStore) List(context.Context) ([]*coreauth.Auth, error) {
	return s.records, nil
}

func (s *codexLegacyListStore) Save(context.Context, *coreauth.Auth) (string, error) {
	return "", nil
}

func (s *codexLegacyListStore) Delete(context.Context, string) error {
	return nil
}

func TestFindMatchingLegacyCodexCredentials(t *testing.T) {
	email := "alice@example.com"
	accountID := "00000000-1111-2222-3333-444444444444"
	hash := codex.AccountIDHash(accountID)
	otherAccountID := "11111111-2222-3333-4444-555555555555"
	otherHash := codex.AccountIDHash(otherAccountID)

	targetName := codex.CredentialFileName(email, "promax", hash, true)
	target := &coreauth.Auth{
		ID:       targetName,
		FileName: targetName,
		Provider: "codex",
		Metadata: map[string]any{
			"email":      email,
			"account_id": accountID,
			"plan_type":  "promax",
		},
	}

	tOlder := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	tNewer := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

	proName := codex.CredentialFileName(email, "pro", hash, true)
	legacyUnhashedName := codex.CredentialFileName(email, "plus", "", true)
	otherWorkspaceName := codex.CredentialFileName(email, "team", otherHash, true)
	customName := "my-custom-codex.json"

	store := &codexLegacyListStore{
		records: []*coreauth.Auth{
			// Destination file itself must never be matched.
			{ID: targetName, FileName: targetName, Provider: "codex", Metadata: map[string]any{"email": email, "account_id": accountID, "plan_type": "promax"}},
			// Legacy unhashed file for the same account.
			{ID: legacyUnhashedName, FileName: legacyUnhashedName, Provider: "codex", UpdatedAt: tOlder, Metadata: map[string]any{"email": email, "account_id": accountID, "plan_type": "plus"}},
			// Superseded hashed file for the same account (newer).
			{ID: proName, FileName: proName, Provider: "codex", UpdatedAt: tNewer, Metadata: map[string]any{"email": email, "account_id": accountID, "plan_type": "pro"}},
			// Different workspace sharing the same email: must NOT match.
			{ID: otherWorkspaceName, FileName: otherWorkspaceName, Provider: "codex", Metadata: map[string]any{"email": email, "account_id": otherAccountID, "plan_type": "team"}},
			// Missing account_id: cannot prove same workspace, must NOT match.
			{ID: codex.CredentialFileName(email, "", "", true), FileName: codex.CredentialFileName(email, "", "", true), Provider: "codex", Metadata: map[string]any{"email": email}},
			// Custom operator filename: must NOT match.
			{ID: customName, FileName: customName, Provider: "codex", Metadata: map[string]any{"email": email, "account_id": accountID}},
			// Non-codex provider: must NOT match.
			{ID: "claude-" + email + ".json", FileName: "claude-" + email + ".json", Provider: "claude", Metadata: map[string]any{"email": email, "account_id": accountID}},
		},
	}

	got, errFind := FindMatchingLegacyCodexCredentials(context.Background(), store, target)
	if errFind != nil {
		t.Fatalf("FindMatchingLegacyCodexCredentials error: %v", errFind)
	}
	if len(got) != 2 {
		t.Fatalf("matched %d credentials, want 2: %+v", len(got), got)
	}
	if got[0].FileName != proName || got[1].FileName != legacyUnhashedName {
		t.Fatalf("matches order = [%s, %s], want [%s, %s]", got[0].FileName, got[1].FileName, proName, legacyUnhashedName)
	}
}

type staticCodexAuthenticator struct {
	record *coreauth.Auth
}

func (a staticCodexAuthenticator) Provider() string { return "codex" }

func (a staticCodexAuthenticator) RefreshLead() *time.Duration { return nil }

func (a staticCodexAuthenticator) Login(context.Context, *config.Config, *LoginOptions) (*coreauth.Auth, error) {
	return a.record, nil
}

func TestManagerLogin_MigratesSupersededCodexPlanCredential(t *testing.T) {
	authDir := t.TempDir()
	email := "user@example.com"
	accountID := "acct-codex-upgrade"
	hash := codex.AccountIDHash(accountID)

	oldFileName := codex.CredentialFileName(email, "pro", hash, true)
	newFileName := codex.CredentialFileName(email, "promax", hash, true)
	oldPath := filepath.Join(authDir, oldFileName)
	newPath := filepath.Join(authDir, newFileName)

	existing := map[string]any{
		"type":          "codex",
		"email":         email,
		"account_id":    accountID,
		"plan_type":     "pro",
		"access_token":  "old-access",
		"refresh_token": "old-refresh",
		"note":          "primary codex",
		"proxy_url":     "http://127.0.0.1:8080",
		"weight":        float64(3),
	}
	raw, errMarshal := json.Marshal(existing)
	if errMarshal != nil {
		t.Fatalf("marshal existing: %v", errMarshal)
	}
	if errWrite := os.WriteFile(oldPath, raw, 0o600); errWrite != nil {
		t.Fatalf("write old credential: %v", errWrite)
	}

	tokenStorage := &codex.CodexTokenStorage{
		Type:         "codex",
		Email:        email,
		AccountID:    accountID,
		PlanType:     "promax",
		AccessToken:  "new-access",
		RefreshToken: "new-refresh",
		Expire:       "2027-01-19T07:00:49Z",
	}
	newRecord := &coreauth.Auth{
		ID:       newFileName,
		FileName: newFileName,
		Provider: "codex",
		Storage:  tokenStorage,
		Metadata: map[string]any{
			"email":      email,
			"account_id": accountID,
			"plan_type":  "promax",
		},
	}

	store := NewFileTokenStore()
	store.SetBaseDir(authDir)
	mgr := NewManager(store, staticCodexAuthenticator{record: newRecord})

	_, savedPath, errLogin := mgr.Login(context.Background(), "codex", &config.Config{AuthDir: authDir}, &LoginOptions{})
	if errLogin != nil {
		t.Fatalf("Manager.Login error: %v", errLogin)
	}
	if savedPath != newPath {
		t.Fatalf("savedPath = %q, want %q", savedPath, newPath)
	}
	if _, errStat := os.Stat(oldPath); !os.IsNotExist(errStat) {
		t.Fatalf("superseded credential %s still exists (stat err=%v)", oldPath, errStat)
	}

	savedRaw, errRead := os.ReadFile(newPath)
	if errRead != nil {
		t.Fatalf("read new credential: %v", errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(savedRaw, &saved); errUnmarshal != nil {
		t.Fatalf("unmarshal new credential: %v", errUnmarshal)
	}
	for key, want := range map[string]any{
		"access_token":  "new-access",
		"refresh_token": "new-refresh",
		"plan_type":     "promax",
		"note":          "primary codex",
		"proxy_url":     "http://127.0.0.1:8080",
		"weight":        float64(3),
	} {
		if got := saved[key]; got != want {
			t.Errorf("%s = %#v, want %#v", key, got, want)
		}
	}
}

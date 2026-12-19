package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// FindMatchingLegacyCodexCredentials locates prior generated Codex credential
// files for the same (account_id, email) identity as target, such as a file
// written under an earlier plan suffix (e.g. -pro.json when upgrading to
// -promax.json) or an unhashed legacy filename.
//
// Results are ordered newest-first so callers merging metadata prefer the most
// recently active credential. The destination file itself is never returned,
// and candidates with a missing or differing account_id are skipped so distinct
// ChatGPT workspaces sharing an email are never merged or removed.
func FindMatchingLegacyCodexCredentials(ctx context.Context, store coreauth.Store, target *coreauth.Auth) ([]*coreauth.Auth, error) {
	if store == nil || target == nil || !strings.EqualFold(strings.TrimSpace(target.Provider), "codex") {
		return nil, nil
	}

	targetEmail := codexAuthEmail(target)
	targetAccountID := codexAuthAccountID(target)
	if targetEmail == "" || targetAccountID == "" {
		return nil, nil
	}

	targetFileName := strings.TrimSpace(target.FileName)
	if targetFileName == "" {
		targetFileName = strings.TrimSpace(target.ID)
	}
	targetBaseName := filepath.Base(targetFileName)
	if targetBaseName != targetFileName || !codex.IsRecognizedCredentialFileName(targetBaseName, targetEmail, targetAccountID) {
		return nil, nil
	}

	records, errList := store.List(ctx)
	if errList != nil {
		if errors.Is(errList, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list Codex credentials for legacy migration: %w", errList)
	}

	var matches []*coreauth.Auth
	for _, candidate := range records {
		if candidate == nil || !strings.EqualFold(strings.TrimSpace(candidate.Provider), "codex") {
			continue
		}
		candidateFileName := strings.TrimSpace(candidate.FileName)
		if candidateFileName == "" {
			candidateFileName = strings.TrimSpace(candidate.ID)
		}
		candidateBaseName := filepath.Base(candidateFileName)
		if candidateBaseName != candidateFileName {
			continue
		}
		if strings.EqualFold(candidateBaseName, targetBaseName) {
			continue
		}

		candidateEmail := codexAuthEmail(candidate)
		candidateAccountID := codexAuthAccountID(candidate)
		if candidateEmail == "" || candidateAccountID == "" {
			continue
		}
		if !strings.EqualFold(candidateEmail, targetEmail) || !strings.EqualFold(candidateAccountID, targetAccountID) {
			continue
		}
		if !codex.IsRecognizedCredentialFileName(candidateBaseName, candidateEmail, candidateAccountID) {
			continue
		}
		matches = append(matches, candidate)
	}

	sort.SliceStable(matches, func(i, j int) bool {
		if !matches[i].UpdatedAt.Equal(matches[j].UpdatedAt) {
			return matches[i].UpdatedAt.After(matches[j].UpdatedAt)
		}
		if !matches[i].LastRefreshedAt.Equal(matches[j].LastRefreshedAt) {
			return matches[i].LastRefreshedAt.After(matches[j].LastRefreshedAt)
		}
		return matches[i].FileName < matches[j].FileName
	})
	return matches, nil
}

func codexAuthEmail(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if email := metadataStringValue(auth.Metadata, "email"); email != "" {
		return email
	}
	if ts, ok := auth.Storage.(*codex.CodexTokenStorage); ok && ts != nil {
		if email := strings.TrimSpace(ts.Email); email != "" {
			return email
		}
	}
	if claims := parseCodexIDToken(auth); claims != nil {
		if email := strings.TrimSpace(claims.GetUserEmail()); email != "" {
			return email
		}
	}
	return ""
}

func codexAuthAccountID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	for _, key := range []string{"account_id", "chatgpt_account_id"} {
		if accountID := metadataStringValue(auth.Metadata, key); accountID != "" {
			return accountID
		}
	}
	if ts, ok := auth.Storage.(*codex.CodexTokenStorage); ok && ts != nil {
		if accountID := strings.TrimSpace(ts.AccountID); accountID != "" {
			return accountID
		}
	}
	if claims := parseCodexIDToken(auth); claims != nil {
		if accountID := strings.TrimSpace(claims.GetAccountID()); accountID != "" {
			return accountID
		}
	}
	return ""
}

func parseCodexIDToken(auth *coreauth.Auth) *codex.JWTClaims {
	if auth == nil {
		return nil
	}
	idToken := metadataStringValue(auth.Metadata, "id_token")
	if idToken == "" {
		if ts, ok := auth.Storage.(*codex.CodexTokenStorage); ok && ts != nil {
			idToken = strings.TrimSpace(ts.IDToken)
		}
	}
	if idToken == "" {
		return nil
	}
	claims, errParse := codex.ParseJWTToken(idToken)
	if errParse != nil {
		return nil
	}
	return claims
}

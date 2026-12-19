package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

// AccountIDHash returns the 8-character lowercase hex prefix of SHA-256(accountID)
// used in Codex credential filenames, or empty when accountID is blank.
func AccountIDHash(accountID string) string {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(accountID))
	return hex.EncodeToString(digest[:])[:8]
}

// CredentialFileName returns the filename used to persist Codex OAuth credentials.
// The account hash is included when available to keep accounts with the same email
// and plan distinct. The legacy email-based format remains the fallback.
func CredentialFileName(email, planType, hashAccountID string, includeProviderPrefix bool) string {
	email = strings.TrimSpace(email)
	plan := normalizePlanTypeForFilename(planType)
	hashAccountID = strings.TrimSpace(hashAccountID)

	prefix := ""
	if includeProviderPrefix {
		prefix = "codex"
	}

	if hashAccountID != "" {
		if plan == "" {
			return fmt.Sprintf("%s-%s-%s.json", prefix, hashAccountID, email)
		}
		return fmt.Sprintf("%s-%s-%s-%s.json", prefix, hashAccountID, email, plan)
	}
	if plan == "" {
		return fmt.Sprintf("%s-%s.json", prefix, email)
	}
	return fmt.Sprintf("%s-%s-%s.json", prefix, email, plan)
}

// IsRecognizedCredentialFileName reports whether baseName is a generated Codex
// credential filename for (email, accountID), with any normalized plan suffix
// (or none), in either the hashed or legacy pre-hash format.
func IsRecognizedCredentialFileName(baseName, email, accountID string) bool {
	stem, ok := trimCodexCredentialStem(baseName)
	if !ok {
		return false
	}
	email = strings.TrimSpace(email)
	if email == "" {
		return false
	}
	if hash := AccountIDHash(accountID); hash != "" {
		prefix := hash + "-"
		if len(stem) > len(prefix) && strings.EqualFold(stem[:len(prefix)], prefix) {
			if matchesEmailAndOptionalPlan(stem[len(prefix):], email) {
				return true
			}
		}
	}
	return matchesEmailAndOptionalPlan(stem, email)
}

// ParseHashedCredentialIdentity parses a hashed Codex credential filename
// ("codex-<8hex>-<email>[-<plan>].json") against a known account email, returning
// the lowercase 8-hex account hash and lowercased email. Unhashed or custom
// filenames return ok=false so distinct workspaces with the same email never merge.
func ParseHashedCredentialIdentity(fileName, email string) (string, string, bool) {
	email = strings.TrimSpace(email)
	if email == "" {
		return "", "", false
	}
	baseName := filepath.Base(strings.TrimSpace(fileName))
	stem, ok := trimCodexCredentialStem(baseName)
	if !ok || len(stem) <= 9 || stem[8] != '-' || !isHex8(stem[:8]) {
		return "", "", false
	}
	if !matchesEmailAndOptionalPlan(stem[9:], email) {
		return "", "", false
	}
	return strings.ToLower(stem[:8]), strings.ToLower(email), true
}

func trimCodexCredentialStem(baseName string) (string, bool) {
	baseName = strings.TrimSpace(baseName)
	if baseName == "" || filepath.Base(baseName) != baseName {
		return "", false
	}
	lower := strings.ToLower(baseName)
	if !strings.HasPrefix(lower, "codex-") || !strings.HasSuffix(lower, ".json") {
		return "", false
	}
	stem := baseName[len("codex-") : len(baseName)-len(".json")]
	if stem == "" {
		return "", false
	}
	return stem, true
}

func matchesEmailAndOptionalPlan(rest, email string) bool {
	if strings.EqualFold(rest, email) {
		return true
	}
	if len(rest) <= len(email)+1 || !strings.EqualFold(rest[:len(email)], email) || rest[len(email)] != '-' {
		return false
	}
	planPart := rest[len(email)+1:]
	if planPart == "" {
		return false
	}
	return normalizePlanTypeForFilename(planPart) == strings.ToLower(planPart)
}

func isHex8(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

func normalizePlanTypeForFilename(planType string) string {
	planType = strings.TrimSpace(planType)
	if planType == "" {
		return ""
	}

	parts := strings.FieldsFunc(planType, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(parts) == 0 {
		return ""
	}

	for i, part := range parts {
		parts[i] = strings.ToLower(strings.TrimSpace(part))
	}
	return strings.Join(parts, "-")
}

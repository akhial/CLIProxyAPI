package codex

import "testing"

func TestCredentialFileName(t *testing.T) {
	tests := []struct {
		name                  string
		email                 string
		planType              string
		hashAccountID         string
		includeProviderPrefix bool
		want                  string
	}{
		{
			name:                  "team includes account hash",
			email:                 "user@example.com",
			planType:              "team",
			hashAccountID:         "abc12345",
			includeProviderPrefix: true,
			want:                  "codex-abc12345-user@example.com-team.json",
		},
		{
			name:                  "k12 includes account hash",
			email:                 "user@example.com",
			planType:              "k12",
			hashAccountID:         "def67890",
			includeProviderPrefix: true,
			want:                  "codex-def67890-user@example.com-k12.json",
		},
		{
			name:                  "k12 without account hash falls back to email and plan",
			email:                 "user@example.com",
			planType:              "k12",
			hashAccountID:         "",
			includeProviderPrefix: true,
			want:                  "codex-user@example.com-k12.json",
		},
		{
			name:                  "plus includes account hash",
			email:                 " user@example.com ",
			planType:              "Plus",
			hashAccountID:         " abc12345 ",
			includeProviderPrefix: true,
			want:                  "codex-abc12345-user@example.com-plus.json",
		},
		{
			name:                  "plus without account hash falls back to email and plan",
			email:                 "user@example.com",
			planType:              "plus",
			hashAccountID:         "",
			includeProviderPrefix: true,
			want:                  "codex-user@example.com-plus.json",
		},
		{
			name:                  "plan is normalized",
			email:                 "user@example.com",
			planType:              " Team Plan ",
			hashAccountID:         "abc12345",
			includeProviderPrefix: true,
			want:                  "codex-abc12345-user@example.com-team-plan.json",
		},
		{
			name:                  "account hash is used without plan",
			email:                 "user@example.com",
			planType:              "",
			hashAccountID:         "abc12345",
			includeProviderPrefix: true,
			want:                  "codex-abc12345-user@example.com.json",
		},
		{
			name:                  "missing plan and account hash falls back to email",
			email:                 "user@example.com",
			planType:              "",
			hashAccountID:         "",
			includeProviderPrefix: true,
			want:                  "codex-user@example.com.json",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CredentialFileName(tt.email, tt.planType, tt.hashAccountID, tt.includeProviderPrefix)
			if got != tt.want {
				t.Fatalf("CredentialFileName() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIsRecognizedCredentialFileName(t *testing.T) {
	email := "first-last+tag@example.com"
	accountID := "00000000-1111-2222-3333-444444444444"
	hash := AccountIDHash(accountID)
	if hash != "d16fe322" {
		t.Fatalf("AccountIDHash(%q) = %q, want d16fe322", accountID, hash)
	}

	tests := []struct {
		name     string
		baseName string
		want     bool
	}{
		{name: "hashed with pro", baseName: CredentialFileName(email, "pro", hash, true), want: true},
		{name: "hashed with promax", baseName: CredentialFileName(email, "promax", hash, true), want: true},
		{name: "hashed with multi-word plan", baseName: CredentialFileName(email, "Team Plan", hash, true), want: true},
		{name: "hashed without plan", baseName: CredentialFileName(email, "", hash, true), want: true},
		{name: "legacy unhashed with plan", baseName: CredentialFileName(email, "pro", "", true), want: true},
		{name: "legacy unhashed without plan", baseName: CredentialFileName(email, "", "", true), want: true},
		{name: "wrong account hash", baseName: CredentialFileName(email, "pro", "deadbeef", true), want: false},
		{name: "different email", baseName: CredentialFileName("other@example.com", "pro", hash, true), want: false},
		{name: "custom name", baseName: "my-backup-codex.json", want: false},
		{name: "nested path", baseName: "sub/" + CredentialFileName(email, "pro", hash, true), want: false},
		{name: "empty plan trailing dash", baseName: "codex-" + hash + "-" + email + "-.json", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsRecognizedCredentialFileName(tt.baseName, email, accountID); got != tt.want {
				t.Fatalf("IsRecognizedCredentialFileName(%q) = %v, want %v", tt.baseName, got, tt.want)
			}
		})
	}
}

func TestParseHashedCredentialIdentity(t *testing.T) {
	tests := []struct {
		name      string
		fileName  string
		email     string
		wantHash  string
		wantEmail string
		wantOK    bool
	}{
		{
			name:      "pro plan",
			fileName:  "codex-d16fe322-alice@example.com-pro.json",
			email:     "alice@example.com",
			wantHash:  "d16fe322",
			wantEmail: "alice@example.com",
			wantOK:    true,
		},
		{
			name:      "promax plan with directory",
			fileName:  "auths/codex-d16fe322-Alice@Example.com-promax.json",
			email:     "alice@example.com",
			wantHash:  "d16fe322",
			wantEmail: "alice@example.com",
			wantOK:    true,
		},
		{
			name:      "hashed without plan",
			fileName:  "codex-d16fe322-user@example.com.json",
			email:     "user@example.com",
			wantHash:  "d16fe322",
			wantEmail: "user@example.com",
			wantOK:    true,
		},
		{
			name:     "unhashed email starting with 8 hex chars is not misparsed",
			fileName: "codex-deadbeef-user@example.com-pro.json",
			email:    "deadbeef-user@example.com",
			wantOK:   false,
		},
		{
			name:     "unhashed legacy file",
			fileName: "codex-user@example.com-pro.json",
			email:    "user@example.com",
			wantOK:   false,
		},
		{
			name:     "missing email",
			fileName: "codex-d16fe322-user@example.com-pro.json",
			email:    "",
			wantOK:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotHash, gotEmail, ok := ParseHashedCredentialIdentity(tt.fileName, tt.email)
			if ok != tt.wantOK || gotHash != tt.wantHash || gotEmail != tt.wantEmail {
				t.Fatalf("ParseHashedCredentialIdentity(%q, %q) = (%q, %q, %v), want (%q, %q, %v)",
					tt.fileName, tt.email, gotHash, gotEmail, ok, tt.wantHash, tt.wantEmail, tt.wantOK)
			}
		})
	}
}

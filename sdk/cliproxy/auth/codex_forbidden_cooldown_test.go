package auth

import (
	"context"
	"testing"
	"time"
)

func TestManager_CodexForbiddenUsesShortCooldown(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		status   int
		model    string
		want     time.Duration
	}{
		{"codex 403 model", "codex", 403, "cooldown-model", 2 * time.Minute},
		{"codex 403 credential", "codex", 403, "", 2 * time.Minute},
		{"codex 401 model", "codex", 401, "cooldown-model", 30 * time.Minute},
		{"codex 402 model", "codex", 402, "cooldown-model", 30 * time.Minute},
		{"claude 403 model", "claude", 403, "cooldown-model", 30 * time.Minute},
		{"claude 403 credential", "claude", 403, "", 30 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			manager := NewManager(nil, nil, nil)
			id := "forbidden-cooldown-" + tt.name
			if _, err := manager.Register(ctx, &Auth{ID: id, Provider: tt.provider, Status: StatusActive}); err != nil {
				t.Fatalf("register auth: %v", err)
			}

			before := time.Now()
			manager.MarkResult(ctx, Result{
				AuthID:   id,
				Provider: tt.provider,
				Model:    tt.model,
				Error:    &Error{HTTPStatus: tt.status, Message: "upstream refused"},
			})
			after := time.Now()

			got, ok := manager.GetByID(id)
			if !ok {
				t.Fatal("auth not found")
			}
			next := got.NextRetryAfter
			if tt.model != "" {
				state := got.ModelStates[tt.model]
				if state == nil {
					t.Fatal("model state not recorded")
				}
				next = state.NextRetryAfter
			}
			if next.Before(before.Add(tt.want)) || next.After(after.Add(tt.want)) {
				t.Fatalf("cooldown = %v, want %v", next.Sub(before), tt.want)
			}
		})
	}
}

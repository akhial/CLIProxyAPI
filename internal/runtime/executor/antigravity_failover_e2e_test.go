package executor

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"google.golang.org/protobuf/encoding/protowire"
)

func newRegisteredAntigravityAuth(baseURL, id, projectID, refreshToken string) *cliproxyauth.Auth {
	a := testAntigravityAuth(baseURL)
	a.ID = id
	a.Provider = "antigravity"
	a.Status = cliproxyauth.StatusActive
	a.Metadata["project_id"] = projectID
	if refreshToken != "" {
		a.Metadata["refresh_token"] = refreshToken
	}
	return a
}

func registerAntigravityTestModels(t *testing.T, authID string, modelIDs ...string) {
	t.Helper()
	models := make([]*registry.ModelInfo, 0, len(modelIDs))
	for _, id := range modelIDs {
		models = append(models, &registry.ModelInfo{ID: id})
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "antigravity", models)
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})
}

func testValidGeminiTinkSignature(seed byte) string {
	ciphertext := make([]byte, 48)
	ciphertext[0] = 0x01
	for i := 1; i < len(ciphertext); i++ {
		ciphertext[i] = seed + byte(i)
	}
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, ciphertext)
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	return base64.StdEncoding.EncodeToString(encoded)
}

type e2eHomeSequenceDispatcher struct {
	seq   atomic.Int32
	auths []*cliproxyauth.Auth
}

func (*e2eHomeSequenceDispatcher) HeartbeatOK() bool { return true }

func (d *e2eHomeSequenceDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	idx := int(d.seq.Add(1)) - 1
	if idx >= len(d.auths) {
		return nil, &cliproxyauth.Error{Code: "auth_not_found", Message: "no more auths", HTTPStatus: http.StatusNotFound}
	}
	return json.Marshal(map[string]any{"auth": d.auths[idx]})
}

func (*e2eHomeSequenceDispatcher) AbortAmbiguousDispatch() {}

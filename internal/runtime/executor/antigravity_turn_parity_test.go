package executor

import (
	"context"
	"fmt"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAntigravityPoolOwnership(t *testing.T) {
	cfg := &config.Config{}
	// Fork: pooling defaults on; turn-local reuse applies with pooling off.
	cfg.Antigravity.ConnectionPool.Enabled = new(false)
	cfg.Antigravity.ConnectionPool.ReuseWithinTurn = true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.RemoteAddr) }))
	defer srv.Close()
	a := testAntigravityAuth(srv.URL)
	a.ID = t.Name()
	a.Metadata["project_id"] = "example"
	probe := func(c *http.Client) string {
		r, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if errClose := r.Body.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		return string(b)
	}
	turn, release := newAntigravityTurnClient(t.Context(), cfg, a)
	first := probe(turn)
	if probe(turn) != first {
		t.Fatal("turn did not reuse connection")
	}
	release()
	next, releaseNext := newAntigravityTurnClient(t.Context(), cfg, a)
	defer releaseNext()
	if probe(next) == first {
		t.Fatal("pool leaked to next turn")
	}
	cfg.Antigravity.ConnectionPool.Enabled = new(true)
	cfg.Antigravity.ConnectionPool.ShareWithProbes = true
	borrowed := NewAntigravityProbeClient(t.Context(), cfg, a)
	inference, done := newAntigravityTurnClient(t.Context(), cfg, a)
	defer done()
	if borrowed == nil || probe(borrowed) != probe(inference) {
		t.Fatal("probe and inference did not share credential pool")
	}
	other := a.Clone()
	other.ID += "2"
	if probe(NewAntigravityProbeClient(t.Context(), cfg, other)) == probe(borrowed) {
		t.Fatal("identities shared pool")
	}
}
func TestAntigravityStrictNonAgentEnvelope(t *testing.T) {
	a := &coreauth.Auth{ID: t.Name()}
	for _, strict := range []bool{false, true} {
		doc := ojson.NewDocString(`{"requestType":"chat","request":{"contents":[{"role":"user","parts":[{"text":"test"}]}]}}`)
		geminiToAntigravityDocForAuthWithFailover(doc, coreauth.AntigravityModelSelection{ID: "gemini"}, "project", a, false, false, strict)
		want := 2
		if strict {
			want = 5
		}
		if got := doc.Get("requestId").String(); len(strings.Split(got, "/")) != want {
			t.Fatalf("strict=%v requestId=%q", strict, got)
		}
	}
}

func TestAntigravityStrictColdMediaIsolation(t *testing.T) {
	run := func(grant, image string, epoch uint64) string {
		a := &coreauth.Auth{ID: t.Name(), RegistrationEpoch: epoch, Metadata: map[string]any{"email": "same@example.invalid", "project_id": "same", "token": map[string]any{"refresh_token": grant}}}
		doc := ojson.NewDocString(fmt.Sprintf(`{"request":{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":%q}}]}]}}`, image))
		geminiToAntigravityDocForAuthWithFailover(doc, coreauth.AntigravityModelSelection{ID: "gemini"}, "p", a, false, false, true)
		return doc.Get("request.labels.cascade_id").String() + "/" + doc.Get("request.labels.trajectory_id").String()
	}
	first := run("one", "abcd", 1)
	if first == "/" || first != run("one", "abcd", 2) || first == run("two", "abcd", 1) || first == run("one", "dcba", 1) {
		t.Fatal("cold media ID did not bind both grant and input")
	}
}
func TestAntigravityPaidRetryStaging(t *testing.T) {
	d := ojson.NewDocString(`{"request":{"enabledCreditTypes":[2,4]}}`)
	if !injectEnabledCreditTypesDoc(d) {
		t.Fatal("paid injection failed")
	}
	helps.StageAntigravityAICodeDefaultsDoc(d, helps.AICodeFramingOptions{})
	if got := d.Get("request.enabledCreditTypes").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
		t.Fatalf("lost caller credit before payload rules: %s", got)
	}
	staged := helps.StageAntigravityV1InternalCreditsDoc(d)
	wire := helps.FrameAntigravityV1InternalDocForContext(t.Context(), d, staged)
	if got := wire.Get("enabledCreditTypes").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
		t.Fatalf("fallback credits=%s", got)
	}
}
func TestAntigravityProbeUsesInferenceDialer(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.ConnectionPool.Enabled = new(true)
	cfg.Antigravity.ConnectionPool.ShareWithProbes = true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	var dials atomic.Int32
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", tr)
	a := testAntigravityAuth(srv.URL)
	a.ID = t.Name()
	c, release := newAntigravityTurnClient(ctx, cfg, a)
	defer release()
	for _, cl := range []*http.Client{c, NewAntigravityProbeClient(ctx, cfg, a)} {
		res, err := cl.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		if errClose := res.Body.Close(); errClose != nil {
			t.Fatal(errClose)
		}
	}
	if dials.Load() != 1 || c.Transport != NewAntigravityProbeClient(ctx, cfg, a).Transport {
		t.Fatalf("did not reuse injected dialer and pool (dials=%d)", dials.Load())
	}
}
func TestAntigravitySDKGzipFallback(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.GzipRequestMinBytes = new(0)
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.RegisterExecutor(NewAntigravityExecutor(cfg))
	var enc []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc = append(enc, r.Header.Get("Content-Encoding"))
		if enc[len(enc)-1] == "gzip" {
			w.WriteHeader(415)
		} else {
			w.WriteHeader(200)
		}
	}))
	defer srv.Close()
	a := testAntigravityAuth(srv.URL)
	a.ID = t.Name()
	a.Provider = "antigravity"
	a.Metadata["project_id"] = "project"
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1internal:generateContent", strings.NewReader(strings.Repeat("abc", 500)))
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.HttpRequest(t.Context(), a, req)
	if err != nil {
		t.Fatal(err)
	}
	if errClose := res.Body.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	if len(enc) != 2 || enc[0] != "gzip" || enc[1] != "" || res.StatusCode != 200 {
		t.Fatalf("encodings=%v status=%d", enc, res.StatusCode)
	}
}

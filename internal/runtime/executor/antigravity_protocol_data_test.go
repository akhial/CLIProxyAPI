package executor

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAntigravityNonStreamAggregationDoesNotHTMLEscape(t *testing.T) {
	exec := &AntigravityExecutor{}
	body := exec.convertStreamChunksToNonStream([][]byte{
		[]byte(`{"traceId":"trace<>&","response":{"candidates":[{"content":{"parts":[{"text":"<visible>&"},{"thought":true,"text":"<thought>&"},{"text":"","thoughtSignature":"sig<>&"},{"functionCall":{"name":"tool","args":{"required":["<arg>&","<arg>&"]}}}]},"finishReason":"STOP"}]}}`),
	})
	if !ojson.ValidBytes(body) {
		t.Fatalf("invalid aggregated output: %s", body)
	}
	for _, want := range []string{"trace<>&", "<visible>&", "<thought>&", "sig<>&", `"required":["<arg>&","<arg>&"]`} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("output missing %q: %s", want, body)
		}
	}
}

func TestAntigravityProjectFilterProtectsUpstreamFieldsOnly(t *testing.T) {
	const base = "https://businessaicode.googleapis.com"
	exec := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth("local-project-filter", base)
	for _, project := range []string{"outside-of-project", "default-cli-project", "agy-sobi-project"} {
		auth.Metadata["project_id"] = "projects/" + project
		if got := antigravityProjectIDFromAuth(auth); got != "" {
			t.Fatalf("project_id accepted %q: %q", project, got)
		}
		auth.Attributes["header:X-Goog-User-Project"] = project
		req, errBuild := exec.buildAntigravityUpstreamHTTPRequest(t.Context(), auth, base, antigravityAICodeGeneratePath, false, "", "token", []byte(`{}`), antigravityRequestOptions{}, "quota-project", nil)
		if errBuild != nil {
			t.Fatal(errBuild)
		}
		if got := req.Header.Get("X-Goog-User-Project"); got != "" {
			t.Fatalf("custom upstream quota header sent a placeholder %q", got)
		}
		doc := ojson.NewDocString(`{"request":{"contents":[{"parts":[{"text":"` + project + `"}]}]}}`)
		if errValidate := validateAntigravityUpstreamProjectDoc(doc); errValidate != nil {
			t.Fatalf("project guard inspected non-project data: %v", errValidate)
		}
		_ = doc.Set("parent", "projects/"+project)
		var stop statusErr
		if errValidate := validateAntigravityUpstreamProjectDoc(doc); !errors.As(errValidate, &stop) || stop.StatusCode() != http.StatusBadRequest || !stop.IsRequestStop() {
			t.Fatalf("configured placeholder = %v, want terminal 400", errValidate)
		}
	}
}

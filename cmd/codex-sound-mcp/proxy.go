package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const soundURL = "https://chatgpt.com/backend-api/ps/mcp"
const protocolVersion = "2025-06-18"

var serverInfo = object{"name": "codex-sound-mcp", "version": "1.0.0"}

type proxy struct {
	port    int
	keyFile string
}

type account struct {
	Index       string `json:"auth_index"`
	Provider    string `json:"provider"`
	Disabled    bool   `json:"disabled"`
	Unavailable bool   `json:"unavailable"`
	Claims      struct {
		AccountID string `json:"chatgpt_account_id"`
		Plan      string `json:"plan_type"`
	} `json:"id_token"`
}

// Neither the management address nor the upstream URL comes from the model.
var client = &http.Client{
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func readResponse(req *http.Request, limit int64) ([]byte, error) {
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("Connection failed")
	}
	defer func() {
		if errClose := res.Body.Close(); errClose != nil {
			log.Warn("Could not close response body")
		}
	}()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("Incomplete or oversized response")
	}
	return data, nil
}

func (p proxy) management(ctx context.Context, path string, payload object, result any) error {
	raw, err := os.ReadFile(p.keyFile)
	if err != nil {
		return errors.New("Cannot read management key file")
	}
	key := strings.TrimSpace(string(raw))
	for line := range strings.SplitSeq(key, "\n") {
		if value, ok := strings.CutPrefix(line, "Management key:"); ok {
			key = strings.TrimSpace(value)
			break
		}
	}
	if key == "" || strings.ContainsAny(key, "\r\n") {
		return errors.New("Invalid management key file")
	}
	method := http.MethodGet
	var body []byte
	if payload != nil {
		method = http.MethodPost
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d/v8/management/%s", p.port, path), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	data, err := readResponse(req, 16<<20)
	if err != nil {
		return fmt.Errorf("CLIProxyAPI: %w", err)
	}
	if errDecode := json.Unmarshal(data, result); errDecode != nil {
		return errors.New("Invalid response from CLIProxyAPI")
	}
	return nil
}

// Choose an available account for a new generation. Existing tasks belong to
// one workspace, even if its model quota changes while the job runs.
func (p proxy) selectAccount(ctx context.Context, pinned string) (account, error) {
	var records struct {
		Files []account `json:"files"`
	}
	if err := p.management(ctx, "credentials", nil, &records); err != nil {
		return account{}, err
	}
	var eligible []account
	for _, a := range records.Files {
		if a.Provider != "codex" || a.Disabled || a.Index == "" || a.Claims.AccountID == "" {
			continue
		}
		if pinned != "" {
			if a.Index == pinned {
				return a, nil
			}
		} else if !a.Unavailable && !strings.EqualFold(a.Claims.Plan, "free") {
			eligible = append(eligible, a)
		}
	}
	if len(eligible) == 0 {
		return account{}, errors.New("No eligible Codex OAuth account for this clip")
	}
	return eligible[rand.IntN(len(eligible))], nil
}

type soundResult struct {
	Structured struct {
		Voices []voice `json:"voices"`
	} `json:"structuredContent"`
	IsError bool `json:"isError"`
	Content []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
		Size     int64  `json:"size"`
		Meta     struct {
			Download string `json:"openai/downloadUrl"`
		} `json:"_meta"`
	} `json:"content"`
}

// Use the same account for the MCP handshake and call. Never retry an
// ambiguous generation request since it may already have consumed quota.
func (p proxy) sound(ctx context.Context, a account, name string, args object) (soundResult, error) {
	headers := map[string]string{
		"Authorization":        "Bearer $TOKEN$",
		"ChatGPT-Account-ID":   a.Claims.AccountID,
		"X-OpenAI-Product-Sku": "codex",
		"Content-Type":         "application/json",
		"Accept":               "application/json, text/event-stream",
		"User-Agent":           "CLIProxyAPI/codex-sound-mcp",
	}
	var result soundResult
	rpc := func(id int, method string, params object, out any) error {
		body, err := json.Marshal(struct {
			Version string `json:"jsonrpc"`
			ID      int    `json:"id,omitempty"`
			Method  string `json:"method"`
			Params  object `json:"params"`
		}{"2.0", id, method, params})
		if err != nil {
			return err
		}
		var reply struct {
			Status int         `json:"status_code"`
			Header http.Header `json:"header"`
			Body   string      `json:"body"`
		}
		err = p.management(ctx, "requests/api-call", object{
			"auth_index": a.Index, "url": soundURL, "method": "POST",
			"header": headers, "data": string(body),
		}, &reply)
		if err != nil {
			return err
		}
		if reply.Status < 200 || reply.Status >= 300 {
			return fmt.Errorf("Sound returned HTTP %d", reply.Status)
		}
		if out == nil {
			return nil
		}
		if session := reply.Header.Get("Mcp-Session-Id"); session != "" {
			headers["Mcp-Session-Id"] = session
		}
		return decodeResult(reply.Body, id, out)
	}
	var init struct {
		Version string `json:"protocolVersion"`
	}
	if err := rpc(1, "initialize", object{
		"protocolVersion": protocolVersion, "capabilities": object{}, "clientInfo": serverInfo,
	}, &init); err != nil {
		return result, err
	}
	if init.Version == "" {
		return result, errors.New("Sound returned no MCP protocol version")
	}
	headers["MCP-Protocol-Version"] = init.Version
	if err := rpc(0, "notifications/initialized", object{}, nil); err != nil {
		return result, err
	}
	err := rpc(2, "tools/call", object{"name": name, "arguments": args}, &result)
	return result, err
}

// Streamable HTTP can return a JSON body or a series of SSE notifications
// before the matching JSON-RPC response.
func decodeResult(body string, id int, out any) error {
	decode := func(data string) bool {
		var envelope struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		return json.Unmarshal([]byte(data), &envelope) == nil && envelope.ID == id &&
			len(envelope.Result) > 0 && json.Unmarshal(envelope.Result, out) == nil
	}
	if decode(body) {
		return nil
	}
	for line := range strings.SplitSeq(body, "\n") {
		if data, ok := strings.CutPrefix(line, "data:"); ok && decode(strings.TrimSpace(data)) {
			return nil
		}
	}
	return errors.New("Sound returned an invalid or failed MCP response")
}

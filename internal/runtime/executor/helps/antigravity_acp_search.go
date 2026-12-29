package helps

import (
	"bytes"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// API-key agy 1.6.1 sends search_web as a separate generateContent call.
const acpSearchPrompt = "You are a search engine bot. You will be given a query from a user. Your task is to search the web for relevant information that will help the user. You MUST perform a web search. Do not respond or interact with the user, please respond as if they typed the query into a search bar."

// Count raw members so duplicate fields cannot change the validated shape.
func acpObjectSize(obj ojson.Result, want int) bool {
	if !obj.IsObject() {
		return false
	}
	n := 0
	obj.ForEach(func(_, _ ojson.Result) bool {
		n++
		return n <= want
	})
	return n == want
}

func acpSingleItem(items ojson.Result) ojson.Result {
	if items.IsArray() && items.Get("#").Int() == 1 {
		return items.Get("0")
	}
	return ojson.Result{}
}

func acpSearchText(content ojson.Result) string {
	part := acpSingleItem(content.Get("parts"))
	if !acpObjectSize(content, 2) || content.Get("role").Str != "user" || !acpObjectSize(part, 1) {
		return ""
	}
	return part.Get("text").Str
}

func acpSearchKey(root ojson.Result, caller string) string {
	if caller == "default" || root.Get("systemInstruction.parts.0.text").Str != acpSearchPrompt {
		return ""
	}
	tool := acpSingleItem(root.Get("tools"))
	if !acpObjectSize(root, 4) || !acpObjectSize(root.Get("generationConfig"), 0) ||
		acpSearchText(root.Get("systemInstruction")) != acpSearchPrompt ||
		!acpObjectSize(tool, 1) || !acpObjectSize(tool.Get("googleSearch"), 0) {
		return ""
	}
	return acpPromptKey(caller, acpSearchText(acpSingleItem(root.Get("contents"))))
}

// AntigravityACPSearchMeta holds the lightweight request metadata needed to
// record ACP search_web tool calls from responses without retaining the full
// translated request payload.
type AntigravityACPSearchMeta struct {
	caller    string
	sessionID string
	active    bool
}

// Active reports whether the request is eligible to record ACP search_web tool calls.
func (m AntigravityACPSearchMeta) Active() bool {
	return m.active
}

// ExtractAntigravityACPSearchMeta extracts minimal ACP search correlation metadata
// from opts and the translated Antigravity request payload. Returned strings are
// detached from the input buffers so callers can release the request bytes.
func ExtractAntigravityACPSearchMeta(opts executor.Options, request []byte) AntigravityACPSearchMeta {
	caller := acpCallerKey(opts.Metadata)
	if caller == "default" || len(request) == 0 {
		return AntigravityACPSearchMeta{}
	}
	doc := ojson.NewDoc(request)
	session := doc.Get("request.sessionId").String()
	if session == "" || doc.Get("requestType").String() != "agent" || !acpDeclaresTool(doc, "search_web") {
		return AntigravityACPSearchMeta{}
	}
	return AntigravityACPSearchMeta{
		caller:    strings.Clone(caller),
		sessionID: strings.Clone(session),
		active:    true,
	}
}

// RecordAntigravityACPSearchCallsWithMeta grants one follow-up per model tool call
// using pre-extracted request metadata.
// Store only the scoped query digest and session, never the search text.
func RecordAntigravityACPSearchCallsWithMeta(meta AntigravityACPSearchMeta, response []byte) {
	if !meta.active || !bytes.Contains(response, []byte("search_web")) {
		return
	}
	for _, part := range ojson.GetBytesNoCopy(response, "candidates.0.content.parts").Array() {
		call := part.Get("functionCall")
		if call.Get("name").Str != "search_web" {
			continue
		}
		query := call.Get("args.query").Str
		if strings.TrimSpace(query) == "" {
			continue
		}
		if domain := call.Get("args.domain").Str; domain != "" {
			query += " site:" + domain
		}
		key := acpPromptKey(meta.caller, query)
		c := defaultACPSessionCorrelator
		c.mu.Lock()
		now := c.now()
		pushPendingLocked(c.searches, key, acpPendingSession{sessionID: meta.sessionID, expiresAt: now.Add(acpPendingPromptTTL)}, now)
		c.mu.Unlock()
	}
}

// RecordAntigravityACPSearchCalls grants one follow-up per model tool call.
// Store only the scoped query digest and session, never the search text.
func RecordAntigravityACPSearchCalls(opts executor.Options, request, response []byte) {
	if !bytes.Contains(response, []byte("search_web")) {
		return
	}
	RecordAntigravityACPSearchCallsWithMeta(ExtractAntigravityACPSearchMeta(opts, request), response)
}

func (c *acpSessionCorrelator) hasSearch(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	queue, ok := c.searches[key]
	if !ok {
		return false
	}
	pruned := prunePendingQueue(queue, c.now())
	if len(pruned) == 0 {
		delete(c.searches, key)
		return false
	}
	c.searches[key] = pruned
	return true
}

func (c *acpSessionCorrelator) takeSearch(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, _ := popValidPendingLocked(c.searches, key, c.now())
	return id
}

// IsAntigravityACPSearchRequest identifies agy's standalone tool call after ACP validation.
func IsAntigravityACPSearchRequest(source []byte, opts executor.Options) bool {
	return strings.TrimSpace(opts.Headers.Get(acpConversationHeader)) == "" &&
		acpSearchKey(util.ParseGJSONBytesNoCopy(source), acpCallerKey(opts.Metadata)) != ""
}

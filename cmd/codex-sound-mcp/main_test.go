package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func TestStdio(t *testing.T) {
	var s server
	var out bytes.Buffer
	in := strings.NewReader(`{"jsonrpc":"2.0","id":"init","method":"initialize"}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"generate_audio","arguments":{"seconds":0.11,"prompt":"birds"}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"listen","arguments":{"clip_id":"../other"}}}
{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"other"}}
`)
	if err := s.serve(t.Context(), in, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 || ojson.Get(lines[0], "id").String() != "init" || !ojson.Get(lines[0], "result.capabilities.tools").Exists() {
		t.Fatalf("Bad handshake: %s", out.String())
	}
	for i, name := range []string{"generate_audio", "get_audio_result", "listen", "list_voices", "get_voice"} {
		if ojson.Get(lines[1], "result.tools").Array()[i].Get("name").String() != name {
			t.Fatalf("Missing %s", name)
		}
	}
	for _, line := range lines[2:] {
		if !ojson.Get(line, "result.isError").Bool() {
			t.Errorf("Expected tool error: %s", line)
		}
	}
}

type transportFunc func(*http.Request) *http.Response

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }
func reply(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

func fakeSound(t *testing.T, handler transportFunc) *server {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "credentials")
	if err := os.WriteFile(key, []byte("ignored\nManagement key: local-key\nignored\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	client.Transport = handler
	return &server{proxy: proxy{keyFile: key, port: 8317}, dir: dir}
}

func wavSample() []byte {
	const samples = 24000
	wav := make([]byte, 44+samples*4)
	copy(wav, "RIFF")
	copy(wav[8:], "WAVEfmt ")
	copy(wav[36:], "data")
	for offset, value := range map[int]int{4: len(wav) - 8, 16: 16, 24: 48000, 28: 192000, 40: len(wav) - 44} {
		binary.LittleEndian.PutUint32(wav[offset:], uint32(value))
	}
	wav[20], wav[22], wav[32], wav[34] = 1, 2, 4, 16
	for i := 44; i < len(wav); i += 4 {
		wav[i+1] = byte(i / 40)
		wav[i+3] = wav[i+1]
	}
	return wav
}

func TestSoundPendingAndCompleted(t *testing.T) {
	original := wavSample()
	const task = "ag_0123456789abcdef0123456789abcdef"

	var generations, checks int
	s := fakeSound(t, func(r *http.Request) *http.Response {
		if r.URL.Host == "media.oaiusercontent.com" {
			if r.Header.Get("Authorization") != "" || r.Method != "GET" {
				t.Fatal("Unexpected authenticated download")
			}
			if r.URL.Path == "/wav" {
				return reply(string(original))
			}
			return reply("state")
		}
		if r.URL.Host != "127.0.0.1:8317" || r.Header.Get("Authorization") != "Bearer local-key" {
			t.Fatal("Bad management request")
		}
		if r.URL.Path == "/v8/management/credentials" {
			if generations == 0 {
				return reply(`{"files":[
					{"provider":"codex","disabled":true,"auth_index":"disabled","id_token":{"chatgpt_account_id":"other"}},
					{"provider":"codex","auth_index":"chosen","id_token":{"chatgpt_account_id":"workspace"}}
				]}`)
			}
			return reply(`{"files":[{"provider":"codex","auth_index":"chosen","unavailable":true,"id_token":{"chatgpt_account_id":"workspace"}},{"provider":"codex","auth_index":"second","id_token":{"chatgpt_account_id":"other"}}]}`)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		doc := ojson.NewDoc(body)
		if doc.Get("url").String() != soundURL || doc.Get("auth_index").String() != "chosen" || doc.Get("header.Authorization").String() != "Bearer $TOKEN$" || doc.Get("header.ChatGPT-Account-ID").String() != "workspace" {
			t.Fatal("Wrong credential or upstream")
		}
		data := ojson.NewDocString(doc.Get("data").String())
		call := data.Get("method").String()
		if call != "initialize" && doc.Get("header.Mcp-Session-Id").String() != "session" {
			t.Fatal("Lost MCP session")
		}
		var result object
		switch call {
		case "initialize":
			result = object{"protocolVersion": "2025-06-18"}
		case "notifications/initialized":
			return reply(`{"status_code":202}`)
		case "tools/call":
			switch data.Get("params.name").String() {
			case "sound.generate_audio":
				generations++
				if data.Get("params.arguments.caption.description").String() != "water" || data.Get("params.arguments.seconds").Float() != 1.5 {
					t.Fatal("Unexpected prompt or duration")
				}
				result = object{"content": []object{message("Pending. Check after 10 seconds. Task ID: " + task)}}
			case "sound.get_audio_result":
				checks++
				if data.Get("params.arguments.task_id").String() != task {
					t.Fatal("Lost task ID")
				}
				result = object{"content": []object{
					{"type": "resource_link", "mimeType": "audio/wav", "size": len(original), "_meta": object{"openai/downloadUrl": "https://media.oaiusercontent.com/wav?sig=private"}},
					{"type": "resource_link", "mimeType": "application/octet-stream", "size": 5, "_meta": object{"openai/downloadUrl": "https://media.oaiusercontent.com/dat?sig=private"}},
					message("Task ID: " + task),
				}}
			default:
				t.Fatal("Unexpected upstream tool")
			}
		default:
			t.Fatal("Unexpected upstream method")
		}
		event, _ := json.Marshal(object{"jsonrpc": "2.0", "id": data.Get("id").Int(), "result": result})
		resp, _ := json.Marshal(object{"status_code": 200, "header": http.Header{"Mcp-Session-Id": []string{"session"}}, "body": "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\nevent: message\ndata: " + string(event) + "\n\n"})
		return reply(string(resp))
	})
	receipt, err := s.generate(t.Context(), arguments{Prompt: "water", Seconds: 1.5})
	if err != nil {
		t.Fatal(err)
	}
	msg := receipt[0]["text"].(string)
	if strings.Contains(msg, task) || !strings.Contains(msg, "10 seconds") {
		t.Fatalf("Invalid pending notice %s", msg)
	}
	id := strings.Fields(msg)[1]
	if !clipPattern.MatchString(id) {
		t.Fatal("Invalid clip ID")
	}
	for range 2 {
		// Reopening a receipt after a process restart must not regenerate.
		reopened := *s
		content, errResume := reopened.resume(t.Context(), id)
		if errResume != nil {
			t.Fatal(errResume)
		}
		if _, errFF := exec.LookPath("ffmpeg"); errFF == nil {
			if len(content) != 2 || content[1]["type"] != "audio" {
				t.Fatal("Expected inline audio")
			}
			wav, errDecode := base64.StdEncoding.DecodeString(content[1]["data"].(string))
			if errDecode != nil || len(wav) < 44 || string(wav[:4]) != "RIFF" || binary.LittleEndian.Uint32(wav[24:]) != 24000 {
				t.Fatal("Invalid WAV preview")
			}
		}
		if strings.Contains(content[0]["text"].(string), "private") {
			t.Fatal("Signed URL leaked")
		}
	}
	for name, want := range map[string][]byte{"audio.wav": original, "audio.dat": []byte("state")} {
		got, errRead := os.ReadFile(filepath.Join(s.dir, id, name))
		if errRead != nil || !bytes.Equal(got, want) {
			t.Errorf("Corrupted %s", name)
		}
	}
	if generations != 1 || checks != 1 {
		t.Fatalf("Unexpected upstream charges, generations=%d checks=%d", generations, checks)
	}
}

func TestDownloadConstraints(t *testing.T) {
	requests := 0
	fakeSound(t, func(r *http.Request) *http.Response { requests++; return reply("tiny") })
	for _, url := range []string{"http://media.oaiusercontent.com/wav", "https://other.example/wav", "https://media.oaiusercontent.com/wav?sig=private"} {
		if _, err := download(t.Context(), url, 5); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("Expected sanitized download failure")
		}
	}
	if requests != 1 {
		t.Fatalf("Expected only the trusted HTTPS download, got %d", requests)
	}
}

func TestNarrationUsesOnlyStockVoices(t *testing.T) {
	var generations int
	s := fakeSound(t, func(r *http.Request) *http.Response {
		if r.Method == http.MethodGet {
			return reply(`{"files":[{"provider":"codex","auth_index":"active","id_token":{"chatgpt_account_id":"workspace"}}]}`)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		data := ojson.NewDocString(ojson.GetBytes(body, "data").String())
		var result object
		switch data.Get("method").String() {
		case "initialize":
			result = object{"protocolVersion": protocolVersion}
		case "notifications/initialized":
			return reply(`{"status_code":202}`)
		case "tools/call":
			switch data.Get("params.name").String() {
			case "sound.list_voices":
				if data.Get("params.arguments.source").String() != "voicecaster" {
					t.Fatal("Wrong voice catalog")
				}
				result = object{"structuredContent": object{"voices": []voice{{ID: "voice_stock", Description: "Clear speech"}}}}
			case "sound.extend_audio":
				generations++
				if data.Get("params.arguments.voice_id").String() != "voice_stock" ||
					data.Get("params.arguments.caption.language").String() != "French" ||
					data.Get("params.arguments.transcript.0.text").String() != "Bonjour" ||
					data.Get("params.arguments.transcript.0.end").Float() != 1.5 ||
					data.Get("params.arguments.transcript.0.start").Raw != "0" ||
					data.Get("params.arguments.transcript_mode").String() != "transcript" {
					t.Fatal("Missing speech settings")
				}
				result = object{"content": []object{message("Task ID: ag_0123456789abcdef0123456789abcdef")}}
			default:
				t.Fatal("Unexpected Sound operation")
			}
		}
		rpc, _ := json.Marshal(object{"id": data.Get("id").Int(), "result": result})
		res, _ := json.Marshal(object{"status_code": 200, "body": string(rpc)})
		return reply(string(res))
	})
	var req request
	req.Params.Name = "generate_audio"
	req.Params.Arguments = arguments{Prompt: "Slowly", Seconds: 1.5, Transcript: "Bonjour", Language: "French"}
	for _, id := range []string{"", "voice_private", "voice_stock"} {
		req.Params.Arguments.VoiceID = id
		_, err := s.call(t.Context(), req)
		if (err == nil) != (id == "voice_stock") {
			t.Errorf("voice %q returned %v", id, err)
		}
	}
	if generations != 1 {
		t.Fatalf("Expected one speech generation, got %d", generations)
	}
}

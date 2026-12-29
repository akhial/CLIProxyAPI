package helps

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"weak"

	"golang.org/x/net/http2"
)

func TestAntigravityGzipTransport(t *testing.T) {
	data := bytes.Repeat([]byte("abcd"), 1024)
	for _, tc := range []struct {
		path  string
		min   int
		data  []byte
		enc   string
		retry bool
	}{
		{":generateContent", 0, data, "gzip", true}, {":streamGenerateContent", len(data), data, "gzip", false}, {":countTokens", 0, data, "", false}, {":generateContent", 0, []byte("{}"), "", false}, {":generateContent", len(data) + 1, data, "", false}, {":generateContent", -1, data, "", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var encodings []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				enc := r.Header.Get("Content-Encoding")
				encodings = append(encodings, enc)
				var body io.Reader = r.Body
				if enc == "gzip" {
					gz, err := gzip.NewReader(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					body = gz
				}
				got, err := io.ReadAll(body)
				if err != nil || !bytes.Equal(got, tc.data) {
					t.Errorf("wrong body: %v", err)
				}
				if tc.retry && len(encodings) == 1 {
					w.WriteHeader(415)
				}
			}))
			defer srv.Close()
			client := srv.Client()
			client.Transport = AntigravityGzipTransport{Base: client.Transport, MinBytes: tc.min}
			res, err := client.Post(srv.URL+"/v1internal"+tc.path, "application/json", bytes.NewReader(tc.data))
			if err != nil {
				t.Fatal(err)
			}
			if errClose := res.Body.Close(); errClose != nil {
				t.Fatal(errClose)
			}
			if res.StatusCode != 200 || len(encodings) == 0 || encodings[0] != tc.enc || (tc.retry && (len(encodings) != 2 || encodings[1] != "")) || (!tc.retry && len(encodings) != 1) {
				t.Fatalf("unexpected requests %v, status %d", encodings, res.StatusCode)
			}
		})
	}
}

type gzipWireBodyProbe struct {
	weak.Pointer[byte]
	size    int
	largest int
}

func (p *gzipWireBodyProbe) Write(b []byte) (int, error) {
	p.size += len(b)
	if len(b) > p.largest {
		p.Pointer, p.largest = weak.Make(&b[0]), len(b)
	}
	return len(b), nil
}

type gzipRoundTripFunc func(*http.Request) (*http.Response, error)

func (f gzipRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAntigravityGzipTransportReleasesBodiesWhileStreamOpen(t *testing.T) {
	for _, useHTTP2 := range []bool{false, true} {
		name := "http1"
		if useHTTP2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			const payloadSize = 2 << 20
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if useHTTP2 && r.ProtoMajor != 2 {
					t.Errorf("protocol = %s, want HTTP/2", r.Proto)
				}
				if gotEnc := r.Header.Get("Content-Encoding"); gotEnc != "gzip" {
					t.Errorf("Content-Encoding = %q, want gzip", gotEnc)
					http.Error(w, "expected gzip", http.StatusBadRequest)
					return
				}
				gz, errGZ := gzip.NewReader(r.Body)
				if errGZ != nil {
					t.Errorf("gzip.NewReader: %v", errGZ)
					return
				}
				n, errCopy := io.Copy(io.Discard, gz)
				_ = gz.Close()
				if errCopy != nil || n != payloadSize {
					t.Errorf("decompressed bytes = %d err = %v, want %d", n, errCopy, payloadSize)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				_, _ = io.WriteString(w, "data: {\"chunk\":1}\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "data: {\"chunk\":2}\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}))
			var base http.RoundTripper
			if useHTTP2 {
				srv.EnableHTTP2 = true
				srv.StartTLS()
				h2 := &http2.Transport{TLSClientConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig}
				defer h2.CloseIdleConnections()
				base = h2
			} else {
				srv.Start()
				base = srv.Client().Transport
			}
			defer srv.Close()
			defer unblock()

			wireProbeCh := make(chan gzipWireBodyProbe, 1)
			probingBase := gzipRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				replay, errReplay := r.GetBody()
				if errReplay != nil {
					return nil, errReplay
				}
				var probe gzipWireBodyProbe
				_, errCopy := io.Copy(&probe, replay)
				if errClose := replay.Close(); errClose != nil {
					return nil, errClose
				}
				if errCopy != nil {
					return nil, errCopy
				}
				wireProbeCh <- probe
				return base.RoundTrip(r)
			})
			client := &http.Client{
				Transport: AntigravityGzipTransport{Base: probingBase, MinBytes: 0},
			}
			streamClient := StreamRequestClient{Client: client}

			// Start the request inside a helper so this stack frame does not pin raw bytes.
			start := func() (*http.Response, weak.Pointer[byte]) {
				raw := bytes.Repeat([]byte("abcd0123"), payloadSize/8)
				rawWeak := weak.Make(&raw[0])
				req, errReq := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1internal:streamGenerateContent", bytes.NewReader(raw))
				if errReq != nil {
					t.Fatalf("NewRequest: %v", errReq)
				}
				req.Header.Set("Content-Type", "application/json")
				resp, errDo := streamClient.Do(req)
				if errDo != nil {
					t.Fatalf("Do: %v", errDo)
				}
				return resp, rawWeak
			}

			resp, rawWeak := start()
			defer func() {
				if errClose := resp.Body.Close(); errClose != nil {
					t.Errorf("close resp body: %v", errClose)
				}
			}()

			reader := bufio.NewReader(resp.Body)
			line, errLine := reader.ReadString('\n')
			if errLine != nil || !strings.Contains(line, `"chunk":1`) {
				t.Fatalf("first SSE line = %q err = %v", line, errLine)
			}

			wireProbe := <-wireProbeCh
			if wireProbe.size == 0 {
				t.Fatal("expected non-empty compressed wire body probe")
			}

			for i := 0; i < 6 && (rawWeak.Value() != nil || wireProbe.Value() != nil); i++ {
				runtime.GC()
			}
			if rawWeak.Value() != nil {
				t.Error("uncompressed request body still reachable while SSE stream is open")
			}
			if wireProbe.Value() != nil {
				t.Error("gzip-compressed wire request body still reachable while SSE stream is open")
			}

			unblock()
			rest, errRest := io.ReadAll(reader)
			if errRest != nil || !bytes.Contains(rest, []byte(`"chunk":2`)) {
				t.Fatalf("remaining SSE = %q err = %v", rest, errRest)
			}
		})
	}
}

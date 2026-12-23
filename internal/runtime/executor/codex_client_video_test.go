package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const clientVideoRequest = `{"model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"client"}],"input":[
{"type":"message","role":"user","content":[{"type":"input_text","text":"What happens?"},{"type":"input_video_reference","execution":"client","video_id":"vid_1"}]},
{"type":"video_read_call","id":"fc_0","call_id":"c0","status":"completed","execution":"client","video_id":"vid_1","start_seconds":0,"end_seconds":1,"modalities":["frames","audio"],"frames":{"fps":1}},
{"type":"video_read_call_output","call_id":"c0","status":"completed","execution":"client","output":{"frames":[{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,YQ=="}],"audio":{"start_seconds":0,"audio_url":"data:audio/wav;base64,Yg=="}}}]}`

// clientVideoUpstream refuses native video items like the ChatGPT backend and
// answers with a call to the first offered function.
func clientVideoUpstream(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	bodies := &[]string{}
	events := func(body []byte) []string {
		*bodies = append(*bodies, string(body))
		name := ojson.GetBytes(body, "tools.0.name").String()
		item := func(status, args string) string {
			return `{"id":"fc_1","type":"function_call","status":"` + status + `","name":"` + name + `","call_id":"c1","arguments":"` + args + `"}`
		}
		args := `{\"video_id\":\"vid_1\",\"start_seconds\":1,\"end_seconds\":2,\"modalities\":[\"audio\"]}`
		return []string{
			`{"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}`,
			`{"type":"response.output_item.added","output_index":0,"item":` + item("in_progress", "") + `}`,
			`{"type":"response.output_item.done","output_index":0,"item":` + item("completed", args) + `}`,
			`{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-6.3-astra","output":[` + item("completed", args) + `],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("upgrade: %v", err)
				return
			}
			defer func() { _ = conn.Close() }()
			_, body, err := conn.ReadMessage()
			if err != nil {
				t.Errorf("read: %v", err)
				return
			}
			for _, event := range events(body) {
				if err = conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
					t.Errorf("write: %v", err)
				}
			}
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range events(body) {
			_, _ = io.WriteString(w, "data: "+event+"\n\n")
		}
	}))
	t.Cleanup(server.Close)
	return server, bodies
}

func TestCodexClientVideoRead(t *testing.T) {
	type runner interface {
		Execute(context.Context, *cliproxyauth.Auth, core.Request, core.Options) (core.Response, error)
		ExecuteStream(context.Context, *cliproxyauth.Auth, core.Request, core.Options) (*core.StreamResult, error)
	}
	for _, transport := range []string{"http", "websocket"} {
		for _, stream := range []bool{false, true} {
			name := transport + "/nonstream"
			if stream {
				name = transport + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				server, bodies := clientVideoUpstream(t)
				// codex-video must not matter for client execution.
				cfg := &config.Config{SDKConfig: config.SDKConfig{CodexVideo: true}}
				var exec runner = NewCodexExecutor(cfg)
				if transport == "websocket" {
					exec = NewCodexWebsocketsExecutor(cfg)
				}
				req := core.Request{Model: "gpt-6.3-astra", Payload: []byte(clientVideoRequest)}
				opts := core.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: req.Payload, Stream: stream}
				var final ojson.Result
				if stream {
					result, err := exec.ExecuteStream(t.Context(), codexOAuthTestAuth(server.URL), req, opts)
					if err != nil {
						t.Fatal(err)
					}
					var kinds []string
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
						for _, line := range strings.Split(string(chunk.Payload), "\n") {
							data, ok := strings.CutPrefix(line, "data: ")
							if !ok {
								continue
							}
							event := ojson.Parse(data)
							if item := event.Get("item.type").String(); item != "" {
								kinds = append(kinds, item)
							}
							if event.Get("type").String() == "response.completed" {
								final = event.Get("response")
							}
						}
					}
					if strings.Join(kinds, ",") != "video_read_call,video_read_call" {
						t.Fatalf("announced and finished items = %v", kinds)
					}
				} else {
					resp, err := exec.Execute(t.Context(), codexOAuthTestAuth(server.URL), req, opts)
					if err != nil {
						t.Fatal(err)
					}
					final = ojson.ParseBytes(resp.Payload)
				}
				call := final.Get("output.0")
				if call.Get("type").String() != "video_read_call" || call.Get("execution").String() != "client" || call.Get("call_id").String() != "c1" || call.Get("start_seconds").Int() != 1 || call.Get("modalities").Raw != `["audio"]` || call.Get("frames").Exists() {
					t.Fatalf("client received %s", final.Raw)
				}
				if len(*bodies) != 1 {
					t.Fatalf("upstream requests = %d", len(*bodies))
				}
				sent := (*bodies)[0]
				for _, native := range []string{`"video_read"`, "video_read_call", "input_video_reference"} {
					if strings.Contains(sent, native) {
						t.Fatalf("sent %s upstream: %s", native, sent)
					}
				}
				media := ojson.Get(sent, `input.#(type=="function_call_output").output`)
				if media.Get("1.image_url").String() != "data:image/jpeg;base64,YQ==" || media.Get("3.audio_url").String() != "data:audio/wav;base64,Yg==" {
					t.Fatalf("media lost: %s", sent)
				}
			})
		}
	}
}

func TestCodexClientVideoReadInCompaction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "video_read_call") {
			t.Errorf("native items sent to compaction: %s", body)
		}
		_, _ = io.WriteString(w, `{"id":"c","object":"response.compaction","output":[{"type":"function_call","name":"cliproxy_video_metadata","call_id":"c1","arguments":"{\"video_id\":\"v\"}"}]}`)
	}))
	t.Cleanup(server.Close)
	req := core.Request{Model: "gpt-6.3-astra", Payload: []byte(clientVideoRequest)}
	resp, err := NewCodexExecutor(&config.Config{}).Execute(t.Context(), codexOAuthTestAuth(server.URL), req, core.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: req.Payload, Alt: "responses/compact"})
	if err != nil || ojson.GetBytes(resp.Payload, "output.0.type").String() != "video_metadata_call" {
		t.Fatalf("err=%v payload=%s", err, resp.Payload)
	}
}

// User payload rules are the last word, so they must see the bridged request.
func TestCodexClientVideoReadPrecedesPayloadRules(t *testing.T) {
	server, bodies := clientVideoUpstream(t)
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "*"}},
		Params: map[string]any{"tools.0.description": "configured", "input.2.output.0.text": "configured"},
	}}}}
	req := core.Request{Model: "gpt-6.3-astra", Payload: []byte(clientVideoRequest)}
	if _, err := NewCodexExecutor(cfg).Execute(t.Context(), codexOAuthTestAuth(server.URL), req, core.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: req.Payload}); err != nil {
		t.Fatal(err)
	}
	sent := ojson.Parse((*bodies)[0])
	if sent.Get("tools.0.type").String() != "function" || sent.Get("tools.0.description").String() != "configured" || sent.Get("input.2.output.0.text").String() != "configured" || !sent.Get("input.2.output.1.image_url").Exists() {
		t.Fatal(sent.Raw)
	}
}

// Public Responses upstreams understand the native items.
func TestCodexClientVideoReadIsNativeForAPIKeys(t *testing.T) {
	server, bodies := clientVideoUpstream(t)
	req := core.Request{Model: "gpt-6.3-astra", Payload: []byte(clientVideoRequest)}
	if _, err := NewCodexExecutor(&config.Config{}).Execute(t.Context(), codexAPIKeyTestAuth(server.URL), req, core.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: req.Payload}); err != nil {
		t.Fatal(err)
	}
	sent := ojson.Parse((*bodies)[0])
	if sent.Get("tools.0").Raw != `{"type":"video_read","execution":"client"}` || !strings.Contains(sent.Raw, `"video_read_call_output"`) || strings.Contains(sent.Raw, "cliproxy_video") {
		t.Fatal(sent.Raw)
	}
}

func TestCodexVideoAudioFollowsTheCatalog(t *testing.T) {
	e := NewCodexExecutor(&config.Config{SDKConfig: config.SDKConfig{CodexVideoLimits: config.CodexVideoLimits{MaxReads: 9, MaxMediaMB: 2}}})
	if got := e.codexVideoOptions("gpt-6.3-astra(high)"); !got.Audio || got.MaxReads != 9 || got.MaxFrames != 12 || got.MaxMediaBytes != 2<<20 {
		t.Fatalf("options = %+v", got)
	}
	if e.codexVideoOptions("gpt-5.5").Audio {
		t.Fatal("audio offered to a model without it")
	}
}

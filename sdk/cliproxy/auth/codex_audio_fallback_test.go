package auth

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type deafError struct{}

func (deafError) Error() string {
	return `{"error":{"message":"Audio input is not supported by this model.","type":"invalid_request_error"}}`
}
func (deafError) StatusCode() int { return http.StatusBadRequest }

// deafExecutor refuses any audio, like an account without the capability.
type deafExecutor struct {
	issue7725UnauthorizedExecutor
	bodies   []string
	inStream bool // refuse with the first chunk, like the WebSocket executor
}

func (e *deafExecutor) attempt(req core.Request) error {
	e.bodies = append(e.bodies, string(req.Payload))
	if strings.Contains(string(req.Payload), `"input_audio"`) {
		return deafError{}
	}
	return nil
}

func (e *deafExecutor) Execute(_ context.Context, _ *Auth, req core.Request, _ core.Options) (core.Response, error) {
	return core.Response{Payload: []byte(`{}`)}, e.attempt(req)
}

func (e *deafExecutor) ExecuteStream(_ context.Context, _ *Auth, req core.Request, _ core.Options) (*core.StreamResult, error) {
	chunks := make(chan core.StreamChunk, 1)
	if err := e.attempt(req); err != nil {
		if !e.inStream {
			return nil, err
		}
		chunks <- core.StreamChunk{Err: err}
		close(chunks)
		return &core.StreamResult{Chunks: chunks}, nil
	}
	chunks <- core.StreamChunk{Payload: []byte("data: {}")}
	close(chunks)
	return &core.StreamResult{Chunks: chunks}, nil
}

const (
	heardTurn = `{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"clip"},{"type":"input_audio","audio_url":"data:audio/wav;base64,YQ=="}]}`
	textTurn  = `{"role":"user","content":[{"type":"input_text","text":"go on"}]}`
)

func TestCodexAudioRejectionFallback(t *testing.T) {
	const model = "audio-fallback-test"
	for name, tc := range map[string]struct {
		enabled  bool
		input    string
		attempts int
		ok       bool
	}{
		"earlier audio is replaced": {true, heardTurn + "," + textTurn, 2, true},
		"newest audio still fails":  {true, textTurn + "," + heardTurn, 1, false},
		"off by default":            {false, heardTurn + "," + textTurn, 1, false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				m := NewManager(nil, nil, nil)
				m.SetConfig(&config.Config{Codex: config.CodexConfig{AudioRejectionFallback: tc.enabled}})
				e := new(deafExecutor)
				m.RegisterExecutor(e)
				a := &Auth{ID: "audio-fallback-auth", Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": "x"}}
				registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
				if _, err := m.Register(t.Context(), a); err != nil {
					t.Fatal(err)
				}
				body := []byte(`{"model":"` + model + `","input":[` + tc.input + `]}`)
				req, opts := core.Request{Model: model, Payload: body}, core.Options{OriginalRequest: body, Stream: stream}
				var err error
				if stream {
					_, err = m.ExecuteStream(t.Context(), []string{"codex"}, req, opts)
				} else {
					_, err = m.Execute(t.Context(), []string{"codex"}, req, opts)
				}
				if (err == nil) != tc.ok || len(e.bodies) != tc.attempts {
					t.Fatalf("attempts=%d err=%v", len(e.bodies), err)
				}
				if tc.ok {
					sent := ojson.Parse(e.bodies[1])
					if sent.Get("input.1.output.0.text").String() != "clip" || sent.Get("input.1.output.1.text").String() != codexAudioOmitted || sent.Get("input.2.content.0.text").String() != "go on" {
						t.Fatal(sent.Raw)
					}
				}
			})
		}
	}
}

// With a "continue" rule the conductor tries every account and then delivers
// an in-stream refusal as a stream, not as an error.
func TestCodexAudioRejectionFallbackAfterEveryAccount(t *testing.T) {
	const model = "audio-fallback-pool"
	for _, inStream := range []bool{false, true} {
		m := NewManager(nil, nil, nil)
		m.SetConfig(&config.Config{
			Codex:                    config.CodexConfig{AudioRejectionFallback: true},
			OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{"codex": {{Status: 400, Match: []string{"Audio input is not supported"}, Action: "continue"}}},
		})
		e := &deafExecutor{inStream: inStream}
		m.RegisterExecutor(e)
		for _, id := range []string{"audio-pool-a", "audio-pool-b"} {
			registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			if _, err := m.Register(t.Context(), &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": id}}); err != nil {
				t.Fatal(err)
			}
		}
		body := []byte(`{"model":"` + model + `","input":[` + heardTurn + `,` + textTurn + `]}`)
		result, err := m.ExecuteStream(t.Context(), []string{"codex"}, core.Request{Model: model, Payload: body}, core.Options{OriginalRequest: body, Stream: true})
		if err != nil {
			t.Fatalf("inStream=%v: %v", inStream, err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("inStream=%v: %v", inStream, chunk.Err)
			}
		}
		if len(e.bodies) != 3 {
			t.Fatalf("inStream=%v: attempts = %d, want both accounts and one retry", inStream, len(e.bodies))
		}
	}
}

// Clients that decode their own video replay its sound in native items.
func TestOmitEarlierAudioCoversClientVideoReads(t *testing.T) {
	read := func(output string) string {
		return `{"type":"video_read_call_output","execution":"client","call_id":"c","output":` + output + `}`
	}
	sound := `"audio":{"start_seconds":0,"audio_url":"data:audio/wav;base64,YQ=="}`
	body := `{"input":[` + read(`{"frames":[{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,Yg=="}],`+sound+`}`) + `,` + read(`{`+sound+`}`) + `,` + textTurn + `]}`
	got, changed := omitEarlierAudio([]byte(body))
	doc := ojson.NewDoc(got)
	if !changed || strings.Contains(string(got), "data:audio") || !codexvideo.BridgeClientRequest(doc, nil) {
		t.Fatalf("changed=%v body=%s", changed, got)
	}
	if doc.Get("input.0.output.1.image_url").String() != "data:image/jpeg;base64,Yg==" || doc.Get("input.0.output.2.text").String() != codexAudioOmitted || doc.Get("input.1.output.0.text").String() != codexAudioOmitted {
		t.Fatal(doc.String())
	}
	if _, changed = omitEarlierAudio([]byte(`{"input":[` + textTurn + `,` + read(`{`+sound+`}`) + `]}`)); changed {
		t.Fatal("dropped the newest read")
	}
}

func TestOmitEarlierAudioKeepsTheNewestInput(t *testing.T) {
	clip := `{"type":"input_audio","audio_url":"data:audio/wav;base64,YQ=="}`
	for name, tc := range map[string]struct {
		body    string
		changed bool
		left    int
	}{
		"parallel tool outputs are one input": {`{"input":[{"role":"user","content":[` + clip + `]},{"type":"function_call_output","output":[` + clip + `]},{"type":"function_call_output","output":"text"}]}`, true, 1},
		"a new user message supersedes":       {`{"input":[{"role":"user","content":[` + clip + `]},{"role":"user","content":"never mind"}]}`, true, 0},
		"chat messages":                       {`{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"YQ==","format":"wav"}}]},{"role":"assistant","content":"hi"},{"role":"user","content":"more"}]}`, true, 0},
		"a developer note keeps the newest":   {`{"input":[{"role":"user","content":[` + clip + `]},{"type":"message","role":"developer","content":"context"}]}`, false, 1},
		"only the newest":                     {`{"input":[{"role":"user","content":[` + clip + `]}]}`, false, 1},
	} {
		got, changed := omitEarlierAudio([]byte(tc.body))
		if changed != tc.changed || strings.Count(string(got), `"type":"input_audio"`) != tc.left {
			t.Errorf("%s: changed=%v body=%s", name, changed, got)
		}
	}
}

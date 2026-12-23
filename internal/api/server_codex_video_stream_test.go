package api

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type videoModeExecutor struct {
	codexSearchCaptureExecutor
	payload string
	hosted  bool
	fail    error
}

func (e *videoModeExecutor) Execute(ctx context.Context, _ *auth.Auth, req core.Request, _ core.Options) (core.Response, error) {
	e.payload, e.hosted = string(req.Payload), codexvideo.File(ctx) != nil
	return core.Response{Payload: []byte(`{"id":"resp_1","status":"completed","output":[{"type":"message","id":"m","content":[{"type":"output_text","text":"blue"}]}]}`)}, e.fail
}

func TestVideoStreamingAndClientExecution(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte("config-version: 8\nmultimedia:\n  codex-video: true\n  codex-video-limits:\n    max-file-mb: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.APIKeys = []string{"video-mode-key"}
	s := newTestServerWithConfig(t, cfg)
	exec := new(videoModeExecutor)
	s.handlers.AuthManager.RegisterExecutor(exec)
	a := &auth.Auth{ID: "video-mode-auth", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "x", "account_id": "x"}}
	if _, err = s.handlers.AuthManager.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6.3-astra"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	post := func(path, mime string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer video-mode-key")
		req.Header.Set("Content-Type", mime)
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		return w
	}
	upload := func(padding int) *httptest.ResponseRecorder {
		box := func(name, body string) string {
			n := len(body) + 8
			return string([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}) + name + body
		}
		media := box("ftyp", "isom\x00\x00\x02\x00isommp42") + box("moov", box("trak", box("mdia", box("hdlr", strings.Repeat("\x00", 8)+"vide")))) + box("mdat", strings.Repeat("X", padding))
		var b bytes.Buffer
		form := multipart.NewWriter(&b)
		_ = form.WriteField("purpose", "user_data")
		file, _ := form.CreateFormFile("file", "test.mp4")
		_, _ = file.Write([]byte(media))
		_ = form.Close()
		return post("/v1/files", form.FormDataContentType(), b.Bytes())
	}
	if w := upload(2 << 20); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("configured upload limit ignored: %d %s", w.Code, w.Body)
	}
	id := ojson.GetBytes(upload(1).Body.Bytes(), "id").String()

	hosted := []byte(`{"model":"gpt-6.3-astra","stream":true,"tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"` + id + `"}]}]}`)
	w := post("/v1/responses", "application/json", hosted)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(w.Body.String(), "event: response.completed\n") || !strings.Contains(w.Body.String(), `"delta":"blue"`) {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	if !exec.hosted || ojson.Get(exec.payload, "stream").Exists() {
		t.Fatalf("hosted=%v payload=%s", exec.hosted, exec.payload)
	}

	exec.fail = codexvideo.ErrUnsupported
	if w = post("/v1/responses", "application/json", hosted); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("an early failure must keep its status: %d %s", w.Code, w.Body)
	}
	exec.fail = nil

	client := []byte(`{"model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"client"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"client","video_id":"v"}]}]}`)
	if w = post("/v1/responses", "application/json", client); w.Code != http.StatusOK || exec.hosted || !strings.Contains(exec.payload, `"video_id":"v"`) {
		t.Fatalf("client execution was intercepted: %d hosted=%v %s", w.Code, exec.hosted, w.Body)
	}
}

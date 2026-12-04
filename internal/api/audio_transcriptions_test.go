package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// transcriptionAudio stands in for a recording: binary bytes, including NUL
// and invalid UTF-8, with a marker a log scan can find.
var transcriptionAudio = append([]byte("OggS\x00\x02\xff\xfe AUDIO-MARKER-7f3a "), bytes.Repeat([]byte{0x00, 0x9c, 0xff}, 2048)...)

const transcriptionText = "TRANSCRIPT-MARKER-c41e the meeting starts at nine"

type transcriptionPart struct {
	name, value string
}

type transcriptionFile struct {
	field, filename, contentType string
	data                         []byte
}

func buildTranscriptionForm(t *testing.T, fields []transcriptionPart, files ...transcriptionFile) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, field := range fields {
		if errWrite := writer.WriteField(field.name, field.value); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	for _, file := range files {
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", multipart.FileContentDisposition(file.field, file.filename))
		header.Set("Content-Type", file.contentType)
		part, errCreate := writer.CreatePart(header)
		if errCreate != nil {
			t.Fatal(errCreate)
		}
		if _, errWrite := part.Write(file.data); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	if errClose := writer.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	return body.Bytes(), writer.FormDataContentType()
}

func webmFile() transcriptionFile {
	return transcriptionFile{field: "file", filename: "clip.webm", contentType: "audio/webm", data: transcriptionAudio}
}

type capturedUpload struct {
	path, authorization, accountID, contentType string
	body                                        []byte
}

// transcriptionUpstream records every call it receives and answers with respond.
type transcriptionUpstream struct {
	mu      sync.Mutex
	calls   []capturedUpload
	server  *httptest.Server
	respond func(w http.ResponseWriter, r *http.Request, call int)
}

func newTranscriptionUpstream(t *testing.T, respond func(w http.ResponseWriter, r *http.Request, call int)) *transcriptionUpstream {
	t.Helper()
	upstream := &transcriptionUpstream{respond: respond}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		upstream.mu.Lock()
		upstream.calls = append(upstream.calls, capturedUpload{
			path:          r.URL.Path,
			authorization: r.Header.Get("Authorization"),
			accountID:     r.Header.Get("Chatgpt-Account-Id"),
			contentType:   r.Header.Get("Content-Type"),
			body:          body,
		})
		call := len(upstream.calls)
		upstream.mu.Unlock()
		upstream.respond(w, r, call)
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func (u *transcriptionUpstream) captured() []capturedUpload {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]capturedUpload(nil), u.calls...)
}

func answerChatGPTTranscribe(w http.ResponseWriter, _ *http.Request, _ int) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"text":%q,"asset_pointer":"file-service://x","asset_ttl":3600,"asset_format":"webm"}`, transcriptionText)
}

func newTranscriptionServer(t *testing.T, requestLog bool) (*Server, string) {
	t.Helper()
	logsDir := t.TempDir()
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key"}}}
	cfg.RequestLog = requestLog
	server := newTestServerWithConfig(t, cfg, WithRequestLoggerFactory(func(cfg *proxyconfig.Config, configPath string) internallogging.RequestLogger {
		return internallogging.NewFileRequestLogger(cfg.RequestLog, logsDir, filepath.Dir(configPath), 10)
	}))
	server.handlers.AuthManager.SetRetryConfig(0, 0, 0)
	server.handlers.AuthManager.RegisterExecutor(executor.NewCodexExecutor(server.cfg))
	server.handlers.AuthManager.RegisterExecutor(executor.NewOpenAICompatExecutor("openai", server.cfg))
	return server, logsDir
}

func registerTranscriptionAuth(t *testing.T, server *Server, credential *auth.Auth, models ...string) {
	t.Helper()
	credential.Status = auth.StatusActive
	if _, errRegister := server.handlers.AuthManager.Register(context.Background(), credential); errRegister != nil {
		t.Fatalf("register %s: %v", credential.ID, errRegister)
	}
	infos := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		infos = append(infos, &registry.ModelInfo{ID: model})
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, credential.Provider, infos)
	server.handlers.AuthManager.RefreshSchedulerEntry(credential.ID)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
}

func chatGPTSignIn(t *testing.T, baseURL string) *auth.Auth {
	return &auth.Auth{
		ID:         "transcribe-" + strings.ReplaceAll(t.Name(), "/", "-"),
		Provider:   "codex",
		Attributes: map[string]string{"base_url": baseURL + "/backend-api/codex"},
		Metadata:   map[string]any{"access_token": "signin-token", "account_id": "account-123", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)},
	}
}

func postTranscription(t *testing.T, server *Server, body []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", contentType)
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, req)
	return recorder
}

type uploadPart struct {
	name, filename, contentType string
	data                        []byte
}

// readUploadParts returns every part of a multipart body the upstream received.
func readUploadParts(t *testing.T, call capturedUpload) []uploadPart {
	t.Helper()
	_, params, errParse := mime.ParseMediaType(call.contentType)
	if errParse != nil {
		t.Fatalf("upstream Content-Type %q: %v", call.contentType, errParse)
	}
	reader := multipart.NewReader(bytes.NewReader(call.body), params["boundary"])
	var parts []uploadPart
	for {
		part, errNext := reader.NextPart()
		if errNext == io.EOF {
			return parts
		}
		if errNext != nil {
			t.Fatal(errNext)
		}
		data, errRead := io.ReadAll(part)
		if errRead != nil {
			t.Fatal(errRead)
		}
		parts = append(parts, uploadPart{name: part.FormName(), filename: part.FileName(), contentType: part.Header.Get("Content-Type"), data: data})
	}
}

func TestAudioTranscriptionsChatGPTSendsOneFilePartAndMapsText(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	upstream := newTranscriptionUpstream(t, answerChatGPTTranscribe)
	registerTranscriptionAuth(t, server, chatGPTSignIn(t, upstream.server.URL), registry.CodexTranscribeModelID)

	body, contentType := buildTranscriptionForm(t, []transcriptionPart{
		{"model", registry.CodexTranscribeModelID}, {"prompt", "names"}, {"language", "en"}, {"response_format", "json"},
	}, webmFile())
	resp := postTranscription(t, server, body, contentType)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.Code, resp.Body.String())
	}
	if want := fmt.Sprintf(`{"text":%q}`, transcriptionText); resp.Body.String() != want {
		t.Fatalf("body = %s, want %s", resp.Body.String(), want)
	}
	calls := upstream.captured()
	if len(calls) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(calls))
	}
	call := calls[0]
	if call.path != "/backend-api/transcribe" {
		t.Fatalf("path = %q, want /backend-api/transcribe", call.path)
	}
	if call.authorization != "Bearer signin-token" || call.accountID != "account-123" {
		t.Fatalf("auth headers = %q / %q", call.authorization, call.accountID)
	}
	parts := readUploadParts(t, call)
	if len(parts) != 1 {
		t.Fatalf("upstream parts = %d, want only the file", len(parts))
	}
	part := parts[0]
	if part.name != "file" || part.filename != "clip.webm" || part.contentType != "audio/webm" {
		t.Fatalf("part = name %q file %q type %q", part.name, part.filename, part.contentType)
	}
	if !bytes.Equal(part.data, transcriptionAudio) {
		t.Fatal("upstream file bytes differ from the client's recording")
	}
}

func TestAudioTranscriptionsAPIKeyForwardsBodyByteForByte(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	const answer = `{"text":"hello","usage":{"type":"duration","seconds":12}}`
	upstream := newTranscriptionUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	})
	registerTranscriptionAuth(t, server, &auth.Auth{
		ID: "transcribe-apikey", Provider: "openai",
		Attributes: map[string]string{"base_url": upstream.server.URL + "/v1", "api_key": "sk-test"},
	}, "gpt-transcribe")

	body, contentType := buildTranscriptionForm(t, []transcriptionPart{
		{"model", "gpt-transcribe"}, {"keywords[]", "Kubernetes"}, {"prompt", "names"},
	}, transcriptionFile{field: "file", filename: "clip.m4a", contentType: "audio/mp4", data: transcriptionAudio})
	resp := postTranscription(t, server, body, contentType)

	if resp.Code != http.StatusOK || resp.Body.String() != answer {
		t.Fatalf("status = %d body = %s", resp.Code, resp.Body.String())
	}
	calls := upstream.captured()
	if len(calls) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(calls))
	}
	if calls[0].path != "/v1/audio/transcriptions" || calls[0].authorization != "Bearer sk-test" {
		t.Fatalf("path %q auth %q", calls[0].path, calls[0].authorization)
	}
	if calls[0].contentType != contentType || !bytes.Equal(calls[0].body, body) {
		t.Fatal("API-key route did not forward the multipart body byte for byte")
	}
}

func TestAudioTranscriptionsModelSelectsRoute(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	chatgpt := newTranscriptionUpstream(t, answerChatGPTTranscribe)
	apiKey := newTranscriptionUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		_, _ = io.WriteString(w, `{"text":"from api key"}`)
	})
	registerTranscriptionAuth(t, server, chatGPTSignIn(t, chatgpt.server.URL), registry.CodexTranscribeModelID)
	registerTranscriptionAuth(t, server, &auth.Auth{
		ID: "transcribe-route-apikey", Provider: "openai",
		Attributes: map[string]string{"base_url": apiKey.server.URL + "/v1", "api_key": "sk-test"},
	}, "gpt-transcribe")

	for _, tc := range []struct {
		model      string
		wantStatus int
		wantChat   int
		wantAPIKey int
	}{
		{model: registry.CodexTranscribeModelID, wantStatus: http.StatusOK, wantChat: 1},
		{model: "gpt-transcribe", wantStatus: http.StatusOK, wantChat: 1, wantAPIKey: 1},
		{model: "no-such-transcriber", wantStatus: http.StatusBadRequest, wantChat: 1, wantAPIKey: 1},
	} {
		body, contentType := buildTranscriptionForm(t, []transcriptionPart{{"model", tc.model}}, webmFile())
		resp := postTranscription(t, server, body, contentType)
		if resp.Code != tc.wantStatus {
			t.Fatalf("%s: status = %d, want %d: %s", tc.model, resp.Code, tc.wantStatus, resp.Body.String())
		}
		if got, gotKey := len(chatgpt.captured()), len(apiKey.captured()); got != tc.wantChat || gotKey != tc.wantAPIKey {
			t.Fatalf("%s: calls chatgpt=%d apikey=%d, want %d/%d", tc.model, got, gotKey, tc.wantChat, tc.wantAPIKey)
		}
	}

	// The transcription model is not a chat model.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"chatgpt-transcribe","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "/v1/audio/transcriptions") {
		t.Fatalf("chat with %s: status = %d body = %s", registry.CodexTranscribeModelID, recorder.Code, recorder.Body.String())
	}
	if len(chatgpt.captured()) != 1 {
		t.Fatal("a chat request reached the dictation route")
	}
}

func TestAudioTranscriptionsRefusalsSendNothingUpstream(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	upstream := newTranscriptionUpstream(t, answerChatGPTTranscribe)
	registerTranscriptionAuth(t, server, chatGPTSignIn(t, upstream.server.URL), registry.CodexTranscribeModelID)
	model := transcriptionPart{"model", registry.CodexTranscribeModelID}

	noFile, noFileType := buildTranscriptionForm(t, []transcriptionPart{model})
	noModel, noModelType := buildTranscriptionForm(t, nil, webmFile())
	badType, badTypeType := buildTranscriptionForm(t, []transcriptionPart{model}, transcriptionFile{field: "file", filename: "clip.flac", contentType: "audio/flac", data: transcriptionAudio})
	tooLarge, tooLargeType := buildTranscriptionForm(t, []transcriptionPart{model}, transcriptionFile{field: "file", filename: "long.wav", contentType: "audio/wav", data: make([]byte, 25<<20+1)})
	for _, tc := range []struct {
		name        string
		body        []byte
		contentType string
		want        int
	}{
		{"no file", noFile, noFileType, http.StatusBadRequest},
		{"no model", noModel, noModelType, http.StatusBadRequest},
		{"unsupported type", badType, badTypeType, http.StatusBadRequest},
		{"not multipart", []byte(`{"model":"chatgpt-transcribe"}`), "application/json", http.StatusBadRequest},
		{"file over 25 MB", tooLarge, tooLargeType, http.StatusRequestEntityTooLarge},
	} {
		resp := postTranscription(t, server, tc.body, tc.contentType)
		if resp.Code != tc.want || !strings.Contains(resp.Body.String(), "invalid_request_error") {
			t.Fatalf("%s: status = %d, want %d: %s", tc.name, resp.Code, tc.want, resp.Body.String())
		}
	}
	if calls := upstream.captured(); len(calls) != 0 {
		t.Fatalf("refused requests reached upstream %d times", len(calls))
	}
}

// rewriteTransport sends every request, including the OAuth refresh to
// auth.openai.com, to the local stand-in.
type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (t rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	local := req.Clone(req.Context())
	local.URL.Scheme, local.URL.Host = t.target.Scheme, t.target.Host
	return t.base.RoundTrip(local)
}

func TestAudioTranscriptionsUnauthorizedRefreshesTheSignIn(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	var refreshes atomic.Int32
	upstream := newTranscriptionUpstream(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/oauth/token":
			refreshes.Add(1)
			_, _ = io.WriteString(w, `{"access_token":"refreshed-token","refresh_token":"next-refresh","expires_in":86400}`)
		case r.Header.Get("Authorization") != "Bearer refreshed-token":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"token expired"}}`)
		default:
			answerChatGPTTranscribe(w, r, 0)
		}
	})
	target, _ := url.Parse(upstream.server.URL)
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	original := http.DefaultTransport
	http.DefaultTransport = rewriteTransport{target: target, base: transport}
	t.Cleanup(func() { http.DefaultTransport = original })

	credential := chatGPTSignIn(t, upstream.server.URL)
	credential.Metadata["refresh_token"] = "refresh-1"
	registerTranscriptionAuth(t, server, credential, registry.CodexTranscribeModelID)

	body, contentType := buildTranscriptionForm(t, []transcriptionPart{{"model", registry.CodexTranscribeModelID}}, webmFile())
	resp := postTranscription(t, server, body, contentType)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.Code, resp.Body.String())
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes = %d, want 1", refreshes.Load())
	}
	updated, _ := server.handlers.AuthManager.GetByID(credential.ID)
	if token, _ := updated.Metadata["access_token"].(string); token != "refreshed-token" {
		t.Fatalf("access_token after 401 = %q, want the refreshed token", token)
	}
}

func TestAudioTranscriptionsRateLimitCoolsDownAndPassesRetryAfter(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	upstream := newTranscriptionUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down"}}`)
	})
	credential := chatGPTSignIn(t, upstream.server.URL)
	registerTranscriptionAuth(t, server, credential, registry.CodexTranscribeModelID)

	body, contentType := buildTranscriptionForm(t, []transcriptionPart{{"model", registry.CodexTranscribeModelID}}, webmFile())
	resp := postTranscription(t, server, body, contentType)
	if resp.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d: %s", resp.Code, resp.Body.String())
	}
	if resp.Header().Get("Retry-After") == "" {
		t.Fatal("Retry-After was not passed to the client")
	}
	updated, _ := server.handlers.AuthManager.GetByID(credential.ID)
	state := updated.ModelStates[registry.CodexTranscribeModelID]
	if state == nil || !state.NextRetryAfter.After(time.Now().Add(time.Minute)) {
		t.Fatalf("model state after 429 = %+v, want a cooldown near Retry-After", state)
	}

	// The cooling account is not called again until it recovers.
	resp = postTranscription(t, server, body, contentType)
	if resp.Code != http.StatusTooManyRequests || len(upstream.captured()) != 1 {
		t.Fatalf("second call: status = %d, upstream calls = %d", resp.Code, len(upstream.captured()))
	}
}

func TestAudioTranscriptionsLeaveTheAccountsProxy(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	var proxied atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Store(r.URL.String())
		_, _ = io.Copy(io.Discard, r.Body)
		answerChatGPTTranscribe(w, r, 0)
	}))
	t.Cleanup(proxy.Close)
	credential := chatGPTSignIn(t, "http://transcribe.upstream.invalid")
	credential.ProxyURL = proxy.URL
	registerTranscriptionAuth(t, server, credential, registry.CodexTranscribeModelID)

	body, contentType := buildTranscriptionForm(t, []transcriptionPart{{"model", registry.CodexTranscribeModelID}}, webmFile())
	resp := postTranscription(t, server, body, contentType)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.Code, resp.Body.String())
	}
	if got, _ := proxied.Load().(string); got != "http://transcribe.upstream.invalid/backend-api/transcribe" {
		t.Fatalf("proxy saw %q, want the dictation URL", got)
	}
}

func TestAudioTranscriptionsKeepAudioAndTextOutOfLogs(t *testing.T) {
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	previousLevel := log.GetLevel()
	log.SetLevel(log.TraceLevel)
	t.Cleanup(func() { log.SetLevel(previousLevel) })

	for _, requestLog := range []bool{true, false} {
		server, logsDir := newTranscriptionServer(t, requestLog)
		upstream := newTranscriptionUpstream(t, func(w http.ResponseWriter, r *http.Request, call int) {
			if call%2 == 0 {
				// A failure makes the error-only log write a file while request logging is off.
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"bad audio"}}`)
				return
			}
			answerChatGPTTranscribe(w, r, call)
		})
		registerTranscriptionAuth(t, server, chatGPTSignIn(t, upstream.server.URL), registry.CodexTranscribeModelID)
		registerTranscriptionAuth(t, server, &auth.Auth{
			ID: "transcribe-logs-apikey", Provider: "openai",
			Attributes: map[string]string{"base_url": upstream.server.URL + "/v1", "api_key": "sk-test"},
		}, "gpt-transcribe")
		for _, model := range []string{registry.CodexTranscribeModelID, "gpt-transcribe"} {
			body, contentType := buildTranscriptionForm(t, []transcriptionPart{{"model", model}}, webmFile())
			if resp := postTranscription(t, server, body, contentType); resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), transcriptionText) {
				t.Fatalf("request log %v, %s: status = %d body = %s", requestLog, model, resp.Code, resp.Body.String())
			}
			if resp := postTranscription(t, server, body, contentType); resp.Code != http.StatusBadRequest {
				t.Fatalf("request log %v, %s: failing call status = %d", requestLog, model, resp.Code)
			}
		}
		if calls := len(upstream.captured()); calls != 4 {
			t.Fatalf("request log %v: upstream calls = %d, want 4", requestLog, calls)
		}

		files := 0
		errWalk := filepath.Walk(logsDir, func(path string, info os.FileInfo, errInfo error) error {
			if errInfo != nil || info.IsDir() {
				return errInfo
			}
			files++
			data, errRead := os.ReadFile(path)
			if errRead != nil {
				return errRead
			}
			if bytes.Contains(data, []byte("AUDIO-MARKER-7f3a")) || bytes.Contains(data, []byte("TRANSCRIPT-MARKER-c41e")) {
				t.Errorf("request log %v: %s holds the audio or the transcript", requestLog, filepath.Base(path))
			}
			if !bytes.Contains(data, []byte("[audio omitted: audio/webm")) {
				t.Errorf("request log %v: %s lacks the audio type and size", requestLog, filepath.Base(path))
			}
			return nil
		})
		if errWalk != nil {
			t.Fatal(errWalk)
		}
		if files == 0 {
			t.Fatalf("request log %v: no log file was written, so the check proved nothing", requestLog)
		}
	}
	for _, entry := range hook.AllEntries() {
		line, _ := entry.String()
		if strings.Contains(line, "AUDIO-MARKER-7f3a") || strings.Contains(line, "TRANSCRIPT-MARKER-c41e") {
			t.Fatalf("application log holds the audio or the transcript: %s", line)
		}
	}
}

func TestAudioTranscriptionsModelListedOnlyWithASignIn(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	listed := func() bool {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer test-key")
		recorder := httptest.NewRecorder()
		server.engine.ServeHTTP(recorder, req)
		for _, model := range ojson.GetBytes(recorder.Body.Bytes(), "data").Array() {
			if model.Get("id").String() == registry.CodexTranscribeModelID {
				return true
			}
		}
		return false
	}
	if listed() {
		t.Fatal("listed with no ChatGPT sign-in connected")
	}
	const authID = "transcribe-models-signin"
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", registry.GetCodexPlusModels())
	if !listed() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
		t.Fatal("not listed while a ChatGPT sign-in is connected")
	}
	registry.GetGlobalRegistry().UnregisterClient(authID)
	if listed() {
		t.Fatal("still listed after the sign-in disconnected")
	}
}

type transcriptionUsageCapture struct {
	authID  string
	records chan coreusage.Record
}

func (p *transcriptionUsageCapture) HandleUsage(_ context.Context, record coreusage.Record) {
	if record.AuthID != p.authID {
		return
	}
	select {
	case p.records <- record:
	default:
	}
}

func TestAudioTranscriptionsCountOneRequestPerAccount(t *testing.T) {
	server, _ := newTranscriptionServer(t, false)
	upstream := newTranscriptionUpstream(t, answerChatGPTTranscribe)
	credential := chatGPTSignIn(t, upstream.server.URL)
	registerTranscriptionAuth(t, server, credential, registry.CodexTranscribeModelID)
	capture := &transcriptionUsageCapture{authID: credential.ID, records: make(chan coreusage.Record, 4)}
	coreusage.RegisterNamedPlugin("transcription-usage-test", capture)
	t.Cleanup(func() { coreusage.RegisterNamedPlugin("transcription-usage-test", noopHomeUnauthorizedUsagePlugin{}) })

	body, contentType := buildTranscriptionForm(t, []transcriptionPart{{"model", registry.CodexTranscribeModelID}}, webmFile())
	if resp := postTranscription(t, server, body, contentType); resp.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.Code, resp.Body.String())
	}
	select {
	case record := <-capture.records:
		if record.Provider != "codex" || record.Model != registry.CodexTranscribeModelID || record.Failed {
			t.Fatalf("usage record = provider %q model %q failed %v", record.Provider, record.Model, record.Failed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no usage record for the transcription")
	}
	select {
	case extra := <-capture.records:
		t.Fatalf("a second usage record was published: %+v", extra)
	default:
	}
}

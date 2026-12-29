package management

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type flowHarness struct {
	handler *Handler
	t       *testing.T
	router  *gin.Engine
	authDir string
	logs    *bytes.Buffer

	realTime time.Time
}

func newFlowHarness(t *testing.T, existing map[string]map[string]any) *flowHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
	h.tokenStore = sdkAuth.NewFileTokenStore()
	for name, metadata := range existing {
		data, errMarshal := json.Marshal(metadata)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		path := filepath.Join(authDir, name)
		if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		if errRegister := h.registerAuthFromFileWithID(context.Background(), path, nil, name); errRegister != nil {
			t.Fatal(errRegister)
		}
	}

	router := gin.New()
	router.GET("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.POST("/v8/management/oauth/callback", h.PostOAuthCallbackV8)
	router.GET("/v8/management/oauth/status", h.GetAuthStatus)
	router.DELETE("/v8/management/oauth/session", h.CancelAuthSession)
	router.POST("/v8/management/oauth/import", h.ImportOAuthV8)
	router.GET("/v8/management/credentials", func(c *gin.Context) { c.Set(ConfigV8ContextKey, true) }, h.ListAuthFiles)
	router.GET("/v0/management/auth-files", h.ListAuthFiles)
	router.GET("/v0/management/codex-auth-url", h.RequestCodexToken)
	router.GET("/v0/management/anthropic-auth-url", h.RequestAnthropicToken)
	router.GET("/v0/management/antigravity-auth-url", h.RequestAntigravityToken)
	router.POST("/v0/management/oauth-callback", h.PostOAuthCallback)

	logs := &bytes.Buffer{}
	previousLevel := log.GetLevel()
	log.SetOutput(logs)
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetLevel(previousLevel)
	})
	return &flowHarness{handler: h, t: t, router: router, authDir: authDir, logs: logs, realTime: time.Now().Round(0)}
}

// enterBubble moves the bubble's clock, which starts in 2000, to the real time.
// The session store is shared by the whole package, so a goroutine another test
// left running would otherwise purge this test's sessions as long expired.
func (f *flowHarness) enterBubble(t *testing.T) {
	f.t = t
	time.Sleep(time.Until(f.realTime))
}

func (f *flowHarness) do(method, path, body string) (int, map[string]any) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		f.t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
	}
	return rec.Code, payload
}

// start begins a sign-in and returns its state and response.
func (f *flowHarness) start(method, path, body string) (string, map[string]any) {
	f.t.Helper()
	code, payload := f.do(method, path, body)
	state, _ := payload["state"].(string)
	if code != http.StatusOK || state == "" {
		f.t.Fatalf("start failed (%d): %v", code, payload)
	}
	f.t.Cleanup(func() { CancelOAuthSession(state) })
	return state, payload
}

func (f *flowHarness) status(state string) map[string]any {
	f.t.Helper()
	synctest.Wait()
	_, payload := f.do(http.MethodGet, "/v8/management/oauth/status?state="+state, "")
	return payload
}

func (f *flowHarness) requireStatus(state, status, errorCode string) {
	f.t.Helper()
	got := f.status(state)
	code, _ := got["error_code"].(string)
	if got["status"] != status || code != errorCode {
		f.t.Fatalf("status = %v, want %q with code %q", got, status, errorCode)
	}
}

func (f *flowHarness) saved() map[string]map[string]any {
	f.t.Helper()
	files, errGlob := filepath.Glob(filepath.Join(f.authDir, "*.json"))
	if errGlob != nil {
		f.t.Fatal(errGlob)
	}
	out := make(map[string]map[string]any)
	for _, file := range files {
		data, errRead := os.ReadFile(file)
		if errRead != nil {
			f.t.Fatal(errRead)
		}
		var metadata map[string]any
		if err := json.Unmarshal(data, &metadata); err != nil {
			f.t.Fatal(err)
		}
		out[filepath.Base(file)] = metadata
	}
	return out
}

func (f *flowHarness) requireNoneSaved() {
	f.t.Helper()
	if saved := f.saved(); len(saved) != 0 {
		f.t.Fatalf("a credential was saved: %v", slices.Collect(maps.Keys(saved)))
	}
}

func (f *flowHarness) requireNotLogged(secrets ...string) {
	f.t.Helper()
	for _, secret := range secrets {
		if strings.Contains(f.logs.String(), secret) {
			f.t.Fatalf("log contains %q:\n%s", secret, f.logs)
		}
	}
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

type pollAnswer struct {
	status int
	body   string
}

var (
	devicePending  = pollAnswer{403, `{"error":{"message":"Device authorization is pending. Please try again.","code":"deviceauth_authorization_pending"}}`}
	deviceApproved = pollAnswer{200, `{"authorization_code":"auth-code-fixture","code_verifier":"verifier-fixture","code_challenge":"challenge-fixture"}`}
)

// fakeCodexDevice serves the device endpoints. The last answer repeats.
type fakeCodexDevice struct {
	mu       sync.Mutex
	usercode pollAnswer
	answers  []pollAnswer
	polledAt []time.Time
	proxyURL string
}

func installFakeCodexDevice(t *testing.T, answers ...pollAnswer) *fakeCodexDevice {
	t.Helper()
	fake := &fakeCodexDevice{
		usercode: pollAnswer{200, `{"device_auth_id":"device-auth-fixture","user_code":"USER-CODE","interval":"5"}`},
		answers:  answers,
	}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		switch req.URL.String() {
		case "https://auth.openai.com/api/accounts/deviceauth/usercode":
			return jsonResponse(fake.usercode.status, fake.usercode.body), nil
		case "https://auth.openai.com/api/accounts/deviceauth/token":
			answer := fake.answers[min(len(fake.polledAt), len(fake.answers)-1)]
			fake.polledAt = append(fake.polledAt, time.Now())
			return jsonResponse(answer.status, answer.body), nil
		case codex.TokenURL:
			return jsonResponse(200, fmt.Sprintf(`{"access_token":"access-fixture","refresh_token":"refresh-fixture","id_token":%q,"expires_in":3600}`, makeOAuthTestJWT("plus"))), nil
		}
		return nil, fmt.Errorf("unexpected request: %s", req.URL)
	})}
	originalDevice, originalBrowser := newCodexDeviceHTTPClient, newCodexOAuthService
	newCodexDeviceHTTPClient = func(cfg *config.Config) *http.Client {
		fake.proxyURL = cfg.ProxyURL
		return client
	}
	newCodexOAuthService = func(cfg *config.Config) codexOAuthService {
		service := codex.NewCodexAuth(cfg)
		service.SetHTTPClient(client)
		return service
	}
	t.Cleanup(func() { newCodexDeviceHTTPClient, newCodexOAuthService = originalDevice, originalBrowser })
	return fake
}

const codexDeviceStart = "/v8/management/oauth/auth-url?provider=codex&flow=device"

func TestCodexDeviceLoginOutcomes(t *testing.T) {
	forbidden := `{"error":{"message":"Please contact your workspace admin to enable device code authentication"}}`
	tests := []struct {
		name       string
		answers    []pollAnswer
		wait       time.Duration
		wantStatus string
		wantCode   string
		wantPolls  []time.Duration
	}{
		{"approved at once", []pollAnswer{deviceApproved}, time.Second, "ok", "", []time.Duration{0}},
		{"approved after waiting", []pollAnswer{devicePending, {404, `{}`}, deviceApproved}, 11 * time.Second, "ok", "", []time.Duration{0, 5 * time.Second, 10 * time.Second}},
		{"still waiting", []pollAnswer{devicePending}, 14*time.Minute + 59*time.Second, "wait", "", nil},
		{"slow down", []pollAnswer{devicePending, {400, `{"error":"slow_down"}`}, {429, ``}, deviceApproved}, 31 * time.Second, "ok", "", []time.Duration{0, 5 * time.Second, 15 * time.Second, 30 * time.Second}},
		{"denied", []pollAnswer{{403, `{"error":"access_denied"}`}}, time.Second, "error", "access_denied", nil},
		{"expired by the service", []pollAnswer{{400, `{"error":{"code":"expired_token"}}`}}, time.Second, "error", "expired", nil},
		{"never approved", []pollAnswer{devicePending}, 15*time.Minute + time.Second, "error", "expired", nil},
		{"turned off for the account", []pollAnswer{{403, forbidden}}, time.Second, "error", "device_login_not_allowed", nil},
		{"service failure", []pollAnswer{{500, `secret-upstream-detail`}}, time.Second, "error", "login_failed", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := installFakeCodexDevice(t, tt.answers...)
			f := newFlowHarness(t, nil)
			synctest.Test(t, func(t *testing.T) {
				f.enterBubble(t)
				began := time.Now()
				state, login := f.start(http.MethodGet, codexDeviceStart, "")
				if login["flow"] != "device" || login["url"] != "https://auth.openai.com/codex/device" || login["user_code"] != "USER-CODE" || login["expires_in"] != float64(900) {
					t.Fatalf("unexpected login response: %v", login)
				}
				if strings.Contains(fmt.Sprint(login), "device-auth-fixture") {
					t.Fatalf("login response exposes the device authorization ID: %v", login)
				}
				time.Sleep(tt.wait)
				f.requireStatus(state, tt.wantStatus, tt.wantCode)
				if tt.wantStatus != "ok" {
					f.requireNoneSaved()
				}
				for i, want := range tt.wantPolls {
					if got := fake.polledAt[i].Sub(began); got != want {
						t.Fatalf("poll %d at %s, want %s", i, got, want)
					}
				}
				CancelOAuthSession(state)
				time.Sleep(3 * time.Second)
				synctest.Wait()
			})
			f.requireNotLogged("USER-CODE", "device-auth-fixture", "auth-code-fixture", "verifier-fixture", "access-fixture", "refresh-fixture", "secret-upstream-detail")
		})
	}
}

func TestCodexDeviceLoginStartFailures(t *testing.T) {
	for _, tt := range []struct {
		name     string
		usercode pollAnswer
		wantCode string
	}{
		{"not enabled", pollAnswer{404, `{}`}, "device_login_not_allowed"},
		{"not enabled for the account", pollAnswer{400, `{"error":{"message":"Enable device code authorization"}}`}, "device_login_not_allowed"},
		{"service failure", pollAnswer{503, `secret-upstream-detail`}, "login_failed"},
		{"missing fields", pollAnswer{200, `{}`}, "login_failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := installFakeCodexDevice(t, devicePending)
			fake.usercode = tt.usercode
			f := newFlowHarness(t, nil)
			code, payload := f.do(http.MethodGet, codexDeviceStart, "")
			if code != http.StatusBadGateway || payload["error_code"] != tt.wantCode || payload["state"] != nil {
				t.Fatalf("start = %d %v", code, payload)
			}
			f.requireNotLogged("secret-upstream-detail")
		})
	}
}

func TestCodexDeviceLoginCancelAndRestart(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(*flowHarness, string)
	}{
		{"cancelled", func(f *flowHarness, state string) {
			if _, payload := f.do(http.MethodDelete, "/v8/management/oauth/session?state="+state, ""); payload["cancelled"] != true {
				f.t.Fatalf("cancel = %v", payload)
			}
		}},
		// Sessions live in memory, so a restarted server knows nothing about them.
		{"restarted", func(_ *flowHarness, state string) {
			oauthSessions.mu.Lock()
			delete(oauthSessions.sessions, state)
			oauthSessions.mu.Unlock()
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			installFakeCodexDevice(t, devicePending, devicePending, deviceApproved)
			f := newFlowHarness(t, nil)
			synctest.Test(t, func(t *testing.T) {
				f.enterBubble(t)
				state, _ := f.start(http.MethodGet, codexDeviceStart, "")
				time.Sleep(time.Second)
				f.requireStatus(state, "wait", "")
				tt.stop(f, state)
				time.Sleep(time.Minute)
				if got := f.status(state); got["status"] != "error" || got["error"] != "unknown or expired state" {
					t.Fatalf("status = %v", got)
				}
				f.requireNoneSaved()
			})
		})
	}
}

// A device sign-in and a browser sign-in of one account must store the same credential.
func TestCodexDeviceLoginStoresTheBrowserCredential(t *testing.T) {
	installFakeCodexDevice(t, deviceApproved)
	results := make(map[string]map[string]map[string]any)
	for _, path := range []string{
		"/v0/management/codex-auth-url", "/v0/management/codex-auth-url?flow=device",
		"/v8/management/oauth/auth-url?provider=codex", codexDeviceStart,
	} {
		f := newFlowHarness(t, nil)
		synctest.Test(t, func(t *testing.T) {
			f.enterBubble(t)
			state, login := f.start(http.MethodGet, path, "")
			if !strings.Contains(path, "flow=") {
				if len(login) != 3 || !strings.Contains(fmt.Sprint(login["url"]), url.QueryEscape(codex.RedirectURI)) {
					t.Fatalf("browser response changed: %v", login)
				}
				if code, payload := f.do(http.MethodPost, "/v8/management/oauth/callback", `{"state":"`+state+`","code":"browser-code"}`); code != http.StatusOK {
					t.Fatalf("callback = %d %v", code, payload)
				}
			}
			time.Sleep(3 * time.Second)
			f.requireStatus(state, "ok", "")
			results[path] = f.saved()
		})
	}
	want := results["/v0/management/codex-auth-url"]
	if len(want) != 1 {
		t.Fatalf("browser sign-in saved %v", want)
	}
	for path, saved := range results {
		for name, metadata := range saved {
			if metadata["refresh_token"] != "refresh-fixture" || metadata["account_id"] != "acc-oauth-test" {
				t.Fatalf("%s stored %v", path, metadata)
			}
			delete(metadata, "expired")
			delete(metadata, "last_refresh")
			delete(want[name], "expired")
			delete(want[name], "last_refresh")
		}
		if !reflect.DeepEqual(saved, want) {
			t.Fatalf("%s stored\n%v\nwant\n%v", path, saved, want)
		}
	}
}

func TestCodexDeviceLoginRefusesABrowserCallback(t *testing.T) {
	installFakeCodexDevice(t, devicePending)
	f := newFlowHarness(t, nil)
	synctest.Test(t, func(t *testing.T) {
		f.enterBubble(t)
		state, _ := f.start(http.MethodGet, codexDeviceStart, "")
		if code, payload := f.do(http.MethodPost, "/v8/management/oauth/callback", `{"provider":"codex","state":"`+state+`","code":"x"}`); code != http.StatusConflict {
			t.Fatalf("callback = %d %v", code, payload)
		}
		f.requireStatus(state, "wait", "")
		CancelOAuthSession(state)
		time.Sleep(3 * time.Second)
	})
}

func TestCodexDeviceLoginUsesTheSessionProxy(t *testing.T) {
	var hits atomic.Int32
	proxy := startForwardHTTPProxy(t, &hits, "Basic never-matches", false)
	defer proxy.Close()
	proxyURL := strings.Replace(proxy.URL, "http://", "http://user:proxy-secret@", 1)
	f := newFlowHarness(t, nil)
	code, payload := f.do(http.MethodPost, "/v8/management/oauth/auth-url", `{"provider":"codex","flow":"device","proxy_url":"`+proxyURL+`"}`)
	if code != http.StatusBadGateway || hits.Load() == 0 || strings.Contains(fmt.Sprint(payload), "proxy-secret") {
		t.Fatalf("start = %d %v after %d proxy requests", code, payload, hits.Load())
	}
	f.requireNotLogged("proxy-secret")
}

func newProxyURLForTest() string { return "http://user:proxy-secret@127.0.0.1:9" }

func TestOAuthFlowRejectsUnknownFlow(t *testing.T) {
	f := newFlowHarness(t, nil)
	for _, request := range [][3]string{
		{http.MethodGet, "/v8/management/oauth/auth-url?provider=codex&flow=devcie", ""},
		{http.MethodPost, "/v8/management/oauth/auth-url", `{"provider":"codex","flow":true}`},
		{http.MethodGet, "/v8/management/oauth/auth-url?provider=claude&flow=device", ""},
		{http.MethodGet, "/v0/management/antigravity-auth-url?flow=device", ""},
	} {
		if code, payload := f.do(request[0], request[1], request[2]); code != http.StatusBadRequest || payload["error"] != "invalid flow" {
			t.Fatalf("%v = %d %v", request, code, payload)
		}
	}
}

// fakeManualProvider answers the code exchange for Claude and Antigravity.
type fakeManualProvider struct {
	mu           sync.Mutex
	accept       string
	redirectURIs []string
	proxyURLs    []string

	client         *http.Client
	googleExchange url.Values
	accountTracks  []string

	// claudeLoginEnd is an optional field of Claude's token answer.
	claudeLoginEnd string
}

func (p *fakeManualProvider) exchange(code, redirectURI string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.redirectURIs = append(p.redirectURIs, redirectURI)
	return code == p.accept
}

// googleToken answers Google's token endpoint. As there, a refresh token only works for
// the client that it was issued to, and the unified client's first token is narrow.
func (p *fakeManualProvider) googleToken(req *http.Request) (*http.Response, error) {
	if err := req.ParseForm(); err != nil {
		return nil, err
	}
	form := req.PostForm
	secrets := map[string]string{antigravity.ClientID: antigravity.ClientSecret, antigravity.UnifiedClientID: antigravity.UnifiedClientSecret}
	client := form.Get("client_id")
	if secrets[client] == "" || secrets[client] != form.Get("client_secret") {
		return jsonResponse(401, `{"error":"invalid_client"}`), nil
	}
	scope := strings.Join(antigravity.Scopes, " ")
	if form.Get("grant_type") == "refresh_token" {
		if form.Get("refresh_token") != "refresh-for-"+client {
			return jsonResponse(401, `{"error":"unauthorized_client"}`), nil
		}
		return jsonResponse(200, `{"access_token":"refreshed","expires_in":3600,"token_type":"Bearer","scope":"`+scope+`"}`), nil
	}
	if !p.exchange(form.Get("code"), form.Get("redirect_uri")) {
		return jsonResponse(400, `{"error":"invalid_grant","error_description":"Malformed auth code."}`), nil
	}
	p.mu.Lock()
	p.googleExchange = form
	p.mu.Unlock()
	if client == antigravity.UnifiedClientID {
		scope = antigravity.FlexibleAPIScope
	}
	return jsonResponse(200, `{"access_token":"first","refresh_token":"refresh-for-`+client+`","expires_in":3600,"token_type":"Bearer","scope":"`+scope+`"}`), nil
}

func installFakeManualProvider(t *testing.T) *fakeManualProvider {
	t.Helper()
	provider := &fakeManualProvider{accept: "good-code"}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case claude.TokenURL:
			var fields map[string]string
			if err := json.NewDecoder(req.Body).Decode(&fields); err != nil {
				return nil, err
			}
			if !provider.exchange(fields["code"], fields["redirect_uri"]) {
				return jsonResponse(400, `{"error":"invalid_grant","error_description":"Invalid 'code' in request."}`), nil
			}
			return jsonResponse(200, `{"access_token":"sk-ant-oat01-fake-access","refresh_token":"fake-refresh","expires_in":28800,`+provider.claudeLoginEnd+`"organization":{"uuid":"org-1"},"account":{"uuid":"account-1","email_address":"user@example.test"}}`), nil
		case claude.ProfileURL:
			return jsonResponse(200, `{"account":{"uuid":"account-1","email":"user@example.test"},"organization":{"uuid":"org-1"}}`), nil
		case claude.RolesURL:
			return jsonResponse(200, `{}`), nil
		case antigravity.TokenEndpoint:
			return provider.googleToken(req)
		case antigravity.UserInfoEndpoint:
			return jsonResponse(200, `{"id":"10001","email":"user@example.test","verified_email":true}`), nil
		}
		if strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
			provider.mu.Lock()
			provider.accountTracks = append(provider.accountTracks, req.Header.Get(antigravity.AccountTrackHeader))
			provider.mu.Unlock()
			return jsonResponse(200, `{"cloudaicompanionProject":"fake-project","currentTier":{"id":"standard-tier"}}`), nil
		}
		return nil, fmt.Errorf("unexpected request: %s", req.URL)
	})}
	provider.client = client
	originalClaude, originalAntigravity := newClaudeOAuthService, newAntigravityOAuthService
	newClaudeOAuthService = func(cfg *config.Config, proxyURL string) claudeOAuthService {
		provider.proxyURLs = append(provider.proxyURLs, proxyURL)
		service := claude.NewClaudeAuthWithProxyURL(cfg, "")
		service.SetHTTPClient(client)
		return service
	}
	newAntigravityOAuthService = func(cfg *config.Config) antigravityOAuthService {
		provider.proxyURLs = append(provider.proxyURLs, cfg.ProxyURL)
		return antigravity.NewAntigravityAuth(cfg, client)
	}
	t.Cleanup(func() { newClaudeOAuthService, newAntigravityOAuthService = originalClaude, originalAntigravity })
	return provider
}

var manualProviders = []struct{ name, start, startV0, redirect string }{
	{"claude", "/v8/management/oauth/auth-url?provider=claude", "/v0/management/anthropic-auth-url", "https://platform.claude.com/oauth/code/callback"},
	{"antigravity", "/v8/management/oauth/auth-url?provider=antigravity", "/v0/management/antigravity-auth-url", "https://antigravity.google/oauth-callback"},
}

const manualFlow = "oauth-code-manual"

func callbackBody(state, code string) string {
	body, _ := json.Marshal(map[string]string{"state": state, "code": code})
	return string(body)
}

func TestManualCodeLogin(t *testing.T) {
	forms := map[string]func(state string) string{
		"bare code":        func(state string) string { return callbackBody(state, "good-code") },
		"wrapped code":     func(state string) string { return callbackBody(state, " good-\n code ") },
		"code#state":       func(state string) string { return callbackBody(state, "good-code#"+state) },
		"code#state alone": func(state string) string { return callbackBody("", "good-code#"+state) },
		"hosted page address": func(state string) string {
			return `{"redirect_url":"https://provider.example/cb?code=good-code&state=` + state + `"}`
		},
	}
	for _, provider := range manualProviders {
		for form, body := range forms {
			for _, version := range []string{"v8", "v0"} {
				t.Run(provider.name+"/"+form+"/"+version, func(t *testing.T) {
					fake := installFakeManualProvider(t)
					f := newFlowHarness(t, nil)
					start, callback := provider.start+"&flow="+manualFlow, "/v8/management/oauth/callback"
					if version == "v0" {
						start, callback = provider.startV0+"?flow="+manualFlow, "/v0/management/oauth-callback"
					}
					synctest.Test(t, func(t *testing.T) {
						f.enterBubble(t)
						// is_webui must not open a localhost listener for this flow.
						state, login := f.start(http.MethodGet, start+"&is_webui=true", "")
						authURL, errParse := url.Parse(fmt.Sprint(login["url"]))
						if errParse != nil || authURL.Query().Get("redirect_uri") != provider.redirect || authURL.Query().Get("state") != state || authURL.Query().Get("code_challenge") == "" {
							t.Fatalf("authorization URL = %v", login["url"])
						}
						if login["flow"] != manualFlow || login["expires_in"] != float64(900) {
							t.Fatalf("login response = %v", login)
						}
						// The wait is longer than the five minutes of the default flow.
						time.Sleep(14 * time.Minute)
						f.requireStatus(state, "wait", "")
						if code, payload := f.do(http.MethodPost, callback, body(state)); code != http.StatusOK {
							t.Fatalf("callback = %d %v", code, payload)
						}
						if code, payload := f.do(http.MethodPost, callback, body(state)); code != http.StatusConflict || payload["error_code"] != "code_already_used" {
							t.Fatalf("second callback = %d %v", code, payload)
						}
						time.Sleep(time.Second)
						f.requireStatus(state, "ok", "")
						if code, payload := f.do(http.MethodPost, callback, body(state)); code != http.StatusConflict || payload["error_code"] != "code_already_used" {
							t.Fatalf("callback after success = %d %v", code, payload)
						}
						if len(f.saved()) != 1 || !slices.Equal(fake.redirectURIs, []string{provider.redirect}) {
							t.Fatalf("saved %d credentials with redirects %v", len(f.saved()), fake.redirectURIs)
						}
					})
				})
			}
		}
	}
}

// The authorization page, the exchange, the saved credential and its later refreshes
// must all belong to one Google client.
func TestManualCodeLoginGoogleClient(t *testing.T) {
	const local, hosted = "http://localhost:51121/oauth-callback", "https://antigravity.google/oauth-callback"
	const startV8, startV0 = "/v8/management/oauth/auth-url?provider=antigravity", "/v0/management/antigravity-auth-url"
	for _, tt := range []struct {
		name, start, callback, redirect string
		unified                         bool
	}{
		{"v8 callback", startV8, "/v8/management/oauth/callback", local, true},
		{"v8 manual code", startV8 + "&flow=" + manualFlow, "/v8/management/oauth/callback", hosted, true},
		{"v0 manual code", startV0 + "?flow=" + manualFlow, "/v0/management/oauth-callback", hosted, true},
		{"v0 callback", startV0, "/v0/management/oauth-callback", local, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := installFakeManualProvider(t)
			f := newFlowHarness(t, nil)
			clientID, scope, oauthClient, accountTrack := antigravity.ClientID, strings.Join(antigravity.Scopes, " "), any(nil), ""
			if tt.unified {
				clientID, scope, oauthClient, accountTrack = antigravity.UnifiedClientID, antigravity.FlexibleAPIScope, "unified", "consumer"
			}
			synctest.Test(t, func(t *testing.T) {
				f.enterBubble(t)
				state, login := f.start(http.MethodGet, tt.start, "")
				authURL, errParse := url.Parse(fmt.Sprint(login["url"]))
				if errParse != nil {
					t.Fatal(errParse)
				}
				query := authURL.Query()
				if query.Get("client_id") != clientID || query.Get("scope") != scope || query.Get("redirect_uri") != tt.redirect {
					t.Fatalf("authorization URL = %v", authURL)
				}
				if code, payload := f.do(http.MethodPost, tt.callback, `{"provider":"antigravity","state":"`+state+`","code":"good-code"}`); code != http.StatusOK {
					t.Fatalf("callback = %d %v", code, payload)
				}
				time.Sleep(time.Second)
				f.requireStatus(state, "ok", "")
				challenge := ""
				if verifier := fake.googleExchange.Get("code_verifier"); verifier != "" {
					digest := sha256.Sum256([]byte(verifier))
					challenge = base64.RawURLEncoding.EncodeToString(digest[:])
				}
				if query.Get("code_challenge") != challenge || (challenge != "") != tt.unified {
					t.Fatalf("challenge %q does not belong to the exchange", query.Get("code_challenge"))
				}
				if fake.googleExchange.Get("client_id") != clientID || fake.googleExchange.Get("redirect_uri") != tt.redirect {
					t.Fatalf("exchange = %v", fake.googleExchange)
				}
			})
			if len(fake.accountTracks) == 0 || slices.ContainsFunc(fake.accountTracks, func(track string) bool { return track != accountTrack }) {
				t.Fatalf("account tracks = %q, want %q", fake.accountTracks, accountTrack)
			}
			saved := f.saved()
			if len(saved) != 1 {
				t.Fatalf("saved %d credentials", len(saved))
			}
			for name, metadata := range saved {
				if metadata["oauth_client"] != oauthClient {
					t.Fatalf("oauth_client = %v, want %v", metadata["oauth_client"], oauthClient)
				}
				record := &coreauth.Auth{ID: name, Provider: "antigravity", Metadata: metadata}
				result, errRefresh := sdkAuth.RefreshCredential(context.Background(), nil, record, fake.client)
				if errRefresh != nil || !result.Acquired {
					t.Fatalf("the saved credential does not refresh: %v", errRefresh)
				}
			}
		})
	}
}

func TestManualCodeLoginFailures(t *testing.T) {
	for _, provider := range manualProviders {
		run := func(name string, test func(t *testing.T, f *flowHarness, state string)) {
			t.Run(provider.name+"/"+name, func(t *testing.T) {
				installFakeManualProvider(t)
				f := newFlowHarness(t, nil)
				synctest.Test(t, func(t *testing.T) {
					f.enterBubble(t)
					state, _ := f.start(http.MethodPost, "/v8/management/oauth/auth-url", `{"provider":"`+provider.name+`","flow":"`+manualFlow+`"}`)
					test(t, f, state)
					f.requireNoneSaved()
				})
			})
		}
		const callback = "/v8/management/oauth/callback"
		run("wrong code", func(t *testing.T, f *flowHarness, state string) {
			f.do(http.MethodPost, callback, callbackBody(state, "bad-code"))
			time.Sleep(time.Second)
			f.requireStatus(state, "error", "invalid_code")
			if code, payload := f.do(http.MethodPost, callback, callbackBody(state, "good-code")); code != http.StatusConflict || payload["error_code"] != "invalid_code" {
				t.Fatalf("callback after failure = %d %v", code, payload)
			}
			f.requireNotLogged("bad-code")
		})
		run("code of another sign-in keeps this one open", func(t *testing.T, f *flowHarness, state string) {
			if code, payload := f.do(http.MethodPost, callback, callbackBody(state, "good-code#another-state")); code != http.StatusBadRequest || payload["error_code"] != "invalid_code" {
				t.Fatalf("callback = %d %v", code, payload)
			}
			f.requireStatus(state, "wait", "")
			CancelOAuthSession(state)
			time.Sleep(time.Second)
		})
		run("address of another sign-in keeps this one open", func(t *testing.T, f *flowHarness, state string) {
			for _, query := range []string{"code=good-code&state=another-state", "error=access_denied&state=another-state"} {
				body := `{"state":"` + state + `","redirect_url":"https://provider.example/cb?` + query + `"}`
				if code, payload := f.do(http.MethodPost, callback, body); code != http.StatusBadRequest || payload["error_code"] != "invalid_code" {
					t.Fatalf("callback with %s = %d %v", query, code, payload)
				}
			}
			f.requireStatus(state, "wait", "")
			CancelOAuthSession(state)
			time.Sleep(time.Second)
		})
		run("denied", func(t *testing.T, f *flowHarness, state string) {
			f.do(http.MethodPost, callback, `{"state":"`+state+`","error":"access_denied"}`)
			time.Sleep(time.Second)
			f.requireStatus(state, "error", "access_denied")
		})
		run("expired when the reported time is over", func(t *testing.T, f *flowHarness, state string) {
			time.Sleep(15*time.Minute - time.Second)
			f.requireStatus(state, "wait", "")
			time.Sleep(2 * time.Second)
			f.requireStatus(state, "error", "expired")
		})
		run("cancelled", func(t *testing.T, f *flowHarness, state string) {
			f.do(http.MethodPost, callback, callbackBody(state, "good-code"))
			CancelOAuthSession(state)
			time.Sleep(time.Minute)
			if got := f.status(state); got["error"] != "unknown or expired state" {
				t.Fatalf("status = %v", got)
			}
		})
	}
}

// The callback file holds the code, so it must not outlive a cancelled sign-in.
func TestManualCodeLoginCancelRemovesTheCallbackFile(t *testing.T) {
	for _, provider := range manualProviders {
		for _, start := range []string{provider.start + "&flow=" + manualFlow, provider.startV0 + "?flow=" + manualFlow, provider.startV0} {
			t.Run(start, func(t *testing.T) {
				installFakeManualProvider(t)
				f := newFlowHarness(t, nil)
				callbackFiles := func() []string {
					files, _ := filepath.Glob(filepath.Join(f.authDir, ".oauth-*"))
					return files
				}
				synctest.Test(t, func(t *testing.T) {
					f.enterBubble(t)
					state, _ := f.start(http.MethodGet, start, "")
					synctest.Wait()
					if code, payload := f.do(http.MethodPost, "/v8/management/oauth/callback", callbackBody(state, "good-code")); code != http.StatusOK || len(callbackFiles()) != 1 {
						t.Fatalf("callback = %d %v with files %v", code, payload, callbackFiles())
					}
					CancelOAuthSession(state)
					time.Sleep(time.Second)
					synctest.Wait()
					if left := callbackFiles(); len(left) != 0 {
						t.Fatalf("files left after the cancel: %v", left)
					}
					f.requireNoneSaved()
				})
			})
		}
	}
}

func TestManualCodeLoginDeliversOnlyToAPendingSession(t *testing.T) {
	store := newOAuthSessionStore(time.Hour)
	store.Register("cancelled", "anthropic")
	store.Cancel("cancelled")
	for _, state := range []string{"cancelled", "unknown"} {
		_, err := store.deliverCallback(state, "anthropic", func() (string, error) {
			t.Errorf("a code was written for the %s session", state)
			return "", nil
		})
		if !errors.Is(err, errOAuthSessionNotPending) {
			t.Errorf("%s session: %v", state, err)
		}
	}
	store.Register("open", "anthropic")
	if _, err := store.deliverCallback("open", "anthropic", func() (string, error) {
		if store.mu.TryLock() {
			store.mu.Unlock()
			t.Error("the session can be cancelled while its code is being written")
		}
		return "", nil
	}); err != nil {
		t.Error(err)
	}
}

// Without the option, answers, wait and error texts are the ones clients know.
func TestDefaultBrowserFlowIsUnchanged(t *testing.T) {
	for _, tt := range []struct{ provider, redirect, timeout, failure string }{
		{"claude", "http://localhost:54545/callback", "Timeout waiting for OAuth callback", "Failed to exchange authorization code for tokens"},
		{"antigravity", "http://localhost:51121/oauth-callback", "OAuth flow timed out", "Failed to exchange token"},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			fake := installFakeManualProvider(t)
			f := newFlowHarness(t, nil)
			synctest.Test(t, func(t *testing.T) {
				f.enterBubble(t)
				path := "/v8/management/oauth/auth-url?provider=" + tt.provider
				state, login := f.start(http.MethodGet, path, "")
				if len(login) != 3 || !strings.Contains(fmt.Sprint(login["url"]), url.QueryEscape(tt.redirect)) {
					t.Fatalf("login response = %v", login)
				}
				time.Sleep(5*time.Minute + time.Second)
				if got := f.status(state); !reflect.DeepEqual(got, map[string]any{"status": "error", "error": tt.timeout}) {
					t.Fatalf("timeout status = %v", got)
				}
				state, _ = f.start(http.MethodGet, path, "")
				f.do(http.MethodPost, "/v8/management/oauth/callback", callbackBody(state, "bad-code"))
				time.Sleep(time.Second)
				if got := f.status(state); !reflect.DeepEqual(got, map[string]any{"status": "error", "error": tt.failure}) {
					t.Fatalf("failure status = %v", got)
				}
				if !slices.Equal(fake.redirectURIs, []string{tt.redirect}) {
					t.Fatalf("redirects = %v", fake.redirectURIs)
				}
			})
		})
	}
}

// Renewing a named credential keeps its file, honors the session proxy and refuses
// another account, in every flow.
func TestFlowsRenewANamedCredential(t *testing.T) {
	tests := []struct {
		provider, flow string
		metadata       map[string]any
		identity       string
	}{
		{"codex", "device", map[string]any{"type": "codex", "email": "oauth-user@example.test", "account_id": "acc-oauth-test", "access_token": "old", "refresh_token": "old"}, "account_id"},
		{"claude", manualFlow, map[string]any{"type": "claude", "email": "user@example.test", "account_uuid": "account-1", "organization_uuid": "org-1", "access_token": "old", "refresh_token": "old"}, "account_uuid"},
		{"antigravity", manualFlow, map[string]any{"type": "antigravity", "email": "user@example.test", "access_token": "old", "refresh_token": "old"}, "email"},
	}
	for _, tt := range tests {
		for _, sameAccount := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/same account %t", tt.provider, sameAccount), func(t *testing.T) {
				device := installFakeCodexDevice(t, deviceApproved)
				manual := installFakeManualProvider(t)
				metadata := maps.Clone(tt.metadata)
				if !sameAccount {
					metadata[tt.identity] = "someone-else@example.test"
				}
				f := newFlowHarness(t, map[string]map[string]any{"named.json": metadata})
				synctest.Test(t, func(t *testing.T) {
					f.enterBubble(t)
					state, login := f.start(http.MethodPost, "/v8/management/oauth/auth-url",
						fmt.Sprintf(`{"provider":%q,"flow":%q,"name":"named.json","proxy_url":%q}`, tt.provider, tt.flow, newProxyURLForTest()))
					if login["target_auth_id"] != "named.json" {
						t.Fatalf("login response = %v", login)
					}
					if tt.flow == manualFlow {
						f.do(http.MethodPost, "/v8/management/oauth/callback", callbackBody(state, "good-code"))
					}
					time.Sleep(3 * time.Second)
					synctest.Wait()
					saved := f.saved()
					if len(saved) != 1 {
						t.Fatalf("saved %v", saved)
					}
					if !sameAccount {
						f.requireStatus(state, "error", "account_mismatch")
						if saved["named.json"]["access_token"] != "old" {
							t.Fatalf("another account replaced the credential")
						}
						return
					}
					f.requireStatus(state, "ok", "")
					if saved["named.json"]["access_token"] == "old" || saved["named.json"]["proxy_url"] != newProxyURLForTest() {
						t.Fatalf("saved %v", saved["named.json"])
					}
					used := device.proxyURL
					if tt.flow == manualFlow {
						used = manual.proxyURLs[len(manual.proxyURLs)-1]
					}
					if used != newProxyURLForTest() {
						t.Fatalf("provider requests used proxy %q", used)
					}
				})
				f.requireNotLogged("proxy-secret")
			})
		}
	}
}

package management

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	fakeSetupToken  = "sk-ant-oat01-FAKE-long-lived-token"
	scopeRefusal    = `{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile"}}`
	claudeImportURL = "/v8/management/oauth/import?provider=claude"
)

func installFakeClaudeProfile(t *testing.T, status int, body string) (requests *int, proxyURL *string) {
	t.Helper()
	requests, proxyURL = new(int), new(string)
	original := newClaudeSetupTokenService
	newClaudeSetupTokenService = func(cfg *config.Config, proxy string) *claude.ClaudeAuth {
		*proxyURL = proxy
		service := claude.NewClaudeAuth(cfg)
		service.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			*requests++
			if req.URL.String() != claude.ProfileURL || req.Header.Get("Authorization") != "Bearer "+fakeSetupToken {
				return nil, fmt.Errorf("unexpected request: %s", req.URL)
			}
			if status == 0 {
				return nil, errors.New("connection refused")
			}
			return jsonResponse(status, body), nil
		})})
		return service
	}
	t.Cleanup(func() { newClaudeSetupTokenService = original })
	return requests, proxyURL
}

func TestImportClaudeToken(t *testing.T) {
	_, proxyURL := installFakeClaudeProfile(t, http.StatusForbidden, scopeRefusal)
	f := newFlowHarness(t, nil)
	expiresAt := time.Now().Add(300 * 24 * time.Hour).UTC().Format(time.RFC3339)
	// A terminal wraps the token, so the paste carries a line break.
	code, imported := f.do(http.MethodPost, claudeImportURL, fmt.Sprintf(`{"token":"sk-ant-oat01-FAKE-\n  long-lived-token","label":"Work","expires_at":%q,"proxy_url":%q}`, expiresAt, newProxyURLForTest()))
	if code != http.StatusOK || imported["label"] != "Work" || imported["long_lived"] != true || imported["expires_at"] != expiresAt || imported["refresh_token_expires_at"] != expiresAt {
		t.Fatalf("import = %d %v", code, imported)
	}
	if *proxyURL != newProxyURLForTest() {
		t.Fatalf("token was checked through proxy %q", *proxyURL)
	}
	saved := f.saved()[fmt.Sprint(imported["file"])]
	if saved["type"] != "claude" || saved["access_token"] != fakeSetupToken || saved["refresh_token"] != "" || saved["expired"] != expiresAt || saved["proxy_url"] != newProxyURLForTest() {
		t.Fatalf("saved %v", saved)
	}

	code, listed := f.do(http.MethodGet, "/v8/management/credentials", "")
	files, _ := listed["files"].([]any)
	if code != http.StatusOK || len(files) != 1 {
		t.Fatalf("list = %d %v", code, listed)
	}
	entry := files[0].(map[string]any)
	for key, want := range map[string]any{
		"label": "Work", "provider": "claude", "status": "active", "unavailable": false, "long_lived": true,
		"supports_quota": false, "renewal_state": "not_renewable", "requires_sign_in": false, "access_token_expires_at": expiresAt,
		"refresh_token_expires_at": expiresAt,
	} {
		if entry[key] != want {
			t.Errorf("listed %s = %v, want %v", key, entry[key], want)
		}
	}

	code, again := f.do(http.MethodPost, claudeImportURL, `{"token":"`+fakeSetupToken+`","label":"Other"}`)
	if code != http.StatusConflict || again["error_code"] != "token_already_added" || again["file"] != imported["file"] || len(f.saved()) != 1 {
		t.Fatalf("second import = %d %v", code, again)
	}
	if strings.Contains(fmt.Sprint(imported, listed, again), "FAKE") {
		t.Fatal("a response contains the token")
	}
	f.requireNotLogged("FAKE", "proxy-secret")
}

func TestImportClaudeTokenFindsATokenAddedByHand(t *testing.T) {
	requests, _ := installFakeClaudeProfile(t, http.StatusForbidden, scopeRefusal)
	f := newFlowHarness(t, map[string]map[string]any{"mine.json": {"type": "claude", "access_token": fakeSetupToken}})
	code, payload := f.do(http.MethodPost, claudeImportURL, `{"token":"`+fakeSetupToken+`"}`)
	if code != http.StatusConflict || payload["file"] != "mine.json" || *requests != 0 || len(f.saved()) != 1 {
		t.Fatalf("import = %d %v", code, payload)
	}
}

// A file can exist before the server has loaded it, under any name, and the file
// named after this token can have been edited to hold another one.
func TestImportClaudeTokenKeepsAFileThatIsNotLoadedYet(t *testing.T) {
	digest := sha256.Sum256([]byte(fakeSetupToken))
	importedName := "claude-setup-token-" + hex.EncodeToString(digest[:])[:16] + ".json"
	for name, token := range map[string]string{"mine.json": fakeSetupToken, importedName: "sk-ant-oat01-FAKE-edited"} {
		t.Run(name, func(t *testing.T) {
			installFakeClaudeProfile(t, http.StatusForbidden, scopeRefusal)
			f := newFlowHarness(t, nil)
			path := filepath.Join(f.authDir, name)
			original := `{"type":"claude","label":"Original","access_token":"` + token + `"}`
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			code, payload := f.do(http.MethodPost, claudeImportURL, `{"token":"`+fakeSetupToken+`","label":"Other"}`)
			if code != http.StatusConflict || payload["error_code"] != "token_already_added" || payload["file"] != name {
				t.Errorf("import = %d %v", code, payload)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != original || len(f.saved()) != 1 {
				t.Errorf("the file changed: %v, %d credentials", err, len(f.saved()))
			}
		})
	}
}

func TestImportClaudeTokenTwiceAtOnce(t *testing.T) {
	f := newFlowHarness(t, nil)
	var bothChecking sync.WaitGroup
	bothChecking.Add(2)
	original := newClaudeSetupTokenService
	t.Cleanup(func() { newClaudeSetupTokenService = original })
	newClaudeSetupTokenService = func(cfg *config.Config, _ string) *claude.ClaudeAuth {
		service := claude.NewClaudeAuth(cfg)
		service.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			bothChecking.Done()
			bothChecking.Wait()
			return jsonResponse(http.StatusForbidden, scopeRefusal), nil
		})})
		return service
	}
	answers := make(chan map[string]any, 2)
	for _, label := range []string{"First", "Second"} {
		go func() {
			_, payload := f.do(http.MethodPost, claudeImportURL, `{"token":"`+fakeSetupToken+`","label":"`+label+`"}`)
			answers <- payload
		}()
	}
	added, refused := <-answers, <-answers
	if added["status"] != "ok" {
		added, refused = refused, added
	}
	if added["status"] != "ok" || refused["error_code"] != "token_already_added" || refused["file"] != added["file"] {
		t.Fatalf("answers = %v and %v", added, refused)
	}
	if saved := f.saved(); len(saved) != 1 || saved[fmt.Sprint(added["file"])]["label"] != added["label"] {
		t.Fatalf("saved %d credentials, not the one that was confirmed", len(saved))
	}
}

func TestImportClaudeTokenRefusals(t *testing.T) {
	valid := `{"token":"` + fakeSetupToken + `"}`
	for _, tt := range []struct {
		name, body   string
		status       int
		answer       string
		wantHTTP     int
		wantCode     any
		wantRequests int
	}{
		{"console API key", `{"token":"sk-ant-api03-FAKE"}`, 0, "", 400, "wrong_token_kind", 0},
		{"refresh token", `{"token":"sk-ant-ort01-FAKE"}`, 0, "", 400, "wrong_token_kind", 0},
		{"ordinary sign-in token", valid, 200, `{"account":{"uuid":"account-1"}}`, 400, "wrong_token_kind", 1},
		{"expired", valid, 401, `{"error":{"message":"OAuth token has expired. Please obtain a new token."}}`, 400, "expired", 1},
		{"unknown", valid, 401, `{"error":{"message":"OAuth access token is invalid."}}`, 400, "token_rejected", 1},
		{"refused by the organization", valid, 403, `{"error":{"message":"OAuth authentication is currently not allowed for this organization."}}`, 400, "token_rejected", 1},
		{"policy that names the scope", valid, 403, `{"error":{"type":"permission_error","message":"Your organization blocks user:profile applications."}}`, 400, "token_rejected", 1},
		{"scope text under another error", valid, 403, `{"error":{"type":"invalid_request_error","message":"Unknown scope user:profile"}}`, 400, "token_rejected", 1},
		{"block page of a firewall", valid, 403, `<html>Blocked: permission_error scope user:profile</html>`, 502, "provider_unavailable", 1},
		{"rate limited", valid, 429, `{}`, 502, "provider_unavailable", 1},
		{"provider down", valid, 0, "", 502, "provider_unavailable", 1},
		{"no token", `{"label":"x"}`, 0, "", 400, nil, 0},
		{"malformed body", `{"token":"` + fakeSetupToken, 0, "", 400, nil, 0},
		{"past end", `{"token":"` + fakeSetupToken + `","expires_at":"2020-01-01T00:00:00Z"}`, 0, "", 400, nil, 0},
		{"bad proxy", `{"token":"` + fakeSetupToken + `","proxy_url":"nonsense"}`, 0, "", 400, nil, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requests, _ := installFakeClaudeProfile(t, tt.status, tt.answer)
			f := newFlowHarness(t, nil)
			code, payload := f.do(http.MethodPost, claudeImportURL, tt.body)
			if code != tt.wantHTTP || payload["error_code"] != tt.wantCode || payload["error"] == "" || *requests != tt.wantRequests {
				t.Fatalf("import = %d %v after %d requests", code, payload, *requests)
			}
			if strings.Contains(fmt.Sprint(payload), "FAKE") {
				t.Fatalf("answer contains the token: %v", payload)
			}
			f.requireNoneSaved()
			f.requireNotLogged("FAKE")
		})
	}
}

func TestImportClaudeTokenDirect(t *testing.T) {
	_, proxyURL := installFakeClaudeProfile(t, http.StatusForbidden, scopeRefusal)
	f := newFlowHarness(t, nil)
	code, imported := f.do(http.MethodPost, claudeImportURL, `{"token":"`+fakeSetupToken+`","proxy_url":"direct"}`)
	if code != http.StatusOK || *proxyURL != "direct" || f.saved()[fmt.Sprint(imported["file"])]["proxy_url"] != "direct" {
		t.Fatalf("import = %d %v, checked through %q, saved %v", code, imported, *proxyURL, f.saved())
	}
}

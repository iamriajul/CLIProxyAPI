package management

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	zaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/zai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type fakeZaiOAuth struct {
	*zaiauth.ZaiAuth
	code string
}

func (f *fakeZaiOAuth) WaitForAuthorization(_ context.Context, code, _, _ string) (*zaiauth.AuthBundle, error) {
	f.code = code
	return &zaiauth.AuthBundle{APIKey: "new-id.new-secret", Email: "user@example.invalid", UserID: "user-1"}, nil
}

// The v8 sign-in is the only one, so it must honor what that endpoint accepts: a
// proxy for this login, and an existing credential to sign in to again.
func TestZaiOAuthV8(t *testing.T) {
	const proxyURL = "http://proxy.example:8080"
	account := func(userID string) map[string]map[string]any {
		return map[string]map[string]any{"work.json": {
			"type": "zai", "access_token": "old-id.old-secret", "email": "user@example.invalid", "user_id": userID,
		}}
	}
	for name, tc := range map[string]struct {
		existing map[string]map[string]any
		body     string
		status   string
		key      string
		proxy    any
	}{
		"new account with a proxy": {nil, `{"provider":"zai","proxy_url":"` + proxyURL + `"}`, "ok", "new-id.new-secret", proxyURL},
		"same account again":       {account("user-1"), `{"provider":"zai","name":"work.json"}`, "ok", "new-id.new-secret", nil},
		"another account":          {account("user-2"), `{"provider":"zai","name":"work.json"}`, "error", "old-id.old-secret", nil},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeZaiOAuth{ZaiAuth: zaiauth.NewZaiAuth(nil)}
			var usedProxy string
			original := newZaiOAuthService
			newZaiOAuthService = func(_ *config.Config, proxyURL string) zaiOAuthService {
				usedProxy = proxyURL
				return fake
			}
			t.Cleanup(func() { newZaiOAuthService = original })
			f := newFlowHarness(t, tc.existing)
			synctest.Test(t, func(t *testing.T) {
				f.enterBubble(t)
				state, login := f.start(http.MethodPost, "/v8/management/oauth/auth-url", tc.body)
				if login["flow"] != "oauth-code-manual" {
					t.Fatalf("login = %v", login)
				}
				body := `{"provider":"zai","redirect_url":"zcode://zai-auth/callback?code=good-code&state=` + state + `"}`
				if code, payload := f.do(http.MethodPost, "/v8/management/oauth/callback", body); code != http.StatusOK {
					t.Fatalf("callback = %d %v", code, payload)
				}
				time.Sleep(time.Second)
				if got := f.status(state); got["status"] != tc.status {
					t.Fatalf("status = %v, want %s", got, tc.status)
				}
			})
			if fake.code != "good-code" {
				t.Fatalf("exchanged code %q", fake.code)
			}
			if want, _ := tc.proxy.(string); usedProxy != want {
				t.Fatalf("signed in through %q, want %q", usedProxy, want)
			}
			saved := f.saved()
			if len(saved) != 1 {
				t.Fatalf("saved %v, want one credential", saved)
			}
			for file, metadata := range saved {
				if metadata["access_token"] != tc.key || metadata["proxy_url"] != tc.proxy {
					t.Fatalf("%s = %v, want key %s and proxy %v", file, metadata, tc.key, tc.proxy)
				}
			}
		})
	}
}

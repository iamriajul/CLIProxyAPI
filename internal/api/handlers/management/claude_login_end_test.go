package management

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

var authFileLists = []string{"/v8/management/credentials", "/v0/management/auth-files"}

// listedLoginEnds returns the date in both lists, keyed by file name. Files without the
// field are missing from the result.
func listedLoginEnds(f *flowHarness) []map[string]any {
	f.t.Helper()
	var out []map[string]any
	for _, path := range authFileLists {
		code, payload := f.do(http.MethodGet, path, "")
		files, _ := payload["files"].([]any)
		if code != http.StatusOK || len(files) == 0 {
			f.t.Fatalf("%s = %d %v", path, code, payload)
		}
		ends := map[string]any{}
		for _, file := range files {
			entry := file.(map[string]any)
			if end, present := entry["refresh_token_expires_at"]; present {
				ends[entry["name"].(string)] = end
			}
		}
		out = append(out, ends)
	}
	return out
}

func TestClaudeLoginEndAfterANewSignIn(t *testing.T) {
	const old = "2030-01-01T00:00:00Z"
	for name, field := range map[string]string{"answered": `"refresh_token_expires_in":2419200,`, "left out": ""} {
		for _, renews := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/new account", true: "/renewal"}[renews], func(t *testing.T) {
				installFakeManualProvider(t).claudeLoginEnd = field
				var existing map[string]map[string]any
				start := `{"provider":"claude","flow":"oauth-code-manual"}`
				if renews {
					existing = map[string]map[string]any{"named.json": {
						"type": "claude", "email": "user@example.test", "account_uuid": "account-1", "organization_uuid": "org-1",
						"access_token": "old", "refresh_token": "old", "refresh_token_expires_at": old,
					}}
					start = `{"provider":"claude","flow":"oauth-code-manual","name":"named.json"}`
				}
				f := newFlowHarness(t, existing)
				synctest.Test(t, func(t *testing.T) {
					f.enterBubble(t)
					state, _ := f.start(http.MethodPost, "/v8/management/oauth/auth-url", start)
					f.do(http.MethodPost, "/v8/management/oauth/callback", callbackBody(state, "good-code"))
					time.Sleep(3 * time.Second)
					f.requireStatus(state, "ok", "")
					saved := f.saved()
					if len(saved) != 1 {
						t.Fatalf("saved %v", saved)
					}
					for file, metadata := range saved {
						end, present := metadata["refresh_token_expires_at"].(string)
						if metadata["access_token"] == "old" || present != (field != "") {
							t.Fatalf("saved %v", metadata)
						}
						if present {
							parsed, err := time.Parse(time.RFC3339, end)
							if left := time.Until(parsed); err != nil || left > 28*24*time.Hour || left < 28*24*time.Hour-time.Minute {
								t.Fatalf("login end = %q, want 28 days from now", end)
							}
						}
						for i, ends := range listedLoginEnds(f) {
							if got, listed := ends[file]; listed != present || listed && got != end {
								t.Errorf("%s lists %v, want %q", authFileLists[i], got, end)
							}
						}
						if strings.Contains(f.logs.String(), "ends at "+end) != present {
							t.Errorf("log does not match login end %q:\n%s", end, f.logs)
						}
					}
				})
				f.requireNotLogged("fake-access", "fake-refresh", "good-code")
			})
		}
	}
}

func TestClaudeLoginEndInTheLists(t *testing.T) {
	files := map[string]string{
		"known.json":            `{"type":"claude","access_token":"a","refresh_token":"r","refresh_token_expires_at":"2030-01-01T08:00:00+08:00"}`,
		"unknown.json":          `{"type":"claude","access_token":"a","refresh_token":"r","expired":"2030-01-01T00:00:00Z"}`,
		"invalid.json":          `{"type":"claude","access_token":"a","refresh_token":"r","refresh_token_expires_at":"soon"}`,
		"other.json":            `{"type":"codex","access_token":"a","refresh_token":"r","refresh_token_expires_at":"2030-01-01T00:00:00Z"}`,
		"long-lived.json":       `{"type":"claude","access_token":"a","setup_token":true,"expired":"2030-06-01T00:00:00Z"}`,
		"long-lived-plain.json": `{"type":"claude","access_token":"b","setup_token":true,"expired":""}`,
	}
	want := map[string]string{"known.json": "2030-01-01T00:00:00Z", "long-lived.json": "2030-06-01T00:00:00Z"}
	check := func(t *testing.T, f *flowHarness) {
		for i, ends := range listedLoginEnds(f) {
			for name := range files {
				got, listed := ends[name]
				if end, known := want[name]; listed != known || listed && got != end {
					t.Errorf("%s: %s = %v, want %q", authFileLists[i], name, got, end)
				}
			}
		}
	}
	write := func(t *testing.T, dir string) {
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("loaded accounts", func(t *testing.T) {
		f := newFlowHarness(t, nil)
		write(t, f.authDir)
		for name := range files {
			if err := f.handler.registerAuthFromFileWithID(t.Context(), filepath.Join(f.authDir, name), nil, name); err != nil {
				t.Fatal(err)
			}
		}
		check(t, f)
	})
	t.Run("files on disk", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir)
		h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: dir}, nil)
		router := gin.New()
		router.GET(authFileLists[0], func(c *gin.Context) { c.Set(ConfigV8ContextKey, true) }, h.ListAuthFiles)
		router.GET(authFileLists[1], h.ListAuthFiles)
		check(t, &flowHarness{t: t, router: router})
	})
}

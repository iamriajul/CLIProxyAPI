package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"golang.org/x/crypto/bcrypt"
)

// The answer to a change of the global proxy reports what the running service uses.
func TestProxyURLAnswerFollowsTheRunningService(t *testing.T) {
	dir := t.TempDir()
	hash, err := bcrypt.GenerateFromPassword([]byte("test-secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err = os.WriteFile(path, []byte("port: 8317\nauth-dir: "+dir+"\nremote-management:\n  allow-remote: true\n  secret-key: "+string(hash)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := internalconfig.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewBuilder().WithConfig(cfg).WithConfigPath(path).Build()
	if err != nil {
		t.Fatal(err)
	}
	service.server = api.NewServer(service.cfg, service.coreManager, service.accessManager, path, service.serverOptions...)
	put := func(value string) int {
		req := httptest.NewRequest(http.MethodPut, "/v8/management/config/requests/proxy-url", strings.NewReader(`"`+value+`"`))
		req.Header.Set("Authorization", "Bearer test-secret")
		w := httptest.NewRecorder()
		service.server.Handler().ServeHTTP(w, req)
		return w.Code
	}
	if code := put("http://unwatched.example:1"); code != http.StatusInternalServerError {
		t.Fatalf("without a watcher = %d, want 500", code)
	}

	w, err := service.watcherFactory(path, dir, service.applyWatcherConfigUpdate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Stop() })
	service.setWatcher(w)
	w.SetConfig(service.currentConfig())

	const first, second = "http://first.example:1", "http://second.example:2"
	for range 2 {
		if code := put(first); code != http.StatusOK || service.currentConfig().ProxyURL != first {
			t.Fatalf("put = %d with %q in use, want 200 with %q", code, service.currentConfig().ProxyURL, first)
		}
	}

	refuse := true
	service.updateServerClientsContextFn = func(ctx context.Context, cfg *config.Config) bool {
		return !refuse && service.server.UpdateClientsContext(ctx, cfg)
	}
	for range 2 {
		if code := put(second); code != http.StatusInternalServerError {
			t.Fatalf("an update that did not finish = %d, want 500", code)
		}
	}
	// The file already holds the value, so only the repeated request can finish it.
	refuse = false
	if code := put(second); code != http.StatusOK || service.runsConfig(service.currentConfig().SourceHash) != true {
		t.Fatalf("the same value again = %d, want 200 once it is in use", code)
	}

	// A file that cannot be loaded leaves the previous config running.
	service.watcher.reloadConfigIfChanged = func() {}
	if code := put("http://third.example:3"); code != http.StatusInternalServerError || service.currentConfig().ProxyURL != second {
		t.Fatalf("a skipped reload = %d with %q in use, want 500 with %q", code, service.currentConfig().ProxyURL, second)
	}
}

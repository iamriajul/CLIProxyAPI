package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const proxyURLEndpoint = "/v8/management/config/requests/proxy-url"

// Whoever changes the global proxy sends the next request right after the
// answer, so the answer means the running service already uses it.
func TestProxyURLIsAppliedBeforeTheAnswer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	h.SetConfigReloadHook(func(context.Context, *config.Config) { entered <- struct{}{}; <-release })
	router := gin.New()
	router.PUT("/v8/management/config/*path", h.ConfigV8)

	answered := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, proxyURLEndpoint, strings.NewReader(`"http://proxy.example:8080"`)))
		answered <- w.Code
	}()
	<-entered
	// The hook is still running; give an early answer the chance to show.
	for range 1000 {
		select {
		case code := <-answered:
			close(release)
			t.Fatalf("answered %d while the running service still used the old proxy", code)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(release)
	if code := <-answered; code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
}

func TestProxyURLSavedButNotAppliedIsAnError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	failure := errors.New("still the previous config")
	h.SetConfigApplyHook(func(context.Context, *config.Config) error { return failure })
	router := gin.New()
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.PATCH("/v8/management/config/*path", h.ConfigV8)
	router.DELETE("/v8/management/config/*path", h.ConfigV8)
	const value = "http://user:hidden@proxy.example:8080"
	do := func(method string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, proxyURLEndpoint, strings.NewReader(`"`+value+`"`)))
		return w
	}
	for _, method := range []string{http.MethodPut, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		w := do(method)
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "saved_not_applied") || strings.Contains(w.Body.String(), "hidden") {
			t.Fatalf("%s = %d %s, want an error that says it was saved", method, w.Code, w.Body)
		}
		saved, errLoad := config.LoadConfig(path)
		want := value
		if method == http.MethodDelete {
			want = ""
		}
		if errLoad != nil || saved.ProxyURL != want {
			t.Fatalf("%s saved %q, %v; want %q", method, saved.ProxyURL, errLoad, want)
		}
	}
	failure = nil
	for _, unusable := range []string{"proxy.example:8080", "ftp://proxy.example"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, proxyURLEndpoint, strings.NewReader(`"`+unusable+`"`)))
		if saved, errLoad := config.LoadConfig(path); w.Code != http.StatusBadRequest || errLoad != nil || saved.ProxyURL != "" {
			t.Fatalf("PUT %s = %d, saved %q, %v; want 400 and nothing saved", unusable, w.Code, saved.ProxyURL, errLoad)
		}
	}
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if w := do(method); w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s, want 200", method, w.Code, w.Body)
		}
	}
}

// A reload that hangs or panics still gets an answer, and the service goes on.
func TestProxyURLAnswersWhenTheReloadHangsOrPanics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wait := configReloadWait
	configReloadWait = 20 * time.Millisecond
	t.Cleanup(func() { configReloadWait = wait })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for name, hook := range map[string]func(context.Context, *config.Config){
		"hangs":  func(context.Context, *config.Config) { <-release },
		"panics": func(context.Context, *config.Config) { panic("reload") },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("port: 8317\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			h := &Handler{cfg: &config.Config{Port: 8317}, configFilePath: path}
			h.SetConfigReloadHook(hook)
			router := gin.New()
			router.PUT("/v8/management/config/*path", h.ConfigV8)
			const value = "http://proxy.example:8080"
			// The second request waits behind the first one and must be answered too.
			for range 2 {
				answered := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					w := httptest.NewRecorder()
					router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, proxyURLEndpoint, strings.NewReader(`"`+value+`"`)))
					answered <- w
				}()
				select {
				case w := <-answered:
					if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "saved_not_applied") {
						t.Fatalf("answer = %d %s, want saved_not_applied", w.Code, w.Body)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("no answer")
				}
			}
			if saved, err := config.LoadConfig(path); err != nil || saved.ProxyURL != value {
				t.Fatalf("saved %q, %v; want %q", saved.ProxyURL, err, value)
			}
		})
	}
}

func TestProxyURLKeepsTheRunningValueWhenSavingFails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const value = "http://proxy.example:8080"
	running := &config.Config{}
	running.ProxyURL = value
	// A directory cannot be saved to.
	h := &Handler{cfg: running, configFilePath: t.TempDir()}
	h.SetConfigReloadHook(func(context.Context, *config.Config) { t.Error("reloaded a config that was not saved") })
	router := gin.New()
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.DELETE("/v8/management/config/*path", h.ConfigV8)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, proxyURLEndpoint, strings.NewReader(`"http://other.example:1"`)))
		if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "saved_not_applied") {
			t.Fatalf("%s = %d %s, want a failed save", method, w.Code, w.Body)
		}
		if running.ProxyURL != value || h.cfg.ProxyURL != value {
			t.Fatalf("%s left %q and %q in use, want %q", method, running.ProxyURL, h.cfg.ProxyURL, value)
		}
	}
}

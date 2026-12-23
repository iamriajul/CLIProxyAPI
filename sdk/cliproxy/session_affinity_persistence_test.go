package cliproxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func persistentConfig(authDir string, persist bool) *config.Config {
	return &config.Config{AuthDir: authDir, Routing: internalconfig.RoutingConfig{Strategy: "fill-first", SessionAffinity: true, SessionAffinityTTL: "1h", SessionAffinityPersistence: persist}}
}

func affinityService(t *testing.T, cfg *config.Config) *Service {
	t.Helper()
	service, err := NewBuilder().WithConfig(cfg).WithConfigPath(filepath.Join(t.TempDir(), "config.yaml")).Build()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err = service.coreManager.Register(coreauth.WithSkipPersist(t.Context()), &coreauth.Auth{ID: id, Provider: "claude", Metadata: map[string]any{"access_token": id}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(id) })
	}
	return service
}

// openedService is a service at the moment it starts to accept requests.
func openedService(t *testing.T, cfg *config.Config) *Service {
	t.Helper()
	service := affinityService(t, cfg)
	service.restoreSessionAffinity(t.Context())
	return service
}

func servedBy(t *testing.T, s *Service, session string, ids ...string) string {
	t.Helper()
	auths := make([]*coreauth.Auth, 0, len(ids))
	for _, id := range ids {
		auths = append(auths, &coreauth.Auth{ID: id, Provider: "claude"})
	}
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {session}}, Metadata: map[string]any{}, OriginalRequest: []byte(`{}`)}
	got, err := s.coreManager.Selector().Pick(t.Context(), "claude", "claude-opus-5-6", opts, auths)
	if err != nil {
		t.Fatal(err)
	}
	return got.ID
}

func shutdownService(t *testing.T, s *Service) {
	t.Helper()
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSessionAffinityPersistenceAcrossServices(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".runtime", "session-affinity.cache")
	for _, persist := range []bool{false, true} {
		first := openedService(t, persistentConfig(dir, persist))
		servedBy(t, first, "s1", "b")
		shutdownService(t, first)
		shutdownService(t, first) // a second call must not store the cleared bindings
		info, err := os.Stat(file)
		if persist != (err == nil) {
			t.Fatalf("persist=%v: stat error %v", persist, err)
		}
		if persist && info.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v", info.Mode())
		}
		second := openedService(t, persistentConfig(dir, persist))
		want := map[bool]string{false: "a", true: "b"}[persist]
		if got := servedBy(t, second, "s1", "a", "b"); got != want {
			t.Errorf("persist=%v: session served by %s, want %s", persist, got, want)
		}
		shutdownService(t, second)
	}
}

func TestSessionAffinityPersistenceStartsWithADamagedFile(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "truncated": `{"version":1,"sessions":[{"auth_`, "newer": `{"version":99,"sessions":[]}`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, ".runtime", "session-affinity.cache")
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			s := openedService(t, persistentConfig(dir, true))
			servedBy(t, s, "s1", "b")
			shutdownService(t, s)
			data, err := os.ReadFile(file)
			if err != nil || !strings.Contains(string(data), `"auth_id":"b"`) {
				t.Fatalf("not saved after a damaged file: %v %s", err, data)
			}
		})
	}
}

func TestSessionAffinityPersistenceFollowsReloads(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".runtime", "session-affinity.cache")
	s := openedService(t, persistentConfig(dir, false))
	defer shutdownService(t, s)
	apply := func(cfg *config.Config) {
		t.Helper()
		if !s.applyManagerConfig(t.Context(), s.commitConfigUpdate(cfg)) {
			t.Fatal("apply failed")
		}
	}
	servedBy(t, s, "s1", "b")

	apply(persistentConfig(dir, true)) // switched on while running
	s.affinityPersistence.save()
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("not saved after enabling: %v", err)
	}

	changed := persistentConfig(dir, true)
	changed.Routing.Strategy = "round-robin" // replaces the selector
	apply(changed)
	if got := servedBy(t, s, "s1", "a", "b"); got != "b" {
		t.Errorf("a routing change moved the session to %s", got)
	}

	apply(persistentConfig(dir, false))
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("file left behind after disabling: %v", err)
	}
	s.affinityPersistence.save()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Error("saved while disabled")
	}
}

func TestSessionAffinityPersistenceRetriesFailedSaves(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, ".runtime")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := openedService(t, persistentConfig(dir, true))
	defer shutdownService(t, s)
	servedBy(t, s, "s1", "b") // requests keep working
	s.affinityPersistence.save()
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	s.affinityPersistence.save()
	if _, err := os.Stat(filepath.Join(blocked, "session-affinity.cache")); err != nil {
		t.Fatalf("not retried: %v", err)
	}
}

func TestSessionAffinityPathNeedsAffinityAndNoHome(t *testing.T) {
	home := persistentConfig("/data/auths", true)
	home.Home.Enabled = true
	off := persistentConfig("/data/auths", true)
	off.Routing.SessionAffinity = false
	for _, cfg := range []*config.Config{nil, home, off, persistentConfig("/data/auths", false)} {
		if got := sessionAffinityPath(cfg); got != "" {
			t.Errorf("path = %q", got)
		}
	}
	parsed, err := internalconfig.ParseConfigBytes([]byte("config-version: 8\nrouting:\n  session-affinity: true\n  session-affinity-persistence: true\n"))
	if err != nil || !parsed.Routing.SessionAffinityPersistence {
		t.Fatalf("setting not read from a v8 file: %v", err)
	}
}

// Requests must find every account's models as soon as the server opens.
func TestAccountsAreRegisteredBeforeTheServerOpens(t *testing.T) {
	s := affinityService(t, persistentConfig(t.TempDir(), true))
	defer shutdownService(t, s)
	if len(GlobalModelRegistry().GetModelsForClient("a")) != 0 {
		t.Fatal("setup: already registered")
	}
	s.restoreSessionAffinity(t.Context())
	for _, id := range []string{"a", "b"} {
		if len(GlobalModelRegistry().GetModelsForClient(id)) == 0 {
			t.Errorf("account %s is not ready", id)
		}
	}
}

func TestFailedStartKeepsTheStoredBindings(t *testing.T) {
	dir := t.TempDir()
	first := openedService(t, persistentConfig(dir, true))
	servedBy(t, first, "s1", "b")
	shutdownService(t, first)
	shutdownService(t, affinityService(t, persistentConfig(dir, true))) // never opened
	third := openedService(t, persistentConfig(dir, true))
	defer shutdownService(t, third)
	if got := servedBy(t, third, "s1", "a", "b"); got != "b" {
		t.Fatalf("bindings lost, session served by %s", got)
	}
}

func TestBindingsOfRemovedAccountsAreDropped(t *testing.T) {
	dir := t.TempDir()
	first := openedService(t, persistentConfig(dir, true))
	servedBy(t, first, "s1", "b")
	servedBy(t, first, "s2", "gone")
	shutdownService(t, first)
	second := openedService(t, persistentConfig(dir, true))
	defer shutdownService(t, second)
	snapshot := second.affinityPersistence.selector().Snapshot()
	if len(snapshot.Sessions) != 1 || snapshot.Sessions[0].AuthID != "b" {
		t.Fatalf("restored %+v", snapshot.Sessions)
	}
}

// A slow provider must not delay the start for long, nor move its sessions.
func TestSlowAccountsKeepTheirSessionsWhenTheServerOpensEarly(t *testing.T) {
	dir := t.TempDir()
	first := openedService(t, persistentConfig(dir, true))
	servedBy(t, first, "s1", "b")
	shutdownService(t, first)
	for _, id := range []string{"a", "b"} {
		GlobalModelRegistry().UnregisterClient(id)
	}

	second := affinityService(t, persistentConfig(dir, true))
	defer shutdownService(t, second)
	second.affinityPersistence.registrationLimit = 10 * time.Millisecond
	release, finished := make(chan struct{}), make(chan struct{})
	var once sync.Once
	modelRegistrationTaskPostRunHook = func(id string) {
		// The hook runs after registration, so undo it to imitate a slow provider.
		if id == "b" {
			GlobalModelRegistry().UnregisterClient("b")
			<-release
			once.Do(func() { close(finished) })
		}
	}
	t.Cleanup(func() { modelRegistrationTaskPostRunHook = nil })
	second.restoreSessionAffinity(t.Context())
	if got := servedBy(t, second, "s1", "a"); got != "a" {
		t.Fatalf("early request served by %s", got)
	}
	if got := servedBy(t, second, "s1", "a", "b"); got != "b" {
		t.Errorf("the early request moved the session to %s", got)
	}
	close(release)
	<-finished
}

// The other tests call restoreSessionAffinity themselves. This one fails when
// the real start or shutdown no longer uses the stored bindings.
func TestRunRestoresAndSavesSessionBindings(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".runtime", "session-affinity.cache")
	for _, id := range []string{"run-a.json", "run-b.json"} {
		if err := os.WriteFile(filepath.Join(dir, id), []byte(`{"type":"claude","access_token":"`+id+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(id) })
	}
	run := func(check func(*Service)) {
		t.Helper()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		cfg := persistentConfig(dir, true)
		cfg.Host, cfg.Port = "127.0.0.1", listener.Addr().(*net.TCPAddr).Port
		if err = listener.Close(); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(t.TempDir(), "config.yaml")
		if err = os.WriteFile(configPath, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		checked := false
		service, err := NewBuilder().WithConfig(cfg).WithConfigPath(configPath).
			WithWatcherFactory(func(string, string, func(*config.Config)) (*WatcherWrapper, error) { return &WatcherWrapper{}, nil }).
			WithHooks(Hooks{OnAfterStart: func(s *Service) { // the server is open, the watcher not started
				check(s)
				checked = true
				cancel()
			}}).Build()
		if err != nil {
			t.Fatal(err)
		}
		if err = service.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if !checked {
			t.Fatal("the service did not start")
		}
	}
	run(func(s *Service) { servedBy(t, s, "s1", "run-b.json") })
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("not saved on shutdown: %v", err)
	}
	run(func(s *Service) {
		for _, id := range []string{"run-a.json", "run-b.json"} {
			if len(GlobalModelRegistry().GetModelsForClient(id)) == 0 {
				t.Errorf("the server opened before %s was ready", id)
			}
		}
		if got := servedBy(t, s, "s1", "run-a.json", "run-b.json"); got != "run-b.json" {
			t.Errorf("the restart moved the session to %s", got)
		}
	})
}

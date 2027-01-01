package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Upstream serves built-in management operations on v8 only. The operations this
// fork adds follow that rule, and their old v0 paths answer like upstream's.
func TestForkManagementRoutesAreOnV8(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.RemoteManagement.SecretKey = "configured"
	h := management.NewHandler(cfg, "", nil)
	h.SetLocalPassword("test-password")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	do := func(method, path, key string) int {
		body := "{}"
		if method == http.MethodGet {
			body = ""
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec.Code
	}
	const key = "test-password"
	reserved := s.reservedManagementRouteKeys()
	for _, tc := range []struct {
		method, v8, v0, key string
		status              int
	}{
		{http.MethodPost, "/opencode/import", "/opencode/import", key, http.StatusBadRequest},
		{http.MethodPost, "/zai/import", "/zai/import", key, http.StatusBadRequest},
		{http.MethodPost, "/oauth/import?provider=claude", "/claude/import", key, http.StatusBadRequest},
		{http.MethodGet, "/oauth/auth-url?provider=zai", "/zai-auth-url", key, http.StatusOK},
		{http.MethodGet, "/modelsdev/status", "/modelsdev/status", key, http.StatusOK},
		// With the right key it would ask models.dev; 401 already shows the route.
		{http.MethodPost, "/modelsdev/refresh", "/modelsdev/refresh", "wrong", http.StatusUnauthorized},
	} {
		if got := do(tc.method, "/v8/management"+tc.v8, tc.key); got != tc.status {
			t.Errorf("%s = %d, want %d", tc.v8, got, tc.status)
		}
		if got := do(tc.method, "/v0/management"+tc.v0, key); got != http.StatusNotFound {
			t.Errorf("v0 %s = %d, want 404", tc.v0, got)
		}
		if _, ok := reserved[tc.method+" /v0/management"+tc.v0]; !ok {
			t.Errorf("v0 %s is open to plugins", tc.v0)
		}
	}
}

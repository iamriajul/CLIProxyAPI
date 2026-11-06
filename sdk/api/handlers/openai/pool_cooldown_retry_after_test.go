package openai

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// The error keeps the upstream message internally, so the response writer must
// add RETRY_AFTER, and it must name the same instant as resets_at.
func TestPoolCooldownResponseEndsWithRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	short, long := 8*time.Minute, 4*time.Hour
	model := "gpt-5.4-pool-retry-after"
	newManager := func(t *testing.T) *coreauth.Manager {
		manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		manager.SetRetryConfig(2, 30*time.Second, 0)
		manager.RegisterExecutor(&issue9365CodexMockExecutor{errFn: func() error {
			return issue9365Upstream429{
				body:       fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_at":%d}}`, time.Now().Add(long).Unix()),
				retryAfter: long,
			}
		}})
		reg := registry.GetGlobalRegistry()
		for _, id := range []string{"pool-retry-after-a", "pool-retry-after-b"} {
			reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": id}}); errRegister != nil {
				t.Fatal(errRegister)
			}
		}
		manager.MarkResult(context.Background(), coreauth.Result{
			AuthID: "pool-retry-after-a", Provider: "codex", Model: model, RetryAfter: &short, CredentialScope: true,
			Error: &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "cooling"},
		})
		return manager
	}

	check := func(t *testing.T, body []byte) {
		t.Helper()
		message := ojson.GetBytes(body, "error.message").String()
		want := coreauth.FormatRetryAfterSuffix(time.Unix(ojson.GetBytes(body, "error.resets_at").Int(), 0))
		if message != "The usage limit has been reached "+want {
			t.Fatalf("message = %q, want the upstream message and %s; body=%s", message, want, body)
		}
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("responses stream=%t", stream), func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"hi","stream":%t}`, model, stream)))
			NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, newManager(t))).Responses(c)
			check(t, rec.Body.Bytes())
		})
	}
	t.Run("chat stream terminal event", func(t *testing.T) {
		manager := newManager(t)
		_, errRun := manager.Execute(context.Background(), []string{"codex"}, coreexecutor.Request{Model: model}, coreexecutor.Options{})
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		errs := make(chan *interfaces.ErrorMessage, 1)
		errs <- &interfaces.ErrorMessage{StatusCode: http.StatusTooManyRequests, Error: errRun}
		close(errs)
		NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)).handleStreamResult(c, rec, func(error) {}, make(chan []byte), errs, false)
		check(t, bytes.TrimPrefix(bytes.TrimSpace(rec.Body.Bytes()), []byte("data: ")))
	})
}

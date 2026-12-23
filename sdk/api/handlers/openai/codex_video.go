package openai

import (
	"bytes"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func (h *OpenAIResponsesAPIHandler) videoEnabled() bool {
	cfg := h.CurrentConfig()
	return cfg != nil && cfg.CodexVideo && h.videos != nil
}

func (h *OpenAIResponsesAPIHandler) UploadVideo(c *gin.Context) {
	if !h.videoEnabled() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	h.videos.Upload(c)
}

func (h *OpenAIResponsesAPIHandler) DeleteVideo(c *gin.Context) {
	if !h.videoEnabled() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	h.videos.Delete(c)
}

func (h *OpenAIResponsesAPIHandler) handleVideo(c *gin.Context, body []byte) bool {
	if !h.videoEnabled() || !bytes.Contains(body, []byte("video_")) || codexvideo.ClientExecuted(body) {
		return false
	}
	stream := ojson.GetBytesNoCopy(body, "stream").Type == ojson.True
	if stream {
		// The reads precede the answer, so the answer is rendered as events afterwards.
		doc := ojson.NewDoc(body)
		_ = doc.Delete("stream")
		_ = doc.Delete("stream_options")
		body = doc.Bytes()
	}
	fileID, matched, err := codexvideo.Reference(body)
	if !matched {
		return false
	}
	reject := func(code int, message string) {
		c.AbortWithStatusJSON(code, gin.H{"error": gin.H{"type": "invalid_request_error", "message": message}})
	}
	if err != nil {
		reject(http.StatusBadRequest, err.Error())
		return true
	}
	data, ok := h.videos.Lookup(c, fileID)
	if !ok {
		reject(http.StatusNotFound, "Video file not found")
		return true
	}
	model := ojson.GetBytesNoCopy(body, "model").String()
	baseModel := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if h.AuthManager == nil || h.AuthManager.HomeEnabled() || !slices.Contains(handlers.RegisteredModelProviders(model, baseModel), "codex") {
		reject(http.StatusBadRequest, "Video requires a locally registered Codex OAuth model")
		return true
	}
	contentType := "application/json"
	if stream {
		contentType = "text/event-stream"
		c.Header("Cache-Control", "no-cache")
	}
	c.Header("Content-Type", contentType)
	ctx, cancel := h.GetContextWithCancel(h, c, c.Request.Context())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, ctx)
	res, failure := h.ExecuteProtocolWithAuthManager(codexvideo.WithFile(ctx, fileID, data), handlers.ProtocolExecutionRequest{
		EntryProtocol: h.HandlerType(), ExitProtocol: h.HandlerType(), ForcedProvider: "codex", Model: model, Body: body,
	})
	stopKeepAlive()
	if failure != nil && stream && c.Writer.Written() {
		// A keep-alive already committed the stream, so the error must be an event.
		writeVideoStreamError(c, failure)
		cancel(failure.Error)
		return true
	}
	if failure != nil {
		h.WriteErrorResponse(c, failure)
		cancel(failure.Error)
		return true
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), res.Headers)
	if stream {
		res.Body = codexvideo.Stream(res.Body)
		// Upstream headers describe the internal call.
		c.Header("Content-Type", contentType)
	}
	_, _ = c.Writer.Write(res.Body)
	cancel()
	return true
}

func writeVideoStreamError(c *gin.Context, failure *interfaces.ErrorMessage) {
	status, text := failure.StatusCode, http.StatusText(failure.StatusCode)
	if failure.Error != nil {
		text = failure.Error.Error()
	}
	_, _ = c.Writer.Write(codexvideo.StreamError(handlers.BuildOpenAIResponsesStreamErrorChunk(status, text, 0)))
}

func newVideoStore(base *handlers.BaseAPIHandler) *codexvideo.Store {
	var limits config.CodexVideoLimits
	if base != nil {
		if cfg := base.CurrentConfig(); cfg != nil {
			limits = cfg.CodexVideoLimits
		}
	}
	limits = limits.WithDefaults()
	return codexvideo.NewStoreWithLimits(int64(limits.MaxFileMB)<<20, int64(limits.MaxCallerMB)<<20, int64(limits.MaxTotalMB)<<20)
}

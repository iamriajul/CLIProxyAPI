package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

// Request logs read these keys in place of the captured bodies.
const (
	transcriptionRequestLogKey  = "REQUEST_BODY_OVERRIDE"
	transcriptionResponseLogKey = "RESPONSE_BODY_OVERRIDE"
)

// AudioTranscriptions serves POST /v1/audio/transcriptions: a multipart
// recording in, {"text": ...} out. The model selects the account kind as on
// every other route. The recording and the transcript never reach a log.
func (h *OpenAIAPIHandler) AudioTranscriptions(c *gin.Context) {
	c.Set(transcriptionRequestLogKey, "[audio omitted]")
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, helps.MaxTranscriptionBodyBytes)
	}
	raw, errRead := handlers.ReadRequestBody(c)
	if errRead != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(errRead, &maxBytesErr) {
			writeTranscriptionError(c, http.StatusRequestEntityTooLarge, helps.ErrTranscriptionFileTooLarge.Error())
			return
		}
		writeTranscriptionError(c, clienterror.HTTPStatusFromErrorOr(errRead, http.StatusBadRequest), fmt.Sprintf("Invalid request: %v", errRead))
		return
	}
	contentType := c.GetHeader("Content-Type")
	upload, errParse := helps.ParseTranscriptionUpload(raw, contentType)
	if errParse != nil {
		status := http.StatusBadRequest
		if errors.Is(errParse, helps.ErrTranscriptionFileTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		writeTranscriptionError(c, status, fmt.Sprintf("Invalid request: %v", errParse))
		return
	}
	c.Set(transcriptionRequestLogKey, upload.LogSummary())

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, helps.TranscriptionSourceFormat, upload.Model, raw, "")
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cliCancel(errMsg.Error)
		return
	}
	c.Set(transcriptionResponseLogKey, string(helps.TranscriptionResponseLogSummary(resp)))
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	c.Writer.Header().Del("Content-Length")
	c.Header("Content-Type", "application/json")
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(resp)
	cliCancel(nil)
}

func writeTranscriptionError(c *gin.Context, status int, message string) {
	c.JSON(status, handlers.ErrorResponse{
		Error: handlers.ErrorDetail{
			Message: message,
			Type:    "invalid_request_error",
		},
	})
}

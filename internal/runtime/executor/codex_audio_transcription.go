package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// codexTranscribeMaxResponseBytes caps the dictation answer, as the Codex client does.
const codexTranscribeMaxResponseBytes = 64 << 10

// codexTranscribeURL derives the dictation endpoint from the Codex base URL:
// https://chatgpt.com/backend-api/codex becomes https://chatgpt.com/backend-api/transcribe.
func codexTranscribeURL(baseURL string) string {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}
	base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(baseURL), "/"), "/codex")
	return base + "/transcribe"
}

// executeTranscription sends a /v1/audio/transcriptions call to the ChatGPT
// dictation route of a ChatGPT sign-in and maps its answer to {"text"}.
//
// The body carries the client's recording, not a JSON business payload, and
// the route takes no other field, so payload rules have nothing to act on here.
func (e *CodexExecutor) executeTranscription(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	if !strings.EqualFold(baseModel, registry.CodexTranscribeModelID) {
		return resp, statusErr{code: http.StatusBadRequest, msg: fmt.Sprintf("model %s does not support /v1/audio/transcriptions; use %s", baseModel, registry.CodexTranscribeModelID)}
	}
	if codexAuthUsesAPIKey(auth) {
		return resp, statusErr{code: http.StatusBadRequest, msg: registry.CodexTranscribeModelID + " needs a ChatGPT sign-in"}
	}
	// Dictation authenticates with the sign-in's own access token, never a SIWC token.
	ctx = cliproxyauth.WithCodexClientRequest(ctx, true)
	token, baseURL := codexCredsForRequest(ctx, auth)

	upload, errParse := helps.ParseTranscriptionUpload(req.Payload, opts.Headers.Get("Content-Type"))
	if errParse != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errParse.Error()}
	}
	body, contentType, errBuild := helps.BuildChatGPTTranscribeBody(req.Payload, opts.Headers.Get("Content-Type"))
	if errBuild != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errBuild.Error()}
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	url := codexTranscribeURL(baseURL)
	httpReq, errNew := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errNew != nil {
		return resp, errNew
	}
	prepareHeaders := func(request *http.Request) {
		applyCodexDirectImageHeaders(request, auth, token, false, e.cfg, opts.Headers)
		request.Header.Set("Content-Type", contentType)
		request.Header.Del("Content-Encoding")
	}
	prepareHeaders(httpReq)
	recordCodexOpenAIImageRequest(ctx, e.cfg, e.Identifier(), auth, url, httpReq.Header.Clone(), []byte(upload.LogSummary()))

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, errDo := doCodexRequest(httpClient, httpReq, body, prepareHeaders, nil)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close transcription response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	data, errRead := io.ReadAll(io.LimitReader(httpResp.Body, codexTranscribeMaxResponseBytes+1))
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		helps.LogWithRequestID(ctx).Debugf("transcription error, status: %d, message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		errStatus := newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, data, e.modelLevelCooling())
		if errStatus.code >= http.StatusInternalServerError {
			errStatus.code = http.StatusBadGateway
		}
		return resp, errStatus
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, helps.TranscriptionResponseLogSummary(data))
	if len(data) > codexTranscribeMaxResponseBytes {
		return resp, statusErr{code: http.StatusBadGateway, msg: "transcription answer is larger than 64 KB"}
	}
	text := ojson.GetBytesNoCopy(data, "text")
	if !ojson.ValidBytes(data) || text.Type != ojson.String {
		return resp, statusErr{code: http.StatusBadGateway, msg: "transcription answer has no text"}
	}
	doc := ojson.NewDoc([]byte(`{}`))
	if errSet := doc.Set("text", text.String()); errSet != nil {
		return resp, errSet
	}
	reporter.EnsurePublished(ctx)
	headers := http.Header{"Content-Type": []string{"application/json"}}
	return cliproxyexecutor.Response{Payload: doc.Bytes(), Headers: headers}, nil
}

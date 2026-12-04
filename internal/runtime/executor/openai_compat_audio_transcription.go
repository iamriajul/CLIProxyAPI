package executor

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const openAICompatTranscriptionsPath = "/audio/transcriptions"

// executeTranscription forwards a /v1/audio/transcriptions call to an
// OpenAI-compatible API key and returns the upstream JSON as it is.
//
// The multipart body goes out byte for byte. Only a configured model alias is
// rewritten to its upstream name. The body is the client's recording, not a
// JSON business payload, so payload rules have nothing to act on here.
func (e *OpenAICompatExecutor) executeTranscription(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	baseURL, apiKey := e.resolveCredentials(auth)
	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return resp, err
	}
	contentType := opts.Headers.Get("Content-Type")
	upload, errParse := helps.ParseTranscriptionUpload(req.Payload, contentType)
	if errParse != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errParse.Error()}
	}
	body := req.Payload
	if baseModel != "" && upload.Model != baseModel {
		_, params, _ := mime.ParseMediaType(contentType)
		var errRewrite error
		body, contentType, errRewrite = rewriteOpenAICompatImagesMultipartPayload(req.Payload, baseModel, params["boundary"], false)
		if errRewrite != nil {
			return resp, statusErr{code: http.StatusBadRequest, msg: errRewrite.Error()}
		}
	}

	url := strings.TrimSuffix(baseURL, "/") + openAICompatTranscriptionsPath
	httpReq, errNew := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errNew != nil {
		return resp, errNew
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Accept", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	recordCodexOpenAIImageRequest(ctx, e.cfg, e.Identifier(), auth, url, httpReq.Header.Clone(), []byte(upload.LogSummary()))

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close transcription response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	data, errRead := io.ReadAll(httpResp.Body)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		helps.LogWithRequestID(ctx).Debugf("transcription error, status: %d, message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		errStatus := newOpenAICompatStatusError(httpResp.StatusCode, httpResp.Header, data)
		if errStatus.code >= http.StatusInternalServerError {
			errStatus.code = http.StatusBadGateway
		}
		return resp, errStatus
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, helps.TranscriptionResponseLogSummary(data))
	reporter.EnsurePublished(ctx)
	return cliproxyexecutor.Response{Payload: data, Headers: httpResp.Header.Clone()}, nil
}

package management

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

var newCodexDeviceHTTPClient = func(cfg *config.Config) *http.Client {
	client := &http.Client{Timeout: 30 * time.Second}
	if cfg != nil {
		util.SetProxy(&cfg.SDKConfig, client)
	}
	return client
}

func (h *Handler) requestCodexDeviceToken(c *gin.Context) {
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate OAuth state"})
		return
	}
	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	client := newCodexDeviceHTTPClient(cfg)
	device, errStart := sdkAuth.StartCodexDeviceLogin(c.Request.Context(), client)
	if errStart != nil {
		log.Errorf("Failed to start Codex device flow: %s", codexDeviceErrorForLog(errStart, sessionProxyURL))
		message, code := "failed to start device authorization flow", codexDeviceFailureCode(errStart)
		if code == oauthErrDeviceForbidden {
			message = oauthErrorTexts[code]
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": message, "error_code": code})
		return
	}

	RegisterOAuthSessionWithProxy(state, "codex", sessionProxyURL)
	response := gin.H{"status": "ok", "state": state, "url": device.VerificationURL, "user_code": device.UserCode}
	beginOAuthFlow(state, oauthFlowDevice, time.Duration(device.ExpiresIn)*time.Second, response)
	bindOAuthSessionTarget(c, state, response)
	ctx := PopulateAuthContext(context.Background(), c)
	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "codex")

		record, errLogin := sdkAuth.CompleteCodexDeviceLogin(pollCtx, cfg, client, device)
		if errLogin != nil {
			if IsOAuthSessionPending(state, "codex") {
				log.Errorf("Codex device authentication failed: %s", codexDeviceErrorForLog(errLogin, sessionProxyURL))
				failOAuthSession(state, codexDeviceFailureCode(errLogin), "Authentication failed")
			}
			return
		}
		h.commitAndCompleteBuiltinOAuthSession(ctx, state, "codex", sessionProxyURL, record, "Failed to save authentication tokens", true)
	}()

	c.JSON(http.StatusOK, response)
}

func codexDeviceFailureCode(err error) string {
	var deviceErr *sdkAuth.CodexDeviceError
	if errors.As(err, &deviceErr) {
		return deviceErr.Code
	}
	return oauthErrFailed
}

func codexDeviceErrorForLog(err error, proxyURL string) string {
	return coreauth.SanitizeRenewalMessage(redactSessionProxyInString(err.Error(), proxyURL))
}

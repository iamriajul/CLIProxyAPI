package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

var newClaudeSetupTokenService = claude.NewClaudeAuthWithProxyURL

// ImportClaudeToken checks a long-lived token from `claude setup-token` and saves it
// as a Claude credential that is never refreshed. The token is never returned.
func (h *Handler) ImportClaudeToken(c *gin.Context) {
	cfg := h.configSnapshot()
	if cfg == nil || cfg.AuthDir == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth directory not configured"})
		return
	}
	var payload struct {
		Token     string `json:"token"`
		Label     string `json:"label"`
		ExpiresAt string `json:"expires_at"`
		ProxyURL  string `json:"proxy_url"`
	}
	// Binding errors can quote the input, which holds the token.
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), gin.H{"error": "invalid request"})
		return
	}
	if strings.TrimSpace(payload.Token) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "token is required"})
		return
	}
	proxyURL, errProxy := validateOAuthSessionProxyURL(payload.ProxyURL)
	if errProxy != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid proxy_url"})
		return
	}
	expired := ""
	if raw := strings.TrimSpace(payload.ExpiresAt); raw != "" {
		expiresAt, errTime := time.Parse(time.RFC3339, raw)
		if errTime != nil || !expiresAt.After(time.Now()) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "expires_at must be a future RFC3339 time"})
			return
		}
		expired = expiresAt.UTC().Format(time.RFC3339)
	}
	token, errToken := claude.NormalizeSetupToken(payload.Token)
	if errToken != nil {
		writeClaudeTokenError(c, errToken, proxyURL)
		return
	}
	digest := sha256.Sum256([]byte(token))
	fileName := "claude-setup-token-" + hex.EncodeToString(digest[:])[:16] + ".json"
	if h.refuseKnownClaudeToken(c, token, fileName) {
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	if err := newClaudeSetupTokenService(cfg, proxyURL).ValidateSetupToken(ctx, token); err != nil {
		writeClaudeTokenError(c, err, proxyURL)
		return
	}

	label := firstNonEmpty(payload.Label, "Claude long-lived token")
	record := &coreauth.Auth{
		ID:       fileName,
		Provider: "claude",
		FileName: fileName,
		Label:    label,
		Storage:  &claude.ClaudeTokenStorage{AccessToken: token, Expire: expired},
		Metadata: map[string]any{
			"type":                               "claude",
			"access_token":                       token,
			"expired":                            expired,
			"label":                              label,
			coreauth.ClaudeSetupTokenMetadataKey: true,
		},
	}
	applySessionProxyToAuthRecord(record, proxyURL)
	// The check above took time. Look again and save under the lock that uploads use.
	h.v8AuthUploadMu.Lock()
	defer h.v8AuthUploadMu.Unlock()
	if h.refuseKnownClaudeToken(c, token, fileName) {
		return
	}
	savedPath, errSave := h.saveTokenRecord(PopulateAuthContext(context.Background(), c), record)
	if errSave != nil {
		log.Errorf("Failed to save Claude long-lived token: %s", coreauth.SanitizeRenewalMessage(errSave.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save token"})
		return
	}
	response := gin.H{"status": "ok", "auth_file": savedPath, "file": fileName, "label": label, "long_lived": true}
	if expired != "" {
		response["expires_at"] = expired
		response[claude.RefreshTokenExpiresAtMetadataKey] = expired
	}
	c.JSON(http.StatusOK, response)
}

// refuseKnownClaudeToken answers and returns true when a credential holds this token or
// has the file name it would get. The store also knows files that are not loaded yet.
func (h *Handler) refuseKnownClaudeToken(c *gin.Context, token, fileName string) bool {
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	var known []*coreauth.Auth
	if manager != nil {
		known = manager.List()
	}
	if store := h.tokenStoreWithBaseDir(); store != nil {
		stored, errList := store.List(c.Request.Context())
		if errList != nil && !errors.Is(errList, os.ErrNotExist) {
			log.Errorf("Failed to look for an existing Claude long-lived token: %s", coreauth.SanitizeRenewalMessage(errList.Error()))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save token"})
			return true
		}
		known = append(known, stored...)
	}
	for _, auth := range known {
		if auth == nil {
			continue
		}
		name := firstNonEmpty(auth.FileName, auth.ID)
		if name == fileName || strings.EqualFold(auth.Provider, "claude") && metadataStringValue(auth.Metadata, "access_token") == token {
			c.JSON(http.StatusConflict, gin.H{"error": "This token has already been added.", "error_code": "token_already_added", "file": name})
			return true
		}
	}
	return false
}

func writeClaudeTokenError(c *gin.Context, err error, proxyURL string) {
	refused := &claude.SetupTokenError{Code: claude.SetupTokenUnavailable, Message: "Claude could not check this token right now. Try again."}
	errors.As(err, &refused)
	status := http.StatusBadRequest
	if refused.Code == claude.SetupTokenUnavailable {
		status = http.StatusBadGateway
		if refused.Cause != nil {
			log.Warnf("Claude long-lived token check failed: %s", coreauth.SanitizeRenewalMessage(redactSessionProxyInString(refused.Cause.Error(), proxyURL)))
		}
	}
	c.JSON(status, gin.H{"error": refused.Message, "error_code": refused.Code})
}

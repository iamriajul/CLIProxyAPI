package auth

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	codexLoginModeMetadataKey             = "codex_login_mode"
	codexLoginModeDevice                  = "device"
	codexDeviceUserCodeURL                = "https://auth.openai.com/api/accounts/deviceauth/usercode"
	codexDeviceTokenURL                   = "https://auth.openai.com/api/accounts/deviceauth/token"
	codexDeviceVerificationURL            = "https://auth.openai.com/codex/device"
	codexDeviceTokenExchangeRedirectURI   = "https://auth.openai.com/deviceauth/callback"
	codexDeviceTimeout                    = 15 * time.Minute
	codexDeviceDefaultPollIntervalSeconds = 5
	codexDeviceSlowDownStep               = 5 * time.Second
)

// Outcomes of a device login that did not succeed.
const (
	CodexDeviceExpired    = "expired"
	CodexDeviceDenied     = "access_denied"
	CodexDeviceNotAllowed = "device_login_not_allowed"
	CodexDeviceFailed     = "login_failed"
)

// CodexDeviceError reports why a device login ended. It never carries the upstream
// body, a code or a token.
type CodexDeviceError struct {
	Code       string
	HTTPStatus int
}

func (e *CodexDeviceError) Error() string {
	switch e.Code {
	case CodexDeviceExpired:
		return "codex device code expired before it was approved"
	case CodexDeviceDenied:
		return "codex device login was denied"
	case CodexDeviceNotAllowed:
		return "codex device login is not enabled; enable device code login in ChatGPT security settings or ask the workspace admin"
	default:
		return fmt.Sprintf("codex device login failed with status %d", e.HTTPStatus)
	}
}

type codexDeviceUserCodeRequest struct {
	ClientID string `json:"client_id"`
}

type codexDeviceUserCodeResponse struct {
	DeviceAuthID string          `json:"device_auth_id"`
	UserCode     string          `json:"user_code"`
	UserCodeAlt  string          `json:"usercode"`
	Interval     json.RawMessage `json:"interval"`
}

type codexDeviceTokenRequest struct {
	DeviceAuthID string `json:"device_auth_id"`
	UserCode     string `json:"user_code"`
}

type codexDeviceTokenResponse struct {
	AuthorizationCode string `json:"authorization_code"`
	CodeVerifier      string `json:"code_verifier"`
	CodeChallenge     string `json:"code_challenge"`
}

func shouldUseCodexDeviceFlow(opts *LoginOptions) bool {
	if opts == nil || opts.Metadata == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(opts.Metadata[codexLoginModeMetadataKey]), codexLoginModeDevice)
}

// CodexDeviceCode is a pending Codex device authorization.
type CodexDeviceCode struct {
	VerificationURL string
	UserCode        string
	ExpiresIn       int
	deviceAuthID    string
	interval        time.Duration
}

// StartCodexDeviceLogin requests a Codex device code for the user to approve.
func StartCodexDeviceLogin(ctx context.Context, client *http.Client) (*CodexDeviceCode, error) {
	userCodeResp, err := requestCodexDeviceUserCode(ctx, client)
	if err != nil {
		return nil, err
	}

	deviceCode := strings.TrimSpace(userCodeResp.UserCode)
	if deviceCode == "" {
		deviceCode = strings.TrimSpace(userCodeResp.UserCodeAlt)
	}
	deviceAuthID := strings.TrimSpace(userCodeResp.DeviceAuthID)
	if deviceCode == "" || deviceAuthID == "" {
		return nil, fmt.Errorf("codex device flow did not return required fields")
	}

	return &CodexDeviceCode{
		VerificationURL: codexDeviceVerificationURL,
		UserCode:        deviceCode,
		ExpiresIn:       int(codexDeviceTimeout / time.Second),
		deviceAuthID:    deviceAuthID,
		interval:        parseCodexDevicePollInterval(userCodeResp.Interval),
	}, nil
}

// CompleteCodexDeviceLogin waits for device approval and exchanges it for Codex credentials.
func CompleteCodexDeviceLogin(ctx context.Context, cfg *config.Config, client *http.Client, device *CodexDeviceCode) (*coreauth.Auth, error) {
	if device == nil {
		return nil, fmt.Errorf("codex device code is required")
	}

	tokenResp, err := pollCodexDeviceToken(ctx, client, device.deviceAuthID, device.UserCode, device.interval)
	if err != nil {
		return nil, err
	}

	authCode := strings.TrimSpace(tokenResp.AuthorizationCode)
	codeVerifier := strings.TrimSpace(tokenResp.CodeVerifier)
	codeChallenge := strings.TrimSpace(tokenResp.CodeChallenge)
	if authCode == "" || codeVerifier == "" || codeChallenge == "" {
		return nil, fmt.Errorf("codex device flow token response missing required fields")
	}

	record, err := CompleteCodexCode(ctx, NewCodexGrantClient(cfg, "", client), authCode, codexDeviceTokenExchangeRedirectURI, &CodexPKCE{
		CodeVerifier:  codeVerifier,
		CodeChallenge: codeChallenge,
	})
	if err != nil {
		return nil, codex.NewAuthenticationError(codex.ErrCodeExchangeFailed, err)
	}
	return record, nil
}

func (a *CodexAuthenticator) loginWithDeviceFlow(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	httpClient := util.SetProxy(&cfg.SDKConfig, &http.Client{})

	device, err := StartCodexDeviceLogin(ctx, httpClient)
	if err != nil {
		return nil, err
	}

	fmt.Println("Starting Codex device authentication...")
	fmt.Printf("Codex device URL: %s\n", device.VerificationURL)
	fmt.Printf("Codex device code: %s\n", device.UserCode)

	if !opts.NoBrowser {
		if !browser.IsAvailable() {
			log.Warn("No browser available; please open the device URL manually")
		} else if errOpen := browser.OpenURL(device.VerificationURL); errOpen != nil {
			log.Warnf("Failed to open browser automatically: %v", errOpen)
		}
	}

	record, err := CompleteCodexDeviceLogin(ctx, cfg, httpClient, device)
	if err != nil {
		return nil, err
	}
	fmt.Println("Codex authentication successful")
	return record, nil
}

func requestCodexDeviceUserCode(ctx context.Context, client *http.Client) (*codexDeviceUserCodeResponse, error) {
	body, err := json.Marshal(codexDeviceUserCodeRequest{ClientID: codex.ClientID})
	if err != nil {
		return nil, fmt.Errorf("failed to encode codex device request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, codexDeviceUserCodeURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create codex device request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to request codex device code: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read codex device code response: %w", err)
	}

	if !codexDeviceIsSuccessStatus(resp.StatusCode) {
		code := codexDeviceErrorCode(respBody)
		// The official CLI reads a 404 here as device login not being enabled.
		if resp.StatusCode == http.StatusNotFound {
			code = CodexDeviceNotAllowed
		}
		return nil, &CodexDeviceError{Code: cmp.Or(code, CodexDeviceFailed), HTTPStatus: resp.StatusCode}
	}

	var parsed codexDeviceUserCodeResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode codex device code response: %w", err)
	}

	return &parsed, nil
}

func pollCodexDeviceToken(ctx context.Context, client *http.Client, deviceAuthID, userCode string, interval time.Duration) (*codexDeviceTokenResponse, error) {
	deadline := time.Now().Add(codexDeviceTimeout)

	for {
		if !time.Now().Before(deadline) {
			return nil, &CodexDeviceError{Code: CodexDeviceExpired}
		}

		body, err := json.Marshal(codexDeviceTokenRequest{
			DeviceAuthID: deviceAuthID,
			UserCode:     userCode,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to encode codex device poll request: %w", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, codexDeviceTokenURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("failed to create codex device poll request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to poll codex device token: %w", err)
		}

		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("failed to read codex device poll response: %w", readErr)
		}

		switch {
		case codexDeviceIsSuccessStatus(resp.StatusCode):
			var parsed codexDeviceTokenResponse
			if err := json.Unmarshal(respBody, &parsed); err != nil {
				return nil, fmt.Errorf("failed to decode codex device token response: %w", err)
			}
			return &parsed, nil
		case codexDeviceErrorCode(respBody) != "":
			return nil, &CodexDeviceError{Code: codexDeviceErrorCode(respBody), HTTPStatus: resp.StatusCode}
		case resp.StatusCode == http.StatusTooManyRequests || codexDeviceUpstreamCode(respBody) == "slow_down":
			interval += codexDeviceSlowDownStep
		case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		default:
			return nil, &CodexDeviceError{Code: CodexDeviceFailed, HTTPStatus: resp.StatusCode}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(interval, time.Until(deadline))):
		}
	}
}

// codexDeviceUpstreamCode reads the error code, which is either a string or the
// "code" of an error object.
func codexDeviceUpstreamCode(body []byte) string {
	upstream := ojson.GetBytes(body, "error")
	if upstream.IsObject() {
		upstream = upstream.Get("code")
	}
	return upstream.String()
}

// codexDeviceErrorCode recognizes answers that end the login. The service answers
// 403 or 404 for a code that is still waiting, so everything else stays pending.
func codexDeviceErrorCode(body []byte) string {
	code := codexDeviceUpstreamCode(body)
	switch {
	case strings.Contains(strings.ToLower(string(body)), "enable device code"):
		return CodexDeviceNotAllowed
	case code == "access_denied" || strings.HasSuffix(code, "_denied"):
		return CodexDeviceDenied
	case code == "expired_token" || strings.HasSuffix(code, "_expired"):
		return CodexDeviceExpired
	default:
		return ""
	}
}

func parseCodexDevicePollInterval(raw json.RawMessage) time.Duration {
	defaultInterval := time.Duration(codexDeviceDefaultPollIntervalSeconds) * time.Second
	if len(raw) == 0 {
		return defaultInterval
	}

	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		if seconds, convErr := strconv.Atoi(strings.TrimSpace(asString)); convErr == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
	}

	var asInt int
	if err := json.Unmarshal(raw, &asInt); err == nil && asInt > 0 {
		return time.Duration(asInt) * time.Second
	}

	return defaultInterval
}

func codexDeviceIsSuccessStatus(code int) bool {
	return code >= 200 && code < 300
}

func (a *CodexAuthenticator) buildAuthRecord(authSvc *codex.CodexAuth, authBundle *codex.CodexAuthBundle) (*coreauth.Auth, error) {
	tokenStorage := authSvc.CreateTokenStorage(authBundle)

	if tokenStorage == nil || tokenStorage.Email == "" {
		return nil, fmt.Errorf("codex token storage missing account information")
	}

	planType := ""
	if tokenStorage.PlanType != "" {
		planType = tokenStorage.PlanType
	}
	hashAccountID := ""
	if tokenStorage.IDToken != "" {
		if claims, errParse := codex.ParseJWTToken(tokenStorage.IDToken); errParse == nil && claims != nil {
			if pt := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); pt != "" {
				planType = pt
			}
			accountID := strings.TrimSpace(claims.CodexAuthInfo.ChatgptAccountID)
			if accountID != "" {
				digest := sha256.Sum256([]byte(accountID))
				hashAccountID = hex.EncodeToString(digest[:])[:8]
			}
		}
	}
	if planType == "" {
		planType = codex.DefaultPlanType
	}
	tokenStorage.PlanType = planType

	fileName := codex.CredentialFileName(tokenStorage.Email, planType, hashAccountID, true)
	metadata := map[string]any{
		"email":      tokenStorage.Email,
		"account_id": tokenStorage.AccountID,
		"plan_type":  planType,
	}

	return &coreauth.Auth{
		ID:       fileName,
		Provider: a.Provider(),
		FileName: fileName,
		Storage:  tokenStorage,
		Metadata: metadata,
		Attributes: map[string]string{
			"plan_type": planType,
		},
	}, nil
}

func (a *CodexAuthenticator) finishLogin(svc *codex.CodexAuth, authBundle *codex.CodexAuthBundle) (*coreauth.Auth, error) {
	record, err := a.buildAuthRecord(svc, authBundle)
	if err != nil {
		return nil, err
	}
	fmt.Println("Codex authentication successful")
	if authBundle.APIKey != "" {
		fmt.Println("Codex API key obtained and stored")
	}

	return record, nil
}

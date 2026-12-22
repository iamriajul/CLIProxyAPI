package management

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

// Sign-in flows that do not end at a localhost address. A caller asks for one with
// the "flow" parameter; without it every provider keeps its default flow.
const (
	oauthFlowDevice     = "device"
	oauthFlowManualCode = "oauth-code-manual"

	oauthSessionFlowContextKey = "management.oauth.flow"

	oauthDefaultCallbackWait = 5 * time.Minute
	oauthManualCodeWait      = 15 * time.Minute
)

// Failure codes reported as "error_code" for sessions started with a flow.
const (
	oauthErrExpired         = sdkAuth.CodexDeviceExpired
	oauthErrDenied          = sdkAuth.CodexDeviceDenied
	oauthErrDeviceForbidden = sdkAuth.CodexDeviceNotAllowed
	oauthErrFailed          = sdkAuth.CodexDeviceFailed
	oauthErrInvalidCode     = "invalid_code"
	oauthErrCodeUsed        = "code_already_used"
	oauthErrAccountMismatch = "account_mismatch"
)

var oauthErrorTexts = map[string]string{
	oauthErrExpired:         "The sign-in was not completed in time. Start again.",
	oauthErrDenied:          "The sign-in was declined.",
	oauthErrDeviceForbidden: "Device code sign-in is turned off for this account. Turn it on in ChatGPT security settings, or ask the workspace admin, then try again.",
	oauthErrFailed:          "The sign-in failed. Start again.",
	oauthErrInvalidCode:     "The provider did not accept this code. It may be incomplete, expired, or from another sign-in. Start again.",
	oauthErrCodeUsed:        "This sign-in has already received a code.",
	oauthErrAccountMismatch: "Authenticated account does not match target credential",
}

// ChatGPT shows a device sign-in that is turned off on its own page only, so the
// server usually learns about it as a code that nobody approved.
const oauthDeviceExpiredText = "The code expired before the sign-in was approved. If ChatGPT said device code sign-in is turned off, turn it on in ChatGPT security settings, or ask the workspace admin, then try again."

var errOAuthCodeAlreadyUsed = errors.New("oauth session has already received a code")

// requestedOAuthFlow returns the flow the caller asked for, or "" for the default.
// It answers 400 and returns false when the provider does not support that flow.
func requestedOAuthFlow(c *gin.Context, supported string) (string, bool) {
	flow := firstNonEmpty(c.Query("flow"), c.GetString(oauthSessionFlowContextKey))
	switch {
	case flow == "":
		return "", true
	case strings.EqualFold(flow, supported):
		return supported, true
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid flow"})
		return "", false
	}
}

// beginOAuthFlow records the flow on a registered session and describes it in the response.
func beginOAuthFlow(state, flow string, expiresIn time.Duration, response gin.H) {
	oauthSessions.update(state, func(session *oauthSession) { session.Flow = flow })
	response["flow"] = flow
	response["expires_in"] = int(expiresIn / time.Second)
}

func oauthCallbackWait(flow string) time.Duration {
	if flow == oauthFlowManualCode {
		return oauthManualCodeWait
	}
	return oauthDefaultCallbackWait
}

// failOAuthSession ends a pending session. Sessions on the default flow keep the
// message they have always reported.
func failOAuthSession(state, code, defaultMessage string) {
	message := defaultMessage
	oauthSessions.update(state, func(session *oauthSession) {
		if session.Flow == "" || session.Status != "" || session.Completed || session.Committing {
			return
		}
		session.ErrorCode = code
		message = oauthErrorTexts[code]
		if code == oauthErrExpired && session.Flow == oauthFlowDevice {
			message = oauthDeviceExpiredText
		}
	})
	SetOAuthSessionError(state, message)
}

// oauthSessionErrorPayload adds "error_code" only for sessions started with a flow.
func oauthSessionErrorPayload(session oauthSession, message string) gin.H {
	payload := gin.H{"status": "error", "error": message}
	if session.Flow != "" {
		payload["error_code"] = firstNonEmpty(session.ErrorCode, oauthErrFailed)
	}
	return payload
}

func oauthCodeUsedPayload() gin.H {
	return gin.H{"status": "error", "error": oauthErrorTexts[oauthErrCodeUsed], "error_code": oauthErrCodeUsed}
}

func oauthCallbackErrorCode(callbackError string) string {
	if strings.EqualFold(strings.TrimSpace(callbackError), "access_denied") {
		return oauthErrDenied
	}
	return oauthErrFailed
}

// oauthExchangeErrorCode classifies a failed code exchange. Providers answer
// invalid_grant alike for a mistyped, an expired and an already redeemed code.
func oauthExchangeErrorCode(err error) string {
	if err != nil && strings.Contains(err.Error(), "invalid_grant") {
		return oauthErrInvalidCode
	}
	return oauthErrFailed
}

// normalizeManualCode prepares a pasted code for a manual-code session. The code may
// carry the state behind a "#". Callbacks for other sessions are left untouched. A
// non-nil payload is the refusal to answer with.
func normalizeManualCode(req *oauthCallbackRequest) (int, gin.H) {
	pasted, urlState := req.Code, ""
	if redirect, errParse := url.Parse(strings.TrimSpace(req.RedirectURL)); errParse == nil {
		pasted = firstNonEmpty(pasted, redirect.Query().Get("code"))
		urlState = redirect.Query().Get("state")
	}
	code, codeState, _ := strings.Cut(strings.Join(strings.Fields(pasted), ""), "#")
	state := firstNonEmpty(req.State, urlState, codeState)
	session, ok := oauthSessions.Get(state)
	if !ok || session.Flow != oauthFlowManualCode {
		return 0, nil
	}
	switch {
	case session.Status != "":
		return http.StatusConflict, oauthSessionErrorPayload(session, session.Status)
	case session.Completed || session.CodeReceived:
		return http.StatusConflict, oauthCodeUsedPayload()
	case codeState != "" && codeState != state, urlState != "" && urlState != state:
		return http.StatusBadRequest, gin.H{"status": "error", "error": "This code belongs to a different sign-in.", "error_code": oauthErrInvalidCode}
	}
	req.Code, req.State = code, state
	return 0, nil
}

func (s *oauthSessionStore) update(state string, apply func(*oauthSession)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(time.Now())
	if session, ok := s.sessions[strings.TrimSpace(state)]; ok {
		apply(&session)
		s.sessions[strings.TrimSpace(state)] = session
	}
}

// deliverCallback writes a callback for a pending browser session, once for a
// manual-code session. It holds the lock while writing, so a file never appears after
// the session has ended and its waiter has cleaned up.
func (s *oauthSessionStore) deliverCallback(state, provider string, write func() (string, error)) (string, error) {
	path, err := "", errOAuthSessionNotPending
	s.update(state, func(session *oauthSession) {
		switch {
		case session.SIWC != nil:
			err = ErrSIWCCallbackRequiresV8
		case session.Completed || session.Status != "" || session.Flow == oauthFlowDevice || !strings.EqualFold(session.Provider, provider):
		case session.Flow == oauthFlowManualCode && session.CodeReceived:
			err = errOAuthCodeAlreadyUsed
		default:
			path, err = write()
			session.CodeReceived = err == nil
		}
	})
	return path, err
}

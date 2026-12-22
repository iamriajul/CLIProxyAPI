package claude

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// Reasons a long-lived token is refused.
const (
	SetupTokenWrongKind   = "wrong_token_kind"
	SetupTokenRejected    = "token_rejected"
	SetupTokenExpired     = "expired"
	SetupTokenUnavailable = "provider_unavailable"
)

// SetupTokenError explains why a long-lived token was not accepted. Its text never
// contains the token. Cause is for logs only.
type SetupTokenError struct {
	Code    string
	Message string
	Cause   error
}

func (e *SetupTokenError) Error() string { return e.Message }
func (e *SetupTokenError) Unwrap() error { return e.Cause }

// controlPlaneError keeps the body for classification and out of the error text.
type controlPlaneError struct {
	label  string
	status int
	body   string
}

func (e *controlPlaneError) Error() string {
	return fmt.Sprintf("fetch Claude OAuth %s failed with status %d", e.label, e.status)
}

// NormalizeSetupToken removes the line breaks a terminal adds to a copied token and
// checks that the value is an OAuth access token.
func NormalizeSetupToken(raw string) (string, error) {
	token := strings.Join(strings.Fields(raw), "")
	if !strings.HasPrefix(token, "sk-ant-oat") {
		return "", &SetupTokenError{Code: SetupTokenWrongKind, Message: "This is not a token from `claude setup-token`. Such a token starts with sk-ant-oat."}
	}
	return token, nil
}

// ValidateSetupToken checks a long-lived token without spending quota. The profile
// endpoint authenticates the token first and then refuses it for the missing
// user:profile scope, so that refusal is what a valid token looks like.
func (o *ClaudeAuth) ValidateSetupToken(ctx context.Context, token string) error {
	_, err := o.FetchOAuthProfile(ctx, token)
	if err == nil {
		return &SetupTokenError{Code: SetupTokenWrongKind, Message: "This token comes from an ordinary sign-in and ends within hours. Create one with `claude setup-token`."}
	}
	var refused *controlPlaneError
	if errors.As(err, &refused) {
		reason := ojson.Get(refused.body, "error")
		message := strings.ToLower(reason.Get("message").String())
		switch {
		case refused.status == http.StatusForbidden && message == "":
			// Not an answer from the provider, for example the block page of a firewall.
		case refused.status == http.StatusForbidden && reason.Get("type").String() == "permission_error" &&
			strings.Contains(message, "scope") && strings.Contains(message, "user:profile"):
			return nil
		case refused.status == http.StatusUnauthorized && strings.Contains(message, "expired"):
			return &SetupTokenError{Code: SetupTokenExpired, Message: "This token has expired. Create a new one with `claude setup-token`.", Cause: err}
		case refused.status == http.StatusUnauthorized || refused.status == http.StatusForbidden:
			return &SetupTokenError{Code: SetupTokenRejected, Message: "Claude did not accept this token. It may be incomplete or revoked, or its organization may not allow it.", Cause: err}
		}
	}
	return &SetupTokenError{Code: SetupTokenUnavailable, Message: "Claude could not check this token right now. Try again.", Cause: err}
}

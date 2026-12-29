package claude

import (
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

// RefreshTokenExpiresAtMetadataKey holds the RFC 3339 UTC time at which a login ends.
// A refresh does not extend a login, so the account must sign in again before then.
const RefreshTokenExpiresAtMetadataKey = "refresh_token_expires_at"

const maxLoginLifetimeSeconds = 100 * 365 * 24 * 60 * 60

// loginEnd turns refresh_token_expires_in into an absolute time, or "" when the answer
// does not tell a usable one. It takes the raw value because a token answer must never
// fail over it: the refresh token in that answer has already replaced the old one.
// Counting from before the request keeps the date from being later than the truth.
func loginEnd(requestedAt time.Time, expiresIn json.RawMessage) string {
	seconds, err := strconv.ParseFloat(strings.Trim(string(expiresIn), `"`), 64)
	if err != nil || !(seconds >= 1 && seconds <= maxLoginLifetimeSeconds) {
		return ""
	}
	return requestedAt.Add(time.Duration(seconds) * time.Second).UTC().Format(time.RFC3339)
}

// NormalizeLoginEnd returns a stored end date in UTC, or "" when it is absent or invalid.
func NormalizeLoginEnd(stored string) string {
	end, err := time.Parse(time.RFC3339, strings.TrimSpace(stored))
	if err != nil {
		return ""
	}
	return end.UTC().Format(time.RFC3339)
}

// LogLoginEnd reports a newly learned end date. An unknown date is not reported.
func LogLoginEnd(credential, end string) {
	if end != "" {
		log.Infof("Claude login %s ends at %s; sign in again before then", credential, end)
	}
}

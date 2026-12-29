package auth

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

func TestClaudeLoginEndAtRefresh(t *testing.T) {
	const older, newer = "2030-01-01T00:00:00Z", "2030-01-02T00:00:00Z"
	tests := []struct {
		name, stored, answered, want string
		logged                       bool
	}{
		{"an existing account learns its date", "", newer, newer, true},
		{"an unusable stored date counts as unknown", "soon", newer, newer, true},
		{"a later answer updates the date quietly", older, newer, newer, false},
		{"an answer without it keeps the stored date", older, "", older, false},
		{"an unknown date is never invented", "", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &bytes.Buffer{}
			level := log.GetLevel()
			log.SetOutput(logs)
			log.SetLevel(log.InfoLevel)
			t.Cleanup(func() {
				log.SetOutput(os.Stderr)
				log.SetLevel(level)
			})
			auth := &cliproxyauth.Auth{ID: "claude-test.json", Provider: "claude", Metadata: map[string]any{"refresh_token": "FAKE-old"}}
			if tt.stored != "" {
				auth.Metadata["refresh_token_expires_at"] = tt.stored
			}
			updated, err := RefreshClaude(context.Background(), nil, auth, nil, func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
				return &claudeauth.ClaudeTokenData{AccessToken: "FAKE-access", RefreshToken: "FAKE-new", RefreshTokenExpiresAt: tt.answered}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			got, present := updated.Metadata["refresh_token_expires_at"]
			if present != (tt.want != "") || present && got != tt.want {
				t.Fatalf("login end = %v, want %q", got, tt.want)
			}
			if logged := strings.Contains(logs.String(), "level=info") && strings.Contains(logs.String(), "claude-test.json ends at "+newer); logged != tt.logged {
				t.Fatalf("logged %t, want %t: %s", logged, tt.logged, logs)
			}
			if strings.Contains(logs.String(), "FAKE") {
				t.Fatalf("a token was logged: %s", logs)
			}
		})
	}
}

func TestClaudeLoginEndInACommandLineLogin(t *testing.T) {
	for _, end := range []string{"2030-01-01T00:00:00Z", ""} {
		record, err := buildClaudeLoginRecord(&claudeauth.ClaudeAuth{}, &claudeauth.ClaudeAuthBundle{
			TokenData: claudeauth.ClaudeTokenData{Email: "user@example.test", RefreshTokenExpiresAt: end},
		})
		if err != nil {
			t.Fatal(err)
		}
		got, present := record.Metadata["refresh_token_expires_at"]
		if present != (end != "") || present && got != end {
			t.Fatalf("login end = %v, want %q", got, end)
		}
	}
}

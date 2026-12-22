package auth

import (
	"context"
	"sync"
	"testing"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
)

func TestClaudeSetupTokenIsNeverRefreshed(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		name     string
		metadata map[string]any
	}{
		{"end unknown", map[string]any{"type": "claude", "access_token": "fake", "setup_token": true, "refresh_interval_seconds": 60}},
		{"past its end", map[string]any{"type": "claude", "access_token": "fake", "setup_token": true, "refresh_interval_seconds": 60, "expired": now.Add(-time.Hour).Format(time.RFC3339)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			executor := &countingRefreshExecutor{id: "claude"}
			manager.RegisterExecutor(executor)
			auth, errRegister := manager.Register(context.Background(), &Auth{ID: "long-lived.json", Provider: "claude", Metadata: tt.metadata})
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			if check := (RefreshPolicy{}).CredentialCheck(auth, now, time.Minute, true, standaloneRefreshCapabilities(auth)); !check.Next.IsZero() || check.EvaluateRuntime {
				t.Fatalf("a refresh is scheduled: %+v", check)
			}
			if _, errRefresh := manager.ForceRefreshAuth(context.Background(), auth.ID); errRefresh == nil {
				t.Fatal("a forced refresh was accepted")
			}
			if calls := executor.refreshCalls.Load(); calls != 0 {
				t.Fatalf("refresh calls = %d, want 0", calls)
			}
		})
	}
}

func TestIsClaudeSetupToken(t *testing.T) {
	for name, tt := range map[string]struct {
		auth *Auth
		want bool
	}{
		"marked":                {&Auth{Provider: "claude", Metadata: map[string]any{"setup_token": true}}, true},
		"browser sign-in":       {&Auth{Provider: "claude", Metadata: map[string]any{"refresh_token": "fake"}}, false},
		"replaced by a sign-in": {&Auth{Provider: "claude", Metadata: map[string]any{"setup_token": true, "refresh_token": "fake"}}, false},
		"another provider":      {&Auth{Provider: "codex", Metadata: map[string]any{"setup_token": true}}, false},
		"nil":                   {nil, false},
	} {
		if got := IsClaudeSetupToken(tt.auth); got != tt.want {
			t.Errorf("%s: got %t, want %t", name, got, tt.want)
		}
	}
}

// Run with -race: every reader of a shared credential's metadata takes the metadata lock.
func TestIsClaudeSetupTokenConcurrentMetadataWrite(t *testing.T) {
	auth := &Auth{Provider: "claude", Metadata: map[string]any{ClaudeSetupTokenMetadataKey: true}}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			baseauth.MetadataMu.Lock()
			auth.Metadata["account_uuid"] = "account"
			baseauth.MetadataMu.Unlock()
		}
	})
	for range 100 {
		if !IsClaudeSetupToken(auth) {
			t.Error("the marker was not read")
			break
		}
	}
	wg.Wait()
}

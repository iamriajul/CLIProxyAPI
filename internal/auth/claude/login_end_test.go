package claude

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
)

// loginEndAnswers maps the optional part of a token answer to the lifetime it tells.
var loginEndAnswers = map[string]struct {
	field string
	want  time.Duration
}{
	"number":         {`"refresh_token_expires_in":2419200,`, 28 * 24 * time.Hour},
	"numeric string": {`"refresh_token_expires_in":"2419200",`, 28 * 24 * time.Hour},
	"absent":         {``, 0},
	"null":           {`"refresh_token_expires_in":null,`, 0},
	"zero":           {`"refresh_token_expires_in":0,`, 0},
	"negative":       {`"refresh_token_expires_in":-5,`, 0},
	"too large":      {`"refresh_token_expires_in":1e300,`, 0},
	"text":           {`"refresh_token_expires_in":"soon",`, 0},
	"not a number":   {`"refresh_token_expires_in":"NaN",`, 0},
	"object":         {`"refresh_token_expires_in":{"days":28},`, 0},
}

func loginEndService(field string) *ClaudeAuth {
	return &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == TokenURL {
			return jsonResponse(req, `{"access_token":"fake-access","refresh_token":"fake-refresh",`+field+`"expires_in":3600}`), nil
		}
		return jsonResponse(req, `{"account":{"uuid":"account-1","email":"user@example.test"}}`), nil
	})}}
}

func checkLoginEnd(t *testing.T, got string, want time.Duration, before time.Time) {
	t.Helper()
	if want == 0 {
		if got != "" {
			t.Fatalf("login end = %q, want none", got)
		}
		return
	}
	end, err := time.Parse(time.RFC3339, got)
	if err != nil || end.Location() != time.UTC {
		t.Fatalf("login end = %q, want RFC 3339 in UTC", got)
	}
	if end.Before(before.Add(want).Truncate(time.Second)) || end.After(time.Now().Add(want)) {
		t.Fatalf("login end = %q, want %s after the answer", got, want)
	}
}

func TestLoginEndIsReadAtTheCodeExchange(t *testing.T) {
	for name, tt := range loginEndAnswers {
		t.Run(name, func(t *testing.T) {
			before := time.Now()
			service := loginEndService(tt.field)
			bundle, err := service.ExchangeCodeForTokens(context.Background(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "claude.json")
			if err = service.CreateTokenStorage(bundle).SaveTokenToFile(path); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var saved map[string]any
			if err = json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			end, present := saved["refresh_token_expires_at"].(string)
			if present != (tt.want != 0) {
				t.Fatalf("saved %v", saved)
			}
			checkLoginEnd(t, end, tt.want, before)
		})
	}
}

func TestLoginEndIsReadAtARefresh(t *testing.T) {
	for name, tt := range loginEndAnswers {
		t.Run(name, func(t *testing.T) {
			before := time.Now()
			token, err := loginEndService(tt.field).RefreshTokens(context.Background(), "login-end-"+name)
			if err != nil || token.RefreshToken != "fake-refresh" {
				t.Fatalf("refresh = %+v, %v", token, err)
			}
			checkLoginEnd(t, token.RefreshTokenExpiresAt, tt.want, before)
		})
	}
}

func TestLoginEndCountsFromBeforeTheRequest(t *testing.T) {
	calls := map[string]func(*ClaudeAuth) (string, error){
		"exchange": func(service *ClaudeAuth) (string, error) {
			bundle, err := service.ExchangeCodeForTokens(context.Background(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
			if err != nil {
				return "", err
			}
			return bundle.TokenData.RefreshTokenExpiresAt, nil
		},
		"refresh": func(service *ClaudeAuth) (string, error) {
			token, err := service.RefreshTokens(context.Background(), "login-end-slow-answer")
			if err != nil {
				return "", err
			}
			return token.RefreshTokenExpiresAt, nil
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			// The bubble's clock is virtual, so the slow answer takes no real time.
			synctest.Test(t, func(t *testing.T) {
				service := loginEndService(`"refresh_token_expires_in":3600,`)
				answer := service.httpClient.Transport
				service.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					time.Sleep(10 * time.Second)
					return answer.RoundTrip(req)
				})
				want := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
				if got, err := call(service); err != nil || got != want {
					t.Fatalf("login end = %q, %v; want %q", got, err, want)
				}
			})
		})
	}
}

func TestLoginEndInStorageSurvivesAnAnswerWithoutIt(t *testing.T) {
	storage := &ClaudeTokenStorage{RefreshTokenExpiresAt: "2030-01-01T00:00:00Z"}
	service := &ClaudeAuth{}
	service.UpdateTokenStorage(storage, &ClaudeTokenData{})
	if storage.RefreshTokenExpiresAt != "2030-01-01T00:00:00Z" {
		t.Fatalf("login end = %q, want the stored one", storage.RefreshTokenExpiresAt)
	}
	service.UpdateTokenStorage(storage, &ClaudeTokenData{RefreshTokenExpiresAt: "2030-02-01T00:00:00Z"})
	if storage.RefreshTokenExpiresAt != "2030-02-01T00:00:00Z" {
		t.Fatalf("login end = %q, want the new one", storage.RefreshTokenExpiresAt)
	}
}

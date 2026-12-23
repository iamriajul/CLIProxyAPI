package auth

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func snapshotSelector(ttl time.Duration, now *time.Time) *SessionAffinitySelector {
	s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &FillFirstSelector{}, TTL: ttl, RebindOn: SessionAffinityRebindOnQuota})
	if now != nil {
		s.setNowFuncForTest(func() time.Time { return *now }, time.Time{})
	}
	return s
}

func withID(id string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {id}}, Metadata: map[string]any{}, OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}
}

// conversation has no identifier, so only its growing history identifies it.
func conversation(turns int) cliproxyexecutor.Options {
	body := `{"messages":[{"role":"user","content":"plan a long trip to Sylhet"}`
	for i := range turns {
		body += fmt.Sprintf(`,{"role":"assistant","content":"answer %d"},{"role":"user","content":"question %d"}`, i, i)
	}
	return cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Metadata: map[string]any{}, OriginalRequest: []byte(body + `]}`)}
}

func pickID(t *testing.T, s *SessionAffinitySelector, opts cliproxyexecutor.Options, ids ...string) string {
	t.Helper()
	auths := make([]*Auth, 0, len(ids))
	for _, id := range ids {
		auths = append(auths, &Auth{ID: id, Provider: "claude"})
	}
	got, err := s.Pick(t.Context(), "claude", "claude-opus-5-6", opts, auths)
	if err != nil || got == nil {
		t.Fatalf("Pick() = %v, %v", got, err)
	}
	return got.ID
}

// restart stores the bindings the way the service does and loads them again.
func restart(t *testing.T, from, to *SessionAffinitySelector) int {
	t.Helper()
	data, err := json.Marshal(from.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	from.Stop()
	var stored SessionAffinitySnapshot
	if err = json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	return to.Restore(stored)
}

func TestSessionBindingsSurviveARestart(t *testing.T) {
	before := snapshotSelector(time.Hour, nil)
	if pickID(t, before, withID("s1"), "b") != "b" || pickID(t, before, conversation(1), "c") != "c" {
		t.Fatal("setup")
	}
	after := snapshotSelector(time.Hour, nil)
	defer after.Stop()
	if n := restart(t, before, after); n < 2 {
		t.Fatalf("restored %d bindings", n)
	}
	// "a" is what both sessions would get if they were new.
	if got := pickID(t, after, withID("s1"), "a", "b", "c"); got != "b" {
		t.Errorf("session with an ID moved to %s", got)
	}
	if got := pickID(t, after, conversation(3), "a", "b", "c"); got != "c" {
		t.Errorf("session without an ID moved to %s", got)
	}
	if got := pickID(t, after, withID("new"), "a", "b", "c"); got != "a" {
		t.Errorf("a new session was bound to %s", got)
	}
}

// When the server had to open early, a request that arrives before its own
// credential must not move the session for good.
func TestBindingIsKeptWhileItsCredentialRegisters(t *testing.T) {
	for name, opts := range map[string]func(int) cliproxyexecutor.Options{
		"with an ID":    func(int) cliproxyexecutor.Options { return withID("s1") },
		"without an ID": conversation,
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			before := snapshotSelector(time.Hour, &now)
			pickID(t, before, opts(1), "b")
			after := snapshotSelector(time.Hour, &now)
			defer after.Stop()
			restart(t, before, after)
			after.KeepBindingsWhileRegistering(time.Minute)
			if got := pickID(t, after, opts(2), "a"); got != "a" {
				t.Fatalf("early request was not served: %s", got)
			}
			now = now.Add(5 * time.Second)
			if got := pickID(t, after, opts(3), "a", "b"); got != "b" {
				t.Fatalf("the early request moved the session to %s", got)
			}
			// A credential that never comes back must not hold the session.
			now = now.Add(time.Minute)
			pickID(t, after, opts(4), "a")
			if got := pickID(t, after, opts(5), "a", "b"); got != "a" {
				t.Fatalf("after the limit the session stayed on %s", got)
			}
		})
	}
}

// A credential that is present but out of quota is known to be unusable.
func TestRestoredBindingLeavesAnExhaustedCredential(t *testing.T) {
	before := snapshotSelector(time.Hour, nil)
	pickID(t, before, withID("s1"), "b")
	after := snapshotSelector(time.Hour, nil)
	defer after.Stop()
	restart(t, before, after)
	after.KeepBindingsWhileRegistering(time.Minute)
	reset := time.Now().Add(time.Hour)
	exhausted := &Auth{ID: "b", Provider: "claude", Unavailable: true, NextRetryAfter: reset, Quota: QuotaState{Exceeded: true, NextRecoverAt: reset}}
	got, err := after.Pick(t.Context(), "claude", "claude-opus-5-6", withID("s1"), []*Auth{{ID: "a", Provider: "claude"}, exhausted})
	if err != nil || got.ID != "a" {
		t.Fatalf("Pick() = %v, %v", got, err)
	}
	if id := pickID(t, after, withID("s1"), "a", "b"); id != "a" {
		t.Fatalf("session went back to %s, want it bound to the new account", id)
	}
}

// Once every credential is registered, a missing one is gone.
func TestRestoredBindingLeavesAMissingCredential(t *testing.T) {
	before := snapshotSelector(time.Hour, nil)
	pickID(t, before, withID("s1"), "b")
	after := snapshotSelector(time.Hour, nil)
	defer after.Stop()
	restart(t, before, after)
	pickID(t, after, withID("s1"), "a")
	if got := pickID(t, after, withID("s1"), "b", "a"); got != "a" {
		t.Fatalf("session returned to %s", got)
	}
}

func TestRestoreAppliesTheCurrentLifetime(t *testing.T) {
	now := time.Now()
	before := snapshotSelector(100*time.Hour, &now)
	pickID(t, before, withID("s1"), "b")
	pickID(t, before, conversation(1), "b")
	stored := before.Snapshot()
	before.Stop()

	shorter := snapshotSelector(time.Hour, &now)
	defer shorter.Stop()
	shorter.Restore(stored)
	now = now.Add(2 * time.Hour)
	if a, b := pickID(t, shorter, withID("s1"), "a", "b"), pickID(t, shorter, conversation(2), "a", "b"); a != "a" || b != "a" {
		t.Errorf("bindings outlived the current lifetime: %s %s", a, b)
	}
	now = now.Add(200 * time.Hour)
	late := snapshotSelector(100*time.Hour, &now)
	defer late.Stop()
	if n := late.Restore(stored); n != 0 {
		t.Errorf("restored %d expired bindings", n)
	}
}

func TestRestoreKeepsOrderAndMetadata(t *testing.T) {
	c := NewSessionCache(time.Hour)
	defer c.Stop()
	for _, id := range []string{"z", "m", "a"} {
		c.setSessionAliasesWithState("auth-"+id, "claude", id, []string{id + "-alias"}, id == "m", "claude::"+id+"::model", "claude::"+id+"-alias::model")
	}
	c.GetAndRefresh("claude::z::model") // now the most recently used
	want := c.snapshot()

	small := NewSessionCacheWithCapacity(time.Hour, 6)
	defer small.Stop()
	if n := small.restore(want); n != 3 {
		t.Fatalf("restored %d", n)
	}
	for i, got := range small.snapshot() {
		got.ExpiresAt, want[i].ExpiresAt = time.Time{}, time.Time{}
		if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want[i]) {
			t.Errorf("binding %d = %+v, want %+v", i, got, want[i])
		}
	}
	if got := small.latestSessionAuth("m", map[string]struct{}{"claude": {}}); got != "auth-m" {
		t.Errorf("session index lost: %q", got)
	}
	small.setSessionAliases("auth-new", "claude", "new", "claude::new::model")
	if _, ok := small.Get("claude::m::model"); ok {
		t.Error("the least recently used session was not evicted first")
	}
	if _, ok := small.Get("claude::z::model"); !ok {
		t.Error("the most recently used session was evicted")
	}
	newest := small.snapshot()
	if last := newest[len(newest)-1].Sequence; last <= want[2].Sequence && last <= want[1].Sequence {
		t.Errorf("a new selection ranks below a restored one: %d", last)
	}
}

func TestRestoreIgnoresDamagedAndLiveBindings(t *testing.T) {
	s := snapshotSelector(time.Hour, nil)
	defer s.Stop()
	pickID(t, s, withID("s1"), "live")
	other := snapshotSelector(time.Hour, nil)
	pickID(t, other, withID("s1"), "stored")
	stored := other.Snapshot()
	other.Stop()
	future := time.Now().Add(time.Hour)
	stored.Sessions = append(stored.Sessions,
		SessionBindingSnapshot{Aliases: []string{"x"}, ExpiresAt: future},
		SessionBindingSnapshot{AuthID: "b", ExpiresAt: future},
		SessionBindingSnapshot{AuthID: "b", Aliases: []string{""}, ExpiresAt: future})
	stored.Prefixes = slices.Clone(stored.Prefixes)
	for i := range stored.Prefixes {
		stored.Prefixes[i].Fingerprints = nil
	}
	if n := s.Restore(stored); n != 0 {
		t.Errorf("accepted %d", n)
	}
	if got := pickID(t, s, withID("s1"), "a", "live", "stored"); got != "live" {
		t.Errorf("a stored binding replaced a live one: %s", got)
	}
}

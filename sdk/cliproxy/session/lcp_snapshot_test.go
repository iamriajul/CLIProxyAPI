package session

import (
	"reflect"
	"testing"
	"time"
)

func TestRestoredConversationsKeepEveryField(t *testing.T) {
	stored := PrefixBindingSnapshot{
		Namespace: "ns", AuthID: "b", LastBoundAuthID: "a", SessionID: "s", ParentSessionID: "parent",
		MinPrefixLength: 2, IsFork: true, IsCompaction: true, CrossAccount: true, NodeKind: "kind", EnvironmentDigest: "env",
		Fingerprints: []string{"1", "2", "3"}, TailFingerprints: []string{"2", "3"},
		ExpiresAt: time.Now().Add(time.Minute), AccessNumber: 7, UnboundAccessNumber: 9,
	}
	for i, v := 0, reflect.ValueOf(stored); i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Fatalf("give %s a value, or this test cannot see it lost", v.Type().Field(i).Name)
		}
	}
	m := NewMerklePrefixMatcher(time.Hour)
	if n := m.RestoreBindings([]PrefixBindingSnapshot{stored}); n != 1 {
		t.Fatalf("restored %d", n)
	}
	if got := m.SnapshotBindings(); !reflect.DeepEqual(got, []PrefixBindingSnapshot{stored}) {
		t.Fatalf("got  %+v\nwant %+v", got, stored)
	}
	// Derived on restore: key and prefixKeys.
	if fields, want := reflect.TypeFor[lcpGroup]().NumField(), reflect.TypeFor[PrefixBindingSnapshot]().NumField()+2; fields != want {
		t.Fatalf("lcpGroup has %d fields, %d are stored or derived: add the new one to the snapshot", fields, want)
	}
}

// A session whose newest account was released must not fall back to an older one.
func TestReleasedConversationStaysReleasedAfterRestore(t *testing.T) {
	m := NewMerklePrefixMatcher(time.Hour)
	expires := time.Now().Add(time.Minute)
	m.RestoreBindings([]PrefixBindingSnapshot{
		{Namespace: "ns", AuthID: "old", SessionID: "s", MinPrefixLength: 1, Fingerprints: []string{"1", "2"}, ExpiresAt: expires, AccessNumber: 3},
		{Namespace: "ns", AuthID: "new", SessionID: "s", MinPrefixLength: 1, Fingerprints: []string{"1", "3"}, ExpiresAt: expires, AccessNumber: 5},
	})
	if !m.UnbindSessionBefore("ns", "s", "new", 0) {
		t.Fatal("setup: nothing released")
	}
	restored := NewMerklePrefixMatcher(time.Hour)
	if n := restored.RestoreBindings(m.SnapshotBindings()); n != 2 {
		t.Fatalf("restored %d", n)
	}
	for name, matcher := range map[string]*MerklePrefixMatcher{"before": m, "after": restored} {
		if ids, _, ok := matcher.LookupSession("s"); ok {
			t.Errorf("%s the restart: session bound to %v, want released", name, ids)
		}
	}
	if restored.nextAccessNumberLocked() != m.nextAccessNumberLocked() {
		t.Error("new uses do not continue the stored order")
	}
}

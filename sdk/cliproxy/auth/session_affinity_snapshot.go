package auth

import (
	"maps"
	"slices"
	"strings"
	"time"

	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// SessionAffinitySnapshot is the stored form of all session bindings.
type SessionAffinitySnapshot struct {
	Sessions []SessionBindingSnapshot                `json:"sessions"`
	Prefixes []cliproxysession.PrefixBindingSnapshot `json:"prefixes"`
}

// SessionBindingSnapshot is the stored form of one session with an identifier.
type SessionBindingSnapshot struct {
	AuthID               string            `json:"auth_id"`
	Aliases              []string          `json:"aliases"`
	ExpiresAt            time.Time         `json:"expires_at"`
	CrossAccount         bool              `json:"cross_account,omitempty"`
	CallerScope          string            `json:"caller_scope,omitempty"`
	SessionID            string            `json:"session_id,omitempty"`
	AliasSessionIDs      []string          `json:"alias_session_ids,omitempty"`
	AffinityOnlyAliases  []string          `json:"affinity_only_aliases,omitempty"`
	AliasKeySessionIDs   map[string]string `json:"alias_key_session_ids,omitempty"`
	PrimaryKeySessionIDs map[string]string `json:"primary_key_session_ids,omitempty"`
	Provider             string            `json:"provider,omitempty"`
	Sequence             uint64            `json:"sequence,omitempty"`
}

// Snapshot copies the live bindings.
func (s *SessionAffinitySelector) Snapshot() SessionAffinitySnapshot {
	if s == nil {
		return SessionAffinitySnapshot{}
	}
	return SessionAffinitySnapshot{Sessions: s.cache.snapshot(), Prefixes: s.matcher.SnapshotBindings()}
}

// Restore adds stored bindings and returns how many were accepted.
func (s *SessionAffinitySelector) Restore(snapshot SessionAffinitySnapshot) int {
	if s == nil {
		return 0
	}
	return s.cache.restore(snapshot.Sessions) + s.matcher.RestoreBindings(snapshot.Prefixes)
}

type registrationGrace struct {
	until      time.Time
	registered func(authID string) bool
}

// KeepBindingsWhileRegistering keeps sessions bound to credentials that are not
// registered yet, for at most limit. Requests in that time are served by another
// credential. Use it only when the server must open before all are ready.
func (s *SessionAffinitySelector) KeepBindingsWhileRegistering(limit time.Duration, registered func(authID string) bool) {
	if s != nil {
		s.registering.Store(&registrationGrace{until: s.now().Add(limit), registered: registered})
	}
}

// stillRegistering must not be derived from the candidates: the manager also
// leaves out credentials that are registered but exhausted.
func (s *SessionAffinitySelector) stillRegistering(authID string, now time.Time) bool {
	grace := s.registering.Load()
	return grace != nil && authID != "" && now.Before(grace.until) && !grace.registered(authID)
}

// snapshot lists bindings from the least to the most recently used.
func (c *SessionCache) snapshot() []SessionBindingSnapshot {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := c.now()
	out := make([]SessionBindingSnapshot, 0, len(c.groups))
	for element := c.evictionOrder.Front(); element != nil; element = element.Next() {
		key, _ := element.Value.(string)
		group, ok := c.groups[key]
		if !ok || !now.Before(group.expiresAt) {
			continue
		}
		out = append(out, SessionBindingSnapshot{
			AuthID:               group.authID,
			Aliases:              slices.Clone(group.aliases),
			ExpiresAt:            group.expiresAt,
			CrossAccount:         group.crossAccount,
			CallerScope:          group.binding.callerScope,
			SessionID:            group.binding.sessionID,
			AliasSessionIDs:      slices.Clone(group.binding.aliasSessionIDs),
			AffinityOnlyAliases:  slices.Sorted(maps.Keys(group.binding.affinityOnlyAliases)),
			AliasKeySessionIDs:   maps.Clone(group.binding.aliasKeySessionIDs),
			PrimaryKeySessionIDs: maps.Clone(group.binding.primaryKeySessionIDs),
			Provider:             group.binding.provider,
			Sequence:             group.binding.sequence,
		})
	}
	return out
}

// restore adds stored bindings. Live bindings win, and no expiry exceeds the
// current TTL, so a lowered setting also applies to old bindings.
func (c *SessionCache) restore(items []SessionBindingSnapshot) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	now := c.now()
	limit := now.Add(c.ttl)
	restored := 0
	for _, item := range items {
		if strings.TrimSpace(item.AuthID) == "" || len(item.Aliases) == 0 || slices.Contains(item.Aliases, "") || !now.Before(item.ExpiresAt) {
			continue
		}
		if slices.ContainsFunc(item.Aliases, func(alias string) bool { _, live := c.entries[alias]; return live }) {
			continue
		}
		expiresAt := item.ExpiresAt
		if expiresAt.After(limit) {
			expiresAt = limit
		}
		binding := sessionBinding{
			callerScope:          item.CallerScope,
			sessionID:            item.SessionID,
			aliasSessionIDs:      item.AliasSessionIDs,
			aliasKeySessionIDs:   item.AliasKeySessionIDs,
			primaryKeySessionIDs: item.PrimaryKeySessionIDs,
			provider:             item.Provider,
			sequence:             item.Sequence,
		}
		if len(item.AffinityOnlyAliases) > 0 {
			binding.affinityOnlyAliases = make(map[string]struct{}, len(item.AffinityOnlyAliases))
			for _, alias := range item.AffinityOnlyAliases {
				binding.affinityOnlyAliases[alias] = struct{}{}
			}
		}
		c.replaceAliasGroupsLocked(item.AuthID, expiresAt, item.Aliases, binding, item.CrossAccount)
		// New selections must rank after every restored one.
		c.bindingSequence = max(c.bindingSequence, item.Sequence)
		restored++
	}
	return restored
}

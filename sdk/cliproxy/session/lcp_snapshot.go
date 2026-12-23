package session

import (
	"slices"
	"time"
)

// PrefixBindingSnapshot is the stored form of one prefix-matched conversation.
type PrefixBindingSnapshot struct {
	Namespace         string    `json:"namespace"`
	AuthID            string    `json:"auth_id,omitempty"`
	LastBoundAuthID   string    `json:"last_bound_auth_id,omitempty"`
	SessionID         string    `json:"session_id"`
	ParentSessionID   string    `json:"parent_session_id,omitempty"`
	MinPrefixLength   int       `json:"min_prefix_length"`
	IsFork            bool      `json:"is_fork,omitempty"`
	IsCompaction      bool      `json:"is_compaction,omitempty"`
	CrossAccount      bool      `json:"cross_account,omitempty"`
	NodeKind          string    `json:"node_kind,omitempty"`
	EnvironmentDigest string    `json:"environment_digest,omitempty"`
	Fingerprints      []string  `json:"fingerprints"`
	TailFingerprints  []string  `json:"tail_fingerprints,omitempty"`
	ExpiresAt         time.Time `json:"expires_at"`
	// The order of use and of release decides which binding of a session is current.
	AccessNumber        uint64 `json:"access_number,omitempty"`
	UnboundAccessNumber uint64 `json:"unbound_access_number,omitempty"`
}

// SnapshotBindings returns the live conversations, least recently used first.
// Restoring in that order keeps both eviction and the newest-match tie-break.
func (m *MerklePrefixMatcher) SnapshotBindings() []PrefixBindingSnapshot {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.lru == nil {
		return nil
	}
	now := m.now()
	out := make([]PrefixBindingSnapshot, 0, m.groupCount)
	for element := m.lru.Front(); element != nil; element = element.Next() {
		group, _ := element.Value.(*lcpGroup)
		// "home-pending" is a reservation of a request that ends with the process.
		if group == nil || !now.Before(group.expiresAt) || group.authID == "home-pending" {
			continue
		}
		out = append(out, PrefixBindingSnapshot{
			Namespace:           group.namespace,
			AuthID:              group.authID,
			LastBoundAuthID:     group.lastBoundAuthID,
			SessionID:           group.sessionID,
			ParentSessionID:     group.parentSessionID,
			MinPrefixLength:     group.minPrefixLength,
			IsFork:              group.isFork,
			IsCompaction:        group.isCompaction,
			CrossAccount:        group.crossAccount,
			NodeKind:            group.nodeKind,
			EnvironmentDigest:   group.environmentDigest,
			Fingerprints:        slices.Clone(group.fingerprints),
			TailFingerprints:    slices.Clone(group.tailFingerprints),
			ExpiresAt:           group.expiresAt,
			AccessNumber:        group.lastAccessNumber,
			UnboundAccessNumber: group.unboundAccessNumber,
		})
	}
	return out
}

// RestoreBindings adds stored conversations and returns how many were accepted.
// Live conversations win, and no expiry exceeds the current TTL.
func (m *MerklePrefixMatcher) RestoreBindings(items []PrefixBindingSnapshot) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	now := m.now()
	limit := now.Add(m.ttl)
	restored, base := 0, m.accessCounter
	for _, item := range items {
		fingerprints, minPrefixLength, ok := m.sanitizeFingerprints(item.Fingerprints, item.MinPrefixLength)
		if !ok || item.SessionID == "" || !now.Before(item.ExpiresAt) {
			continue
		}
		key := sequenceKey(fingerprints)
		if ns := m.groups[item.Namespace]; ns != nil && ns.groups[key] != nil {
			continue
		}
		expiresAt := item.ExpiresAt
		if expiresAt.After(limit) {
			expiresAt = limit
		}
		group := &lcpGroup{
			key:               key,
			namespace:         item.Namespace,
			authID:            item.AuthID,
			lastBoundAuthID:   item.LastBoundAuthID,
			sessionID:         item.SessionID,
			parentSessionID:   item.ParentSessionID,
			minPrefixLength:   minPrefixLength,
			isFork:            item.IsFork,
			isCompaction:      item.IsCompaction,
			crossAccount:      item.CrossAccount,
			nodeKind:          item.NodeKind,
			environmentDigest: item.EnvironmentDigest,
			fingerprints:      slices.Clone(fingerprints),
			tailFingerprints:  slices.Clone(item.TailFingerprints),
			expiresAt:         expiresAt,
		}
		m.addGroupLocked(group)
		if item.AccessNumber > 0 {
			group.lastAccessNumber = base + item.AccessNumber
		}
		if item.UnboundAccessNumber > 0 {
			group.unboundAccessNumber = base + item.UnboundAccessNumber
		}
		// New uses and releases must rank after every restored one.
		m.accessCounter = max(m.accessCounter, group.lastAccessNumber, group.unboundAccessNumber)
		restored++
	}
	return restored
}

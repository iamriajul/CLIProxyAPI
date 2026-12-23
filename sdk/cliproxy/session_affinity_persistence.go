package cliproxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

const (
	sessionAffinityFileVersion       = 1
	sessionAffinitySaveInterval      = 30 * time.Second
	sessionAffinityRegistrationLimit = 10 * time.Second
	sessionAffinityRegistrationGrace = time.Minute
)

type sessionAffinityFile struct {
	Version int `json:"version"`
	coreauth.SessionAffinitySnapshot
}

// sessionAffinityPersistence keeps session bindings on disk, so a restart does
// not move running conversations to another account and lose their prompt cache.
type sessionAffinityPersistence struct {
	manager *coreauth.Manager
	// registrationLimit bounds how long a slow provider can delay the start.
	registrationLimit time.Duration

	mu     sync.Mutex
	path   string // empty while disabled
	saved  [sha256.Size]byte
	failed bool
	stop   chan struct{} // nil until restore ran
	done   chan struct{}
	closed bool
}

// sessionAffinityPath returns the snapshot file, or "" when persistence is off.
// The name must not end in .json: the auth directory treats those as credentials.
func sessionAffinityPath(cfg *config.Config) string {
	if cfg == nil || !cfg.Routing.SessionAffinity || !cfg.Routing.SessionAffinityPersistence || cfg.Home.Enabled {
		return ""
	}
	dir, err := util.ResolveAuthDir(cfg.AuthDir)
	if err != nil || dir == "" {
		log.Warnf("session affinity: bindings are kept in memory only, auth directory unavailable: %v", err)
		return ""
	}
	return filepath.Join(dir, ".runtime", "session-affinity.cache")
}

// restoreSessionAffinity prepares stored bindings. It runs right before the
// server accepts requests and first registers the models of all credentials.
// They would otherwise register one by one behind the open port, and a session
// that returns before its own account would be sent to another one, which then
// has to rebuild the prompt cache.
func (s *Service) restoreSessionAffinity(ctx context.Context) {
	p := s.affinityPersistence
	if p == nil {
		return
	}
	if p.currentPath() == "" {
		p.restore(nil) // only starts the saver, which idles until the setting is enabled
		return
	}
	accounts, started := s.coreManager.List(), time.Now()
	registered := make(chan struct{})
	go func() {
		defer close(registered)
		s.registerModelsForAuthBatch(coreauth.WithSkipPersist(ctx), accounts)
	}()
	timer := time.NewTimer(p.registrationLimit)
	defer timer.Stop()
	complete := true
	select {
	case <-registered:
		log.Infof("session affinity: %d accounts ready in %s", len(accounts), time.Since(started).Round(time.Millisecond))
	case <-ctx.Done():
		return
	case <-timer.C:
		complete = false
	}
	p.restore(func(authID string) bool {
		auth, ok := s.coreManager.GetByID(authID)
		return ok && auth != nil && !auth.Disabled
	})
	if selector := p.selector(); !complete && selector != nil {
		log.Warnf("session affinity: some accounts are still registering after %s", p.registrationLimit)
		selector.KeepBindingsWhileRegistering(sessionAffinityRegistrationGrace, func(authID string) bool {
			return len(GlobalModelRegistry().GetModelsForClient(authID)) > 0
		})
	}
}

// restore loads the bindings of usable credentials and starts saving. Nothing
// is saved before, so a failed start cannot replace the file with an empty one.
func (p *sessionAffinityPersistence) restore(usable func(authID string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.stop != nil {
		return
	}
	if selector := p.selector(); selector != nil && p.path != "" {
		file, err := readSessionAffinityFile(p.path)
		switch {
		case err != nil:
			log.Warnf("session affinity: starting without stored bindings: %v", err)
		default:
			stored := len(file.Sessions) + len(file.Prefixes)
			file.Sessions = slices.DeleteFunc(file.Sessions, func(b coreauth.SessionBindingSnapshot) bool { return !usable(b.AuthID) })
			file.Prefixes = slices.DeleteFunc(file.Prefixes, func(b cliproxysession.PrefixBindingSnapshot) bool { return b.AuthID != "" && !usable(b.AuthID) })
			log.Infof("session affinity: restored %d of %d stored bindings", selector.Restore(file.SessionAffinitySnapshot), stored)
		}
	}
	p.stop, p.done = make(chan struct{}), make(chan struct{})
	go p.run(p.stop, p.done)
}

// readSessionAffinityFile returns an empty file when none was stored yet.
func readSessionAffinityFile(path string) (file sessionAffinityFile, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return file, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &file)
	}
	if err == nil && file.Version != sessionAffinityFileVersion {
		err = fmt.Errorf("unsupported version %d", file.Version)
	}
	return file, err
}

func (p *sessionAffinityPersistence) currentPath() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.path
}

func (p *sessionAffinityPersistence) selector() *coreauth.SessionAffinitySelector {
	if p == nil || p.manager == nil {
		return nil
	}
	selector, _ := p.manager.Selector().(*coreauth.SessionAffinitySelector)
	return selector
}

// configure applies the current setting. Memory is authoritative while running,
// so enabling never reads an old file, and disabling removes it.
func (p *sessionAffinityPersistence) configure(path string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.path == path {
		return
	}
	previous := p.path
	p.path, p.saved = path, [sha256.Size]byte{}
	if previous != "" {
		if err := os.Remove(previous); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warnf("session affinity: remove unused bindings file: %v", err)
		}
	}
}

func (p *sessionAffinityPersistence) run(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(sessionAffinitySaveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			p.save()
		}
	}
}

func (p *sessionAffinityPersistence) save() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.saveLocked()
	}
}

func (p *sessionAffinityPersistence) saveLocked() {
	selector := p.selector()
	if p.path == "" || p.stop == nil || selector == nil {
		return
	}
	snapshot := selector.Snapshot()
	// A replaced selector is cleared, so its snapshot may be empty.
	for current := p.selector(); current != selector; current = p.selector() {
		if selector = current; selector == nil {
			return
		}
		snapshot = selector.Snapshot()
	}
	data, err := json.Marshal(sessionAffinityFile{Version: sessionAffinityFileVersion, SessionAffinitySnapshot: snapshot})
	sum := sha256.Sum256(data)
	if err == nil && sum == p.saved {
		return
	}
	if err == nil {
		err = misc.WriteFileAtomic(p.path, data, 0o600)
	}
	if err != nil {
		if !p.failed {
			log.Warnf("session affinity: bindings not saved, will retry: %v", err)
		}
		p.failed = true
		return
	}
	if p.failed {
		log.Info("session affinity: bindings are saved again")
	}
	p.failed, p.saved = false, sum
}

// close saves once more and ends persistence. It must run before the selector
// stops, because stopping clears the bindings.
func (p *sessionAffinityPersistence) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.saveLocked()
	p.closed = true
	stop, done := p.stop, p.done
	p.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

// setRoutingSelector installs a selector for changed routing settings. With
// persistence on, the running bindings move to it.
func (s *Service) setRoutingSelector(next coreauth.Selector, keepBindings bool) {
	if keepBindings {
		previous, okPrevious := s.coreManager.Selector().(*coreauth.SessionAffinitySelector)
		replacement, okNext := next.(*coreauth.SessionAffinitySelector)
		if okPrevious && okNext && previous != replacement {
			replacement.Restore(previous.Snapshot())
		}
	}
	s.coreManager.SetSelector(next)
}

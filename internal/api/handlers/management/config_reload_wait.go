package management

import (
	"context"
	"errors"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
)

// globalProxyURLPath is the one setting whose write answers only once the running
// service uses the saved value, because callers send their next request right after
// the answer.
const globalProxyURLPath = "requests/proxy-url"

// configReloadWait bounds how long an answer waits for the running service.
var configReloadWait = 20 * time.Second

// waitForConfigReload is reloadConfigAfterManagementSave with an end to the wait. A
// reload that takes longer, or whose caller leaves, goes on, because stopping it
// halfway leaves a mixed state.
func (h *Handler) waitForConfigReload(ctx context.Context, snapshot configReloadSnapshot) error {
	ctx = context.WithoutCancel(ctx)
	done := make(chan error, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.WithField("panic", recovered).Error("management: config reload panicked")
				done <- errors.New("the reload failed")
			}
		}()
		done <- h.reloadConfigAfterManagementSave(ctx, snapshot)
	}()
	timer := time.NewTimer(configReloadWait)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("the reload did not finish within %s and may still finish later", configReloadWait)
	}
}

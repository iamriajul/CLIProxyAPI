package executor

import (
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

// codexVideoOptions resolves the hosted read limits. The soundtrack is offered
// only to models whose catalog entry accepts audio.
func (e *CodexExecutor) codexVideoOptions(model string) codexvideo.Options {
	var limits config.CodexVideoLimits
	if e.cfg != nil {
		limits = e.cfg.CodexVideoLimits
	}
	limits = limits.WithDefaults()
	info := registry.LookupModelInfo(thinking.ParseSuffix(model).ModelName, "codex")
	return codexvideo.Options{
		MaxReads:      limits.MaxReads,
		MaxFrames:     limits.MaxFramesPerRead,
		MaxMediaBytes: limits.MaxMediaMB << 20,
		Resolution:    limits.Resolution,
		Audio:         info != nil && slices.Contains(info.SupportedInputModalities, "audio"),
	}
}

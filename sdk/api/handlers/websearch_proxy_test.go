package handlers

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/websearch"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestWebSearchConfigKeepsTheGlobalProxyApart(t *testing.T) {
	const global, search, request = "http://global.example:1", "http://search.example:2", "http://request.example:3"
	for name, tt := range map[string]struct{ search, request, wantProxy, wantGlobal string }{
		"global only":   {"", "", "", global},
		"search proxy":  {search, request, search, ""},
		"search direct": {"direct", "", "direct", ""},
		"request's own": {"", request, request, ""},
	} {
		h := &BaseAPIHandler{Cfg: &config.SDKConfig{ProxyURL: global, WebSearch: websearch.Config{Enabled: true, ProxyURL: tt.search}}}
		got, on := h.websearchConfigFor(coreexecutor.Options{ProxyURL: tt.request}, nil)
		if !on || got.ProxyURL != tt.wantProxy || got.GlobalProxyURL != tt.wantGlobal {
			t.Errorf("%s: proxy %q, global %q; want %q, %q", name, got.ProxyURL, got.GlobalProxyURL, tt.wantProxy, tt.wantGlobal)
		}
	}
}

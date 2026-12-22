package claude

// ManualCodeRedirectURI is Anthropic's hosted page that shows the code to copy. The
// official CLI uses it when no local browser can call back.
const ManualCodeRedirectURI = "https://platform.claude.com/oauth/code/callback"

// UseManualCodeRedirect sends the browser to the hosted code page instead of localhost.
func (o *ClaudeAuth) UseManualCodeRedirect() { o.manualRedirect = true }

func (o *ClaudeAuth) redirectURI() string {
	if o != nil && o.manualRedirect {
		return ManualCodeRedirectURI
	}
	return RedirectURI
}

package commands

import (
	"net/url"
	"strings"
)

// networkFailureHint returns a hint naming the agent-sandbox setting for a
// network-class failure, or "" when it does not apply.
//
// The trap it targets: under an agent sandbox (e.g. Claude Code's Bash tool)
// a Metabase host outside the sandbox's network allowlist fails with a raw
// dial/connection error and nothing pointing at the actual cause. The hint
// is offered when mbx runs in agent mode (CLAUDECODE=1 / MBX_AGENT_MODE=1)
// and the request targeted a non-local host — it names that host, taken from
// the failed request's URL. Outside agent mode there is no sandbox to blame,
// and a local host is never behind the allowlist, so both get no hint.
func networkFailureHint(rawURL string) string {
	if !agentMode() {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "", "localhost", "127.0.0.1", "::1":
		return ""
	}
	return "network failure reaching " + host + " — if running under an agent sandbox (e.g. Claude Code's Bash tool), this host needs dangerouslyDisableSandbox: true or an entry in the sandbox's network allowlist; a forgotten sandbox flag is the most common cause of this error"
}

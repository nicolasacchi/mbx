package commands

import (
	"net"
	"net/url"
	"strings"
)

// networkFailureHint returns a hint naming the sandbox setting when a
// network-class failure's request URL targets a remote host. A Metabase host
// usually sits outside an agent's default Bash sandbox network allowlist, and
// a forgotten dangerouslyDisableSandbox surfaces as a raw dial failure with
// nothing pointing at the cause. Returns
// "" for a local instance or when there is no host.
func networkFailureHint(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if host == "" || strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() {
		return ""
	}
	return "network failure reaching " + host + " — if running under an agent sandbox (e.g. Claude Code's Bash tool), this host needs dangerouslyDisableSandbox: true; a forgotten sandbox flag is the most common cause of this error"
}

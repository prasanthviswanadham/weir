package cli

import (
	"net"
	"testing"
)

func TestCodespaceURL(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8090}
	env := map[string]string{"CODESPACE_NAME": "fuzzy-space-abc", "GITHUB_CODESPACES_PORT_FORWARDING_DOMAIN": "app.github.dev"}
	if got, want := codespaceURL(func(k string) string { return env[k] }, addr), "https://fuzzy-space-abc-8090.app.github.dev/"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := codespaceURL(func(string) string { return "" }, addr); got != "" {
		t.Fatalf("outside a codespace got %q", got)
	}
}

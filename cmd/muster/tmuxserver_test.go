package main

import (
	"strings"
	"testing"
)

func TestTmuxServerName(t *testing.T) {
	a := tmuxServerName("/var/lib/a", "")
	if a == "" || !strings.HasPrefix(a, "muster-") {
		t.Fatalf("derived name %q", a)
	}
	if a != tmuxServerName("/var/lib/a/", "") {
		t.Error("the same directory must always be the same server")
	}
	if a == tmuxServerName("/var/lib/b", "") {
		t.Error("two state directories must not share a server")
	}
	if got := tmuxServerName("", ""); got != "muster" {
		t.Errorf("no state directory: %q", got)
	}
	if got := tmuxServerName("/x", " mine "); got != "mine" {
		t.Errorf("an explicit name wins: %q", got)
	}
	if got := tmuxServerName("/x", "default"); got != "" {
		t.Errorf("\"default\" keeps the multiplexer's default server: %q", got)
	}
}

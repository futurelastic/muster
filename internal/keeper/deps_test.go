package keeper

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestNoDriverDependency is acceptance oracle 4: the keeper is free of any
// agent protocol, so its dependency list must not name internal/drivers.
func TestNoDriverDependency(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		if os.Getenv("MUSTER_KEEPER_INTEGRATION") == "1" {
			t.Fatal(err)
		}
		t.Skip("go tool not on PATH")
	}
	out, err := exec.Command(goBin, "list", "-deps", "github.com/futurelastic/muster/internal/keeper").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v: %s", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasSuffix(strings.TrimSpace(line), "internal/drivers") ||
			strings.Contains(strings.TrimSpace(line), "internal/drivers/") {
			t.Fatalf("internal/keeper depends on a driver: %s", line)
		}
	}
}

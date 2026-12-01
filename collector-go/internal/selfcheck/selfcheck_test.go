package selfcheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Runs the offline checks in a child process whose environment has NO
// system CA roots (SSL_CERT_FILE/SSL_CERT_DIR point at an empty dir), the
// situation of the node:24-slim image that crash-looped production on
// 2026-12-01. Passing proves the embedded fallback roots are linked in.
func TestOfflineWithoutSystemRoots(t *testing.T) {
	if os.Getenv("SELFCHECK_CHILD") == "1" {
		for _, r := range Offline() {
			if r.Err != nil {
				t.Errorf("%s: %v", r.Name, r.Err)
			}
		}
		return
	}
	empty := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=TestOfflineWithoutSystemRoots", "-test.v")
	cmd.Env = append(os.Environ(), "SELFCHECK_CHILD=1",
		"SSL_CERT_FILE="+filepath.Join(empty, "none.crt"), "SSL_CERT_DIR="+empty)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("offline checks failed without system roots:\n%s", out)
	}
}

func TestOfflineWithSystemRoots(t *testing.T) {
	for _, r := range Offline() {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
	}
}

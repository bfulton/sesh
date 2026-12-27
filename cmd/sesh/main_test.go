package main

import (
	"os"
	"strings"
	"testing"
)

// TestMain runs the tests without the sesh settings of the shell they are
// started in. The process that a hook hands its save to is this program too.
func TestMain(m *testing.M) {
	if os.Getenv("SESH_HOOK_DETACHED") != "" && len(os.Args) == 2 && os.Args[1] == "hook" {
		main()
		return
	}
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "SESH_") {
			os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}

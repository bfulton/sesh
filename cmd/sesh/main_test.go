package main

import (
	"os"
	"strings"
	"testing"
)

// TestMain runs the tests without the sesh settings of the shell they are
// started in.
func TestMain(m *testing.M) {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "SESH_") {
			os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}

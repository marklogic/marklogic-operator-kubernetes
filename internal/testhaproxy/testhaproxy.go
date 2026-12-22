// Package testhaproxy locates the HAProxy binary that integration tests run against.
package testhaproxy

import (
	"os"
	"os/exec"
	"testing"
)

// RequiredEnv turns a missing HAProxy binary from a skip into a failure, so that CI
// cannot silently lose the only tests that exercise a real HAProxy.
const RequiredEnv = "HAPROXY_INTEGRATION"

// Binary returns the path of the haproxy binary. When it is missing the test is skipped,
// unless HAPROXY_INTEGRATION=required, in which case it fails.
func Binary(t testing.TB) string {
	t.Helper()
	binary, err := exec.LookPath("haproxy")
	if err == nil {
		return binary
	}
	if os.Getenv(RequiredEnv) == "required" {
		t.Fatalf("%s=required but the haproxy binary is not on PATH: %v", RequiredEnv, err)
	}
	t.Skipf("integration test requires the haproxy binary (set %s=required to fail instead)", RequiredEnv)
	return ""
}

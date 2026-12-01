package testhaproxy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBinaryFindsHAProxyOnPath(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "haproxy")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if got := Binary(t); got != fake {
		t.Fatalf("got %q, want %q", got, fake)
	}
}

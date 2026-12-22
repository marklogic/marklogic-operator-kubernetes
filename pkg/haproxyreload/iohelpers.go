// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package haproxyreload

import (
	"errors"
	"io"
	"log"
	"os"

	"golang.org/x/sys/unix"
)

// logf writes a diagnostic line to the current os.Stderr.
func logf(format string, args ...any) {
	log.New(os.Stderr, "", 0).Printf(format, args...)
}

// closeLogged closes c for cleanup paths where the caller has nothing better to do with a failure.
func closeLogged(c io.Closer, what string) {
	if err := c.Close(); err != nil {
		logf("haproxy-reloader: closing %s: %v", what, err)
	}
}

// removeLogged deletes a temporary file; a file that was already renamed away is not an error.
func removeLogged(name string) {
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		logf("haproxy-reloader: removing %s: %v", name, err)
	}
}

// unlockLogged releases the advisory lock held on file.
func unlockLogged(file *os.File) {
	if err := unix.Flock(int(file.Fd()), unix.LOCK_UN); err != nil {
		logf("haproxy-reloader: releasing reload lock: %v", err)
	}
}

// readBodyPreview returns up to 4096 bytes of an error response, noting a failed read.
func readBodyPreview(body io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(body, 4096))
	if err != nil {
		return string(data) + " (response body unreadable: " + err.Error() + ")"
	}
	return string(data)
}

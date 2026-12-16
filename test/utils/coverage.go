// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"fmt"
	"sort"
	"sync"
	"testing"
)

var skippedChecks struct {
	sync.Mutex
	reasons []string
}

// SkipCheckf preserves blocked subtests in the suite summary even when Go
// reports their parent as passing. Top-level skips use the normal tracker.
func SkipCheckf(t *testing.T, format string, args ...any) {
	t.Helper()
	reason := fmt.Sprintf(format, args...)
	skippedChecks.Lock()
	skippedChecks.reasons = append(skippedChecks.reasons, t.Name()+" — "+reason)
	skippedChecks.Unlock()
	t.Skip(reason)
}

func PrintSkippedChecks() {
	skippedChecks.Lock()
	defer skippedChecks.Unlock()
	if len(skippedChecks.reasons) == 0 {
		return
	}
	sort.Strings(skippedChecks.reasons)
	fmt.Printf("Skipped subtests (%d), excluded from top-level counts:\n", len(skippedChecks.reasons))
	for _, reason := range skippedChecks.reasons {
		fmt.Println("  -", reason)
	}
}

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"fmt"
	"time"
)

// TaskServerReadiness tracks the two independent reads after the drain fixture
// requests one thread. A slow first propagation may be retried, but a confirmed
// setting must never be silently restored by another save.
type TaskServerReadiness struct {
	bootstrapReady, targetReady time.Time
	mismatchSince               time.Time
	stable                      int
}

// ReadFailed interrupts consecutive observations without erasing a prior success.
func (r *TaskServerReadiness) ReadFailed() {
	r.stable = 0
	r.mismatchSince = time.Time{}
}

// Bootstrap permits another save only after 30 seconds of continuous mismatch
// before the first successful bootstrap read.
func (r *TaskServerReadiness) Bootstrap(now time.Time, threads uint64) (save bool, err error) {
	if threads == 1 {
		if r.bootstrapReady.IsZero() {
			r.bootstrapReady = now
		}
		r.mismatchSince = time.Time{}
		return false, nil
	}
	if !r.bootstrapReady.IsZero() {
		return false, taskServerRegression("bootstrap", r.bootstrapReady, now, threads)
	}
	if r.mismatchSince.IsZero() {
		r.mismatchSince = now
	} else if now.Sub(r.mismatchSince) >= 30*time.Second {
		r.mismatchSince = time.Time{}
		return true, nil
	}
	return false, nil
}

// Target is called after a successful bootstrap read on the same polling pass.
func (r *TaskServerReadiness) Target(now time.Time, threads uint64) (ready bool, err error) {
	if threads != 1 {
		r.stable = 0
		if !r.targetReady.IsZero() {
			return false, taskServerRegression("target", r.targetReady, now, threads)
		}
		return false, nil
	}
	if r.targetReady.IsZero() {
		r.targetReady = now
	}
	r.stable++
	return r.stable >= 3, nil
}

func taskServerRegression(role string, first, now time.Time, threads uint64) error {
	return fmt.Errorf("Task Server regression on %s: threads changed from 1 to %d, %s after first confirmation",
		role, threads, now.Sub(first).Round(time.Millisecond))
}

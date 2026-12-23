// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"strings"
	"testing"
	"time"
)

func TestTaskServerReadinessPropagation(t *testing.T) {
	start := time.Unix(100, 0)
	var r TaskServerReadiness
	bootstrap := func(seconds int, count uint64, wantSave bool) {
		t.Helper()
		save, err := r.Bootstrap(start.Add(time.Duration(seconds)*time.Second), count)
		if err != nil || save != wantSave {
			t.Fatalf("bootstrap at %ds: save=%t, err=%v, want save=%t", seconds, save, err, wantSave)
		}
	}
	bootstrap(0, 16, false)
	bootstrap(29, 16, false)
	r.ReadFailed() // A read failure interrupts the 30-second window.
	bootstrap(31, 16, false)
	bootstrap(60, 16, false)
	bootstrap(61, 16, true)
	bootstrap(62, 16, false)

	// Target propagation may lag behind bootstrap, even across a save window.
	check := func(seconds int, count uint64, wantReady bool) {
		t.Helper()
		bootstrap(seconds, 1, false)
		ready, err := r.Target(start.Add(time.Duration(seconds)*time.Second), count)
		if err != nil || ready != wantReady {
			t.Fatalf("target at %ds: ready=%t, err=%v, want ready=%t", seconds, ready, err, wantReady)
		}
	}
	check(63, 16, false)
	check(95, 16, false)
	check(97, 1, false)
	check(99, 1, false)
	r.ReadFailed() // A transient read failure requires three new successful pairs.
	check(101, 1, false)
	check(103, 1, false)
	check(105, 1, true)
}

func TestTaskServerReadinessRegression(t *testing.T) {
	start := time.Unix(100, 0)
	for _, role := range []string{"bootstrap", "target"} {
		t.Run(role, func(t *testing.T) {
			var r TaskServerReadiness
			if save, err := r.Bootstrap(start, 1); err != nil || save {
				t.Fatalf("initial bootstrap confirmation: save=%t, err=%v", save, err)
			}
			var allowed bool
			var err error
			if role == "bootstrap" {
				// Even if the target has never confirmed, another save would
				// conceal the loss of a previously observed bootstrap setting.
				r.ReadFailed()
				allowed, err = r.Bootstrap(start.Add(31*time.Second), 16)
			} else {
				if ready, err := r.Target(start.Add(time.Second), 1); err != nil || ready {
					t.Fatalf("initial target confirmation: ready=%t, err=%v", ready, err)
				}
				r.ReadFailed()
				if save, err := r.Bootstrap(start.Add(32*time.Second), 1); err != nil || save {
					t.Fatalf("bootstrap after read failure: save=%t, err=%v", save, err)
				}
				allowed, err = r.Target(start.Add(32*time.Second), 16)
			}
			if allowed || err == nil || !strings.Contains(err.Error(), "regression on "+role) ||
				!strings.Contains(err.Error(), "from 1 to 16") || !strings.Contains(err.Error(), "31s") {
				t.Fatalf("expected a timed regression and no save or readiness, got allowed=%t, err=%v", allowed, err)
			}
		})
	}
}

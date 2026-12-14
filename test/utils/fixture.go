// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"fmt"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CreateTestFixture registers cleanup only for the object created by this test.
// Create parent objects first so cleanup runs in dependency order.
func CreateTestFixture(ctx context.Context, t *testing.T, c client.Client, obj client.Object) error {
	t.Helper()
	return createTestFixture(ctx, t, c, obj, nil)
}

// A parent fixture may have to stay if a child could not safely release storage.
func createTestFixture(ctx context.Context, t *testing.T, c client.Client, obj client.Object, retain func() bool) error {
	t.Helper()
	if err := c.Create(ctx, obj); err != nil {
		return fmt.Errorf("create %T %s: %w", obj, client.ObjectKeyFromObject(obj), err)
	}
	if obj.GetUID() == "" {
		return fmt.Errorf("created %T %s without a UID, refusing cleanup", obj, client.ObjectKeyFromObject(obj))
	}

	// A later Get or Update can overwrite the caller's copy, including its UID.
	created := obj.DeepCopyObject().(client.Object)
	t.Cleanup(func() {
		if retain != nil && retain() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := deleteFixture(ctx, c, created); err != nil {
			t.Errorf("fixture cleanup failed: %v", err)
		}
	})
	return nil
}

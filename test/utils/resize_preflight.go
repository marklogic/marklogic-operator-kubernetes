// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CheckResizeStorageClass checks the class the test PVCs will actually use.
// A failed lookup cannot establish that volume expansion is unsupported.
func CheckResizeStorageClass(ctx context.Context, t *testing.T, reader client.Reader) {
	t.Helper()
	required := os.Getenv("E2E_RUNTIME") == "eks" || strings.EqualFold(os.Getenv("E2E_REQUIRE_VOLUME_RESIZE"), "true")
	reason, err := resizePreflight(ctx, reader, required)
	if err != nil {
		t.Fatalf("volume resize preflight: %v", err)
	}
	if reason != "" {
		SkipCheckf(t, "Skipping volume resize test: %s", reason)
	}
}

func resizePreflight(ctx context.Context, reader client.Reader, required bool) (string, error) {
	var classes storagev1.StorageClassList
	if err := reader.List(ctx, &classes); err != nil {
		return "", fmt.Errorf("list StorageClasses: %w", err)
	}
	var selected *storagev1.StorageClass
	for i := range classes.Items {
		sc := &classes.Items[i]
		if sc.Annotations["storageclass.kubernetes.io/is-default-class"] != "true" &&
			sc.Annotations["storageclass.beta.kubernetes.io/is-default-class"] != "true" {
			continue
		}
		if selected != nil {
			return "", fmt.Errorf("multiple default StorageClasses found (%s, %s)", selected.Name, sc.Name)
		}
		selected = sc
	}
	reason := "no default StorageClass found"
	if selected != nil {
		if selected.AllowVolumeExpansion != nil && *selected.AllowVolumeExpansion {
			return "", nil
		}
		reason = fmt.Sprintf("default StorageClass %q does not allow volume expansion", selected.Name)
	}
	if required {
		return "", fmt.Errorf("volume resize is required but %s", reason)
	}
	return reason, nil
}

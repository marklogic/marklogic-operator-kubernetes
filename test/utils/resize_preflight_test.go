// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"errors"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type resizeReader struct {
	client.Reader
	classes []storagev1.StorageClass
	err     error
}

func (r resizeReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*storagev1.StorageClassList).Items = r.classes
	return r.err
}

func TestResizePreflight(t *testing.T) {
	enabled, disabled := true, false
	sc := func(name, annotation string, expansion *bool) storagev1.StorageClass {
		return storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			annotation + "/is-default-class": "true",
		}}, AllowVolumeExpansion: expansion}
	}
	const ga = "storageclass.kubernetes.io"
	expandable := sc("gp3", ga, &enabled)
	legacy := sc("csi", "storageclass.beta.kubernetes.io", &enabled)
	for _, tc := range []struct {
		name                   string
		classes                []storagev1.StorageClass
		queryErr               error
		wantError, unsupported bool
	}{
		{"forbidden", nil, errors.New("forbidden"), true, false},
		{"timeout", nil, context.DeadlineExceeded, true, false},
		{"ambiguous", []storagev1.StorageClass{expandable, legacy}, nil, true, false},
		{"missing", []storagev1.StorageClass{{AllowVolumeExpansion: &enabled}}, nil, false, true},
		{"disabled", []storagev1.StorageClass{sc("gp2", ga, &disabled)}, nil, false, true},
		{"unset", []storagev1.StorageClass{sc("gp2", ga, nil)}, nil, false, true},
		{"enabled", []storagev1.StorageClass{expandable}, nil, false, false},
		{"legacy", []storagev1.StorageClass{legacy}, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, required := range []bool{false, true} {
				reason, err := resizePreflight(t.Context(), resizeReader{classes: tc.classes, err: tc.queryErr}, required)
				if (err != nil) != (tc.wantError || (required && tc.unsupported)) || (reason != "") != (tc.unsupported && !required) {
					t.Errorf("required=%t, skip reason=%q, err=%v", required, reason, err)
				}
				if tc.queryErr != nil && !errors.Is(err, tc.queryErr) {
					t.Errorf("lost query error: %v", err)
				}
			}
		})
	}
}

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestEKSRefusesNameOnlyCleanup(t *testing.T) {
	t.Setenv("E2E_RUNTIME", "eks")
	// The legacy path must refuse even before constructing a client.
	if err := DeleteNS(context.Background(), nil, "fixture"); err == nil {
		t.Fatal("allowed EKS namespace cleanup without its original UID")
	}
}

func TestEKSFixtureFailureAndDeniedCleanup(t *testing.T) {
	// Isolate a deliberately failed assertion and verify both errors survive.
	const child = "ML_EKS_FIXTURE_FAILURE_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestEKSFixtureFailureAndDeniedCleanup$")
		cmd.Env = append(os.Environ(), child+"=1", "E2E_RUNTIME=eks")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "fixture assertion failed") ||
			strings.Count(string(out), "cleanup denied") != 1 || !strings.Contains(string(out), "fixture cleanup failed") {
			t.Fatalf("missing or repeated failure: %v\n%s", err, out)
		}
		return
	}

	c := interceptor.NewClient(clusterClient(t), interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			if pre == nil || pre.UID == nil || *pre.UID != "uid-fixture" {
				return errors.New("missing original namespace UID")
			}
			return apierrors.NewForbidden(corev1.Resource("namespaces"), obj.GetName(), errors.New("cleanup denied"))
		},
	})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fixture"}}
	if err := CreateTestFixture(context.Background(), t, c, ns); err != nil {
		t.Fatal(err)
	}
	t.Fatal("fixture assertion failed")
}

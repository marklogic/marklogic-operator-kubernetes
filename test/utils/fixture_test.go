// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCreateTestFixtureRejectsUnownedObjects(t *testing.T) {
	existing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "existing", UID: "other"}}
	c := interceptor.NewClient(watchedClient(t, existing), interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			t.Errorf("unexpected cleanup of %s", obj.GetName())
			return nil
		},
	})
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: existing.Name}}
	if err := CreateTestFixture(ctx, t, c, ns); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("expected creation conflict, got %v", err)
	}
	// The fake client does not generate UIDs.
	ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "no-uid"}}
	if err := CreateTestFixture(ctx, t, c, ns); err == nil || !strings.Contains(err.Error(), "UID") {
		t.Fatalf("accepted a fixture without a UID: %v", err)
	}
}

func TestCreateTestFixtureCleanupOrder(t *testing.T) {
	var deleted []string
	base := watchedClient(t)
	c := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			obj.SetUID(types.UID("created-" + obj.GetName()))
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, bounded := ctx.Deadline(); !bounded || ctx.Err() != nil {
				t.Errorf("expected an independent bounded cleanup context, got %v", ctx)
			}
			pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			if pre == nil || pre.UID == nil || *pre.UID != types.UID("created-"+obj.GetName()) {
				t.Errorf("missing original UID precondition for %s", obj.GetName())
			}
			deleted = append(deleted, obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	})
	t.Run("setup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "parent"}}
		child := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "child", Namespace: ns.Name}}
		for _, obj := range []client.Object{ns, child} {
			if err := CreateTestFixture(ctx, t, c, obj); err != nil {
				t.Fatal(err)
			}
		}
		if err := base.Delete(ctx, child); err != nil { // Already gone during cleanup.
			t.Fatal(err)
		}
		ns.Name, ns.UID = "reused", "different"
	})
	if !slices.Equal(deleted, []string{"child", "parent"}) {
		t.Fatalf("unexpected cleanup order: %v", deleted)
	}
}

func TestCreateTestFixturePreservesReplacementOnSkip(t *testing.T) {
	// This cleanup must fail the skipped test. Isolate that expected failure.
	const child = "ML_FIXTURE_CONFLICT_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCreateTestFixturePreservesReplacementOnSkip$")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "fixture UID conflict") || !strings.Contains(string(out), "replacement preserved") {
			t.Fatalf("expected cleanup to report the conflict and preserve the replacement: %v\n%s", err, out)
		}
		return
	}

	ctx := context.Background()
	base := watchedClient(t)
	c := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			// The fake client ignores UID preconditions. Emulate the API server.
			pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			if pre != nil && pre.UID != nil && *pre.UID == "original" {
				return apierrors.NewConflict(corev1.Resource("namespaces"), obj.GetName(), errors.New("fixture UID conflict"))
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fixture", UID: "original"}}
	key := client.ObjectKeyFromObject(ns)
	t.Cleanup(func() {
		var live corev1.Namespace
		if err := base.Get(ctx, key, &live); err == nil && live.UID == "replacement" {
			t.Log("replacement preserved")
		}
	})
	if err := CreateTestFixture(ctx, t, c, ns); err != nil {
		t.Fatal(err)
	}
	if err := base.Delete(ctx, ns); err != nil {
		t.Fatal(err)
	}
	ns.UID, ns.ResourceVersion = "replacement", ""
	if err := base.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	t.Skip("setup skipped")
}

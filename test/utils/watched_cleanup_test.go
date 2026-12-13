// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func watchedClient(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, marklogicv1.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func TestCleanupWatchedWorkload(t *testing.T) {
	const ns = "ml-ns-haproxy"
	ctx := context.Background()
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: ns, Name: name, UID: "test-uid"}
	}
	t.Run("only the fixture and its claim", func(t *testing.T) {
		cluster := &marklogicv1.MarklogicCluster{ObjectMeta: meta("marklogicclusters")}
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: meta("datadir-ml-0")}
		claim.Labels = map[string]string{"app.kubernetes.io/instance": "ml", "app.kubernetes.io/managed-by": "marklogic-operator"}
		other := &corev1.PersistentVolumeClaim{ObjectMeta: meta("unrelated")}
		c := watchedClient(t, cluster, claim, other, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "ml-0"}})
		if err := CleanupWatchedWorkload(ctx, c, ns); err != nil {
			t.Fatal(err)
		}
		for _, obj := range []client.Object{cluster, claim} {
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
				t.Fatalf("expected %T removed, got %v", obj, err)
			}
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(other), other); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unrelated claim with the same name is preserved", func(t *testing.T) {
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: meta("datadir-ml-0")}
		claim.Namespace = "ml-ns-haproxy-path"
		c := watchedClient(t, claim)
		if err := CleanupWatchedWorkload(ctx, c, claim.Namespace); err == nil || !strings.Contains(err.Error(), "unrelated PVC") {
			t.Fatalf("unexpected cleanup result: %v", err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("replacement claim survives cleanup", func(t *testing.T) {
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: meta("datadir-ml-0")}
		claim.Labels = map[string]string{"app.kubernetes.io/instance": "ml", "app.kubernetes.io/managed-by": "marklogic-operator"}
		original := watchedClient(t, claim)
		deletes := 0
		c := interceptor.NewClient(original, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deletes++
				options := (&client.DeleteOptions{}).ApplyOptions(opts)
				if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != claim.UID {
					t.Fatal("missing expected UID precondition")
				}
				if err := c.Delete(ctx, obj, opts...); err != nil {
					return err
				}
				replacement := claim.DeepCopy()
				replacement.UID, replacement.ResourceVersion = "replacement", ""
				return c.Create(ctx, replacement)
			},
		})
		if err := CleanupWatchedWorkload(ctx, c, ns); err == nil || !strings.Contains(err.Error(), "replaced") || deletes != 1 {
			t.Fatalf("cleanup result: %v, deletes: %d", err, deletes)
		}
	})
	t.Run("log namespace retains PVC", func(t *testing.T) {
		cluster := &marklogicv1.MarklogicCluster{ObjectMeta: metav1.ObjectMeta{Name: "ml-custom-filters", Namespace: "ml-ns-log", UID: "c1"}}
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "datadir-lognode-0", Namespace: "ml-ns-log"}}
		c := watchedClient(t, cluster, claim)
		if err := CleanupWatchedWorkload(ctx, c, "ml-ns-log"); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("refuse unknown workloads before any delete", func(t *testing.T) {
		cluster := &marklogicv1.MarklogicCluster{ObjectMeta: meta("marklogicclusters")}
		c := watchedClient(t, cluster, &marklogicv1.MarklogicCluster{ObjectMeta: meta("foreign")})
		for _, namespace := range []string{ns, "", "default"} {
			if err := CleanupWatchedWorkload(ctx, c, namespace); err == nil {
				t.Fatalf("accepted %q", namespace)
			}
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("timeout reports remaining object without deleting its claim", func(t *testing.T) {
		for _, obj := range []client.Object{
			&corev1.Pod{ObjectMeta: meta("ml-0")},
			&appsv1.StatefulSet{ObjectMeta: meta("ml")},
			&marklogicv1.MarklogicCluster{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "marklogicclusters", UID: "test", Finalizers: []string{"example.test/hold"}}},
		} {
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: meta("datadir-ml-0")}
			c := watchedClient(t, obj, claim)
			bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			err := CleanupWatchedWorkload(bounded, c, ns)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), ns+"/"+obj.GetName()) {
				t.Fatalf("missing timeout detail for %T: %v", obj, err)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("API errors fail cleanup", func(t *testing.T) {
		failure := errors.New("API unavailable")
		for action, fn := range map[string]interceptor.Funcs{
			"pod list": {List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PodList); ok {
					return failure
				}
				return c.List(ctx, list, opts...)
			}},
			"delete": {Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return failure }},
			"claim lookup": {Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return failure
			}},
		} {
			c := interceptor.NewClient(watchedClient(t, &marklogicv1.MarklogicCluster{ObjectMeta: meta("marklogicclusters")}), fn)
			if err := CleanupWatchedWorkload(ctx, c, ns); !errors.Is(err, failure) {
				t.Fatalf("%s: %v", action, err)
			}
		}
	})
}

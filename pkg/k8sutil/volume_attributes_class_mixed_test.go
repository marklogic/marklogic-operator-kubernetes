// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestVolumeAttributesClassMixedFailure(t *testing.T) {
	for _, name := range []string{"missing class", "unsupported API"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			op, sts, _, first := liveVolumeAttributesClassFixture(t)
			c := op.Client
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			class := &storagev1.VolumeAttributesClass{}
			if name == "missing class" {
				must(c.Get(ctx, client.ObjectKey{Name: "premium"}, class))
				must(c.Delete(ctx, class))
			} else {
				op.VACValidator = NewVolumeAttributesClassValidator(c, &vacDiscoveryStub{})
			}
			reconcile := func() error {
				t.Helper()
				next, err := op.ReconcileVolumeAttributesClasses()
				if next.RequeueAfter != 30*time.Second {
					t.Fatalf("unexpected retry interval %s, error %v", next.RequeueAfter, err)
				}
				return err
			}
			must(reconcile())

			// Only the first PVC has a recoverable VAC failure. The second must
			// still surface ownership or API errors without changing either PVC.
			op.MarklogicGroup.Spec.Replicas = ptr.To(int32(2))
			sts.Spec.Replicas = ptr.To(int32(2))
			must(c.Update(ctx, op.MarklogicGroup))
			must(c.Update(ctx, sts))
			second := first.DeepCopy()
			second.Name, second.UID, second.ResourceVersion = "datadir-dnode-1", "another-uid", ""
			second.Annotations[dataPVCGroupUIDAnnotation] = "another-group"
			must(c.Create(ctx, second))
			if err := reconcile(); err == nil || !strings.Contains(err.Error(), second.Name+" belongs to a different group UID") {
				t.Fatalf("lost the second PVC's ownership error: %v", err)
			}

			conflict := apierrors.NewConflict(corev1.Resource("persistentvolumeclaims"), second.Name, errors.New("concurrent update"))
			op.APIReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key == client.ObjectKeyFromObject(second) {
						return conflict
					}
					return next.Get(ctx, key, obj, opts...)
				},
			})
			if err := reconcile(); !errors.Is(err, conflict) {
				t.Fatalf("lost the second PVC's API conflict: %v", err)
			}
			op.APIReader = c
			for _, claim := range []*corev1.PersistentVolumeClaim{first, second} {
				live := &corev1.PersistentVolumeClaim{}
				must(c.Get(ctx, client.ObjectKeyFromObject(claim), live))
				if live.UID != claim.UID || ptr.Deref(live.Spec.VolumeAttributesClassName, "") != "standard" {
					t.Fatalf("unexpected change to PVC %s while waiting", claim.Name)
				}
			}

			// Clearing only the real error restores the scheduled retry. Once
			// the class is available, request the change and wait for CSI.
			must(c.Delete(ctx, second))
			must(reconcile())
			if name == "missing class" {
				class.ResourceVersion = ""
				must(c.Create(ctx, class))
			} else {
				op.VACValidator = NewVolumeAttributesClassValidator(c, vacDiscoveryFor("v1"))
			}
			must(reconcile())
			must(c.Get(ctx, client.ObjectKeyFromObject(first), first))
			if ptr.Deref(first.Spec.VolumeAttributesClassName, "") != "premium" || ptr.Deref(first.Status.CurrentVolumeAttributesClassName, "") != "standard" {
				t.Fatal("expected a new VAC request without reporting CSI completion")
			}
		})
	}
}

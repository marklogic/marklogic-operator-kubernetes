// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/k8sutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type vacDiscovery struct{}

func (vacDiscovery) ServerResourcesForGroupVersion(version string) (*metav1.APIResourceList, error) {
	return &metav1.APIResourceList{
		GroupVersion: version,
		APIResources: []metav1.APIResource{{Name: "volumeattributesclasses", Kind: "VolumeAttributesClass"}},
	}, nil
}

func TestGroupVACErrorPropagation(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, storagev1.AddToScheme, marklogicv1.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	group := newPersistentGroup("test", "dnode", "10Gi", appsv1.OnDeleteStatefulSetStrategyType)
	group.UID, group.Generation = "group-uid", 1
	group.Spec.GroupConfig = &marklogicv1.GroupConfig{Name: "Default"}
	group.Spec.HugePages = &marklogicv1.HugePages{}
	group.Spec.LogCollection = &marklogicv1.LogCollection{}
	group.Spec.Persistence.VolumeAttributesClassName = ptr.To("missing")
	group.Status.Conditions = []metav1.Condition{{
		Type: k8sutil.VolumeAttributesClassValidationCondition, Status: metav1.ConditionFalse,
		ObservedGeneration: group.Generation, Reason: "VACNotFound",
	}}
	conflict := apierrors.NewConflict(corev1.Resource("services"), group.Name, errors.New("concurrent update"))
	fail := true
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(group).WithObjects(group).
		WithIndex(&corev1.PersistentVolumeClaim{}, k8sutil.PrecreatedPVCGroupUIDIndex, k8sutil.PrecreatedPVCGroupUIDs).
		WithIndex(&corev1.Pod{}, k8sutil.PodPVCReferenceIndex, k8sutil.PodPVCReferences).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, service := obj.(*corev1.Service); service && fail {
					return conflict
				}
				if sts, ok := obj.(*appsv1.StatefulSet); ok {
					sts.UID = "sts-uid"
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &MarklogicGroupReconciler{
		Client: c, APIReader: c, Scheme: scheme, Log: logr.Discard(), Recorder: record.NewFakeRecorder(50),
		VACValidator: k8sutil.NewVolumeAttributesClassValidator(c, vacDiscovery{}),
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(group)}
	if result, err := r.Reconcile(t.Context(), req); !errors.Is(err, conflict) || !result.IsZero() {
		t.Fatalf("a VAC wait must not hide a real reconciliation conflict: %+v, %v", result, err)
	}
	fail = false
	if result, err := r.Reconcile(t.Context(), req); err != nil || result.RequeueAfter != 30*time.Second {
		t.Fatalf("expected the scheduled VAC retry after conflict recovery: %+v, %v", result, err)
	}
	if err := c.Get(t.Context(), req.NamespacedName, group); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(group.Status.Conditions, k8sutil.VolumeAttributesClassValidationCondition); cond == nil || cond.Reason != "VACNotFound" {
		t.Fatalf("expected the missing class to remain observable: %+v", cond)
	}
}

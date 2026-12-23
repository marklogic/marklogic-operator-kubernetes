// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package controller

import (
	"testing"

	ml "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestDynamicRoutingPodWatch(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{appsv1.AddToScheme, ml.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	meta := func(name, uid string, owner *metav1.OwnerReference) metav1.ObjectMeta {
		m := metav1.ObjectMeta{Name: name, UID: types.UID(uid), Namespace: "prod"}
		if owner != nil {
			m.OwnerReferences = []metav1.OwnerReference{*owner}
		}
		return m
	}
	cluster := &ml.MarklogicCluster{ObjectMeta: meta("parent", "c", nil)}
	group := &ml.MarklogicGroup{ObjectMeta: meta("dynamic", "g", metav1.NewControllerRef(cluster, ml.GroupVersion.WithKind("MarklogicCluster"))), Spec: ml.MarklogicGroupSpec{Name: "dynamic", IsDynamic: true}}
	sts := &appsv1.StatefulSet{ObjectMeta: meta("dynamic", "s", metav1.NewControllerRef(group, ml.GroupVersion.WithKind("MarklogicGroup")))}
	pod := func(name string, ready corev1.ConditionStatus) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: meta(name, name, metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")))}
		p.Labels = map[string]string{"app.kubernetes.io/component": "dynamic-host", "app.kubernetes.io/instance": "dynamic", "app.kubernetes.io/managed-by": "marklogic-operator", "app.kubernetes.io/name": "marklogic"}
		p.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}}
		return p
	}
	newReconciler := func() *MarklogicClusterReconciler {
		return &MarklogicClusterReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, group, sts).Build()}
	}
	r := newReconciler()
	pred := dynamicRoutingPodPredicate()
	h := handler.EnqueueRequestsFromMapFunc(r.dynamicPodToCluster)
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	ready, other := pod("dynamic-0", corev1.ConditionTrue), pod("dynamic-1", corev1.ConditionFalse)
	leaving := ready.DeepCopy()
	now := metav1.Now()
	leaving.DeletionTimestamp = &now
	for _, e := range []event.UpdateEvent{
		{ObjectOld: ready, ObjectNew: pod("dynamic-0", corev1.ConditionFalse)},
		{ObjectOld: other, ObjectNew: pod("dynamic-1", corev1.ConditionTrue)},
		{ObjectOld: ready, ObjectNew: leaving},
	} {
		if !pred.Update(e) {
			t.Fatal("missed routing change")
		}
		h.Update(t.Context(), e, q)
		if q.Len() != 1 {
			t.Fatalf("expected one request, got %d", q.Len())
		}
		req, _ := q.Get()
		q.Done(req)
		if req.NamespacedName != client.ObjectKeyFromObject(cluster) {
			t.Fatalf("wrong parent %v", req)
		}
	}
	noise := ready.DeepCopy()
	noise.Annotations = map[string]string{"heartbeat": "new"}
	if pred.Update(event.UpdateEvent{ObjectOld: ready, ObjectNew: noise}) {
		t.Fatal("unrelated annotation triggered update")
	}
	for _, obj := range []client.Object{cluster, group, sts} {
		uid := obj.GetUID()
		obj.SetUID("replacement")
		if len(newReconciler().dynamicPodToCluster(t.Context(), ready)) != 0 {
			t.Fatalf("accepted replacement %T", obj)
		}
		obj.SetUID(uid)
	}
	for _, mutate := range []func(*corev1.Pod){
		func(p *corev1.Pod) { p.OwnerReferences = nil },
		func(p *corev1.Pod) { p.Name = "other-0" },
		func(p *corev1.Pod) { p.Namespace = "other" },
		func(p *corev1.Pod) { p.Labels["app.kubernetes.io/component"] = "database" },
		func(p *corev1.Pod) { p.OwnerReferences[0].Kind = "ReplicaSet" },
	} {
		p := ready.DeepCopy()
		mutate(p)
		if len(r.dynamicPodToCluster(t.Context(), p)) != 0 {
			t.Fatalf("unrelated Pod triggered parent: %s", p.Name)
		}
	}
	group.Spec.IsDynamic = false
	if len(newReconciler().dynamicPodToCluster(t.Context(), ready)) != 0 {
		t.Fatal("static group triggered dynamic watch")
	}
}

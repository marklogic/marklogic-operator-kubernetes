// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"
	"slices"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestDynamicFinalizerConcurrentChanges(t *testing.T) {
	for _, kind := range []string{"Pod", "Group"} {
		for _, add := range []bool{true, false} {
			for _, change := range []string{"added", "removed", "replaced"} {
				t.Run(fmt.Sprintf("%s/add=%t/%s", kind, add, change), func(t *testing.T) {
					checkDynamicFinalizerConflict(t, kind, add, change)
				})
			}
		}
	}
}

func checkDynamicFinalizerConflict(t *testing.T, kind string, add bool, change string) {
	t.Helper()
	h := newDrainHarness(t, 1, 1, false)
	ctx := t.Context()
	oc := &OperatorContext{Ctx: ctx, Client: h.client, MarklogicGroup: h.group()}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var obj client.Object = oc.MarklogicGroup
	ours := dynamicGroupCleanupFinalizer
	if kind == "Pod" {
		obj, ours = readyDynamicPod("dynamic-0"), dynamicHostCleanupFinalizer
	}
	read := func() client.Object {
		t.Helper()
		current := obj.DeepCopyObject().(client.Object)
		must(h.client.Get(ctx, client.ObjectKeyFromObject(obj), current))
		return current
	}
	apply := func(snapshot client.Object) error {
		if pod, ok := snapshot.(*corev1.Pod); ok {
			if add {
				return oc.ensureDynamicPodFinalizers([]corev1.Pod{*pod})
			}
			return oc.releaseDynamicPodFinalizer(pod)
		}
		oc.MarklogicGroup = snapshot.(*marklogicv1.MarklogicGroup)
		if add {
			_, err := oc.ensureDynamicGroupFinalizer()
			return err
		}
		_, err := oc.removeDynamicGroupFinalizer()
		return err
	}

	initial := read()
	initial.SetFinalizers([]string{"example.org/a"})
	if !add {
		controllerutil.AddFinalizer(initial, ours)
	}
	must(h.client.Update(ctx, initial))
	snapshot, other := read(), read()
	switch change {
	case "added":
		controllerutil.AddFinalizer(other, "example.org/b")
		must(h.client.Update(ctx, other))
	case "removed":
		controllerutil.RemoveFinalizer(other, "example.org/a")
		must(h.client.Update(ctx, other))
	case "replaced":
		other.SetFinalizers(nil)
		must(h.client.Update(ctx, other))
		must(h.client.Delete(ctx, other))
		other.SetResourceVersion("")
		other.SetUID("other-uid")
		other.SetFinalizers([]string{"example.org/b"})
		must(h.client.Create(ctx, other))
	}
	before := read()
	err := apply(snapshot)
	after := read()
	if !apierrors.IsConflict(err) || after.GetResourceVersion() != before.GetResourceVersion() ||
		!slices.Equal(after.GetFinalizers(), before.GetFinalizers()) {
		t.Fatalf("stale patch: before=%v after=%v err=%v", before.GetFinalizers(), after.GetFinalizers(), err)
	}
	if change == "replaced" {
		return
	}
	must(apply(after))
	if add {
		controllerutil.AddFinalizer(before, ours)
	} else {
		controllerutil.RemoveFinalizer(before, ours)
	}
	if got := read().GetFinalizers(); !slices.Equal(got, before.GetFinalizers()) {
		t.Fatalf("fresh reconciliation: got %v, want %v", got, before.GetFinalizers())
	}
}

func TestDynamicDeletionRequiresCurrentGroupStatus(t *testing.T) {
	for _, bootstrap := range []bool{false, true} {
		for _, change := range []string{"replacement", "deleting-replacement", "member"} {
			t.Run(fmt.Sprintf("bootstrap=%t/%s", bootstrap, change), func(t *testing.T) {
				h := newDrainHarness(t, 0, 0, false)
				ctx := t.Context()
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				group := h.group()
				group.Finalizers = []string{dynamicGroupCleanupFinalizer, "example.org/other"}
				must(h.client.Update(ctx, group))
				must(h.client.Delete(ctx, group))
				oc := OperatorContext{Ctx: ctx, Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder}
				originalUID := oc.MarklogicGroup.UID
				other := h.group()
				if change == "member" {
					other.Status.Dynamic.Hosts = []marklogicv1.DynamicHostStatus{{PodName: "dynamic-0", HostID: "2000"}}
					must(h.client.Status().Update(ctx, other))
				} else {
					// Another reconciler completes deletion before our empty-membership write.
					other.Finalizers = nil
					must(h.client.Update(ctx, other))
					group.UID, group.ResourceVersion, group.DeletionTimestamp = "replacement", "", nil
					must(h.client.Create(ctx, group))
					if change == "deleting-replacement" {
						must(h.client.Delete(ctx, group))
					}
				}
				before := h.group()
				var err error
				if bootstrap {
					_, err = oc.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 0).Output()
				} else {
					_, err = oc.releaseDynamicFinalizersWithoutBootstrap().Output()
				}
				after := h.group()
				if !apierrors.IsConflict(err) || oc.MarklogicGroup.UID != originalUID || before.ResourceVersion != after.ResourceVersion ||
					!controllerutil.ContainsFinalizer(after, dynamicGroupCleanupFinalizer) {
					t.Fatalf("stale deletion: observed=%s live=%s finalizers=%v err=%v", oc.MarklogicGroup.UID, after.UID, after.Finalizers, err)
				}
			})
		}
	}
}

func TestDynamicDeletionRejectsUnexpectedStatusIdentity(t *testing.T) {
	h := newDrainHarness(t, 0, 0, false)
	group := h.group()
	group.Finalizers = []string{dynamicGroupCleanupFinalizer}
	if err := h.client.Update(t.Context(), group); err != nil {
		t.Fatal(err)
	}
	originalUID := group.UID
	var responses, releases int
	c := interceptor.NewClient(h.client, interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			responses++
			obj.SetUID("different-object")
			return nil
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			releases++
			return nil
		},
	})
	oc := OperatorContext{Ctx: t.Context(), Client: c, MarklogicGroup: group, Recorder: h.recorder}
	if _, err := oc.releaseDynamicFinalizersWithoutBootstrap().Output(); err == nil || group.UID != originalUID || responses != 1 || releases != 0 {
		t.Fatalf("status response changed cleanup target: uid=%s responses=%d releases=%d err=%v", group.UID, responses, releases, err)
	}
}

func TestDynamicPodFinalizerSamePassAndNotFound(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	oc := OperatorContext{Ctx: t.Context(), Client: h.client, MarklogicGroup: h.group()}
	pods, err := oc.listDynamicPods()
	if err != nil || len(pods) != 1 {
		t.Fatalf("list: pods=%d err=%v", len(pods), err)
	}
	pod := &pods[0]
	pod.Finalizers = []string{"example.org/other"}
	if err := h.client.Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	before := pod.DeepCopy()
	if err := oc.ensureDynamicPodFinalizers(pods); err != nil {
		t.Fatal(err)
	}
	protected := pod.DeepCopy()
	if !controllerutil.ContainsFinalizer(protected, dynamicHostCleanupFinalizer) || before.ResourceVersion == protected.ResourceVersion {
		t.Fatal("missing updated Pod after finalizer addition")
	}
	if err := oc.releaseDynamicPodFinalizers(pods); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pod.Finalizers, before.Finalizers) || protected.ResourceVersion == pod.ResourceVersion {
		t.Fatal("expected to release only our finalizer using the new version")
	}
	pod.Finalizers = nil
	if err := h.client.Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Delete(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if err := oc.releaseDynamicPodFinalizer(protected); err != nil {
		t.Fatal(err)
	}
	if err := oc.ensureDynamicPodFinalizers([]corev1.Pod{*before}); err != nil {
		t.Fatal(err)
	}
}

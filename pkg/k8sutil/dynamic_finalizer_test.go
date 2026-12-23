// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"
	"slices"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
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

func TestDynamicFinalizersRecheckGroupAfterListingPods(t *testing.T) {
	for _, flow := range []string{"deleting", "without-bootstrap", "adding", "terminating"} {
		for _, change := range []string{"replacement", "new-member"} {
			t.Run(flow+"/"+change, func(t *testing.T) {
				ctx := t.Context()
				h := newDrainHarness(t, 1, 1, false)
				h.ml.members = nil
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				group := h.group()
				group.Finalizers = []string{dynamicGroupCleanupFinalizer, "example.org/other"}
				must(h.client.Update(ctx, group))
				if flow == "deleting" || flow == "without-bootstrap" {
					must(h.client.Delete(ctx, group))
				}
				pod := readyDynamicPod("dynamic-0")
				must(h.client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
				if flow == "adding" {
					pod.Finalizers = nil
					must(h.client.Update(ctx, pod))
				}
				if flow == "terminating" {
					must(h.client.Delete(ctx, pod))
					must(h.client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
				}
				snapshot := h.group()
				if change == "replacement" {
					// A delayed reconciliation still refers to the old Group. The
					// list returns a current Pod of the new, same-name Group.
					snapshot.UID = "old-group"
				}
				listed := false
				cached := interceptor.NewClient(h.client, interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						must(c.List(ctx, list, opts...))
						if _, ok := list.(*corev1.PodList); ok && !listed {
							listed = true
							if change == "new-member" {
								setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{PodName: pod.Name, HostID: "2000"})
							}
						}
						return nil
					},
				})
				oc := OperatorContext{Ctx: ctx, Client: cached, APIReader: h.client, MarklogicGroup: snapshot, Recorder: h.recorder}
				var err error
				if flow == "without-bootstrap" {
					_, err = oc.releaseDynamicFinalizersWithoutBootstrap().Output()
				} else {
					step := oc.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 1)
					if step.Completed() {
						_, err = step.Output()
					}
				}
				current := &corev1.Pod{}
				must(h.client.Get(ctx, client.ObjectKeyFromObject(pod), current))
				if !listed || !apierrors.IsConflict(err) || current.ResourceVersion != pod.ResourceVersion ||
					!controllerutil.ContainsFinalizer(h.group(), dynamicGroupCleanupFinalizer) {
					t.Fatalf("stale Group acted on a fresh Pod: listed=%t finalizers=%v err=%v", listed, current.Finalizers, err)
				}
			})
		}
	}
}

func TestDynamicNamespaceTeardownWithoutStatefulSet(t *testing.T) {
	h := teardownHarness(t, true)
	ctx := t.Context()
	g := h.group()
	sts := &appsv1.StatefulSet{}
	if err := h.client.Get(ctx, client.ObjectKeyFromObject(g), sts); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Delete(ctx, sts); err != nil {
		t.Fatal(err)
	}
	c := interceptor.NewClient(h.client, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return namespaceTerminatingError()
		},
	})
	oc := OperatorContext{Ctx: ctx, Client: c, APIReader: h.client, MarklogicGroup: g, Recorder: h.recorder}
	step, handled := oc.releaseDynamicFinalizersForNamespaceTeardown()
	if !handled || !step.Completed() {
		t.Fatal("namespace teardown should complete after StatefulSet deletion")
	}
	if _, err := step.Output(); err != nil {
		t.Fatal(err)
	}
	pods, err := oc.listDynamicPods()
	if err != nil || len(pods) != 0 || controllerutil.ContainsFinalizer(h.group(), dynamicGroupCleanupFinalizer) {
		t.Fatalf("teardown remained blocked: pods=%d err=%v", len(pods), err)
	}
}

func TestDynamicDeletionRechecksGroupAfterMembershipRead(t *testing.T) {
	for _, nonempty := range []bool{false, true} {
		t.Run(fmt.Sprintf("nonempty=%t", nonempty), func(t *testing.T) {
			h := newDrainHarness(t, 2, 2, false)
			ctx := t.Context()
			group := h.group()
			group.Finalizers = []string{dynamicGroupCleanupFinalizer, "example.org/other"}
			if err := h.client.Update(ctx, group); err != nil {
				t.Fatal(err)
			}
			if err := h.client.Delete(ctx, group); err != nil {
				t.Fatal(err)
			}
			oc := OperatorContext{Ctx: ctx, Client: h.client, APIReader: h.client, MarklogicGroup: h.group(), Recorder: h.recorder}
			ml := &stubDynamicManagementClient{listGroupFn: func(string) ([]mlmanage.GroupHost, error) {
				// While the membership query is in flight, another reconcile
				// observes a new host. The highest Pod has no visible member.
				setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{PodName: "dynamic-1", HostID: "2000"})
				if nonempty {
					return h.ml.members[:1], nil
				}
				return nil, nil
			}}
			if _, err := oc.reconcileDynamicLifecycle(ml, "ml", "dynamic", "PT15M", 2).Output(); !apierrors.IsConflict(err) {
				t.Fatalf("expected stale Group conflict, got %v", err)
			}
			pods, err := oc.listDynamicPods()
			if err != nil || len(pods) != 2 {
				t.Fatalf("expected both Pods: %v", err)
			}
			for i := range pods {
				if !controllerutil.ContainsFinalizer(&pods[i], dynamicHostCleanupFinalizer) {
					t.Fatalf("released %s before noticing the group conflict", pods[i].Name)
				}
			}
		})
	}
}

// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The fake stores Job objects only. It assigns distinct UIDs and never
// starts a Job, a Pod or a volume.
type pvcRecoveryTest struct {
	*drainHarness
	creates, tokens, joins int
	read                   client.Reader
	onCreate               func() error
	beforeCreate           func() error
	onRead                 func(client.Object) error
	onToken                func()
	onMembership           func(int) error
	reads                  int
}

func (f *pvcRecoveryTest) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *pvcRecoveryTest) get(name string, obj client.Object) {
	f.t.Helper()
	f.must(f.client.Get(f.t.Context(), client.ObjectKey{Namespace: drainTestNamespace, Name: name}, obj))
}

func newPVCRestartTest(t *testing.T) *pvcRecoveryTest {
	t.Helper()
	h := newDrainHarness(t, 1, 1, true)
	f := &pvcRecoveryTest{drainHarness: h}
	f.must(batchv1.AddToScheme(h.client.Scheme()))
	g := h.group()
	g.Spec.Image = "offline.invalid/marklogic:12.1.0"
	f.must(h.client.Update(t.Context(), g))
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "dynamic-0-uid",
		MemberPodUID: "dynamic-0-uid", Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", State: dynamicHostStateJoined})
	sts := &appsv1.StatefulSet{}
	f.get("dynamic", sts)
	sts.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{generatePVCTemplate(g.Spec.Persistence)}
	sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: getSelectorLabelsByComponent("dynamic", true)}
	f.must(h.client.Update(t.Context(), sts))
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: drainTestNamespace, Name: "datadir-dynamic-0",
		UID: "claim-uid", Labels: getSelectorLabelsByComponent("dynamic", true)},
		Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "test-volume"}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
	f.must(h.client.Create(t.Context(), claim))
	volume := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: claim.Spec.VolumeName, UID: "volume-uid"},
		Spec:   corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: claim.Name, Namespace: claim.Namespace, UID: claim.UID}},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound}}
	f.must(h.client.Create(t.Context(), volume))
	f.attach()
	h.ml.members = nil
	h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) {
		f.tokens++
		if f.onToken != nil {
			f.onToken()
		}
		return "fixture", nil
	}
	h.ml.joinFn = func(host, token string) error {
		f.joins++
		// Use the SAME host ID even on the second loss.
		h.ml.members = []mlmanage.GroupHost{{Name: host, HostID: "1000", Online: true}}
		return nil
	}
	h.ml.listGroupFn = func(group string) ([]mlmanage.GroupHost, error) {
		f.reads++
		if f.onMembership != nil {
			if err := f.onMembership(f.reads); err != nil {
				return nil, err
			}
		}
		return h.ml.ListGroupHosts(t.Context(), group)
	}
	f.read = interceptor.NewClient(h.client, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, k, o, opts...); err != nil {
			if !apierrors.IsNotFound(err) || f.onRead == nil {
				return err
			}
			if changed := f.onRead(o); changed != nil {
				return changed
			}
			return err
		}
		if f.onRead != nil {
			return f.onRead(o)
		}
		return nil
	}})
	h.client = interceptor.NewClient(h.client, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if _, ok := o.(*batchv1.Job); ok {
				t.Fatal("Job read through the cache")
			}
			return c.Get(ctx, k, o, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			job, ok := o.(*batchv1.Job)
			if !ok {
				return c.Create(ctx, o, opts...)
			}
			f.creates++
			if f.beforeCreate != nil {
				if err := f.beforeCreate(); err != nil {
					return err
				}
			}
			job.UID = types.UID(fmt.Sprintf("job-%d", f.creates))
			if err := c.Create(ctx, job, opts...); err != nil {
				return err
			}
			if f.onCreate != nil {
				return f.onCreate()
			}
			return nil
		},
	})
	return f
}

func (f *pvcRecoveryTest) attach() {
	p := &corev1.Pod{}
	f.get("dynamic-0", p)
	sts := &appsv1.StatefulSet{}
	f.get("dynamic", sts)
	p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	p.Spec.Volumes = []corev1.Volume{{Name: "datadir", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "datadir-dynamic-0"}}}}
	p.Spec.Containers = []corev1.Container{{Name: "marklogic-server", VolumeMounts: []corev1.VolumeMount{{Name: "datadir", MountPath: "/var/opt/MarkLogic"}}}}
	f.must(f.client.Update(f.t.Context(), p))
}

func (f *pvcRecoveryTest) job() *batchv1.Job {
	f.t.Helper()
	j := &batchv1.Job{}
	f.must(f.read.Get(f.t.Context(), client.ObjectKey{Namespace: drainTestNamespace, Name: dynamicPVCRestartCleanupJobName("dynamic", "dynamic-0")}, j))
	return j
}

func (f *pvcRecoveryTest) complete() {
	f.t.Helper()
	j := f.job()
	j.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	f.must(f.client.Status().Update(f.t.Context(), j))
}

func (f *pvcRecoveryTest) reconcile() (time.Duration, error) {
	f.t.Helper()
	oc := &OperatorContext{Ctx: f.t.Context(), Client: f.client, APIReader: f.read, Scheme: f.client.Scheme(), MarklogicGroup: f.group()}
	r := oc.reconcileDynamicLifecycle(f.ml.stubDynamicManagementClient, "ml", resolvedMarkLogicGroupName(oc.MarklogicGroup), "PT15M", desiredDynamicReplicas(oc.MarklogicGroup))
	if r.Completed() {
		out, err := r.Output()
		return out.RequeueAfter, err
	}
	return 0, nil
}

func (f *pvcRecoveryTest) step(wantJobs, wantTokens, wantJoins int) time.Duration {
	f.t.Helper()
	wait, err := f.reconcile()
	f.must(err)
	if f.creates != wantJobs || f.tokens != wantTokens || f.joins != wantJoins {
		f.t.Fatalf("creates/tokens/joins=%d/%d/%d, want %d/%d/%d, status=%+v", f.creates, f.tokens, f.joins, wantJobs, wantTokens, wantJoins, f.group().Status.Dynamic)
	}
	return wait
}

func TestPVCRecoveryRequiresCurrentJob(t *testing.T) {
	for _, mode := range []string{"same Pod", "replacement", "member returns", "token retry"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			f.step(1, 0, 0)
			first := f.job()
			status := f.group().Status.Dynamic.Hosts[0].PVCCleanup
			if status == nil || status.JobUID != string(first.UID) || status.StatefulSetUID != "sts-uid" || status.ClaimUID != "claim-uid" || status.VolumeName != "test-volume" || status.VolumeUID != "volume-uid" ||
				!metav1.IsControlledBy(first, f.group()) || !hasDynamicDataMount(&first.Spec.Template.Spec, "cleanup", "datadir-dynamic-0") ||
				first.Spec.TTLSecondsAfterFinished == nil || *first.Spec.TTLSecondsAfterFinished != 300 {
				t.Fatalf("wrong cleanup checkpoint: %+v", status)
			}
			f.step(1, 0, 0)
			f.complete()
			tokens, joins := 0, 0
			switch mode {
			case "same Pod":
				f.step(1, 1, 1)
				f.step(1, 1, 1)
				if f.group().Status.Dynamic.Phase != dynamicPhaseIdle || f.group().Status.Dynamic.Hosts[0].PVCCleanup != nil {
					t.Fatal("confirmed recovery retained authority")
				}
				tokens, joins = 1, 1
				f.ml.members = nil
			case "replacement":
				recreateDynamicPodForTest(t, f.drainHarness, "new-pod", true, true)
				f.attach()
			case "member returns":
				f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
				f.step(1, 0, 0)
				f.ml.members = nil
			case "token retry":
				request := f.ml.requestTokenFn
				f.ml.requestTokenFn = func(_, _, _, _ string) (string, error) {
					f.tokens++
					return "", errors.New("context deadline exceeded")
				}
				f.step(1, 1, 0)
				f.ml.requestTokenFn = request
				f.step(1, 2, 1)
				return
			}
			for range 3 {
				if wait := f.step(1, tokens, joins); wait <= 0 || f.job().UID != first.UID {
					t.Fatal("old Job must be left for TTL collection")
				}
			}
			f.must(f.client.Delete(t.Context(), f.job())) // simulate TTL
			f.step(2, tokens, joins)
			if f.job().UID == first.UID {
				t.Fatal("expected a fresh Job")
			}
			f.complete()
			f.step(2, tokens+1, joins+1)
			if d := f.group().Status.Dynamic; d.Phase != dynamicPhaseIdle || d.ReadyReplicas != 1 {
				t.Fatalf("did not recover: %+v", d)
			}
		})
	}
}

func TestPVCRecoveryDoesNotTransferBetweenManagementTargets(t *testing.T) {
	for _, mode := range []string{"group", "bootstrap", "ordinal DNS", "metadata only"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			f.step(1, 0, 0)
			f.complete()
			group := f.group()
			switch mode {
			case "group":
				group.Spec.GroupConfig = &marklogicv1.GroupConfig{Name: "another"}
			case "bootstrap":
				group.Spec.BootstrapHost = "another"
			case "ordinal DNS":
				group.Spec.ClusterDomain = "another.local"
			case "metadata only":
				group.Labels = map[string]string{"observe": "true"}
			}
			f.must(f.client.Update(t.Context(), group))
			if mode == "metadata only" {
				f.step(1, 1, 1)
			} else {
				f.step(1, 0, 0)
			}
		})
	}
}

// Exercise both sides of the asynchronous boundary. The API reader returns
// the live object while the earlier list and the reconcile input stay stale.
func TestPVCRecoveryRejectsChangedTargets(t *testing.T) {
	for _, stage := range []string{"submit", "complete", "token"} {
		for _, change := range []string{
			"group revision", "group UID", "pruned checkpoint", "STS UID", "STS owner", "template",
			"Pod UID", "Pod owner", "Pod not ready", "Pod terminating", "wrong volume", "subpath",
			"PVC owner", "PVC annotation", "PVC labels", "PVC lost", "PVC terminating", "PVC changed", "new volume",
			"PV UID", "PV released", "PV terminating", "PV reference UID", "PV reference namespace", "PV reference name",
			"member", "member alias", "old ID elsewhere", "membership error",
		} {
			t.Run(stage+"/"+change, func(t *testing.T) {
				f := newPVCRestartTest(t)
				jobs := 0
				if stage != "submit" {
					f.step(1, 0, 0)
					f.complete()
					jobs++
				}
				arm := func() {
					f.onMembership = func(_ int) error {
						switch change {
						case "member":
							f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000"}}
						case "member alias":
							f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0.foreign", HostID: "2000"}}
						case "old ID elsewhere":
							f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-1", HostID: "1000"}}
						case "membership error":
							return errors.New("management unavailable")
						}
						return nil
					}
					f.onRead = func(o client.Object) error {
						now := metav1.Now()
						switch obj := o.(type) {
						case *marklogicv1.MarklogicGroup:
							switch change {
							case "group revision":
								obj.ResourceVersion = "later"
							case "group UID":
								obj.UID = "different"
							case "pruned checkpoint":
								obj.Status.Dynamic.Hosts[0].PVCCleanup = nil
							}
						case *appsv1.StatefulSet:
							switch change {
							case "STS UID":
								obj.UID = "different"
							case "STS owner":
								obj.OwnerReferences[0].UID = "different"
							case "template":
								obj.Spec.VolumeClaimTemplates = nil
							}
						case *corev1.Pod:
							switch change {
							case "Pod UID":
								obj.UID = "different"
							case "Pod owner":
								obj.OwnerReferences[0].UID = "different"
							case "Pod not ready":
								obj.Status.Conditions = nil
							case "Pod terminating":
								obj.DeletionTimestamp = &now
							case "wrong volume":
								obj.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "other"
							case "subpath":
								obj.Spec.Containers[0].VolumeMounts[0].SubPath = "partial"
							}
						case *corev1.PersistentVolumeClaim:
							switch change {
							case "PVC owner":
								obj.OwnerReferences = []metav1.OwnerReference{{UID: "other"}}
							case "PVC annotation":
								obj.Annotations = map[string]string{dataPVCGroupUIDAnnotation: "foreign"}
							case "PVC labels":
								obj.Labels = nil
							case "PVC lost":
								obj.Status.Phase = corev1.ClaimLost
							case "PVC terminating":
								obj.DeletionTimestamp = &now
							case "PVC changed":
								obj.UID = "different"
							case "new volume":
								obj.Spec.VolumeName = "different"
							}
						case *corev1.PersistentVolume:
							switch change {
							case "PV UID":
								obj.UID = "replacement"
							case "PV released":
								obj.Status.Phase = corev1.VolumeReleased
							case "PV terminating":
								obj.DeletionTimestamp = &now
							case "PV reference UID":
								obj.Spec.ClaimRef.UID = "different"
							case "PV reference name":
								obj.Spec.ClaimRef.Name = "different"
							case "PV reference namespace":
								obj.Spec.ClaimRef.Namespace = "different"
							}
						}
						return nil
					}
				}
				if stage == "token" {
					f.onToken = arm
				} else if stage == "submit" {
					// Change after the first snapshot, during the second membership query.
					f.onMembership = func(n int) error {
						if n == 2 {
							arm()
							return f.onMembership(n)
						}
						return nil
					}
				} else {
					f.onRead = func(o client.Object) error {
						if _, ok := o.(*batchv1.Job); ok {
							arm()
						}
						return nil
					}
				}
				wait, err := f.reconcile()
				if change == "member" {
					wantTokens := 0
					if stage == "token" {
						wantTokens = 1
					}
					if err != nil || wait <= 0 || f.tokens != wantTokens || f.group().Status.Dynamic.Hosts[0].PVCCleanup != nil {
						t.Fatalf("membership return did not close recovery: tokens=%d wait=%v err=%v", f.tokens, wait, err)
					}
					if stage != "submit" {
						f.ml.members, f.onRead, f.onMembership, f.onToken = nil, nil, nil, nil
						f.step(1, wantTokens, 0)
					}
				} else if stage == "token" {
					var prep *dynamicInitPreparationError
					if !errors.As(err, &prep) || f.tokens != 1 {
						t.Fatalf("expected an aborted dispatch, tokens=%d err=%v", f.tokens, err)
					}
				} else if f.tokens != 0 {
					t.Fatal("issued token after target changed")
				}
				if f.joins != 0 || f.creates != jobs {
					t.Fatalf("creates=%d joins=%d after target changed", f.creates, f.joins)
				}
			})
		}
	}
}

func TestPVCRecoveryRejectsUnprovenCompletion(t *testing.T) {
	for _, mode := range []string{
		"wrong owner", "changed kind", "replacement", "deleting", "wrong claim", "changed command", "no condition",
		"failed", "active", "absent", "lost create reply", "lost UID write", "intent conflict", "forbidden read", "forbidden create", "already exists",
	} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			switch mode {
			case "forbidden read", "forbidden create":
				denied := apierrors.NewForbidden(batchv1.Resource("jobs"), "cleanup", errors.New("access denied"))
				f.onRead = func(obj client.Object) error {
					if _, ok := obj.(*batchv1.Job); ok && mode == "forbidden read" {
						return denied
					}
					return nil
				}
				if mode == "forbidden create" {
					f.beforeCreate = func() error { return denied }
				}
				for n := 1; n <= 4; n++ {
					want := 0
					if mode == "forbidden create" {
						want = n
					}
					if wait := f.step(want, 0, 0); wait <= 0 {
						t.Fatal("no authorization recheck")
					}
					status := f.group().Status.Dynamic
					if status.Phase != dynamicPhaseDegraded || !strings.Contains(status.Message, "forbidden") || status.Hosts[0].Attempts != 0 || status.Hosts[0].PVCCleanup != nil {
						t.Fatalf("authorization failure not visible or consumed budget: %+v", status)
					}
				}
				f.onRead = nil
				f.beforeCreate = nil
				want := f.creates + 1
				f.step(want, 0, 0)
				f.complete()
				f.step(want, 1, 1)
				return
			case "intent conflict", "lost UID write":
				f.failNext = func(obj client.Object) error {
					receipt := obj.(*marklogicv1.MarklogicGroup).Status.Dynamic.Hosts[0].PVCCleanup
					if receipt != nil && (mode == "intent conflict" || receipt.JobUID != "") {
						return apierrors.NewConflict(marklogicv1.GroupVersion.WithResource("marklogicgroups").GroupResource(), "dynamic", errors.New("changed"))
					}
					return nil
				}
				_, err := f.reconcile()
				if !apierrors.IsConflict(err) || f.tokens != 0 || f.joins != 0 {
					t.Fatalf("expected conflict, err=%v", err)
				}
				f.failNext = nil
				if mode == "intent conflict" {
					if f.creates != 0 {
						t.Fatal("submitted without a durable target")
					}
					f.step(1, 0, 0)
					f.complete()
					f.step(1, 1, 1)
					return
				}
			case "lost create reply":
				f.onCreate = func() error { return context.DeadlineExceeded }
				f.step(1, 0, 0)
			case "already exists":
				f.beforeCreate = func() error { return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), "collision") }
				f.step(1, 0, 0)
				if f.group().Status.Dynamic.Hosts[0].PVCCleanup != nil {
					t.Fatal("adopted another create")
				}
				return
			default:
				f.step(1, 0, 0)
			}
			f.complete()
			f.onRead = func(o client.Object) error {
				j, ok := o.(*batchv1.Job)
				if !ok {
					return nil
				}
				switch mode {
				case "wrong owner":
					j.OwnerReferences[0].UID = "other"
				case "changed kind":
					j.OwnerReferences[0].Kind = "Other"
				case "replacement":
					j.UID = "new-job"
				case "deleting":
					now := metav1.Now()
					j.DeletionTimestamp = &now
				case "wrong claim":
					j.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "different"
				case "changed command":
					j.Spec.Template.Spec.Containers[0].Command = []string{"/bin/false"}
				case "no condition":
					j.Status.Conditions = nil
				case "failed":
					j.Status.Failed = 1
				case "active":
					j.Status.Active = 1
				case "absent":
					return apierrors.NewNotFound(batchv1.Resource("jobs"), j.Name)
				}
				return nil
			}
			f.step(1, 0, 0)
			if mode == "lost create reply" || mode == "lost UID write" {
				f.must(f.client.Delete(t.Context(), f.job()))
			}
			for range 4 {
				f.step(1, 0, 0)
			}
		})
	}
}

func TestPVCRecoveryDoesNotExposePendingCleanup(t *testing.T) {
	for _, mode := range []string{"same Pod", "replacement", "gap", "unidentified"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			switch mode {
			case "gap":
				f.deletePod("dynamic-0")
				f.step(0, 0, 0)
				recreateDynamicPodForTest(t, f.drainHarness, "later", true, false)
				f.attach()
				f.step(1, 0, 0)
				return
			case "unidentified":
				prev := f.group().Status.Dynamic.Hosts[0]
				prev.HostID = ""
				setDynamicHostRecords(t, f.drainHarness, prev)
				for range 4 {
					f.step(0, 0, 0)
				}
				recreateDynamicPodForTest(t, f.drainHarness, "later", true, true)
				f.attach()
				f.step(0, 0, 0)
				return
			}
			f.step(1, 0, 0)
			if mode == "replacement" {
				recreateDynamicPodForTest(t, f.drainHarness, "later", true, true)
				f.attach()
			}
			f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
			for range 2 {
				wait := f.step(1, 0, 0)
				status := f.group().Status.Dynamic
				if wait <= 0 || status.ReadyReplicas != 0 || routableDynamicMember(status.Hosts[0]) {
					t.Fatalf("membership alone bypassed an unfinished cleanup: wait=%v status=%+v", wait, status)
				}
			}
			f.ml.members = nil
			f.complete()
			f.step(1, 0, 0)
			f.step(1, 0, 0)
			f.must(f.client.Delete(t.Context(), f.job())) // simulate TTL
			f.step(2, 0, 0)
			f.complete()
			f.step(2, 1, 1)
		})
	}
}

func TestPVCRecoveryInterruptedCleanupRefreshesOtherMembers(t *testing.T) {
	f := newPVCRestartTest(t)
	f.setDesired(2)
	sts := &appsv1.StatefulSet{}
	f.get("dynamic", sts)
	*sts.Spec.Replicas = 2
	f.must(f.client.Update(t.Context(), sts))
	peer := readyDynamicPod("dynamic-1")
	peer.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	f.must(f.client.Create(t.Context(), peer))
	m0 := mlmanage.GroupHost{Name: "dynamic-0", HostID: "1000", Online: true}
	m1 := mlmanage.GroupHost{Name: "dynamic-1", HostID: "1001", Online: true}
	f.ml.members = []mlmanage.GroupHost{m1}
	f.step(1, 0, 0)
	for _, present := range []bool{false, true, false} {
		f.ml.members = []mlmanage.GroupHost{m0}
		var want int32
		if present {
			f.ml.members = append(f.ml.members, m1)
			want = 1
		}
		f.step(1, 0, 0)
		d := f.group().Status.Dynamic
		h, found := findDynamicHostStatusByPod(d.Hosts, peer.Name)
		if !found || routableDynamicMember(h) != present || d.ReadyReplicas != want {
			t.Fatalf("stale sibling readiness during cleanup: present=%t state=%s ready=%d", present, h.State, d.ReadyReplicas)
		}
	}
}

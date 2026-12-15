// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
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
	f.provision("dynamic-0", "")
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

func (f *pvcRecoveryTest) provision(podName, suffix string) {
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: drainTestNamespace, Name: "datadir-" + podName,
		UID: types.UID("claim-uid" + suffix), Labels: getSelectorLabelsByComponent("dynamic", true)},
		Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "test-volume" + suffix}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
	f.must(f.client.Create(f.t.Context(), claim))
	volume := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: claim.Spec.VolumeName, UID: types.UID("volume-uid" + suffix)},
		Spec:   corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: claim.Name, Namespace: claim.Namespace, UID: claim.UID}},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound}}
	f.must(f.client.Create(f.t.Context(), volume))
	f.attachTo(podName)
}

func (f *pvcRecoveryTest) attach() { f.attachTo("dynamic-0") }

func (f *pvcRecoveryTest) attachTo(podName string) {
	p := &corev1.Pod{}
	f.get(podName, p)
	sts := &appsv1.StatefulSet{}
	f.get("dynamic", sts)
	p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	p.Spec.Volumes = []corev1.Volume{{Name: "datadir", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "datadir-" + podName}}}}
	p.Spec.Containers = []corev1.Container{{Name: "marklogic-server", VolumeMounts: []corev1.VolumeMount{{Name: "datadir", MountPath: "/var/opt/MarkLogic"}}}}
	f.must(f.client.Update(f.t.Context(), p))
}

func (f *pvcRecoveryTest) job() *batchv1.Job { return f.jobFor("dynamic-0") }

func (f *pvcRecoveryTest) jobFor(podName string) *batchv1.Job {
	f.t.Helper()
	j := &batchv1.Job{}
	f.must(f.read.Get(f.t.Context(), client.ObjectKey{Namespace: drainTestNamespace, Name: dynamicPVCRestartCleanupJobName("dynamic", podName)}, j))
	return j
}

func (f *pvcRecoveryTest) complete() { f.completeJob(f.job()) }

func (f *pvcRecoveryTest) completeJob(j *batchv1.Job) {
	f.t.Helper()
	j.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	f.must(f.client.Status().Update(f.t.Context(), j))
}

func (f *pvcRecoveryTest) reconcile() (time.Duration, error) {
	f.t.Helper()
	oc := &OperatorContext{Ctx: f.t.Context(), Client: f.client, APIReader: f.read, Scheme: f.client.Scheme(), MarklogicGroup: f.group()}
	oc.HostRetirementClientFactory = func(mlmanage.ClientOptions) mlmanage.HostRetirementClient { return f.ml }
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

func (f *pvcRecoveryTest) addPeer() mlmanage.GroupHost {
	f.setDesired(2)
	sts := &appsv1.StatefulSet{}
	f.get("dynamic", sts)
	*sts.Spec.Replicas = 2
	f.must(f.client.Update(f.t.Context(), sts))
	peer := readyDynamicPod("dynamic-1")
	peer.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	f.must(f.client.Create(f.t.Context(), peer))
	member := mlmanage.GroupHost{Name: peer.Name, HostID: "1001", Online: true}
	f.ml.members = []mlmanage.GroupHost{member}
	return member
}

func TestPVCRecoveryInterruptedCleanupRefreshesOtherMembers(t *testing.T) {
	f := newPVCRestartTest(t)
	m1 := f.addPeer()
	m0 := mlmanage.GroupHost{Name: "dynamic-0", HostID: "1000", Online: true}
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
		h, found := findDynamicHostStatusByPod(d.Hosts, m1.Name)
		if !found || routableDynamicMember(h) != present || d.ReadyReplicas != want {
			t.Fatalf("stale sibling readiness during cleanup: present=%t state=%s ready=%d", present, h.State, d.ReadyReplicas)
		}
	}
}

// The first confirmed list after init consumes the Job even when a later
// observation or the final status write fails. The next pass uses a fresh
// controller context, as it would after a leadership change.
func TestPVCRecoveryConsumesJobOnFirstConfirmedJoin(t *testing.T) {
	for _, id := range []string{"1000", "2000"} {
		for _, mode := range []string{"stable", "absent", "unreadable", "duplicate", "write conflict"} {
			t.Run(id+"/"+mode, func(t *testing.T) {
				f := newPVCRestartTest(t)
				peer := f.addPeer()
				f.step(1, 0, 0)
				f.complete()
				target := mlmanage.GroupHost{Name: "dynamic-0", HostID: id, Online: true}
				reads := 0
				f.onMembership = func(_ int) error {
					if f.joins == 0 {
						return nil
					}
					reads++
					f.ml.members = []mlmanage.GroupHost{peer, target}
					if reads == 2 {
						switch mode {
						case "absent":
							f.ml.members = []mlmanage.GroupHost{peer}
						case "unreadable":
							return errors.New("context deadline exceeded")
						case "duplicate":
							f.ml.members = append(f.ml.members, target)
						case "write conflict":
							changed := f.group()
							changed.Labels = map[string]string{"event": "after-init"}
							f.must(f.client.Update(t.Context(), changed))
						}
					}
					return nil
				}
				_, err := f.reconcile()
				if reads != 2 || (mode == "write conflict" && !apierrors.IsConflict(err)) || (mode != "write conflict" && err != nil) {
					t.Fatalf("unexpected post-init result: reads=%d err=%v", reads, err)
				}
				f.failNext, f.onMembership = nil, nil
				check := func(present bool) {
					t.Helper()
					status := f.group().Status.Dynamic
					h, found := findDynamicHostStatusByPod(status.Hosts, target.Name)
					other, ok := findDynamicHostStatusByPod(status.Hosts, peer.Name)
					wantReady := int32(1)
					if present {
						wantReady++
					}
					if !found || !ok || !routableDynamicMember(other) || routableDynamicMember(h) != present ||
						status.ReadyReplicas != wantReady || status.LocalReadyReplicas != 2 {
						t.Fatalf("inconsistent membership: %+v", status)
					}
					if mode != "write conflict" && (h.HostID != id || h.PVCCleanup != nil) {
						t.Fatalf("lost confirmed identity or retained stale authority: %+v", h)
					}
				}
				check(mode == "stable")
				f.ml.members = []mlmanage.GroupHost{peer}
				for range 3 {
					if wait := f.step(1, 1, 1); wait <= 0 {
						t.Fatal("missing membership recheck")
					}
					check(false)
				}
				f.must(f.client.Delete(t.Context(), f.job()))
				f.step(2, 1, 1)
				f.complete()
				f.onMembership = func(_ int) error {
					if f.joins == 2 {
						f.ml.members = []mlmanage.GroupHost{target, peer}
					}
					return nil
				}
				f.step(2, 2, 2)
				check(true)
			})
		}
	}
}

// An independent recovery can start at a higher ordinal first. Rebuilding
// all rows after another init must not drop that live Job's binding.
func TestPVCRecoveryRechecksOtherCleanup(t *testing.T) {
	for _, mode := range []string{"first join", "rejoin", "submit only", "before token only", "after token only", "first confirmation only"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			peer := f.addPeer()
			peerHost := marklogicv1.DynamicHostStatus{
				PodName: peer.Name, Hostname: drainPodFQDN(peer.Name), PodUID: "dynamic-1-uid", MemberPodUID: "dynamic-1-uid",
				HostID: peer.HostID, State: dynamicHostStateRejoinPending,
				PVCCleanup: &marklogicv1.DynamicHostPVCCleanup{JobUID: "job-1", StatefulSetUID: "sts-uid", ClaimUID: "peer", VolumeName: "peer-volume", VolumeUID: "peer-uid"},
			}
			g := f.group()
			job := dynamicPVCCleanupJob(g, peerHost)
			job.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(g, marklogicv1.GroupVersion.WithKind("MarklogicGroup"))}
			f.must(f.client.Create(t.Context(), job))
			// In the one-read cases the peer has already disappeared
			// again by the time we rebuild all rows for the group.
			beforeJoin, afterJoin := 0, 0
			f.onMembership = func(_ int) error {
				f.ml.members = nil
				if f.joins == 0 {
					beforeJoin++
					if (mode == "submit only" && beforeJoin == 2) ||
						(mode == "before token only" && beforeJoin == 4) ||
						(mode == "after token only" && f.tokens == 1) {
						f.ml.members = []mlmanage.GroupHost{peer}
					}
					return nil
				}
				afterJoin++
				f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
				if mode == "first join" || mode == "rejoin" || (mode == "first confirmation only" && afterJoin == 1) {
					f.ml.members = append(f.ml.members, peer)
				}
				return nil
			}
			wantLocal := int32(2)
			if mode != "first join" {
				setDynamicHostRecords(t, f.drainHarness, g.Status.Dynamic.Hosts[0], peerHost)
				f.step(2, 0, 0)
				f.complete()
			} else {
				// A ready recovery candidate takes precedence over a
				// first join. The active Job can outlive Pod readiness.
				p := &corev1.Pod{}
				f.get(peer.Name, p)
				p.Status.Conditions = nil
				f.must(f.client.Status().Update(t.Context(), p))
				wantLocal = 1
				setDynamicHostRecords(t, f.drainHarness, peerHost)
			}
			jobs := f.creates
			for range 2 {
				f.step(jobs, 1, 1)
				d := f.group().Status.Dynamic
				high, ok := findDynamicHostStatusByPod(d.Hosts, peer.Name)
				low, found := findDynamicHostStatusByPod(d.Hosts, "dynamic-0")
				if !found || !ok || !routableDynamicMember(low) || routableDynamicMember(high) ||
					d.ReadyReplicas != 1 || d.LocalReadyReplicas != wantLocal || high.PVCCleanup == nil || !high.PVCCleanup.Interrupted || high.PVCCleanup.JobUID != string(job.UID) {
					t.Fatalf("unfinished peer recovery lost: %+v", d)
				}
			}
			job.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
			f.must(f.client.Status().Update(t.Context(), job))
			f.step(jobs, 1, 1)
			high, ok := findDynamicHostStatusByPod(f.group().Status.Dynamic.Hosts, peer.Name)
			if !ok || high.PVCCleanup != nil {
				t.Fatal("late result must be discarded")
			}
		})
	}
}

func TestPVCRecoveryWithoutIDKeepsMembershipEvidence(t *testing.T) {
	for _, mode := range []string{"legacy timeout", "legacy timeout replacement", "legacy ambiguity", "UID ambiguity", "UID timeout", "first join"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			h := f.group().Status.Dynamic.Hosts[0]
			h.HostID = ""
			if strings.HasPrefix(mode, "legacy") {
				h.PodUID, h.MemberPodUID = "", ""
			}
			if mode == "first join" {
				h = marklogicv1.DynamicHostStatus{PodName: h.PodName, State: dynamicHostStatePending}
			}
			setDynamicHostRecords(t, f.drainHarness, h)
			if strings.Contains(mode, "ambiguity") {
				f.ml.members = []mlmanage.GroupHost{{Name: h.PodName}, {Name: drainPodFQDN(h.PodName)}}
				f.step(0, 0, 0)
				f.ml.members = nil
			} else {
				p := &corev1.Pod{}
				f.get(h.PodName, p)
				p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
				f.must(f.client.Update(t.Context(), p))
				p.Status.Conditions = nil
				f.must(f.client.Status().Update(t.Context(), p))
				f.step(0, 0, 0)
				if status := f.group().Status.Dynamic; status.Reason != dynamicReasonPodStartupTimeout && mode != "UID timeout" {
					t.Fatalf("expected startup timeout: %+v", status)
				}
				if strings.HasSuffix(mode, "replacement") {
					recreateDynamicPodForTest(t, f.drainHarness, "later", true, true)
					f.attach()
				} else {
					makeDynamicPodReadyForTest(t, f.drainHarness)
				}
			}
			if mode == "first join" {
				f.step(0, 1, 1)
				return
			}
			for range 3 {
				f.step(0, 0, 0)
				d := f.group().Status.Dynamic
				if d.ReadyReplicas != 0 || routableDynamicMember(d.Hosts[0]) {
					t.Fatal("unconfirmed member exposed")
				}
			}
			f.ml.members = []mlmanage.GroupHost{{Name: h.PodName, HostID: "123", Online: true}}
			f.step(0, 0, 0)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("confirmed identity failed to recover: %+v", d)
			}
			f.ml.members = nil
			f.step(1, 0, 0)
		})
	}
}

// A 1.3.1 status may have no UID or ID. Seeing only the member name
// during startup must not turn retained data into a new host on timeout.
func TestPVCRecoveryNameOnlyDuringTimeout(t *testing.T) {
	for _, tc := range []struct {
		name, state, memberName string
		replace, stillListed    bool
	}{
		{"short name", dynamicHostStateJoined, "dynamic-0", false, false},
		{"full name", dynamicHostStateRejoined, drainPodFQDN("dynamic-0"), false, false},
		{"retained on replacement", dynamicHostStateRetained, "dynamic-0", true, false},
		{"registered on reattach", dynamicHostStateRetained, drainPodFQDN("dynamic-0"), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPVCRestartTest(t)
			setDynamicHostRecords(t, f.drainHarness, marklogicv1.DynamicHostStatus{PodName: "dynamic-0", State: tc.state})
			p := &corev1.Pod{}
			f.get("dynamic-0", p)
			p.CreationTimestamp = metav1.NewTime(time.Now().Add(-DynamicPodStartupTimeout - time.Hour))
			f.must(f.client.Update(t.Context(), p))
			p.Status.Conditions = nil
			f.must(f.client.Status().Update(t.Context(), p))
			f.ml.members = []mlmanage.GroupHost{{Name: tc.memberName, Online: true}}
			f.step(0, 0, 0)
			if d := f.group().Status.Dynamic; d.Reason != dynamicReasonPodStartupTimeout || d.ReadyReplicas != 0 {
				t.Fatalf("startup failure not reported: %+v", d)
			}
			if tc.replace {
				recreateDynamicPodForTest(t, f.drainHarness, "replacement", true, true)
				f.attach()
			} else {
				makeDynamicPodReadyForTest(t, f.drainHarness)
			}
			if tc.stillListed {
				f.step(0, 0, 0)
				if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
					t.Fatalf("registered PVC member failed to return: %+v", d)
				}
			}
			f.ml.members = nil
			for range 3 {
				wait := f.step(0, 0, 0)
				if d := f.group().Status.Dynamic; wait <= 0 || d.ReadyReplicas != 0 || routableDynamicMember(d.Hosts[0]) {
					t.Fatalf("missing identity must block rejoin: %+v", d)
				}
			}
			f.ml.members = []mlmanage.GroupHost{{Name: tc.memberName, HostID: "123", Online: true}}
			f.step(0, 0, 0)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("confirmed identity failed to recover: %+v", d)
			}
			f.ml.members = nil
			f.step(1, 0, 0)
		})
	}
}

func TestPVCRecoveryFirstJoinWitnessSurvivesRefresh(t *testing.T) {
	for _, mode := range []string{"absent", "unreadable", "duplicate", "write conflict"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			setDynamicHostRecords(t, f.drainHarness)
			reads := 0
			f.onMembership = func(_ int) error {
				if f.joins == 0 {
					return nil
				}
				reads++
				if reads == 2 {
					switch mode {
					case "absent":
						f.ml.members = nil
					case "unreadable":
						return errors.New("context deadline exceeded")
					case "duplicate":
						f.ml.members = append(f.ml.members, f.ml.members[0])
					case "write conflict":
						g := f.group()
						g.Labels = map[string]string{"event": "first-join"}
						f.must(f.client.Update(t.Context(), g))
					}
				}
				return nil
			}
			_, err := f.reconcile()
			if reads != 2 || (mode == "write conflict" && !apierrors.IsConflict(err)) || (mode != "write conflict" && err != nil) {
				t.Fatalf("unexpected first join: reads=%d err=%v", reads, err)
			}
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 0 || routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("unconfirmed member became routable: %+v", d)
			}
			f.onMembership, f.ml.members = nil, nil
			if mode == "write conflict" {
				// The new controller has a dispatch checkpoint but no
				// confirmed ID. Wait for evidence before touching the PVC.
				f.step(0, 1, 1)
				f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
				f.step(0, 1, 1)
				f.ml.members = nil
			}
			f.step(1, 1, 1)
			f.complete()
			f.step(1, 2, 2)
			if f.group().Status.Dynamic.ReadyReplicas != 1 {
				t.Fatal("cleaned host failed to return")
			}
		})
	}
}

func TestPVCRecoveryDispatchFence(t *testing.T) {
	for _, mode := range []string{"lost reply", "list error", "absent", "conflict", "expired token"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			f.step(1, 0, 0)
			f.complete()
			f.ml.joinFn = func(_, _ string) error {
				f.joins++
				switch mode {
				case "conflict":
					g := f.group()
					g.Labels = map[string]string{"event": "during-init"}
					f.must(f.client.Update(t.Context(), g))
					fallthrough
				case "lost reply":
					return errors.New("context deadline exceeded")
				case "list error":
					f.onMembership = func(int) error { return errors.New("membership unavailable") }
				case "expired token":
					if f.joins == 1 {
						return errors.New("/admin/v1/init returned status 400: token expired")
					}
					f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "2000"}}
				}
				return nil
			}
			if mode == "expired token" {
				f.step(1, 2, 2)
				if f.group().Status.Dynamic.ReadyReplicas != 1 {
					t.Fatal("explicit token rejection prevented a safe retry")
				}
				return
			}
			_, err := f.reconcile()
			if (mode == "conflict" && !apierrors.IsConflict(err)) || (mode != "conflict" && err != nil) {
				t.Fatalf("unexpected status error: %v", err)
			}
			f.onMembership = nil
			f.step(1, 1, 1)
			f.must(f.client.Delete(t.Context(), f.job()))
			for range 4 {
				wait := f.step(1, 1, 1)
				d := f.group().Status.Dynamic
				if wait <= 0 || d.ReadyReplicas != 0 || d.Hosts[0].State != dynamicHostStateInitUncertain || d.Hosts[0].PVCCleanup == nil {
					t.Fatalf("lost pending init: %+v", d)
				}
			}
			f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "2000", Online: true}}
			f.step(1, 1, 1)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || d.Hosts[0].PVCCleanup != nil {
				t.Fatalf("confirmed membership failed to converge: %+v", d)
			}
		})
	}
}

func TestPVCRecoveryRevocationConflict(t *testing.T) {
	for _, mode := range []string{"entry", "before token", "after token", "replacement Group", "replacement Job", "new dispatch", "before init"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			f.step(1, 0, 0)
			f.complete()
			inject := func() {
				g := f.group()
				if mode != "before init" {
					f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000"}}
				}
				switch mode {
				case "replacement Group":
					f.onRead = func(o client.Object) error {
						if current, ok := o.(*marklogicv1.MarklogicGroup); ok {
							current.UID = "new"
						}
						return nil
					}
					fallthrough
				case "entry", "before token", "after token", "before init":
					g.Labels = map[string]string{"event": "preserve"}
					f.must(f.client.Update(t.Context(), g))
				case "replacement Job":
					g.Status.Dynamic.Hosts[0].PVCCleanup.JobUID = "different"
					f.must(f.client.Status().Update(t.Context(), g))
				case "new dispatch":
					g.Status.Dynamic.Hosts[0].State = dynamicHostStateRejoining
					f.must(f.client.Status().Update(t.Context(), g))
				}
			}
			start := f.reads
			wantTokens := 0
			if mode == "after token" || mode == "before init" {
				wantTokens = 1
				f.onToken = inject
			} else {
				f.onMembership = func(n int) error {
					if n == start+1 && mode != "before token" || n == start+2 && mode == "before token" {
						inject()
					}
					return nil
				}
			}
			_, err := f.reconcile()
			if !apierrors.IsConflict(err) || f.joins != 0 || f.tokens != wantTokens || f.creates != 1 {
				t.Fatalf("unexpected conflict result: %v tokens=%d joins=%d", err, f.tokens, f.joins)
			}
			f.onMembership, f.onToken, f.onRead, f.ml.members = nil, nil, nil, nil
			g := f.group()
			h := g.Status.Dynamic.Hosts[0]
			revoke := mode == "entry" || mode == "before token" || mode == "after token"
			if h.PVCCleanup == nil || h.PVCCleanup.Interrupted != revoke {
				t.Fatalf("unexpected revocation: %+v", h)
			}
			if revoke {
				if g.Labels["event"] != "preserve" {
					t.Fatal("metadata was overwritten")
				}
				for range 3 {
					f.step(1, wantTokens, 0)
				}
			} else if mode == "before init" {
				f.step(1, 2, 1)
			}
		})
	}
}

// The lower ordinal can fail its final checks after observing a peer.
// Only a peer actually seen in the membership list loses its old receipt.
func TestPVCRecoveryRevokesPeerOnPreparationFailure(t *testing.T) {
	for _, mode := range []string{"metadata", "not ready", "changed Job", "read error", "last Pod read", "before token"} {
		for _, returns := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/returns=%t", mode, returns), func(t *testing.T) {
				f := newPVCRestartTest(t)
				low := mlmanage.GroupHost{Name: "dynamic-0", HostID: "1000", Online: true}
				high := f.addPeer()
				f.provision(high.Name, "-1")
				f.ml.members = []mlmanage.GroupHost{low, high}
				f.step(0, 0, 0)
				f.ml.members = []mlmanage.GroupHost{low}
				f.step(1, 0, 0)
				f.ml.members = nil
				f.step(2, 0, 0)
				f.complete()
				original := f.jobFor(high.Name)
				f.completeJob(original)

				start := f.reads
				f.onMembership = func(n int) error {
					f.ml.members = nil
					if returns && (mode == "before token" && n == start+2 || mode != "before token" && f.tokens == 1) {
						f.ml.members = []mlmanage.GroupHost{high}
					}
					return nil
				}
				f.onToken = func() {
					if mode == "metadata" {
						g := f.group()
						g.Labels = map[string]string{"event": "keep"}
						f.must(f.client.Update(t.Context(), g))
					}
					podReads := 0
					f.onRead = func(o client.Object) error {
						switch obj := o.(type) {
						case *corev1.Pod:
							podReads++
							if mode == "not ready" {
								obj.Status.Conditions = nil
							}
							if mode == "last Pod read" && podReads == 2 {
								return apierrors.NewServiceUnavailable("Pod unavailable")
							}
						case *batchv1.Job:
							switch mode {
							case "changed Job":
								obj.UID = "other"
							case "read error", "before token":
								return apierrors.NewServiceUnavailable("Job unavailable")
							}
						}
						return nil
					}
				}
				_, err := f.reconcile()
				f.onMembership, f.onToken, f.onRead = nil, nil, nil
				g := f.group()
				if err == nil || f.tokens != 1 || f.joins != 0 || f.creates != 2 || f.reads != start+3 {
					t.Fatalf("expected failure after the final membership read: %v", err)
				}
				if mode == "metadata" && (!apierrors.IsConflict(err) || g.Labels["event"] != "keep") {
					t.Fatalf("lost metadata or original conflict: %v", err)
				}
				h, _ := findDynamicHostStatusByPod(g.Status.Dynamic.Hosts, high.Name)
				if h.PVCCleanup == nil || h.PVCCleanup.JobUID != string(original.UID) || h.PVCCleanup.Interrupted != returns {
					t.Fatalf("incorrect peer receipt: %+v", h.PVCCleanup)
				}
				f.ml.members = []mlmanage.GroupHost{low}
				f.ml.joinFn = func(host, _ string) error {
					if host != drainPodFQDN(high.Name) {
						t.Fatalf("unexpected init for %s", host)
					}
					f.joins++
					f.ml.members = []mlmanage.GroupHost{low, high}
					return nil
				}
				if returns {
					for range 3 {
						f.step(2, 1, 0)
					}
					f.must(f.client.Delete(t.Context(), original))
					f.step(3, 1, 0)
					current := f.jobFor(high.Name)
					if current.UID == original.UID {
						t.Fatal("missing fresh peer receipt")
					}
					f.completeJob(current)
				}
				f.step(f.creates, 2, 1)
				if d := f.group().Status.Dynamic; d.ReadyReplicas != 2 || d.Phase != dynamicPhaseIdle {
					t.Fatalf("failed to recover with a valid receipt: %+v", d)
				}
			})
		}
	}
}

func TestPVCRecoveryRevocationWriteFailure(t *testing.T) {
	for _, mode := range []string{"entry", "before token", "after token", "saved", "new receipt", "no return", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			f.step(1, 0, 0)
			f.complete()
			appear := func() { f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000"}} }
			tokens := 0
			switch mode {
			case "entry":
				appear()
			case "before token":
				start := f.reads
				f.onMembership = func(n int) error {
					if n == start+2 {
						appear()
					}
					return nil
				}
			default:
				tokens = 1
				if mode != "no return" {
					f.onToken = appear
				}
			}
			writes := 0
			unavailable := apierrors.NewServiceUnavailable("original status failure")
			f.client = interceptor.NewClient(f.client, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				writes++
				if writes > 1 && mode != "unavailable" {
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}
				switch mode {
				case "saved":
					f.must(c.SubResource(sub).Patch(ctx, obj, patch, opts...))
				case "new receipt":
					g := f.group()
					g.Status.Dynamic.Hosts[0].PVCCleanup.JobUID = "new"
					f.must(c.Status().Update(ctx, g))
				}
				return unavailable
			}})
			_, err := f.reconcile()
			f.ml.members, f.onMembership, f.onToken = nil, nil, nil
			if !errors.Is(err, unavailable) || f.creates != 1 || f.tokens != tokens || f.joins != 0 {
				t.Fatalf("expected original write failure before init: %v", err)
			}
			binding := f.group().Status.Dynamic.Hosts[0].PVCCleanup
			switch mode {
			case "no return":
				if writes != 1 || binding == nil || binding.Interrupted {
					t.Fatal("unrelated write failure consumed a valid Job")
				}
				f.step(1, 2, 1)
				return
			case "unavailable":
				if writes < 2 || writes > 6 {
					t.Fatalf("expected a bounded revocation attempt, got %d patches", writes)
				}
				return
			case "new receipt":
				if writes != 1 || binding == nil || binding.JobUID != "new" || binding.Interrupted {
					t.Fatal("changed the new receipt")
				}
			case "saved":
				if writes != 1 || binding != nil {
					t.Fatal("replayed a successful revocation after the response was lost")
				}
			default:
				if writes != 2 || binding == nil || !binding.Interrupted {
					t.Fatalf("missed revocation after failed status write: %+v", binding)
				}
			}
			for range 3 {
				f.step(1, tokens, 0)
			}
		})
	}
}

func TestPVCRecoveryAllowsIndependentFirstJoin(t *testing.T) {
	for _, oldIndex := range []int{0, 1} {
		for _, mode := range []string{"forbidden", "unknown ID", "token retry", "token denied", "both old", "active Job", "uncertain init", "first init pending", "wrong mount", "read error"} {
			t.Run(fmt.Sprintf("old=%d/%s", oldIndex, mode), func(t *testing.T) {
				f := newPVCRestartTest(t)
				members := []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}, f.addPeer()}
				f.provision("dynamic-1", "-1")
				old, fresh := members[oldIndex], members[1-oldIndex]
				f.ml.members = members
				f.step(0, 0, 0)
				hosts := f.group().Status.Dynamic.Hosts
				h := hosts[oldIndex]
				if mode == "unknown ID" || mode == "first init pending" {
					h.HostID = ""
				}
				if mode == "first init pending" {
					h.State = dynamicHostStateJoining
				}
				if mode != "both old" {
					setDynamicHostRecords(t, f.drainHarness, h)
				}
				f.ml.members = nil
				jobs := 0
				if mode == "active Job" || mode == "uncertain init" {
					f.step(1, 0, 0)
					jobs++
					if mode == "uncertain init" {
						f.completeJob(f.jobFor(old.Name))
						h, _ = findDynamicHostStatusByPod(f.group().Status.Dynamic.Hosts, old.Name)
						h.State = dynamicHostStateRejoining
						setDynamicHostRecords(t, f.drainHarness, h)
					}
				}
				if mode == "wrong mount" {
					p := &corev1.Pod{}
					f.get(fresh.Name, p)
					p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "datadir-" + old.Name
					f.must(f.client.Update(t.Context(), p))
				}
				f.onRead = func(o client.Object) error {
					if _, ok := o.(*batchv1.Job); !ok {
						return nil
					}
					if mode == "unknown ID" {
						t.Fatal("attempted to read a Job without an old ID")
					}
					if mode == "read error" {
						return apierrors.NewServiceUnavailable("unavailable")
					}
					return apierrors.NewForbidden(batchv1.Resource("jobs"), "cleanup", errors.New("denied"))
				}
				f.ml.requestTokenFn = func(_, _, host, _ string) (string, error) {
					if host != drainPodFQDN(fresh.Name) {
						t.Fatalf("token for old member %s", host)
					}
					f.tokens++
					if mode == "token retry" && f.tokens == 1 {
						return "", context.DeadlineExceeded
					}
					if mode == "token denied" {
						return "", errors.New("token request returned status 403")
					}
					return "fresh", nil
				}
				f.ml.joinFn = func(host, token string) error {
					if host != drainPodFQDN(fresh.Name) || token != "fresh" {
						t.Fatalf("wrong init target %s", host)
					}
					f.joins++
					f.ml.members = append(f.ml.members, fresh)
					return nil
				}
				progress := mode == "forbidden" || mode == "unknown ID" || mode == "token retry"
				for round := range 3 {
					wait, err := f.reconcile()
					f.must(err)
					d := f.group().Status.Dynamic
					blocked, ok := findDynamicHostStatusByPod(d.Hosts, old.Name)
					if !ok || routableDynamicMember(blocked) || blocked.HostID != h.HostID || f.creates != jobs {
						t.Fatalf("changed blocked member: %+v", blocked)
					}
					if mode == "token denied" && wait != 30*time.Second {
						t.Fatalf("lost blocked member recheck after peer rejection: %v", wait)
					}
					if progress && (mode != "token retry" || round != 0) && (wait != 30*time.Second || blocked.Attempts != 0 || blocked.Message == "" || d.Phase != dynamicPhaseDegraded) {
						t.Fatalf("lost recovery status or recheck: %v %+v", wait, d)
					}
				}
				d := f.group().Status.Dynamic
				peer, ok := findDynamicHostStatusByPod(d.Hosts, fresh.Name)
				if mode == "token denied" {
					if !ok || f.tokens == 0 || f.joins != 0 || routableDynamicMember(peer) {
						t.Fatalf("failed peer exposed or not attempted: %+v", d)
					}
					return
				}
				want := 0
				if progress {
					want = 1
				}
				wantTokens := want
				if mode == "token retry" {
					wantTokens++
				}
				if !ok || f.tokens != wantTokens || f.joins != want || d.ReadyReplicas != int32(want) || routableDynamicMember(peer) != progress {
					t.Fatalf("tokens=%d joins=%d expected=%d status=%+v", f.tokens, f.joins, want, d)
				}
				if mode == "first init pending" {
					f.ml.members = []mlmanage.GroupHost{old}
					f.step(0, 1, 1)
				} else if progress {
					f.ml.members = members
					f.step(0, wantTokens, 1)
				}
				if progress || mode == "first init pending" {
					if d := f.group().Status.Dynamic; d.Phase != dynamicPhaseIdle || d.ReadyReplicas != 2 {
						t.Fatalf("restored old member did not converge: %+v", d)
					}
				}
			})
		}
	}
}

func TestPVCRecoveryFirstInitOutcome(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		for _, tc := range []struct {
			name      string
			err       error
			immediate bool
			rejected  bool
		}{
			{"lost response", context.DeadlineExceeded, true, false},
			{"EOF", io.EOF, true, false},
			{"delayed member", context.DeadlineExceeded, false, false},
			{"accepted but not listed", nil, false, false},
			{"not sent", &tls.CertificateVerificationError{Err: errors.New("untrusted")}, false, true},
			{"refused", errors.New("/admin/v1/init returned status 403"), false, true},
		} {
			t.Run(fmt.Sprintf("blocked=%t/%s", blocked, tc.name), func(t *testing.T) {
				f := newPVCRestartTest(t)
				member := mlmanage.GroupHost{Name: "dynamic-0", HostID: "1000", Online: true}
				if blocked {
					member = f.addPeer()
					f.provision(member.Name, "-1")
					f.ml.members = nil
					f.onRead = func(o client.Object) error {
						if _, ok := o.(*batchv1.Job); ok {
							return apierrors.NewForbidden(batchv1.Resource("jobs"), "cleanup", errors.New("denied"))
						}
						return nil
					}
				} else {
					setDynamicHostRecords(t, f.drainHarness)
				}
				f.ml.joinFn = func(host, _ string) error {
					if host != drainPodFQDN(member.Name) {
						t.Fatalf("unexpected init target %s", host)
					}
					f.joins++
					if tc.immediate {
						f.ml.members = []mlmanage.GroupHost{member}
					}
					return tc.err
				}
				wait := f.step(0, 1, 1)
				h, ok := findDynamicHostStatusByPod(f.group().Status.Dynamic.Hosts, member.Name)
				if !ok || routableDynamicMember(h) || h.PVCCleanup != nil {
					t.Fatalf("unconfirmed member: %+v", h)
				}
				if tc.rejected {
					if h.State != dynamicHostStateFailed || h.MemberPodUID != "" {
						t.Fatalf("definitive failure mistaken for possible dispatch: %+v", h)
					}
					return
				}
				if wait <= 0 || h.State != dynamicHostStateInitUncertain || h.PodUID == "" || h.MemberPodUID != h.PodUID {
					t.Fatalf("missing first init checkpoint: wait=%s host=%+v", wait, h)
				}
				if !tc.immediate {
					for range 3 {
						if f.step(0, 1, 1) <= 0 || f.group().Status.Dynamic.ReadyReplicas != 0 {
							t.Fatal("stopped checking an unresolved first init")
						}
					}
					f.ml.members = []mlmanage.GroupHost{member}
				}
				f.step(0, 1, 1)
				d := f.group().Status.Dynamic
				joined, ok := findDynamicHostStatusByPod(d.Hosts, member.Name)
				if !ok || joined.HostID != member.HostID || !routableDynamicMember(joined) || d.ReadyReplicas != 1 {
					t.Fatalf("confirmed member not routed: %+v", d)
				}
				if blocked {
					f.ml.members = append(f.ml.members, mlmanage.GroupHost{Name: "dynamic-0", HostID: "1000", Online: true})
					f.step(0, 1, 1)
				}
				if d := f.group().Status.Dynamic; d.Phase != dynamicPhaseIdle || d.ReadyReplicas != d.DesiredReplicas {
					t.Fatalf("did not converge after confirmation: %+v", d)
				}
			})
		}
	}
}

func newPVCInitAttempt(t *testing.T, recovery bool) (*pvcRecoveryTest, int) {
	t.Helper()
	f := newPVCRestartTest(t)
	if recovery {
		f.step(1, 0, 0)
		f.complete()
		return f, 1
	}
	setDynamicHostRecords(t, f.drainHarness)
	return f, 0
}

func TestPVCRecoveryRejectedInitBeforeRefresh(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		for _, mode := range []string{"success", "unready", "read error", "new UID", "response lost"} {
			t.Run(fmt.Sprintf("recovery=%t/%s", recovery, mode), func(t *testing.T) {
				f, jobs := newPVCInitAttempt(t, recovery)
				f.onToken = func() {
					if f.tokens != 2 {
						return
					}
					h := f.group().Status.Dynamic.Hosts[0]
					if pendingPVCInit(h) || routableDynamicMember(h) || (h.PVCCleanup != nil) != recovery {
						t.Fatalf("refresh inherited a rejected init: %+v", h)
					}
					switch mode {
					case "unready":
						p := &corev1.Pod{}
						f.get(h.PodName, p)
						p.Status.Conditions = nil
						f.must(f.client.Status().Update(t.Context(), p))
					case "new UID":
						recreateDynamicPodForTest(t, f.drainHarness, "replacement", true, true)
						f.attach()
					case "read error":
						f.onRead = func(o client.Object) error {
							if _, ok := o.(*corev1.Pod); ok {
								return apierrors.NewServiceUnavailable("read interrupted")
							}
							return nil
						}
					}
				}
				member := mlmanage.GroupHost{Name: "dynamic-0", HostID: "2000", Online: true}
				f.ml.joinFn = func(_, _ string) error {
					f.joins++
					if f.joins == 1 {
						return errors.New("/admin/v1/init returned status 400: token expired")
					}
					if mode == "response lost" {
						return io.EOF
					}
					f.ml.members = []mlmanage.GroupHost{member}
					return nil
				}
				switch mode {
				case "success":
					f.step(jobs, 2, 2)
				case "response lost":
					for range 4 {
						if f.step(jobs, 2, 2) <= 0 || !pendingPVCInit(f.group().Status.Dynamic.Hosts[0]) {
							t.Fatal("lost the second, possibly accepted init")
						}
					}
					f.ml.members = []mlmanage.GroupHost{member}
					f.step(jobs, 2, 2)
				default:
					_, err := f.reconcile()
					if err == nil || f.tokens != 2 || f.joins != 1 || pendingPVCInit(f.group().Status.Dynamic.Hosts[0]) {
						t.Fatalf("unexpected second dispatch: err=%v tokens=%d init=%d", err, f.tokens, f.joins)
					}
					f.onRead = nil
					if mode == "unready" {
						makeDynamicPodReadyForTest(t, f.drainHarness)
					}
					if recovery && mode == "new UID" {
						for range 3 {
							f.step(jobs, 2, 1)
						}
						return
					}
					f.step(jobs, 3, 2)
				}
				d := f.group().Status.Dynamic
				if d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) || d.Hosts[0].HostID != member.HostID {
					t.Fatalf("confirmed member did not converge: %+v", d)
				}
			})
		}
	}
}

func TestPVCRecoveryRejectedInitWriteFailure(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		for _, mode := range []string{"metadata", "unavailable", "saved", "new attempt", "new owner", "new Group", "outage"} {
			t.Run(fmt.Sprintf("recovery=%t/%s", recovery, mode), func(t *testing.T) {
				f, jobs := newPVCInitAttempt(t, recovery)
				denial := &tls.CertificateVerificationError{Err: errors.New("not sent")}
				f.ml.joinFn = func(_, _ string) error {
					f.joins++
					if f.joins == 1 {
						if mode == "metadata" {
							g := f.group()
							g.Labels = map[string]string{"unrelated": "preserve"}
							f.must(f.client.Update(t.Context(), g))
							return errors.New("/admin/v1/init returned status 403")
						}
						return denial
					}
					f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "2000", Online: true}}
					return nil
				}
				writes := 0
				f.client = interceptor.NewClient(f.client, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if f.joins == 1 {
						writes++
						if mode == "outage" {
							return apierrors.NewServiceUnavailable("unavailable")
						}
						if writes == 1 {
							switch mode {
							case "saved":
								f.must(c.SubResource(sub).Patch(ctx, obj, patch, opts...))
								fallthrough
							case "unavailable":
								return apierrors.NewServiceUnavailable("lost response")
							case "new attempt", "new owner", "new Group":
								g := f.group()
								h := &g.Status.Dynamic.Hosts[0]
								if mode == "new Group" {
									g.UID = "other"
									f.must(c.Update(ctx, g))
								} else {
									if mode == "new owner" {
										h.PodUID, h.MemberPodUID = "other", "other"
									} else if recovery {
										h.PVCCleanup.JobUID = "later"
									} else {
										h.State = dynamicHostStateInitUncertain
									}
									f.must(c.Status().Update(ctx, g))
								}
							}
						}
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}})
				_, err := f.reconcile()
				if err == nil || f.creates != jobs || f.tokens != 1 || f.joins != 1 {
					t.Fatalf("did not stop after write failure: %v", err)
				}
				g := f.group()
				h := g.Status.Dynamic.Hosts[0]
				switch mode {
				case "new attempt", "new owner", "new Group", "outage":
					if !pendingPVCInit(h) || (mode == "outage" && (writes < 2 || writes > 6)) || (mode != "outage" && writes != 1) {
						t.Fatalf("overwrote another dispatch or unbounded retry: writes=%d host=%+v", writes, h)
					}
				default:
					if pendingPVCInit(h) || (mode == "metadata" && g.Labels["unrelated"] != "preserve") || (mode == "saved" && writes != 1) {
						t.Fatalf("incorrect correction: writes=%d host=%+v", writes, h)
					}
					f.step(jobs, 2, 2)
					if f.group().Status.Dynamic.ReadyReplicas != 1 {
						t.Fatal("did not recover after a definite result")
					}
				}
			})
		}
	}
}

func TestPVCRecoveryAcrossScaleGap(t *testing.T) {
	for _, mode := range []string{"joined", "rejoined", "joining", "init-uncertain", "rejoining", "rejoin-pending", "fresh", "registered"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			low := mlmanage.GroupHost{Name: "dynamic-0", HostID: "1000", Online: true}
			high := f.addPeer()
			f.ml.hostOnlineFn = func(id string) (bool, error) { return f.ml.GetHostOnline(t.Context(), id) }
			f.provision(high.Name, "-1")
			registered := high
			registered.Name = drainPodFQDN(high.Name)
			f.ml.members = []mlmanage.GroupHost{low}
			// Reach the actual dispatch checkpoints, including a lost reply
			// followed by a conflict persisting its outcome.
			f.ml.joinFn = func(host, _ string) error {
				if host != registered.Name {
					t.Fatalf("unexpected initial target %s", host)
				}
				f.joins++
				if mode == "joining" || (mode == "rejoining" && f.joins == 2) {
					g := f.group()
					g.Labels = map[string]string{"event": "during-init"}
					f.must(f.client.Update(t.Context(), g))
					return io.EOF
				}
				if mode == "init-uncertain" {
					return io.EOF
				}
				f.ml.members = append(f.ml.members, registered)
				return nil
			}
			jobs, calls := 0, 0
			if mode != "fresh" {
				if mode == "rejoining" || mode == "rejoined" {
					f.step(0, 1, 1)
					f.ml.members = []mlmanage.GroupHost{low}
					f.step(1, 1, 1)
					f.completeJob(f.jobFor(high.Name))
					jobs, calls = 1, 1
				}
				_, err := f.reconcile()
				calls++
				if (mode == "joining" || mode == "rejoining") != apierrors.IsConflict(err) || f.joins != calls || f.tokens != calls {
					t.Fatalf("did not reach the requested checkpoint: err=%v calls=%d", err, f.joins)
				}
			}
			if mode != "registered" {
				f.ml.members = []mlmanage.GroupHost{low}
			}
			f.onRead = func(o client.Object) error {
				if _, ok := o.(*batchv1.Job); ok {
					return apierrors.NewForbidden(batchv1.Resource("jobs"), "cleanup", errors.New("denied"))
				}
				return nil
			}
			if mode == "rejoin-pending" {
				f.step(jobs, calls, calls)
			}
			before, _ := findDynamicHostStatusByPod(f.group().Status.Dynamic.Hosts, high.Name)
			if mode != "fresh" && mode != "registered" && before.State != mode {
				t.Fatalf("unexpected starting state: %+v", before)
			}
			f.deletePod(high.Name)
			f.setDesired(1)
			f.step(jobs, calls, calls)
			if _, kept := findDynamicHostStatusByPod(f.group().Status.Dynamic.Hosts, high.Name); kept != (mode != "fresh") {
				t.Fatal("temporary scale-in changed the history of a retained volume")
			}
			f.setDesired(2)
			p := readyDynamicPod(high.Name)
			p.UID = "replacement"
			f.must(f.client.Create(t.Context(), p))
			f.attachTo(high.Name)
			f.ml.joinFn = func(host, _ string) error {
				if mode != "fresh" || host != drainPodFQDN(high.Name) {
					t.Fatalf("unexpected init of %s", host)
				}
				f.joins++
				f.ml.members = append(f.ml.members, high)
				return nil
			}
			for range 6 {
				_, err := f.reconcile()
				f.must(err)
			}
			d := f.group().Status.Dynamic
			h, ok := findDynamicHostStatusByPod(d.Hosts, high.Name)
			wantRoute := mode == "fresh" || mode == "registered"
			if !ok || routableDynamicMember(h) != wantRoute || f.replicas() != 2 || len(f.ml.removed) != 0 || f.creates != jobs {
				t.Fatalf("unexpected membership after reversal: %+v", d)
			}
			if mode == "fresh" {
				f.step(0, 1, 1)
			} else {
				if !wantRoute && (d.ReadyReplicas != 1 || h.HostID != before.HostID || pendingPVCInit(h) != pendingPVCInit(before)) {
					t.Fatalf("lost membership evidence: %+v", h)
				}
				f.ml.members = []mlmanage.GroupHost{low, registered}
				f.step(jobs, calls, calls)
			}
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 2 || d.Phase != dynamicPhaseIdle || (d.Drain != nil && d.Drain.Phase != marklogicv1.DynamicDrainPhaseCancelled) {
				t.Fatalf("did not recover after cancellation: %+v", d)
			}
		})
	}
}

func TestPVCRecoveryIndependentOfTwoBlockedHosts(t *testing.T) {
	for _, mode := range []string{"denied", "both unknown", "mixed", "other can clean", "other read failed", "other unready", "other initializing", "other Job", "same host ID", "wrong mount", "shared volume"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			old := []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}, f.addPeer()}
			f.provision("dynamic-1", "-1")
			f.ml.members = old
			f.step(0, 0, 0)
			host := f.group().Status.Dynamic.Hosts
			jobs := 0
			switch mode {
			case "both unknown":
				host[0].HostID = ""
				fallthrough
			case "mixed":
				host[1].HostID = ""
			case "same host ID":
				host[1].HostID = host[0].HostID
			case "other initializing":
				host[1].State = dynamicHostStateInitUncertain
				host[1].HostID = ""
			case "other Job":
				f.ml.members = old[:1]
				f.step(1, 0, 0)
				host = f.group().Status.Dynamic.Hosts
				jobs = 1
			}
			setDynamicHostRecords(t, f.drainHarness, host...)
			f.ml.members = nil
			f.setDesired(3)
			sts := &appsv1.StatefulSet{}
			f.get("dynamic", sts)
			*sts.Spec.Replicas = 3
			f.must(f.client.Update(t.Context(), sts))
			fresh := readyDynamicPod("dynamic-2")
			f.must(f.client.Create(t.Context(), fresh))
			f.provision(fresh.Name, "-2")
			if mode == "wrong mount" || mode == "other unready" {
				p := &corev1.Pod{}
				f.get("dynamic-1", p)
				if mode == "wrong mount" {
					p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "datadir-dynamic-2"
					f.must(f.client.Update(t.Context(), p))
				} else {
					p.Status.Conditions = nil
					f.must(f.client.Status().Update(t.Context(), p))
				}
			}
			otherReads := 0
			f.read = interceptor.NewClient(f.client, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
				if _, ok := o.(*batchv1.Job); ok {
					if k.Name == dynamicPVCRestartCleanupJobName("dynamic", "dynamic-1") {
						otherReads++
						switch mode {
						case "other can clean":
							return apierrors.NewNotFound(batchv1.Resource("jobs"), k.Name)
						case "other read failed":
							return apierrors.NewServiceUnavailable("cannot inspect the second job")
						}
					}
					return apierrors.NewForbidden(batchv1.Resource("jobs"), k.Name, errors.New("denied"))
				}
				err := c.Get(ctx, k, o, opts...)
				if mode == "shared volume" && k.Name == "test-volume-1" {
					o.SetUID("volume-uid-2")
				}
				return err
			}})
			f.ml.joinFn = func(target, _ string) error {
				if target != drainPodFQDN(fresh.Name) {
					t.Fatalf("unexpected target %s", target)
				}
				f.joins++
				f.ml.members = []mlmanage.GroupHost{{Name: fresh.Name, HostID: "1002", Online: true}}
				return nil
			}
			want := 0
			if mode == "denied" || mode == "both unknown" || mode == "mixed" {
				want = 1
			}
			for range 3 {
				wait := f.step(jobs, want, want)
				d := f.group().Status.Dynamic
				if d.ReadyReplicas != int32(want) || wait <= 0 || (want == 1 && (wait != 30*time.Second || d.Phase != dynamicPhaseDegraded)) {
					t.Fatalf("unexpected progress or recheck: wait=%v status=%+v", wait, d)
				}
				for _, h := range host {
					row, ok := findDynamicHostStatusByPod(d.Hosts, h.PodName)
					if !ok || routableDynamicMember(row) || row.HostID != h.HostID || row.Attempts != h.Attempts || (row.PVCCleanup == nil) != (h.PVCCleanup == nil) {
						t.Fatalf("changed retained target: %+v", row)
					}
				}
			}
			if (mode == "denied" || mode == "other read failed" || mode == "other can clean") && otherReads == 0 {
				t.Fatal("did not verify the other retained host")
			}
			if want == 1 {
				f.ml.members = append(f.ml.members, old...)
				f.step(0, 1, 1)
				if d := f.group().Status.Dynamic; d.Phase != dynamicPhaseIdle || d.ReadyReplicas != 3 {
					t.Fatalf("members did not converge: %+v", d)
				}
			}
		})
	}
}

func TestPVCRecoveryExhaustedFirstJoinDoesNotBlockSibling(t *testing.T) {
	for missing := 0; missing <= 2; missing++ {
		for _, timeouts := range []int{0, 2, 3} {
			t.Run(fmt.Sprintf("missing=%d/timeouts=%d", missing, timeouts), func(t *testing.T) {
				f, old := newPVCScaleUp(t, missing)
				requests, joins := [2]int{}, [2]int{}
				index := func(host string) int {
					switch host {
					case drainPodFQDN("dynamic-2"):
						return 0
					case drainPodFQDN("dynamic-3"):
						return 1
					}
					t.Fatalf("attempted to initialize an old member %s", host)
					return -1
				}
				f.ml.requestTokenFn = func(_, _, host, _ string) (string, error) {
					i := index(host)
					requests[i]++
					if i == 0 && requests[i] <= timeouts {
						return "", errors.New("token request timeout")
					}
					return "fixture", nil
				}
				f.ml.joinFn = func(host, _ string) error {
					i := index(host)
					joins[i]++
					f.ml.members = append(f.ml.members, mlmanage.GroupHost{Name: host, HostID: fmt.Sprint(1002 + i), Online: true})
					return nil
				}

				exhausted := timeouts == int(dynamicJoinRetryBudget)
				for step := range 10 {
					if step == 7 {
						f.ml.members = append(f.ml.members, old[:missing]...)
					}
					wait, err := f.reconcile()
					f.must(err)
					d := f.group().Status.Dynamic
					if f.creates != 0 {
						t.Fatal("submitted a cleanup")
					}
					for i, member := range old {
						h, ok := findDynamicHostStatusByPod(d.Hosts, member.Name)
						blocked := i < missing && step < 7
						if !ok || h.HostID != member.HostID || h.Attempts != 0 || routableDynamicMember(h) == blocked ||
							(blocked && (h.State != dynamicHostStateRejoinPending || h.Message == "")) {
							t.Fatalf("lost old registration or recovery diagnostic: %+v", h)
						}
					}
					if step < 4 {
						continue
					}
					first, _ := findDynamicHostStatusByPod(d.Hosts, "dynamic-2")
					second, _ := findDynamicHostStatusByPod(d.Hosts, "dynamic-3")
					wantReady := int32(4)
					if exhausted {
						wantReady--
						if first.State != dynamicHostStateFailed || first.Attempts != dynamicJoinRetryBudget ||
							first.Message == "" || routableDynamicMember(first) || requests[0] != timeouts || joins[0] != 0 {
							t.Fatalf("retried exhausted first join: %+v requests=%v joins=%v", first, requests, joins)
						}
					} else if !routableDynamicMember(first) || requests[0] != timeouts+1 || joins[0] != 1 {
						t.Fatalf("lost first join: %+v requests=%v joins=%v", first, requests, joins)
					}
					if missing > 0 && step < 7 {
						wantReady -= int32(missing)
						if wait != pvcRecoveryRecheckSeconds*time.Second || d.Phase != dynamicPhaseDegraded {
							t.Fatalf("lost recovery recheck: phase=%s wait=%v", d.Phase, wait)
						}
					}
					if requests[1] != 1 || joins[1] != 1 || !routableDynamicMember(second) || d.ReadyReplicas != wantReady {
						t.Fatalf("independent host blocked: requests=%v joins=%v ready=%d/%d host=%+v", requests, joins, d.ReadyReplicas, wantReady, second)
					}
				}
			})
		}
	}
}

func newPVCScaleUp(t *testing.T, missing int) (*pvcRecoveryTest, []mlmanage.GroupHost) {
	t.Helper()
	f := newPVCRestartTest(t)
	old := []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}, f.addPeer()}
	f.provision("dynamic-1", "-1")
	f.ml.members = old
	f.step(0, 0, 0)
	f.ml.members = old[missing:]
	f.onRead = func(obj client.Object) error {
		if _, ok := obj.(*batchv1.Job); ok {
			return apierrors.NewForbidden(batchv1.Resource("jobs"), "cleanup", errors.New("denied"))
		}
		return nil
	}
	f.step(0, 0, 0)
	f.setDesired(4)
	sts := &appsv1.StatefulSet{}
	f.get("dynamic", sts)
	*sts.Spec.Replicas = 4
	f.must(f.client.Update(t.Context(), sts))
	for _, suffix := range []string{"-2", "-3"} {
		pod := readyDynamicPod("dynamic" + suffix)
		f.must(f.client.Create(t.Context(), pod))
		f.provision(pod.Name, suffix)
	}
	return f, old
}

func TestPVCRecoveryExhaustedSiblingSafety(t *testing.T) {
	for _, mode := range []string{"lost response", "shared volume", "unreadable volume", "new Pod UID", "wrong mount", "ambiguous member", "previous owner"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := newPVCScaleUp(t, 1)
			f.ml.requestTokenFn = func(_, _, host, _ string) (string, error) {
				if host != drainPodFQDN("dynamic-2") {
					t.Fatalf("unsafe token request for %s", host)
				}
				f.tokens++
				if mode == "lost response" {
					return "fixture", nil
				}
				return "", errors.New("token request timeout")
			}
			f.ml.joinFn = func(_, _ string) error {
				f.joins++
				return io.EOF
			}
			requests, inits := 3, 0
			if mode == "lost response" {
				requests, inits = 1, 1
			}
			for i := range requests {
				f.step(0, i+1, inits)
			}
			switch mode {
			case "shared volume", "unreadable volume", "new Pod UID":
				read := f.onRead
				f.onRead = func(o client.Object) error {
					if p, ok := o.(*corev1.Pod); ok && p.Name == "dynamic-2" && mode == "new Pod UID" {
						p.UID = "replacement"
					}
					if v, ok := o.(*corev1.PersistentVolume); ok && v.Name == "test-volume-2" {
						if mode == "unreadable volume" {
							return apierrors.NewServiceUnavailable("cannot verify the volume")
						}
						if mode == "shared volume" {
							v.UID = "volume-uid-3"
						}
					}
					return read(o)
				}
			case "wrong mount":
				p := &corev1.Pod{}
				f.get("dynamic-2", p)
				p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "datadir-dynamic-3"
				f.must(f.client.Update(t.Context(), p))
			case "ambiguous member":
				f.ml.members = append(f.ml.members, mlmanage.GroupHost{Name: "dynamic-2.other.namespace", HostID: "other"})
			case "previous owner":
				rows := f.group().Status.Dynamic.Hosts
				for i := range rows {
					if rows[i].PodName == "dynamic-2" {
						rows[i].MemberPodUID = "earlier-pod"
					}
				}
				setDynamicHostRecords(t, f.drainHarness, rows...)
			}
			for range 4 {
				if f.step(0, requests, inits) <= 0 {
					t.Fatal("lost recheck")
				}
				d := f.group().Status.Dynamic
				h, ok := findDynamicHostStatusByPod(d.Hosts, "dynamic-2")
				if !ok || d.ReadyReplicas != 1 || routableDynamicMember(h) || pendingPVCInit(h) != (inits == 1) {
					t.Fatalf("lost failed or uncertain sibling: %+v", d)
				}
			}
		})
	}
}

func TestPVCRecoveryUsesCurrentCountsOnMemberReturn(t *testing.T) {
	for _, stage := range []string{"before token", "after token"} {
		t.Run(stage, func(t *testing.T) {
			f := newPVCRestartTest(t)
			peer := f.addPeer()
			f.step(1, 0, 0)
			f.complete()
			f.setDesired(3)
			f.ml.members = nil
			p := &corev1.Pod{}
			f.get(peer.Name, p)
			p.Status.Conditions = nil
			f.must(f.client.Status().Update(t.Context(), p))
			reappear := func() { f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000"}} }
			wantTokens := 0
			if stage == "before token" {
				start := f.reads
				f.onMembership = func(n int) error {
					if n == start+2 {
						reappear()
					}
					return nil
				}
			} else {
				f.onToken = reappear
				wantTokens = 1
			}
			f.step(1, wantTokens, 0)
			d := f.group().Status.Dynamic
			if d.DesiredReplicas != 3 || d.LocalReadyReplicas != 1 || d.ReadyReplicas != 0 || len(d.Hosts) != 2 ||
				routableDynamicMember(d.Hosts[0]) || routableDynamicMember(d.Hosts[1]) {
				t.Fatalf("stale counts after revocation: %+v", d)
			}
		})
	}
}

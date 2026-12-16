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

// All objects live in the fake client. No Job, Pod or volume is started.
type pvcRecoveryTest struct {
	*drainHarness
	tokens, joins int
	read          client.Reader
	onRead        func(client.Object) error
	onToken       func()
	onMembership  func(int) error
	reads         int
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

func (f *pvcRecoveryTest) step(wantTokens, wantJoins int) time.Duration {
	f.t.Helper()
	wait, err := f.reconcile()
	f.must(err)
	if f.tokens != wantTokens || f.joins != wantJoins {
		f.t.Fatalf("tokens/joins=%d/%d, want %d/%d, status=%+v", f.tokens, f.joins, wantTokens, wantJoins, f.group().Status.Dynamic)
	}
	return wait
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

func TestLegacyPVCRestartCleanupIsDisabled(t *testing.T) {
	if cleaned, err := DynamicPVCRestartCleanup(nil, nil); cleaned || err == nil || !strings.Contains(err.Error(), "Progress Support") {
		t.Fatalf("unexpected legacy cleanup result: cleaned=%t err=%v", cleaned, err)
	}
}

func TestPVCLostRegistrationRequiresSupport(t *testing.T) {
	original := DynamicPVCRestartCleanup
	t.Cleanup(func() { DynamicPVCRestartCleanup = original })
	DynamicPVCRestartCleanup = func(*OperatorContext, *corev1.Pod) (bool, error) {
		t.Fatal("reconciliation called the deprecated cleanup hook")
		return true, nil
	}
	for _, prior := range []string{"none", "active", "succeeded", "failed"} {
		t.Run(prior, func(t *testing.T) {
			f := newPVCRestartTest(t)
			legacy := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
				Namespace: drainTestNamespace, Name: "dynamic-restart-clean-dynamic-0", UID: "previous",
			}}
			switch prior {
			case "active":
				legacy.Status.Active = 1
			case "succeeded":
				legacy.Status.Succeeded = 1
			case "failed":
				legacy.Status.Failed = 1
			}
			if prior != "none" {
				f.must(f.client.Create(t.Context(), legacy))
			}
			// Even a client with full Job access must make no use of it.
			raw := f.client
			f.client = interceptor.NewClient(raw, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
					if _, ok := o.(*batchv1.Job); ok {
						t.Fatal("read a cleanup Job")
					}
					return c.Get(ctx, k, o, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, o client.ObjectList, opts ...client.ListOption) error {
					if _, ok := o.(*batchv1.JobList); ok {
						t.Fatal("listed cleanup Jobs")
					}
					return c.List(ctx, o, opts...)
				},
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					t.Fatal("created a resource during recovery")
					return nil
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Fatal("removed a resource during recovery")
					return nil
				},
			})
			f.read = f.client
			var version string
			for range 4 {
				wait := f.step(0, 0)
				g := f.group()
				d := g.Status.Dynamic
				h := d.Hosts[0]
				if wait != pvcRecoveryRecheckSeconds*time.Second || d.Phase != dynamicPhaseDegraded || d.Reason != dynamicReasonClusterRestart ||
					d.ReadyReplicas != 0 || h.State != dynamicHostStateRejoinPending || h.Attempts != 0 || h.HostID != "1000" || routableDynamicMember(h) ||
					!strings.Contains(d.Message, h.PodName) || !strings.Contains(d.Message, "Progress Support") || d.Message != h.Message {
					t.Fatalf("lost recovery notice or exposed absent host: wait=%s status=%+v", wait, d)
				}
				if version != "" && g.ResourceVersion != version {
					t.Fatal("unchanged recovery rewrote status")
				}
				version = g.ResourceVersion
			}
			if prior != "none" {
				after := &batchv1.Job{}
				f.must(raw.Get(t.Context(), client.ObjectKeyFromObject(legacy), after))
				if after.UID != legacy.UID || after.ResourceVersion != legacy.ResourceVersion {
					t.Fatal("changed a legacy Job")
				}
			}
			f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
			f.step(0, 0)
			if d := f.group().Status.Dynamic; d.Phase != dynamicPhaseIdle || d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("registration failed to recover: %+v", d)
			}
		})
	}
}

func legacyCleanupPodForTest(claim string) *corev1.Pod {
	// The 1.3.1 Job template did not include the managed-by or task labels.
	owner := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "earlier-job", UID: "earlier-uid"}}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: drainTestNamespace, Name: "old-cleanup", UID: "cleanup-uid",
			Labels:          map[string]string{"app.kubernetes.io/name": "marklogic", "app.kubernetes.io/instance": "dynamic", "app.kubernetes.io/component": "dynamic-host"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, batchv1.SchemeGroupVersion.WithKind("Job"))}},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: dataDirPVCName, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func TestPVCLegacyWriter(t *testing.T) {
	for _, mode := range []string{"registered", "during token", "pending", "terminal", "unrelated volume", "read error"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			writer := legacyCleanupPodForTest("datadir-dynamic-0")
			registered := []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
			f.ml.members = registered
			tokens := 0
			switch mode {
			case "during token":
				f.ml.members = nil
				setDynamicHostRecords(t, f.drainHarness)
				f.onToken = func() { f.must(f.client.Create(t.Context(), writer)) }
				if wait := f.step(1, 0); wait <= 0 || f.group().Status.Dynamic.Hosts[0].State != dynamicHostStateRejoinPending {
					t.Fatal("legacy writer was not recorded after token acquisition")
				}
				tokens++
			case "read error":
				f.ml.members = nil
				setDynamicHostRecords(t, f.drainHarness)
				f.read = interceptor.NewClient(f.client, interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return apierrors.NewServiceUnavailable("unavailable")
				}})
				if _, err := f.reconcile(); !apierrors.IsServiceUnavailable(err) || f.tokens != 0 || f.joins != 0 {
					t.Fatalf("unverified volume admitted: err=%v", err)
				}
				return
			default:
				switch mode {
				case "pending":
					writer.Status.Phase = corev1.PodPending
				case "terminal":
					writer.Status.Phase = corev1.PodSucceeded
				case "unrelated volume":
					writer.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "other"
				}
				f.must(f.client.Create(t.Context(), writer))
			}
			if mode != "terminal" && mode != "unrelated volume" {
				for range 2 {
					wait := f.step(tokens, 0)
					d := f.group().Status.Dynamic
					if wait != pvcRecoveryRecheckSeconds*time.Second || d.ReadyReplicas != 0 || routableDynamicMember(d.Hosts[0]) || !strings.Contains(d.Message, "Progress Support") {
						t.Fatalf("legacy writer did not pause host: %+v", d)
					}
				}
				writer.Status.Phase = corev1.PodSucceeded
				f.must(f.client.Status().Update(t.Context(), writer))
				f.ml.members = nil
				f.step(tokens, 0)
				f.ml.members = registered
			}
			f.step(tokens, 0)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("safe registration not restored: %+v", d)
			}
		})
	}
}

func TestPVCLegacyWriterBeforePod(t *testing.T) {
	f := newPVCRestartTest(t)
	setDynamicHostRecords(t, f.drainHarness)
	f.deletePod("dynamic-0")
	writer := legacyCleanupPodForTest("datadir-dynamic-0")
	f.must(f.client.Create(t.Context(), writer))
	for _, stage := range []string{"writer", "gap", "remounted"} {
		switch stage {
		case "gap":
			writer.Status.Phase = corev1.PodSucceeded
			f.must(f.client.Status().Update(t.Context(), writer))
		case "remounted":
			recreateDynamicPodForTest(t, f.drainHarness, "new-uid", true, false)
			f.attach()
		}
		var version string
		for range 3 {
			wait := f.step(0, 0)
			g := f.group()
			d := g.Status.Dynamic
			if wait <= 0 || (version != "" && version != g.ResourceVersion) || len(d.Hosts) != 1 || d.ReadyReplicas != 0 {
				t.Fatalf("%s: unstable hold or incorrect count, wait=%v status=%+v", stage, wait, d)
			}
			version = g.ResourceVersion
			h := d.Hosts[0]
			if h.PodName != "dynamic-0" || h.Hostname != drainPodFQDN(h.PodName) || h.State != dynamicHostStateRejoinPending ||
				h.HostID != "" || h.MemberPodUID != "" || (stage != "remounted" && h.PodUID != "") || routableDynamicMember(h) {
				t.Fatalf("%s: lost hold or assumed ownership: %+v", stage, h)
			}
			if stage != "gap" && (wait != pvcRecoveryRecheckSeconds*time.Second || !strings.Contains(d.Message, "Progress Support")) {
				t.Fatalf("%s: missing intervention notice or timer: %+v", stage, d)
			}
		}
	}
	f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
	f.step(0, 0)
	if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || d.Hosts[0].MemberPodUID != "new-uid" || !routableDynamicMember(d.Hosts[0]) {
		t.Fatalf("external recovery not recognized: %+v", d)
	}
}

func TestPVCLegacyWriterScope(t *testing.T) {
	f := newPVCRestartTest(t)
	setDynamicHostRecords(t, f.drainHarness)
	f.deletePod("dynamic-0")
	otherNS := legacyCleanupPodForTest("datadir-dynamic-0")
	otherNS.Namespace = "another"
	otherGroup := legacyCleanupPodForTest("datadir-dynamic-0")
	otherGroup.Labels["app.kubernetes.io/instance"] = "another"
	unowned := legacyCleanupPodForTest("datadir-dynamic-0")
	unowned.OwnerReferences = nil
	for i, w := range []*corev1.Pod{otherNS, otherGroup, unowned, legacyCleanupPodForTest("logs-dynamic-0"),
		legacyCleanupPodForTest("datadir-dynamic-other-0"), legacyCleanupPodForTest("datadir-dynamic-00"),
		legacyCleanupPodForTest("datadir-dynamic--1"), legacyCleanupPodForTest("datadir-dynamic-2147483648")} {
		w.Name = fmt.Sprintf("writer-%d", i)
		w.UID = types.UID(w.Name)
		f.must(f.client.Create(t.Context(), w))
	}
	f.step(0, 0)
	if d := f.group().Status.Dynamic; len(d.Hosts) != 0 || d.ReadyReplicas != 0 {
		t.Fatalf("unrelated writer created an identity: %+v", d)
	}
	recreateDynamicPodForTest(t, f.drainHarness, "fresh", true, false)
	f.attach()
	f.step(1, 1)
}

func TestPVCLegacyWriterRetainedOrdinal(t *testing.T) {
	// Two old data volumes have writers while no database Pod is visible.
	// After both exit only ordinal 1 is fresh, including after scaling back up.
	f := newPVCRestartTest(t)
	setDynamicHostRecords(t, f.drainHarness)
	f.deletePod("dynamic-0")
	low := legacyCleanupPodForTest("datadir-dynamic-0")
	high := legacyCleanupPodForTest("datadir-dynamic-2")
	high.Name, high.UID = "second-writer", "second-uid"
	f.must(f.client.Create(t.Context(), high))
	f.must(f.client.Create(t.Context(), low))
	f.step(0, 0)
	if d := f.group().Status.Dynamic; len(d.Hosts) != 2 || d.ReadyReplicas != 0 {
		t.Fatalf("missing evidence for retained ordinal: %+v", d)
	}
	for _, w := range []*corev1.Pod{low, high} {
		w.Status.Phase = corev1.PodSucceeded
		f.must(f.client.Status().Update(t.Context(), w))
	}
	recreateDynamicPodForTest(t, f.drainHarness, "remounted", true, false)
	f.attach()
	peer := f.addPeer()
	f.provision("dynamic-1", "-1")
	f.ml.members = nil
	f.ml.joinFn = func(host, _ string) error {
		if host != drainPodFQDN(peer.Name) {
			t.Fatalf("init for retained data: %s", host)
		}
		f.joins++
		f.ml.members = []mlmanage.GroupHost{peer}
		return nil
	}
	for range 3 {
		_, err := f.reconcile()
		f.must(err)
	}
	f.step(1, 1)
	if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[1]) || routableDynamicMember(d.Hosts[0]) {
		t.Fatalf("independent member not available: %+v", d)
	}
	f.ml.members = append(f.ml.members, mlmanage.GroupHost{Name: "dynamic-0", HostID: "1000", Online: true})
	f.step(1, 1)
	f.setDesired(3)
	sts := &appsv1.StatefulSet{}
	f.get("dynamic", sts)
	*sts.Spec.Replicas = 3
	f.must(f.client.Update(t.Context(), sts))
	f.must(f.client.Create(t.Context(), readyDynamicPod("dynamic-2")))
	f.provision("dynamic-2", "-2")
	f.step(1, 1)
	if d := f.group().Status.Dynamic; d.ReadyReplicas != 2 || d.Hosts[2].State != dynamicHostStateRejoinPending {
		t.Fatalf("scaled-in data was treated as fresh: %+v", d)
	}
}

func TestPVCRegistrationConflictBeforeEmpty(t *testing.T) {
	for _, mode := range []string{"FQDN", "short without pod", "pending", "dispatched", "only foreign"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			setDynamicHostRecords(t, f.drainHarness)
			target := mlmanage.GroupHost{Name: strings.ToUpper(drainPodFQDN("dynamic-0")) + ".", HostID: "1000", Online: true}
			if mode == "short without pod" {
				f.deletePod("dynamic-0")
				target.Name = "dynamic-0"
			}
			if mode == "pending" || mode == "dispatched" {
				h := marklogicv1.DynamicHostStatus{PodName: "dynamic-0", State: dynamicHostStatePending, Attempts: 2}
				if mode == "dispatched" {
					h.State = dynamicHostStateJoining
				}
				setDynamicHostRecords(t, f.drainHarness, h)
			}
			f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0.other.example", HostID: "888", Online: true}}
			if mode != "only foreign" {
				f.ml.members = append(f.ml.members, target)
			}
			f.step(0, 0)
			d := f.group().Status.Dynamic
			h := d.Hosts[0]
			if d.ReadyReplicas != 0 || h.HostID != "" || h.MemberPodUID != "" || routableDynamicMember(h) {
				t.Fatalf("conflicting identity credited: %+v", d)
			}
			f.ml.members = nil
			if mode == "only foreign" {
				f.step(1, 1)
				return
			}
			if mode == "short without pod" {
				f.step(0, 0)
				recreateDynamicPodForTest(t, f.drainHarness, "new-uid", true, false)
				f.attach()
			}
			for range 2 {
				f.step(0, 0)
				h = f.group().Status.Dynamic.Hosts[0]
				if ((mode == "pending" || mode == "dispatched") && h.Attempts != 2) ||
					(mode == "dispatched" && h.State != dynamicHostStateInitUncertain) || routableDynamicMember(h) {
					t.Fatalf("lost outstanding operation or budget: %+v", h)
				}
			}
			f.ml.members = []mlmanage.GroupHost{target}
			f.step(0, 0)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || d.Hosts[0].HostID != "1000" || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("unique registration did not restore routing: %+v", d)
			}
		})
	}
}

func TestPVCRegistrationBeforeWriterListFailure(t *testing.T) {
	for _, mode := range []string{"conflict", "conflict without Pod", "unique", "name only without Pod",
		"failed then observed", "failed then foreign", "foreign", "metadata", "new dispatch", "new group"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			setDynamicHostRecords(t, f.drainHarness)
			if strings.HasPrefix(mode, "failed") {
				setDynamicHostRecords(t, f.drainHarness, marklogicv1.DynamicHostStatus{PodName: "dynamic-0", State: dynamicHostStateFailed, Attempts: 1})
			}
			missing := strings.HasSuffix(mode, "without Pod")
			if missing {
				f.deletePod("dynamic-0")
			}
			target := mlmanage.GroupHost{Name: drainPodFQDN("dynamic-0"), HostID: "1000", Online: true}
			foreign := mlmanage.GroupHost{Name: "dynamic-0.other.example", HostID: "888", Online: true}
			f.ml.members = []mlmanage.GroupHost{target, foreign}
			switch mode {
			case "unique":
				f.ml.members = []mlmanage.GroupHost{target}
			case "name only without Pod":
				f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0"}}
			case "failed then observed":
				f.ml.members = []mlmanage.GroupHost{{Name: target.Name}}
			case "foreign", "failed then foreign":
				f.ml.members = []mlmanage.GroupHost{foreign}
			}
			unavailable := apierrors.NewServiceUnavailable("writer list unavailable")
			reader := f.read
			f.read = interceptor.NewClient(f.client, interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				g := f.group()
				switch mode {
				case "metadata":
					g.Labels = map[string]string{"event": "keep"}
					f.must(f.client.Update(t.Context(), g))
				case "new dispatch":
					setDynamicHostRecords(t, f.drainHarness, marklogicv1.DynamicHostStatus{PodName: "dynamic-0", State: dynamicHostStateJoining, MemberPodUID: "newer"})
				case "new group":
					g.UID = "replacement"
					f.must(f.client.Update(t.Context(), g))
				}
				return unavailable
			}})
			if _, err := f.reconcile(); !errors.Is(err, unavailable) || f.reads != 1 || f.tokens != 0 || f.joins != 0 {
				t.Fatalf("lost list error or dispatched init: err=%v reads=%d token/init=%d/%d", err, f.reads, f.tokens, f.joins)
			}
			f.read = reader
			g := f.group()
			h, ok := findDynamicHostStatusByPod(g.Status.Dynamic.Hosts, "dynamic-0")
			f.ml.members = nil
			switch mode {
			case "new dispatch":
				if h.State != dynamicHostStateJoining || h.MemberPodUID != "newer" {
					t.Fatalf("concurrent dispatch overwritten: %+v", h)
				}
				return
			case "failed then foreign":
				if h.State != dynamicHostStateFailed || h.Attempts != 1 {
					t.Fatalf("failure alone created a hold: %+v", h)
				}
				f.step(1, 1)
				return
			case "new group", "foreign":
				if ok {
					t.Fatalf("unexpected PVC evidence: %+v", h)
				}
				if mode == "foreign" {
					f.step(1, 1)
				}
				return
			}
			if !ok || h.State != dynamicHostStateRejoinPending || h.HostID != "" || h.MemberPodUID != "" || (mode == "failed then observed" && h.Attempts != 1) ||
				g.Status.Dynamic.ReadyReplicas != 0 || routableDynamicMember(h) || (mode == "metadata" && g.Labels["event"] != "keep") {
				t.Fatalf("expected only a hold on the observed volume: %+v", g.Status.Dynamic)
			}
			if missing {
				recreateDynamicPodForTest(t, f.drainHarness, "remounted", true, false)
				f.attach()
			}
			f.step(0, 0)
			f.ml.members = []mlmanage.GroupHost{target}
			f.step(0, 0)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("unique registration did not restore routing: %+v", d)
			}
		})
	}
}

func TestPVCObservationWriteFailure(t *testing.T) {
	for _, mode := range []string{"metadata", "before save", "unique before save", "after save", "changed host", "new group", "outage"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			setDynamicHostRecords(t, f.drainHarness, marklogicv1.DynamicHostStatus{PodName: "dynamic-0", State: dynamicHostStatePending, Attempts: 2})
			f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0"}, {Name: "dynamic-0.other.example"}}
			if mode == "unique before save" {
				f.ml.members = f.ml.members[:1]
			}
			writes := 0
			f.client = interceptor.NewClient(f.client, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				writes++
				if mode == "outage" {
					return apierrors.NewServiceUnavailable("unavailable")
				}
				if writes == 1 {
					g := f.group()
					switch mode {
					case "metadata":
						g.Labels = map[string]string{"event": "preserve"}
						f.must(c.Update(ctx, g))
					case "after save":
						f.must(c.SubResource(sub).Patch(ctx, obj, patch, opts...))
						fallthrough
					case "before save", "unique before save":
						return apierrors.NewServiceUnavailable("lost response")
					case "changed host":
						g.Status.Dynamic.Hosts[0].State = dynamicHostStateJoining
						f.must(c.Status().Update(ctx, g))
					case "new group":
						g.UID = "new"
						f.must(c.Update(ctx, g))
					}
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}})
			if _, err := f.reconcile(); err == nil || f.tokens != 0 || f.joins != 0 || writes > 2 {
				t.Fatalf("lost original error, unbounded retry or unsafe init: err=%v writes=%d", err, writes)
			}
			g := f.group()
			h := g.Status.Dynamic.Hosts[0]
			switch mode {
			case "changed host", "new group", "outage":
				if h.State == dynamicHostStateRejoinPending || (mode != "outage" && writes != 1) {
					t.Fatalf("replayed stale status: writes=%d host=%+v", writes, h)
				}
			default:
				if h.State != dynamicHostStateRejoinPending || h.Attempts != 2 || (mode == "metadata" && g.Labels["event"] != "preserve") || (mode == "after save" && writes != 1) {
					t.Fatalf("incorrect evidence after write failure: writes=%d host=%+v", writes, h)
				}
				f.ml.members = nil
				f.step(0, 0)
			}
		})
	}
}

func TestPVCRecoveryMixedWork(t *testing.T) {
	for _, mode := range []string{"unknown init", "old writer", "both", "ambiguous"} {
		t.Run(mode, func(t *testing.T) {
			// 0 has lost registration, 1 remains online, 2 and 3 are new.
			f, old := newPVCScaleUp(t, 1)
			accepted := []mlmanage.GroupHost{{Name: "dynamic-2", HostID: "1002", Online: true}, {Name: "dynamic-3", HostID: "1003", Online: true}}
			unknown := mode == "unknown init" || mode == "both"
			f.ml.joinFn = func(host, _ string) error {
				if f.joins >= len(accepted) || host != drainPodFQDN(accepted[f.joins].Name) {
					t.Fatalf("replayed init or changed target: %q", host)
				}
				f.joins++
				if unknown && f.joins == 1 {
					return io.EOF
				}
				f.ml.members = append(f.ml.members, accepted[f.joins-1])
				return nil
			}
			calls := 0
			if unknown {
				calls++
				f.step(1, 1)
			}
			writer := legacyCleanupPodForTest("datadir-dynamic-0")
			if mode == "old writer" || mode == "both" {
				if unknown {
					writer.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "datadir-dynamic-2"
				}
				f.must(f.client.Create(t.Context(), writer))
			}
			if mode == "ambiguous" {
				f.ml.members = append(f.ml.members, mlmanage.GroupHost{Name: "dynamic-0.other.namespace", HostID: "foreign"})
			}
			for range 3 {
				wait := f.step(calls, calls)
				d := f.group().Status.Dynamic
				if wait <= 0 || d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[1]) || routableDynamicMember(d.Hosts[0]) ||
					routableDynamicMember(d.Hosts[2]) || routableDynamicMember(d.Hosts[3]) {
					t.Fatalf("lost protection or exposed a blocked member: %+v", d)
				}
			}
			if mode == "old writer" || mode == "both" {
				writer.Status.Phase = corev1.PodSucceeded
				f.must(f.client.Status().Update(t.Context(), writer))
			}
			if unknown {
				// A writer disappearing cannot settle the outstanding init.
				for range 2 {
					f.step(1, 1)
				}
				f.ml.members = append(f.ml.members, accepted[0])
			}
			if mode == "ambiguous" {
				f.ml.members = old[1:]
			}
			for range 4 {
				_, err := f.reconcile()
				f.must(err)
			}
			f.step(2, 2)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 3 || d.Phase != dynamicPhaseDegraded || !strings.Contains(d.Message, "Progress Support") {
				t.Fatalf("independent joins did not make progress: %+v", d)
			}
			f.ml.members = append(f.ml.members, old[0])
			f.step(2, 2)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 4 || d.Phase != dynamicPhaseIdle {
				t.Fatalf("did not resume after external recovery: %+v", d)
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
				f.step(0, 0)
				f.ml.members = nil
			} else {
				p := &corev1.Pod{}
				f.get(h.PodName, p)
				p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
				f.must(f.client.Update(t.Context(), p))
				p.Status.Conditions = nil
				f.must(f.client.Status().Update(t.Context(), p))
				f.step(0, 0)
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
				f.step(1, 1)
				return
			}
			for range 3 {
				f.step(0, 0)
				d := f.group().Status.Dynamic
				if d.ReadyReplicas != 0 || routableDynamicMember(d.Hosts[0]) {
					t.Fatal("unconfirmed member exposed")
				}
			}
			f.ml.members = []mlmanage.GroupHost{{Name: h.PodName, HostID: "123", Online: true}}
			f.step(0, 0)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("confirmed identity failed to recover: %+v", d)
			}
			f.ml.members = nil
			f.step(0, 0)
		})
	}
}

func TestPVCFailedMemberObservation(t *testing.T) {
	for _, mode := range []string{"timeout", "token denied", "lost write response", "remount", "without Pod", "with ID", "foreign", "independent sibling"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			setDynamicHostRecords(t, f.drainHarness)
			requests := 0
			if mode == "timeout" {
				p := &corev1.Pod{}
				f.get("dynamic-0", p)
				p.CreationTimestamp = metav1.NewTime(time.Now().Add(-DynamicPodStartupTimeout - time.Hour))
				f.must(f.client.Update(t.Context(), p))
				p.Status.Conditions = nil
				f.must(f.client.Status().Update(t.Context(), p))
				f.step(0, 0)
				makeDynamicPodReadyForTest(t, f.drainHarness)
			} else {
				request := f.ml.requestTokenFn
				f.ml.requestTokenFn = func(_, _, _, _ string) (string, error) {
					f.tokens++
					return "", errors.New("token request returned status 403")
				}
				requests++
				f.step(requests, 0)
				f.ml.requestTokenFn = request
			}
			before := f.group().Status.Dynamic.Hosts[0]
			if before.State != dynamicHostStateFailed || before.HostID != "" || before.MemberPodUID != "" {
				t.Fatalf("expected a failed, unregistered host: %+v", before)
			}
			member := mlmanage.GroupHost{Name: drainPodFQDN(before.PodName), Online: true}
			switch mode {
			case "without Pod":
				f.deletePod(before.PodName)
			case "with ID":
				member.HostID = "1000"
			case "foreign":
				member.Name = "dynamic-0.other.example"
			}
			f.ml.members = []mlmanage.GroupHost{member}
			if mode == "lost write response" {
				raw := f.client
				f.client = interceptor.NewClient(raw, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
					f.must(c.SubResource(sub).Patch(ctx, obj, p, opts...))
					return apierrors.NewTimeoutError("lost response", 0)
				}})
				_, err := f.reconcile()
				f.client = raw
				if !apierrors.IsTimeout(err) {
					t.Fatalf("expected lost status acknowledgement, got %v", err)
				}
			} else {
				f.step(requests, 0)
			}
			d := f.group().Status.Dynamic
			h := d.Hosts[0]
			if d.ReadyReplicas != 0 || routableDynamicMember(h) || h.HostID != member.HostID {
				t.Fatalf("unconfirmed host credited: %+v", d)
			}
			f.ml.members = nil
			if mode == "foreign" {
				f.step(requests+1, 1)
				return
			}
			if mode != "without Pod" && (h.State != before.State || h.Message != before.Message || h.Attempts != before.Attempts ||
				h.PodUID == "" || h.MemberPodUID != h.PodUID) {
				t.Fatalf("lost failure or membership evidence: %+v", h)
			}
			if mode == "remount" || mode == "without Pod" {
				recreateDynamicPodForTest(t, f.drainHarness, "remounted", true, mode == "remount")
				f.attach()
			}
			joined := 0
			if mode == "independent sibling" {
				peer := f.addPeer()
				f.provision(peer.Name, "-1")
				f.ml.members = nil
				f.ml.joinFn = func(host, _ string) error {
					if host != drainPodFQDN(peer.Name) {
						t.Fatalf("init on retained volume: %s", host)
					}
					f.joins++
					f.ml.members = []mlmanage.GroupHost{peer}
					return nil
				}
				requests++
				joined++
			}
			for range 2 {
				f.step(requests, joined)
				d = f.group().Status.Dynamic
				if d.ReadyReplicas != int32(joined) || d.Hosts[0].State != dynamicHostStateRejoinPending || routableDynamicMember(d.Hosts[0]) {
					t.Fatalf("expected recovery hold on the original volume: %+v", d)
				}
			}
			member.HostID = "1000"
			f.ml.members = append(f.ml.members, member)
			f.step(requests, joined)
			if d = f.group().Status.Dynamic; d.ReadyReplicas != int32(joined+1) || d.Phase != dynamicPhaseIdle || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("verified registration did not converge: %+v", d)
			}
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
			f.step(0, 0)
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
				f.step(0, 0)
				if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
					t.Fatalf("registered PVC member failed to return: %+v", d)
				}
			}
			f.ml.members = nil
			for range 3 {
				wait := f.step(0, 0)
				if d := f.group().Status.Dynamic; wait <= 0 || d.ReadyReplicas != 0 || routableDynamicMember(d.Hosts[0]) {
					t.Fatalf("missing identity must block rejoin: %+v", d)
				}
			}
			f.ml.members = []mlmanage.GroupHost{{Name: tc.memberName, HostID: "123", Online: true}}
			f.step(0, 0)
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) {
				t.Fatalf("confirmed identity failed to recover: %+v", d)
			}
			f.ml.members = nil
			f.step(0, 0)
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
				f.step(1, 1)
				f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
				f.step(1, 1)
				f.ml.members = nil
			}
			for range 3 {
				f.step(1, 1)
			}
			f.ml.members = []mlmanage.GroupHost{{Name: "dynamic-0", HostID: "1000", Online: true}}
			f.step(1, 1)
			if f.group().Status.Dynamic.ReadyReplicas != 1 {
				t.Fatal("registered host failed to return")
			}
		})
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
				wait := f.step(1, 1)
				h, ok := findDynamicHostStatusByPod(f.group().Status.Dynamic.Hosts, member.Name)
				if !ok || routableDynamicMember(h) {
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
						if f.step(1, 1) <= 0 || f.group().Status.Dynamic.ReadyReplicas != 0 {
							t.Fatal("stopped checking an unresolved first init")
						}
					}
					f.ml.members = []mlmanage.GroupHost{member}
				}
				f.step(1, 1)
				d := f.group().Status.Dynamic
				joined, ok := findDynamicHostStatusByPod(d.Hosts, member.Name)
				if !ok || joined.HostID != member.HostID || !routableDynamicMember(joined) || d.ReadyReplicas != 1 {
					t.Fatalf("confirmed member not routed: %+v", d)
				}
				if blocked {
					f.ml.members = append(f.ml.members, mlmanage.GroupHost{Name: "dynamic-0", HostID: "1000", Online: true})
					f.step(1, 1)
				}
				if d := f.group().Status.Dynamic; d.Phase != dynamicPhaseIdle || d.ReadyReplicas != d.DesiredReplicas {
					t.Fatalf("did not converge after confirmation: %+v", d)
				}
			})
		}
	}
}

func TestPVCRecoveryRejectedInitBeforeRefresh(t *testing.T) {
	for _, mode := range []string{"success", "unready", "read error", "new UID", "response lost"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			setDynamicHostRecords(t, f.drainHarness)
			f.onToken = func() {
				if f.tokens != 2 {
					return
				}
				h := f.group().Status.Dynamic.Hosts[0]
				if pendingPVCInit(h) || routableDynamicMember(h) {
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
				f.step(2, 2)
			case "response lost":
				for range 4 {
					if f.step(2, 2) <= 0 || !pendingPVCInit(f.group().Status.Dynamic.Hosts[0]) {
						t.Fatal("lost the second, possibly accepted init")
					}
				}
				f.ml.members = []mlmanage.GroupHost{member}
				f.step(2, 2)
			default:
				_, err := f.reconcile()
				if err == nil || f.tokens != 2 || f.joins != 1 || pendingPVCInit(f.group().Status.Dynamic.Hosts[0]) {
					t.Fatalf("unexpected second dispatch: err=%v tokens=%d init=%d", err, f.tokens, f.joins)
				}
				f.onRead = nil
				if mode == "unready" {
					makeDynamicPodReadyForTest(t, f.drainHarness)
				}
				f.step(3, 2)
			}
			d := f.group().Status.Dynamic
			if d.ReadyReplicas != 1 || !routableDynamicMember(d.Hosts[0]) || d.Hosts[0].HostID != member.HostID {
				t.Fatalf("confirmed member did not converge: %+v", d)
			}
		})
	}
}

func TestPVCRecoveryRejectedInitWriteFailure(t *testing.T) {
	for _, mode := range []string{"metadata", "unavailable", "saved", "new attempt", "new owner", "new Group", "outage"} {
		t.Run(mode, func(t *testing.T) {
			f := newPVCRestartTest(t)
			setDynamicHostRecords(t, f.drainHarness)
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
			if err == nil || f.tokens != 1 || f.joins != 1 {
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
				f.step(2, 2)
				if f.group().Status.Dynamic.ReadyReplicas != 1 {
					t.Fatal("did not recover after a definite result")
				}
			}
		})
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
				if mode == "joining" {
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
			calls := 0
			if mode == "rejoining" || mode == "rejoined" {
				setDynamicHostRecords(t, f.drainHarness, f.group().Status.Dynamic.Hosts[0], marklogicv1.DynamicHostStatus{
					PodName: high.Name, PodUID: high.Name + "-uid", MemberPodUID: high.Name + "-uid", State: mode, HostID: high.HostID,
				})
			} else if mode != "fresh" {
				_, err := f.reconcile()
				calls++
				if (mode == "joining") != apierrors.IsConflict(err) || f.joins != calls || f.tokens != calls {
					t.Fatalf("did not reach the requested checkpoint: err=%v calls=%d", err, f.joins)
				}
			}
			if mode != "registered" {
				f.ml.members = []mlmanage.GroupHost{low}
			}
			if mode == "rejoin-pending" {
				f.step(calls, calls)
			}
			before, _ := findDynamicHostStatusByPod(f.group().Status.Dynamic.Hosts, high.Name)
			if mode != "fresh" && mode != "registered" && before.State != mode {
				t.Fatalf("unexpected starting state: %+v", before)
			}
			f.deletePod(high.Name)
			f.setDesired(1)
			f.step(calls, calls)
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
			if !ok || routableDynamicMember(h) != wantRoute || f.replicas() != 2 || len(f.ml.removed) != 0 {
				t.Fatalf("unexpected membership after reversal: %+v", d)
			}
			if mode == "fresh" {
				f.step(1, 1)
			} else {
				if !wantRoute && (d.ReadyReplicas != 1 || h.HostID != before.HostID || pendingPVCInit(h) != pendingPVCInit(before)) {
					t.Fatalf("lost membership evidence: %+v", h)
				}
				f.ml.members = []mlmanage.GroupHost{low, registered}
				f.step(calls, calls)
			}
			if d := f.group().Status.Dynamic; d.ReadyReplicas != 2 || d.Phase != dynamicPhaseIdle || (d.Drain != nil && d.Drain.Phase != marklogicv1.DynamicDrainPhaseCancelled) {
				t.Fatalf("did not recover after cancellation: %+v", d)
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
	f.step(0, 0)
	f.ml.members = old[missing:]
	f.step(0, 0)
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
				f.step(i+1, inits)
			}
			switch mode {
			case "shared volume", "unreadable volume", "new Pod UID":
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
					return nil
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
				if f.step(requests, inits) <= 0 {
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

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const drainTestNamespace = "ml"

// drainML is a MarkLogic stub with mutable work counters and membership.
type drainML struct {
	*stubDynamicManagementClient
	members                 []mlmanage.GroupHost
	requests                uint64
	queued                  uint64
	executing               uint64
	online                  bool
	workErr                 error
	removed                 []string
	removeErr               error
	removalAppliedWithError bool
	afterObserve            func()
	hostWork                map[string]mlmanage.HostWorkload
	listErr                 error
}

func newDrainML(hosts ...string) *drainML {
	ml := &drainML{stubDynamicManagementClient: &stubDynamicManagementClient{}, online: true}
	for i, host := range hosts {
		ml.members = append(ml.members, mlmanage.GroupHost{Name: host, HostID: fmt.Sprint(1000 + i), Online: true})
	}
	return ml
}

func (m *drainML) ListGroupHosts(ctx context.Context, groupName string) ([]mlmanage.GroupHost, error) {
	return append([]mlmanage.GroupHost(nil), m.members...), m.listErr
}

func (m *drainML) RemoveDynamicHost(ctx context.Context, clusterName, hostID string) error {
	m.removed = append(m.removed, hostID)
	if m.removeErr != nil && !m.removalAppliedWithError {
		return m.removeErr
	}
	kept := m.members[:0]
	for _, member := range m.members {
		if member.HostID != hostID {
			kept = append(kept, member)
		}
	}
	m.members = kept
	return m.removeErr
}

func (m *drainML) GetHostOnline(ctx context.Context, hostID string) (bool, error) {
	return m.online, m.workErr
}

func (m *drainML) ObserveHostWorkload(ctx context.Context, group, hostname string) (mlmanage.HostWorkload, error) {
	for _, host := range m.members {
		if host.Name == hostname {
			work := mlmanage.HostWorkload{HostID: host.HostID, Hostname: hostname, ActiveRequests: m.requests, QueuedTasks: m.queued, ExecutingTasks: m.executing}
			if override, ok := m.hostWork[hostname]; ok {
				work.ActiveRequests, work.QueuedTasks, work.ExecutingTasks = override.ActiveRequests, override.QueuedTasks, override.ExecutingTasks
			}
			if m.afterObserve != nil {
				m.afterObserve()
			}
			return work, m.workErr
		}
	}
	return mlmanage.HostWorkload{}, errors.New("host not found")
}

func (m *drainML) HostPresent(ctx context.Context, group, hostname, id string) (bool, error) {
	for _, host := range m.members {
		if host.Name == hostname {
			if host.HostID != id {
				return false, errors.New("host identity changed")
			}
			return true, nil
		}
	}
	return false, nil
}

func (m *drainML) RemoveHost(ctx context.Context, id string) error {
	return m.RemoveDynamicHost(ctx, "ml", id)
}

type drainHarness struct {
	t          *testing.T
	client     client.WithWatch
	recorder   *record.FakeRecorder
	ml         *drainML
	pvc        bool
	failNext   func(obj client.Object) error
	afterPatch func(client.Object) error
}

func drainTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{marklogicv1.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func drainPodFQDN(name string) string {
	return fmt.Sprintf("%s.dynamic.%s.svc.cluster.local", name, drainTestNamespace)
}

func readyDynamicPod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: drainTestNamespace, UID: types.UID(name + "-uid"),
			Labels: getSelectorLabelsByComponent("dynamic", true), Finalizers: []string{dynamicHostCleanupFinalizer}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

// newDrainHarness creates a dynamic group scaled from `current` to `desired` replicas.
func newDrainHarness(t *testing.T, current, desired int32, pvc bool, objects ...client.Object) *drainHarness {
	t.Helper()
	group := &marklogicv1.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "dynamic", Namespace: drainTestNamespace, Generation: 2, UID: "group-uid"},
		Spec: marklogicv1.MarklogicGroupSpec{Name: "dynamic", IsDynamic: true, Replicas: ptr.To(desired), ClusterDomain: "cluster.local",
			SecretName: "admin", BootstrapHost: "bootstrap",
			Persistence: &marklogicv1.Persistence{Enabled: pvc, Size: "1Gi"}},
		Status: marklogicv1.MarklogicGroupStatus{Dynamic: &marklogicv1.DynamicGroupStatus{Phase: dynamicPhaseIdle}},
	}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "dynamic", Namespace: drainTestNamespace, UID: "sts-uid"},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(current)}}
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(group, marklogicv1.GroupVersion.WithKind("MarklogicGroup"))}
	h := &drainHarness{t: t, recorder: record.NewFakeRecorder(100), pvc: pvc}
	hosts := []string{}
	all := []client.Object{group, sts, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "admin", Namespace: drainTestNamespace},
		Data: map[string][]byte{"username": []byte("test-user"), "password": []byte("test-password")}}}
	for i := int32(0); i < current; i++ {
		name := fmt.Sprintf("dynamic-%d", i)
		pod := readyDynamicPod(name)
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		all = append(all, pod)
		hosts = append(hosts, drainPodFQDN(name))
	}
	h.ml = newDrainML(hosts...)
	all = append(all, objects...)
	h.client = fake.NewClientBuilder().WithScheme(drainTestScheme(t)).
		WithIndex(&corev1.PersistentVolumeClaim{}, PrecreatedPVCGroupUIDIndex, PrecreatedPVCGroupUIDs).
		WithStatusSubresource(&marklogicv1.MarklogicGroup{}, &marklogicv1.MarklogicCluster{}).
		WithObjects(all...).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := c.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if h.afterPatch != nil {
				return h.afterPatch(obj)
			}
			return nil
		}, SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if h.failNext != nil {
				if err := h.failNext(obj); err != nil {
					return err
				}
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		}}).
		Build()
	return h
}

func (h *drainHarness) group() *marklogicv1.MarklogicGroup {
	h.t.Helper()
	group := &marklogicv1.MarklogicGroup{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic", Namespace: drainTestNamespace}, group); err != nil {
		h.t.Fatal(err)
	}
	return group
}

func (h *drainHarness) drain() *marklogicv1.DynamicDrainStatus {
	h.t.Helper()
	return dynamicDrainRecord(h.group())
}

func (h *drainHarness) replicas() int32 {
	h.t.Helper()
	sts := &appsv1.StatefulSet{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic", Namespace: drainTestNamespace}, sts); err != nil {
		h.t.Fatal(err)
	}
	return *sts.Spec.Replicas
}

func (h *drainHarness) setDesired(replicas int32) {
	h.t.Helper()
	group := h.group()
	group.Spec.Replicas = ptr.To(replicas)
	if err := h.client.Update(context.Background(), group); err != nil {
		h.t.Fatal(err)
	}
}

func (h *drainHarness) updateDrain(mutate func(*marklogicv1.DynamicDrainStatus)) {
	h.t.Helper()
	group := h.group()
	mutate(group.Status.Dynamic.Drain)
	if err := h.client.Status().Update(context.Background(), group); err != nil {
		h.t.Fatal(err)
	}
}

// pass runs one reconcile pass of the drain state machine and reports whether it was handled.
func (h *drainHarness) pass() (result.ReconcileResult, bool) {
	h.t.Helper()
	oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
	oc.WorkloadClientFactory = func(mlmanage.ClientOptions) mlmanage.WorkloadClient { return h.ml }
	oc.HostRetirementClientFactory = func(mlmanage.ClientOptions) mlmanage.HostRetirementClient { return h.ml }
	pods, err := oc.listDynamicPods()
	if err != nil {
		h.t.Fatal(err)
	}
	members, _ := h.ml.ListGroupHosts(context.Background(), "dynamic")
	hosts, localReady, ready, _ := oc.buildDynamicHostStatuses(pods, members, nil)
	return oc.reconcileDynamicDrain(h.ml, "ml", "dynamic", desiredDynamicReplicas(oc.MarklogicGroup), pods, members, hosts, localReady, ready)
}

// run executes passes until the phase stops changing or the limit is reached.
func (h *drainHarness) runUntil(phase marklogicv1.DynamicDrainPhase, limit int) {
	h.t.Helper()
	for i := 0; i < limit; i++ {
		h.pass()
		if drain := h.drain(); drain != nil && drain.Phase == phase {
			return
		}
	}
	h.t.Fatalf("phase %s not reached; drain = %+v", phase, h.drain())
}

func (h *drainHarness) deletePod(name string) {
	h.t.Helper()
	pod := &corev1.Pod{}
	key := types.NamespacedName{Name: name, Namespace: drainTestNamespace}
	if err := h.client.Get(context.Background(), key, pod); err != nil {
		h.t.Fatal(err)
	}
	pod.Finalizers = nil
	if err := h.client.Update(context.Background(), pod); err != nil {
		h.t.Fatal(err)
	}
	if err := h.client.Delete(context.Background(), pod); err != nil {
		h.t.Fatal(err)
	}
}

func (h *drainHarness) events() []string {
	var events []string
	for {
		select {
		case event := <-h.recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

func countEvents(events []string, reason string) int {
	count := 0
	for _, event := range events {
		if strings.Contains(event, " "+reason+" ") {
			count++
		}
	}
	return count
}

func TestDynamicDrainNoScaleInIsNotHandled(t *testing.T) {
	h := newDrainHarness(t, 2, 2, false)
	if _, handled := h.pass(); handled {
		t.Fatal("no planned scale-in should be handled")
	}
	if h.drain() != nil {
		t.Fatal("no drain record expected")
	}
}

func TestDynamicDrainEmptyDirSuccess(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)

	h.pass()
	drain := h.drain()
	if drain == nil || drain.Phase != marklogicv1.DynamicDrainPhasePending || drain.Target.PodName != "dynamic-1" ||
		drain.Target.PodUID != "dynamic-1-uid" || drain.Target.HostID != "1001" || drain.Target.StatefulSetUID != "sts-uid" ||
		drain.HeldReplicas != 2 || drain.Attempt != 1 || drain.TimeoutSeconds != 300 {
		t.Fatalf("unexpected initial record: %+v", drain)
	}
	if got := drain.Deadline.Sub(drain.StartedAt.Time); got != 300*time.Second {
		t.Fatalf("default deadline is %s after start, want 300s", got)
	}

	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 6)
	drain = h.drain()
	if drain.Checkpoint == nil || drain.Checkpoint.MembershipAction != membershipActionRemove || drain.Checkpoint.DrainVerifiedAt == nil ||
		drain.Checkpoint.MembershipConfirmedAt == nil || drain.Checkpoint.ReplicasFrom != 2 || drain.Checkpoint.ReplicasTo != 1 {
		t.Fatalf("unexpected checkpoint: %+v", drain.Checkpoint)
	}
	if drain.HAProxy == nil || drain.HAProxy.State != marklogicv1.DynamicDrainObservationNotApplicable {
		t.Fatalf("HAProxy must be not applicable for a standalone group: %+v", drain.HAProxy)
	}
	if len(h.ml.removed) != 1 || h.ml.removed[0] != "1001" {
		t.Fatalf("expected exactly one removal of host 1001, got %v", h.ml.removed)
	}
	if h.replicas() != 2 {
		t.Fatal("replicas must not be reduced before the DeletingPod pass")
	}

	h.pass()
	if h.replicas() != 1 {
		t.Fatalf("replicas = %d, want 1", h.replicas())
	}
	h.pass()
	h.pass()
	if h.replicas() != 1 {
		t.Fatal("replicas must be reduced exactly once")
	}
	pod := &corev1.Pod{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); err != nil {
		t.Fatal(err)
	}
	if len(pod.Finalizers) != 0 {
		t.Fatal("cleanup finalizer must be released after the reduction")
	}

	h.deletePod("dynamic-1")
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 2)
	if _, handled := h.pass(); handled {
		t.Fatal("a completed operation at the desired count must hand control back")
	}

	events := h.events()
	for _, reason := range []string{drainReasonStarted, drainReasonHAProxyDrained, drainReasonWaitingForWork, drainReasonReady,
		drainReasonHostRetired, drainReasonPodDeletionAuthorized, drainReasonCompleted} {
		if countEvents(events, reason) != 1 {
			t.Errorf("expected one %s event, got %d in %v", reason, countEvents(events, reason), events)
		}
	}
	group := h.group()
	for conditionType, status := range map[string]metav1.ConditionStatus{
		DynamicDrainInProgressCondition: metav1.ConditionFalse, DynamicDrainBlockedCondition: metav1.ConditionFalse, DynamicDrainReadyCondition: metav1.ConditionFalse,
	} {
		condition := findConditionByType(group.Status.Conditions, conditionType)
		if condition == nil || condition.Status != status || condition.ObservedGeneration != group.Generation {
			t.Errorf("condition %s = %+v, want %s", conditionType, condition, status)
		}
	}
}

func findConditionByType(conditions []metav1.Condition, conditionType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

func TestDynamicDrainWaitsForWorkWithoutEventFlood(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.requests, h.ml.executing, h.ml.queued = 3, 2, 4
	h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
	for i := 0; i < 5; i++ {
		h.pass()
	}
	drain := h.drain()
	if drain.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || drain.MarkLogic == nil || *drain.MarkLogic.ActiveRequests != 3 ||
		*drain.MarkLogic.ExecutingTasks != 2 || *drain.MarkLogic.QueuedTasks != 4 {
		t.Fatalf("unexpected drain record: %+v / %+v", drain, drain.MarkLogic)
	}
	if h.replicas() != 2 || len(h.ml.removed) != 0 {
		t.Fatal("nonzero work must not authorize retirement or deletion")
	}
	if ready := findConditionByType(h.group().Status.Conditions, DynamicDrainReadyCondition); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "WorkPending" {
		t.Fatalf("DynamicDrainReady = %+v", ready)
	}
	if blocked := findConditionByType(h.group().Status.Conditions, DynamicDrainBlockedCondition); blocked == nil || blocked.Status != metav1.ConditionFalse {
		t.Fatalf("waiting for work must not be blocked: %+v", blocked)
	}
	if count := countEvents(h.events(), drainReasonWaitingForWork); count != 1 {
		t.Fatalf("expected one waiting event, got %d", count)
	}

	// Only queued tasks remain: still not drained.
	h.ml.requests, h.ml.executing = 0, 0
	h.pass()
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseWaitingForWork {
		t.Fatal("queued tasks must keep the operation waiting")
	}
	h.ml.queued = 0
	h.pass()
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseRetiringHost {
		t.Fatalf("phase = %s, want RetiringHost", h.drain().Phase)
	}
}

func TestDynamicDrainTimeoutLatchesAndRetryStartsNewAttempt(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.requests = 1
	h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
	originalDeadline := h.drain().Deadline.DeepCopy()

	// A restart re-runs the pass with the same record and must not extend the deadline.
	h.pass()
	if !h.drain().Deadline.Equal(originalDeadline) {
		t.Fatal("reconciliation must not extend the deadline")
	}

	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.Deadline = &metav1.Time{Time: time.Now().Add(-time.Second)} })
	h.ml.requests = 0 // work finishing after the deadline still does not authorize deletion
	h.pass()
	drain := h.drain()
	if drain.Phase != marklogicv1.DynamicDrainPhaseBlocked || drain.Reason != drainReasonTimedOut || drain.ResumePhase != marklogicv1.DynamicDrainPhaseWaitingForWork {
		t.Fatalf("unexpected record after deadline: %+v", drain)
	}
	for i := 0; i < 3; i++ {
		h.pass()
	}
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseBlocked || h.replicas() != 2 || len(h.ml.removed) != 0 {
		t.Fatal("a timed out operation must stay blocked without destructive actions")
	}
	if blocked := findConditionByType(h.group().Status.Conditions, DynamicDrainBlockedCondition); blocked == nil || blocked.Status != metav1.ConditionTrue || blocked.Reason != drainReasonTimedOut {
		t.Fatalf("DynamicDrainBlocked = %+v", blocked)
	}
	if count := countEvents(h.events(), drainReasonTimedOut); count != 1 {
		t.Fatalf("expected one timeout warning, got %d", count)
	}

	// A token for another operation is ignored.
	group := h.group()
	group.Annotations = map[string]string{DynamicDrainRetryAnnotation: "other/1"}
	if err := h.client.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if h.drain().Attempt != 1 {
		t.Fatal("a token for another operation must be ignored")
	}

	group = h.group()
	token := drain.OperationID + "/1"
	group.Annotations = map[string]string{DynamicDrainRetryAnnotation: token}
	if err := h.client.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	h.pass()
	drain = h.drain()
	if drain.Attempt != 2 || drain.LastHandledRetryToken != token || drain.Phase == marklogicv1.DynamicDrainPhaseBlocked || !drain.Deadline.After(time.Now()) {
		t.Fatalf("unexpected record after retry: %+v", drain)
	}
	h.pass()
	if h.drain().Attempt != 2 {
		t.Fatal("a repeated token must not create another attempt")
	}
	if countEvents(h.events(), drainReasonRetryRequested) != 1 {
		t.Fatal("expected one retry event")
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 6)
}

func TestDynamicDrainTransientFailureRecovers(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.workErr = errors.New("dial tcp: connection refused")
	h.runUntil(marklogicv1.DynamicDrainPhaseBlocked, 4)
	drain := h.drain()
	if drain.Reason != drainReasonMarkLogicUnavailable || drain.ResumePhase != marklogicv1.DynamicDrainPhaseWaitingForWork ||
		drain.MarkLogic.ActiveRequests != nil || drain.NextRetryAt == nil || drain.LastError == nil || drain.LastError.Component != drainComponentMarkLogic {
		t.Fatalf("unexpected blocked record: %+v / %+v", drain, drain.MarkLogic)
	}
	if ready := findConditionByType(h.group().Status.Conditions, DynamicDrainReadyCondition); ready == nil || ready.Status != metav1.ConditionUnknown {
		t.Fatalf("readiness must be unknown without evidence: %+v", ready)
	}
	h.ml.workErr = nil
	h.pass() // still within backoff
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseBlocked {
		t.Fatal("recovery must wait for the backoff")
	}
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.NextRetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
	})
	h.pass()
	if drain := h.drain(); drain.Phase != marklogicv1.DynamicDrainPhaseRetiringHost || drain.LastError != nil {
		t.Fatalf("expected recovery into RetiringHost, got %+v", drain)
	}
	if countEvents(h.events(), drainReasonRecovered) != 1 {
		t.Fatal("expected one recovered event")
	}
}

func TestDynamicDrainFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{errors.New("management api GET /manage/v2/requests returned status 401: denied"), drainReasonAuthenticationFailed},
		{&mlmanage.CredentialError{StatusCode: 403, Operation: "status"}, drainReasonAuthenticationFailed},
		{errors.New("request observation response is missing counts"), drainReasonStatusIncomplete},
		{errors.New("task observation response is for host \"1\", not the target"), drainReasonStatusIncomplete},
		{errors.New("context deadline exceeded"), drainReasonMarkLogicUnavailable},
	} {
		if got := classifyMarkLogicFailure(tc.err); got.reason != tc.reason {
			t.Errorf("%v classified as %s, want %s", tc.err, got.reason, tc.reason)
		}
	}
	h := newDrainHarness(t, 2, 1, false)
	h.ml.online = false
	h.runUntil(marklogicv1.DynamicDrainPhaseBlocked, 4)
	if h.drain().Reason != drainReasonMarkLogicUnavailable {
		t.Fatalf("an offline host must never be treated as drained: %+v", h.drain())
	}
}

func TestDynamicDrainIdentityChangeRequiresRetry(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.requests = 1
	h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
	h.deletePod("dynamic-1")
	replacement := readyDynamicPod("dynamic-1")
	replacement.UID = "dynamic-1-new"
	if err := h.client.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	h.pass()
	drain := h.drain()
	if drain.Phase != marklogicv1.DynamicDrainPhaseBlocked || drain.Reason != drainReasonIdentityChanged {
		t.Fatalf("expected identity change, got %+v", drain)
	}
	h.ml.requests = 0
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.NextRetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
	})
	h.pass()
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseBlocked || len(h.ml.removed) != 0 {
		t.Fatal("an identity change must not recover without an explicit retry")
	}
	group := h.group()
	group.Annotations = map[string]string{DynamicDrainRetryAnnotation: drain.OperationID + "/a"}
	if err := h.client.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if drain := h.drain(); drain.Target.PodUID != "dynamic-1-new" || drain.Attempt != 2 {
		t.Fatalf("retry must rediscover the target: %+v", drain.Target)
	}
}

func TestDynamicDrainCancellationBeforeRetirement(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.requests = 1
	h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
	if ordinal, excluded := DynamicDrainExcludedOrdinal(h.group()); !excluded || ordinal != 1 {
		t.Fatal("an active operation must exclude its target from HAProxy")
	}
	h.setDesired(2)
	h.pass()
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseCancelling {
		t.Fatalf("phase = %s, want Cancelling", h.drain().Phase)
	}
	h.pass()
	if !h.drain().TrafficRestoreAuthorized {
		t.Fatal("a healthy joined host must be authorized to receive traffic again")
	}
	if _, excluded := DynamicDrainExcludedOrdinal(h.group()); excluded {
		t.Fatal("authorized restoration must lift the HAProxy exclusion")
	}
	h.pass()
	if drain := h.drain(); drain.Phase != marklogicv1.DynamicDrainPhaseCancelled || len(h.ml.removed) != 0 || h.replicas() != 2 {
		t.Fatalf("unexpected cancellation outcome: %+v", drain)
	}
	if countEvents(h.events(), drainReasonCancelled) != 1 {
		t.Fatal("expected one cancelled event")
	}
}

func TestDynamicDrainRetiresUnjoinedPendingPod(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.members = h.ml.members[:1] // dynamic-1 never joined MarkLogic
	pod := &corev1.Pod{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
	if err := h.client.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 8)
	h.pass()
	if drain := h.drain(); drain.Reason == drainReasonIdentityChanged || h.replicas() != 1 || len(h.ml.removed) != 0 {
		t.Fatalf("an unjoined Pending pod must be retired without MarkLogic changes: %+v replicas %d", drain, h.replicas())
	}
}

func TestDynamicDrainCancellationOfUnjoinedTargetCompletes(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.members = h.ml.members[:1] // dynamic-1 never joined MarkLogic
	h.pass()
	if drain := h.drain(); drain == nil || drain.Target.PodName != "dynamic-1" || drain.Target.HostID != "" {
		t.Fatalf("expected an operation for the unjoined dynamic-1, got %+v", drain)
	}
	h.setDesired(2)
	h.runUntil(marklogicv1.DynamicDrainPhaseCancelled, 4)
	if _, excluded := DynamicDrainExcludedOrdinal(h.group()); excluded {
		t.Fatal("a cancelled operation must not keep the target excluded")
	}
	if len(h.ml.removed) != 0 || h.replicas() != 2 {
		t.Fatalf("cancellation must not retire or scale in: removed %v replicas %d", h.ml.removed, h.replicas())
	}
	if _, handled := h.pass(); handled {
		t.Fatal("after cancellation the join path must run again")
	}
}

func TestDynamicDrainCancellationOfUnhealthyHostKeepsExclusion(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.requests = 1
	h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
	h.setDesired(2)
	h.ml.online = false
	h.pass()
	h.pass()
	drain := h.drain()
	if drain.Phase != marklogicv1.DynamicDrainPhaseBlocked || drain.Reason != drainReasonCancellationFailed || drain.TrafficRestoreAuthorized {
		t.Fatalf("unexpected record: %+v", drain)
	}
	if _, excluded := DynamicDrainExcludedOrdinal(h.group()); !excluded {
		t.Fatal("an unverified host must stay excluded")
	}
}

func TestDynamicDrainCommittedRetirementIsNotCancelled(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 6)
	h.setDesired(2)
	h.pass()
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseDeletingPod || h.replicas() != 1 {
		t.Fatalf("a committed retirement must finish; phase %s replicas %d", h.drain().Phase, h.replicas())
	}
	sts := &appsv1.StatefulSet{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic", Namespace: drainTestNamespace}, sts); err != nil {
		t.Fatal(err)
	}
	if !holdDynamicStatefulSetReplicas(h.group(), sts) {
		t.Fatal("scale-up must wait until the retired pod is gone")
	}
	h.deletePod("dynamic-1")
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 2)
	if holdDynamicStatefulSetReplicas(h.group(), sts) {
		t.Fatal("scale-up proceeds once the operation completed")
	}
}

func TestDynamicDrainPVCBackedRetainsMembership(t *testing.T) {
	h := newDrainHarness(t, 2, 1, true)
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 6)
	if drain := h.drain(); drain.Checkpoint.MembershipAction != membershipActionRetain || len(h.ml.removed) != 0 {
		t.Fatalf("PVC-backed hosts retain membership: %+v removed %v", drain.Checkpoint, h.ml.removed)
	}
}

func TestDynamicDrainBlocksWhenPVCsWouldBeDeleted(t *testing.T) {
	h := newDrainHarness(t, 2, 1, true)
	sts := &appsv1.StatefulSet{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic", Namespace: drainTestNamespace}, sts); err != nil {
		t.Fatal(err)
	}
	sts.Spec.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{WhenScaled: appsv1.DeletePersistentVolumeClaimRetentionPolicyType}
	if err := h.client.Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseBlocked, 3)
	if drain := h.drain(); drain.Reason != drainReasonPVCNotRetained || h.replicas() != 2 {
		t.Fatalf("unexpected record: %+v", drain)
	}
}

func TestDynamicDrainRetirementFailureReadsMembership(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.removeErr = errors.New("management api returned status 500: XDMP-ERROR")
	h.runUntil(marklogicv1.DynamicDrainPhaseBlocked, 6)
	drain := h.drain()
	if drain.Reason != drainReasonHostRetirementFailed || drain.ResumePhase != marklogicv1.DynamicDrainPhaseRetiringHost || h.replicas() != 2 {
		t.Fatalf("unexpected record: %+v", drain)
	}
	// The removal took effect despite the error; the next attempt confirms it from membership.
	h.ml.removeErr = nil
	h.ml.members = h.ml.members[:1]
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.NextRetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
		d.Checkpoint.DrainVerifiedAt = &metav1.Time{Time: time.Now()}
	})
	h.pass()
	if drain := h.drain(); drain.Phase != marklogicv1.DynamicDrainPhaseDeletingPod || len(h.ml.removed) != 1 {
		t.Fatalf("expected confirmation without a second removal, got %+v removed %v", drain, h.ml.removed)
	}
}

func TestDynamicDrainStaleEvidenceIsRefreshed(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhaseRetiringHost, 4)
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.Checkpoint.DrainVerifiedAt = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	})
	h.ml.requests = 1
	h.pass()
	if drain := h.drain(); drain.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || len(h.ml.removed) != 0 {
		t.Fatalf("stale evidence must be refreshed before retirement: %+v", drain)
	}
}

func TestDynamicDrainUnplannedTerminationRecoversAfterTimeout(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.requests = 1
	h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.Phase, d.ResumePhase, d.Reason = marklogicv1.DynamicDrainPhaseBlocked, marklogicv1.DynamicDrainPhaseWaitingForWork, drainReasonTimedOut
		d.Deadline = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	})
	if err := h.client.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-1", Namespace: drainTestNamespace}}); err != nil {
		t.Fatal(err)
	}
	h.pass()
	drain := h.drain()
	if drain.Phase != marklogicv1.DynamicDrainPhaseRetiringHost || !drain.UnplannedTermination ||
		drain.Reason != drainReasonUnplannedTermination || len(h.ml.removed) != 0 {
		t.Fatalf("unexpected record: %+v", drain)
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 8)
	if h.replicas() != 1 || len(h.ml.removed) != 1 || h.ml.removed[0] != "1001" {
		t.Fatal("external deletion must complete the single storage-aware reduction")
	}
	if drain := h.drain(); !drain.UnplannedTermination || drain.Reason != drainReasonUnplannedTermination ||
		drain.Checkpoint.DrainVerifiedAt != nil || drainReadyCondition(drain).Status == metav1.ConditionTrue {
		t.Fatalf("cleanup must not assert graceful drain success: %+v", drain)
	}
	if countEvents(h.events(), drainReasonUnplannedTermination) != 1 {
		t.Fatal("expected one unplanned termination warning")
	}
}

func TestDynamicDrainStatusWriteFailureStopsSideEffects(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhaseRetiringHost, 4)
	h.events()
	h.failNext = func(client.Object) error { return errors.New("etcd unavailable") }
	step, _ := h.pass()
	if _, err := step.Output(); err == nil {
		t.Fatal("a failed status write must be returned")
	}
	if h.replicas() != 2 {
		t.Fatal("no replica reduction may follow a failed checkpoint write")
	}
	for _, event := range h.events() {
		if strings.HasPrefix(event, "Normal") {
			t.Fatalf("no success event may follow a failed checkpoint write: %s", event)
		}
	}
	h.failNext = func(client.Object) error {
		return apierrors.NewConflict(marklogicv1.GroupVersion.WithResource("marklogicgroups").GroupResource(), "dynamic", errors.New("conflict"))
	}
	step, _ = h.pass()
	if _, err := step.Output(); err != nil {
		t.Fatalf("a conflict is retried without an error: %v", err)
	}
}

func TestDynamicDrainMembershipUpdatePreservesRecord(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.pass()
	group := h.group()
	oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: group, Recorder: h.recorder, ReqLogger: log.Log}
	if err := oc.setDynamicStatusDetailed(dynamicPhaseIdle, "", "membership updated", true, true, true, 1, 2, 2, nil); err != nil {
		t.Fatal(err)
	}
	if h.drain() == nil {
		t.Fatal("membership updates must preserve the drain record")
	}
}

func TestHoldDynamicStatefulSetReplicas(t *testing.T) {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{UID: "sts-uid"}, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3))}}
	group := func(desired int32, drain *marklogicv1.DynamicDrainStatus) *marklogicv1.MarklogicGroup {
		return &marklogicv1.MarklogicGroup{Spec: marklogicv1.MarklogicGroupSpec{IsDynamic: true, Replicas: ptr.To(desired)},
			Status: marklogicv1.MarklogicGroupStatus{Dynamic: &marklogicv1.DynamicGroupStatus{Drain: drain}}}
	}
	authorized := &marklogicv1.DynamicDrainStatus{Phase: marklogicv1.DynamicDrainPhaseDeletingPod, Target: marklogicv1.DynamicDrainTarget{StatefulSetUID: "sts-uid"},
		Checkpoint: &marklogicv1.DynamicDrainRetirementRecord{AuthorizedAt: &metav1.Time{Time: time.Now()}}}
	for name, tc := range map[string]struct {
		group *marklogicv1.MarklogicGroup
		hold  bool
	}{
		"scale-in is always held": {group(1, nil), true},
		"PVC-backed scale-in is held": {func() *marklogicv1.MarklogicGroup {
			g := group(1, nil)
			g.Spec.Persistence = &marklogicv1.Persistence{Enabled: true}
			return g
		}(), true},
		"scale-up without an operation proceeds":      {group(4, nil), false},
		"scale-up after a committed retirement waits": {group(4, authorized), true},
		"scale-up while a removal may have been sent": {group(4, &marklogicv1.DynamicDrainStatus{Phase: marklogicv1.DynamicDrainPhaseBlocked, ResumePhase: marklogicv1.DynamicDrainPhaseRetiringHost,
			Target:     marklogicv1.DynamicDrainTarget{StatefulSetUID: "sts-uid"},
			Checkpoint: &marklogicv1.DynamicDrainRetirementRecord{MembershipAction: membershipActionRemove, DrainVerifiedAt: &metav1.Time{Time: time.Now()}}}), true},
		"scale-up while still waiting for work": {group(4, &marklogicv1.DynamicDrainStatus{Phase: marklogicv1.DynamicDrainPhaseWaitingForWork, Target: marklogicv1.DynamicDrainTarget{StatefulSetUID: "sts-uid"}}), false},
		"scale-up after another StatefulSet's op": {group(4, func() *marklogicv1.DynamicDrainStatus {
			d := authorized.DeepCopy()
			d.Target.StatefulSetUID = "old"
			return d
		}()), false},
		"non-dynamic groups are not held": {&marklogicv1.MarklogicGroup{Spec: marklogicv1.MarklogicGroupSpec{Replicas: ptr.To(int32(1))}}, false},
	} {
		if got := holdDynamicStatefulSetReplicas(tc.group, sts); got != tc.hold {
			t.Errorf("%s: hold = %t, want %t", name, got, tc.hold)
		}
	}
}

func drainCluster(haproxy bool) *marklogicv1.MarklogicCluster {
	return &marklogicv1.MarklogicCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "ml", Namespace: drainTestNamespace, UID: "cluster-uid"},
		Spec: marklogicv1.MarklogicClusterSpec{
			HAProxy:         &marklogicv1.HAProxy{Enabled: haproxy},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{{Name: "dynamic", IsDynamic: true}},
		},
	}
}

func haproxyFixtures(config string, reports map[string]haproxyreload.PodStatus, pods ...*corev1.Pod) []client.Object {
	data := map[string]string{}
	for name, report := range reports {
		raw, _ := jsonMarshal(report)
		data[name] = raw
	}
	objects := []client.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "marklogic-haproxy", Namespace: drainTestNamespace}, Data: map[string]string{"haproxy.cfg": config}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: haproxyReloadStatusMap, Namespace: drainTestNamespace}, Data: data},
	}
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	return objects
}

func haproxyPod(name string, terminating bool) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: drainTestNamespace, Labels: getHAProxySelectorLabels("ml")},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	if terminating {
		now := metav1.Now()
		pod.DeletionTimestamp, pod.Finalizers = &now, []string{"test"}
	}
	return pod
}

func TestObserveHAProxyTarget(t *testing.T) {
	excludedConfig := "backend b\n  server dynamic-8000-0 " + drainPodFQDN("dynamic-0") + ":8000 check\n"
	routedConfig := excludedConfig + "  server dynamic-8000-1 " + drainPodFQDN("dynamic-1") + ":8000 check\n"
	active := func(config string, old int) haproxyreload.PodStatus {
		return haproxyreload.PodStatus{Phase: "active", Hash: haproxyreload.Hash([]byte(config)), OldWorkers: old}
	}
	for name, tc := range map[string]struct {
		cluster      *marklogicv1.MarklogicCluster
		objects      []client.Object
		wantRoutable bool
		drained      bool
		want         marklogicv1.DynamicDrainObservationState
	}{
		"HAProxy disabled":                   {cluster: drainCluster(false), want: marklogicv1.DynamicDrainObservationNotApplicable},
		"legacy reports are insufficient":    {cluster: drainCluster(true), objects: haproxyFixtures(excludedConfig, map[string]haproxyreload.PodStatus{"p1": active(excludedConfig, 0), "p2": active(excludedConfig, 0)}, haproxyPod("p1", false), haproxyPod("p2", false)), drained: true, want: marklogicv1.DynamicDrainObservationUnknown},
		"committed still routes":             {cluster: drainCluster(true), objects: haproxyFixtures(routedConfig, map[string]haproxyreload.PodStatus{"p1": active(routedConfig, 0)}, haproxyPod("p1", false)), drained: true, want: marklogicv1.DynamicDrainObservationUnknown},
		"replica on old config":              {cluster: drainCluster(true), objects: haproxyFixtures(excludedConfig, map[string]haproxyreload.PodStatus{"p1": active(routedConfig, 0)}, haproxyPod("p1", false)), drained: true, want: marklogicv1.DynamicDrainObservationUnknown},
		"replica without report":             {cluster: drainCluster(true), objects: haproxyFixtures(excludedConfig, nil, haproxyPod("p1", false)), drained: true, want: marklogicv1.DynamicDrainObservationUnknown},
		"old workers draining":               {cluster: drainCluster(true), objects: haproxyFixtures(excludedConfig, map[string]haproxyreload.PodStatus{"p1": active(excludedConfig, 1)}, haproxyPod("p1", false)), drained: true, want: marklogicv1.DynamicDrainObservationUnknown},
		"old workers after delete":           {cluster: drainCluster(true), objects: haproxyFixtures(excludedConfig, map[string]haproxyreload.PodStatus{"p1": active(excludedConfig, 1)}, haproxyPod("p1", false)), want: marklogicv1.DynamicDrainObservationUnknown},
		"terminating replica":                {cluster: drainCluster(true), objects: haproxyFixtures(excludedConfig, map[string]haproxyreload.PodStatus{"p1": active(excludedConfig, 0)}, haproxyPod("p1", true)), drained: true, want: marklogicv1.DynamicDrainObservationUnknown},
		"transaction in progress":            {cluster: drainCluster(true), objects: haproxyFixtures(excludedConfig, map[string]haproxyreload.PodStatus{"p1": {Phase: "applied", Hash: haproxyreload.Hash([]byte(excludedConfig))}}, haproxyPod("p1", false)), drained: true, want: marklogicv1.DynamicDrainObservationUnknown},
		"restoration needs verified reports": {cluster: drainCluster(true), objects: haproxyFixtures(routedConfig, map[string]haproxyreload.PodStatus{"p1": active(routedConfig, 2)}, haproxyPod("p1", false)), wantRoutable: true, want: marklogicv1.DynamicDrainObservationUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			objects := append([]client.Object{tc.cluster}, tc.objects...)
			h := newDrainHarness(t, 2, 1, false, objects...)
			group := h.group()
			group.OwnerReferences = []metav1.OwnerReference{{Kind: "MarklogicCluster", Name: "ml", UID: "cluster-uid", APIVersion: "marklogic.progress.com/v1"}}
			oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: group}
			observation, err := oc.observeHAProxyTarget("dynamic-1", tc.wantRoutable, tc.drained)
			if err != nil || observation.State != tc.want {
				t.Fatalf("observation = %+v, error %v; want %s", observation, err, tc.want)
			}
		})
	}
}

func TestHAProxyConfigOmitsExcludedServers(t *testing.T) {
	cluster := &marklogicv1.MarklogicCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "ml", Namespace: drainTestNamespace},
		Spec: marklogicv1.MarklogicClusterSpec{ClusterDomain: "cluster.local",
			HAProxy: &marklogicv1.HAProxy{Enabled: true, PathBasedRouting: ptr.To(false), AppServers: []marklogicv1.AppServers{{Name: "app", Port: 8000}},
				TcpPorts: &marklogicv1.Tcpports{Enabled: true, Ports: []marklogicv1.TcpPort{{Name: "odbc", Port: 5432}}}},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{{Name: "dynamic", Replicas: ptr.To(int32(3))}}},
	}
	config := generateHAProxyConfigMapDataExcluding(context.Background(), cluster, map[string]map[int]bool{"dynamic": {1: true}})["haproxy.cfg"]
	if strings.Contains(config, drainPodFQDN("dynamic-1")) {
		t.Fatalf("excluded server must be omitted from HTTP and TCP backends:\n%s", config)
	}
	for _, name := range []string{"dynamic-0", "dynamic-2"} {
		if strings.Count(config, drainPodFQDN(name)) != 2 {
			t.Fatalf("%s must remain in both backends:\n%s", name, config)
		}
	}
}

func TestDynamicDrainExcludedOrdinal(t *testing.T) {
	group := func(drain *marklogicv1.DynamicDrainStatus) *marklogicv1.MarklogicGroup {
		return &marklogicv1.MarklogicGroup{Status: marklogicv1.MarklogicGroupStatus{Dynamic: &marklogicv1.DynamicGroupStatus{Drain: drain}}}
	}
	target := marklogicv1.DynamicDrainTarget{PodName: "dynamic-2", Ordinal: 2}
	for name, tc := range map[string]struct {
		drain    *marklogicv1.DynamicDrainStatus
		excluded bool
	}{
		"no record":          {nil, false},
		"active":             {&marklogicv1.DynamicDrainStatus{Phase: marklogicv1.DynamicDrainPhaseBlocked, Target: target}, true},
		"completed":          {&marklogicv1.DynamicDrainStatus{Phase: marklogicv1.DynamicDrainPhaseCompleted, Target: target}, false},
		"cancelling":         {&marklogicv1.DynamicDrainStatus{Phase: marklogicv1.DynamicDrainPhaseCancelling, Target: target}, true},
		"restore authorized": {&marklogicv1.DynamicDrainStatus{Phase: marklogicv1.DynamicDrainPhaseCancelling, Target: target, TrafficRestoreAuthorized: true}, false},
	} {
		ordinal, excluded := DynamicDrainExcludedOrdinal(group(tc.drain))
		if excluded != tc.excluded || (excluded && ordinal != 2) {
			t.Errorf("%s: excluded=%t ordinal=%d", name, excluded, ordinal)
		}
	}
}

func TestDynamicScaleInBlockedCondition(t *testing.T) {
	cluster := drainCluster(true)
	cluster.Spec.MarkLogicGroups[0].Replicas = ptr.To(int32(1))
	cluster.Spec.MarkLogicGroups = append(cluster.Spec.MarkLogicGroups, &marklogicv1.MarklogicGroups{Name: "bootstrap"})
	observed := func(phase marklogicv1.DynamicDrainPhase) marklogicv1.MarklogicGroup {
		group := marklogicv1.MarklogicGroup{Spec: marklogicv1.MarklogicGroupSpec{Name: "dynamic", IsDynamic: true, Replicas: ptr.To(int32(1))}, Status: marklogicv1.MarklogicGroupStatus{Dynamic: &marklogicv1.DynamicGroupStatus{DesiredReplicas: 1}}}
		group.Name, group.Namespace = "dynamic", cluster.Namespace
		group.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, marklogicv1.GroupVersion.WithKind("MarklogicCluster"))}
		if phase != "" {
			group.Status.Dynamic.Drain = &marklogicv1.DynamicDrainStatus{Phase: phase, Reason: drainReasonTimedOut, Target: marklogicv1.DynamicDrainTarget{PodName: "dynamic-2"}}
		}
		return group
	}
	stale := observed("")
	stale.Status.Dynamic.DesiredReplicas = 2
	oldSpec := observed("")
	oldSpec.Spec.Replicas = ptr.To(int32(2))
	for name, tc := range map[string]struct {
		groups []marklogicv1.MarklogicGroup
		want   metav1.ConditionStatus
	}{
		"blocked":            {[]marklogicv1.MarklogicGroup{observed(marklogicv1.DynamicDrainPhaseBlocked)}, metav1.ConditionTrue},
		"unobserved":         {nil, metav1.ConditionUnknown},
		"waiting":            {[]marklogicv1.MarklogicGroup{observed(marklogicv1.DynamicDrainPhaseWaitingForWork)}, metav1.ConditionFalse},
		"idle":               {[]marklogicv1.MarklogicGroup{observed("")}, metav1.ConditionFalse},
		"stale status":       {[]marklogicv1.MarklogicGroup{stale}, metav1.ConditionUnknown},
		"stale child intent": {[]marklogicv1.MarklogicGroup{oldSpec}, metav1.ConditionUnknown},
	} {
		condition, applicable := dynamicScaleInBlockedCondition(cluster, tc.groups)
		if !applicable || condition.Status != tc.want {
			t.Errorf("%s: condition %+v", name, condition)
		}
	}
	if _, applicable := dynamicScaleInBlockedCondition(&marklogicv1.MarklogicCluster{}, nil); applicable {
		t.Error("clusters without dynamic groups get no condition")
	}
}

func jsonMarshal(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}

func TestDynamicDrainPVCRetryRestartsDrainAfterIdentityChange(t *testing.T) {
	h := newDrainHarness(t, 2, 1, true)
	// Rediscovery is only permitted before the reduction is authorized.
	h.runUntil(marklogicv1.DynamicDrainPhaseRetiringHost, 6)
	if cp := h.drain().Checkpoint; cp == nil || cp.AuthorizedAt != nil || cp.RemovalRequested {
		t.Fatalf("expected an uncommitted PVC drain: %+v", cp)
	}
	h.deletePod("dynamic-1")
	replacement := readyDynamicPod("dynamic-1")
	replacement.UID = "dynamic-1-new"
	if err := h.client.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if h.drain().Reason != drainReasonIdentityChanged {
		t.Fatal("expected identity change before retry")
	}
	h.ml.requests = 1
	group := h.group()
	group.Annotations = map[string]string{DynamicDrainRetryAnnotation: h.drain().OperationID + "/1"}
	if err := h.client.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		h.pass()
	}
	drain := h.drain()
	if drain.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || drain.Target.PodUID != string(replacement.UID) ||
		drain.Checkpoint != nil || h.replicas() != 2 {
		t.Fatalf("a retained host's new identity must be drained again before deletion: %+v replicas %d", drain, h.replicas())
	}
}

func TestDynamicDrainRetainedHostNeedsFreshEvidenceForReduction(t *testing.T) {
	h := newDrainHarness(t, 2, 1, true)
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 6)
	h.ml.requests = 1
	h.pass()
	if drain := h.drain(); drain.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || h.replicas() != 2 || drain.Checkpoint.AuthorizedAt != nil {
		t.Fatalf("new work must invalidate even recent evidence: %+v replicas %d", drain, h.replicas())
	}
}

func TestDynamicDrainCancellationAfterSentRemovalContinuesRetirement(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhaseRetiringHost, 4)
	h.pass() // Persist removal intent before simulating an uncertain DELETE.
	// The removal took effect, but the pass failed before confirming it.
	h.ml.members = h.ml.members[:1]
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.Phase, d.ResumePhase, d.Reason = marklogicv1.DynamicDrainPhaseBlocked, marklogicv1.DynamicDrainPhaseRetiringHost, drainReasonHostRetirementFailed
		d.NextRetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
		d.Checkpoint.DrainVerifiedAt = &metav1.Time{Time: time.Now()}
	})
	h.setDesired(2)
	h.pass()
	if drain := h.drain(); drain.Phase != marklogicv1.DynamicDrainPhaseDeletingPod {
		t.Fatalf("a removed host must finish retirement instead of cancelling: %+v", drain)
	}
}

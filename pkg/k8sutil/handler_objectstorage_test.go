// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestReconcileOutcomeCombination(t *testing.T) {
	t.Parallel()
	errCore := errors.New("core failure")
	errOther := errors.New("other failure")

	tests := []struct {
		name      string
		apply     func(*reconcileOutcome)
		want      reconcile.Result
		wantErrs  []error
		wantNoErr bool
	}{
		{
			name:      "nothing requested",
			apply:     func(o *reconcileOutcome) { o.addStep(result.Continue()); o.add(reconcile.Result{}, nil) },
			want:      reconcile.Result{},
			wantNoErr: true,
		},
		{
			name: "core error plus object storage retry keeps the error",
			apply: func(o *reconcileOutcome) {
				o.add(reconcile.Result{}, errCore)
				o.add(reconcile.Result{RequeueAfter: 10 * time.Second}, nil)
			},
			wantErrs: []error{errCore},
		},
		{
			name: "core retry plus object storage continue keeps the retry",
			apply: func(o *reconcileOutcome) {
				o.addStep(result.RequeueSoon(5))
				o.add(reconcile.Result{}, nil)
			},
			want:      reconcile.Result{Requeue: true, RequeueAfter: 5 * time.Second},
			wantNoErr: true,
		},
		{
			name: "simultaneous errors are all retained",
			apply: func(o *reconcileOutcome) {
				o.addStep(result.Error(errCore))
				o.add(reconcile.Result{}, errOther)
			},
			wantErrs: []error{errCore, errOther},
		},
		{
			name: "earliest positive delay wins",
			apply: func(o *reconcileOutcome) {
				o.add(reconcile.Result{RequeueAfter: 30 * time.Second}, nil)
				o.add(reconcile.Result{RequeueAfter: 10 * time.Second}, nil)
				o.addStep(result.RequeueSoon(20))
			},
			want:      reconcile.Result{Requeue: true, RequeueAfter: 10 * time.Second},
			wantNoErr: true,
		},
		{
			name: "immediate requeue wins over delays when error free",
			apply: func(o *reconcileOutcome) {
				o.add(reconcile.Result{RequeueAfter: 10 * time.Second}, nil)
				o.add(reconcile.Result{Requeue: true}, nil)
			},
			want:      reconcile.Result{Requeue: true},
			wantNoErr: true,
		},
		{
			name: "error wins over an immediate request",
			apply: func(o *reconcileOutcome) {
				o.add(reconcile.Result{Requeue: true}, nil)
				o.add(reconcile.Result{}, errCore)
			},
			wantErrs: []error{errCore},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			outcome := &reconcileOutcome{}
			test.apply(outcome)
			got, err := outcome.output()
			if test.wantNoErr {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				if got != test.want {
					t.Fatalf("result = %+v, want %+v", got, test.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error")
			}
			if !got.IsZero() {
				t.Fatalf("a result alongside an error would be ignored; expected zero, got %+v", got)
			}
			for _, want := range test.wantErrs {
				if !errors.Is(err, want) {
					t.Fatalf("combined error %v lost %v", err, want)
				}
			}
		})
	}
}

func handlerHarness(t *testing.T, mutate func(*marklogicv1.MarklogicCluster)) *osHarness {
	t.Helper()
	h := newOSHarness(t, func(c *marklogicv1.MarklogicCluster) {
		c.Spec.ObjectStorage.Azure = nil
		if mutate != nil {
			mutate(c)
		}
	})
	h.setSecret("aws-creds", "aws-uid-1", awsMaterial("1"))
	return h
}

func (h *osHarness) groupExists(name string) bool {
	h.t.Helper()
	err := h.c.Get(context.Background(), types.NamespacedName{Namespace: osNamespace, Name: name}, &marklogicv1.MarklogicGroup{})
	if err != nil && !apierrors.IsNotFound(err) {
		h.t.Fatalf("get group: %v", err)
	}
	return err == nil
}

func failCreateOf[T client.Object](err error) func(client.Object) error {
	return func(obj client.Object) error {
		if _, ok := obj.(T); ok {
			return err
		}
		return nil
	}
}

func TestClusterHandlerHappyPathAppliesObjectStorageAfterGroups(t *testing.T) {
	t.Parallel()
	h := newOSHarnessWithoutBootstrap(t, func(c *marklogicv1.MarklogicCluster) { c.Spec.ObjectStorage.Azure = nil })
	h.setSecret("aws-creds", "aws-uid-1", awsMaterial("1"))
	res, err := h.context().ReconsileMarklogicClusterHandler()
	if err != nil || res.RequeueAfter != objectStorageBootstrapRetry || h.creds.probes != 0 {
		t.Fatalf("must await the group's governing Service, got %+v, %v", res, err)
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhasePending, marklogicv1.ObjectStorageReasonBootstrapNotReady)
	// The fake API server does not assign a UID on Create.
	group := &marklogicv1.MarklogicGroup{}
	if err := h.c.Get(t.Context(), client.ObjectKey{Namespace: osNamespace, Name: "dnode"}, group); err != nil {
		t.Fatal(err)
	}
	group.UID = "new-group"
	if err := h.c.Update(t.Context(), group); err != nil {
		t.Fatal(err)
	}
	oc := &OperatorContext{Ctx: t.Context(), Client: h.c, MarklogicGroup: group}
	if step := oc.ReconcileServices(); step.Completed() {
		_, err := step.Output()
		t.Fatalf("creating bootstrap Service: %v", err)
	}
	res, err = h.context().ReconsileMarklogicClusterHandler()
	if err != nil || res.RequeueAfter != objectStorageBootstrapRetry || h.creds.probes != 0 {
		t.Fatalf("Service alone must not authorize bootstrap access, got %+v, %v", res, err)
	}
	h.seedBootstrapWorkload(group)
	res, err = h.context().ReconsileMarklogicClusterHandler()
	if err != nil || res.RequeueAfter != 0 || h.creds.probes != 1 || len(h.creds.aws) != 1 {
		t.Fatalf("expected one application after bootstrap, got %+v, %v", res, err)
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhaseApplied, "")
}

func TestClusterHandlerServiceAccountFailureStillEvaluatesObjectStorage(t *testing.T) {
	t.Parallel()
	failure := errors.New("serviceaccount create failed")
	h := newOSHarnessWithoutBootstrap(t, func(c *marklogicv1.MarklogicCluster) { c.Spec.ServiceAccountName = "workload" })
	h.setSecret("aws-creds", "aws-uid-1", awsMaterial("1"))
	h.createErr = failCreateOf[*corev1.ServiceAccount](failure)

	res, err := h.context().ReconsileMarklogicClusterHandler()
	if !errors.Is(err, failure) || !res.IsZero() {
		t.Fatalf("expected the core error to be returned unchanged, got %+v, %v", res, err)
	}
	if h.groupExists("dnode") {
		t.Fatalf("existing prerequisite ordering must be preserved: groups are not created after a service account failure")
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhasePending, marklogicv1.ObjectStorageReasonBootstrapNotReady)
	assertPhase(t, h.entry(providerAzure), marklogicv1.ObjectStoragePhaseFailed, marklogicv1.ObjectStorageReasonSecretNotFound)
	if h.creds.probes != 0 {
		t.Fatal("must not authenticate to an unverified bootstrap")
	}
}

func TestClusterHandlerAdminSecretFailureStillPersistsResolutionFailures(t *testing.T) {
	t.Parallel()
	failure := errors.New("admin secret create failed")
	h := newOSHarness(t, nil)
	// No bootstrap admin Secret exists and its creation fails; the provider Secrets are missing.
	if err := h.c.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: osCluster + "-admin", Namespace: osNamespace}}); err != nil {
		t.Fatalf("delete admin secret: %v", err)
	}
	h.createErr = failCreateOf[*corev1.Secret](failure)

	_, err := h.context().ReconsileMarklogicClusterHandler()
	if !errors.Is(err, failure) {
		t.Fatalf("expected the admin Secret error, got %v", err)
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhaseFailed, marklogicv1.ObjectStorageReasonSecretNotFound)
	assertPhase(t, h.entry(providerAzure), marklogicv1.ObjectStoragePhaseFailed, marklogicv1.ObjectStorageReasonSecretNotFound)
}

func TestClusterHandlerGroupFailureDoesNotSkipObjectStorage(t *testing.T) {
	t.Parallel()
	failure := errors.New("group create failed")
	h := handlerHarness(t, withAdditionalGroup)
	h.createErr = failCreateOf[*marklogicv1.MarklogicGroup](failure)

	_, err := h.context().ReconsileMarklogicClusterHandler()
	if !errors.Is(err, failure) {
		t.Fatalf("expected the group error, got %v", err)
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhaseApplied, "")
}

func TestClusterHandlerNetworkPolicyFailureDoesNotSkipObjectStorage(t *testing.T) {
	t.Parallel()
	failure := errors.New("networkpolicy create failed")
	h := handlerHarness(t, func(c *marklogicv1.MarklogicCluster) { c.Spec.NetworkPolicy.Enabled = true })
	h.createErr = failCreateOf[*networkingv1.NetworkPolicy](failure)

	_, err := h.context().ReconsileMarklogicClusterHandler()
	if !errors.Is(err, failure) {
		t.Fatalf("expected the NetworkPolicy error, got %v", err)
	}
	if !h.groupExists("dnode") {
		t.Fatalf("group reconciliation precedes the NetworkPolicy step")
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhaseApplied, "")
}

func TestClusterHandlerObjectStorageFailureDoesNotGateGroups(t *testing.T) {
	t.Parallel()
	h := handlerHarness(t, nil)
	h.statusWriteErr = func() error { return errors.New("status unavailable") }

	_, err := h.context().ReconsileMarklogicClusterHandler()
	if err == nil {
		t.Fatalf("status persistence failures are retriable errors")
	}
	if !h.groupExists("dnode") {
		t.Fatalf("independent group reconciliation must still run when object storage fails")
	}
}

func TestClusterHandlerCoreErrorTakesPrecedenceOverObjectStorageRetry(t *testing.T) {
	t.Parallel()
	failure := errors.New("group create failed")
	h := handlerHarness(t, withAdditionalGroup)
	h.creds.readyErr = errors.New("not ready")
	h.createErr = failCreateOf[*marklogicv1.MarklogicGroup](failure)

	res, err := h.context().ReconsileMarklogicClusterHandler()
	if !errors.Is(err, failure) || res.RequeueAfter != 0 {
		t.Fatalf("a core error must not be turned into a timed retry, got %+v, %v", res, err)
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhasePending, marklogicv1.ObjectStorageReasonBootstrapNotReady)
}

func withAdditionalGroup(c *marklogicv1.MarklogicCluster) {
	c.Spec.MarkLogicGroups = append(c.Spec.MarkLogicGroups, &marklogicv1.MarklogicGroups{Name: "enode"})
}

func TestClusterHandlerObjectStorageRetryIsReturnedWithoutErrors(t *testing.T) {
	t.Parallel()
	h := handlerHarness(t, nil)
	h.creds.readyErr = errors.New("not ready")

	res, err := h.context().ReconsileMarklogicClusterHandler()
	if err != nil || res.RequeueAfter != 10*time.Second {
		t.Fatalf("expected the 10s bootstrap retry, got %+v, %v", res, err)
	}
}

func TestClusterAnnotationsExcludeTrackingAndReconcileRequestKeys(t *testing.T) {
	t.Parallel()
	source := map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": "x",
		"e2e.marklogic.progress.com/reconcile-kick":        "1",
		ReconcileRequestAnnotation:                         "2",
		volumeAttributesClassAdmissionRetryAnnotation:      "after-admission-repair",
		"example.com/keep":                                 "kept",
	}
	cc := &ClusterContext{}
	cc.SetClusterAnnotations(source)
	oc := &OperatorContext{}
	oc.SetOperatorAnnotations(source)

	for name, got := range map[string]map[string]string{"cluster": cc.Annotations, "operator": oc.Annotations} {
		if len(got) != 1 || got["example.com/keep"] != "kept" {
			t.Fatalf("%s annotations = %v, want only the user annotation", name, got)
		}
	}
	if len(source) != 5 {
		t.Fatalf("the source map (an informer-owned object in other callers) must not be mutated")
	}
}

func (h *osHarness) groupReplicas(name string) int32 {
	h.t.Helper()
	group := &marklogicv1.MarklogicGroup{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: osNamespace, Name: name}, group); err != nil {
		h.t.Fatalf("get group: %v", err)
	}
	if group.Spec.Replicas == nil {
		return -1
	}
	return *group.Spec.Replicas
}

func (h *osHarness) objectExists(obj client.Object, name string) bool {
	h.t.Helper()
	err := h.c.Get(context.Background(), types.NamespacedName{Namespace: osNamespace, Name: name}, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		h.t.Fatalf("get %T: %v", obj, err)
	}
	return err == nil
}

func withHAProxy(ingress bool) func(*marklogicv1.MarklogicCluster) {
	return func(c *marklogicv1.MarklogicCluster) {
		pathBased := false
		replicas := int32(1) // the CRD defaults replicas; the HAProxy config generator dereferences it
		c.Spec.MarkLogicGroups[0].Replicas = &replicas
		c.Spec.HAProxy = &marklogicv1.HAProxy{
			Enabled:          true,
			ReplicaCount:     1,
			FrontendPort:     80,
			PathBasedRouting: &pathBased,
			AppServers:       []marklogicv1.AppServers{{Name: "AppServices", Type: "http", Port: 8000, TargetPort: 8000, Path: "/console"}},
			Ingress:          marklogicv1.Ingress{Enabled: ingress, IngressClassName: "alb", Host: "ml.example.test"},
		}
	}
}

func handlerHAProxyContext(t *testing.T, h *osHarness, ready bool) *ClusterContext {
	t.Helper()
	cc := h.context()
	cc.HAProxyReloaderImage = "operator:test"
	if ready {
		step := cc.ReconcileHAProxy()
		if !step.Completed() {
			t.Fatal("initial HAProxy deployment did not wait for rollout")
		}
		if _, err := step.Output(); err != nil {
			t.Fatal(err)
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "haproxy-1", Namespace: osNamespace, Labels: getHAProxySelectorLabels(osCluster)},
			Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
		if err := h.c.Create(cc.Ctx, pod); err != nil {
			t.Fatal(err)
		}
		// Success requires the replica to report that it runs the committed configuration.
		active, status := &corev1.ConfigMap{}, &corev1.ConfigMap{}
		if err := h.c.Get(cc.Ctx, types.NamespacedName{Name: "marklogic-haproxy", Namespace: osNamespace}, active); err != nil {
			t.Fatal(err)
		}
		if err := h.c.Get(cc.Ctx, types.NamespacedName{Name: haproxyReloadStatusMap, Namespace: osNamespace}, status); err != nil {
			t.Fatal(err)
		}
		report, _ := json.Marshal(haproxyreload.PodStatus{
			Transaction: "bootstrap", Phase: "active", Hash: haproxyreload.Hash([]byte(active.Data["haproxy.cfg"])),
		})
		status.Data = map[string]string{pod.Name: string(report)}
		if err := h.c.Update(cc.Ctx, status); err != nil {
			t.Fatal(err)
		}
	}
	return cc
}

func TestClusterHandlerScalesGroupsWhileCredentialApplicationFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		fault func(h *osHarness)
	}{
		{"PUT rejected", func(h *osHarness) {
			h.creds.putErr[providerAWS] = &mlmanage.CredentialError{Operation: "PUT /x", StatusCode: 500}
		}},
		{"bootstrap not ready", func(h *osHarness) { h.creds.readyErr = errors.New("not ready") }},
		{"status writes fail", func(h *osHarness) { h.statusWriteErr = func() error { return errors.New("status unavailable") } }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := handlerHarness(t, func(c *marklogicv1.MarklogicCluster) {
				one := int32(1)
				c.Spec.MarkLogicGroups[0].Replicas = &one
			})
			if _, err := h.context().ReconsileMarklogicClusterHandler(); err != nil {
				t.Fatalf("initial reconcile: %v", err)
			}
			if got := h.groupReplicas("dnode"); got != 1 {
				t.Fatalf("initial replicas = %d, want 1", got)
			}

			// New credential material forces an application, which is then made to fail.
			h.setSecret("aws-creds", "aws-uid-1", awsMaterial("2"))
			test.fault(h)
			h.mutateSpec(func(c *marklogicv1.MarklogicCluster) {
				two := int32(2)
				c.Spec.MarkLogicGroups[0].Replicas = &two
			})

			_, _ = h.context().ReconsileMarklogicClusterHandler()
			if got := h.groupReplicas("dnode"); got != 2 {
				t.Fatalf("scaling must proceed while credential application fails; replicas = %d, want 2", got)
			}
		})
	}
}

func TestClusterHandlerHAProxyFailureSkipsIngressButNotObjectStorage(t *testing.T) {
	t.Parallel()
	failure := errors.New("haproxy configmap create failed")
	h := handlerHarness(t, withHAProxy(true))
	h.createErr = failCreateOf[*corev1.ConfigMap](failure)

	_, err := handlerHAProxyContext(t, h, false).ReconsileMarklogicClusterHandler()
	if !errors.Is(err, failure) {
		t.Fatalf("expected the HAProxy error, got %v", err)
	}
	if !h.groupExists("dnode") {
		t.Fatalf("group reconciliation precedes HAProxy")
	}
	if h.objectExists(&networkingv1.Ingress{}, osCluster) {
		t.Fatalf("the existing dependency must be preserved: no Ingress after an HAProxy failure")
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhaseApplied, "")
}

func TestClusterHandlerIngressFailureDoesNotSkipObjectStorage(t *testing.T) {
	t.Parallel()
	failure := errors.New("ingress create failed")
	h := handlerHarness(t, withHAProxy(true))
	cc := handlerHAProxyContext(t, h, true)
	h.createErr = failCreateOf[*networkingv1.Ingress](failure)

	_, err := cc.ReconsileMarklogicClusterHandler()
	if !errors.Is(err, failure) {
		t.Fatalf("expected the Ingress error, got %v", err)
	}
	if !h.objectExists(&corev1.Service{}, "marklogic-haproxy") {
		t.Fatalf("HAProxy resources precede the failing Ingress step")
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhaseApplied, "")
}

func TestClusterHandlerHAProxyAndIngressHappyPath(t *testing.T) {
	t.Parallel()
	h := handlerHarness(t, withHAProxy(true))
	if _, err := handlerHAProxyContext(t, h, true).ReconsileMarklogicClusterHandler(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.objectExists(&networkingv1.Ingress{}, osCluster) {
		t.Fatalf("the Ingress should be created when HAProxy succeeds")
	}
	assertPhase(t, h.entry(providerAWS), marklogicv1.ObjectStoragePhaseApplied, "")
}

func TestClusterHandlerSyncsCommittedIngressWhileDrainIsBlocked(t *testing.T) {
	h := handlerHarness(t, func(c *marklogicv1.MarklogicCluster) {
		withHAProxy(true)(c)
		replicas := int32(1)
		c.Spec.MarkLogicGroups = append(c.Spec.MarkLogicGroups, &marklogicv1.MarklogicGroups{
			Name: "other", IsDynamic: true, Replicas: &replicas, GroupConfig: &marklogicv1.GroupConfig{Name: "Other"},
		})
	})
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	get := func(name string, obj client.Object) {
		t.Helper()
		must(h.c.Get(ctx, types.NamespacedName{Namespace: osNamespace, Name: name}, obj))
	}
	_, err := handlerHAProxyContext(t, h, true).ReconsileMarklogicClusterHandler()
	must(err)
	group := &marklogicv1.MarklogicGroup{}
	get("other", group)
	group.Status.Dynamic = &marklogicv1.DynamicGroupStatus{DesiredReplicas: 1, Drain: &marklogicv1.DynamicDrainStatus{
		Phase: marklogicv1.DynamicDrainPhaseBlocked, Reason: drainReasonTimedOut, ResumePhase: marklogicv1.DynamicDrainPhaseDrainingHAProxy,
		OperationID: "op", HeldReplicas: 2, RequestedReplicas: 1,
		Target: marklogicv1.DynamicDrainTarget{PodName: "other-1", Ordinal: 1, GroupName: "other", ClusterUID: string(h.cluster().UID)},
	}}
	must(h.c.Update(ctx, group))
	h.mutateSpec(func(c *marklogicv1.MarklogicCluster) { c.Spec.HAProxy.AppServers[0].Port = 18000 })

	// Neither the Service nor the Ingress may advertise the new listener
	// before commit. A drain poll after commit must keep both in sync.
	for i, phase := range []string{"prepare", "commit", "idle", "idle"} {
		res, err := handlerHAProxyContext(t, h, false).ReconsileMarklogicClusterHandler()
		must(err)
		candidate, status := &corev1.ConfigMap{}, &corev1.ConfigMap{}
		get(haproxyCandidateConfigMap, candidate)
		get(haproxyReloadStatusMap, status)
		if got := candidate.Data["phase"]; got != phase {
			t.Fatalf("pass %d: expected %s, got %s", i, phase, got)
		}
		want := int32(8000)
		if phase == "idle" {
			want = 18000
			if res.RequeueAfter != 5*time.Second || h.cluster().Status.HAProxyReload.Phase != "Success" {
				t.Fatalf("missing post-commit drain poll: %+v", res)
			}
		}
		svc, ing := &corev1.Service{}, &networkingv1.Ingress{}
		get("marklogic-haproxy", svc)
		get(osCluster, ing)
		backend := ing.Spec.Rules[0].HTTP.Paths[0].Backend.Service
		if backend.Name != svc.Name || backend.Port.Number != want || len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != want {
			t.Fatalf("phase %s: Ingress backend=%+v Service ports=%+v want=%d", phase, backend, svc.Spec.Ports, want)
		}
		report, err := json.Marshal(haproxyreload.PodStatus{
			Transaction: candidate.Data["transaction"], Hash: candidate.Data["hash"], WorkerPID: 456,
			Phase: map[string]string{"prepare": "prepared", "commit": "applied", "idle": "active"}[phase],
		})
		must(err)
		status.Data["haproxy-1"] = string(report)
		must(h.c.Update(ctx, status))
	}
	get("other", group)
	if drain := group.Status.Dynamic.Drain; drain == nil || drain.Phase != marklogicv1.DynamicDrainPhaseBlocked || drain.HeldReplicas != 2 {
		t.Fatalf("unexpected drain release: %+v", drain)
	}
}

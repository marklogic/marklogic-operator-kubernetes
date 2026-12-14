// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestDynamicDrainSiblingReadiness(t *testing.T) {
	for _, tc := range []struct {
		name   string
		expire bool
	}{
		{"recovers after both proxies settle", false},
		{"explicit retry required after timeout", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			cr := drainCluster(true)
			cr.Generation = 3
			cr.Spec.ClusterDomain = "cluster.local"
			cr.Spec.HAProxy.PathBasedRouting = ptr.To(false)
			cr.Spec.HAProxy.ReplicaCount = 2
			cr.Spec.HAProxy.AppServers = []marklogicv1.AppServers{{Port: 8000}}
			cr.Spec.MarkLogicGroups[0].Replicas = ptr.To(int32(1))
			cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, &marklogicv1.MarklogicGroups{
				Name: "other", Replicas: ptr.To(int32(1)), IsDynamic: true,
			})
			h := newDrainHarness(t, 2, 1, true, cr)
			h.ml.requests = 1 // Keep the host in use even after HAProxy has settled.
			group := h.group()
			group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cr)}
			must(h.client.Update(ctx, group))

			pod := readyDynamicPod("other-0")
			pod.Labels = getSelectorLabelsByComponent("other", true)
			sibling := group.DeepCopy()
			sibling.Name, sibling.Spec.Name, sibling.UID, sibling.ResourceVersion = "other", "other", "other-uid", ""
			must(h.client.Create(ctx, sibling))
			sibling.Status.Dynamic = &marklogicv1.DynamicGroupStatus{Hosts: []marklogicv1.DynamicHostStatus{{
				PodName: pod.Name, PodUID: string(pod.UID), MemberPodUID: string(pod.UID), State: dynamicHostStateJoined,
			}}}
			must(h.client.Status().Update(ctx, sibling))
			must(h.client.Create(ctx, pod))
			h.runUntil(marklogicv1.DynamicDrainPhaseDrainingHAProxy, 6)

			// Freeze the active configuration while the sibling changes readiness.
			cfg, _, err := generateDynamicDrainHAProxyData(ctx, h.client, cr)
			must(err)
			config := cfg["haproxy.cfg"]
			if strings.Contains(config, "dynamic-1.dynamic.") || !strings.Contains(config, "other-0.other.") {
				t.Fatal("expected the sibling to be routed and the drain target excluded")
			}
			hash := haproxyreload.Hash([]byte(config))
			now := time.Now()
			reports := map[string]haproxyreload.PodStatus{}
			var proxies []*corev1.Pod
			for _, name := range []string{"proxy-a", "proxy-b"} {
				proxy := haproxyPod(name, false)
				proxy.UID = types.UID(name + "-uid")
				proxy.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				proxies = append(proxies, proxy)
				reports[name] = haproxyreload.PodStatus{
					Transaction: "exclude", Phase: "active", Hash: hash, WorkerPID: 20,
					PodUID: string(proxy.UID), ProcessesVerified: true, ObservedAt: &now,
				}
			}
			for _, obj := range haproxyFixtures(config, reports, proxies...) {
				must(h.client.Create(ctx, obj))
			}
			must(h.client.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: haproxyCandidateConfigMap, Namespace: cr.Namespace},
				Data:       map[string]string{"phase": "idle", "hash": hash, "transaction": "exclude"},
			}))
			must(h.client.Get(ctx, client.ObjectKeyFromObject(cr), cr))
			cr.Status.HAProxyReload = &marklogicv1.HAProxyReloadStatus{
				Phase: "Success", ObservedGeneration: cr.Generation, ConfigurationHash: hash,
			}
			must(h.client.Status().Update(ctx, cr))

			setReady := func(status corev1.ConditionStatus) {
				t.Helper()
				pod.Status.Conditions[0].Status = status
				must(h.client.Status().Update(ctx, pod))
			}
			oc := &OperatorContext{Ctx: ctx, Client: h.client, MarklogicGroup: h.group()}
			for _, status := range []corev1.ConditionStatus{corev1.ConditionTrue, corev1.ConditionFalse, corev1.ConditionTrue, corev1.ConditionFalse} {
				setReady(status)
				obs, err := oc.observeHAProxyTarget("dynamic-1", false, true)
				must(err)
				if obs.settled() != (status == corev1.ConditionTrue) {
					t.Fatalf("sibling readiness %s, observed %+v", status, obs)
				}
				if status == corev1.ConditionFalse {
					h.pass()
					d := h.drain()
					if d.Phase != marklogicv1.DynamicDrainPhaseDrainingHAProxy || d.HAProxy.State != marklogicv1.DynamicDrainObservationUnknown || h.replicas() != 2 || len(h.ml.removed) != 0 {
						t.Fatalf("stale configuration must keep the drain waiting: %+v", d)
					}
				}
			}

			if tc.expire {
				h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
					d.Deadline = &metav1.Time{Time: time.Now().Add(-time.Second)}
				})
				h.pass()
				setReady(corev1.ConditionTrue)
				h.pass()
				d := h.drain()
				if d.Reason != drainReasonTimedOut || d.Phase != marklogicv1.DynamicDrainPhaseBlocked || h.replicas() != 2 || len(h.ml.removed) != 0 {
					t.Fatalf("recovery must not clear the timeout: %+v", d)
				}
				group = h.group()
				token := d.OperationID + "/1"
				group.Annotations = map[string]string{DynamicDrainRetryAnnotation: token}
				must(h.client.Update(ctx, group))
				h.pass()
				if retry := h.drain(); retry.Attempt != 2 || retry.LastHandledRetryToken != token {
					t.Fatalf("expected a new drain attempt after explicit retry: %+v", retry)
				}
			} else {
				setReady(corev1.ConditionTrue)
				cm := &corev1.ConfigMap{}
				must(h.client.Get(ctx, client.ObjectKey{Namespace: cr.Namespace, Name: haproxyReloadStatusMap}, cm))
				active := cm.Data["proxy-b"]
				report := reports["proxy-b"]
				report.OldWorkers = 1
				cm.Data["proxy-b"], err = jsonMarshal(report)
				must(err)
				must(h.client.Update(ctx, cm))
				h.pass()
				if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseDrainingHAProxy || h.replicas() != 2 || len(h.ml.removed) != 0 {
					t.Fatalf("old workers on one replica must keep the drain waiting: %+v", d)
				}
				cm.Data["proxy-b"] = active
				must(h.client.Update(ctx, cm))
			}
			h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
			if d := h.drain(); d.HAProxy.ConfirmedPods != 2 || h.replicas() != 2 || len(h.ml.removed) != 0 {
				t.Fatalf("expected both proxies verified and the busy host retained: %+v", d)
			}
		})
	}
}

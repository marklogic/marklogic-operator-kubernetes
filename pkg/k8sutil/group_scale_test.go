// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	ml "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func autoscalingConfig() *ml.DynamicGroupConfig {
	return &ml.DynamicGroupConfig{Autoscaling: &ml.DynamicAutoscalingConfig{Enabled: true}}
}

func TestGroupScaleObservesActualReplicasAndPreservesStatus(t *testing.T) {
	h := newDrainHarness(t, 3, 1, false)
	group := h.group()
	sts := &appsv1.StatefulSet{}
	if err := h.client.Get(context.Background(), client.ObjectKeyFromObject(group), sts); err != nil {
		t.Fatal(err)
	}
	sts.Spec.Selector = LabelSelectors(getSelectorLabelsByComponent(group.Spec.Name, true))
	if err := h.client.Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	sts.Status.Replicas, sts.Status.ReadyReplicas = 3, 2
	if err := h.client.Status().Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: group}
	if err := oc.observeGroupScale(); err != nil {
		t.Fatal(err)
	}
	saved := h.group()
	if saved.Status.Replicas != 3 || saved.Status.Selector != labels.SelectorFromSet(sts.Spec.Selector.MatchLabels).String() ||
		saved.Status.Dynamic == nil || saved.Status.Dynamic.Phase != group.Status.Dynamic.Phase || *saved.Spec.Replicas != 1 {
		t.Fatalf("scale observation confused desired/ready/actual counts or lost status: %+v", saved)
	}
	oc.APIReader = interceptor.NewClient(h.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, ok := object.(*appsv1.StatefulSet); ok {
				return errors.New("API unavailable")
			}
			return c.Get(ctx, key, object, options...)
		},
	})
	if err := oc.observeGroupScale(); err == nil || h.group().Status.Replicas != 3 {
		t.Fatal("read failures must preserve the previous observation and return an error")
	}
	oc.APIReader = nil
	validSelector := sts.Spec.Selector
	for _, invalidSelector := range []*metav1.LabelSelector{nil, {}} {
		sts.Spec.Selector = invalidSelector
		if err := h.client.Update(context.Background(), sts); err != nil {
			t.Fatal(err)
		}
		if err := oc.observeGroupScale(); err == nil || h.group().Status.Selector != saved.Status.Selector {
			t.Fatal("invalid selectors must not broaden HPA metrics coverage")
		}
	}
	sts.Spec.Selector = validSelector
	sts.OwnerReferences = nil
	if err := h.client.Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	if err := oc.observeGroupScale(); err == nil {
		t.Fatal("foreign StatefulSet must not supply scale observations")
	}
	if err := h.client.Delete(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	if err := oc.observeGroupScale(); err != nil || h.group().Status.Replicas != 0 || h.group().Status.Selector == "" {
		t.Fatalf("missing StatefulSet must report zero with the exact generated selector: %v", err)
	}
}

func TestAutoscalingParentOwnershipHandover(t *testing.T) {
	for _, initiallyEnabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "enable-existing", true: "enabled-on-create"}[initiallyEnabled], func(t *testing.T) {
			ctx := context.Background()
			cluster := drainCluster(false)
			cluster.Spec.Persistence = &ml.Persistence{Size: "1Gi"}
			entry := cluster.Spec.MarkLogicGroups[0]
			entry.Replicas = ptr.To(int32(2))
			if initiallyEnabled {
				entry.Dynamic = autoscalingConfig()
			}
			c := fake.NewClientBuilder().WithScheme(drainTestScheme(t)).WithObjects(cluster).Build()
			cc := &ClusterContext{Ctx: ctx, Client: c, MarklogicCluster: cluster, ReqLogger: logr.Discard()}
			reconcile := func() *ml.MarklogicGroup {
				t.Helper()
				if _, err := cc.ReconsileMarklogicCluster(); err != nil {
					t.Fatal(err)
				}
				group := &ml.MarklogicGroup{}
				if err := c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: entry.Name}, group); err != nil {
					t.Fatal(err)
				}
				return group
			}
			group := reconcile()
			if *group.Spec.Replicas != 2 {
				t.Fatal("new child must use parent seed")
			}
			group.Spec.Replicas = ptr.To(int32(4))
			if err := c.Update(ctx, group); err != nil {
				t.Fatal(err)
			}
			entry.Dynamic = autoscalingConfig()
			entry.Replicas = ptr.To(int32(1))
			entry.Labels = map[string]string{"configuration": "updated"}
			group = reconcile()
			if *group.Spec.Replicas != 4 || group.Spec.Labels["configuration"] != "updated" {
				t.Fatal("parent must preserve autoscaled count while applying other configuration")
			}
			injected := false
			cc.Client = interceptor.NewClient(c, interceptor.Funcs{
				Update: func(ctx context.Context, underlying client.WithWatch, object client.Object, options ...client.UpdateOption) error {
					if _, ok := object.(*ml.MarklogicGroup); ok && !injected {
						injected = true
						fresh := &ml.MarklogicGroup{}
						if err := underlying.Get(ctx, client.ObjectKeyFromObject(object), fresh); err != nil {
							return err
						}
						fresh.Spec.Replicas = ptr.To(int32(5))
						if err := underlying.Update(ctx, fresh); err != nil {
							return err
						}
					}
					return underlying.Update(ctx, object, options...)
				},
			})
			entry.Labels["configuration"] = "concurrent"
			if _, err := cc.ReconsileMarklogicCluster(); err == nil {
				t.Fatal("concurrent HPA update must cause an optimistic-lock conflict")
			}
			if *reconcile().Spec.Replicas != 5 {
				t.Fatal("parent retry lost concurrent HPA update")
			}
			entry.Dynamic = nil
			if *reconcile().Spec.Replicas != 1 {
				t.Fatal("disabling autoscaling must restore parent replica authority")
			}
		})
	}
}

func TestAutoscalingRoutingAndClusterSummary(t *testing.T) {
	cluster := drainCluster(true)
	cluster.Spec.HAProxy.PathBasedRouting = ptr.To(false)
	cluster.Spec.HAProxy.AppServers = []ml.AppServers{{Port: 8000}}
	cluster.Spec.HAProxy.TcpPorts = &ml.Tcpports{Enabled: true, Ports: []ml.TcpPort{{Port: 7997}}}
	entry := cluster.Spec.MarkLogicGroups[0]
	entry.Dynamic, entry.Replicas = autoscalingConfig(), ptr.To(int32(1))
	group := &ml.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Name: entry.Name, Namespace: cluster.Namespace, UID: "group-uid",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, ml.GroupVersion.WithKind("MarklogicCluster"))}},
		Spec:   ml.MarklogicGroupSpec{Name: entry.Name, IsDynamic: true, Dynamic: autoscalingConfig(), Replicas: ptr.To(int32(3))},
		Status: ml.MarklogicGroupStatus{Dynamic: &ml.DynamicGroupStatus{DesiredReplicas: 3}},
	}

	sibling := group.DeepCopy()
	sibling.Name, sibling.Spec.Name, sibling.UID = "other", "other", "other-uid"
	sibling.Spec.Replicas = ptr.To(int32(2))
	cluster.Spec.MarkLogicGroups = append(cluster.Spec.MarkLogicGroups, &ml.MarklogicGroups{
		Name: "other", IsDynamic: true, Dynamic: autoscalingConfig(), Replicas: ptr.To(int32(4)),
	})
	sibling.Status.Dynamic.DesiredReplicas = 2
	reader := fake.NewClientBuilder().WithScheme(drainTestScheme(t)).WithObjects(group, sibling).Build()
	initial, _, err := generateDynamicDrainHAProxyData(context.Background(), reader, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(initial["haproxy.cfg"], ".ml.svc.") {
		t.Fatal("unjoined groups must have no routes")
	}
	before := DynamicDrainWatchKey(group)
	for _, g := range []*ml.MarklogicGroup{group, sibling} {
		for i := 0; i < int(*g.Spec.Replicas); i++ {
			pod := readyDynamicPod(fmt.Sprintf("%s-%d", g.Name, i))
			pod.Labels = getSelectorLabelsByComponent(g.Name, true)
			if err := reader.Create(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			g.Status.Dynamic.Hosts = append(g.Status.Dynamic.Hosts, ml.DynamicHostStatus{PodName: pod.Name, PodUID: string(pod.UID), MemberPodUID: string(pod.UID), State: dynamicHostStateJoined})
		}
		if err := reader.Update(context.Background(), g); err != nil {
			t.Fatal(err)
		}
	}
	if before == DynamicDrainWatchKey(group) {
		t.Fatal("join must wake the cluster controller")
	}
	data, _, err := generateDynamicDrainHAProxyData(context.Background(), reader, cluster)
	if err != nil {
		t.Fatal(err)
	}
	config := data["haproxy.cfg"]
	for _, name := range []string{"dynamic-8000-2", "dynamic-7997-2", "other-8000-1", "other-7997-1"} {
		if !strings.Contains(config, name) {
			t.Fatalf("autoscaled HTTP/TCP backend missing %s: %s", name, config)
		}
	}
	if !strings.Contains(config, "other-1.other.ml.svc.") || strings.Contains(config, "other-1.dynamic.ml.svc.") {
		t.Fatal("each TCP backend must use its own group service")
	}
	if strings.Contains(config, "dynamic-8000-3") || strings.Contains(config, "other-8000-2") || *entry.Replicas != 1 {
		t.Fatal("routing exceeded child intent or changed parent seed")
	}
	condition, _ := dynamicScaleInBlockedCondition(cluster, []ml.MarklogicGroup{*group, *sibling})
	if condition.Status != metav1.ConditionFalse {
		t.Fatalf("stale parent seed must not mark HPA status unobserved: %+v", condition)
	}
	group.Status.Dynamic.Hosts[2].MemberPodUID = "previous"
	group.Status.Dynamic.Hosts[1].State = dynamicHostStatePending
	if err := reader.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	filtered, _, err := generateDynamicDrainHAProxyData(context.Background(), reader, cluster)
	if err != nil {
		t.Fatal(err)
	}
	routes := filtered["haproxy.cfg"]
	if strings.Contains(routes, "dynamic-1.dynamic.") || strings.Contains(routes, "dynamic-2.dynamic.") || !strings.Contains(routes, "dynamic-0.dynamic.") || !strings.Contains(routes, "other-1.other.") {
		t.Fatal("replacement or pending pod was routed, or healthy members were excluded")
	}
	group.Spec.Dynamic = nil
	if err := reader.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	if _, _, err := generateDynamicDrainHAProxyData(context.Background(), reader, cluster); err == nil {
		t.Fatal("inconsistent autoscaling ownership must fail closed")
	}
}

func TestAutoscalingReplicaIntentRejectsUnverifiedChildren(t *testing.T) {
	for name, change := range map[string]func(*ml.MarklogicGroup){
		"wrong owner":       func(g *ml.MarklogicGroup) { g.OwnerReferences[0].UID = "replaced-cluster" },
		"wrong name":        func(g *ml.MarklogicGroup) { g.Spec.Name = "other" },
		"static child":      func(g *ml.MarklogicGroup) { g.Spec.IsDynamic = false },
		"disabled child":    func(g *ml.MarklogicGroup) { g.Spec.Dynamic = nil },
		"missing replicas":  func(g *ml.MarklogicGroup) { g.Spec.Replicas = nil },
		"negative replicas": func(g *ml.MarklogicGroup) { g.Spec.Replicas = ptr.To(int32(-1)) },
		"terminating child": func(g *ml.MarklogicGroup) { now := metav1.Now(); g.DeletionTimestamp = &now },
	} {
		t.Run(name, func(t *testing.T) {
			cluster := drainCluster(false)
			entry := cluster.Spec.MarkLogicGroups[0]
			entry.Dynamic = autoscalingConfig()
			group := &ml.MarklogicGroup{
				ObjectMeta: metav1.ObjectMeta{Name: entry.Name, Namespace: cluster.Namespace,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, ml.GroupVersion.WithKind("MarklogicCluster"))}},
				Spec: ml.MarklogicGroupSpec{Name: entry.Name, IsDynamic: true, Dynamic: autoscalingConfig(), Replicas: ptr.To(int32(2))},
			}
			change(group)
			if _, err := dynamicGroupReplicaIntent(cluster, entry, group); err == nil {
				t.Fatal("unverified child must not authorize HPA routing or retirement")
			}
		})
	}
}

func TestAutoscalingDrainIgnoresParentSeedWithoutBypassingSafety(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		for _, action := range []string{"complete", "cancel", "committed-scale-up"} {
			t.Run(fmt.Sprintf("pvc-%t/%s", pvc, action), func(t *testing.T) {
				cluster := drainCluster(false)
				cluster.Spec.MarkLogicGroups[0].Dynamic = autoscalingConfig()
				cluster.Spec.MarkLogicGroups[0].Replicas = ptr.To(int32(4))
				h := newDrainHarness(t, 2, 1, pvc, cluster)
				group := h.group()
				group.Spec.Dynamic = autoscalingConfig()
				group.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, ml.GroupVersion.WithKind("MarklogicCluster"))}
				if err := h.client.Update(context.Background(), group); err != nil {
					t.Fatal(err)
				}
				h.ml.requests, h.ml.queued, h.ml.executing = 1, 1, 1
				h.runUntil(ml.DynamicDrainPhaseWaitingForWork, 5)
				h.pass()
				if h.replicas() != 2 || len(h.ml.removed) != 0 {
					t.Fatal("HPA scale-in bypassed workload safety")
				}
				if action == "cancel" {
					h.setDesired(2)
					h.runUntil(ml.DynamicDrainPhaseCancelled, 6)
					if h.replicas() != 2 || len(h.ml.removed) != 0 {
						t.Fatal("pre-commit HPA scale-up must cancel without retirement")
					}
					return
				}
				h.ml.requests, h.ml.queued, h.ml.executing = 0, 0, 0
				h.runUntil(ml.DynamicDrainPhaseDeletingPod, 10)
				h.pass()
				if action == "committed-scale-up" {
					h.setDesired(3)
					h.pass()
				}
				if h.replicas() != 1 || h.drain().Checkpoint.AuthorizedAt == nil {
					t.Fatal("retirement must apply only the exact authorized decrement")
				}
				if (len(h.ml.removed) == 0) != pvc {
					t.Fatal("HPA must preserve storage-aware membership policy")
				}
				h.deletePod("dynamic-1")
				h.runUntil(ml.DynamicDrainPhaseCompleted, 3)
			})
		}
	}
}

func TestDynamicRoutingAfterCancellationRequiresCurrentReadyMember(t *testing.T) {
	cluster := drainCluster(true)
	cluster.Spec.HAProxy.PathBasedRouting = ptr.To(false)
	cluster.Spec.HAProxy.AppServers = []ml.AppServers{{Port: 8000}}
	cluster.Spec.HAProxy.TcpPorts = &ml.Tcpports{Enabled: true, Ports: []ml.TcpPort{{Port: 7997}}}
	cluster.Spec.MarkLogicGroups[0].Replicas = ptr.To(int32(1))
	for _, tc := range []struct {
		name, state                     string
		ready, replaced, draining, want bool
	}{
		{"cancel before join", dynamicHostStatePending, true, false, false, false},
		{"active drain", dynamicHostStateJoined, true, false, true, false},
		{"not ready", dynamicHostStateJoined, false, false, false, false},
		{"same name replacement", dynamicHostStateJoined, true, true, false, false},
		{"restored", dynamicHostStateJoined, true, false, false, true},
		{"rejoined", dynamicHostStateRejoined, true, false, false, true},
		{"retained PVC", dynamicHostStateRetained, true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := readyDynamicPod("dynamic-0")
			if !tc.ready {
				pod.Status.Conditions = nil
			}
			uid := string(pod.UID)
			if tc.replaced {
				pod.UID = "replacement"
			}
			group := &ml.MarklogicGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "dynamic", Namespace: cluster.Namespace, UID: "group", OwnerReferences: []metav1.OwnerReference{marklogicClusterAsOwner(cluster)}},
				Spec:       ml.MarklogicGroupSpec{IsDynamic: true, Name: "dynamic", Replicas: ptr.To(int32(1))},
			}
			drain := &ml.DynamicDrainStatus{OperationID: "test", Phase: ml.DynamicDrainPhaseCancelled, Target: ml.DynamicDrainTarget{PodName: pod.Name}}
			if tc.draining {
				drain.Phase = ml.DynamicDrainPhaseDrainingHAProxy
			}
			group.Status.Dynamic = &ml.DynamicGroupStatus{Drain: drain, Hosts: []ml.DynamicHostStatus{{State: tc.state, PodName: pod.Name, PodUID: uid, MemberPodUID: uid}}}
			reader := fake.NewClientBuilder().WithScheme(drainTestScheme(t)).WithObjects(group, pod).Build()
			data, active, err := generateDynamicDrainHAProxyData(context.Background(), reader, cluster)
			if err != nil || active != tc.draining {
				t.Fatalf("active drain=%t err=%v", active, err)
			}
			for _, name := range []string{"dynamic-8000-0", "dynamic-7997-0"} {
				if strings.Contains(data["haproxy.cfg"], name) != tc.want {
					t.Errorf("backend %s: expected routed=%t", name, tc.want)
				}
			}
		})
	}
}

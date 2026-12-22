// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"
	"strings"
	"testing"

	ml "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestDynamicBackendReadySwap(t *testing.T) {
	cr := drainCluster(true)
	cr.Spec.ClusterDomain = "cluster.local"
	cr.Spec.HAProxy.PathBasedRouting = ptr.To(false)
	cr.Spec.HAProxy.ReplicaCount = 1
	cr.Spec.HAProxy.AppServers = []ml.AppServers{{Port: 8000}}
	cr.Spec.MarkLogicGroups[0].Replicas = ptr.To(int32(2))
	h := newDrainHarness(t, 2, 2, true, cr)
	g := h.group()
	g.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cr)}
	ctx := context.Background()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(h.client.Update(ctx, g))
	oc := &OperatorContext{Ctx: ctx, Client: h.client, MarklogicGroup: g}
	members, err := h.ml.ListGroupHosts(ctx, "dynamic")
	must(err)

	for ready := 0; ready < 2; ready++ {
		pods, err := oc.listDynamicPods()
		must(err)
		for i := range pods {
			if i == ready {
				pods[i].Status.Conditions[0].Status = corev1.ConditionTrue
			} else {
				pods[i].Status.Conditions[0].Status = corev1.ConditionFalse
			}
			must(h.client.Status().Update(ctx, &pods[i]))
		}
		hosts, local, r, _ := oc.buildDynamicHostStatuses(pods, members, g.Status.Dynamic.Hosts)
		g.Status.Dynamic.Hosts = hosts
		g.Status.Dynamic.DesiredReplicas = 2
		g.Status.Dynamic.ReadyReplicas = r
		g.Status.Dynamic.LocalReadyReplicas = local
		must(h.client.Status().Update(ctx, g))
		cfg, _, err := generateDynamicDrainHAProxyData(ctx, h.client, cr)
		must(err)

		route := ""
		for _, line := range strings.Split(cfg["haproxy.cfg"], "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "server ") {
				route += line
			}
		}
		if r != 1 || local != 1 || !strings.Contains(route, fmt.Sprintf("dynamic-%d.dynamic.", ready)) || strings.Contains(route, fmt.Sprintf("dynamic-%d.dynamic.", 1-ready)) {
			t.Fatalf("ready=%d local=%d joined=%d route=%s", ready, local, r, route)
		}
	}
}

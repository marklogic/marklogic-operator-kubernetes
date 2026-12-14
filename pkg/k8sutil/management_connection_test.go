// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http/httptest"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestDynamicManagementUsesBootstrapAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override *bool
		host     string
		want     bool
	}{
		{"inherited", nil, "node-0.node.ml.svc.cluster.local", true},
		{"bootstrap override", ptr.To(false), "node-0.node.ml.svc.cluster.local", false},
		{"other host", nil, "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := drainCluster(true)
			cluster.Spec.HAProxy.PathBasedRouting = ptr.To(true)
			cluster.Spec.MarkLogicGroups = append(cluster.Spec.MarkLogicGroups, &marklogicv1.MarklogicGroups{Name: "node", IsBootstrap: true, HAProxy: &marklogicv1.HAProxyGroup{PathBasedRouting: tc.override}})
			h := newDrainHarness(t, 1, 1, false, cluster)
			group := h.group()
			group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cluster)}
			group.Spec.BootstrapHost = tc.host
			group.Spec.PathBasedRouting = !tc.want
			group.Spec.Tls = &marklogicv1.Tls{EnableOnDefaultAppServers: true}
			oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: group}
			opts, err := oc.dynamicManagementOptions("user", "test")
			if err != nil || !opts.UseTLS || opts.AllowBasicAuth != tc.want {
				t.Fatalf("Basic=%t err=%v", opts.AllowBasicAuth, err)
			}
		})
	}
}

func TestManagementRequiresConfiguredCA(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: drainTestNamespace, Name: "ca"}, Data: map[string][]byte{"cacert.pem": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}}
	h := newDrainHarness(t, 1, 1, false, ca)
	tls := &marklogicv1.Tls{EnableOnDefaultAppServers: true, CaSecretName: "ca"}
	options := func(wantValid bool) {
		t.Helper()
		opts, err := managementOptions(context.Background(), h.client, drainTestNamespace, "bootstrap", "user", "test", tls, false)
		if wantValid && (err != nil || opts.InsecureSkipVerify || opts.RootCAs == nil || !opts.UseTLS) || !wantValid && err == nil {
			t.Fatalf("valid=%t err=%v", wantValid, err)
		}
	}
	options(true)
	ca.Data["cacert.pem"] = []byte("invalid")
	if err := h.client.Update(context.Background(), ca); err != nil {
		t.Fatal(err)
	}
	options(false)
	tls.CaSecretName = "missing"
	options(false)
}

func TestDynamicJoinChecksTrustBeforeClaimingMember(t *testing.T) {
	cluster := drainCluster(true)
	cluster.Spec.HAProxy.PathBasedRouting = ptr.To(true)
	cluster.Spec.MarkLogicGroups = append(cluster.Spec.MarkLogicGroups, &marklogicv1.MarklogicGroups{Name: "node", IsBootstrap: true, Tls: &marklogicv1.Tls{EnableOnDefaultAppServers: true}})
	h := newDrainHarness(t, 1, 1, false, cluster)
	group := h.group()
	group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cluster)}
	group.Spec.BootstrapHost = "node-0.node.ml.svc.cluster.local"
	group.Spec.Tls = &marklogicv1.Tls{EnableOnDefaultAppServers: true, CaSecretName: "join-ca"}
	oc := &OperatorContext{Ctx: t.Context(), Client: h.client, MarklogicGroup: group}
	bootstrap, err := oc.dynamicManagementOptions("user", "test")
	if err != nil || !bootstrap.AllowBasicAuth || !bootstrap.UseTLS || !bootstrap.InsecureSkipVerify {
		t.Errorf("self-signed bootstrap must not depend on the joining group's CA: %v", err)
	}
	pod := readyDynamicPod("dynamic-0")
	previous := marklogicv1.DynamicHostStatus{PodName: pod.Name, PodUID: string(pod.UID), MemberPodUID: "old"}
	hosts := []marklogicv1.DynamicHostStatus{previous}
	persisted, sent := 0, 0
	original := NewDynamicManagementClient
	t.Cleanup(func() { NewDynamicManagementClient = original })
	NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
		if !opts.UseTLS || opts.Username != "" || opts.Password != "" || opts.AllowBasicAuth || opts.Host != drainPodFQDN(pod.Name) {
			t.Fatal("join must use its own TLS endpoint and only the token")
		}
		if (opts.RootCAs != nil) != (group.Spec.Tls.CaSecretName != "") || opts.InsecureSkipVerify != (opts.RootCAs == nil) {
			t.Fatal("wrong trust settings for the joining pod")
		}
		return &stubDynamicManagementClient{joinFn: func(host, token string) error {
			if persisted != sent+1 || token != "test" || host != opts.Host {
				t.Fatal("init must follow the matching checkpoint")
			}
			sent++
			return nil
		}}
	}
	dispatch := oc.dynamicInitDispatch(&stubDynamicManagementClient{}, *pod, drainPodFQDN(pod.Name), hosts, func() error {
		if hosts[0].MemberPodUID != string(pod.UID) || dynamicHostPendingInit(hosts, *pod) == nil {
			t.Fatal("the checkpoint must bind init to the verified Pod")
		}
		persisted++
		return nil
	})
	var prep *dynamicInitPreparationError
	if err := dispatch("test"); !errors.As(err, &prep) || persisted != 0 || sent != 0 || hosts[0].MemberPodUID != "old" {
		t.Fatalf("missing CA must not claim a member, checkpoints=%d sends=%d err=%v", persisted, sent, err)
	}
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "join-ca", Namespace: group.Namespace}, Data: map[string][]byte{"cacert.pem": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}}
	if err := h.client.Create(t.Context(), ca); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"join-ca", ""} {
		hosts[0] = previous
		group.Spec.Tls.CaSecretName = name
		if err := dispatch("test"); err != nil {
			t.Fatal(err)
		}
		// A successful TLS request does not identify the member that
		// appears under the replacement's inherited host name.
		member := mlmanage.GroupHost{Name: drainPodFQDN(pod.Name), Online: true}
		if !unconfirmedReplacement(hosts[0]) || recordDynamicMemberOwner(hosts, *pod, member) == nil {
			t.Fatal("credited a name-only member to a replacement")
		}
		member.HostID = "new"
		if err := recordDynamicMemberOwner(hosts, *pod, member); err != nil || hosts[0].MemberPodUID != string(pod.UID) || hosts[0].PendingInit != nil {
			t.Fatalf("confirmed member not credited after init: host=%+v err=%v", hosts[0], err)
		}
	}
	if persisted != 2 || sent != 2 || hosts[0].MemberPodUID != string(pod.UID) {
		t.Fatal("valid CA and self-signed joins should both succeed")
	}
}

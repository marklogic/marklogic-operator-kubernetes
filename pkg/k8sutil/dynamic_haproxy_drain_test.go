// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/go-logr/logr"
	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newDynamicHAProxyDrainHarness(t *testing.T) (*OperatorContext, *marklogicv1.MarklogicCluster) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{marklogicv1.AddToScheme, appsv1.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	desired, live, pathBased := int32(1), int32(2), false
	group := &marklogicv1.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "enode", Namespace: "ml", UID: "group-uid", Generation: 2},
		Spec:       marklogicv1.MarklogicGroupSpec{Name: "enode", IsDynamic: true, Replicas: &desired, SecretName: "cluster-admin"},
	}
	cluster := &marklogicv1.MarklogicCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ml", UID: "cluster-uid", Generation: 2},
		Spec: marklogicv1.MarklogicClusterSpec{
			ClusterDomain:   "cluster.local",
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{{Name: "enode", Replicas: &desired}},
			HAProxy: &marklogicv1.HAProxy{
				Enabled: true, ReplicaCount: 1, PathBasedRouting: &pathBased,
				Timeout:    marklogicv1.Timeout{Client: 600, Connect: 5, Server: 600},
				AppServers: []marklogicv1.AppServers{{Name: "manage", Port: 8002}},
				TcpPorts:   &marklogicv1.Tcpports{Enabled: true, Ports: []marklogicv1.TcpPort{{Name: "odbc", Port: 5432}}},
			},
		},
	}
	group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cluster)}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "enode", Namespace: "ml", UID: "sts-uid",
			OwnerReferences: []metav1.OwnerReference{marklogicServerAsOwner(group)}},
		Spec: appsv1.StatefulSetSpec{Replicas: &live},
	}
	config := generateHAProxyConfigMapData(context.Background(), cluster)
	hash := haproxyreload.Hash([]byte(config["haproxy.cfg"]))
	cluster.Status.HAProxyReload = &marklogicv1.HAProxyReloadStatus{
		Phase: "Success", ObservedGeneration: cluster.Generation, ConfigurationHash: hash,
	}
	now := time.Now().UTC()
	report, err := json.Marshal(haproxyreload.PodStatus{
		Transaction: "exclude-enode-1", Phase: "active", Hash: hash, WorkerPID: 20,
		PodUID: "proxy-uid", ProcessesVerified: true, ObservedAt: &now,
	})
	if err != nil {
		t.Fatal(err)
	}
	objects := []client.Object{group, cluster, sts,
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "marklogic-haproxy", Namespace: "ml"}, Data: config},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: haproxyCandidateConfigMap, Namespace: "ml"},
			Data: map[string]string{"phase": "idle", "hash": hash, "transaction": "exclude-enode-1"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: haproxyReloadStatusMap, Namespace: "ml"},
			Data: map[string]string{"proxy": string(report)}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "ml", UID: "proxy-uid",
			Labels: getHAProxySelectorLabels(cluster.Name)},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(group, cluster).
		WithIndex(&corev1.PersistentVolumeClaim{}, PrecreatedPVCGroupUIDIndex, PrecreatedPVCGroupUIDs).
		WithIndex(&corev1.Pod{}, PodPVCReferenceIndex, PodPVCReferences).
		WithObjects(objects...).Build()
	return &OperatorContext{
		Ctx: context.Background(), Client: kube, APIReader: kube, Scheme: scheme, MarklogicGroup: group,
		Recorder: record.NewFakeRecorder(20), ReqLogger: logr.Discard(),
	}, cluster
}

func changeDrainReport(t *testing.T, oc *OperatorContext, change func(*haproxyreload.PodStatus)) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := oc.Client.Get(oc.Ctx, types.NamespacedName{Name: haproxyReloadStatusMap, Namespace: "ml"}, cm); err != nil {
		t.Fatal(err)
	}
	var report haproxyreload.PodStatus
	if err := json.Unmarshal([]byte(cm.Data["proxy"]), &report); err != nil {
		t.Fatal(err)
	}
	change(&report)
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	cm.Data["proxy"] = string(raw)
	if err := oc.Client.Update(oc.Ctx, cm); err != nil {
		t.Fatal(err)
	}
}

func TestDynamicHAProxyDrainRequiresFreshCompleteWorkerReports(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*haproxyreload.PodStatus)
		want   metav1.ConditionStatus
	}{
		{"existing connections", func(r *haproxyreload.PodStatus) { r.OldWorkers = 2 }, metav1.ConditionFalse},
		{"observer unavailable", func(r *haproxyreload.PodStatus) { r.ProcessesVerified = false }, metav1.ConditionUnknown},
		{"missing observation time", func(r *haproxyreload.PodStatus) { r.ObservedAt = nil }, metav1.ConditionUnknown},
		{"stale observation", func(r *haproxyreload.PodStatus) { old := time.Now().Add(-time.Minute); r.ObservedAt = &old }, metav1.ConditionUnknown},
		{"future observation", func(r *haproxyreload.PodStatus) { future := time.Now().Add(time.Minute); r.ObservedAt = &future }, metav1.ConditionUnknown},
		{"replacement pod", func(r *haproxyreload.PodStatus) { r.PodUID = "old-uid" }, metav1.ConditionUnknown},
		{"wrong configuration", func(r *haproxyreload.PodStatus) { r.Hash = "previous" }, metav1.ConditionUnknown},
		{"wrong transaction", func(r *haproxyreload.PodStatus) { r.Transaction = "previous" }, metav1.ConditionUnknown},
		{"transaction acknowledgement only", func(r *haproxyreload.PodStatus) { r.Phase = "applied" }, metav1.ConditionUnknown},
		{"no current worker", func(r *haproxyreload.PodStatus) { r.WorkerPID = 0 }, metav1.ConditionUnknown},
		{"negative old workers", func(r *haproxyreload.PodStatus) { r.OldWorkers = -1 }, metav1.ConditionUnknown},
	} {
		for _, requireDrainedWorkers := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/drained-workers=%t", tc.name, requireDrainedWorkers), func(t *testing.T) {
				oc, cluster := newDynamicHAProxyDrainHarness(t)
				changeDrainReport(t, oc, tc.change)
				status, _, message, _ := observeDynamicHAProxyDrain(oc.Ctx, oc.drainReader(), cluster, cluster.Status.HAProxyReload.ConfigurationHash, time.Now(), requireDrainedWorkers)
				want := tc.want
				if !requireDrainedWorkers && want == metav1.ConditionFalse {
					want = metav1.ConditionTrue
				}
				if status != want {
					t.Fatalf("unexpected drain evidence: %s: %s", status, message)
				}
			})
		}
	}
}

func TestDynamicHAProxyDrainWaitsForEveryReplicaAndReload(t *testing.T) {
	for _, extraProxy := range []bool{false, true} {
		oc, cluster := newDynamicHAProxyDrainHarness(t)
		if extraProxy {
			if err := oc.Client.Create(oc.Ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "old-proxy", Namespace: "ml", UID: "old", Labels: getHAProxySelectorLabels(cluster.Name),
			}}); err != nil {
				t.Fatal(err)
			}
		} else {
			cluster.Status.HAProxyReload.Phase = "Pending"
			if err := oc.Client.Status().Update(oc.Ctx, cluster); err != nil {
				t.Fatal(err)
			}
		}

		for _, requireDrainedWorkers := range []bool{false, true} {
			status, _, message, _ := observeDynamicHAProxyDrain(oc.Ctx, oc.drainReader(), cluster, cluster.Status.HAProxyReload.ConfigurationHash, time.Now(), requireDrainedWorkers)
			if status != metav1.ConditionUnknown {
				t.Fatalf("unconfirmed serving replicas must block retirement: %s: %s", status, message)
			}
		}
	}
}

func TestDynamicHAProxyDrainRejectsOldWorkerCountOverflow(t *testing.T) {
	oc, cluster := newDynamicHAProxyDrainHarness(t)
	cluster.Spec.HAProxy.ReplicaCount = 2
	changeDrainReport(t, oc, func(report *haproxyreload.PodStatus) {
		report.OldWorkers = math.MaxInt32
	})
	cm := &corev1.ConfigMap{}
	if err := oc.Client.Get(oc.Ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: haproxyReloadStatusMap}, cm); err != nil {
		t.Fatal(err)
	}
	var report haproxyreload.PodStatus
	if err := json.Unmarshal([]byte(cm.Data["proxy"]), &report); err != nil {
		t.Fatal(err)
	}
	report.PodUID, report.OldWorkers = "second-proxy-uid", 1
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	cm.Data["second-proxy"] = string(raw)
	if err := oc.Client.Update(oc.Ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := oc.Client.Create(oc.Ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "second-proxy", Namespace: cluster.Namespace, UID: "second-proxy-uid",
			Labels: getHAProxySelectorLabels(cluster.Name)},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, requireDrainedWorkers := range []bool{false, true} {
		status, _, message, oldWorkers := observeDynamicHAProxyDrain(oc.Ctx, oc.drainReader(), cluster,
			cluster.Status.HAProxyReload.ConfigurationHash, time.Now(), requireDrainedWorkers)
		if status != metav1.ConditionUnknown || oldWorkers != nil || message != "HAProxy old-worker count exceeds the supported observation range" {
			t.Fatalf("overflow must not produce verified evidence: status=%s count=%v message=%s", status, oldWorkers, message)
		}
	}
}

func TestUnifiedHAProxyDrainRequiresFreshVerifiedProof(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprint("stale=", stale), func(t *testing.T) {
			oc, _ := newDynamicHAProxyDrainHarness(t)
			if stale {
				changeDrainReport(t, oc, func(report *haproxyreload.PodStatus) {
					then := time.Now().Add(-time.Minute)
					report.ObservedAt = &then
				})
			}
			observation, err := oc.observeHAProxyTarget("enode-1", false, true)
			if err != nil || observation.settled() == stale {
				t.Fatalf("observation=%+v error=%v", observation, err)
			}
		})
	}
}

func TestUnifiedHAProxyDrainOptionalWorkerCompletion(t *testing.T) {
	for _, wantRoutable := range []bool{false, true} {
		for _, requireDrainedWorkers := range []bool{false, true} {
			t.Run(fmt.Sprintf("routable=%t/drained-workers=%t", wantRoutable, requireDrainedWorkers), func(t *testing.T) {
				oc, cluster := newDynamicHAProxyDrainHarness(t)
				if wantRoutable {
					*cluster.Spec.MarkLogicGroups[0].Replicas = 2
					if err := oc.Client.Update(oc.Ctx, cluster); err != nil {
						t.Fatal(err)
					}
					config, _, err := generateDynamicDrainHAProxyData(oc.Ctx, oc.drainReader(), cluster)
					if err != nil {
						t.Fatal(err)
					}
					hash := haproxyreload.Hash([]byte(config["haproxy.cfg"]))
					for _, name := range []string{"marklogic-haproxy", haproxyCandidateConfigMap} {
						cm := &corev1.ConfigMap{}
						if err := oc.Client.Get(oc.Ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, cm); err != nil {
							t.Fatal(err)
						}
						if name == "marklogic-haproxy" {
							cm.Data = config
						} else {
							cm.Data["hash"], cm.Data["transaction"] = hash, "restore-enode-1"
						}
						if err := oc.Client.Update(oc.Ctx, cm); err != nil {
							t.Fatal(err)
						}
					}
					cluster.Status.HAProxyReload.ConfigurationHash = hash
					if err := oc.Client.Status().Update(oc.Ctx, cluster); err != nil {
						t.Fatal(err)
					}
					changeDrainReport(t, oc, func(report *haproxyreload.PodStatus) {
						report.Hash, report.Transaction = hash, "restore-enode-1"
					})
				}
				changeDrainReport(t, oc, func(report *haproxyreload.PodStatus) {
					report.OldWorkers = 2
				})
				observation, err := oc.observeHAProxyTarget("enode-1", wantRoutable, requireDrainedWorkers)
				if err != nil || observation.settled() == requireDrainedWorkers {
					t.Fatalf("observation=%+v error=%v", observation, err)
				}
				if !requireDrainedWorkers && (observation.OldWorkers == nil || *observation.OldWorkers != 2) {
					t.Fatalf("verified observation must preserve the actual old-worker count: %+v", observation)
				}
			})
		}
	}
}

func TestUnifiedHAProxyDrainRejectsNonzeroStartOrdinals(t *testing.T) {
	oc, _ := newDynamicHAProxyDrainHarness(t)
	sts := &appsv1.StatefulSet{}
	if err := oc.Client.Get(oc.Ctx, client.ObjectKey{Namespace: oc.MarklogicGroup.Namespace, Name: oc.MarklogicGroup.Spec.Name}, sts); err != nil {
		t.Fatal(err)
	}
	sts.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 5}
	if err := oc.Client.Update(oc.Ctx, sts); err != nil {
		t.Fatal(err)
	}
	observation, err := oc.observeHAProxyTarget("enode-5", false, true)
	if err != nil || observation.settled() {
		t.Fatalf("unsupported routing must fail closed: observation=%+v error=%v", observation, err)
	}
}

func TestUnifiedHAProxyDrainDisabledRoutingRequiresLiveProof(t *testing.T) {
	for _, mode := range []string{"cluster disabled", "cluster config removed", "group disabled"} {
		for _, evidence := range []string{"pending reload", "committed still routes", "verified exclusion", "old workers", "stale report", "terminating proxy", "absent", "deployment can recreate pods", "replicaset can recreate pods", "scaled down controllers"} {
			t.Run(mode+"/"+evidence, func(t *testing.T) {
				oc, cluster := newDynamicHAProxyDrainHarness(t)
				var routedConfig map[string]string
				if evidence == "committed still routes" {
					*cluster.Spec.MarkLogicGroups[0].Replicas = 2
					routedConfig = generateHAProxyConfigMapData(oc.Ctx, cluster)
				}
				switch mode {
				case "cluster disabled":
					cluster.Spec.HAProxy.Enabled = false
				case "cluster config removed":
					cluster.Spec.HAProxy = nil
				case "group disabled":
					cluster.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{Enabled: false}
				}
				cluster.Generation++
				if err := oc.Client.Update(oc.Ctx, cluster); err != nil {
					t.Fatal(err)
				}
				want := marklogicv1.DynamicDrainObservationUnknown
				switch evidence {
				case "terminating proxy":
					pod := &corev1.Pod{}
					if err := oc.Client.Get(oc.Ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "proxy"}, pod); err != nil {
						t.Fatal(err)
					}
					pod.Finalizers = []string{"test"}
					if err := oc.Client.Update(oc.Ctx, pod); err != nil {
						t.Fatal(err)
					}
					if err := oc.Client.Delete(oc.Ctx, pod); err != nil {
						t.Fatal(err)
					}
				case "committed still routes", "verified exclusion", "old workers", "stale report":
					if cluster.Spec.HAProxy == nil {
						break
					}
					config, _, err := generateDynamicDrainHAProxyData(oc.Ctx, oc.drainReader(), cluster)
					if err != nil {
						t.Fatal(err)
					}
					if routedConfig != nil {
						config = routedConfig
					}
					hash := haproxyreload.Hash([]byte(config["haproxy.cfg"]))
					for _, name := range []string{"marklogic-haproxy", haproxyCandidateConfigMap} {
						cm := &corev1.ConfigMap{}
						if err := oc.Client.Get(oc.Ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, cm); err != nil {
							t.Fatal(err)
						}

						if name == "marklogic-haproxy" {
							cm.Data = config
						} else {
							cm.Data["hash"], cm.Data["transaction"] = hash, "disable-routing"
						}
						if err := oc.Client.Update(oc.Ctx, cm); err != nil {
							t.Fatal(err)
						}
					}
					cluster.Status.HAProxyReload.ConfigurationHash = hash
					cluster.Status.HAProxyReload.ObservedGeneration = cluster.Generation
					if err := oc.Client.Status().Update(oc.Ctx, cluster); err != nil {
						t.Fatal(err)
					}
					changeDrainReport(t, oc, func(report *haproxyreload.PodStatus) {
						report.Hash, report.Transaction = hash, "disable-routing"
						if evidence == "old workers" {
							report.OldWorkers = 2
						}
						if evidence == "stale report" {
							then := time.Now().Add(-time.Minute)
							report.ObservedAt = &then
						}
					})
					if evidence == "verified exclusion" {
						want = marklogicv1.DynamicDrainObservationVerified
					}
				case "absent", "deployment can recreate pods", "replicaset can recreate pods", "scaled down controllers":
					if err := oc.Client.Delete(oc.Ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: cluster.Namespace}}); err != nil {
						t.Fatal(err)
					}
					replicas := int32(1)
					if evidence == "scaled down controllers" {
						replicas = 0
					}
					if evidence == "deployment can recreate pods" || evidence == "scaled down controllers" {
						if err := oc.Client.Create(oc.Ctx, &appsv1.Deployment{
							ObjectMeta: metav1.ObjectMeta{Name: "marklogic-haproxy", Namespace: cluster.Namespace},
							Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
						}); err != nil {
							t.Fatal(err)
						}
					}
					if evidence == "replicaset can recreate pods" || evidence == "scaled down controllers" {
						if err := oc.Client.Create(oc.Ctx, &appsv1.ReplicaSet{
							ObjectMeta: metav1.ObjectMeta{Name: "proxy-rs", Namespace: cluster.Namespace, Labels: getHAProxySelectorLabels(cluster.Name)},
							Spec:       appsv1.ReplicaSetSpec{Replicas: &replicas},
						}); err != nil {
							t.Fatal(err)
						}
					}
					if evidence == "absent" || evidence == "scaled down controllers" {
						want = marklogicv1.DynamicDrainObservationNotApplicable
					}
				}
				for _, wantRoutable := range []bool{false, true} {
					for _, requireDrainedWorkers := range []bool{false, true} {
						expected := want
						if evidence == "old workers" && cluster.Spec.HAProxy != nil && !requireDrainedWorkers {
							expected = marklogicv1.DynamicDrainObservationVerified
						}
						observation, err := oc.observeHAProxyTarget("enode-1", wantRoutable, requireDrainedWorkers)
						if err != nil || observation.State != expected {
							t.Fatalf("disabled intent must not bypass live routing proof (routable=%t drained=%t): observation=%+v error=%v want=%s",
								wantRoutable, requireDrainedWorkers, observation, err, expected)
						}
					}
				}
			})
		}
	}
}

func TestUnifiedHAProxyDrainDisabledRoutingSurfacesAbsenceReadErrors(t *testing.T) {
	for _, resource := range []string{"pods", "deployment", "replicasets"} {
		t.Run(resource, func(t *testing.T) {
			oc, cluster := newDynamicHAProxyDrainHarness(t)
			cluster.Spec.HAProxy.Enabled = false
			if err := oc.Client.Update(oc.Ctx, cluster); err != nil {
				t.Fatal(err)
			}
			if err := oc.Client.Delete(oc.Ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: cluster.Namespace}}); err != nil {
				t.Fatal(err)
			}
			base, ok := oc.Client.(client.WithWatch)
			if !ok {
				t.Fatal("expected watch-capable fake client")
			}
			readErr := errors.New("live absence read failed")
			oc.APIReader = interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, deployment := obj.(*appsv1.Deployment); deployment && resource == "deployment" {
						return readErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list.(type) {
					case *corev1.PodList:
						if resource == "pods" {
							return readErr
						}
					case *appsv1.ReplicaSetList:
						if resource == "replicasets" {
							return readErr
						}
					}
					return c.List(ctx, list, opts...)
				},
			})
			oc.Client = fake.NewClientBuilder().WithScheme(oc.Scheme).Build()
			observation, err := oc.observeHAProxyTarget("enode-1", false, true)
			if !errors.Is(err, readErr) || observation.State != marklogicv1.DynamicDrainObservationUnknown {
				t.Fatalf("failed live absence checks must fail closed: observation=%+v error=%v", observation, err)
			}
		})
	}
}

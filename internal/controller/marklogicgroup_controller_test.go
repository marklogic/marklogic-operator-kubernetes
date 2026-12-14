/*
Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/k8sutil"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestDynamicGroupDeletionWatch(t *testing.T) {
	group := &marklogicv1.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "enode", Namespace: "test", Finalizers: []string{"marklogic.progress.com/dynamic-group-cleanup"}},
		Spec:       marklogicv1.MarklogicGroupSpec{IsDynamic: true},
	}
	scheme := runtime.NewScheme()
	if err := marklogicv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(group).Build()
	if err := c.Delete(context.Background(), group.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	deleting := &marklogicv1.MarklogicGroup{}
	if err := c.Get(context.Background(), ctrlclient.ObjectKeyFromObject(group), deleting); err != nil {
		t.Fatal(err)
	}
	if deleting.DeletionTimestamp == nil {
		t.Fatal("expected deletion to wait for the dynamic group finalizer")
	}
	filter := markLogicGroupCreateUpdateDeletePredicate()
	if !filter.Update(event.UpdateEvent{ObjectOld: group, ObjectNew: deleting}) {
		t.Fatal("the start of deletion must enqueue dynamic group cleanup")
	}
	for _, before := range []*marklogicv1.MarklogicGroup{group, deleting} {
		after := before.DeepCopy()
		after.Status.Replicas++
		if filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
			t.Fatal("a status-only update must not enqueue the group, even during deletion")
		}
	}
	static := group.DeepCopy()
	static.Spec.IsDynamic = false
	static.Finalizers = []string{"example.com/external-cleanup"}
	terminating := static.DeepCopy()
	terminating.DeletionTimestamp = deleting.DeletionTimestamp
	if filter.Update(event.UpdateEvent{ObjectOld: static, ObjectNew: terminating}) {
		t.Fatal("a static group does not need dynamic finalizer cleanup")
	}
}

func TestVolumeAttributesClassPVCWatch(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{marklogicv1.AddToScheme, appsv1.AddToScheme, corev1.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	replicaCount := int32(1)
	group := &marklogicv1.MarklogicGroup{ObjectMeta: metav1.ObjectMeta{Name: "my-dnode", Namespace: "vac-test", UID: "group-uid"}}
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: group.Name, Namespace: group.Namespace, UID: "sts-uid", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(group, marklogicv1.GroupVersion.WithKind("MarklogicGroup"))}},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicaCount, Ordinals: &appsv1.StatefulSetOrdinals{Start: 5}, VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "datadir"}}, {ObjectMeta: metav1.ObjectMeta{Name: "logsdir"}}}},
	}
	reconciler := &MarklogicGroupReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(group, statefulSet).Build()}
	for _, test := range []struct {
		name      string
		namespace string
		marker    string
		want      bool
	}{
		{name: "datadir-my-dnode-5", namespace: group.Namespace, want: true},
		{name: "logsdir-my-dnode-5", namespace: group.Namespace, want: true},
		{name: "datadir-my-dnode-6", namespace: group.Namespace},
		{name: "datadir-my-dnode-6", namespace: group.Namespace, marker: string(group.UID), want: true},
		{name: "datadir-my-dnode-4", namespace: group.Namespace, marker: string(group.UID), want: true},
		{name: "datadir-my-dnode-6", namespace: group.Namespace, marker: "foreign-group"},
		{name: "datadir-my-dnode-05", namespace: group.Namespace},
		{name: "external-my-dnode-5", namespace: group.Namespace},
		{name: "datadir-my-dnode-5", namespace: "other-namespace"},
	} {
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: test.name, Namespace: test.namespace, Annotations: map[string]string{k8sutil.PrecreatedPVCGroupUIDIndex: test.marker}}}
		requests := reconciler.pvcToMarklogicGroup(context.Background(), claim)
		if (len(requests) == 1) != test.want {
			t.Fatalf("PVC %s/%s mapped to %+v", test.namespace, test.name, requests)
		}
		if test.want && requests[0].NamespacedName != ctrlclient.ObjectKeyFromObject(group) {
			t.Fatalf("wrong group request: %+v", requests)
		}
	}
	precreated := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "datadir-my-dnode-6", Namespace: group.Namespace, Annotations: map[string]string{k8sutil.PrecreatedPVCGroupUIDIndex: string(group.UID)}}}
	if err := reconciler.Create(context.Background(), precreated); err != nil {
		t.Fatal(err)
	}
	unrelatedPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "external-consumer", Namespace: group.Namespace}, Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: precreated.Name}}}}}}
	if requests := reconciler.podToMarklogicGroup(context.Background(), unrelatedPod); len(requests) != 1 || requests[0].NamespacedName != ctrlclient.ObjectKeyFromObject(group) {
		t.Fatalf("external Pod references must enqueue the storage-owning group: %+v", requests)
	}
	pending := &corev1.PersistentVolumeClaim{Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending}}
	bound := pending.DeepCopy()
	bound.Status.Phase = corev1.ClaimBound
	if !markLogicGroupCreateUpdateDeletePredicate().Update(event.UpdateEvent{ObjectOld: pending, ObjectNew: bound}) {
		t.Fatal("PVC status-only binding events must trigger reconciliation")
	}
}

const (
	Name      = "dnode"
	Namespace = "testns"
	maxSkew   = int32(2)

	timeout  = time.Second * 20
	duration = time.Second * 10
	interval = time.Millisecond * 250

	imageName = "progressofficial/marklogic-db:12.1.0-ubi9-rootless-2.3.1"
)

var replicas = int32(2)
var fsGroup = int64(2)
var fsGroupChangePolicy = corev1.FSGroupChangeOnRootMismatch
var runAsUser = int64(1000)
var runAsNonRoot bool = true
var allowPrivilegeEscalation bool = false
var typeNamespaceName = types.NamespacedName{Name: Name, Namespace: Namespace}

const resourceCpuValue = int64(1)
const resourceMemoryValue = int64(268435456)

// 100Mi
const resourceHugepageValue = int64(104857600)

var svcName = Name + "-cluster"
var typeNamespaceNameSvc = types.NamespacedName{Name: svcName, Namespace: Namespace}
var netPolicyName = Name
var typeNsNameNetPolicy = types.NamespacedName{Name: netPolicyName, Namespace: Namespace}

const fluentBitImage = "fluent/fluent-bit:5.1.0"

var groupConfig = &marklogicv1.GroupConfig{
	Name:          "dnode",
	EnableXdqpSsl: ptr.To(true),
}

var hugePages = marklogicv1.HugePages{
	Enabled:   true,
	MountPath: "/dev/hugepages",
}

var _ = Describe("MarkLogicGroup controller", func() {
	Context("When creating an MarklogicGroup", func() {
		ctx := context.Background()
		It("Should retain additional claim template metadata through API-server admission", func() {
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vac-template-metadata"}}
			Expect(k8sClient.Create(ctx, namespace)).Should(Succeed())
			count := int32(1)
			claims := []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "logs", Labels: map[string]string{"purpose": "audit"}, Annotations: map[string]string{"storage-test": "preserved"}},
				Spec:       corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}}},
			}}
			group := &marklogicv1.MarklogicGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "metadata-test", Namespace: namespace.Name},
				Spec: marklogicv1.MarklogicGroupSpec{Name: "metadata-test", Image: imageName, Replicas: &count, GroupConfig: groupConfig,
					HugePages: &marklogicv1.HugePages{}, LogCollection: &marklogicv1.LogCollection{}, AdditionalVolumeClaimTemplates: &claims,
					AdditionalVolumeMounts: &[]corev1.VolumeMount{{Name: "logs", MountPath: "/var/log/custom"}}},
			}
			Expect(k8sClient.Create(ctx, group)).Should(Succeed())
			stored := &marklogicv1.MarklogicGroup{}
			Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(group), stored)).Should(Succeed())
			Expect(stored.Spec.AdditionalVolumeClaimTemplates).ShouldNot(BeNil())
			Expect(*stored.Spec.AdditionalVolumeClaimTemplates).Should(HaveLen(1))
			claim := (*stored.Spec.AdditionalVolumeClaimTemplates)[0]
			Expect(claim.Name).Should(Equal("logs"))
			Expect(claim.Labels).Should(HaveKeyWithValue("purpose", "audit"))
			Expect(claim.Annotations).Should(HaveKeyWithValue("storage-test", "preserved"))
		})

		It("Should create a MarklogicGroup CR, StatefulSet and Service", func() {
			// Create the namespace
			ns := corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: Namespace},
			}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())

			// Declaring the Marklogic Group object and create CR
			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta: metav1.TypeMeta{
					Kind:       "MarklogicGroup",
					APIVersion: "marklogic.progress.com/v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      Name,
					Namespace: Namespace,
				},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:                  &replicas,
					Name:                      Name,
					Image:                     imageName,
					ReadinessProbe:            marklogicv1.ContainerProbe{Enabled: true},
					GroupConfig:               groupConfig,
					EnableConverters:          true,
					HugePages:                 &hugePages,
					UpdateStrategy:            "OnDelete",
					Resources:                 &corev1.ResourceRequirements{Requests: corev1.ResourceList{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("256Mi"), "hugepages-2Mi": resource.MustParse("100Mi")}, Limits: corev1.ResourceList{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("256Mi"), "hugepages-2Mi": resource.MustParse("100Mi")}},
					PriorityClassName:         "high-priority",
					ClusterDomain:             "cluster.local",
					TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{MaxSkew: 2, TopologyKey: "kubernetes.io/hostname", WhenUnsatisfiable: corev1.ScheduleAnyway}},
					Affinity:                  &corev1.Affinity{PodAffinity: &corev1.PodAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: "kubernetes.io/hostname"}, Weight: 100}}}},
					PodSecurityContext: &corev1.PodSecurityContext{
						FSGroup:             &fsGroup,
						FSGroupChangePolicy: &fsGroupChangePolicy,
					},
					ContainerSecurityContext: &corev1.SecurityContext{
						RunAsUser:                &runAsUser,
						RunAsNonRoot:             &runAsNonRoot,
						AllowPrivilegeEscalation: &allowPrivilegeEscalation,
					},
					LogCollection: &marklogicv1.LogCollection{Enabled: true, Image: "fluent/fluent-bit:5.1.0", Files: marklogicv1.LogFilesConfig{ErrorLogs: true, AccessLogs: true, RequestLogs: true, CrashLogs: true, AuditLogs: true}, Outputs: "stdout"},
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())

			// Validating if CR is created successfully
			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, typeNamespaceName, createdCR)
				return err == nil
			}, timeout, interval).Should(BeTrue())
			Expect(createdCR.Spec.Image).Should(Equal(imageName))
			Expect(createdCR.Spec.Replicas).Should(Equal(&replicas))
			Expect(createdCR.Name).Should(Equal(Name))
			Expect(createdCR.Spec.GroupConfig).Should(Equal(groupConfig))
			Expect(createdCR.Spec.EnableConverters).Should(Equal(true))
			Expect(createdCR.Spec.HugePages.Enabled).Should(Equal(true))
			Expect(createdCR.Spec.HugePages.MountPath).Should(Equal("/dev/hugepages"))
			Expect(createdCR.Spec.Resources.Limits.Cpu().Value()).Should(Equal(resourceCpuValue))
			Expect(createdCR.Spec.Resources.Limits.Memory().Value()).Should(Equal(resourceMemoryValue))
			hugepagesLimit := createdCR.Spec.Resources.Limits["hugepages-2Mi"]
			Expect(hugepagesLimit.Value()).Should(Equal(resourceHugepageValue))
			Expect(createdCR.Spec.Resources.Requests.Cpu().Value()).Should(Equal(resourceCpuValue))
			Expect(createdCR.Spec.Resources.Requests.Memory().Value()).Should(Equal(resourceMemoryValue))
			hugepagesRequest := createdCR.Spec.Resources.Requests["hugepages-2Mi"]
			Expect(hugepagesRequest.Value()).Should(Equal(resourceHugepageValue))
			Expect(createdCR.Spec.UpdateStrategy).Should(Equal(appsv1.OnDeleteStatefulSetStrategyType))
			Expect(createdCR.Spec.PriorityClassName).Should(Equal("high-priority"))
			Expect(createdCR.Spec.ClusterDomain).Should(Equal("cluster.local"))
			Expect(createdCR.Spec.TopologySpreadConstraints[0].MaxSkew).Should(Equal(int32(2)))
			Expect(createdCR.Spec.TopologySpreadConstraints[0].TopologyKey).Should(Equal("kubernetes.io/hostname"))
			Expect(createdCR.Spec.TopologySpreadConstraints[0].WhenUnsatisfiable).Should(Equal(corev1.ScheduleAnyway))
			Expect(createdCR.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Weight).Should(Equal(int32(100)))
			Expect(createdCR.Spec.PodSecurityContext.FSGroup).Should(Equal(&fsGroup))
			Expect(*createdCR.Spec.PodSecurityContext.FSGroupChangePolicy).Should(Equal(corev1.FSGroupChangeOnRootMismatch))
			Expect(*createdCR.Spec.ContainerSecurityContext.RunAsUser).Should(Equal(int64(1000)))
			Expect(createdCR.Spec.ContainerSecurityContext.RunAsNonRoot).Should(Equal(&runAsNonRoot))
			Expect(createdCR.Spec.ContainerSecurityContext.AllowPrivilegeEscalation).Should(Equal(&allowPrivilegeEscalation))
			Expect(createdCR.Spec.LogCollection.Enabled).Should(Equal(true))
			Expect(createdCR.Spec.LogCollection.Image).Should(Equal(fluentBitImage))

			// Validating if StatefulSet is created successfully
			sts := &appsv1.StatefulSet{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, typeNamespaceName, sts)
				return err == nil
			}, timeout, interval).Should(BeTrue())
			Expect(sts.Spec.Template.Spec.Containers[0].Image).Should(Equal(imageName))
			Expect(sts.Spec.Template.Spec.Containers[1].Image).Should(Equal(fluentBitImage))
			Expect(sts.Spec.Replicas).Should(Equal(&replicas))
			Expect(sts.Name).Should(Equal(Name))
			Expect(sts.Spec.PodManagementPolicy).Should(Equal(appsv1.ParallelPodManagement))
			Expect(sts.Spec.Selector.MatchLabels["app.kubernetes.io/component"]).Should(Equal("database"))
			Expect(sts.Spec.Template.Labels["app.kubernetes.io/component"]).Should(Equal("database"))
			staticReadinessProbe := sts.Spec.Template.Spec.Containers[0].ReadinessProbe
			Expect(staticReadinessProbe).ShouldNot(BeNil())
			Expect(staticReadinessProbe.Exec).ShouldNot(BeNil())
			Expect(staticReadinessProbe.TCPSocket).Should(BeNil())
			Expect(findEnvVar(sts.Spec.Template.Spec.Containers[0].Env, "MARKLOGIC_DYNAMIC_HOST")).Should(BeNil())

			// Validating if headless Service is created successfully
			createdSrv := &corev1.Service{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, typeNamespaceName, createdSrv)
				return err == nil
			}, timeout, interval).Should(BeTrue())
			Expect(createdSrv.Spec.Ports[0].TargetPort).Should(Equal(intstr.FromInt(int(7997))))
			Expect(createdSrv.Spec.Selector["app.kubernetes.io/component"]).Should(Equal("database"))
			Expect(createdSrv.Labels["app.kubernetes.io/component"]).Should(Equal("database"))

			// Validating if Service is created successfully
			createdClusterSrv := &corev1.Service{}
			svcName := sts.Name + "-cluster"
			Eventually(func() bool {
				err := k8sClient.Get(ctx, typeNamespaceNameSvc, createdClusterSrv)
				return err == nil
			}, timeout, interval).Should(BeTrue())
			Expect(createdClusterSrv.Name).Should(Equal(svcName))
			Expect(createdClusterSrv.Spec.Type).Should(Equal(corev1.ServiceTypeClusterIP))
			Expect(createdClusterSrv.Spec.Selector["app.kubernetes.io/component"]).Should(Equal("database"))
			Expect(createdClusterSrv.Labels["app.kubernetes.io/component"]).Should(Equal("database"))

		})

		It("Should render dynamic group StatefulSet and Services with dynamic-host identity", func() {
			dynamicNamespace := "testns-dynamic"
			dynamicName := "dynamic-group"
			dynamicTypeNamespaceName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}
			dynamicClusterServiceName := dynamicName + "-cluster"
			dynamicClusterServiceNsName := types.NamespacedName{Name: dynamicClusterServiceName, Namespace: dynamicNamespace}

			ns := corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace},
			}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())

			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta: metav1.TypeMeta{
					Kind:       "MarklogicGroup",
					APIVersion: "marklogic.progress.com/v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      dynamicName,
					Namespace: dynamicNamespace,
				},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:       &replicas,
					Name:           dynamicName,
					Image:          imageName,
					ReadinessProbe: marklogicv1.ContainerProbe{Enabled: true},
					ClusterDomain:  "cluster.local",
					GroupConfig:    groupConfig,
					IsDynamic:      true,
					UpdateStrategy: appsv1.RollingUpdateStatefulSetStrategyType,
					Service:        marklogicv1.Service{Type: corev1.ServiceTypeClusterIP},
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())

			dynamicSts := &appsv1.StatefulSet{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicTypeNamespaceName, dynamicSts)
				return err == nil
			}, timeout, interval).Should(BeTrue())
			Expect(dynamicSts.Spec.Selector.MatchLabels["app.kubernetes.io/component"]).Should(Equal("dynamic-host"))
			Expect(dynamicSts.Spec.Template.Labels["app.kubernetes.io/component"]).Should(Equal("dynamic-host"))
			dynamicReadinessProbe := dynamicSts.Spec.Template.Spec.Containers[0].ReadinessProbe
			Expect(dynamicReadinessProbe).ShouldNot(BeNil())
			Expect(dynamicReadinessProbe.TCPSocket).ShouldNot(BeNil())
			Expect(dynamicReadinessProbe.Exec).Should(BeNil())
			Expect(dynamicReadinessProbe.TCPSocket.Port.IntVal).Should(Equal(int32(8001)))
			dynamicEnv := findEnvVar(dynamicSts.Spec.Template.Spec.Containers[0].Env, "MARKLOGIC_DYNAMIC_HOST")
			Expect(dynamicEnv).ShouldNot(BeNil())
			Expect(dynamicEnv.Value).Should(Equal("true"))

			dynamicHeadlessService := &corev1.Service{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicTypeNamespaceName, dynamicHeadlessService)
				return err == nil
			}, timeout, interval).Should(BeTrue())
			Expect(dynamicHeadlessService.Spec.Selector["app.kubernetes.io/component"]).Should(Equal("dynamic-host"))
			Expect(dynamicHeadlessService.Labels["app.kubernetes.io/component"]).Should(Equal("dynamic-host"))

			dynamicClusterService := &corev1.Service{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicClusterServiceNsName, dynamicClusterService)
				return err == nil
			}, timeout, interval).Should(BeTrue())
			Expect(dynamicClusterService.Spec.Selector["app.kubernetes.io/component"]).Should(Equal("dynamic-host"))
			Expect(dynamicClusterService.Labels["app.kubernetes.io/component"]).Should(Equal("dynamic-host"))
		})

		It("Should keep static groups on static reconcile path", func() {
			staticNamespace := "testns-static-branch"
			staticName := "static-branch-group"
			staticNsName := types.NamespacedName{Name: staticName, Namespace: staticNamespace}

			factoryCallCount := 0
			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				if strings.Contains(opts.Host, staticName) {
					factoryCallCount++
				}
				return &fakeDynamicManagementClient{}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: staticNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())

			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: staticName, Namespace: staticNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas: &replicas,
					Name:     staticName,
					Image:    imageName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())

			sts := &appsv1.StatefulSet{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, staticNsName, sts)
				return err == nil
			}, timeout, interval).Should(BeTrue())
			Expect(factoryCallCount).Should(Equal(0))
		})

		It("Should transition dynamic group to degraded when bootstrap is not ready", func() {
			dynamicNamespace := "testns-dynamic-bootstrap-degraded"
			dynamicName := "dynamic-bootstrap-degraded"
			clusterName := "cluster-bootstrap-degraded"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			behavior := &fakeDynamicManagementBehavior{listHostsErr: errors.New("connection refused")}
			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &replicas,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicEval", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				return createdCR.Status.Dynamic.Phase == "Degraded" && createdCR.Status.Dynamic.Reason == "BootstrapNotReady"
			}, timeout, interval).Should(BeTrue())
		})

		It("Should transition dynamic group to failed for unsupported bootstrap version", func() {
			dynamicNamespace := "testns-dynamic-version-failed"
			dynamicName := "dynamic-version-failed"
			clusterName := "cluster-version-failed"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "11.0-1"}}}
			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &replicas,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicEval", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				return createdCR.Status.Dynamic.Phase == "Failed" && createdCR.Status.Dynamic.Reason == "InvalidConfiguration"
			}, timeout, interval).Should(BeTrue())
		})

		It("Should fail early when dynamic tokenDuration is invalid", func() {
			dynamicNamespace := "testns-dynamic-invalid-token-duration"
			dynamicName := "dynamic-invalid-token-duration"
			clusterName := "cluster-invalid-token-duration"
			adminSecretName := clusterName + "-admin"

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			tokenHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-0"}}
			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, tokenHostCalls: &tokenHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &oneReplica,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicInvalidTokenDuration", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					Dynamic:       &marklogicv1.DynamicGroupConfig{TokenDuration: "not-a-duration"},
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			err := k8sClient.Create(ctx, mlGroup)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("tokenDuration"))

			Consistently(func() int {
				callsMu.Lock()
				defer callsMu.Unlock()
				return len(tokenHostCalls)
			}, duration, interval).Should(Equal(0))
		})

		It("Should configure dynamic group and record management call order", func() {
			dynamicNamespace := "testns-dynamic-configured"
			dynamicName := "dynamic-configured"
			clusterName := "cluster-configured"
			adminSecretName := clusterName + "-admin"
			dynamicSecretName := clusterName + "-manage-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}
			zeroReplicas := int32(0)

			calls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{
				hosts:     []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}},
				groupInfo: mlmanage.GroupInfo{Exists: false},
			}
			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, calls: &calls, callsMu: callsMu}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &zeroReplicas,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicEval", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				return createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.DynamicHostsEnabled && createdCR.Status.Dynamic.Configured
			}, timeout, interval).Should(BeTrue())

			dynamicSecret := &corev1.Secret{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: dynamicSecretName, Namespace: dynamicNamespace}, dynamicSecret)
				return err == nil
			}, timeout, interval).Should(BeTrue())

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				expected := []string{"ListHostsStatus", "EnsureManageAdminUser", "GetGroup", "CreateGroup", "EnableDynamicHosts", "EnableAdminAPITokenAuthentication", "ListGroupHosts"}
				return hasOrderedSubsequence(calls, expected)
			}, timeout, interval).Should(BeTrue())
		})

		It("Should reconcile shared dynamic secret ownership to cluster owner", func() {
			dynamicNamespace := "testns-dynamic-secret-owner"
			dynamicName := "dynamic-secret-owner"
			clusterName := "cluster-secret-owner"
			adminSecretName := clusterName + "-admin"
			dynamicSecretName := clusterName + "-manage-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}
			zeroReplicas := int32(0)

			behavior := &fakeDynamicManagementBehavior{
				hosts:     []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}},
				groupInfo: mlmanage.GroupInfo{Exists: false},
			}
			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &sync.Mutex{}}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			groupController := true
			legacyOwnerRef := metav1.OwnerReference{APIVersion: "marklogic.progress.com/v1", Kind: "MarklogicGroup", Name: "legacy-owner-group", UID: types.UID("legacy-owner-group-uid"), Controller: &groupController}
			legacyDynamicSecret := &corev1.Secret{
				TypeMeta: metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{
					Name:            dynamicSecretName,
					Namespace:       dynamicNamespace,
					OwnerReferences: []metav1.OwnerReference{legacyOwnerRef},
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{"username": []byte(clusterName + "-manage-admin"), "password": []byte("legacy-password")},
			}
			Expect(k8sClient.Create(ctx, legacyDynamicSecret)).Should(Succeed())

			parent := &marklogicv1.MarklogicCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: dynamicNamespace},
				Spec:       marklogicv1.MarklogicClusterSpec{Image: imageName, Auth: &marklogicv1.AdminAuth{SecretName: &adminSecretName}, MarkLogicGroups: []*marklogicv1.MarklogicGroups{{Name: "bootstrap", IsBootstrap: true, Replicas: ptr.To(int32(1)), GroupConfig: &marklogicv1.GroupConfig{Name: "Default"}}}},
			}
			Expect(k8sClient.Create(ctx, parent)).Should(Succeed())
			clusterOwnerRef := *metav1.NewControllerRef(parent, marklogicv1.GroupVersion.WithKind("MarklogicCluster"))
			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{
					Name:            dynamicName,
					Namespace:       dynamicNamespace,
					OwnerReferences: []metav1.OwnerReference{clusterOwnerRef},
				},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &zeroReplicas,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicOwnerRef", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap." + dynamicNamespace + ".svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				return createdCR.Status.Dynamic.Configured && createdCR.Status.Dynamic.DynamicHostsEnabled
			}, timeout, interval).Should(BeTrue())

			reconciledSecret := &corev1.Secret{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: dynamicSecretName, Namespace: dynamicNamespace}, reconciledSecret)
				if err != nil {
					return false
				}
				hasClusterOwner := false
				hasGroupOwner := false
				for _, ownerRef := range reconciledSecret.OwnerReferences {
					if ownerRef.Kind == "MarklogicCluster" && ownerRef.Name == clusterName && ownerRef.UID == parent.UID {
						hasClusterOwner = true
					}
					if ownerRef.Kind == "MarklogicGroup" {
						hasGroupOwner = true
					}
				}
				return hasClusterOwner && !hasGroupOwner
			}, timeout, interval).Should(BeTrue())
		})

		It("Should sequentially join local-ready dynamic pods and persist host IDs", func() {
			dynamicNamespace := "testns-dynamic-join-seq"
			dynamicName := "dynamic-join-seq"
			clusterName := "cluster-join-seq"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			host1 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-1")
			tokenHostCalls := []string{}
			calls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{
				hosts:              []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}},
				groupInfo:          mlmanage.GroupInfo{Exists: false},
				autoRegisterOnJoin: true,
				hostIDsByHost: map[string]string{
					host0: "host-id-0",
					host1: "host-id-1",
				},
			}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, calls: &calls, callsMu: callsMu, tokenHostCalls: &tokenHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &replicas,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicJoinSeq", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())

			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-1")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				return createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.ReadyReplicas == 2 && createdCR.Status.Dynamic.DesiredReplicas == 2
			}, timeout, interval).Should(BeTrue())

			dynamicReadyCondition := findCondition(createdCR.Status.Conditions, "DynamicHostsReady")
			Expect(dynamicReadyCondition).ShouldNot(BeNil())
			Expect(dynamicReadyCondition.Status).Should(Equal(metav1.ConditionTrue))
			Expect(dynamicReadyCondition.Reason).Should(Equal("DynamicHostsReady"))

			hostStates := map[string]marklogicv1.DynamicHostStatus{}
			for _, host := range createdCR.Status.Dynamic.Hosts {
				hostStates[host.PodName] = host
			}
			Expect(hostStates[dynamicName+"-0"].State).Should(Equal("joined"))
			Expect(hostStates[dynamicName+"-0"].HostID).Should(Equal("host-id-0"))
			Expect(hostStates[dynamicName+"-1"].State).Should(Equal("joined"))
			Expect(hostStates[dynamicName+"-1"].HostID).Should(Equal("host-id-1"))

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				if len(tokenHostCalls) < 2 {
					return false
				}
				return tokenHostCalls[0] == host0 && tokenHostCalls[1] == host1
			}, timeout, interval).Should(BeTrue())
		})

		It("Should retry transient token request failures and eventually join", func() {
			joinFlowTimeout := 35 * time.Second
			dynamicNamespace := "testns-dynamic-token-retry"
			dynamicName := "dynamic-token-retry"
			clusterName := "cluster-token-retry"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			tokenHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{
				hosts:                         []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}},
				groupInfo:                     mlmanage.GroupInfo{Exists: false},
				autoRegisterOnJoin:            true,
				hostIDsByHost:                 map[string]string{host0: "host-id-0"},
				requestTokenFailuresRemaining: map[string]int{host0: 1},
				requestTokenErr:               errors.New("connection refused"),
			}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, tokenHostCalls: &tokenHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &oneReplica,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicTokenRetry", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				return createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.ReadyReplicas == 1
			}, joinFlowTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				return len(tokenHostCalls) >= 2
			}, joinFlowTimeout, interval).Should(BeTrue())
		})

		It("Should mark dynamic group failed on permanent token auth failure", func() {
			dynamicNamespace := "testns-dynamic-token-auth-failed"
			dynamicName := "dynamic-token-auth-failed"
			clusterName := "cluster-token-auth-failed"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			behavior := &fakeDynamicManagementBehavior{
				hosts:                 []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}},
				groupInfo:             mlmanage.GroupInfo{Exists: false},
				requestTokenErrByHost: map[string]error{host0: errors.New("status 401 unauthorized")},
			}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &sync.Mutex{}}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &oneReplica,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicTokenAuthFail", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				if createdCR.Status.Dynamic.Phase != "Failed" || createdCR.Status.Dynamic.Reason != "JoinFailed" {
					return false
				}
				if len(createdCR.Status.Dynamic.Hosts) == 0 {
					return false
				}
				return createdCR.Status.Dynamic.Hosts[0].State == "failed"
			}, timeout, interval).Should(BeTrue())
		})

		It("Should keep partially joined group degraded when one host exhausts retries", func() {
			joinFlowTimeout := 35 * time.Second
			dynamicNamespace := "testns-dynamic-partial-join"
			dynamicName := "dynamic-partial-join"
			clusterName := "cluster-partial-join"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			host1 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-1")
			behavior := &fakeDynamicManagementBehavior{
				hosts:              []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}},
				groupInfo:          mlmanage.GroupInfo{Exists: false},
				autoRegisterOnJoin: true,
				hostIDsByHost:      map[string]string{host0: "host-id-0", host1: "host-id-1"},
				joinErrByHost:      map[string]error{host1: errors.New("connection refused")},
			}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &sync.Mutex{}}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace},
				Data:       map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")},
			}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			mlGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &replicas,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicPartialJoin", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, mlGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-1")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				if createdCR.Status.Dynamic.Phase != "Degraded" {
					return false
				}
				hostStates := map[string]marklogicv1.DynamicHostStatus{}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					hostStates[host.PodName] = host
				}
				return createdCR.Status.Dynamic.ReadyReplicas == 1 && hostStates[dynamicName+"-0"].State == "joined" && hostStates[dynamicName+"-1"].State == "failed"
			}, joinFlowTimeout, interval).Should(BeTrue())
		})

		It("Should add dynamic cleanup finalizers only for dynamic groups", func() {
			cleanupTimeout := 35 * time.Second
			dynamicNamespace := "testns-dynamic-finalizers"
			dynamicName := "dynamic-finalizers"
			clusterName := "cluster-finalizers"
			adminSecretName := clusterName + "-admin"

			behavior := &fakeDynamicManagementBehavior{
				hosts:              []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}},
				groupInfo:          mlmanage.GroupInfo{Exists: false},
				autoRegisterOnJoin: true,
				hostIDsByHost:      map[string]string{dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0"): "host-id-0"},
			}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &sync.Mutex{}}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			dynamicNS := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &dynamicNS)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec: marklogicv1.MarklogicGroupSpec{
					Replicas:      &oneReplica,
					Name:          dynamicName,
					Image:         imageName,
					ClusterDomain: "cluster.local",
					GroupConfig:   &marklogicv1.GroupConfig{Name: "DynamicFinalizers", EnableXdqpSsl: ptr.To(true)},
					IsDynamic:     true,
					BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local",
					SecretName:    adminSecretName,
				},
			}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			Eventually(func() bool {
				current := &marklogicv1.MarklogicGroup{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}, current)
				if err != nil {
					return false
				}
				return containsString(current.Finalizers, "marklogic.progress.com/dynamic-group-cleanup")
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: dynamicName + "-0", Namespace: dynamicNamespace}, pod)
				if err != nil {
					return false
				}
				return containsString(pod.Finalizers, "marklogic.progress.com/dynamic-host-cleanup")
			}, cleanupTimeout, interval).Should(BeTrue())

			staticNamespace := "testns-static-finalizers"
			staticName := "static-finalizers"
			staticNS := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: staticNamespace}}
			Expect(k8sClient.Create(ctx, &staticNS)).Should(Succeed())

			staticGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: staticName, Namespace: staticNamespace},
				Spec:       marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: staticName, Image: imageName},
			}
			Expect(k8sClient.Create(ctx, staticGroup)).Should(Succeed())

			createReadyStaticPod(ctx, staticNamespace, staticName, staticName+"-0")

			Consistently(func() bool {
				current := &marklogicv1.MarklogicGroup{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: staticName, Namespace: staticNamespace}, current)
				if err != nil {
					return false
				}
				return !containsString(current.Finalizers, "marklogic.progress.com/dynamic-group-cleanup")
			}, 2*time.Second, interval).Should(BeTrue())

			Consistently(func() bool {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: staticName + "-0", Namespace: staticNamespace}, pod)
				if err != nil {
					return false
				}
				return !containsString(pod.Finalizers, "marklogic.progress.com/dynamic-host-cleanup")
			}, 2*time.Second, interval).Should(BeTrue())
		})

		It("Should mark dynamic group degraded when pod startup exceeds local readiness timeout", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-pod-startup-timeout"
			dynamicName := "dynamic-pod-startup-timeout"
			clusterName := "cluster-pod-startup-timeout"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			var callsMu sync.Mutex
			tokenHostCalls := []string{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-0"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &callsMu, tokenHostCalls: &tokenHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			originalStartupTimeout := k8sutil.DynamicPodStartupTimeout
			k8sutil.DynamicPodStartupTimeout = 1 * time.Second
			defer func() { k8sutil.DynamicPodStartupTimeout = originalStartupTimeout }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec:       marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: "DynamicPodStartupTimeout", EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName},
			}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createUnreadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				if createdCR.Status.Dynamic.Phase != "Degraded" || createdCR.Status.Dynamic.Reason != "PodStartupTimeout" {
					return false
				}
				dynamicReadyCondition := findCondition(createdCR.Status.Conditions, "DynamicHostsReady")
				if dynamicReadyCondition == nil || dynamicReadyCondition.Status != metav1.ConditionFalse || dynamicReadyCondition.Reason != "PodStartupTimeout" {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return host.State == "failed" && strings.Contains(host.Message, "pod did not reach local readiness before startup timeout")
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			countHostTokenCalls := func(host string) int {
				callsMu.Lock()
				defer callsMu.Unlock()
				count := 0
				for _, seen := range tokenHostCalls {
					if seen == host {
						count++
					}
				}
				return count
			}

			Consistently(func() int {
				return countHostTokenCalls(host0)
			}, 2*time.Second, interval).Should(Equal(0))

			Eventually(func() bool {
				events := &corev1.EventList{}
				if err := k8sClient.List(ctx, events, ctrlclient.InNamespace(dynamicNamespace)); err != nil {
					return false
				}
				for _, event := range events.Items {
					if event.InvolvedObject.Kind == "MarklogicGroup" && event.InvolvedObject.Name == dynamicName && event.Reason == "PodStartupTimeout" && event.Type == corev1.EventTypeWarning {
						return true
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())
		})

		DescribeTable("Should handle busy EmptyDir-backed scale-in through the scale endpoint", func(externalDeletion bool) {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-scale-down-emptydir"
			dynamicName := "dynamic-scale-down-emptydir"
			clusterName := "cluster-scale-down-emptydir"
			if externalDeletion {
				dynamicNamespace += "-external"
				dynamicName += "-external"
				clusterName += "-external"
			}
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			host1 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-1")
			removeHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{
				hosts:              []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}},
				groupInfo:          mlmanage.GroupInfo{Exists: false},
				autoRegisterOnJoin: true,
				busyHosts:          map[string]bool{host1: true},
				hostIDsByHost:      map[string]string{host0: "host-id-0", host1: "host-id-1"},
			}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, removeHostCalls: &removeHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			twoReplicas := int32(2)
			dynamicGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec:       marklogicv1.MarklogicGroupSpec{Replicas: &twoReplicas, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: "DynamicScaleDownEmptyDir", EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, Dynamic: &marklogicv1.DynamicGroupConfig{Autoscaling: &marklogicv1.DynamicAutoscalingConfig{Enabled: true}}, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName},
			}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-1")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.ReadyReplicas == 2
			}, cleanupTimeout, interval).Should(BeTrue())

			livePod := bindDynamicPodToStatefulSet(ctx, dynamicNamespace, dynamicName, dynamicName+"-1")
			Expect(k8sClient.Get(ctx, dynamicNsName, createdCR)).Should(Succeed())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, dynamicNsName, sts)).Should(Succeed())
			sts.Status.Replicas = 2
			Expect(k8sClient.Status().Update(ctx, sts)).Should(Succeed())
			scale := &autoscalingv1.Scale{}
			Eventually(func() bool {
				err := k8sClient.SubResource("scale").Get(ctx, createdCR, scale)
				return err == nil && scale.Spec.Replicas == 2 && scale.Status.Replicas == 2 && scale.Status.Selector != ""
			}, cleanupTimeout, interval).Should(BeTrue())
			Eventually(func() error {
				if err := k8sClient.SubResource("scale").Get(ctx, createdCR, scale); err != nil {
					return err
				}
				scale.Spec.Replicas = 1
				return k8sClient.SubResource("scale").Update(ctx, createdCR, ctrlclient.WithSubResourceBody(scale))
			}, cleanupTimeout, interval).Should(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.Drain != nil &&
					createdCR.Status.Dynamic.Drain.Phase == marklogicv1.DynamicDrainPhaseWaitingForWork
			}, cleanupTimeout, interval).Should(BeTrue())
			Expect(k8sClient.SubResource("scale").Get(ctx, createdCR, scale)).Should(Succeed())
			Expect(scale.Spec.Replicas).Should(Equal(int32(1)))
			Expect(scale.Status.Replicas).Should(Equal(int32(2)))
			Expect(k8sClient.Get(ctx, dynamicNsName, sts)).Should(Succeed())
			Expect(*sts.Spec.Replicas).Should(Equal(int32(2)))
			callsMu.Lock()
			removeCount := len(removeHostCalls)
			callsMu.Unlock()
			Expect(removeCount).Should(BeZero())
			if externalDeletion {
				Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(livePod), livePod)).Should(Succeed())
				Expect(livePod.Finalizers).Should(ContainElement("marklogic.progress.com/dynamic-host-cleanup"))
				Expect(k8sClient.Delete(ctx, livePod)).Should(Succeed())
			} else {
				behavior.mu.Lock()
				behavior.busyHosts[host1] = false
				behavior.mu.Unlock()
			}

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				for _, hostID := range removeHostCalls {
					if hostID == "host-id-1" {
						return true
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			if externalDeletion {
				Eventually(func() bool {
					err := k8sClient.Get(ctx, dynamicNsName, createdCR)
					return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.Drain != nil &&
						createdCR.Status.Dynamic.Drain.Phase == marklogicv1.DynamicDrainPhaseCompleted
				}, cleanupTimeout, interval).Should(BeTrue())
				drain := createdCR.Status.Dynamic.Drain
				Expect(drain.UnplannedTermination).Should(BeTrue())
				Expect(drain.Reason).Should(Equal("DynamicDrainUnplannedTermination"))
				Expect(drain.Checkpoint.DrainVerifiedAt).Should(BeNil())
				Expect(findCondition(createdCR.Status.Conditions, "DynamicDrainReady").Status).Should(Equal(metav1.ConditionFalse))
				Expect(k8sClient.Get(ctx, dynamicNsName, sts)).Should(Succeed())
				Expect(*sts.Spec.Replicas).Should(Equal(int32(1)))
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(livePod), &corev1.Pod{}))).Should(BeTrue())
				callsMu.Lock()
				removeCount = len(removeHostCalls)
				callsMu.Unlock()
				Expect(removeCount).Should(Equal(1))
			} else {
				deleteDynamicPodAfterScaleDown(ctx, livePod, 1)
			}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-1" {
						return false
					}
				}
				return true
			}, cleanupTimeout, interval).Should(BeTrue())
		},
			Entry("with planned deletion after work completes", false),
			Entry("with external deletion while work is busy", true),
		)

		It("Should retain PVC-backed host on ordinary scale-down without remove API", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-scale-down-pvc"
			dynamicName := "dynamic-scale-down-pvc"
			clusterName := "cluster-scale-down-pvc"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			host1 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-1")
			removeHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-0", host1: "host-id-1"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, removeHostCalls: &removeHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			twoReplicas := int32(2)
			dynamicGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec:       marklogicv1.MarklogicGroupSpec{Replicas: &twoReplicas, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: "DynamicScaleDownPVC", EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName, Persistence: &marklogicv1.Persistence{Enabled: true, Size: "10Gi"}},
			}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-1")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.ReadyReplicas == 2
			}, cleanupTimeout, interval).Should(BeTrue())

			livePod := bindDynamicPodToStatefulSet(ctx, dynamicNamespace, dynamicName, dynamicName+"-1")
			oneReplica := int32(1)
			Expect(k8sClient.Get(ctx, dynamicNsName, createdCR)).Should(Succeed())
			createdCR.Spec.Replicas = &oneReplica
			Expect(k8sClient.Update(ctx, createdCR)).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-1" {
						return host.State == "retained" && host.HostID == "host-id-1"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			Consistently(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				return len(removeHostCalls) == 0
			}, 2*time.Second, interval).Should(BeTrue())
			deleteDynamicPodAfterScaleDown(ctx, livePod, 1)
		})

		It("Should apply storage-aware scale-to-zero behavior", func() {
			cleanupTimeout := 45 * time.Second

			emptyDirNamespace := "testns-dynamic-zero-emptydir"
			emptyDirName := "dynamic-zero-emptydir"
			emptyDirCluster := "cluster-zero-emptydir"
			emptyDirSecret := emptyDirCluster + "-admin"
			emptyDirHost := dynamicHostFQDN(emptyDirName, emptyDirNamespace, emptyDirName+"-0")

			pvcNamespace := "testns-dynamic-zero-pvc"
			pvcName := "dynamic-zero-pvc"
			pvcCluster := "cluster-zero-pvc"
			pvcSecret := pvcCluster + "-admin"
			pvcHost := dynamicHostFQDN(pvcName, pvcNamespace, pvcName+"-0")

			removeHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{emptyDirHost: "host-id-emptydir", pvcHost: "host-id-pvc"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, removeHostCalls: &removeHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			for _, nsName := range []string{emptyDirNamespace, pvcNamespace} {
				ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
				Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			}

			Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: emptyDirSecret, Namespace: emptyDirNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}})).Should(Succeed())
			Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: pvcSecret, Namespace: pvcNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}})).Should(Succeed())

			oneReplica := int32(1)
			emptyDirGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: emptyDirName, Namespace: emptyDirNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: emptyDirName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: "DynamicZeroEmptyDir", EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: emptyDirSecret}}
			pvcGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: pvcName, Namespace: pvcNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: pvcName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: "DynamicZeroPVC", EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: pvcSecret, Persistence: &marklogicv1.Persistence{Enabled: true, Size: "10Gi"}}}
			Expect(k8sClient.Create(ctx, emptyDirGroup)).Should(Succeed())
			Expect(k8sClient.Create(ctx, pvcGroup)).Should(Succeed())

			createReadyDynamicPod(ctx, emptyDirNamespace, emptyDirName, emptyDirName+"-0")
			createReadyDynamicPod(ctx, pvcNamespace, pvcName, pvcName+"-0")

			emptyDirNsName := types.NamespacedName{Name: emptyDirName, Namespace: emptyDirNamespace}
			pvcNsName := types.NamespacedName{Name: pvcName, Namespace: pvcNamespace}
			emptyDirCR := &marklogicv1.MarklogicGroup{}
			pvcCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				errOne := k8sClient.Get(ctx, emptyDirNsName, emptyDirCR)
				errTwo := k8sClient.Get(ctx, pvcNsName, pvcCR)
				return errOne == nil && errTwo == nil && emptyDirCR.Status.Dynamic != nil && pvcCR.Status.Dynamic != nil && emptyDirCR.Status.Dynamic.ReadyReplicas == 1 && pvcCR.Status.Dynamic.ReadyReplicas == 1
			}, cleanupTimeout, interval).Should(BeTrue())

			emptyDirPod := bindDynamicPodToStatefulSet(ctx, emptyDirNamespace, emptyDirName, emptyDirName+"-0")
			pvcPod := bindDynamicPodToStatefulSet(ctx, pvcNamespace, pvcName, pvcName+"-0")
			zeroReplicas := int32(0)
			Expect(k8sClient.Get(ctx, emptyDirNsName, emptyDirCR)).Should(Succeed())
			emptyDirCR.Spec.Replicas = &zeroReplicas
			Expect(k8sClient.Update(ctx, emptyDirCR)).Should(Succeed())
			Expect(k8sClient.Get(ctx, pvcNsName, pvcCR)).Should(Succeed())
			pvcCR.Spec.Replicas = &zeroReplicas
			Expect(k8sClient.Update(ctx, pvcCR)).Should(Succeed())

			Eventually(func() []string {
				callsMu.Lock()
				defer callsMu.Unlock()
				captured := make([]string, len(removeHostCalls))
				copy(captured, removeHostCalls)
				return captured
			}, cleanupTimeout, interval).Should(ContainElement(Or(Equal("host-id-emptydir"), ContainSubstring(emptyDirName+"-0"))))

			Consistently(func() []string {
				callsMu.Lock()
				defer callsMu.Unlock()
				captured := make([]string, len(removeHostCalls))
				copy(captured, removeHostCalls)
				return captured
			}, 2*time.Second, interval).ShouldNot(ContainElement(Or(Equal("host-id-pvc"), ContainSubstring(pvcName+"-0"))))

			Eventually(func() bool {
				err := k8sClient.Get(ctx, pvcNsName, pvcCR)
				if err != nil || pvcCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range pvcCR.Status.Dynamic.Hosts {
					if host.PodName == pvcName+"-0" {
						return host.State == "retained"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())
			deleteDynamicPodAfterScaleDown(ctx, emptyDirPod, 0)
			deleteDynamicPodAfterScaleDown(ctx, pvcPod, 0)
		})

		It("Should remove retained PVC hosts during dynamic group deletion", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-delete-cleanup"
			dynamicName := "dynamic-delete-cleanup"
			clusterName := "cluster-delete-cleanup"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			removeHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-0"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, removeHostCalls: &removeHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{
				TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace},
				Spec:       marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: "DynamicDeleteCleanup", EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName, Persistence: &marklogicv1.Persistence{Enabled: true, Size: "10Gi"}},
			}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.ReadyReplicas == 1
			}, cleanupTimeout, interval).Should(BeTrue())

			livePod := bindDynamicPodToStatefulSet(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")
			zeroReplicas := int32(0)
			Expect(k8sClient.Get(ctx, dynamicNsName, createdCR)).Should(Succeed())
			createdCR.Spec.Replicas = &zeroReplicas
			Expect(k8sClient.Update(ctx, createdCR)).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return host.State == "retained"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			deleteDynamicPodAfterScaleDown(ctx, livePod, 0)
			callsMu.Lock()
			capturedRemovals := append([]string(nil), removeHostCalls...)
			callsMu.Unlock()
			Expect(capturedRemovals).Should(BeEmpty(), "ordinary PVC scale-down must retain membership")
			Expect(k8sClient.Get(ctx, dynamicNsName, createdCR)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, createdCR)).Should(Succeed())

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				for _, hostID := range removeHostCalls {
					if hostID == "host-id-0" {
						return true
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, &marklogicv1.MarklogicGroup{})
				return apierrors.IsNotFound(err)
			}, cleanupTimeout, interval).Should(BeTrue())
		})

		It("Should block EmptyDir cleanup when bootstrap is unavailable", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-remove-bootstrap-unavailable"
			dynamicName := "dynamic-remove-bootstrap-unavailable"
			clusterName := "cluster-remove-bootstrap-unavailable"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-0"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &sync.Mutex{}}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: "DynamicBootstrapUnavailable", EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName}}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.ReadyReplicas == 1
			}, cleanupTimeout, interval).Should(BeTrue())

			behavior.listGroupHostsErr = errors.New("connection refused")

			zeroReplicas := int32(0)
			Expect(k8sClient.Get(ctx, dynamicNsName, createdCR)).Should(Succeed())
			createdCR.Spec.Replicas = &zeroReplicas
			Expect(k8sClient.Update(ctx, createdCR)).Should(Succeed())

			deletingPod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dynamicName + "-0", Namespace: dynamicNamespace}, deletingPod)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, deletingPod)).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				return createdCR.Status.Dynamic.Phase == "Degraded" && createdCR.Status.Dynamic.Reason == "BootstrapNotReady"
			}, cleanupTimeout, interval).Should(BeTrue())

			Consistently(func() bool {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: dynamicName + "-0", Namespace: dynamicNamespace}, pod)
				if err != nil {
					return false
				}
				return containsString(pod.Finalizers, "marklogic.progress.com/dynamic-host-cleanup")
			}, 2*time.Second, interval).Should(BeTrue())
		})

		It("Should block scale-in when host retirement keeps failing and keep pod finalizer", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-remove-retry-budget"
			dynamicName := "dynamic-remove-retry-budget"
			clusterName := "cluster-remove-retry-budget"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-0"}, removeErrByHostID: map[string]error{"host-id-0": errors.New("connection refused")}}
			callsMu := &sync.Mutex{}
			removeHostCalls := []string{}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, removeHostCalls: &removeHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: "DynamicRemoveRetry", EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName}}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.ReadyReplicas == 1
			}, cleanupTimeout, interval).Should(BeTrue())

			sts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(ctx, dynamicNsName, sts)
			}, cleanupTimeout, interval).Should(Succeed())
			livePod := &corev1.Pod{}
			Eventually(func() error {
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: dynamicName + "-0", Namespace: dynamicNamespace}, livePod); err != nil {
					return err
				}
				livePod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
				return k8sClient.Update(ctx, livePod)
			}, cleanupTimeout, interval).Should(Succeed())

			zeroReplicas := int32(0)
			Expect(k8sClient.Get(ctx, dynamicNsName, createdCR)).Should(Succeed())
			createdCR.Spec.Replicas = &zeroReplicas
			Expect(k8sClient.Update(ctx, createdCR)).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				drain := createdCR.Status.Dynamic.Drain
				return drain != nil && drain.Phase == marklogicv1.DynamicDrainPhaseBlocked &&
					drain.Reason == "DynamicHostRetirementFailed" && drain.Target.PodName == dynamicName+"-0" &&
					drain.Target.PodUID == string(livePod.UID) && drain.Target.StatefulSetUID == string(sts.UID) &&
					drain.ResumePhase == marklogicv1.DynamicDrainPhaseRetiringHost
			}, cleanupTimeout, interval).Should(BeTrue())

			callsMu.Lock()
			capturedRemovals := append([]string(nil), removeHostCalls...)
			callsMu.Unlock()
			Expect(capturedRemovals).ShouldNot(BeEmpty(), "planned retirement must reach the membership-removal API")
			for _, hostID := range capturedRemovals {
				Expect(hostID).Should(Equal("host-id-0"))
			}

			Expect(k8sClient.Get(ctx, dynamicNsName, sts)).Should(Succeed())
			Expect(*sts.Spec.Replicas).Should(Equal(int32(1)), "a failed retirement must not authorize the replica reduction")

			Consistently(func() bool {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: dynamicName + "-0", Namespace: dynamicNamespace}, pod)
				if err != nil {
					return false
				}
				return pod.UID == livePod.UID && pod.DeletionTimestamp == nil &&
					metav1.IsControlledBy(pod, sts) && containsString(pod.Finalizers, "marklogic.progress.com/dynamic-host-cleanup")
			}, 2*time.Second, interval).Should(BeTrue())
		})

		It("Should rejoin EmptyDir-backed dynamic pod after restart membership loss", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-restart-emptydir-rejoin"
			dynamicName := "dynamic-restart-emptydir-rejoin"
			clusterName := "cluster-restart-emptydir-rejoin"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			groupName := "DynamicRestartEmptyDirRejoin"
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-old"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &sync.Mutex{}}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: groupName, EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName}}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return createdCR.Status.Dynamic.Phase == "Idle" && host.State == "joined" && host.HostID == "host-id-old"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			behavior.mu.Lock()
			behavior.hostIDsByHost[host0] = "host-id-new"
			behavior.groupHosts = nil
			if behavior.groupHostsByGroup != nil {
				behavior.groupHostsByGroup[groupName] = nil
			}
			behavior.mu.Unlock()

			Eventually(func() error {
				latest := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, dynamicNsName, latest); err != nil {
					return err
				}
				if latest.Annotations == nil {
					latest.Annotations = map[string]string{}
				}
				latest.Annotations["marklogic.progress.com/test-restart-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				return k8sClient.Update(ctx, latest)
			}, cleanupTimeout, interval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return createdCR.Status.Dynamic.Phase == "Idle" && (host.State == "rejoined" || host.State == "joined") && host.HostID == "host-id-new"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			Consistently(func() bool {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: dynamicName + "-0", Namespace: dynamicNamespace}, pod)
				return err == nil
			}, 2*time.Second, interval).Should(BeTrue())
		})

		It("Should expose restart recovery status while rejoin is in progress", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-restart-status"
			dynamicName := "dynamic-restart-status"
			clusterName := "cluster-restart-status"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			groupName := "DynamicRestartStatus"
			tokenHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-initial"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, tokenHostCalls: &tokenHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: groupName, EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName}}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.ReadyReplicas == 1
			}, cleanupTimeout, interval).Should(BeTrue())

			countHostTokenCalls := func(host string) int {
				callsMu.Lock()
				defer callsMu.Unlock()
				count := 0
				for _, seen := range tokenHostCalls {
					if seen == host {
						count++
					}
				}
				return count
			}
			baselineHost0Calls := countHostTokenCalls(host0)

			behavior.mu.Lock()
			behavior.hostIDsByHost[host0] = "host-id-rejoined"
			behavior.groupHosts = nil
			if behavior.groupHostsByGroup != nil {
				behavior.groupHostsByGroup[groupName] = nil
			}
			behavior.requestTokenFailuresRemaining = map[string]int{host0: 1}
			behavior.requestTokenErr = errors.New("connection refused")
			behavior.mu.Unlock()

			Eventually(func() error {
				latest := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, dynamicNsName, latest); err != nil {
					return err
				}
				if latest.Annotations == nil {
					latest.Annotations = map[string]string{}
				}
				latest.Annotations["marklogic.progress.com/test-restart-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				return k8sClient.Update(ctx, latest)
			}, cleanupTimeout, interval).Should(Succeed())

			Eventually(func() bool {
				return countHostTokenCalls(host0) >= baselineHost0Calls+2
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.ReadyReplicas == 1 && (host.State == "rejoined" || host.State == "joined")
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())
		})

		It("Should remove stale EmptyDir host entry before rejoining a recreated pod", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-emptydir-recreate"
			dynamicName := "dynamic-emptydir-recreate"
			clusterName := "cluster-emptydir-recreate"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			groupName := "DynamicEmptyDirRecreate"
			oldHostID := "host-id-old"
			newHostID := "host-id-new"
			calls := []string{}
			tokenHostCalls := []string{}
			removeHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: oldHostID}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, calls: &calls, tokenHostCalls: &tokenHostCalls, removeHostCalls: &removeHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: groupName, EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName}}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return createdCR.Status.Dynamic.Phase == "Idle" && host.State == "joined" && host.HostID == oldHostID
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() error {
				latest := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, dynamicNsName, latest); err != nil {
					return err
				}
				if latest.Status.Dynamic == nil {
					return fmt.Errorf("dynamic status is not initialized")
				}
				updated := false
				for i := range latest.Status.Dynamic.Hosts {
					if latest.Status.Dynamic.Hosts[i].PodName == dynamicName+"-0" {
						staleTime := metav1.NewTime(time.Now().Add(-2 * time.Hour))
						latest.Status.Dynamic.Hosts[i].LastUpdated = &staleTime
						updated = true
						break
					}
				}
				if !updated {
					return fmt.Errorf("dynamic host status for %s-0 not found", dynamicName)
				}
				return k8sClient.Status().Update(ctx, latest)
			}, cleanupTimeout, interval).Should(Succeed())

			Eventually(func() error {
				pod := &corev1.Pod{}
				nsName := types.NamespacedName{Name: dynamicName + "-0", Namespace: dynamicNamespace}
				if err := k8sClient.Get(ctx, nsName, pod); err != nil {
					return err
				}
				if len(pod.Finalizers) == 0 {
					return nil
				}
				pod.Finalizers = nil
				return k8sClient.Update(ctx, pod)
			}, cleanupTimeout, interval).Should(Succeed())

			podToDelete := &corev1.Pod{}
			podNsName := types.NamespacedName{Name: dynamicName + "-0", Namespace: dynamicNamespace}
			Expect(k8sClient.Get(ctx, podNsName, podToDelete)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, podToDelete)).Should(Succeed())
			Eventually(func() bool {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, podNsName, pod)
				return err != nil
			}, cleanupTimeout, interval).Should(BeTrue())

			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			behavior.mu.Lock()
			behavior.hostIDsByHost[host0] = newHostID
			behavior.mu.Unlock()

			Eventually(func() error {
				latest := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, dynamicNsName, latest); err != nil {
					return err
				}
				if latest.Annotations == nil {
					latest.Annotations = map[string]string{}
				}
				latest.Annotations["marklogic.progress.com/test-emptydir-recreate-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				return k8sClient.Update(ctx, latest)
			}, cleanupTimeout, interval).Should(Succeed())

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				for _, hostID := range removeHostCalls {
					if hostID == oldHostID {
						return true
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				return hasOrderedSubsequence(calls, []string{"RemoveDynamicHost", "RequestDynamicHostToken", "JoinDynamicHost"})
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return createdCR.Status.Dynamic.Phase == "Idle" && (host.State == "joined" || host.State == "rejoined") && host.HostID == newHostID
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				count := 0
				for _, host := range tokenHostCalls {
					if host == host0 {
						count++
					}
				}
				return count >= 2
			}, cleanupTimeout, interval).Should(BeTrue())
		})

		It("Should clear retained PVC state before restart recovery rejoin", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-restart-pvc-cleanup"
			dynamicName := "dynamic-restart-pvc-cleanup"
			clusterName := "cluster-restart-pvc-cleanup"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			groupName := "DynamicRestartPVCCleanup"
			tokenHostCalls := []string{}
			callsMu := &sync.Mutex{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-initial"}}

			cleanupCalls := []string{}
			cleanupMu := &sync.Mutex{}
			cleanupGate := false
			originalCleanup := k8sutil.DynamicPVCRestartCleanup
			k8sutil.DynamicPVCRestartCleanup = func(oc *k8sutil.OperatorContext, pod *corev1.Pod) (bool, error) {
				cleanupMu.Lock()
				cleanupCalls = append(cleanupCalls, pod.Name)
				gate := cleanupGate
				cleanupMu.Unlock()
				if !gate {
					return false, nil
				}
				return true, nil
			}
			defer func() { k8sutil.DynamicPVCRestartCleanup = originalCleanup }()

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: callsMu, tokenHostCalls: &tokenHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: groupName, EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName, Persistence: &marklogicv1.Persistence{Enabled: true, Size: "10Gi"}}}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return createdCR.Status.Dynamic.Phase == "Idle" && host.State == "joined"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			behavior.mu.Lock()
			behavior.hostIDsByHost[host0] = "host-id-after-cleanup"
			behavior.groupHosts = nil
			if behavior.groupHostsByGroup != nil {
				behavior.groupHostsByGroup[groupName] = nil
			}
			behavior.mu.Unlock()

			countHostTokenCalls := func(host string) int {
				callsMu.Lock()
				defer callsMu.Unlock()
				count := 0
				for _, seen := range tokenHostCalls {
					if seen == host {
						count++
					}
				}
				return count
			}

			Eventually(func() error {
				latest := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, dynamicNsName, latest); err != nil {
					return err
				}
				if latest.Annotations == nil {
					latest.Annotations = map[string]string{}
				}
				latest.Annotations["marklogic.progress.com/test-restart-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				return k8sClient.Update(ctx, latest)
			}, cleanupTimeout, interval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				if createdCR.Status.Dynamic.Reason != "ClusterRestartDetected" {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return host.State == "rejoin-pending" || host.State == "pending"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			baselineHost0Calls := countHostTokenCalls(host0)

			Consistently(func() bool {
				return countHostTokenCalls(host0) == baselineHost0Calls
			}, 2*time.Second, interval).Should(BeTrue())

			cleanupMu.Lock()
			cleanupGate = true
			cleanupMu.Unlock()

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-0" {
						return createdCR.Status.Dynamic.Phase == "Idle" && (host.State == "rejoined" || host.State == "joined") && host.HostID == "host-id-after-cleanup"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				cleanupMu.Lock()
				defer cleanupMu.Unlock()
				return len(cleanupCalls) > 0
			}, cleanupTimeout, interval).Should(BeTrue())
			Eventually(func() bool {
				return countHostTokenCalls(host0) >= baselineHost0Calls+1
			}, cleanupTimeout, interval).Should(BeTrue())
		})

		It("Should keep dynamic group degraded when restart recovery is partial", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-restart-partial"
			dynamicName := "dynamic-restart-partial"
			clusterName := "cluster-restart-partial"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			host1 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-1")
			groupName := "DynamicRestartPartial"
			var callsMu sync.Mutex
			tokenHostCalls := []string{}
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-0", host1: "host-id-1"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &callsMu, tokenHostCalls: &tokenHostCalls}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			twoReplicas := int32(2)
			dynamicGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &twoReplicas, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: groupName, EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName}}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-1")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.ReadyReplicas == 2
			}, cleanupTimeout, interval).Should(BeTrue())

			behavior.mu.Lock()
			behavior.groupHosts = []mlmanage.GroupHost{{Name: host0, HostID: "host-id-0", Online: true}}
			if behavior.groupHostsByGroup != nil {
				behavior.groupHostsByGroup[groupName] = []mlmanage.GroupHost{{Name: host0, HostID: "host-id-0", Online: true}}
			}
			behavior.requestTokenErr = errors.New("connection refused")
			behavior.mu.Unlock()

			Eventually(func() error {
				latest := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, dynamicNsName, latest); err != nil {
					return err
				}
				if latest.Annotations == nil {
					latest.Annotations = map[string]string{}
				}
				latest.Annotations["marklogic.progress.com/test-restart-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				return k8sClient.Update(ctx, latest)
			}, cleanupTimeout, interval).Should(Succeed())

			Eventually(func() bool {
				callsMu.Lock()
				defer callsMu.Unlock()
				for _, host := range tokenHostCalls {
					if host == host1 {
						return true
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				if createdCR.Status.Dynamic.ReadyReplicas >= createdCR.Status.Dynamic.DesiredReplicas {
					return false
				}
				for _, host := range createdCR.Status.Dynamic.Hosts {
					if host.PodName == dynamicName+"-1" {
						return host.State != "joined" && host.State != "rejoined"
					}
				}
				return false
			}, cleanupTimeout, interval).Should(BeTrue())
		})

		It("Should stay degraded when bootstrap is unavailable during restart recovery", func() {
			cleanupTimeout := 45 * time.Second
			dynamicNamespace := "testns-dynamic-restart-bootstrap-unavailable"
			dynamicName := "dynamic-restart-bootstrap-unavailable"
			clusterName := "cluster-restart-bootstrap-unavailable"
			adminSecretName := clusterName + "-admin"
			dynamicNsName := types.NamespacedName{Name: dynamicName, Namespace: dynamicNamespace}

			host0 := dynamicHostFQDN(dynamicName, dynamicNamespace, dynamicName+"-0")
			groupName := "DynamicRestartBootstrapUnavailable"
			behavior := &fakeDynamicManagementBehavior{hosts: []mlmanage.HostStatus{{Name: "bootstrap-0", Online: true, Version: "12.0-1"}}, groupInfo: mlmanage.GroupInfo{Exists: false}, autoRegisterOnJoin: true, hostIDsByHost: map[string]string{host0: "host-id-0"}}

			originalFactory := k8sutil.NewDynamicManagementClient
			k8sutil.NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
				return &fakeDynamicManagementClient{behavior: behavior, callsMu: &sync.Mutex{}}
			}
			defer func() { k8sutil.NewDynamicManagementClient = originalFactory }()

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dynamicNamespace}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())
			adminSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName, Namespace: dynamicNamespace}, Data: map[string][]byte{"username": []byte("admin"), "password": []byte("admin-password")}}
			Expect(k8sClient.Create(ctx, adminSecret)).Should(Succeed())

			oneReplica := int32(1)
			dynamicGroup := &marklogicv1.MarklogicGroup{TypeMeta: metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: "marklogic.progress.com/v1"}, ObjectMeta: metav1.ObjectMeta{Name: dynamicName, Namespace: dynamicNamespace}, Spec: marklogicv1.MarklogicGroupSpec{Replicas: &oneReplica, Name: dynamicName, Image: imageName, ClusterDomain: "cluster.local", GroupConfig: &marklogicv1.GroupConfig{Name: groupName, EnableXdqpSsl: ptr.To(true)}, IsDynamic: true, BootstrapHost: "bootstrap-0.bootstrap.svc.cluster.local", SecretName: adminSecretName}}
			Expect(k8sClient.Create(ctx, dynamicGroup)).Should(Succeed())
			createReadyDynamicPod(ctx, dynamicNamespace, dynamicName, dynamicName+"-0")

			createdCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				return err == nil && createdCR.Status.Dynamic != nil && createdCR.Status.Dynamic.Phase == "Idle" && createdCR.Status.Dynamic.ReadyReplicas == 1
			}, cleanupTimeout, interval).Should(BeTrue())

			behavior.mu.Lock()
			behavior.groupHosts = nil
			if behavior.groupHostsByGroup != nil {
				behavior.groupHostsByGroup[groupName] = nil
			}
			behavior.listGroupHostsErr = errors.New("connection refused")
			behavior.mu.Unlock()

			Eventually(func() error {
				latest := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, dynamicNsName, latest); err != nil {
					return err
				}
				if latest.Annotations == nil {
					latest.Annotations = map[string]string{}
				}
				latest.Annotations["marklogic.progress.com/test-restart-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				return k8sClient.Update(ctx, latest)
			}, cleanupTimeout, interval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, dynamicNsName, createdCR)
				if err != nil || createdCR.Status.Dynamic == nil {
					return false
				}
				return createdCR.Status.Dynamic.Phase == "Degraded" && createdCR.Status.Dynamic.Reason == "BootstrapNotReady"
			}, cleanupTimeout, interval).Should(BeTrue())
		})

		It("Should create configmap for MarkLogic scripts", func() {
			// Validating if ConfigMap is created successfully
			configMap := &corev1.ConfigMap{}
			configMapName := Name + "-scripts"
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: Namespace}, configMap)
				return err == nil
			}, timeout, interval).Should(BeTrue())
		})

		It("Should update the MarklogicGroup CR", func() {
			// Update the MarklogicGroup CR
			createdCR := &marklogicv1.MarklogicGroup{}

			Expect(k8sClient.Get(ctx, typeNamespaceName, createdCR)).Should(Succeed())
			createdCR.Spec.Replicas = new(int32)
			*createdCR.Spec.Replicas = 3
			Expect(k8sClient.Update(ctx, createdCR)).Should(Succeed())

			// Validating if CR is updated successfully
			updatedCR := &marklogicv1.MarklogicGroup{}
			Eventually(func() bool {
				err := k8sClient.Get(ctx, typeNamespaceName, updatedCR)
				return err == nil && *updatedCR.Spec.Replicas == 3
			}, timeout, interval).Should(BeTrue())
		})
	})

	Context("When validating volume resize requests", func() {
		ctx := context.Background()
		resizeTimeout := time.Second * 60

		It("Should initialize resize operation status for growth request", func() {
			nsName := "resize-init-ns"
			groupName := "resize-init"
			nn := types.NamespacedName{Name: groupName, Namespace: nsName}

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())

			group := newPersistentGroup(nsName, groupName, "20Gi", appsv1.OnDeleteStatefulSetStrategyType)
			Expect(k8sClient.Create(ctx, group)).Should(Succeed())

			Eventually(func() bool {
				sts := &appsv1.StatefulSet{}
				return k8sClient.Get(ctx, nn, sts) == nil
			}, resizeTimeout, interval).Should(BeTrue())

			pvc := newPersistentPVC(nsName, groupName, "20Gi")
			Expect(k8sClient.Create(ctx, pvc)).Should(Succeed())

			current := &marklogicv1.MarklogicGroup{}
			Expect(k8sClient.Get(ctx, nn, current)).Should(Succeed())
			current.Spec.Persistence.Size = "30Gi"
			Expect(k8sClient.Update(ctx, current)).Should(Succeed())

			Eventually(func() string {
				updated := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, nn, updated); err != nil || updated.Status.VolumeResizeStatus == nil {
					return ""
				}
				return string(updated.Status.VolumeResizeStatus.Reason)
			}, resizeTimeout, interval).Should(Equal(string(marklogicv1.VolumeResizeReasonPVCNotBound)))

			updated := &marklogicv1.MarklogicGroup{}
			Expect(k8sClient.Get(ctx, nn, updated)).Should(Succeed())
			status := updated.Status.VolumeResizeStatus
			Expect(status).ShouldNot(BeNil())
			Expect(status.OperationID).ShouldNot(BeEmpty())
			Expect(status.CurrentSize).Should(Equal("20Gi"))
			Expect(status.TargetSize).Should(Equal("30Gi"))
			Expect(status.Phase).Should(Equal(marklogicv1.VolumeResizePhaseStalled))
			Expect(status.Reason).Should(Equal(marklogicv1.VolumeResizeReasonPVCNotBound))
		})

		It("Should reject shrink resize requests", func() {
			nsName := "resize-shrink-ns"
			groupName := "resize-shrink"
			nn := types.NamespacedName{Name: groupName, Namespace: nsName}

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())

			group := newPersistentGroup(nsName, groupName, "20Gi", appsv1.OnDeleteStatefulSetStrategyType)
			Expect(k8sClient.Create(ctx, group)).Should(Succeed())

			Eventually(func() bool {
				sts := &appsv1.StatefulSet{}
				return k8sClient.Get(ctx, nn, sts) == nil
			}, resizeTimeout, interval).Should(BeTrue())

			pvc := newPersistentPVC(nsName, groupName, "20Gi")
			Expect(k8sClient.Create(ctx, pvc)).Should(Succeed())

			current := &marklogicv1.MarklogicGroup{}
			Expect(k8sClient.Get(ctx, nn, current)).Should(Succeed())
			current.Spec.Persistence.Size = "10Gi"
			Expect(k8sClient.Update(ctx, current)).Should(Succeed())

			Eventually(func() string {
				updated := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, nn, updated); err != nil || updated.Status.VolumeResizeStatus == nil {
					return ""
				}
				return string(updated.Status.VolumeResizeStatus.Reason)
			}, resizeTimeout, interval).Should(Equal(string(marklogicv1.VolumeResizeReasonShrinkNotSupported)))

			updated := &marklogicv1.MarklogicGroup{}
			Expect(k8sClient.Get(ctx, nn, updated)).Should(Succeed())
			status := updated.Status.VolumeResizeStatus
			Expect(status).ShouldNot(BeNil())
			Expect(status.Phase).Should(Equal(marklogicv1.VolumeResizePhaseFailed))
			Expect(status.Reason).Should(Equal(marklogicv1.VolumeResizeReasonShrinkNotSupported))
		})

		It("Should reject resize when updateStrategy is not OnDelete", func() {
			nsName := "resize-strategy-ns"
			groupName := "resize-strategy"
			nn := types.NamespacedName{Name: groupName, Namespace: nsName}

			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
			Expect(k8sClient.Create(ctx, &ns)).Should(Succeed())

			group := newPersistentGroup(nsName, groupName, "20Gi", appsv1.OnDeleteStatefulSetStrategyType)
			Expect(k8sClient.Create(ctx, group)).Should(Succeed())

			Eventually(func() bool {
				sts := &appsv1.StatefulSet{}
				return k8sClient.Get(ctx, nn, sts) == nil
			}, resizeTimeout, interval).Should(BeTrue())

			pvc := newPersistentPVC(nsName, groupName, "20Gi")
			Expect(k8sClient.Create(ctx, pvc)).Should(Succeed())

			current := &marklogicv1.MarklogicGroup{}
			Expect(k8sClient.Get(ctx, nn, current)).Should(Succeed())
			current.Spec.Persistence.Size = "30Gi"
			current.Spec.UpdateStrategy = appsv1.RollingUpdateStatefulSetStrategyType
			Expect(k8sClient.Update(ctx, current)).Should(Succeed())

			Eventually(func() string {
				updated := &marklogicv1.MarklogicGroup{}
				if err := k8sClient.Get(ctx, nn, updated); err != nil || updated.Status.VolumeResizeStatus == nil {
					return ""
				}
				return string(updated.Status.VolumeResizeStatus.Reason)
			}, resizeTimeout, interval).Should(Equal(string(marklogicv1.VolumeResizeReasonInvalidResizeRequest)))

			updated := &marklogicv1.MarklogicGroup{}
			Expect(k8sClient.Get(ctx, nn, updated)).Should(Succeed())
			status := updated.Status.VolumeResizeStatus
			Expect(status).ShouldNot(BeNil())
			Expect(status.Phase).Should(Equal(marklogicv1.VolumeResizePhaseFailed))
			Expect(status.Reason).Should(Equal(marklogicv1.VolumeResizeReasonInvalidResizeRequest))
		})
	})
})

func newPersistentGroup(namespace, name, size string, strategy appsv1.StatefulSetUpdateStrategyType) *marklogicv1.MarklogicGroup {
	replicas := int32(1)
	return &marklogicv1.MarklogicGroup{
		TypeMeta: metav1.TypeMeta{
			Kind:       "MarklogicGroup",
			APIVersion: "marklogic.progress.com/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: marklogicv1.MarklogicGroupSpec{
			Replicas:       &replicas,
			Name:           name,
			Image:          imageName,
			UpdateStrategy: strategy,
			Persistence: &marklogicv1.Persistence{
				Enabled: true,
				Size:    size,
				AccessModes: []corev1.PersistentVolumeAccessMode{
					corev1.ReadWriteOnce,
				},
			},
		},
	}
}

func newPersistentPVC(namespace, groupName, size string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "datadir-" + groupName + "-0",
			Namespace: namespace,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(size),
				},
			},
		},
	}
}

func findEnvVar(envVars []corev1.EnvVar, envName string) *corev1.EnvVar {
	for i := range envVars {
		if envVars[i].Name == envName {
			return &envVars[i]
		}
	}
	return nil
}

func bindDynamicPodToStatefulSet(ctx context.Context, namespace, groupName, podName string) *corev1.Pod {
	sts := &appsv1.StatefulSet{}
	groupKey := types.NamespacedName{Name: groupName, Namespace: namespace}
	Eventually(func() error {
		return k8sClient.Get(ctx, groupKey, sts)
	}, timeout, interval).Should(Succeed())
	group := &marklogicv1.MarklogicGroup{}
	Expect(k8sClient.Get(ctx, groupKey, group)).Should(Succeed())
	Expect(metav1.IsControlledBy(sts, group)).Should(BeTrue())
	pod := &corev1.Pod{}
	Eventually(func() error {
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: namespace}, pod); err != nil {
			return err
		}
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		return k8sClient.Update(ctx, pod)
	}, timeout, interval).Should(Succeed())
	return pod.DeepCopy()
}

// Envtest has no StatefulSet controller; simulate its deletion only after the operator reduces replicas.
func deleteDynamicPodAfterScaleDown(ctx context.Context, original *corev1.Pod, replicas int32) {
	owner := metav1.GetControllerOf(original)
	Expect(owner).ShouldNot(BeNil())
	groupKey := types.NamespacedName{Name: owner.Name, Namespace: original.Namespace}
	podKey := ctrlclient.ObjectKeyFromObject(original)
	operationID := ""
	Eventually(func(g Gomega) {
		group := &marklogicv1.MarklogicGroup{}
		g.Expect(k8sClient.Get(ctx, groupKey, group)).Should(Succeed())
		g.Expect(group.Status.Dynamic).ShouldNot(BeNil())
		drain := group.Status.Dynamic.Drain
		g.Expect(drain).ShouldNot(BeNil())
		g.Expect(drain.Phase).Should(Equal(marklogicv1.DynamicDrainPhaseDeletingPod))
		g.Expect(drain.OperationID).ShouldNot(BeEmpty())
		g.Expect(drain.Target.PodName).Should(Equal(original.Name))
		g.Expect(drain.Target.PodUID).Should(Equal(string(original.UID)))
		g.Expect(drain.Target.StatefulSetUID).Should(Equal(string(owner.UID)))
		g.Expect(drain.Checkpoint).ShouldNot(BeNil())
		g.Expect(drain.Checkpoint.AuthorizedAt).ShouldNot(BeNil())
		g.Expect(drain.Checkpoint.MembershipConfirmedAt).ShouldNot(BeNil())
		g.Expect(drain.Checkpoint.ReplicasTo).Should(Equal(replicas))
		sts := &appsv1.StatefulSet{}
		g.Expect(k8sClient.Get(ctx, groupKey, sts)).Should(Succeed())
		g.Expect(sts.UID).Should(Equal(owner.UID))
		g.Expect(sts.Spec.Replicas).ShouldNot(BeNil())
		g.Expect(*sts.Spec.Replicas).Should(Equal(replicas))
		pod := &corev1.Pod{}
		g.Expect(k8sClient.Get(ctx, podKey, pod)).Should(Succeed())
		g.Expect(pod.UID).Should(Equal(original.UID))
		g.Expect(pod.DeletionTimestamp).Should(BeNil())
		operationID = drain.OperationID
	}, 45*time.Second, interval).Should(Succeed())
	Expect(k8sClient.Delete(ctx, original, ctrlclient.Preconditions{UID: &original.UID})).Should(Succeed())
	Eventually(func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{}))
	}, timeout, interval).Should(BeTrue())
	Eventually(func(g Gomega) {
		group := &marklogicv1.MarklogicGroup{}
		g.Expect(k8sClient.Get(ctx, groupKey, group)).Should(Succeed())
		g.Expect(group.Status.Dynamic).ShouldNot(BeNil())
		g.Expect(group.Status.Dynamic.Drain).ShouldNot(BeNil())
		g.Expect(group.Status.Dynamic.Drain.OperationID).Should(Equal(operationID))
		g.Expect(group.Status.Dynamic.Drain.Phase).Should(Equal(marklogicv1.DynamicDrainPhaseCompleted))
	}, timeout, interval).Should(Succeed())
}

func createReadyDynamicPod(ctx context.Context, namespace, groupName, podName string) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "marklogic",
				"app.kubernetes.io/instance":   groupName,
				"app.kubernetes.io/managed-by": "marklogic-operator",
				"app.kubernetes.io/component":  "dynamic-host",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "marklogic-server", Image: imageName}}},
	}
	Expect(k8sClient.Create(ctx, pod)).Should(Succeed())

	Eventually(func() bool {
		created := &corev1.Pod{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: namespace}, created)
		if err != nil {
			return false
		}
		created.Status.Phase = corev1.PodRunning
		created.Status.PodIP = "192.0.2.10"
		created.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
		return k8sClient.Status().Update(ctx, created) == nil
	}, timeout, interval).Should(BeTrue())
}

func createUnreadyDynamicPod(ctx context.Context, namespace, groupName, podName string) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "marklogic",
				"app.kubernetes.io/instance":   groupName,
				"app.kubernetes.io/managed-by": "marklogic-operator",
				"app.kubernetes.io/component":  "dynamic-host",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "marklogic-server", Image: imageName}}},
	}
	Expect(k8sClient.Create(ctx, pod)).Should(Succeed())

	Eventually(func() bool {
		created := &corev1.Pod{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: namespace}, created)
		if err != nil {
			return false
		}
		created.Status.Phase = corev1.PodRunning
		created.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.Now()}}
		return k8sClient.Status().Update(ctx, created) == nil
	}, timeout, interval).Should(BeTrue())
}

func createReadyStaticPod(ctx context.Context, namespace, groupName, podName string) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "marklogic",
				"app.kubernetes.io/instance":   groupName,
				"app.kubernetes.io/managed-by": "marklogic-operator",
				"app.kubernetes.io/component":  "database",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "marklogic-server", Image: imageName}}},
	}
	Expect(k8sClient.Create(ctx, pod)).Should(Succeed())

	Eventually(func() bool {
		created := &corev1.Pod{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: namespace}, created)
		if err != nil {
			return false
		}
		created.Status.Phase = corev1.PodRunning
		created.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
		return k8sClient.Status().Update(ctx, created) == nil
	}, timeout, interval).Should(BeTrue())
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func findCondition(conditions []metav1.Condition, conditionType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

func dynamicHostFQDN(groupName, namespace, podName string) string {
	return fmt.Sprintf("%s.%s.%s.svc.cluster.local", podName, groupName, namespace)
}

type fakeDynamicManagementBehavior struct {
	mu sync.Mutex

	hosts            []mlmanage.HostStatus
	listHostsErr     error
	groupInfo        mlmanage.GroupInfo
	getGroupErr      error
	createGroupErr   error
	enableDynamicErr error
	enableTokenErr   error
	ensureUserErr    error
	resolveName      string
	resolveNameErr   error

	groupHosts []mlmanage.GroupHost

	hostGroupByHost   map[string]string
	groupHostsByGroup map[string][]mlmanage.GroupHost

	listGroupHostsErr error

	requestTokenErr               error
	requestTokenErrByHost         map[string]error
	requestTokenFailuresRemaining map[string]int

	joinErr       error
	joinErrByHost map[string]error

	hostIDsByHost      map[string]string
	autoRegisterOnJoin bool
	busyHosts          map[string]bool

	removeErr               error
	removeErrByHostID       map[string]error
	removeFailuresRemaining map[string]int
}

type fakeDynamicManagementClient struct {
	behavior *fakeDynamicManagementBehavior
	calls    *[]string
	callsMu  *sync.Mutex

	tokenHostCalls  *[]string
	removeHostCalls *[]string
}

func (f *fakeDynamicManagementClient) record(name string) {
	if f.calls == nil || f.callsMu == nil {
		return
	}
	f.callsMu.Lock()
	defer f.callsMu.Unlock()
	*f.calls = append(*f.calls, name)
}

func (f *fakeDynamicManagementClient) ListHostsStatus(ctx context.Context) ([]mlmanage.HostStatus, error) {
	f.record("ListHostsStatus")
	if f.behavior == nil {
		return nil, nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	hosts := make([]mlmanage.HostStatus, len(f.behavior.hosts))
	copy(hosts, f.behavior.hosts)
	return hosts, f.behavior.listHostsErr
}

func (f *fakeDynamicManagementClient) GetHostGroupName(ctx context.Context, hostName string) (string, error) {
	if f.behavior == nil {
		return "Default", nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	if f.behavior.hostGroupByHost != nil {
		if groupName, ok := f.behavior.hostGroupByHost[hostName]; ok && strings.TrimSpace(groupName) != "" {
			return groupName, nil
		}
	}
	return "Default", nil
}

func (f *fakeDynamicManagementClient) GetGroup(ctx context.Context, groupName string) (mlmanage.GroupInfo, error) {
	f.record("GetGroup")
	if f.behavior == nil {
		return mlmanage.GroupInfo{Exists: false}, nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	return f.behavior.groupInfo, f.behavior.getGroupErr
}

func (f *fakeDynamicManagementClient) CreateGroup(ctx context.Context, groupName string) error {
	f.record("CreateGroup")
	if f.behavior == nil {
		return nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	return f.behavior.createGroupErr
}

func (f *fakeDynamicManagementClient) EnableDynamicHosts(ctx context.Context, groupName string) error {
	f.record("EnableDynamicHosts")
	if f.behavior == nil {
		return nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	return f.behavior.enableDynamicErr
}

func (f *fakeDynamicManagementClient) EnableAdminAPITokenAuthentication(ctx context.Context, groupName string) error {
	f.record("EnableAdminAPITokenAuthentication")
	if f.behavior == nil {
		return nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	return f.behavior.enableTokenErr
}

func (f *fakeDynamicManagementClient) EnsureManageAdminUser(ctx context.Context, username, password string) error {
	f.record("EnsureManageAdminUser")
	if f.behavior == nil {
		return nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	return f.behavior.ensureUserErr
}

func (f *fakeDynamicManagementClient) ResolveClusterName(ctx context.Context) (string, error) {
	f.record("ResolveClusterName")
	if f.behavior == nil {
		return "cluster-default", nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	if f.behavior.resolveNameErr != nil {
		return "", f.behavior.resolveNameErr
	}
	if strings.TrimSpace(f.behavior.resolveName) != "" {
		return f.behavior.resolveName, nil
	}
	return "cluster-default", nil
}

func (f *fakeDynamicManagementClient) RequestDynamicHostToken(ctx context.Context, clusterName, groupName, hostFQDN, duration string) (string, error) {
	f.record("RequestDynamicHostToken")
	if f.callsMu != nil && f.tokenHostCalls != nil {
		f.callsMu.Lock()
		*f.tokenHostCalls = append(*f.tokenHostCalls, hostFQDN)
		f.callsMu.Unlock()
	}

	if f.behavior == nil {
		return "token-for-" + hostFQDN, nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	temporaryFailuresExhausted := false
	if f.behavior.requestTokenFailuresRemaining != nil {
		if remaining, ok := f.behavior.requestTokenFailuresRemaining[hostFQDN]; ok {
			if remaining > 0 {
				f.behavior.requestTokenFailuresRemaining[hostFQDN] = remaining - 1
				if f.behavior.requestTokenErr != nil {
					return "", f.behavior.requestTokenErr
				}
				return "", errors.New("connection refused")
			}
			temporaryFailuresExhausted = true
		}
	}
	if f.behavior.requestTokenErrByHost != nil {
		if err, ok := f.behavior.requestTokenErrByHost[hostFQDN]; ok {
			return "", err
		}
	}
	if f.behavior.requestTokenErr != nil && !temporaryFailuresExhausted {
		return "", f.behavior.requestTokenErr
	}

	if f.behavior.hostGroupByHost == nil {
		f.behavior.hostGroupByHost = map[string]string{}
	}
	if f.behavior.groupHostsByGroup == nil && len(f.behavior.groupHosts) == 0 {
		f.behavior.groupHostsByGroup = map[string][]mlmanage.GroupHost{}
	}
	f.behavior.hostGroupByHost[hostFQDN] = groupName

	return "token-for-" + hostFQDN, nil
}

func (f *fakeDynamicManagementClient) JoinDynamicHost(ctx context.Context, hostFQDN, podIP, token string) error {
	f.record("JoinDynamicHost")
	if f.behavior == nil {
		return nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	if f.behavior.joinErrByHost != nil {
		if err, ok := f.behavior.joinErrByHost[hostFQDN]; ok {
			return err
		}
	}
	if f.behavior.joinErr != nil {
		return f.behavior.joinErr
	}

	if f.behavior.autoRegisterOnJoin {
		hostID := "host-id-" + hostFQDN
		if f.behavior.hostIDsByHost != nil {
			if configuredHostID, ok := f.behavior.hostIDsByHost[hostFQDN]; ok {
				hostID = configuredHostID
			}
		}
		hostRecord := mlmanage.GroupHost{Name: hostFQDN, HostID: hostID, Online: true}
		if f.behavior.groupHostsByGroup != nil {
			groupName := ""
			if f.behavior.hostGroupByHost != nil {
				groupName = f.behavior.hostGroupByHost[hostFQDN]
			}
			if groupName != "" {
				hostsForGroup := f.behavior.groupHostsByGroup[groupName]
				replaced := false
				for i := range hostsForGroup {
					if hostsForGroup[i].Name == hostFQDN {
						hostsForGroup[i] = hostRecord
						replaced = true
						break
					}
				}
				if !replaced {
					hostsForGroup = append(hostsForGroup, hostRecord)
				}
				f.behavior.groupHostsByGroup[groupName] = hostsForGroup
			} else {
				f.behavior.groupHosts = upsertFakeGroupHost(f.behavior.groupHosts, hostRecord)
			}
		} else {
			f.behavior.groupHosts = upsertFakeGroupHost(f.behavior.groupHosts, hostRecord)
		}
	}

	return nil
}

func (f *fakeDynamicManagementClient) ListGroupHosts(ctx context.Context, groupName string) ([]mlmanage.GroupHost, error) {
	f.record("ListGroupHosts")
	if f.behavior == nil {
		return nil, nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	if f.behavior.listGroupHostsErr != nil {
		return nil, f.behavior.listGroupHostsErr
	}
	if f.behavior.groupHostsByGroup != nil {
		hosts := make([]mlmanage.GroupHost, len(f.behavior.groupHostsByGroup[groupName]))
		copy(hosts, f.behavior.groupHostsByGroup[groupName])
		return hosts, nil
	}
	hosts := make([]mlmanage.GroupHost, len(f.behavior.groupHosts))
	copy(hosts, f.behavior.groupHosts)
	return hosts, nil
}

func (f *fakeDynamicManagementClient) ObserveHostWorkload(ctx context.Context, group, hostname string) (mlmanage.HostWorkload, error) {
	members, err := f.ListGroupHosts(ctx, group)
	if err != nil {
		return mlmanage.HostWorkload{}, err
	}
	for _, host := range members {
		if host.Name == hostname {
			f.behavior.mu.Lock()
			busy := f.behavior.busyHosts[hostname]
			f.behavior.mu.Unlock()
			if busy {
				return mlmanage.HostWorkload{HostID: host.HostID, Hostname: hostname, ActiveRequests: 1, QueuedTasks: 1, ExecutingTasks: 1}, nil
			}
			return mlmanage.HostWorkload{HostID: host.HostID, Hostname: hostname}, nil
		}
	}
	return mlmanage.HostWorkload{}, errors.New("unknown host")
}

func (f *fakeDynamicManagementClient) HostPresent(ctx context.Context, group, hostname, id string) (bool, error) {
	members, err := f.ListGroupHosts(ctx, group)
	if err != nil {
		return false, err
	}
	for _, host := range members {
		if host.Name == hostname {
			if host.HostID != id {
				return false, errors.New("host identity changed")
			}
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeDynamicManagementClient) RemoveHost(ctx context.Context, id string) error {
	return f.RemoveDynamicHost(ctx, "", id)
}

func (f *fakeDynamicManagementClient) GetHostOnline(ctx context.Context, hostID string) (bool, error) {
	return true, nil
}

func (f *fakeDynamicManagementClient) RemoveDynamicHost(ctx context.Context, clusterName, hostID string) error {
	f.record("RemoveDynamicHost")
	if f.callsMu != nil && f.removeHostCalls != nil {
		f.callsMu.Lock()
		*f.removeHostCalls = append(*f.removeHostCalls, hostID)
		f.callsMu.Unlock()
	}

	if f.behavior == nil {
		return nil
	}
	f.behavior.mu.Lock()
	defer f.behavior.mu.Unlock()
	if f.behavior.removeFailuresRemaining != nil {
		if remaining, ok := f.behavior.removeFailuresRemaining[hostID]; ok && remaining > 0 {
			f.behavior.removeFailuresRemaining[hostID] = remaining - 1
			if f.behavior.removeErr != nil {
				return f.behavior.removeErr
			}
			return errors.New("connection refused")
		}
	}
	if f.behavior.removeErrByHostID != nil {
		if err, ok := f.behavior.removeErrByHostID[hostID]; ok {
			return err
		}
	}
	if f.behavior.removeErr != nil {
		return f.behavior.removeErr
	}

	filteredHosts := make([]mlmanage.GroupHost, 0, len(f.behavior.groupHosts))
	for _, host := range f.behavior.groupHosts {
		if host.HostID == hostID {
			continue
		}
		filteredHosts = append(filteredHosts, host)
	}
	f.behavior.groupHosts = filteredHosts
	if f.behavior.groupHostsByGroup != nil {
		for groupName, hosts := range f.behavior.groupHostsByGroup {
			filtered := make([]mlmanage.GroupHost, 0, len(hosts))
			for _, host := range hosts {
				if host.HostID == hostID {
					continue
				}
				filtered = append(filtered, host)
			}
			f.behavior.groupHostsByGroup[groupName] = filtered
		}
	}
	return nil
}

func (f *fakeDynamicManagementClient) ImportCertificateAuthority(ctx context.Context, authorityPEM string) error {
	return nil
}

func (f *fakeDynamicManagementClient) EnsureOAuthExternalSecurity(ctx context.Context, config mlmanage.OAuthExternalSecurityConfig) error {
	return nil
}

func (f *fakeDynamicManagementClient) EnsureOAuthAppServer(ctx context.Context, config mlmanage.OAuthAppServerConfig) error {
	return nil
}

func upsertFakeGroupHost(hosts []mlmanage.GroupHost, candidate mlmanage.GroupHost) []mlmanage.GroupHost {
	for i := range hosts {
		if hosts[i].Name == candidate.Name {
			hosts[i] = candidate
			return hosts
		}
	}
	return append(hosts, candidate)
}

func hasOrderedSubsequence(calls []string, expected []string) bool {
	if len(expected) == 0 {
		return true
	}
	idx := 0
	for _, call := range calls {
		if call == expected[idx] {
			idx++
			if idx == len(expected) {
				return true
			}
		}
	}
	return false
}

func TestBootstrapPodIndexMapsPodEventsToDynamicGroupsOnly(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{marklogicv1.AddToScheme, appsv1.AddToScheme, corev1.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	dynamic := func(namespace, name, bootstrap string) *marklogicv1.MarklogicGroup {
		return &marklogicv1.MarklogicGroup{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: marklogicv1.MarklogicGroupSpec{IsDynamic: true, BootstrapHost: bootstrap}}
	}
	groups := []*marklogicv1.MarklogicGroup{
		dynamic("ml", "dyn-fqdn", "node-0.node.ml.svc.cluster.local"),
		dynamic("ml", "dyn-short", "node-0"),
		dynamic("other", "dyn-cross", "node-0.node.ml.svc.cluster.local"),
		dynamic("ml", "dyn-elsewhere", "node-0.node.other.svc.cluster.local"),
		dynamic("ml", "dyn-other-pod", "node-1.node.ml.svc.cluster.local"),
		{ObjectMeta: metav1.ObjectMeta{Name: "static", Namespace: "ml"}, Spec: marklogicv1.MarklogicGroupSpec{BootstrapHost: "node-0"}},
	}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithIndex(&marklogicv1.MarklogicGroup{}, dynamicBootstrapPodIndex, dynamicGroupBootstrapPods)
	for _, group := range groups {
		builder = builder.WithObjects(group)
	}
	reconciler := &MarklogicGroupReconciler{Client: builder.Build()}

	got := map[string]bool{}
	for _, request := range reconciler.podToMarklogicGroup(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "node-0", Namespace: "ml"}}) {
		got[request.Namespace+"/"+request.Name] = true
	}
	want := map[string]bool{"ml/dyn-fqdn": true, "ml/dyn-short": true, "other/dyn-cross": true}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for key := range want {
		if !got[key] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if requests := reconciler.podToMarklogicGroup(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "ml"}}); len(requests) != 0 {
		t.Fatalf("an unrelated pod must not enqueue any group: %v", requests)
	}
}

func TestBootstrapPodKey(t *testing.T) {
	for _, tc := range []struct{ host, namespace, want string }{
		{"node-0.node.ml.svc.cluster.local", "ml", "ml/node-0"},
		{"node-0.node.ml.svc.cluster.local", "other", "ml/node-0"},
		{"node-0.node.other.svc.cluster.local", "ml", "other/node-0"},
		{"node-0", "ml", "ml/node-0"},
		{"", "ml", ""},
	} {
		if got := bootstrapPodKey(tc.host, tc.namespace); got != tc.want {
			t.Errorf("bootstrapPodKey(%q, %q) = %q, want %q", tc.host, tc.namespace, got, tc.want)
		}
	}
}

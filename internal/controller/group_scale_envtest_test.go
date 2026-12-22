// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package controller

import (
	"os"
	"strings"
	"time"

	ml "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

var _ = Describe("MarklogicGroup scale API", func() {
	It("discovers scale, defaults replicas, validates writes and observes failed initialization", func() {
		discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		resources, err := discoveryClient.ServerResourcesForGroupVersion(ml.GroupVersion.String())
		Expect(err).NotTo(HaveOccurred())
		found := false
		for _, resource := range resources.APIResources {
			if resource.Name == "marklogicgroups/scale" {
				found = resource.Kind == "Scale" && resource.Group == "autoscaling" && resource.Version == "v1"
			}
		}
		Expect(found).To(BeTrue())
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "hpa-scale-api"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		group := &ml.MarklogicGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "scale", Namespace: namespace.Name},
			Spec: ml.MarklogicGroupSpec{Name: "scale", IsDynamic: true, Image: imageName,
				Dynamic: &ml.DynamicGroupConfig{Autoscaling: &ml.DynamicAutoscalingConfig{Enabled: true}}},
		}
		// Missing bootstrap configuration deliberately prevents MarkLogic network calls.
		Expect(k8sClient.Create(ctx, group)).To(Succeed())
		Expect(group.Spec.Replicas).NotTo(BeNil())
		Expect(*group.Spec.Replicas).To(Equal(int32(1)))
		scale := &autoscalingv1.Scale{}
		// The selector is published by the shared single-worker group controller, which other
		// suites' dynamic groups can keep busy for several seconds per reconcile.
		Eventually(func() bool {
			err := k8sClient.SubResource("scale").Get(ctx, group, scale)
			return err == nil && scale.Spec.Replicas == 1 && scale.Status.Selector != ""
		}, 60*time.Second, 100*time.Millisecond).To(BeTrue())
		Expect(scale.Status.Replicas).To(BeZero())
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.SubResource("scale").Get(ctx, group, scale); err != nil {
				return err
			}
			scale.Spec.Replicas = -1
			return k8sClient.SubResource("scale").Update(ctx, group, client.WithSubResourceBody(scale))
		})
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Eventually(func() error {
			if err := k8sClient.SubResource("scale").Get(ctx, group, scale); err != nil {
				return err
			}
			scale.Spec.Replicas = 2
			return k8sClient.SubResource("scale").Update(ctx, group, client.WithSubResourceBody(scale))
		}, 15*time.Second, 100*time.Millisecond).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(group), group)).To(Succeed())
		Expect(*group.Spec.Replicas).To(Equal(int32(2)))
		invalid := group.DeepCopy()
		invalid.ObjectMeta = metav1.ObjectMeta{Name: "invalid-static", Namespace: namespace.Name}
		invalid.Spec.IsDynamic = false
		err = k8sClient.Create(ctx, invalid)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
	})

	It("validates the documented cluster and HPA examples against the API", func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "hpa-example-api"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		for _, path := range []string{"../../docs/dynamic-enode-hpa-technical.md", "../../docs/dynamic-enode-hpa-guide.md"} {
			content, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			blocks := strings.Split(string(content), "```yaml\n")
			Expect(len(blocks)).To(BeNumerically(">", 1), "%s", path)
			for _, block := range blocks[1:] {
				object := &unstructured.Unstructured{}
				Expect(yaml.Unmarshal([]byte(strings.SplitN(block, "```", 2)[0]), &object.Object)).To(Succeed())
				object.SetNamespace(namespace.Name)
				Expect(k8sClient.Create(ctx, object, &client.CreateOptions{
					DryRun: []string{metav1.DryRunAll}, FieldValidation: metav1.FieldValidationStrict,
				})).To(Succeed(), "%s %s", path, object.GetKind())
			}
		}
	})
})

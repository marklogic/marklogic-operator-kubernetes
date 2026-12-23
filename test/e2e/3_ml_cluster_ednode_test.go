// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/homedir"
	"k8s.io/utils/ptr"

	"github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	e2eutils "sigs.k8s.io/e2e-framework/pkg/utils"
)

const (
	dnodeGrpName = "dnode"
	enodeGrpName = "enode"
	mlClusterNs  = "ednode"

	ednodePodReadyTimeout       = 5 * time.Minute
	ednodeScaledPodReadyTimeout = 4 * time.Minute
)

var (
	kubeconfig      *string
	secretName      = "ml-admin-secrets"
	home            = homedir.HomeDir()
	initialPodCount int
	incrReplica     = int32(2)
	marklogicgroups = []*marklogicv1.MarklogicGroups{
		{
			Name:        dnodeGrpName,
			Replicas:    &replicas,
			IsBootstrap: true,
			GroupConfig: &marklogicv1.GroupConfig{
				Name:          "dnode",
				EnableXdqpSsl: ptr.To(true),
			},
		},
		{
			Name:     enodeGrpName,
			Replicas: &replicas,
			GroupConfig: &marklogicv1.GroupConfig{
				Name:          "enode",
				EnableXdqpSsl: ptr.To(true),
			},
		},
	}
	mlcluster = &marklogicv1.MarklogicCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "marklogic.progress.com/v1",
			Kind:       "MarklogicCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mlclusterednode",
			Namespace: mlClusterNs,
		},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth: &marklogicv1.AdminAuth{
				SecretName: &secretName,
			},
			MarkLogicGroups: marklogicgroups,
		},
	}
)

func TestMlClusterWithEdnode(t *testing.T) {
	trackTest(t)
	runTopLevelParallel(t)
	feature := features.New("MarklogicCluster Resource with 2 MarkLogicGroups (Ednode and dnode)").WithLabel("type", "ednode")

	// Setup for MarklogicCluster creation
	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if isEKS() {
			createFixtureNamespace(ctx, t, client, mlClusterNs)
		} else {
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: mlClusterNs, Labels: namespaceLabels()}}
			if err := client.Resources().Create(ctx, namespace); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Fatalf("Failed to create namespace: %s", err)
			}
			if p := e2eutils.RunCommand("kubectl -n ednode delete secret ml-admin-secrets --ignore-not-found=true"); p.Err() != nil {
				t.Logf("Warning: failed deleting existing ml-admin-secrets: %s", p.Result())
			}
		}

		p := e2eutils.RunCommand("kubectl -n ednode create secret generic ml-admin-secrets --from-literal=username=admin --from-literal=password=Admin@8001 ")
		if p.Err() != nil {
			t.Fatalf("Failed to create custom secret for testing: %s", p.Result())
		}

		if err := client.Resources(mlClusterNs).Create(ctx, mlcluster); err != nil {
			t.Fatalf("Failed to create MarklogicCluster: %s", err)
		}
		// wait for resource to be created
		if err := wait.For(
			conditions.New(client.Resources()).ResourceMatch(mlcluster, func(object k8s.Object) bool {
				return true
			}),
			wait.WithTimeout(3*time.Minute),
			wait.WithInterval(5*time.Second),
		); err != nil {
			t.Fatal(err)
		}
		return ctx
	})

	// Assessment to check for MarklogicCluster deployment
	feature.Assess("MarklogicCluster with 2 MarkLogicGroups deployed Ok", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		var mlcluster marklogicv1.MarklogicCluster
		if err := client.Resources().Get(ctx, "mlclusterednode", mlClusterNs, &mlcluster); err != nil {
			t.Log("====MarklogicCluster not found====")
			t.Fatal(err)
		}
		return ctx
	})

	feature.Assess("MarklogicCluster Pod created", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()

		podName := "dnode-0"
		err := utils.WaitForPod(ctx, t, client, mlClusterNs, podName, ednodePodReadyTimeout, true)
		if err != nil {
			t.Fatalf("Failed to wait for pod creation: %v", err)
		}
		epodName := "enode-0"
		err = utils.WaitForPod(ctx, t, client, mlClusterNs, epodName, ednodePodReadyTimeout, true)
		if err != nil {
			t.Fatalf("Failed to wait for pod creation: %v", err)
		}
		return ctx
	})

	// Assessment to check for MarkLogic groups are created
	feature.Assess("MarkLogic groups created", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		t.Log("Checking MarkLogic groups")
		podName := "dnode-0"
		url := "http://localhost:8002/manage/v2/groups"
		curlCommand := fmt.Sprintf("curl %s --anyauth -u %s:%s", url, adminUsername, adminPassword)

		output, err := utils.ExecCmdInPod(podName, mlClusterNs, mlContainerName, curlCommand)
		if err != nil {
			t.Fatalf("Failed to execute curl command in pod: %v", err)
		}
		if !strings.Contains(output, "<nameref>dnode</nameref>") || !strings.Contains(output, "<nameref>enode</nameref>") {
			t.Logf("Groups output: %s", output)
			t.Fatal("Groups does not exists on MarkLogic cluster")
		}
		return ctx
	})

	// Scale the MarkLogic group
	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		var mlcluster marklogicv1.MarklogicCluster
		if err := client.Resources().Get(ctx, "mlclusterednode", mlClusterNs, &mlcluster); err != nil {
			t.Fatal(err)
		}
		// Scale the MarkLogic groups to 2
		mlcluster.Spec.MarkLogicGroups[0].Replicas = &incrReplica
		mlcluster.Spec.MarkLogicGroups[1].Replicas = &incrReplica
		if err := client.Resources().Update(ctx, &mlcluster); err != nil {
			t.Fatal(err)
		}
		return ctx
	})

	feature.Assess("New Pods created", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		podNameOne := "dnode-1"
		err := utils.WaitForPod(ctx, t, client, mlClusterNs, podNameOne, ednodeScaledPodReadyTimeout, true)
		if err != nil {
			t.Fatalf("Failed to wait for pod %s creation: %v", podNameOne, err)
		}
		epodNameTwo := "enode-1"
		err = utils.WaitForPod(ctx, t, client, mlClusterNs, epodNameTwo, ednodeScaledPodReadyTimeout, true)
		if err != nil {
			t.Fatalf("Failed to wait for pod %s creation: %v", epodNameTwo, err)
		}
		return ctx
	})

	feature.Assess("Check number of pods after scaling", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		podList := &corev1.PodList{}
		if err := client.Resources().List(ctx, podList, func(lo *metav1.ListOptions) {
			lo.LabelSelector = "app.kubernetes.io/name=marklogic"
			lo.FieldSelector = "metadata.namespace=" + mlClusterNs
		}); err != nil {
			t.Fatal(err)
		}

		newPodCount := len(podList.Items)
		t.Logf("Number of pods after scaling: %d", newPodCount)
		if newPodCount != 4 {
			t.Fatalf("Expected 4 pods, but found %d", newPodCount)
		}
		return ctx
	})

	// Using feature.Teardown to clean up
	localFixtureTeardown(feature, func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if err := client.Resources(mlClusterNs).Delete(ctx, mlcluster); err != nil {
			t.Fatalf("Failed to delete MarklogicCluster: %s", err)
		}
		if err := client.Resources().Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: mlClusterNs}}); err != nil {
			t.Fatalf("Failed to delete namespace: %s", err)
		}
		return ctx
	})

	// submit the feature to be tested
	testEnv.Test(t, feature.Feature())
}

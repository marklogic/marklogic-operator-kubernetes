//go:build eksenvtest

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestEKSRenderedDeployment exercises the actual Make recipe, SSA, RBAC and
// Helm CRD handoff against a private control plane. No EKS credentials needed.
func TestEKSRenderedDeployment(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if !filepath.IsAbs(assets) {
		t.Fatal("set KUBEBUILDER_ASSETS to an absolute local envtest directory")
	}
	server := envtest.Environment{UseExistingCluster: ptr.To(false), BinaryAssetsDirectory: assets}
	cfg, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Stop(); err != nil {
			t.Error(err)
		}
	})
	address, err := url.Parse(cfg.Host)
	if err != nil || !net.ParseIP(address.Hostname()).IsLoopback() {
		t.Fatal("expected local envtest")
	}
	tmp := t.TempDir()
	config := filepath.Join(tmp, "kubeconfig")
	if err := clientcmd.WriteToFile(api.Config{
		CurrentContext: "local",
		Contexts:       map[string]*api.Context{"local": {Cluster: "local", AuthInfo: "local"}},
		Clusters:       map[string]*api.Cluster{"local": {Server: cfg.Host, CertificateAuthorityData: cfg.CAData}},
		AuthInfos:      map[string]*api.AuthInfo{"local": {ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}},
	}, config); err != nil {
		t.Fatal(err)
	}
	// Kustomize edits the image in place. Work on a copy with generated inputs.
	if err := os.CopyFS(filepath.Join(tmp, "config"), os.DirFS(filepath.Join(root, "config"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "Makefile"), filepath.Join(tmp, "Makefile")); err != nil {
		t.Fatal(err)
	}
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "make"), []byte("#!/bin/sh\nexec \"$TEST_MAKE\" -o manifests -o kustomize \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_MAKE", makeBin)
	t.Setenv("KUBECONFIG", config)
	t.Setenv("KUBECTL", filepath.Join(assets, "kubectl"))
	t.Setenv("KUSTOMIZE", filepath.Join(root, "bin", "kustomize"))
	t.Setenv("AWS_ACCOUNT_ID", "offline")
	t.Setenv("MAKEFLAGS", "")
	t.Setenv("PATH", tmp+":"+assets+":"+os.Getenv("PATH"))
	t.Chdir(tmp)
	scheme := clientgoscheme.Scheme
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := marklogicv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	const namespace = "marklogic-operator-system"
	var run EKSClusterInstall
	if err := run.Start(ctx, c, namespace); err != nil {
		t.Fatal(err)
	}
	if err := run.Deploy(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := run.Cleanup(ctx, c); err != nil {
		t.Fatal(err)
	}
	for _, resource := range clusterRBAC() {
		if err := c.Get(ctx, client.ObjectKeyFromObject(resource), resource); !apierrors.IsNotFound(err) {
			t.Fatalf("RBAC left: %s %v", resource.GetName(), err)
		}
	}
	out, err := exec.CommandContext(ctx, "helm", "template", "marklogic-operator", filepath.Join(root, "charts", "marklogic-operator-kubernetes"), "--namespace", namespace, "--show-only", "templates/marklogiccluster-crd.yaml", "--show-only", "templates/marklogicgroup-crd.yaml").Output()
	if err != nil {
		t.Fatal(err)
	}
	target, err := DecodeMarkLogicCRDs(string(out))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdoptEmptyMarkLogicCRDs(ctx, c, "marklogic-operator", namespace, target, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

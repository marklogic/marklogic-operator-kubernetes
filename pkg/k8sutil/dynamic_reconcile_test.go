// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type stubDynamicManagementClient struct {
	listHostsFn         func() ([]mlmanage.HostStatus, error)
	hostOnlineFn        func(hostID string) (bool, error)
	requestTokenFn      func(clusterName, groupName, hostFQDN, duration string) (string, error)
	joinFn              func(hostFQDN, token string) error
	joinIP              string
	listGroupFn         func(groupName string) ([]mlmanage.GroupHost, error)
	resolveNameFn       func() (string, error)
	resolveCandidatesFn func() ([]string, error)
	removeFn            func(clusterName, hostID string) error
}

func (s *stubDynamicManagementClient) ListHostsStatus(ctx context.Context) ([]mlmanage.HostStatus, error) {
	if s.listHostsFn != nil {
		return s.listHostsFn()
	}
	return nil, nil
}

func (s *stubDynamicManagementClient) GetHostGroupName(ctx context.Context, hostName string) (string, error) {
	return "Default", nil
}

func (s *stubDynamicManagementClient) GetGroup(ctx context.Context, groupName string) (mlmanage.GroupInfo, error) {
	return mlmanage.GroupInfo{}, nil
}

func (s *stubDynamicManagementClient) CreateGroup(ctx context.Context, groupName string) error {
	return nil
}

func (s *stubDynamicManagementClient) EnableDynamicHosts(ctx context.Context, groupName string) error {
	return nil
}

func (s *stubDynamicManagementClient) EnableAdminAPITokenAuthentication(ctx context.Context, groupName string) error {
	return nil
}

func (s *stubDynamicManagementClient) EnsureManageAdminUser(ctx context.Context, username, password string) error {
	return nil
}

func (s *stubDynamicManagementClient) ResolveClusterName(ctx context.Context) (string, error) {
	if s.resolveNameFn == nil {
		return "", errors.New("resolveNameFn is not configured")
	}
	return s.resolveNameFn()
}

func (s *stubDynamicManagementClient) ResolveClusterNameCandidates(ctx context.Context) ([]string, error) {
	if s.resolveCandidatesFn == nil {
		return nil, errors.New("resolveCandidatesFn is not configured")
	}
	return s.resolveCandidatesFn()
}

func (s *stubDynamicManagementClient) RequestDynamicHostToken(ctx context.Context, clusterName, groupName, hostFQDN, duration string) (string, error) {
	if s.requestTokenFn == nil {
		return "", errors.New("requestTokenFn is not configured")
	}
	return s.requestTokenFn(clusterName, groupName, hostFQDN, duration)
}

func (s *stubDynamicManagementClient) JoinDynamicHost(ctx context.Context, hostFQDN, podIP, token string) error {
	if s.joinFn == nil {
		return errors.New("joinFn is not configured")
	}
	s.joinIP = podIP
	return s.joinFn(hostFQDN, token)
}

func TestBuildDynamicHostStatusesClearsFailedStateWhenPodRecoveredAndOnline(t *testing.T) {
	podCreation := metav1.NewTime(time.Now())
	lastUpdated := metav1.NewTime(podCreation.Add(2 * time.Minute))

	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
		},
	}

	pods := []corev1.Pod{dynamicReadyPodForTest("dynamic-0", podCreation)}
	members := []mlmanage.GroupHost{{Name: "dynamic-0.dynamic.default.svc.cluster.local", HostID: "host-id-stable", Online: true}}
	previous := []marklogicv1.DynamicHostStatus{{
		PodName:     "dynamic-0",
		Hostname:    "dynamic-0.dynamic.default.svc.cluster.local",
		HostID:      "host-id-stable",
		State:       dynamicHostStateFailed,
		Message:     "restart recovery rejoin failed",
		Attempts:    2,
		LastUpdated: &lastUpdated,
	}}

	hosts, localReady, ready, joinCandidates := oc.buildDynamicHostStatuses(pods, members, previous)

	if localReady != 1 {
		t.Fatalf("expected localReady=1, got %d", localReady)
	}
	if ready != 1 {
		t.Fatalf("expected ready=1, got %d", ready)
	}
	if len(joinCandidates) != 0 {
		t.Fatalf("expected no join candidates after recovery, got %d", len(joinCandidates))
	}

	host, found := findDynamicHostStatusByPod(hosts, "dynamic-0")
	if !found {
		t.Fatalf("expected host status for dynamic-0")
	}
	if host.State != dynamicHostStateJoined {
		t.Fatalf("expected recovered host state %q, got %q", dynamicHostStateJoined, host.State)
	}
	if host.Attempts != 0 {
		t.Fatalf("expected attempts reset to 0 after recovery, got %d", host.Attempts)
	}
	if host.Message != "" {
		t.Fatalf("expected message cleared after recovery, got %q", host.Message)
	}
}

func (s *stubDynamicManagementClient) ListGroupHosts(ctx context.Context, groupName string) ([]mlmanage.GroupHost, error) {
	if s.listGroupFn == nil {
		return nil, errors.New("listGroupFn is not configured")
	}
	return s.listGroupFn(groupName)
}

func (s *stubDynamicManagementClient) ObserveHostWorkload(ctx context.Context, group, hostname string) (mlmanage.HostWorkload, error) {
	return mlmanage.HostWorkload{}, errors.New("workload observation is not configured")
}

func (s *stubDynamicManagementClient) HostPresent(ctx context.Context, group, hostname, id string) (bool, error) {
	return false, errors.New("membership observation is not configured")
}

func (s *stubDynamicManagementClient) RemoveHost(ctx context.Context, id string) error {
	return errors.New("membership removal is not configured")
}

func (s *stubDynamicManagementClient) GetHostOnline(ctx context.Context, hostID string) (bool, error) {
	if s.hostOnlineFn != nil {
		return s.hostOnlineFn(hostID)
	}
	return false, errors.New("host status is not configured")
}

// teardownHarness is a cluster-owned dynamic group whose two pods are being deleted while still
// holding the host cleanup finalizer, as happens first during namespace deletion.
func teardownHarness(t *testing.T, owned bool) *drainHarness {
	t.Helper()
	h := newDrainHarness(t, 2, 2, false)
	group := h.group()
	group.Finalizers = []string{dynamicGroupCleanupFinalizer}
	group.Spec.BootstrapHost = "node-0.node." + drainTestNamespace + ".svc.cluster.local"
	if owned {
		cluster := &marklogicv1.MarklogicCluster{ObjectMeta: metav1.ObjectMeta{Name: "ml", Namespace: drainTestNamespace, UID: "cluster-uid"}}
		group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cluster)}
	}
	if err := h.client.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dynamic-0", "dynamic-1"} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: drainTestNamespace}}
		if err := h.client.Delete(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func namespaceTerminatingError() error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 403, Reason: metav1.StatusReasonForbidden,
		Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: corev1.NamespaceTerminatingCause}}}}}
}

func TestDynamicNamespaceTeardownRunsBeforeCreateReconcilers(t *testing.T) {
	h := teardownHarness(t, true)
	realCreates := 0
	apiClient := interceptor.NewClient(h.client, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			options := &client.CreateOptions{}
			options.ApplyOptions(opts)
			if len(options.DryRun) == 0 {
				realCreates++
			}
			return namespaceTerminatingError()
		},
	})
	// No Service exists, so a create reconciler running first would fail and return early.
	oc := &OperatorContext{Ctx: context.Background(), Client: apiClient, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: logr.Discard()}
	if _, err := oc.reconcileMarklogicGroup(&reconcile.Result{}); err != nil {
		t.Fatal(err)
	}
	if realCreates != 0 {
		t.Fatalf("namespace teardown must run before create reconcilers, %d creates attempted", realCreates)
	}
	pods, err := oc.listDynamicPods()
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 0 || controllerutil.ContainsFinalizer(h.group(), dynamicGroupCleanupFinalizer) {
		t.Fatalf("namespace teardown must release all dynamic finalizers: %d pods remain", len(pods))
	}
}

func TestDynamicNamespaceTeardownKeepsFinalizersWithoutConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		owned     bool
		probe     error
		wantProbe bool
	}{
		{"namespace active", true, nil, true},
		{"probe rejected by policy", true, apierrors.NewForbidden(corev1.Resource("configmaps"), "probe", errors.New("denied by policy")), true},
		{"standalone group with external bootstrap", false, namespaceTerminatingError(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := teardownHarness(t, tc.owned)
			probes := 0
			apiClient := interceptor.NewClient(h.client, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					probes++
					if tc.probe != nil {
						return tc.probe
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			oc := &OperatorContext{Ctx: context.Background(), Client: apiClient, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: logr.Discard()}
			if _, handled := oc.releaseDynamicFinalizersForNamespaceTeardown(); handled {
				t.Fatal("finalizers must only be released for a confirmed namespace teardown")
			}
			if (probes == 1) != tc.wantProbe {
				t.Fatalf("probes=%d, want probe=%t", probes, tc.wantProbe)
			}
			pods, err := oc.listDynamicPods()
			if err != nil {
				t.Fatal(err)
			}
			if len(pods) != 2 || !controllerutil.ContainsFinalizer(h.group(), dynamicGroupCleanupFinalizer) {
				t.Fatalf("finalizers must be kept: %d pods remain", len(pods))
			}
		})
	}
}

func TestReconcileDynamicGroupConfigBootstrapOnlineProbe(t *testing.T) {
	probeErr := errors.New("bootstrap probe unavailable")
	for _, tc := range []struct {
		name       string
		version    string
		online     bool
		probeErr   error
		wantPhase  string
		wantReason string
	}{
		{"supported online bootstrap", "12.0-1", true, nil, dynamicPhaseIdle, ""},
		{"confirmed offline bootstrap", "12.0-1", false, nil, dynamicPhaseDegraded, dynamicReasonBootstrapNotReady},
		{"unsupported online bootstrap", "11.0-1", true, nil, dynamicPhaseFailed, dynamicReasonInvalidConfig},
		{"probe error", "12.0-1", false, probeErr, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &marklogicv1.MarklogicCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "ml", Namespace: drainTestNamespace, UID: "cluster-uid"},
			}
			h := newDrainHarness(t, 0, 0, false, cluster, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: dynamicCredentialSecretName(cluster.Name), Namespace: drainTestNamespace},
				Data:       map[string][]byte{"username": []byte("manage-user"), "password": []byte("test-password")},
			})
			group := h.group()
			group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cluster)}
			group.Finalizers = []string{dynamicGroupCleanupFinalizer}
			if err := h.client.Update(context.Background(), group); err != nil {
				t.Fatal(err)
			}
			group.Status.Dynamic.Phase = dynamicPhasePending
			if err := h.client.Status().Update(context.Background(), group); err != nil {
				t.Fatal(err)
			}
			probeCalls, membershipCalls := 0, 0
			ml := &stubDynamicManagementClient{
				listHostsFn: func() ([]mlmanage.HostStatus, error) {
					return []mlmanage.HostStatus{{Name: group.Spec.BootstrapHost, Online: false, Version: tc.version}}, nil
				},
				hostOnlineFn: func(hostID string) (bool, error) {
					probeCalls++
					if hostID != group.Spec.BootstrapHost {
						t.Fatalf("unexpected bootstrap probe target %q", hostID)
					}
					return tc.online, tc.probeErr
				},
				listGroupFn: func(groupName string) ([]mlmanage.GroupHost, error) {
					membershipCalls++
					return nil, nil
				},
			}
			originalFactory := NewDynamicManagementClient
			NewDynamicManagementClient = func(mlmanage.ClientOptions) mlmanage.Client { return ml }
			t.Cleanup(func() { NewDynamicManagementClient = originalFactory })
			oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: group, Recorder: h.recorder}
			step := oc.ReconcileDynamicGroupConfig()
			if probeCalls != 1 {
				t.Fatalf("expected one bootstrap probe, got %d", probeCalls)
			}
			if tc.probeErr != nil {
				if !step.Completed() {
					t.Fatal("expected bootstrap probe error")
				}
				_, err := step.Output()
				if !errors.Is(err, tc.probeErr) || membershipCalls != 0 {
					t.Fatalf("expected propagated probe error without configuration: error=%v membershipCalls=%d", err, membershipCalls)
				}
				return
			}
			if step.Completed() {
				if _, err := step.Output(); err != nil {
					t.Fatal(err)
				}
			}
			status := h.group().Status.Dynamic
			if status.Phase != tc.wantPhase || status.Reason != tc.wantReason {
				t.Fatalf("unexpected bootstrap readiness outcome: %+v", status)
			}
			if tc.wantPhase == dynamicPhaseIdle {
				if !status.BootstrapReady || !status.Configured || !status.DynamicHostsEnabled || membershipCalls != 1 {
					t.Fatalf("supported bootstrap must proceed through dynamic group configuration: %+v membershipCalls=%d", status, membershipCalls)
				}
			} else if membershipCalls != 0 {
				t.Fatalf("blocked bootstrap must not reach membership reconciliation: %d calls", membershipCalls)
			}
			if tc.wantReason == dynamicReasonInvalidConfig && !strings.Contains(status.Message, tc.version) {
				t.Fatalf("version validation must use the listed bootstrap version: %q", status.Message)
			}
		})
	}
}

func (s *stubDynamicManagementClient) RemoveDynamicHost(ctx context.Context, clusterName, hostID string) error {
	if s.removeFn != nil {
		return s.removeFn(clusterName, hostID)
	}
	return nil
}

func (s *stubDynamicManagementClient) ImportCertificateAuthority(ctx context.Context, authorityPEM string) error {
	return nil
}

func (s *stubDynamicManagementClient) EnsureOAuthExternalSecurity(ctx context.Context, config mlmanage.OAuthExternalSecurityConfig) error {
	return nil
}

func (s *stubDynamicManagementClient) EnsureOAuthAppServer(ctx context.Context, config mlmanage.OAuthAppServerConfig) error {
	return nil
}

func TestJoinDynamicPodSuccess(t *testing.T) {
	oc := &OperatorContext{Ctx: context.Background()}

	hostFQDN := "dynamic-0.dynamic.default.svc.cluster.local"
	requestCalls := 0
	joinCalls := 0
	listCalls := 0
	client := &stubDynamicManagementClient{
		requestTokenFn: func(clusterName, groupName, requestedHost, duration string) (string, error) {
			requestCalls++
			if clusterName != "cluster" || groupName != "DynamicGroup" || requestedHost != hostFQDN || duration != "PT15M" {
				return "", fmt.Errorf("unexpected token request arguments: %s %s %s %s", clusterName, groupName, requestedHost, duration)
			}
			return "token-1", nil
		},
		joinFn: func(requestedHost, token string) error {
			joinCalls++
			if requestedHost != hostFQDN || token != "token-1" {
				return fmt.Errorf("unexpected join arguments: %s %s", requestedHost, token)
			}
			return nil
		},
		listGroupFn: func(groupName string) ([]mlmanage.GroupHost, error) {
			listCalls++
			if groupName != "DynamicGroup" {
				return nil, fmt.Errorf("unexpected group in list call: %s", groupName)
			}
			return []mlmanage.GroupHost{{Name: hostFQDN, HostID: "host-id-1", Online: true}}, nil
		},
	}

	host, err := joinDynamicPodForTest(oc, client, "cluster", "DynamicGroup", hostFQDN)
	if err != nil {
		t.Fatalf("joinDynamicPod returned error: %v", err)
	}
	if host.HostID != "host-id-1" {
		t.Fatalf("expected host-id-1, got %s", host.HostID)
	}
	if requestCalls != 1 || joinCalls != 1 || listCalls != 1 {
		t.Fatalf("expected 1 request/join/list call, got %d/%d/%d", requestCalls, joinCalls, listCalls)
	}
}

func TestJoinDynamicPodRetriesTokenExpired(t *testing.T) {
	oc := &OperatorContext{Ctx: context.Background()}

	hostFQDN := "dynamic-0.dynamic.default.svc.cluster.local"
	requestCalls := 0
	joinCalls := 0
	client := &stubDynamicManagementClient{
		requestTokenFn: func(clusterName, groupName, requestedHost, duration string) (string, error) {
			requestCalls++
			return fmt.Sprintf("token-%d", requestCalls), nil
		},
		joinFn: func(requestedHost, token string) error {
			joinCalls++
			if joinCalls == 1 {
				return errors.New("token expired")
			}
			if token != "token-2" {
				return fmt.Errorf("expected second token on retry, got %s", token)
			}
			return nil
		},
		listGroupFn: func(groupName string) ([]mlmanage.GroupHost, error) {
			return []mlmanage.GroupHost{{Name: hostFQDN, HostID: "host-id-2", Online: true}}, nil
		},
	}

	host, err := joinDynamicPodForTest(oc, client, "cluster", "DynamicGroup", hostFQDN)
	if err != nil {
		t.Fatalf("joinDynamicPod returned error: %v", err)
	}
	if host.HostID != "host-id-2" {
		t.Fatalf("expected host-id-2, got %s", host.HostID)
	}
	if requestCalls != 2 {
		t.Fatalf("expected 2 token requests, got %d", requestCalls)
	}
	if joinCalls != 2 {
		t.Fatalf("expected 2 join attempts, got %d", joinCalls)
	}
}

func TestJoinDynamicPodFailsWhenJoinedHostMissingFromMembership(t *testing.T) {
	oc := &OperatorContext{Ctx: context.Background()}

	hostFQDN := "dynamic-0.dynamic.default.svc.cluster.local"
	client := &stubDynamicManagementClient{
		requestTokenFn: func(clusterName, groupName, requestedHost, duration string) (string, error) {
			return "token-1", nil
		},
		joinFn: func(requestedHost, token string) error {
			return nil
		},
		listGroupFn: func(groupName string) ([]mlmanage.GroupHost, error) {
			return nil, nil
		},
	}

	_, err := joinDynamicPodForTest(oc, client, "cluster", "DynamicGroup", hostFQDN)
	if err == nil {
		t.Fatal("expected error when joined host is missing from group membership")
	}
	if expected := "not yet visible in group membership"; err != nil && !strings.Contains(err.Error(), expected) {
		t.Fatalf("expected error containing %q, got %v", expected, err)
	}
}

func TestJoinDynamicPodFallsBackToBootstrapHostForToken(t *testing.T) {
	hostFQDN := "dynamic-0.dynamic.default.svc.cluster.local"
	bootstrapHost := "node-0.node.default.svc.cluster.local"
	oc := &OperatorContext{
		Ctx: context.Background(),
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			Spec: marklogicv1.MarklogicGroupSpec{BootstrapHost: bootstrapHost},
		},
	}

	requestedHosts := make([]string, 0, 2)
	client := &stubDynamicManagementClient{
		requestTokenFn: func(clusterName, groupName, requestedHost, duration string) (string, error) {
			requestedHosts = append(requestedHosts, requestedHost)
			switch requestedHost {
			case hostFQDN:
				return "", errors.New("management api POST /manage/v2/clusters/cluster/dynamic-host-token returned status 404: {\"errorResponse\":{\"messageCode\":\"XDMP-NOSUCHHOST\"}}")
			case bootstrapHost:
				return "token-bootstrap", nil
			default:
				return "", fmt.Errorf("unexpected token host: %s", requestedHost)
			}
		},
		joinFn: func(requestedHost, token string) error {
			if requestedHost != hostFQDN {
				return fmt.Errorf("expected join host %s, got %s", hostFQDN, requestedHost)
			}
			if token != "token-bootstrap" {
				return fmt.Errorf("expected fallback token, got %s", token)
			}
			return nil
		},
		listGroupFn: func(groupName string) ([]mlmanage.GroupHost, error) {
			return []mlmanage.GroupHost{{Name: hostFQDN, HostID: "host-id-fallback", Online: true}}, nil
		},
	}

	host, err := joinDynamicPodForTest(oc, client, "cluster", "DynamicGroup", hostFQDN)
	if err != nil {
		t.Fatalf("joinDynamicPod returned error: %v", err)
	}
	if host.HostID != "host-id-fallback" {
		t.Fatalf("expected host-id-fallback, got %s", host.HostID)
	}
	if len(requestedHosts) != 2 || requestedHosts[0] != hostFQDN || requestedHosts[1] != bootstrapHost {
		t.Fatalf("expected token host fallback sequence [%s %s], got %v", hostFQDN, bootstrapHost, requestedHosts)
	}
}

func TestJoinDynamicPodRetriesWithResolvedClusterNameForNoSuchCluster(t *testing.T) {
	oc := &OperatorContext{Ctx: context.Background()}
	hostFQDN := "dynamic-0.dynamic.default.svc.cluster.local"

	requestedClusters := make([]string, 0, 2)
	client := &stubDynamicManagementClient{
		requestTokenFn: func(clusterName, groupName, requestedHost, duration string) (string, error) {
			requestedClusters = append(requestedClusters, clusterName)
			switch clusterName {
			case "ml-dynamic-cluster":
				return "", errors.New("management api POST /manage/v2/clusters/ml-dynamic-cluster/dynamic-host-token returned status 404: {\"errorResponse\":{\"messageCode\":\"XDMP-NOSUCHCLUSTER\"}}")
			case "local-cluster-default":
				return "token-resolved", nil
			default:
				return "", fmt.Errorf("unexpected cluster in token request: %s", clusterName)
			}
		},
		resolveNameFn: func() (string, error) {
			return "local-cluster-default", nil
		},
		joinFn: func(requestedHost, token string) error {
			if requestedHost != hostFQDN {
				return fmt.Errorf("expected join host %s, got %s", hostFQDN, requestedHost)
			}
			if token != "token-resolved" {
				return fmt.Errorf("expected resolved-cluster token, got %s", token)
			}
			return nil
		},
		listGroupFn: func(groupName string) ([]mlmanage.GroupHost, error) {
			return []mlmanage.GroupHost{{Name: hostFQDN, HostID: "host-id-resolved", Online: true}}, nil
		},
	}

	host, err := joinDynamicPodForTest(oc, client, "ml-dynamic-cluster", "DynamicGroup", hostFQDN)
	if err != nil {
		t.Fatalf("joinDynamicPod returned error: %v", err)
	}
	if host.HostID != "host-id-resolved" {
		t.Fatalf("expected host-id-resolved, got %s", host.HostID)
	}
	if len(requestedClusters) != 2 || requestedClusters[0] != "ml-dynamic-cluster" || requestedClusters[1] != "local-cluster-default" {
		t.Fatalf("expected token cluster fallback sequence [ml-dynamic-cluster local-cluster-default], got %v", requestedClusters)
	}
}

func TestJoinDynamicPodRetriesAllResolvedClusterCandidatesForNoSuchCluster(t *testing.T) {
	oc := &OperatorContext{Ctx: context.Background()}
	hostFQDN := "dynamic-0.dynamic.default.svc.cluster.local"

	requestedClusters := make([]string, 0, 4)
	client := &stubDynamicManagementClient{
		requestTokenFn: func(clusterName, groupName, requestedHost, duration string) (string, error) {
			requestedClusters = append(requestedClusters, clusterName)
			switch clusterName {
			case "ml-dynamic-cluster":
				return "", errors.New("management api POST /manage/v2/clusters/ml-dynamic-cluster/dynamic-host-token returned status 404: {\"errorResponse\":{\"messageCode\":\"XDMP-NOSUCHCLUSTER\"}}")
			case "local-cluster-default":
				return "", errors.New("management api POST /manage/v2/clusters/local-cluster-default/dynamic-host-token returned status 404: {\"errorResponse\":{\"messageCode\":\"XDMP-NOSUCHCLUSTER\"}}")
			case "actual-cluster-id":
				return "token-resolved", nil
			default:
				return "", fmt.Errorf("unexpected cluster in token request: %s", clusterName)
			}
		},
		resolveCandidatesFn: func() ([]string, error) {
			return []string{"local-cluster-default", "actual-cluster-id"}, nil
		},
		joinFn: func(requestedHost, token string) error {
			if requestedHost != hostFQDN {
				return fmt.Errorf("expected join host %s, got %s", hostFQDN, requestedHost)
			}
			if token != "token-resolved" {
				return fmt.Errorf("expected resolved-cluster token, got %s", token)
			}
			return nil
		},
		listGroupFn: func(groupName string) ([]mlmanage.GroupHost, error) {
			return []mlmanage.GroupHost{{Name: hostFQDN, HostID: "host-id-resolved", Online: true}}, nil
		},
	}

	host, err := joinDynamicPodForTest(oc, client, "ml-dynamic-cluster", "DynamicGroup", hostFQDN)
	if err != nil {
		t.Fatalf("joinDynamicPod returned error: %v", err)
	}
	if host.HostID != "host-id-resolved" {
		t.Fatalf("expected host-id-resolved, got %s", host.HostID)
	}

	expectedSequence := []string{"ml-dynamic-cluster", "local-cluster-default", "actual-cluster-id"}
	if len(requestedClusters) != len(expectedSequence) {
		t.Fatalf("expected token cluster fallback sequence %v, got %v", expectedSequence, requestedClusters)
	}
	for i, expected := range expectedSequence {
		if requestedClusters[i] != expected {
			t.Fatalf("expected token cluster fallback sequence %v, got %v", expectedSequence, requestedClusters)
		}
	}
}

func TestRemoveDynamicHostWithClusterFallbackRetriesResolvedClusterName(t *testing.T) {
	oc := &OperatorContext{Ctx: context.Background()}
	removeClusters := make([]string, 0, 2)

	client := &stubDynamicManagementClient{
		removeFn: func(clusterName, hostID string) error {
			removeClusters = append(removeClusters, clusterName)
			if clusterName == "ml-dynamic-cluster" {
				return errors.New("management api DELETE /manage/v2/clusters/ml-dynamic-cluster/dynamic-hosts returned status 404: {\"errorResponse\":{\"messageCode\":\"XDMP-NOSUCHCLUSTER\"}}")
			}
			if clusterName != "local-cluster-default" {
				return fmt.Errorf("unexpected cluster for remove call: %s", clusterName)
			}
			return nil
		},
		resolveNameFn: func() (string, error) {
			return "local-cluster-default", nil
		},
	}

	err := oc.removeDynamicHostWithClusterFallback(client, "ml-dynamic-cluster", "host-1")
	if err != nil {
		t.Fatalf("removeDynamicHostWithClusterFallback returned error: %v", err)
	}
	if len(removeClusters) != 2 || removeClusters[0] != "ml-dynamic-cluster" || removeClusters[1] != "local-cluster-default" {
		t.Fatalf("expected remove cluster fallback sequence [ml-dynamic-cluster local-cluster-default], got %v", removeClusters)
	}
}

func TestDynamicPVCRestartCleanupJobNameAddsOrdinalAndHashWhenTruncated(t *testing.T) {
	groupName := "dynamic-pool-with-an-extremely-long-name-that-will-force-job-name-truncation-and-needs-uniqueness"
	podName := "dynamic-pool-with-an-extremely-long-name-that-will-force-job-name-truncation-and-needs-uniqueness-12"

	name := dynamicPVCRestartCleanupJobName(groupName, podName)
	if len(name) > 63 {
		t.Fatalf("expected name length <= 63, got %d (%s)", len(name), name)
	}
	if !strings.Contains(name, "-12-") {
		t.Fatalf("expected ordinal-preserving suffix in truncated name, got %s", name)
	}

	segments := strings.Split(name, "-")
	if len(segments) < 2 {
		t.Fatalf("expected hashed suffix segments in name, got %s", name)
	}
	hashPart := segments[len(segments)-1]
	if len(hashPart) != 8 {
		t.Fatalf("expected 8-char hash suffix, got %q in %s", hashPart, name)
	}
}

func TestDynamicPVCRestartCleanupJobNameIsUniqueAcrossPodOrdinals(t *testing.T) {
	groupName := "dynamic-group-with-a-very-long-name-that-forces-truncation-in-cleanup-job-name-generation"
	podZero := "dynamic-group-with-a-very-long-name-that-forces-truncation-in-cleanup-job-name-generation-0"
	podOne := "dynamic-group-with-a-very-long-name-that-forces-truncation-in-cleanup-job-name-generation-1"

	nameZero := dynamicPVCRestartCleanupJobName(groupName, podZero)
	nameOne := dynamicPVCRestartCleanupJobName(groupName, podOne)
	if nameZero == nameOne {
		t.Fatalf("expected unique job names for different pods, got %s", nameZero)
	}

	nameZeroRepeat := dynamicPVCRestartCleanupJobName(groupName, podZero)
	if nameZero != nameZeroRepeat {
		t.Fatalf("expected deterministic naming for same input, got %s and %s", nameZero, nameZeroRepeat)
	}
}

func TestIsValidDynamicTokenDuration(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		expected bool
	}{
		{name: "valid default", value: "PT15M", expected: true},
		{name: "valid composite", value: "P1DT2H30M", expected: true},
		{name: "valid fractional seconds", value: "PT0.5S", expected: true},
		{name: "invalid arbitrary", value: "fifteen minutes", expected: false},
		{name: "invalid bare P", value: "P", expected: false},
		{name: "invalid bare PT", value: "PT", expected: false},
		{name: "invalid empty", value: "", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := isValidDynamicTokenDuration(tt.value)
			if actual != tt.expected {
				t.Fatalf("isValidDynamicTokenDuration(%q) = %t, expected %t", tt.value, actual, tt.expected)
			}
		})
	}
}

func TestBuildDynamicHostStatusesClearsFailedStateForRecreatedPod(t *testing.T) {
	recreatedAt := metav1.NewTime(time.Now())
	lastUpdated := metav1.NewTime(recreatedAt.Add(-5 * time.Minute))

	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
		},
	}

	pods := []corev1.Pod{dynamicReadyPodForTest("dynamic-0", recreatedAt)}
	members := []mlmanage.GroupHost{{Name: "dynamic-0.dynamic.default.svc.cluster.local", HostID: "host-id-new", Online: true}}
	previous := []marklogicv1.DynamicHostStatus{{
		PodName:     "dynamic-0",
		Hostname:    "dynamic-0.dynamic.default.svc.cluster.local",
		HostID:      "host-id-old",
		State:       dynamicHostStateFailed,
		Message:     "pod did not reach local readiness before startup timeout",
		Attempts:    3,
		LastUpdated: &lastUpdated,
	}}

	hosts, localReady, ready, joinCandidates := oc.buildDynamicHostStatuses(pods, members, previous)
	if localReady != 1 {
		t.Fatalf("expected localReadyReplicas=1, got %d", localReady)
	}
	if ready != 1 {
		t.Fatalf("expected readyReplicas=1, got %d", ready)
	}
	if len(joinCandidates) != 0 {
		t.Fatalf("expected no join candidates, got %d", len(joinCandidates))
	}

	host, found := findDynamicHostStatusByPod(hosts, "dynamic-0")
	if !found {
		t.Fatalf("expected host status for dynamic-0")
	}
	if host.State != dynamicHostStateJoined {
		t.Fatalf("expected recreated pod host state to reset to %q, got %q", dynamicHostStateJoined, host.State)
	}
	if host.HostID != "host-id-new" {
		t.Fatalf("expected host-id-new after recovery, got %q", host.HostID)
	}
	if host.Attempts != 0 {
		t.Fatalf("expected attempts reset to 0, got %d", host.Attempts)
	}
	if host.Message != "" {
		t.Fatalf("expected message cleared on recovery, got %q", host.Message)
	}
}

func TestBuildDynamicHostStatusesPreservesFailedStateForSamePod(t *testing.T) {
	podCreation := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	lastUpdated := metav1.NewTime(time.Now())

	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
		},
	}

	pods := []corev1.Pod{dynamicReadyPodForTest("dynamic-0", podCreation)}
	members := []mlmanage.GroupHost{{Name: "dynamic-0.dynamic.default.svc.cluster.local", HostID: "host-id-stable", Online: true}}
	previous := []marklogicv1.DynamicHostStatus{{
		PodName:     "dynamic-0",
		Hostname:    "dynamic-0.dynamic.default.svc.cluster.local",
		HostID:      "host-id-stable",
		State:       dynamicHostStateFailed,
		Message:     "retry budget exhausted",
		Attempts:    3,
		LastUpdated: &lastUpdated,
	}}

	hosts, _, _, joinCandidates := oc.buildDynamicHostStatuses(pods, members, previous)
	if len(joinCandidates) != 0 {
		t.Fatalf("expected no join candidates, got %d", len(joinCandidates))
	}

	host, found := findDynamicHostStatusByPod(hosts, "dynamic-0")
	if !found {
		t.Fatalf("expected host status for dynamic-0")
	}
	if host.State != dynamicHostStateFailed {
		t.Fatalf("expected failed state to be preserved for same pod lifecycle, got %q", host.State)
	}
	if host.Attempts != 3 {
		t.Fatalf("expected attempts to remain 3, got %d", host.Attempts)
	}
	if host.Message != "retry budget exhausted" {
		t.Fatalf("expected failure message to be preserved, got %q", host.Message)
	}
}

func TestBuildDynamicHostStatusesRetriesNoSuchClusterFailedState(t *testing.T) {
	podCreation := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	lastUpdated := metav1.NewTime(time.Now().Add(-2 * time.Minute))

	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
		},
	}

	pods := []corev1.Pod{dynamicReadyPodForTest("dynamic-0", podCreation)}
	previous := []marklogicv1.DynamicHostStatus{{
		PodName:     "dynamic-0",
		Hostname:    "dynamic-0.dynamic.default.svc.cluster.local",
		State:       dynamicHostStateFailed,
		Message:     "retry budget exhausted for dynamic-0: management api POST /manage/v2/clusters/ml-dynamic-cluster/dynamic-host-token returned status 404: {\"errorResponse\":{\"messageCode\":\"XDMP-NOSUCHCLUSTER\"}}",
		Attempts:    dynamicJoinRetryBudget,
		LastUpdated: &lastUpdated,
	}}

	hosts, _, _, joinCandidates := oc.buildDynamicHostStatuses(pods, nil, previous)
	if len(joinCandidates) != 1 {
		t.Fatalf("expected retry join candidate for NOSUCHCLUSTER failed state, got %d", len(joinCandidates))
	}

	host, found := findDynamicHostStatusByPod(hosts, "dynamic-0")
	if !found {
		t.Fatalf("expected host status for dynamic-0")
	}
	if host.State != dynamicHostStatePending {
		t.Fatalf("expected host state %q for NOSUCHCLUSTER retry, got %q", dynamicHostStatePending, host.State)
	}
}

func TestIsNoSuchClusterFailureMessage(t *testing.T) {
	if !isNoSuchClusterFailureMessage("management api returned XDMP-NOSUCHCLUSTER") {
		t.Fatalf("expected NOSUCHCLUSTER marker to be detected")
	}
	if !isNoSuchClusterFailureMessage("no such cluster") {
		t.Fatalf("expected generic no such cluster marker to be detected")
	}
	if isNoSuchClusterFailureMessage("retry budget exhausted for transient timeout") {
		t.Fatalf("did not expect unrelated message to match")
	}
}

func dynamicReadyPodForTest(name string, createdAt metav1.Time) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: createdAt},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

func TestShouldSuppressBootstrapTransientDegradeWhenHealthyIdle(t *testing.T) {
	replicas := int32(2)
	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			Spec: marklogicv1.MarklogicGroupSpec{Replicas: &replicas, IsDynamic: true},
			Status: marklogicv1.MarklogicGroupStatus{
				Dynamic: &marklogicv1.DynamicGroupStatus{
					Phase:         dynamicPhaseIdle,
					ReadyReplicas: 2,
					Hosts:         []marklogicv1.DynamicHostStatus{{PodName: "dynamic-0", State: dynamicHostStateJoined}},
				},
			},
		},
	}

	err := errors.New("bootstrap readiness check failed: dial tcp: lookup node-0.node.ml-dynamic-host.svc.cluster.local: no such host")
	if !oc.shouldSuppressBootstrapTransientDegrade(err) {
		t.Fatalf("expected transient bootstrap degrade suppression for healthy idle status")
	}
}

func TestShouldNotSuppressBootstrapTransientDegradeWhenNotHealthy(t *testing.T) {
	replicas := int32(2)
	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			Spec: marklogicv1.MarklogicGroupSpec{Replicas: &replicas, IsDynamic: true},
			Status: marklogicv1.MarklogicGroupStatus{
				Dynamic: &marklogicv1.DynamicGroupStatus{
					Phase:         dynamicPhaseReconciling,
					ReadyReplicas: 1,
					Hosts:         []marklogicv1.DynamicHostStatus{{PodName: "dynamic-0", State: dynamicHostStateFailed}},
				},
			},
		},
	}

	err := errors.New("bootstrap readiness check failed: dial tcp: lookup node-0.node.ml-dynamic-host.svc.cluster.local: no such host")
	if oc.shouldSuppressBootstrapTransientDegrade(err) {
		t.Fatalf("expected no suppression when dynamic group is not healthy idle")
	}
}

func TestShouldSuppressBootstrapHostOfflineDegradeWhenHealthyIdle(t *testing.T) {
	replicas := int32(2)
	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			Spec: marklogicv1.MarklogicGroupSpec{Replicas: &replicas, IsDynamic: true},
			Status: marklogicv1.MarklogicGroupStatus{
				Dynamic: &marklogicv1.DynamicGroupStatus{
					Phase:         dynamicPhaseIdle,
					ReadyReplicas: 2,
					Hosts:         []marklogicv1.DynamicHostStatus{{PodName: "dynamic-0", State: dynamicHostStateJoined}},
				},
			},
		},
	}

	if !oc.shouldSuppressBootstrapHostOfflineDegrade() {
		t.Fatalf("expected bootstrap host offline degrade suppression for healthy idle status")
	}
}

func TestShouldNotSuppressBootstrapHostOfflineDegradeWhenNotHealthy(t *testing.T) {
	replicas := int32(2)
	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			Spec: marklogicv1.MarklogicGroupSpec{Replicas: &replicas, IsDynamic: true},
			Status: marklogicv1.MarklogicGroupStatus{
				Dynamic: &marklogicv1.DynamicGroupStatus{
					Phase:         dynamicPhaseReconciling,
					ReadyReplicas: 1,
					Hosts:         []marklogicv1.DynamicHostStatus{{PodName: "dynamic-0", State: dynamicHostStateFailed}},
				},
			},
		},
	}

	if oc.shouldSuppressBootstrapHostOfflineDegrade() {
		t.Fatalf("expected no suppression when dynamic group is not healthy idle")
	}
}

func TestShouldSuppressBootstrapHostOfflineDegradeDuringRestartRecovery(t *testing.T) {
	replicas := int32(2)
	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			Spec: marklogicv1.MarklogicGroupSpec{Replicas: &replicas, IsDynamic: true},
			Status: marklogicv1.MarklogicGroupStatus{
				Dynamic: &marklogicv1.DynamicGroupStatus{
					Phase:         dynamicPhaseReconciling,
					Reason:        dynamicReasonClusterRestart,
					ReadyReplicas: 2,
					Hosts:         []marklogicv1.DynamicHostStatus{{PodName: "dynamic-1", State: dynamicHostStateRejoined}},
				},
			},
		},
	}

	if !oc.shouldSuppressBootstrapHostOfflineDegrade() {
		t.Fatalf("expected suppression during healthy restart recovery")
	}
}

func TestShouldSuppressBootstrapTransientDegradeDuringRestartRecovery(t *testing.T) {
	replicas := int32(2)
	oc := &OperatorContext{
		MarklogicGroup: &marklogicv1.MarklogicGroup{
			Spec: marklogicv1.MarklogicGroupSpec{Replicas: &replicas, IsDynamic: true},
			Status: marklogicv1.MarklogicGroupStatus{
				Dynamic: &marklogicv1.DynamicGroupStatus{
					Phase:         dynamicPhaseReconciling,
					Reason:        dynamicReasonClusterRestart,
					ReadyReplicas: 2,
					Hosts:         []marklogicv1.DynamicHostStatus{{PodName: "dynamic-1", State: dynamicHostStateRejoined}},
				},
			},
		},
	}

	err := errors.New("bootstrap readiness check failed: dial tcp: lookup node-0.node.ml-dynamic-host.svc.cluster.local: no such host")
	if !oc.shouldSuppressBootstrapTransientDegrade(err) {
		t.Fatalf("expected suppression for transient bootstrap error during healthy restart recovery")
	}
}

func TestIsBootstrapHostStatusMatchesFQDNAndShortName(t *testing.T) {
	bootstrap := "node-0.node.ml-dynamic-host.svc.cluster.local"

	if !isBootstrapHostStatus("node-0.node.ml-dynamic-host.svc.cluster.local", bootstrap) {
		t.Fatalf("expected exact bootstrap FQDN match")
	}

	if !isBootstrapHostStatus("node-0", bootstrap) {
		t.Fatalf("expected short host name to match bootstrap host")
	}

	if !isBootstrapHostStatus("node-0.node.ml-dynamic-host.svc.cluster.local:8002", bootstrap) {
		t.Fatalf("expected host with management port to match bootstrap host")
	}
}

func TestIsBootstrapHostStatusDoesNotMatchOtherHosts(t *testing.T) {
	bootstrap := "node-0.node.ml-dynamic-host.svc.cluster.local"

	if isBootstrapHostStatus("dynamic-1.dynamic.ml-dynamic-host.svc.cluster.local", bootstrap) {
		t.Fatalf("expected non-bootstrap dynamic host to not match bootstrap host")
	}
}

func TestIsTransientManagementErrorRecognizesNoSuchCluster(t *testing.T) {
	err := errors.New("management api POST /manage/v2/clusters/ml-dynamic-cluster/dynamic-host-token returned status 404: {\"errorResponse\":{\"messageCode\":\"XDMP-NOSUCHCLUSTER\"}}")
	if !isTransientManagementError(err) {
		t.Fatalf("expected XDMP-NOSUCHCLUSTER 404 to be treated as transient")
	}
}

func TestIsTransientManagementErrorDoesNotTreatArbitrary404AsTransient(t *testing.T) {
	err := errors.New("management api POST /manage/v2/clusters/ml-dynamic-cluster/dynamic-host-token returned status 404: {\"errorResponse\":{\"messageCode\":\"SOME-OTHER-404\"}}")
	if isTransientManagementError(err) {
		t.Fatalf("expected arbitrary 404 to remain non-transient")
	}
}

func TestBuildDynamicHostStatusesRetriesFailedHostAfterPodReplaced(t *testing.T) {
	failedAt := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	oc := &OperatorContext{MarklogicGroup: &marklogicv1.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
	}}
	previous := []marklogicv1.DynamicHostStatus{{
		PodName: "dynamic-0", PodUID: "uid-old", Hostname: "dynamic-0.dynamic.default.svc.cluster.local", HostID: "host-id-old",
		State: dynamicHostStateFailed, Message: "retry budget exhausted for restart recovery rejoin of dynamic-0: XDMP-NOHOST",
		Attempts: dynamicJoinRetryBudget, LastUpdated: &failedAt,
	}}
	podWith := func(uid string, created metav1.Time) []corev1.Pod {
		pod := dynamicReadyPodForTest("dynamic-0", created)
		pod.UID = types.UID(uid)
		return []corev1.Pod{pod}
	}

	// The failed pod keeps its failure, even when its creation time looks newer than the status.
	hosts, _, _, joinCandidates := oc.buildDynamicHostStatuses(podWith("uid-old", metav1.NewTime(time.Now())), nil, previous)
	if host, _ := findDynamicHostStatusByPod(hosts, "dynamic-0"); host.State != dynamicHostStateFailed || len(joinCandidates) != 0 {
		t.Fatalf("the pod that failed must stay failed until it is replaced; state=%q candidates=%d", host.State, len(joinCandidates))
	}

	// A replacement created in the same second as the failure record still gets a fresh budget.
	replaced := podWith("uid-new", failedAt)
	hosts, _, _, joinCandidates = oc.buildDynamicHostStatuses(replaced, nil, previous)
	host, _ := findDynamicHostStatusByPod(hosts, "dynamic-0")
	if host.State == dynamicHostStateFailed || host.Attempts != 0 || host.PodUID != "uid-new" || len(joinCandidates) != 1 {
		t.Fatalf("a replaced pod must get a fresh join budget; host=%+v candidates=%d", host, len(joinCandidates))
	}
	if candidates := oc.dynamicRestartRecoveryCandidates(replaced, nil, hosts); len(candidates) != 1 {
		t.Fatalf("expected the replaced pod to be a restart recovery candidate, got %d", len(candidates))
	}
}

func TestBuildDynamicHostStatusesKeepsRecoveryRecordWhilePodIsRecreated(t *testing.T) {
	oc := &OperatorContext{MarklogicGroup: &marklogicv1.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
	}}
	previous := []marklogicv1.DynamicHostStatus{{
		PodName: "dynamic-0", PodUID: "uid-old", Hostname: "dynamic-0.dynamic.default.svc.cluster.local", HostID: "host-id-old",
		State: dynamicHostStateRejoinPending, Message: "recreating dynamic-0", Attempts: 1,
	}}

	// Between the deletion and the replacement there is neither a pod nor a member.
	gap, _, _, _ := oc.buildDynamicHostStatuses(nil, nil, previous)
	if host, found := findDynamicHostStatusByPod(gap, "dynamic-0"); !found || host.Attempts != 1 || host.HostID != "host-id-old" {
		t.Fatalf("the recovery record must survive the gap; found=%v host=%+v", found, host)
	}

	pod := dynamicReadyPodForTest("dynamic-0", metav1.NewTime(time.Now()))
	pod.UID = "uid-new"
	hosts, _, _, _ := oc.buildDynamicHostStatuses([]corev1.Pod{pod}, nil, gap)
	host, _ := findDynamicHostStatusByPod(hosts, "dynamic-0")
	if host.Attempts != 1 || host.HostID != "host-id-old" {
		t.Fatalf("an automatic recreation must keep the retry budget and host identity: %+v", host)
	}
	if candidates := oc.dynamicRestartRecoveryCandidates([]corev1.Pod{pod}, nil, hosts); len(candidates) != 1 {
		t.Fatalf("expected the recreated pod to be a restart recovery candidate, got %d", len(candidates))
	}
}

// restartRecoveryPass runs one reconcile of the dynamic host status and restart recovery against
// the harness; without a recovery candidate it persists the rebuilt status like the real flow does.
func restartRecoveryPass(t *testing.T, h *drainHarness) {
	t.Helper()
	oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
	pods, err := oc.listDynamicPods()
	if err != nil {
		t.Fatal(err)
	}
	members, _ := h.ml.ListGroupHosts(context.Background(), "dynamic")
	hosts, localReady, ready, _ := oc.buildDynamicHostStatuses(pods, members, oc.MarklogicGroup.Status.Dynamic.Hosts)
	hosts = markDynamicPodStartupTimeouts(oc.MarklogicGroup, pods, hosts, members, time.Now())
	if stale := oc.staleEmptyDirReplacementCandidates(pods, members, oc.MarklogicGroup.Status.Dynamic.Hosts); len(stale) > 0 {
		oc.reconcileDynamicStaleReplacement(h.ml, "ml", 1, hosts, localReady, ready, stale)
		return
	}
	if candidates := oc.dynamicRestartRecoveryCandidates(pods, members, hosts); len(candidates) > 0 {
		oc.reconcileDynamicRestartRecovery(h.ml, "ml", "dynamic", "PT15M", 1, pods, members, hosts, localReady, ready, candidates)
		return
	}
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", "test pass", true, true, true, 1, localReady, ready, hosts); err != nil {
		t.Fatal(err)
	}
}

func dynamicPodMarkedDeleted(t *testing.T, h *drainHarness, uid types.UID) bool {
	t.Helper()
	pod := &corev1.Pod{}
	err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-0", Namespace: drainTestNamespace}, pod)
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return pod.UID != uid || pod.DeletionTimestamp != nil
}

func setDynamicHostRecords(t *testing.T, h *drainHarness, hosts ...marklogicv1.DynamicHostStatus) {
	t.Helper()
	group := h.group()
	group.Status.Dynamic.Hosts = hosts
	if err := h.client.Status().Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
}

func TestRestartRecoveryRecreatesEmptyDirPodOnlyWhenInitDidNotTakeEffect(t *testing.T) {
	defer func(delay time.Duration) { dynamicInitRecheckDelay = delay }(dynamicInitRecheckDelay)
	dynamicInitRecheckDelay = 0
	const initURL = `Post "http://dynamic-0.dynamic.ml.svc.cluster.local:8001/admin/v1/init"`
	timeout := errors.New(initURL + ": context deadline exceeded")
	for _, tc := range []struct {
		name string
		// join runs inside the fake init call and returns its error.
		join            func(ml *drainML) error
		tokenErr        error
		attempts        int32
		deleteFirstPass bool
		deleteRecheck   bool
	}{
		{name: "init rejected as stale host", deleteFirstPass: true, join: func(*drainML) error {
			return errors.New("dynamic host init POST /admin/v1/init returned status 500: <message-code>XDMP-NOHOST</message-code>")
		}},
		{name: "init times out and the host stays absent", deleteRecheck: true, join: func(*drainML) error { return timeout }},
		{name: "init times out but the host joined", join: func(ml *drainML) error {
			ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "2000", Online: true}}
			return timeout
		}},
		{name: "membership unreadable after init failure", join: func(ml *drainML) error {
			ml.listErr = errors.New("connection refused")
			return errors.New("dynamic host init POST /admin/v1/init returned status 500: XDMP-NOHOST")
		}},
		{name: "token request fails", tokenErr: errors.New("connection refused")},
		{name: "init unauthorized", join: func(*drainML) error {
			return errors.New("dynamic host init POST /admin/v1/init returned status 401: unauthorized")
		}},
		{name: "retry budget spent", attempts: dynamicJoinRetryBudget - 1, join: func(*drainML) error { return timeout }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			h.ml.members = nil
			h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", tc.tokenErr }
			h.ml.joinFn = func(hostFQDN, token string) error {
				if tc.join == nil {
					return nil
				}
				return tc.join(h.ml)
			}
			setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "dynamic-0-uid", Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", State: dynamicHostStateJoined, Attempts: tc.attempts})
			podDeleted := func() bool { return dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") }
			pass := func() { restartRecoveryPass(t, h) }

			pass()
			if podDeleted() != tc.deleteFirstPass {
				t.Fatalf("after the failed init: pod deleted=%v, want %v; hosts=%+v", podDeleted(), tc.deleteFirstPass, h.group().Status.Dynamic.Hosts)
			}
			if tc.deleteFirstPass {
				return
			}
			h.ml.listErr = nil
			h.ml.joinFn = func(hostFQDN, token string) error { return timeout }
			pass()
			if podDeleted() != tc.deleteRecheck {
				t.Fatalf("after the membership recheck: pod deleted=%v, want %v; hosts=%+v", podDeleted(), tc.deleteRecheck, h.group().Status.Dynamic.Hosts)
			}
		})
	}
}

func TestStartupTimeoutSkipsPodThatAlreadyStarted(t *testing.T) {
	created := metav1.NewTime(time.Now().Add(-DynamicPodStartupTimeout - time.Hour))
	unready := dynamicReadyPodForTest("dynamic-0", created)
	unready.UID = "uid-current"
	unready.Status.Conditions = nil
	for _, tc := range []struct {
		name     string
		recorded marklogicv1.DynamicHostStatus
		wantFail bool
	}{
		{name: "pod joined before", recorded: marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "uid-current", State: dynamicHostStateJoined}},
		{name: "init outcome still being checked", recorded: marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "uid-current", State: dynamicHostStateRejoinPending,
			PendingInit: &marklogicv1.DynamicHostPendingInit{PodUID: "uid-current"}}},
		{name: "replacement inherited recovery but never started", wantFail: true, recorded: marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "uid-current", State: dynamicHostStateRejoinPending}},
		{name: "earlier pod instance joined", wantFail: true, recorded: marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "uid-old", State: dynamicHostStateJoined}},
		{name: "pod never got ready", wantFail: true, recorded: marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "uid-current", State: dynamicHostStatePending}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &marklogicv1.MarklogicGroup{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
				Status:     marklogicv1.MarklogicGroupStatus{Dynamic: &marklogicv1.DynamicGroupStatus{Hosts: []marklogicv1.DynamicHostStatus{tc.recorded}}},
			}
			hosts := markDynamicPodStartupTimeouts(group, []corev1.Pod{unready}, []marklogicv1.DynamicHostStatus{tc.recorded}, nil, time.Now())
			host, _ := findDynamicHostStatusByPod(hosts, "dynamic-0")
			if failed := host.State == dynamicHostStateFailed; failed != tc.wantFail {
				t.Fatalf("startup timeout marked failed=%v, want %v: %+v", failed, tc.wantFail, host)
			}
		})
	}
}

func TestRestartRecoveryWaitsForRecheckWindowBeforeRecreating(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
	initCalls := 0
	h.ml.joinFn = func(hostFQDN, token string) error {
		initCalls++
		return errors.New(`Post "http://dynamic-0.dynamic.ml.svc.cluster.local:8001/admin/v1/init": context deadline exceeded`)
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "dynamic-0-uid", Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", State: dynamicHostStateJoined})

	restartRecoveryPass(t, h)
	// A pod event can trigger a pass long before the requeue; it must neither delete nor re-send init.
	restartRecoveryPass(t, h)
	if dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") || initCalls != 1 {
		t.Fatalf("an early pass must only wait: deleted=%v initCalls=%d", dynamicPodMarkedDeleted(t, h, "dynamic-0-uid"), initCalls)
	}

	group := h.group()
	group.Status.Dynamic.Hosts[0].PendingInit.RecheckAfter = metav1.NewTime(time.Now().Add(-time.Second))
	if err := h.client.Status().Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	restartRecoveryPass(t, h)
	if !dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") || initCalls != 1 {
		t.Fatalf("after the recheck window a still-absent host must be recreated without another init: initCalls=%d", initCalls)
	}
}

func TestRestartRecoveryDoesNotApplyOldPodsUnknownInitToReplacement(t *testing.T) {
	defer func(delay time.Duration) { dynamicInitRecheckDelay = delay }(dynamicInitRecheckDelay)
	dynamicInitRecheckDelay = 0
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
	initCalls := 0
	h.ml.joinFn = func(hostFQDN, token string) error {
		initCalls++
		h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "2000", Online: true}}
		return nil
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", Attempts: 1,
		State: dynamicHostStateRejoinPending, Message: dynamicInitOutcomeUnknownMessage + ": timeout",
		PendingInit: &marklogicv1.DynamicHostPendingInit{PodUID: "dynamic-0-uid", RecheckAfter: metav1.NewTime(time.Now().Add(-time.Minute))},
	})

	// The old pod is replaced by a same-named pod that is not ready yet.
	h.deletePod("dynamic-0")
	replacement := readyDynamicPod("dynamic-0")
	replacement.UID = "replacement-uid"
	replacement.ResourceVersion = ""
	replacement.Status.Conditions = nil
	if err := h.client.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	restartRecoveryPass(t, h)

	pod := &corev1.Pod{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-0", Namespace: drainTestNamespace}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := h.client.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	restartRecoveryPass(t, h)

	if dynamicPodMarkedDeleted(t, h, pod.UID) || initCalls != 1 {
		t.Fatalf("the replacement must be joined, not recreated because of the old pod's init: deleted=%v initCalls=%d", dynamicPodMarkedDeleted(t, h, pod.UID), initCalls)
	}
	host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
	if host.State != dynamicHostStateRejoined || host.PendingInit != nil {
		t.Fatalf("expected the replacement to rejoin with no pending init: %+v", host)
	}
}

func TestBuildDynamicHostStatusesKeepsRecoveryRecordThroughTermination(t *testing.T) {
	oc := &OperatorContext{MarklogicGroup: &marklogicv1.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
	}}
	records := []marklogicv1.DynamicHostStatus{{
		PodName: "dynamic-0", PodUID: "uid-old", Hostname: "dynamic-0.dynamic.default.svc.cluster.local", HostID: "host-id-old",
		State: dynamicHostStateRejoinPending, Message: "recreating dynamic-0", Attempts: 2,
	}}

	terminating := dynamicReadyPodForTest("dynamic-0", metav1.NewTime(time.Now().Add(-time.Hour)))
	terminating.UID = "uid-old"
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	unreadyTerminating := terminating
	unreadyTerminating.Status.Conditions = nil
	replacement := dynamicReadyPodForTest("dynamic-0", metav1.Now())
	replacement.UID = "uid-new"
	replacement.Status.Conditions = nil

	for _, step := range []struct {
		name string
		pods []corev1.Pod
	}{
		{"terminating and still ready", []corev1.Pod{terminating}},
		{"terminating and unready", []corev1.Pod{unreadyTerminating}},
		{"no pod and no member", nil},
		{"replacement not ready yet", []corev1.Pod{replacement}},
	} {
		records, _, _, _ = oc.buildDynamicHostStatuses(step.pods, nil, records)
		host, found := findDynamicHostStatusByPod(records, "dynamic-0")
		if !found || host.State != dynamicHostStateRejoinPending || host.Attempts != 2 || host.HostID != "host-id-old" {
			t.Fatalf("%s: the recovery record must keep its state, budget and host identity; found=%v host=%+v", step.name, found, host)
		}
	}
}

func TestRestartRecoveryDoesNotCountLeftoverMemberForReplacementPod(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
	initCalls := 0
	h.ml.joinFn = func(hostFQDN, token string) error { initCalls++; return nil }
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "dynamic-0-uid", Hostname: drainPodFQDN("dynamic-0"),
		HostID: "1000", Attempts: 1, State: dynamicHostStateRejoinPending, Message: "recreating dynamic-0",
	})

	// The old pod was recreated; while the replacement starts, a member with its host name shows up
	// (for example the old pod's init committing late).
	h.deletePod("dynamic-0")
	replacement := readyDynamicPod("dynamic-0")
	replacement.UID = "replacement-uid"
	replacement.ResourceVersion = ""
	replacement.Status.Conditions = nil
	if err := h.client.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "3000", Online: true}}
	restartRecoveryPass(t, h)
	host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
	if host.State != dynamicHostStateRejoinPending || host.MemberPodUID != "dynamic-0-uid" || h.group().Status.Dynamic.ReadyReplicas != 0 {
		t.Fatalf("a leftover member must not count for the unready replacement: host=%+v ready=%d", host, h.group().Status.Dynamic.ReadyReplicas)
	}

	pod := &corev1.Pod{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-0", Namespace: drainTestNamespace}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := h.client.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	restartRecoveryPass(t, h)
	if len(h.ml.removed) != 1 || h.ml.removed[0] != "3000" || len(h.ml.members) != 0 {
		t.Fatalf("the leftover member must be removed before the replacement joins: removed=%v members=%v", h.ml.removed, h.ml.members)
	}

	oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
	pods, err := oc.listDynamicPods()
	if err != nil {
		t.Fatal(err)
	}
	hosts, _, ready, joinCandidates := oc.buildDynamicHostStatuses(pods, nil, oc.MarklogicGroup.Status.Dynamic.Hosts)
	host, _ = findDynamicHostStatusByPod(hosts, "dynamic-0")
	if ready != 0 || len(joinCandidates) != 1 || host.Attempts != 1 || initCalls != 0 {
		t.Fatalf("the replacement must still be joined with the recovery budget kept: ready=%d candidates=%d host=%+v initCalls=%d", ready, len(joinCandidates), host, initCalls)
	}
}

func TestBuildDynamicHostStatusesAcceptsMembershipOfSamePodInstance(t *testing.T) {
	oc := &OperatorContext{MarklogicGroup: &marklogicv1.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
	}}
	pod := dynamicReadyPodForTest("dynamic-0", metav1.NewTime(time.Now()))
	pod.UID = "uid-current"
	members := []mlmanage.GroupHost{{Name: "dynamic-0.dynamic.default.svc.cluster.local", HostID: "2000", Online: true}}
	for name, record := range map[string]marklogicv1.DynamicHostStatus{
		"membership recorded for this instance": {MemberPodUID: "uid-current"},
		"init sent to this instance":            {MemberPodUID: "uid-old", PendingInit: &marklogicv1.DynamicHostPendingInit{PodUID: "uid-current"}},
		"record without member pod UID":         {},
	} {
		record.PodName, record.PodUID, record.State, record.HostID = "dynamic-0", "uid-current", dynamicHostStateRejoinPending, "1000"
		hosts, _, ready, _ := oc.buildDynamicHostStatuses([]corev1.Pod{pod}, members, []marklogicv1.DynamicHostStatus{record})
		host, _ := findDynamicHostStatusByPod(hosts, "dynamic-0")
		if host.State != dynamicHostStateJoined || ready != 1 || host.MemberPodUID != "uid-current" {
			t.Errorf("%s: expected the member to count as this pod's host; host=%+v ready=%d", name, host, ready)
		}
	}
}

func TestRestartRecoveryRecordsUnknownInitWhenMembershipIsUnreadable(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
	initCalls := 0
	h.ml.joinFn = func(hostFQDN, token string) error {
		initCalls++
		h.ml.listErr = errors.New("connection refused")
		return errors.New(`Post "http://dynamic-0.dynamic.ml.svc.cluster.local:8001/admin/v1/init": context deadline exceeded`)
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "dynamic-0-uid", Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", State: dynamicHostStateJoined})

	restartRecoveryPass(t, h)
	h.ml.listErr = nil
	restartRecoveryPass(t, h)

	host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
	if initCalls != 1 || host.PendingInit == nil || dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") {
		t.Fatalf("an unknown init must be rechecked, not re-sent: initCalls=%d host=%+v", initCalls, host)
	}
}

func recreateDynamicPodForTest(t *testing.T, h *drainHarness, uid types.UID, ready, deleteOld bool) {
	t.Helper()
	if deleteOld {
		h.deletePod("dynamic-0")
	}
	replacement := readyDynamicPod("dynamic-0")
	replacement.UID = uid
	replacement.ResourceVersion = ""
	replacement.CreationTimestamp = metav1.Now()
	if !ready {
		replacement.Status.Conditions = nil
	}
	if err := h.client.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
}

func makeDynamicPodReadyForTest(t *testing.T, h *drainHarness) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-0", Namespace: drainTestNamespace}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := h.client.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

// joinReplacementForTest checks that the replacement is a join candidate that kept the recovery
// budget, then lets it run its own init.
func joinReplacementForTest(t *testing.T, h *drainHarness, wantAttempts int32) marklogicv1.DynamicHostStatus {
	t.Helper()
	oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
	pods, err := oc.listDynamicPods()
	if err != nil {
		t.Fatal(err)
	}
	members, _ := h.ml.ListGroupHosts(context.Background(), "dynamic")
	hosts, _, _, joinCandidates := oc.buildDynamicHostStatuses(pods, members, oc.MarklogicGroup.Status.Dynamic.Hosts)
	host, _ := findDynamicHostStatusByPod(hosts, "dynamic-0")
	if len(joinCandidates) != 1 || host.Attempts != wantAttempts {
		t.Fatalf("the replacement must be a join candidate with the recovery budget kept: candidates=%d host=%+v", len(joinCandidates), host)
	}
	if _, err := joinDynamicPodForTest(oc, h.ml, "ml", "dynamic", drainPodFQDN("dynamic-0")); err != nil {
		t.Fatal(err)
	}
	return host
}

func assertDynamicNotReady(t *testing.T, h *drainHarness, step string) {
	t.Helper()
	status := h.group().Status.Dynamic
	if status.Phase == dynamicPhaseIdle || status.ReadyReplicas != 0 {
		t.Fatalf("%s: a leftover member must not make the group Idle/ready: phase=%s ready=%d hosts=%+v", step, status.Phase, status.ReadyReplicas, status.Hosts)
	}
}

func TestRestartRecoveryKeepsRecordWhenLeftoverMemberAppearsWithoutAnyPod(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
	initCalls := 0
	h.ml.joinFn = func(hostFQDN, token string) error {
		initCalls++
		h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
		return nil
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "old-uid", MemberPodUID: "old-uid", Hostname: drainPodFQDN("dynamic-0"),
		HostID: "1000", Attempts: 1, State: dynamicHostStateRejoinPending, Message: "recreating dynamic-0",
	})

	// The old pod is gone and the replacement does not exist yet, but the old member shows up.
	h.deletePod("dynamic-0")
	h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "3000", Online: true}}
	restartRecoveryPass(t, h)
	host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
	if host.State != dynamicHostStateRejoinPending || host.MemberPodUID != "old-uid" || host.Attempts != 1 {
		t.Fatalf("the recovery record must survive a pod-less pass with a visible old member: %+v", host)
	}

	recreateDynamicPodForTest(t, h, "replacement-uid", false, false)
	restartRecoveryPass(t, h)
	assertDynamicNotReady(t, h, "replacement starting")
	makeDynamicPodReadyForTest(t, h)
	restartRecoveryPass(t, h)
	if len(h.ml.removed) != 1 || h.ml.removed[0] != "3000" || len(h.ml.members) != 0 {
		t.Fatalf("the leftover member must be removed once the replacement is ready: removed=%v members=%v", h.ml.removed, h.ml.members)
	}
	joinReplacementForTest(t, h, 1)
	if initCalls != 1 || len(h.ml.members) != 1 {
		t.Fatalf("the replacement must run its own init exactly once: initCalls=%d members=%v", initCalls, h.ml.members)
	}
}

func TestRestartRecoveryRetriesFailedRemovalOfLeftoverMember(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
	initCalls := 0
	h.ml.joinFn = func(hostFQDN, token string) error {
		initCalls++
		h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
		return nil
	}
	lastUpdated := metav1.NewTime(time.Now().Add(-time.Hour))
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "old-uid", MemberPodUID: "old-uid", Hostname: drainPodFQDN("dynamic-0"),
		HostID: "3000", Attempts: 0, State: dynamicHostStateJoined, LastUpdated: &lastUpdated,
	})
	recreateDynamicPodForTest(t, h, "replacement-uid", true, true)
	h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "3000", Online: true}}

	// The first removal of the old member fails and does not take effect on the server.
	h.ml.removeErr = errors.New("connection refused")
	restartRecoveryPass(t, h)
	if len(h.ml.members) != 1 {
		t.Fatalf("the injected failure must leave the member in place: %v", h.ml.members)
	}
	assertDynamicNotReady(t, h, "after the failed removal")

	h.ml.removeErr = nil
	restartRecoveryPass(t, h)
	if len(h.ml.removed) != 2 || len(h.ml.members) != 0 {
		t.Fatalf("the removal must be retried until the leftover member is gone: removed=%v members=%v", h.ml.removed, h.ml.members)
	}
	joinReplacementForTest(t, h, 0)
	if initCalls != 1 || len(h.ml.members) != 1 {
		t.Fatalf("the replacement must run its own init exactly once: initCalls=%d members=%v", initCalls, h.ml.members)
	}
}

func TestRestartRecoveryPreservesLeftoverOwnershipAfterRemovalFails(t *testing.T) {
	for _, test := range []struct {
		name    string
		replace bool
		exhaust bool
	}{
		{name: "replacement disappears during a removal retry", replace: true},
		{name: "removal budget is exhausted", exhaust: true},
		{name: "replacement disappears after the removal budget is exhausted", replace: true, exhaust: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			ctx := context.Background()
			h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "3000", Online: true}}
			h.ml.removeErr = errors.New("connection refused")
			initCalls := 0
			h.ml.requestTokenFn = func(string, string, string, string) (string, error) { return "token", nil }
			h.ml.joinFn = func(hostFQDN, token string) error {
				initCalls++
				h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
				return nil
			}
			setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
				PodName: "dynamic-0", PodUID: "old-uid", MemberPodUID: "old-uid", HostID: "1000", State: dynamicHostStateRejoinPending,
			})
			pass := func() {
				t.Helper()
				oc := &OperatorContext{Ctx: ctx, Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
				if step := oc.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 1); step.Completed() {
					if _, err := step.Output(); err != nil {
						t.Fatal(err)
					}
				}
			}
			assertLeftoverOwner := func(wantState string, wantAttempts int32) {
				t.Helper()
				host, found := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
				if !found || host.State != wantState || host.MemberPodUID != "old-uid" || host.HostID != "3000" || host.RemovalAttempts != wantAttempts || host.Attempts != 0 {
					t.Fatalf("lost leftover ownership or retry state: %+v", host)
				}

				assertDynamicNotReady(t, h, wantState)
			}

			wantState, attempts := dynamicHostStateRemoving, int32(1)
			if test.exhaust {
				wantState, attempts = dynamicHostStateFailed, dynamicRemoveRetryBudget
			}
			for i := int32(0); i < attempts; i++ {
				pass()
			}
			assertLeftoverOwner(wantState, attempts)
			if len(h.ml.removed) != int(attempts) || initCalls != 0 {
				t.Fatalf("unexpected removal or join calls: removals=%v init=%d", h.ml.removed, initCalls)
			}

			if test.replace {
				h.deletePod("dynamic-0")
				pass()
				assertLeftoverOwner(wantState, attempts)
				recreateDynamicPodForTest(t, h, "replacement-uid", false, false)
				pass()
				assertLeftoverOwner(wantState, attempts)
				makeDynamicPodReadyForTest(t, h)
			}

			callsBefore := len(h.ml.removed)
			if callsBefore != int(attempts) {
				t.Fatalf("must not retry while the replacement is absent or unready: removals=%v", h.ml.removed)
			}
			h.ml.removeErr = nil
			pass()
			if test.exhaust {
				assertLeftoverOwner(wantState, attempts)
				if h.group().Status.Dynamic.Phase != dynamicPhaseDegraded || len(h.ml.removed) != callsBefore || initCalls != 0 {
					t.Fatalf("exhaustion must stay degraded and stop both removal and join: phase=%s removals=%v init=%d", h.group().Status.Dynamic.Phase, h.ml.removed, initCalls)
				}
				return
			}
			if len(h.ml.removed) != callsBefore+1 || len(h.ml.members) != 0 || initCalls != 0 {
				t.Fatalf("must remove the leftover before joining: removals=%v members=%v init=%d", h.ml.removed, h.ml.members, initCalls)
			}
			pass()
			status := h.group().Status.Dynamic
			host, _ := findDynamicHostStatusByPod(status.Hosts, "dynamic-0")
			if status.Phase != dynamicPhaseIdle || status.ReadyReplicas != 1 || host.MemberPodUID != "replacement-uid" || host.HostID != "4000" || initCalls != 1 {
				t.Fatalf("only the new pod's verified join should become ready: status=%+v init=%d", status, initCalls)
			}
		})
	}
}

func joinDynamicPodForTest(oc *OperatorContext, management mlmanage.Client, cluster, group, fqdn string) (mlmanage.GroupHost, error) {
	return oc.joinDynamicPod(management, cluster, group, fqdn, "PT15M", func(token string) error {
		return management.JoinDynamicHost(oc.Ctx, fqdn, "", token)
	})
}

func TestRestartRecoveryDoesNotRemoveReplacementsOwnMemberWhenInitResultIsLost(t *testing.T) {
	for _, tc := range []struct {
		name string
		// afterInit runs inside the successful init call and returns the status write or read failure that follows.
		afterInit func(ml *drainML)
		// loseStatusWrite puts the persisted record back to what was written before the init was sent.
		loseStatusWrite bool
	}{
		{name: "membership read fails with a transient error", afterInit: func(ml *drainML) { ml.listErr = errors.New("connection refused") }},
		{name: "membership read fails with a non-transient error", afterInit: func(ml *drainML) { ml.listErr = errors.New("unexpected end of JSON input") }},
		{name: "membership read succeeds but the status write is lost", afterInit: func(*drainML) {}, loseStatusWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			h.ml.members = nil
			h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
			inits := 0
			var beforeInit marklogicv1.DynamicHostStatus // the record persisted just before init is sent
			h.ml.joinFn = func(hostFQDN, token string) error {
				inits++
				beforeInit = h.group().Status.Dynamic.Hosts[0]
				h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
				tc.afterInit(h.ml)
				return nil
			}
			setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
				PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "old-uid", Hostname: drainPodFQDN("dynamic-0"),
				HostID: "1000", Attempts: 1, State: dynamicHostStateRejoinPending,
			})

			restartRecoveryPass(t, h)
			if beforeInit.MemberPodUID != "dynamic-0-uid" {
				t.Fatalf("the owner must be recorded before init is sent: %+v", beforeInit)
			}
			h.ml.listErr = nil
			if tc.loseStatusWrite {
				setDynamicHostRecords(t, h, beforeInit) // everything written after the init is lost
			}
			for i := 0; i < 3; i++ {
				restartRecoveryPass(t, h)
			}
			if len(h.ml.removed) != 0 || len(h.ml.members) != 1 {
				t.Fatalf("the replacement's own member must not be removed: removed=%v members=%v", h.ml.removed, h.ml.members)
			}
			if inits != 1 {
				t.Fatalf("init must not be sent again: %d", inits)
			}
			host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
			if h.group().Status.Dynamic.ReadyReplicas != 1 || host.State != dynamicHostStateJoined && host.State != dynamicHostStateRejoined {
				t.Fatalf("the replacement's member must count as joined: ready=%d host=%+v", h.group().Status.Dynamic.ReadyReplicas, host)
			}
		})
	}
}

func TestStaleRemovalThatReturnsSuccessWithoutEffectIsBounded(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	member := mlmanage.GroupHost{Name: drainPodFQDN("dynamic-0"), HostID: "3000", Online: true}
	h.ml.members = []mlmanage.GroupHost{member}
	h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
	initCalls := 0
	h.ml.joinFn = func(hostFQDN, token string) error { initCalls++; return nil }
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "old-uid", Hostname: drainPodFQDN("dynamic-0"),
		HostID: "3000", State: dynamicHostStateRejoinPending,
	})

	for i := 0; i < 10 && h.group().Status.Dynamic.Phase != dynamicPhaseDegraded; i++ {
		restartRecoveryPass(t, h)
		h.ml.members = []mlmanage.GroupHost{member} // the list keeps showing the member
	}
	status := h.group().Status.Dynamic
	host, _ := findDynamicHostStatusByPod(status.Hosts, "dynamic-0")
	if len(h.ml.removed) != int(dynamicRemoveRetryBudget) || host.State != dynamicHostStateFailed || status.Phase != dynamicPhaseDegraded || status.ReadyReplicas != 0 || initCalls != 0 {
		t.Fatalf("removals must stop at the budget and end Degraded without init: removed=%d host=%+v phase=%s ready=%d init=%d", len(h.ml.removed), host, status.Phase, status.ReadyReplicas, initCalls)
	}
	// Terminal: further passes neither remove the member again nor join the replacement.
	for i := 0; i < 3; i++ {
		restartRecoveryPass(t, h)
		h.ml.members = []mlmanage.GroupHost{member}
	}
	if len(h.ml.removed) != int(dynamicRemoveRetryBudget) || initCalls != 0 {
		t.Fatalf("a terminal failure must not restart removals or init: removed=%d init=%d", len(h.ml.removed), initCalls)
	}
}

func TestStaleRemovalCountResetsOnceTheMemberIsGone(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "3000", Online: true}}
	h.ml.requestTokenFn = func(clusterName, groupName, hostFQDN, duration string) (string, error) { return "token", nil }
	h.ml.joinFn = func(hostFQDN, token string) error {
		h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
		return nil
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "old-uid", Hostname: drainPodFQDN("dynamic-0"),
		HostID: "3000", State: dynamicHostStateRejoinPending,
	})

	restartRecoveryPass(t, h) // the first removal takes effect; the list is now empty
	if host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0"); host.RemovalAttempts != 1 {
		t.Fatalf("a successful removal is counted until the next pass confirms it: %+v", host)
	}
	restartRecoveryPass(t, h) // confirms the member is gone
	host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
	if host.RemovalAttempts != 0 || len(h.ml.removed) != 1 {
		t.Fatalf("the count must reset once the member is gone: removed=%v host=%+v", h.ml.removed, host)
	}
	joinReplacementForTest(t, h, 0) // and the replacement is then joined with its own init
}

func TestOrdinaryJoinClaimsMemberOwnerBeforeInit(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	h.ml.requestTokenFn = func(string, string, string, string) (string, error) { return "token", nil }
	var beforeInit marklogicv1.DynamicHostStatus
	h.ml.joinFn = func(hostFQDN, token string) error {
		beforeInit = h.group().Status.Dynamic.Hosts[0]
		h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
		h.ml.listErr = errors.New("connection refused") // the result of this init is lost
		return nil
	}
	// After a stale removal the replacement is an ordinary join candidate; the record still names the old owner.
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "old-uid", Hostname: drainPodFQDN("dynamic-0"),
		State: dynamicHostStatePending, Message: "stale host membership removed; waiting for token-based rejoin",
	})
	oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
	oc.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 1)
	if beforeInit.MemberPodUID != "dynamic-0-uid" {
		t.Fatalf("the join must record this pod as the member owner before init is sent: %+v", beforeInit)
	}

	h.ml.listErr = nil
	setDynamicHostRecords(t, h, beforeInit) // everything written after the init is lost
	restartRecoveryPass(t, h)
	if len(h.ml.removed) != 0 || len(h.ml.members) != 1 {
		t.Fatalf("the replacement's own member must not be removed: removed=%v members=%v", h.ml.removed, h.ml.members)
	}
}

func TestRestartRecoveryDoesNotClaimOldMemberWhenTokenRequestFails(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	inits := 0
	h.ml.joinFn = func(string, string) error { inits++; return nil }
	h.ml.requestTokenFn = func(string, string, string, string) (string, error) {
		h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "3000", Online: true}}
		return "", errors.New("connection refused")
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "old-uid", HostID: "3000", State: dynamicHostStateRejoinPending,
	})

	if err := runRecoveryLifecycleForTest(h); err != nil {
		t.Fatal(err)
	}
	host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
	if inits != 0 || host.MemberPodUID != "old-uid" {
		t.Fatalf("token failure changed the owner without sending init: host=%+v init=%d", host, inits)
	}
	if err := runRecoveryLifecycleForTest(h); err != nil {
		t.Fatal(err)
	}
	assertDynamicNotReady(t, h, "late member after token failure")
	if inits != 0 || len(h.ml.removed) != 1 || h.ml.removed[0] != "3000" {
		t.Fatalf("the old member must be removed first: init=%d removed=%v", inits, h.ml.removed)
	}
}

func TestRestartRecoveryDoesNotCreditOldMemberAfterRejectedInit(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	inits := 0
	h.ml.requestTokenFn = func(string, string, string, string) (string, error) { return "token", nil }
	h.ml.joinFn = func(hostFQDN, _ string) error {
		inits++
		h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "3000", Online: true}}
		return errors.New("dynamic host init POST /admin/v1/init returned status 500: XDMP-NOHOST")
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "old-uid", HostID: "3000", State: dynamicHostStateRejoinPending,
	})

	if err := runRecoveryLifecycleForTest(h); err != nil {
		t.Fatal(err)
	}
	assertDynamicNotReady(t, h, "old member returned after rejected init")
	host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
	if host.MemberPodUID != "old-uid" || dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") {
		t.Fatalf("must retain the old member's owner and wait for removal: %+v", host)
	}
	if err := runRecoveryLifecycleForTest(h); err != nil {
		t.Fatal(err)
	}
	if inits != 1 || len(h.ml.removed) != 1 || h.ml.removed[0] != "3000" {
		t.Fatalf("must remove the old member before attempting another init: init=%d removed=%v", inits, h.ml.removed)
	}
}

func TestRestartRecoveryDoesNotSendInitForPodReplacedDuringTokenRequest(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	inits := 0
	h.ml.joinFn = func(hostFQDN, _ string) error {
		inits++
		h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
		return nil
	}
	h.ml.requestTokenFn = func(string, string, string, string) (string, error) {
		recreateDynamicPodForTest(t, h, "replacement-uid", true, true)
		return "token", nil
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "old-uid", HostID: "3000", State: dynamicHostStateRejoinPending,
	})

	if err := runRecoveryLifecycleForTest(h); err == nil {
		t.Fatal("expected the stale observation to stop init")
	}
	host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
	if inits != 0 || host.MemberPodUID != "old-uid" {
		t.Fatalf("must not send init or claim ownership for the obsolete observation: init=%d host=%+v", inits, host)
	}

	h.ml.requestTokenFn = func(string, string, string, string) (string, error) { return "token", nil }
	if err := runRecoveryLifecycleForTest(h); err != nil {
		t.Fatal(err)
	}
	status := h.group().Status.Dynamic
	host, _ = findDynamicHostStatusByPod(status.Hosts, "dynamic-0")
	if inits != 1 || len(h.ml.removed) != 0 || status.ReadyReplicas != 1 || host.MemberPodUID != "replacement-uid" {
		t.Fatalf("fresh reconciliation should join the current Pod once: init=%d removed=%v status=%+v", inits, h.ml.removed, status)
	}
}

func TestPVCInitRechecksPodAfterTokenRequest(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, true)
			h.ml.members = nil
			const name = "dynamic-0"
			if restart {
				setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
					PodName: name, PodUID: "dynamic-0-uid", MemberPodUID: "dynamic-0-uid", HostID: "3000", State: dynamicHostStateJoined,
				})
				if err := batchv1.AddToScheme(h.client.Scheme()); err != nil {
					t.Fatal(err)
				}
				job := &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{Namespace: drainTestNamespace, Name: dynamicPVCRestartCleanupJobName("dynamic", name)},
					Status:     batchv1.JobStatus{Succeeded: 1},
				}
				if err := h.client.Create(t.Context(), job); err != nil {
					t.Fatal(err)
				}
			}
			tokens, joins := 0, 0
			h.ml.requestTokenFn = func(_, _, fqdn, _ string) (string, error) {
				tokens++
				if fqdn != drainPodFQDN(name) {
					t.Fatalf("unexpected token host %s", fqdn)
				}
				if tokens == 1 {
					// Same DNS name and IP, but a different Pod.
					recreateDynamicPodForTest(t, h, "replacement", true, true)
					return "stale", nil
				}
				return "fresh", nil
			}
			h.ml.joinFn = func(fqdn, token string) error {
				joins++
				if token != "fresh" || fqdn != drainPodFQDN(name) || h.ml.joinIP != "192.0.2.11" {
					t.Errorf("init reached wrong target or used stale token: %s %s", fqdn, h.ml.joinIP)
				}
				host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, name)
				if host.MemberPodUID != "replacement" || host.PendingInit != nil {
					t.Errorf("unexpected PVC checkpoint: %+v", host)
				}
				h.ml.members = []mlmanage.GroupHost{{Name: fqdn, HostID: "4000", Online: true}}
				return nil
			}
			var preparation *dynamicInitPreparationError
			if err := runRecoveryLifecycleForTest(h); !errors.As(err, &preparation) || joins != 0 || tokens != 1 {
				t.Fatalf("obsolete observation must not send init: tokens=%d joins=%d err=%v", tokens, joins, err)
			}
			pod := makeDynamicPodReadyForTest(t, h)
			pod.Status.PodIP = "192.0.2.11"
			if err := h.client.Status().Update(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			// Reattaching an existing PVC member does not require another init.
			recreateDynamicPodForTest(t, h, "reattached", true, true)
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			status := h.group().Status.Dynamic
			host, _ := findDynamicHostStatusByPod(status.Hosts, name)
			if tokens != 2 || joins != 1 || len(h.ml.removed) != 0 || status.ReadyReplicas != 1 ||
				host.MemberPodUID != "reattached" || host.HostID != "4000" || host.PendingInit != nil {
				t.Fatalf("expected one join and retained PVC membership: tokens=%d joins=%d removed=%v host=%+v", tokens, joins, h.ml.removed, host)
			}
		})
	}
}

func TestDynamicInitRequiresLivePodAddress(t *testing.T) {
	for _, tc := range []struct {
		ip string
		ok bool
	}{
		{"", false}, {"not-an-ip", false}, {"0.0.0.0", false}, {"::1", false},
		{"10.0.0.7", true}, {"fd00::7", true},
	} {
		t.Run("address="+tc.ip, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, true)
			pod := readyDynamicPod("dynamic-0")
			// The cached Pod still has its original address.
			live := newDrainHarness(t, 1, 1, true)
			current := makeDynamicPodReadyForTest(t, live)
			current.Status.PodIP = tc.ip
			if err := live.client.Status().Update(t.Context(), current); err != nil {
				t.Fatal(err)
			}
			oc := OperatorContext{Ctx: t.Context(), Client: h.client, APIReader: live.client, MarklogicGroup: h.group()}
			hosts := []marklogicv1.DynamicHostStatus{{PodName: pod.Name, PodUID: string(pod.UID), MemberPodUID: "prior"}}
			writes, calls := 0, 0
			h.ml.joinFn = func(_, _ string) error { calls++; return nil }
			send := oc.dynamicInitDispatch(h.ml, *pod, drainPodFQDN(pod.Name), hosts, func() error { writes++; return nil })
			err := send("fixture")
			var prep *dynamicInitPreparationError
			if tc.ok {
				if err != nil || calls != 1 || writes != 1 || h.ml.joinIP != tc.ip || hosts[0].PendingInit != nil {
					t.Fatalf("expected live Pod IP, got %s: calls=%d writes=%d err=%v", h.ml.joinIP, calls, writes, err)
				}
			} else if !errors.As(err, &prep) || calls != 0 || writes != 0 || hosts[0].MemberPodUID != "prior" {
				t.Fatalf("invalid destination: calls=%d writes=%d host=%+v err=%v", calls, writes, hosts[0], err)
			}
		})
	}
}

func TestStaleRemovalSharesBudgetAndRejoinsAfterConfirmedAbsence(t *testing.T) {
	for _, test := range []struct {
		name   string
		legacy bool
		errors int32
	}{
		{name: "legacy state with no UIDs", legacy: true},
		{name: "mixed error and no-effect outcomes", errors: dynamicRemoveRetryBudget - 1},
		{name: "only removal errors before manual cleanup", errors: dynamicRemoveRetryBudget},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			member := mlmanage.GroupHost{Name: drainPodFQDN("dynamic-0"), HostID: "3000", Online: true}
			inits := 0
			h.ml.requestTokenFn = func(string, string, string, string) (string, error) { return "token", nil }
			h.ml.joinFn = func(hostFQDN, _ string) error {
				inits++
				h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
				return nil
			}
			previous := marklogicv1.DynamicHostStatus{
				PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "old-uid", HostID: member.HostID, State: dynamicHostStateRejoinPending,
			}
			if test.legacy {
				recreateDynamicPodForTest(t, h, "replacement-uid", true, true)
				old := metav1.NewTime(time.Now().Add(-time.Hour))
				previous.PodUID, previous.MemberPodUID, previous.State, previous.LastUpdated = "", "", dynamicHostStateJoined, &old
			}
			setDynamicHostRecords(t, h, previous)

			for i := int32(0); i <= dynamicRemoveRetryBudget+1; i++ {
				h.ml.members = []mlmanage.GroupHost{member} // Removal responses need not establish absence.
				if i < test.errors {
					h.ml.removeErr = errors.New("connection refused")
				} else {
					h.ml.removeErr = nil
				}
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				assertDynamicNotReady(t, h, "stale member still visible")
			}
			host, _ := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, "dynamic-0")
			if inits != 0 || len(h.ml.removed) != int(dynamicRemoveRetryBudget) || host.State != dynamicHostStateFailed || host.HostID != member.HostID || host.Attempts != 0 {
				t.Fatalf("must stop at one removal budget without spending join attempts: init=%d removed=%v host=%+v", inits, h.ml.removed, host)
			}

			h.ml.members = nil
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			status := h.group().Status.Dynamic
			host, _ = findDynamicHostStatusByPod(status.Hosts, "dynamic-0")
			if inits != 1 || len(h.ml.removed) != int(dynamicRemoveRetryBudget) || status.Phase != dynamicPhaseIdle || status.ReadyReplicas != 1 || host.HostID != "4000" || host.RemovalAttempts != 0 {
				t.Fatalf("confirmed absence should allow the same Pod to join: init=%d removed=%v status=%+v", inits, h.ml.removed, status)
			}
		})
	}
}

func runRecoveryLifecycleForTest(h *drainHarness) error {
	oc := &OperatorContext{Ctx: context.Background(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
	step := oc.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 1)
	if step.Completed() {
		_, err := step.Output()
		return err
	}
	return nil
}

func TestLegacyRecordKeepsStaleMemberEvidenceAcrossPersistedPasses(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.requestTokenFn = func(string, string, string, string) (string, error) { return "token", nil }
	initCalls := 0
	h.ml.joinFn = func(hostFQDN, token string) error {
		initCalls++
		h.ml.members = []mlmanage.GroupHost{{Name: hostFQDN, HostID: "4000", Online: true}}
		return nil
	}
	// A record written by 1.3.1: no pod UID and no member owner.
	lastUpdated := metav1.NewTime(time.Now().Add(-time.Hour))
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", State: dynamicHostStateJoined, LastUpdated: &lastUpdated,
	})
	h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "1000", Online: true}}

	// The pod is replaced; the replacement is not ready yet and the old member is still listed.
	recreateDynamicPodForTest(t, h, "replacement-uid", false, true)
	restartRecoveryPass(t, h)
	assertDynamicNotReady(t, h, "replacement still starting")
	restartRecoveryPass(t, h)
	assertDynamicNotReady(t, h, "second pass while still starting")

	makeDynamicPodReadyForTest(t, h)
	restartRecoveryPass(t, h)
	assertDynamicNotReady(t, h, "replacement ready, old member still listed")
	if len(h.ml.removed) != 1 || h.ml.removed[0] != "1000" {
		t.Fatalf("the old member must be removed once the replacement is ready: removed=%v", h.ml.removed)
	}
	restartRecoveryPass(t, h) // confirms the member is gone
	joinReplacementForTest(t, h, 0)
	if initCalls != 1 {
		t.Fatalf("the replacement must run its own init exactly once, got %d", initCalls)
	}
}

func TestStartupTimeoutIgnoresPodWhoseMemberOwnerIsThisInstance(t *testing.T) {
	created := metav1.NewTime(time.Now().Add(-DynamicPodStartupTimeout - time.Hour))
	pod := dynamicReadyPodForTest("dynamic-0", created)
	pod.UID = "uid-current"
	pod.Status.Conditions = nil
	// A joined pod lost readiness and membership: the first pass already persisted pending.
	record := marklogicv1.DynamicHostStatus{PodName: "dynamic-0", PodUID: "uid-current", MemberPodUID: "uid-current", State: dynamicHostStatePending}
	group := &marklogicv1.MarklogicGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec:       marklogicv1.MarklogicGroupSpec{Name: "dynamic", ClusterDomain: "cluster.local", IsDynamic: true},
		Status:     marklogicv1.MarklogicGroupStatus{Dynamic: &marklogicv1.DynamicGroupStatus{Hosts: []marklogicv1.DynamicHostStatus{record}}},
	}
	for pass := 1; pass <= 3; pass++ {
		hosts := markDynamicPodStartupTimeouts(group, []corev1.Pod{pod}, []marklogicv1.DynamicHostStatus{record}, nil, time.Now())
		if host, _ := findDynamicHostStatusByPod(hosts, "dynamic-0"); host.State == dynamicHostStateFailed {
			t.Fatalf("pass %d: a pod that already joined must not hit the startup timeout: %+v", pass, host)
		}
	}
}

func TestRestartRecoveryCertificateFailureNeverRecreatesPod(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "secret-token", nil }
	// net/http includes the URL even though the handshake failed before any POST.
	certErr := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	h.ml.joinFn = func(_, _ string) error {
		return fmt.Errorf("Post https://192.0.2.1:8001/admin/v1/init: %w", certErr)
	}
	setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
		PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "previous-owner",
		Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", State: dynamicHostStateJoined,
	})
	for i := 0; i < 2; i++ {
		restartRecoveryPass(t, h)
		host := h.group().Status.Dynamic.Hosts[0]
		if host.PendingInit != nil || host.MemberPodUID != "previous-owner" || dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") {
			t.Fatalf("unsent init changed member ownership or scheduled recovery: %+v", host)
		}
		if !strings.Contains(host.Message, "certificate") || strings.Contains(host.Message, "secret-token") {
			t.Fatalf("missing or unsafe certificate diagnosis: %s", host.Message)
		}
	}
}

// Exercise the real HTTP client. Even an unsent request can have a URL error
// containing the init endpoint. Let the recheck window expire between passes.
func TestDynamicInitDispatchRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr string
		sent    bool
	}{
		{"dial refused", "connection refused", false},
		{"HTTPS to plain HTTP", "HTTP response to HTTPS client", false},
		{"TLS negotiation", "protocol version", false},
		{"untrusted certificate", "certificate", false},
		{"lost response", "EOF", true},
		{"malformed token response", "token-expired", true},
		{"malformed status header", "/admin/v1/init returned status 500", true},
		{"malformed auth header", "/admin/v1/init returned status 401", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/admin/v1/init" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				posts.Add(1)
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				// A transport diagnostic quoting malformed data cannot
				// confirm that MarkLogic rejected the request.
				var invalid string
				switch tc.name {
				case "malformed token response":
					invalid = "token-expired\r\n\r\n"
				case "malformed status header":
					invalid = "HTTP/1.1 200 OK\r\n/admin/v1/init returned status 500 token expired\r\n\r\n"
				case "malformed auth header":
					invalid = "HTTP/1.1 200 OK\r\n/admin/v1/init returned status 401 token expired\r\n\r\n"
				}
				if invalid != "" {
					if _, err := io.WriteString(conn, invalid); err != nil {
						t.Error(err)
					}
				}
				conn.Close()
			}))
			if tc.name == "TLS negotiation" || tc.name == "untrusted certificate" {
				server.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}
			if tc.name == "TLS negotiation" {
				tr.TLSClientConfig.MinVersion = tls.VersionTLS13
			}
			tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				if tc.name == "dial refused" {
					return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
				}
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			defer tr.CloseIdleConnections()
			c := mlmanage.NewClient(mlmanage.ClientOptions{
				Host: "bootstrap", UseTLS: !tc.sent, HTTPClient: &http.Client{Transport: tr, Timeout: 5 * time.Second},
			})
			attempts := 0
			join := func(host, token string) error {
				attempts++
				err := c.JoinDynamicHost(t.Context(), host, "192.0.2.1", token)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected %q, got %v", tc.wantErr, err)
				}
				return err
			}
			h := newDrainHarness(t, 1, 1, false)
			h.ml.members = nil
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "secret-token", nil }
			h.ml.joinFn = join
			setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
				PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: "previous-owner",
				Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", State: dynamicHostStateJoined,
			})
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			group := h.group()
			first := group.Status.Dynamic.Hosts[0]
			if first.PendingInit != nil {
				first.PendingInit.RecheckAfter = metav1.NewTime(time.Now().Add(-time.Second))
				if err := h.client.Status().Update(t.Context(), group); err != nil {
					t.Fatal(err)
				}
			}
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			after := h.group().Status.Dynamic.Hosts[0]
			deleted := dynamicPodMarkedDeleted(t, h, "dynamic-0-uid")
			if attempts == 0 || strings.Contains(first.Message, "secret-token") {
				t.Fatal("missing init attempt or leaked token")
			}
			if tc.sent {
				if attempts != 1 || posts.Load() != 1 || first.PendingInit == nil || first.PendingInit.PodUID != "dynamic-0-uid" || first.MemberPodUID != dynamicUnconfirmedReplacement || !deleted {
					t.Fatalf("lost response bypassed recheck: attempts=%d posts=%d deleted=%t first=%+v", attempts, posts.Load(), deleted, first)
				}
			} else if posts.Load() != 0 || first.PendingInit != nil || after.PendingInit != nil || first.MemberPodUID != "previous-owner" || after.MemberPodUID != "previous-owner" || deleted {
				t.Fatalf("unsent init: posts=%d pending=%v owner=%q deleted=%t", posts.Load(), first.PendingInit != nil, first.MemberPodUID, deleted)
			}
			if !tc.sent {
				initial := newDrainHarness(t, 1, 1, false)
				initial.ml.members = nil
				initial.ml.requestTokenFn, initial.ml.joinFn = h.ml.requestTokenFn, join
				if err := runRecoveryLifecycleForTest(initial); err != nil {
					t.Fatal(err)
				}
				if host := initial.group().Status.Dynamic.Hosts[0]; host.MemberPodUID != "" || host.PendingInit != nil || posts.Load() != 0 {
					t.Fatalf("unsent first join claimed membership: %+v", host)
				}
			}
		})
	}
}

func TestRestartRecoveryDoesNotCreditOldHostAfterStatusWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		name, owner, observed string
		sent, delayed         bool
		wantReady             int32
	}{
		{"old member after failed handshake", "previous-owner", "1000", false, false, 0},
		{"old member after intermediate retry", "previous-owner", "1000", false, true, 0},
		{"original pod still owns member", "dynamic-0-uid", "1000", false, false, 1},
		{"replacement joined before response lost", "previous-owner", "4000", true, false, 1},
		{"replacement became visible after retry", "previous-owner", "4000", true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			h.ml.members = nil
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			patchErr := errors.New("status unavailable after init")
			h.ml.joinFn = func(_, _ string) error {
				h.failNext = func(client.Object) error { return patchErr }
				if tc.sent {
					return errors.New("dynamic host init POST /admin/v1/init: EOF")
				}
				return &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
			}
			setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
				PodName: "dynamic-0", PodUID: "dynamic-0-uid", MemberPodUID: tc.owner,
				Hostname: drainPodFQDN("dynamic-0"), HostID: "1000", State: dynamicHostStateJoined,
			})
			if err := runRecoveryLifecycleForTest(h); !errors.Is(err, patchErr) {
				t.Fatalf("status write failure not surfaced: %v", err)
			}
			h.failNext = nil
			if tc.delayed {
				h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "", errors.New("connection refused") }
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
			}
			h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: tc.observed, Online: true}}
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			status := h.group().Status.Dynamic
			if status.ReadyReplicas != tc.wantReady || routableDynamicMember(status.Hosts[0]) != (tc.wantReady == 1) ||
				(tc.wantReady == 1 && len(h.ml.removed) != 0) || dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") {
				t.Fatalf("wrong membership after lost status: ready=%d removed=%v host=%+v", status.ReadyReplicas, h.ml.removed, status.Hosts[0])
			}
		})
	}
}

func TestLegacyDynamicMembershipSurvivesAnEmptyObservation(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		oldUID                types.UID
		recordBeforePod, join bool
		hostID                string
		wantReady             int32
	}{
		{"old ID returns before token", "", true, false, "1000", 0},
		{"old pod UID without member owner", "previous", false, false, "1000", 0},
		{"same UID overrides earlier timestamp", "replacement", true, false, "1000", 1},
		{"original pod still owns member", "", false, false, "1000", 1},
		{"new ID after upgrade join", "", true, true, "4000", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			recreateDynamicPodForTest(t, h, "replacement", true, true)
			updated := time.Now().Add(time.Hour)
			if tc.recordBeforePod {
				updated = time.Now().Add(-time.Hour)
			}
			// 1.3.1 recorded the host ID and timestamp but neither UID.
			var host marklogicv1.DynamicHostStatus
			record := fmt.Sprintf(`{"podName":"dynamic-0","hostname":%q,"hostId":"1000","state":"joined","lastUpdated":%q}`, drainPodFQDN("dynamic-0"), updated.UTC().Format(time.RFC3339))
			if err := json.Unmarshal([]byte(record), &host); err != nil {
				t.Fatal(err)
			}
			host.PodUID = string(tc.oldUID)
			setDynamicHostRecords(t, h, host)
			h.ml.members = nil
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "", errors.New("connection refused") }
			calls := 0
			h.ml.joinFn = func(fqdn, _ string) error {
				calls++
				h.ml.members = []mlmanage.GroupHost{{Name: fqdn, HostID: tc.hostID, Online: true}}
				return nil
			}
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			if calls != 0 {
				t.Fatal("init ran without a token")
			}
			if tc.join {
				h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			} else {
				h.ml.members = []mlmanage.GroupHost{{Name: host.Hostname, HostID: tc.hostID, Online: true}}
			}
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			s := h.group().Status.Dynamic
			if s.ReadyReplicas != tc.wantReady || routableDynamicMember(s.Hosts[0]) != (tc.wantReady == 1) || s.Hosts[0].HostID != tc.hostID ||
				(tc.wantReady == 1 && len(h.ml.removed) != 0) || (tc.join && calls != 1) || (!tc.join && calls != 0) {
				t.Fatalf("incorrect upgrade recovery: ready=%d init=%d removed=%v host=%+v", s.ReadyReplicas, calls, h.ml.removed, s.Hosts[0])
			}
		})
	}
}

func dynamicMembershipRouteForTest(t *testing.T, h *drainHarness) func() bool {
	t.Helper()
	cluster := drainCluster(true)
	cluster.Spec.ClusterDomain = "cluster.local"
	cluster.Spec.Image = "marklogic:12.0"
	cluster.Spec.HAProxy = &marklogicv1.HAProxy{Enabled: true, ReplicaCount: 1, FrontendPort: 80, AppServers: []marklogicv1.AppServers{{Name: "app", Port: 8000, Path: "/console"}}}
	group := h.group()
	cluster.Spec.MarkLogicGroups[0].Replicas = group.Spec.Replicas
	cluster.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{Enabled: true}
	group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cluster)}
	if err := h.client.Update(t.Context(), group); err != nil {
		t.Fatal(err)
	}
	return func() bool {
		t.Helper()
		cfg, _, err := generateDynamicDrainHAProxyData(t.Context(), h.client, cluster)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(cfg["haproxy.cfg"], drainPodFQDN("dynamic-0")+":8000")
	}
}

// Generated by the 1.3.1 controller before podUID and memberPodUID existed.
func legacyJoinedHostForTest(t *testing.T) marklogicv1.DynamicHostStatus {
	t.Helper()
	var host marklogicv1.DynamicHostStatus
	if err := json.Unmarshal([]byte(`{"podName":"dynamic-0","hostname":"dynamic-0.dynamic.ml.svc.cluster.local","hostId":"1000","state":"joined","lastUpdated":"2023-11-14T22:13:20Z"}`), &host); err != nil {
		t.Fatal(err)
	}
	return host
}

// A 1.3.1 record can lose its joined state during startup or recovery.
// Neither state nor the presence of hostId identifies the current Pod.
func TestLegacyInstanceEvidenceAcrossTransitions(t *testing.T) {
	for _, state := range []string{"joined", "failed", "pending", "rejoining", "rejoin-pending"} {
		for _, withID := range []bool{true, false} {
			for _, scenario := range []string{"original", "direct", "not ready", "token failure", "missing pod", "two replacements", "new join"} {
				t.Run(fmt.Sprintf("%s/id=%t/%s", state, withID, scenario), func(t *testing.T) {
					checkLegacyInstanceTransition(t, state, withID, scenario)
				})
			}
		}
	}
}

func checkLegacyInstanceTransition(t *testing.T, state string, withID bool, scenario string) {
	t.Helper()
	h := newDrainHarness(t, 1, 1, false)
	routed := dynamicMembershipRouteForTest(t, h)
	old := legacyJoinedHostForTest(t)
	old.State = state
	if state == "failed" {
		old.Message = dynamicPodStartupTimeoutMessage + ": " + old.PodName
	}
	if !withID {
		old.HostID = ""
	}
	setDynamicHostRecords(t, h, old)
	h.ml.members = nil
	calls := 0
	h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) {
		if scenario == "new join" {
			return "token", nil
		}
		return "", errors.New("connection refused")
	}
	show := func(id string) { h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: id, Online: true}} }
	h.ml.joinFn = func(_, _ string) error {
		calls++
		show("")
		return nil
	}
	pass := func(ready int32) {
		t.Helper()
		if err := runRecoveryLifecycleForTest(h); err != nil {
			t.Fatal(err)
		}
		s := h.group().Status.Dynamic
		if s.ReadyReplicas != ready || routed() != (ready == 1) {
			t.Fatalf("want ready=%d and matching route, init=%d removed=%v status=%+v", ready, calls, h.ml.removed, s)
		}
	}
	if scenario == "original" {
		p := makeDynamicPodReadyForTest(t, h)
		p.CreationTimestamp = metav1.NewTime(old.LastUpdated.Add(-time.Hour))
		if err := h.client.Update(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		p.Status.Conditions = nil
		if err := h.client.Status().Update(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		show("1000")
		pass(0)
		makeDynamicPodReadyForTest(t, h)
		pass(1)
		if calls != 0 || len(h.ml.removed) != 0 {
			t.Fatal("original member replaced during readiness recovery")
		}
		return
	}
	if scenario == "missing pod" {
		h.deletePod(old.PodName)
		pass(0)
		pass(0)
		show("")
		pass(0)
		if row, found := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, old.PodName); !found || !row.LastUpdated.Equal(old.LastUpdated) {
			t.Fatalf("lost prior instance time without a Pod: %+v", row)
		}
	}
	recreateDynamicPodForTest(t, h, "replacement", scenario != "not ready", scenario != "missing pod")
	switch scenario {
	case "not ready", "token failure", "two replacements":
		pass(0)
		pass(0)
		if scenario == "not ready" {
			makeDynamicPodReadyForTest(t, h)
		}
		if scenario == "two replacements" {
			h.deletePod(old.PodName)
			pass(0)
			recreateDynamicPodForTest(t, h, "next", true, false)
			pass(0)
		}
	case "new join":
		pass(0) // Even an accepted init needs an identifiable member.
		pass(0)
		show("4000")
		pass(1)
		if calls != 1 || len(h.ml.removed) != 0 || h.group().Status.Dynamic.Hosts[0].MemberPodUID != "replacement" {
			t.Fatal("replacement was retried, removed or misidentified")
		}
		return
	}
	show("")
	pass(0)
	if calls != 0 || len(h.ml.removed) != 0 {
		t.Fatal("took action on a name-only member")
	}
	show("1000")
	pass(0)
	if calls != 0 || len(h.ml.removed) != 1 || h.ml.removed[0] != "1000" {
		t.Fatalf("expected only stale member removal, init=%d removed=%v", calls, h.ml.removed)
	}
}

func TestUpgradedDynamicMemberRecoversReadinessAndRoute(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		alreadyTimedOut, pvc bool
	}{
		{name: "legacy transient unready"},
		{name: "legacy transient unready with PVC", pvc: true},
		{name: "startup timeout persisted by previous controller", alreadyTimedOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, tc.pvc)
			routed := dynamicMembershipRouteForTest(t, h)
			old := legacyJoinedHostForTest(t)
			pod := &corev1.Pod{}
			if err := h.client.Get(t.Context(), client.ObjectKey{Namespace: drainTestNamespace, Name: old.PodName}, pod); err != nil {
				t.Fatal(err)
			}
			pod.CreationTimestamp = metav1.NewTime(old.LastUpdated.Add(-time.Hour))
			if err := h.client.Update(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			if tc.alreadyTimedOut {
				old.PodUID, old.MemberPodUID = string(pod.UID), string(pod.UID)
				old.State, old.Message = dynamicHostStateFailed, dynamicPodStartupTimeoutMessage+": "+pod.Name
			}
			setDynamicHostRecords(t, h, old)
			h.ml.joinFn = func(_, _ string) error { t.Fatal("reinitialized a confirmed member"); return nil }
			pod.Status.Conditions = nil
			if err := h.client.Status().Update(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			s := h.group().Status.Dynamic
			if s.ReadyReplicas != 0 || routed() || (!tc.alreadyTimedOut && s.Reason == dynamicReasonPodStartupTimeout) {
				t.Fatalf("temporary readiness loss on an established member: %+v", s)
			}
			makeDynamicPodReadyForTest(t, h)
			for range 3 {
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				s = h.group().Status.Dynamic
				if s.ReadyReplicas != 1 || s.Phase != dynamicPhaseIdle || s.Reason != "" || !routed() ||
					s.Hosts[0].HostID != old.HostID || s.Hosts[0].MemberPodUID != string(pod.UID) ||
					s.Hosts[0].State != dynamicHostStateJoined || len(h.ml.removed) != 0 {
					t.Fatalf("member did not recover after readiness returned: %+v", s)
				}
			}
		})
	}
}

func TestLegacyStartupFailureRecoverySchedulesItsOwnRecheck(t *testing.T) {
	for _, scenario := range []string{"confirmed", "cold empty read", "no prior ID", "missing live ID"} {
		t.Run(scenario, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			routed := dynamicMembershipRouteForTest(t, h)
			old := legacyJoinedHostForTest(t)
			p := makeDynamicPodReadyForTest(t, h)
			p.CreationTimestamp = metav1.NewTime(old.LastUpdated.Add(-time.Hour))
			if err := h.client.Update(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			old.State, old.Message = dynamicHostStateFailed, dynamicPodStartupTimeoutMessage+": "+old.PodName
			if scenario == "no prior ID" {
				old.HostID = ""
			}
			setDynamicHostRecords(t, h, old)
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) {
				t.Fatal("tried to reinitialize the recovering member")
				return "", nil
			}
			pass := func(want int32) {
				t.Helper()
				oc := &OperatorContext{Ctx: t.Context(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
				step := oc.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 1)
				var delay time.Duration
				if step.Completed() {
					res, err := step.Output()
					if err != nil {
						t.Fatal(err)
					}
					delay = res.RequeueAfter
				}
				s := h.group().Status.Dynamic
				if s.ReadyReplicas != want || routed() != (want == 1) || len(h.ml.removed) != 0 ||
					(want == 0 && delay <= 0) || (want == 1 && s.Phase != dynamicPhaseIdle) {
					t.Fatalf("expected ready=%d with matching route and a retry while blocked, delay=%v status=%+v", want, delay, s)
				}
			}
			switch scenario {
			case "cold empty read":
				p.Status.Conditions = nil
				if err := h.client.Status().Update(t.Context(), p); err != nil {
					t.Fatal(err)
				}
				h.ml.members = nil
				pass(0)
				makeDynamicPodReadyForTest(t, h)
				h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: old.HostID, Online: true}}
			case "missing live ID":
				h.ml.members[0].HostID = ""
				pass(0)
				pass(0)
				h.ml.members[0].HostID = old.HostID
			}
			if scenario == "cold empty read" || scenario == "no prior ID" {
				pass(0) // The first confirmed observation supplies the missing owner or ID.
			}
			pass(1)
		})
	}
}

func TestRecoveredMemberCannotClearAnUnrelatedFailure(t *testing.T) {
	old := legacyJoinedHostForTest(t)
	pod := *readyDynamicPod(old.PodName)
	pod.CreationTimestamp = metav1.NewTime(old.LastUpdated.Add(-time.Hour))
	old.PodUID, old.MemberPodUID = string(pod.UID), string(pod.UID)
	old.State, old.Message = dynamicHostStateFailed, dynamicPodStartupTimeoutMessage
	member := mlmanage.GroupHost{Name: old.Hostname, HostID: old.HostID}
	for _, reason := range []string{"unready", "unknown member", "unverified owner", "different owner", "removing", "other failure"} {
		t.Run(reason, func(t *testing.T) {
			p, status, observed := pod, old, member
			switch reason {
			case "unready":
				p.Status.Conditions = nil
			case "unknown member":
				observed.HostID = ""
			case "unverified owner":
				status.MemberPodUID = ""
			case "different owner":
				status.MemberPodUID = "another-pod"
			case "removing":
				status.RemovalAttempts = 1
			case "other failure":
				status.Message = "retry budget exhausted"
			}
			if !shouldPreserveFailedDynamicHostState(status, p, observed) {
				t.Fatalf("cleared an unverified failure: %+v", status)
			}
		})
	}
}

func TestLegacyStartupExemptionRequiresPositiveMembership(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	old := legacyJoinedHostForTest(t)
	pod := *readyDynamicPod(old.PodName)
	pod.CreationTimestamp = metav1.NewTime(old.LastUpdated.Add(-time.Hour))
	pod.Status.Conditions = nil
	for _, name := range []string{"same member", "new pod", "equal timestamps", "unknown age", "missing ID", "changed ID", "empty list", "no prior join", "real removal"} {
		t.Run(name, func(t *testing.T) {
			g, p, status := h.group(), pod, old
			members := []mlmanage.GroupHost{{Name: old.Hostname, HostID: old.HostID}}
			switch name {
			case "new pod":
				p.CreationTimestamp = metav1.NewTime(old.LastUpdated.Add(time.Hour))
			case "equal timestamps":
				p.CreationTimestamp = *old.LastUpdated
			case "unknown age":
				status.LastUpdated = nil
			case "missing ID":
				members[0].HostID = ""
			case "changed ID":
				members[0].HostID = "4000"
			case "empty list":
				members = nil
			case "no prior join":
				status.State = dynamicHostStatePending
			case "real removal":
				status.State = dynamicHostStateRemoving
			}
			g.Status.Dynamic.Hosts = []marklogicv1.DynamicHostStatus{status}
			hosts := markDynamicPodStartupTimeouts(g, []corev1.Pod{p}, []marklogicv1.DynamicHostStatus{status}, members, time.Now())
			if name == "real removal" {
				if hosts[0].State != dynamicHostStateRemoving {
					t.Fatalf("removal overwritten by a timeout: %+v", hosts[0])
				}
			} else if isDynamicPodStartupTimeoutFailure(hosts[0]) != (name != "same member") {
				t.Fatalf("incorrect startup classification: %+v", hosts[0])
			}
		})
	}
}

func TestLegacyReplacementWaitsForAnIdentifiableMember(t *testing.T) {
	for _, ready := range []bool{true, false} {
		t.Run(fmt.Sprintf("ready=%t", ready), func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			routed := dynamicMembershipRouteForTest(t, h)
			old := legacyJoinedHostForTest(t)
			setDynamicHostRecords(t, h, old)
			recreateDynamicPodForTest(t, h, "replacement", ready, true)
			h.ml.joinFn = func(_, _ string) error { t.Fatal("init with unknown member"); return nil }
			for i, id := range []string{"", "  ", old.HostID} {
				if i == 1 && !ready {
					makeDynamicPodReadyForTest(t, h)
				}
				h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: id, Online: true}}
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				s := h.group().Status.Dynamic
				if s.ReadyReplicas != 0 || routed() || s.Hosts[0].HostID != old.HostID ||
					s.Hosts[0].MemberPodUID == "replacement" || (i < 2 && len(h.ml.removed) != 0) {
					t.Fatalf("id=%q ready=%d removed=%v host=%+v", id, s.ReadyReplicas, h.ml.removed, s.Hosts[0])
				}
			}
			if len(h.ml.removed) != 1 || h.ml.removed[0] != old.HostID {
				t.Fatalf("expected one identified stale removal, got %v", h.ml.removed)
			}
		})
	}
}

func TestLegacyMembershipSurvivesMissingPodAndMemberID(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	old := legacyJoinedHostForTest(t)
	setDynamicHostRecords(t, h, old)
	h.deletePod(old.PodName)
	h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, Online: true}}
	if err := runRecoveryLifecycleForTest(h); err != nil {
		t.Fatal(err)
	}
	host := h.group().Status.Dynamic.Hosts[0]
	if host.HostID != old.HostID || !host.LastUpdated.Equal(old.LastUpdated) || len(h.ml.removed) != 0 {
		t.Fatalf("lost the last known identity without a pod or ID: %+v", host)
	}
	recreateDynamicPodForTest(t, h, "replacement", true, false)
	h.ml.members[0].HostID = old.HostID
	if err := runRecoveryLifecycleForTest(h); err != nil {
		t.Fatal(err)
	}
	assertDynamicNotReady(t, h, "old ID reappeared")
	if len(h.ml.removed) != 1 || h.ml.removed[0] != old.HostID {
		t.Fatalf("expected only the old ID to be removed: %v", h.ml.removed)
	}
}

func TestLegacyMemberIDLearnedWhilePodIsAbsent(t *testing.T) {
	for _, scenario := range []string{"original", "before token", "old after accepted", "old after EOF", "new after accepted", "new after EOF"} {
		t.Run(scenario, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			routed := dynamicMembershipRouteForTest(t, h)
			old := legacyJoinedHostForTest(t)
			old.HostID = ""
			setDynamicHostRecords(t, h, old)
			h.deletePod(old.PodName)
			show := func(id string) { h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: id, Online: true}} }
			calls := 0
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) {
				if scenario == "before token" {
					return "", errors.New("connection refused")
				}
				return "token", nil
			}
			h.ml.joinFn = func(_, _ string) error {
				calls++
				if strings.HasSuffix(scenario, "EOF") {
					return errors.New("dynamic host init POST /admin/v1/init: EOF")
				}
				return nil
			}
			pass := func(want int32) {
				t.Helper()
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				s := h.group().Status.Dynamic
				if s.ReadyReplicas != want || routed() != (want == 1) {
					t.Fatalf("expected ready=%d and matching route, calls=%d removed=%v status=%+v", want, calls, h.ml.removed, s)
				}
			}
			// Learn the old ID during the gap. A name-only read and a
			// completely empty read must not lose it or move the old clock.
			show("old-id")
			pass(0)
			show("")
			pass(0)
			h.ml.members = nil
			pass(0)
			stored, found := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, old.PodName)
			if !found || stored.HostID != "old-id" || !stored.LastUpdated.Equal(old.LastUpdated) || stored.MemberPodUID != "" {
				t.Errorf("lost identity across Pod absence: %+v", stored)
			}
			same := scenario == "original"
			// The replacement can already exist when the controller sees
			// the membership list. Its creation predates this latest read.
			pod := readyDynamicPod(old.PodName)
			pod.ResourceVersion = ""
			pod.CreationTimestamp = metav1.NewTime(old.LastUpdated.Add(time.Hour))
			if same {
				pod.CreationTimestamp = metav1.NewTime(old.LastUpdated.Add(-time.Hour))
			} else {
				pod.UID = "replacement"
			}
			if err := h.client.Create(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			if !same {
				pass(0)
			}
			newID := strings.HasPrefix(scenario, "new")
			if newID {
				show("new-id")
			} else {
				show("old-id")
			}
			if same || newID {
				pass(1)
				if len(h.ml.removed) != 0 || h.group().Status.Dynamic.Hosts[0].MemberPodUID != string(pod.UID) {
					t.Fatal("legitimate member was removed or misattributed")
				}
			} else {
				pass(0)
				if len(h.ml.removed) != 1 || h.ml.removed[0] != "old-id" {
					t.Fatalf("unexpected removals: %v", h.ml.removed)
				}
			}
			wantCalls := 1
			if same || scenario == "before token" {
				wantCalls = 0
			}
			if calls != wantCalls {
				t.Fatalf("expected %d init calls, got %d", wantCalls, calls)
			}
		})
	}
}

func TestIDObservedBetweenReplacementPods(t *testing.T) {
	for _, scenario := range []string{"same pod", "next pod old ID", "next pod new ID"} {
		t.Run(scenario, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			routed := dynamicMembershipRouteForTest(t, h)
			old := legacyJoinedHostForTest(t)
			old.HostID = ""
			setDynamicHostRecords(t, h, old)
			h.ml.members = nil
			calls := 0
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			h.ml.joinFn = func(_, _ string) error {
				calls++
				return errors.New("dynamic host init POST /admin/v1/init: EOF")
			}
			pass := func(want int32) {
				t.Helper()
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				s := h.group().Status.Dynamic
				if s.ReadyReplicas != want || routed() != (want == 1) {
					t.Fatalf("expected ready=%d and matching route, calls=%d removed=%v host=%+v", want, calls, h.ml.removed, s.Hosts[0])
				}
			}
			recreateDynamicPodForTest(t, h, "first", true, true)
			pass(0)
			h.deletePod(old.PodName)
			h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: "first-id", Online: true}}
			pass(0)
			h.ml.members = nil
			pass(0)
			stored := h.group().Status.Dynamic.Hosts[0]
			if stored.HostID != "first-id" || stored.PendingInit == nil || stored.PendingInit.PodUID != "first" || routableDynamicMember(stored) {
				t.Fatalf("lost the dispatch identity or enabled traffic without a Pod: %+v", stored)
			}
			if scenario == "same pod" {
				recreateDynamicPodForTest(t, h, "first", true, false)
				h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: "first-id", Online: true}}
				pass(1)
				if calls != 1 || len(h.ml.removed) != 0 {
					t.Fatal("the returning Pod lost its own membership")
				}
				return
			}
			recreateDynamicPodForTest(t, h, "second", true, false)
			pass(0)
			h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: "first-id", Online: true}}
			if scenario == "next pod new ID" {
				h.ml.members[0].HostID = "second-id"
				pass(1)
				if len(h.ml.removed) != 0 {
					t.Fatal("removed the new member")
				}
			} else {
				pass(0)
				if len(h.ml.removed) != 1 || h.ml.removed[0] != "first-id" {
					t.Fatalf("wrong removal after the next dispatch: %v", h.ml.removed)
				}
			}
			if calls != 2 {
				t.Fatalf("expected one init per UID, got %d", calls)
			}
		})
	}
}

func TestOnlyLegacyIDEnrichmentPreservesInstanceTime(t *testing.T) {
	legacy := legacyJoinedHostForTest(t)
	legacy.HostID = ""
	now := metav1.NewTime(legacy.LastUpdated.Add(time.Hour))
	for _, scenario := range []string{"ID only", "known ID changed", "state changed", "owner confirmed", "new observation"} {
		t.Run(scenario, func(t *testing.T) {
			before, after := legacy, legacy
			after.HostID = "1000"
			switch scenario {
			case "known ID changed":
				before.HostID = "900"
			case "state changed":
				after.State = dynamicHostStatePending
			case "owner confirmed":
				after.PodUID, after.MemberPodUID = "current", "current"
			case "new observation":
				after.LastUpdated = nil
			}
			stored := &marklogicv1.DynamicGroupStatus{Hosts: []marklogicv1.DynamicHostStatus{before}}
			result := reconcileDynamicHostLastUpdated(stored, []marklogicv1.DynamicHostStatus{after}, now)[0]
			want := &now
			if scenario == "ID only" {
				want = legacy.LastUpdated
			}
			if !result.LastUpdated.Equal(want) || result.HostID != after.HostID || stored.Hosts[0].HostID != before.HostID {
				t.Fatalf("unexpected timestamp or identity mutation: before=%+v result=%+v", before, result)
			}
		})
	}
}

func TestRemovedMemberCannotConfirmReplacementJoin(t *testing.T) {
	for _, outcome := range []string{"response lost", "accepted", "status conflict", "old during init", "missing ID during init", "new during init", "rejected"} {
		t.Run(outcome, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			routed := dynamicMembershipRouteForTest(t, h)
			old := legacyJoinedHostForTest(t)
			setDynamicHostRecords(t, h, old)
			recreateDynamicPodForTest(t, h, "replacement", true, true)
			show := func(id string) { h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: id, Online: true}} }
			show(old.HostID)
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			if len(h.ml.members) != 0 || len(h.ml.removed) != 1 || h.ml.removed[0] != old.HostID {
				t.Fatalf("stale removal failed: %v", h.ml.removed)
			}
			calls := 0
			patchErr := errors.New("lost status after init")
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			h.ml.joinFn = func(_, _ string) error {
				calls++
				switch outcome {
				case "rejected":
					return errors.New("dynamic host init POST /admin/v1/init returned status 500: XDMP-NOHOST")
				case "status conflict":
					h.failNext = func(client.Object) error { return patchErr }
					fallthrough
				case "response lost":
					return errors.New("dynamic host init POST /admin/v1/init: EOF")
				case "old during init":
					show(old.HostID)
				case "missing ID during init":
					show("")
				case "new during init":
					show("4000")
				}
				return nil
			}
			check := func(wantReady int32) {
				t.Helper()
				s := h.group().Status.Dynamic
				host := s.Hosts[0]
				if calls != 1 || s.ReadyReplicas != wantReady || routed() != (wantReady == 1) || dynamicPodMarkedDeleted(t, h, "replacement") ||
					(wantReady == 0 && host.HostID != old.HostID) ||
					(wantReady == 1 && (host.HostID != "4000" || host.MemberPodUID != "replacement" || host.PendingInit != nil || host.RemovalAttempts != 0)) {
					t.Fatalf("calls=%d ready=%d want=%d removed=%v host=%+v", calls, s.ReadyReplicas, wantReady, h.ml.removed, host)
				}
			}
			err := runRecoveryLifecycleForTest(h)
			if (outcome == "status conflict" && !errors.Is(err, patchErr)) || (outcome != "status conflict" && err != nil) {
				t.Fatalf("unexpected status write result: %v", err)
			}
			h.failNext = nil
			if outcome == "new during init" {
				check(1)
				return
			}
			check(0)
			if outcome == "response lost" || outcome == "accepted" || outcome == "status conflict" {
				// No early retry. Even after expiry this is the replacement's
				// first join, so an absent member cannot authorize recreation.
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				check(0)
				group := h.group()
				group.Status.Dynamic.Hosts[0].PendingInit.RecheckAfter = metav1.NewTime(time.Now().Add(-time.Second))
				if err := h.client.Status().Update(t.Context(), group); err != nil {
					t.Fatal(err)
				}
				h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "", errors.New("connection refused") }
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				check(0)
			}
			for _, id := range []string{"", old.HostID, "4000"} {
				if id == "4000" && outcome == "rejected" {
					break // No successful or ambiguous dispatch for the new UID.
				}
				show(id)
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				if id == "4000" {
					check(1)
				} else {
					check(0)
				}
			}
			if len(h.ml.removed) != 2 || h.ml.removed[1] != old.HostID {
				t.Fatalf("expected only identified old members to be removed: %v", h.ml.removed)
			}
		})
	}
}

func TestReplacementMembershipReentryRoutesOnlyNewHost(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		writeFailure, gap, handshake bool
	}{
		{"old then new without a gap", false, false, false},
		{"old then new after lost status", true, false, false},
		{"interrupted init then missing pod", true, true, false},
		{"unsent init then missing pod", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			isRouted := dynamicMembershipRouteForTest(t, h)
			fqdn := drainPodFQDN("dynamic-0")
			setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
				PodName: "dynamic-0", PodUID: "old", MemberPodUID: "old", Hostname: fqdn, HostID: "1000", State: dynamicHostStateJoined,
			})
			h.ml.members = nil
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			patchErr := errors.New("lost status")
			h.ml.joinFn = func(_, _ string) error {
				if tc.writeFailure {
					h.failNext = func(client.Object) error { return patchErr }
				}
				if tc.handshake {
					return &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
				}
				return errors.New("dynamic host init POST /admin/v1/init: EOF")
			}
			if err := runRecoveryLifecycleForTest(h); (tc.writeFailure && !errors.Is(err, patchErr)) || (!tc.writeFailure && err != nil) {
				t.Fatalf("unexpected dispatch result: %v", err)
			}
			h.failNext = nil
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "", errors.New("connection refused") }
			if tc.gap {
				h.deletePod("dynamic-0")
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				recreateDynamicPodForTest(t, h, "third", true, false)
			}
			check := func(id string, wantReady int32) {
				t.Helper()
				h.ml.members = []mlmanage.GroupHost{{Name: fqdn, HostID: id, Online: true}}
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				status := h.group().Status.Dynamic
				routed := isRouted()
				host := status.Hosts[0]
				if status.ReadyReplicas != wantReady || routed != (wantReady == 1) || (wantReady == 1 && (host.State != dynamicHostStateJoined || host.RemovalAttempts != 0 || host.PendingInit != nil || host.HostID != id)) {
					t.Fatalf("member %s: ready=%d route=%t host=%+v", id, status.ReadyReplicas, routed, host)
				}
			}
			check("1000", 0)
			if len(h.ml.removed) != 1 || h.ml.removed[0] != "1000" {
				t.Fatalf("unexpected removal: %v", h.ml.removed)
			}
			if !tc.gap {
				// One empty read after a stale removal cannot turn the
				// same returning host into the replacement's member.
				h.ml.members = nil
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				check("1000", 0)
				for range 3 {
					check("4000", 1)
				}
				if len(h.ml.removed) != 2 || h.ml.removed[1] != "1000" {
					t.Fatalf("removed new member: %v", h.ml.removed)
				}
			}
		})
	}
}

func TestReplacementEvidenceScopeAndScaleIn(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	oc := &OperatorContext{MarklogicGroup: h.group()}
	pod := *readyDynamicPod("dynamic-0")
	record := marklogicv1.DynamicHostStatus{
		PodName: pod.Name, PodUID: string(pod.UID), Hostname: drainPodFQDN(pod.Name),
		HostID: "1000", State: dynamicHostStateRemoving, MemberPodUID: string(pod.UID),
	}
	members := []mlmanage.GroupHost{{Name: record.Hostname, HostID: record.HostID, Online: true}}
	hosts, _, _, _ := oc.buildDynamicHostStatuses([]corev1.Pod{pod}, members, []marklogicv1.DynamicHostStatus{record})
	if hosts[0].State != dynamicHostStateRemoving || routableDynamicMember(hosts[0]) {
		t.Fatalf("scale-in removal became routable: %+v", hosts[0])
	}
	record.MemberPodUID = dynamicUnconfirmedReplacement
	for _, state := range []string{dynamicHostStateRejoiningReplacement, dynamicHostStateRemoving, dynamicHostStateRejoinPending} {
		record.State = state
		for _, desired := range []int32{1, 0} {
			oc.MarklogicGroup.Spec.Replicas = &desired
			hosts, _, _, _ := oc.buildDynamicHostStatuses(nil, nil, []marklogicv1.DynamicHostStatus{record})
			if len(hosts) != int(desired) {
				t.Fatalf("state=%s desired=%d unexpected retained record: %+v", state, desired, hosts)
			}
		}
	}
}

// Each pass obtains a fresh group and OperatorContext, as after a leader change.
func TestDynamicInitReentryWaitsForMembership(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		initial, conflict, accepted, unsent bool
		oldMember                           bool
	}{
		{name: "restart conflict", conflict: true},
		{name: "first join conflict", initial: true, conflict: true},
		{name: "lost response and stale member", oldMember: true},
		{name: "restart conflict and stale member", conflict: true, oldMember: true},
		{name: "accepted but registration delayed", accepted: true},
		{name: "first join registration delayed", initial: true, accepted: true},
		{name: "lost rejection compensation", conflict: true, unsent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			fqdn := drainPodFQDN("dynamic-0")
			if !tc.initial {
				setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
					PodName: "dynamic-0", PodUID: "previous", MemberPodUID: "previous", Hostname: fqdn, HostID: "1000", State: dynamicHostStateJoined,
				})
			}
			h.ml.members = nil
			tokens, calls := 0, 0
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { tokens++; return "token", nil }
			h.ml.joinFn = func(_, _ string) error {
				calls++
				if calls > 1 {
					return errors.New("dynamic host init POST /admin/v1/init returned status 500: XDMP-NOHOST")
				}
				if tc.conflict {
					// Simulate a competing status writer between dispatch and
					// the attempt to publish the result of the request.
					group := h.group()
					group.Status.Dynamic.Message = "concurrent update"
					if err := h.client.Status().Update(t.Context(), group); err != nil {
						t.Fatal(err)
					}
				}
				if tc.unsent {
					return &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
				}
				if tc.accepted {
					return nil
				}
				return errors.New("dynamic host init POST /admin/v1/init: unexpected EOF")
			}
			if err := runRecoveryLifecycleForTest(h); apierrors.IsConflict(err) != tc.conflict || err != nil && !tc.conflict {
				t.Fatalf("unexpected write outcome: %v", err)
			}
			if tc.oldMember {
				h.ml.members = []mlmanage.GroupHost{{Name: fqdn, HostID: "1000", Online: true}}
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				if len(h.ml.removed) != 1 || len(h.ml.members) != 0 {
					t.Fatalf("stale member not retired: %v", h.ml.removed)
				}
			}
			for range 3 {
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				s := h.group().Status.Dynamic
				if calls != 1 || tokens != 1 || s.ReadyReplicas != 0 || s.Hosts[0].PendingInit == nil ||
					s.Hosts[0].PendingInit.PodUID != "dynamic-0-uid" || dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") {
					t.Fatalf("premature retry or recreation: calls=%d tokens=%d status=%+v", calls, tokens, s)
				}
			}
			if tc.conflict || tc.accepted {
				// A pre-dispatch or accepted record may expire. Neither is
				// sufficient evidence to recreate a pod.
				group := h.group()
				group.Status.Dynamic.Hosts[0].PendingInit.RecheckAfter = metav1.NewTime(time.Now().Add(-time.Second))
				if err := h.client.Status().Update(t.Context(), group); err != nil {
					t.Fatal(err)
				}
				h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { tokens++; return "", errors.New("connection refused") }
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				if calls != 1 || tokens != 2 || dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") {
					t.Fatalf("expired checkpoint triggered recreation or stuck retry: calls=%d tokens=%d", calls, tokens)
				}
			}
			h.ml.members = []mlmanage.GroupHost{{Name: fqdn, HostID: "4000", Online: true}}
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			s := h.group().Status.Dynamic
			if calls != 1 || s.ReadyReplicas != 1 || !routableDynamicMember(s.Hosts[0]) || s.Hosts[0].PendingInit != nil {
				t.Fatalf("late success did not converge: calls=%d status=%+v", calls, s)
			}
		})
	}
}

func TestDynamicInitCheckpointFailureCannotRefreshMarkLogicToken(t *testing.T) {
	for _, tc := range []struct {
		name, owner string
		committed   bool
	}{
		{"first join", "", false},
		{"restart", "dynamic-0-uid", false},
		{"replacement", "previous", false},
		{"checkpoint committed but reply lost", "previous", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			if tc.owner != "" {
				setDynamicHostRecords(t, h, marklogicv1.DynamicHostStatus{
					PodName: "dynamic-0", PodUID: tc.owner, MemberPodUID: tc.owner, Hostname: drainPodFQDN("dynamic-0"),
					HostID: "1000", State: dynamicHostStateJoined,
				})
			}
			h.ml.members = nil
			tokens, calls, writes := 0, 0, 0
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { tokens++; return "fixture", nil }
			h.ml.joinFn = func(_, _ string) error {
				calls++
				return errors.New("dynamic host init POST /admin/v1/init: EOF")
			}
			denied := apierrors.NewUnauthorized("Kubernetes access token has expired")
			base := h.client
			h.client = interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					writes++
					if tc.committed {
						if err := c.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
							return err
						}
					}
					return denied
				},
			})
			if err := runRecoveryLifecycleForTest(h); !errors.Is(err, denied) || calls != 0 || tokens != 1 || writes != 1 {
				t.Fatalf("Kubernetes status failure retried as an init: writes=%d calls=%d tokens=%d err=%v", writes, calls, tokens, err)
			}
			h.client = base
			if err := runRecoveryLifecycleForTest(h); err != nil {
				t.Fatal(err)
			}
			wantCalls := 1
			if tc.committed {
				wantCalls = 0
			}
			if calls != wantCalls || tokens != 1+wantCalls || h.group().Status.Dynamic.Hosts[0].PendingInit == nil || dynamicPodMarkedDeleted(t, h, "dynamic-0-uid") {
				t.Fatalf("unexpected reentry after status failure: calls=%d tokens=%d", calls, tokens)
			}
		})
	}
}

func TestDynamicInitStaleReaderCannotOverwriteCheckpoint(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	h.ml.members = nil
	calls := 0
	h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
	h.ml.joinFn = func(_, _ string) error { calls++; return errors.New("dynamic host init POST /admin/v1/init: EOF") }
	stale := &OperatorContext{Ctx: t.Context(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
	if err := runRecoveryLifecycleForTest(h); err != nil {
		t.Fatal(err)
	}
	step := stale.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 1)
	_, err := step.Output()
	if !apierrors.IsConflict(err) || calls != 1 || h.group().Status.Dynamic.Hosts[0].PendingInit == nil {
		t.Fatalf("stale reader overwrote a checkpoint: calls=%d err=%v", calls, err)
	}
}

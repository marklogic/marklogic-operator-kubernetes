// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var NewDynamicManagementClient = func(opts mlmanage.ClientOptions) mlmanage.Client {
	return mlmanage.NewClient(opts)
}

type DynamicPVCRestartCleanupFunc func(oc *OperatorContext, pod *corev1.Pod) (bool, error)

var DynamicPVCRestartCleanup DynamicPVCRestartCleanupFunc = defaultDynamicPVCRestartCleanup

const (
	dynamicPhasePending     = "Pending"
	dynamicPhaseReconciling = "Reconciling"
	dynamicPhaseDeleting    = "Deleting"
	dynamicPhaseDegraded    = "Degraded"
	dynamicPhaseFailed      = "Failed"
	dynamicPhaseIdle        = "Idle"

	dynamicReasonBootstrapNotReady   = "BootstrapNotReady"
	dynamicReasonInvalidConfig       = "InvalidConfiguration"
	dynamicReasonGroupConfigFailed   = "GroupConfigFailed"
	dynamicReasonJoinFailed          = "JoinFailed"
	dynamicReasonRemoveFailed        = "RemoveFailed"
	dynamicReasonPodStartupTimeout   = "PodStartupTimeout"
	dynamicReasonRetryBudgetExceeded = "RetryBudgetExhausted"
	dynamicReasonClusterRestart      = "ClusterRestartDetected"

	dynamicHostStatePending       = "pending"
	dynamicHostStateJoining       = "joining"
	dynamicHostStateJoined        = "joined"
	dynamicHostStateRejoinPending = "rejoin-pending"
	dynamicHostStateRejoining     = "rejoining"
	dynamicHostStateRejoined      = "rejoined"
	dynamicHostStateRetained      = "retained"
	dynamicHostStateRemoving      = "removing"
	dynamicHostStateRemoved       = "removed"
	dynamicHostStateFailed        = "failed"

	dynamicHostCleanupFinalizer  = "marklogic.progress.com/dynamic-host-cleanup"
	dynamicGroupCleanupFinalizer = "marklogic.progress.com/dynamic-group-cleanup"

	dynamicHostsReadyConditionType = "DynamicHostsReady"

	minimumSupportedMarkLogicVersion = 12
	dynamicJoinRetryBudget           = int32(3)
	dynamicRemoveRetryBudget         = int32(3)
	dynamicRestartCleanupRetryBudget = int32(3)
	dynamicJoinRequeueSeconds        = 2
	dynamicPodStartupTimeoutMessage  = "pod did not reach local readiness before startup timeout"
)

var DynamicPodStartupTimeout = 5 * time.Minute

var statusCodeRegex = regexp.MustCompile(`status\s+(\d{3})`)
var iso8601DurationRegex = regexp.MustCompile(`^P(?:[0-9]+Y)?(?:[0-9]+M)?(?:[0-9]+W)?(?:[0-9]+D)?(?:T(?:[0-9]+H)?(?:[0-9]+M)?(?:[0-9]+(?:\.[0-9]+)?S)?)?$`)

func (oc *OperatorContext) ReconcileDynamicGroupConfig() result.ReconcileResult {
	if !oc.MarklogicGroup.Spec.IsDynamic {
		return result.Continue()
	}

	if oc.MarklogicGroup.DeletionTimestamp == nil {
		added, err := oc.ensureDynamicGroupFinalizer()
		if err != nil {
			return result.Error(err)
		}
		if added {
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}
	}

	if oc.MarklogicGroup.Status.Dynamic == nil {
		phase := dynamicPhasePending
		message := "waiting for bootstrap readiness"
		if oc.MarklogicGroup.DeletionTimestamp != nil {
			phase = dynamicPhaseDeleting
			message = "dynamic group deletion cleanup is pending"
		}
		if err := oc.setDynamicStatus(phase, "", message, false, false, false); err != nil {
			return result.Error(err)
		}
	}

	clusterName, err := oc.getOwningClusterName()
	if err != nil {
		if oc.MarklogicGroup.DeletionTimestamp != nil {
			return oc.releaseDynamicFinalizersWithoutBootstrap()
		} else {
			if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonInvalidConfig, err.Error(), false, false, false); err != nil {
				return result.Error(err)
			}
			return result.Done()
		}
	}

	clusterOwnerTearingDown := oc.MarklogicGroup.DeletionTimestamp != nil && oc.isOwningClusterDeletingOrGone()

	bootstrapHost := strings.TrimSpace(oc.MarklogicGroup.Spec.BootstrapHost)
	if bootstrapHost == "" {
		if clusterOwnerTearingDown {
			return oc.releaseDynamicFinalizersWithoutBootstrap()
		}
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonInvalidConfig, "bootstrap host is required for dynamic groups", false, false, false); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	adminSecretName := strings.TrimSpace(oc.MarklogicGroup.Spec.SecretName)
	if adminSecretName == "" {
		if clusterOwnerTearingDown {
			return oc.releaseDynamicFinalizersWithoutBootstrap()
		}
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonInvalidConfig, "admin credential secret is missing", false, false, false); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	adminUser, adminPass, err := oc.readCredentialSecret(adminSecretName)
	if err != nil {
		if clusterOwnerTearingDown {
			return oc.releaseDynamicFinalizersWithoutBootstrap()
		}
		if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonBootstrapNotReady, fmt.Sprintf("failed to read admin credentials: %v", err), false, false, false); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(5)
	}

	useTLS := oc.MarklogicGroup.Spec.Tls != nil && oc.MarklogicGroup.Spec.Tls.EnableOnDefaultAppServers
	// Dynamic reconcile connects to MarkLogic management endpoints that may be
	// secured with operator-managed or self-signed certificates. Until a CA
	// bundle is explicitly loaded into the client, keep TLS behavior consistent
	// with that deployment model by skipping verification when TLS is enabled.
	insecureSkipVerify := useTLS
	adminClient := NewDynamicManagementClient(mlmanage.ClientOptions{
		Host:               bootstrapHost,
		Username:           adminUser,
		Password:           adminPass,
		UseTLS:             useTLS,
		InsecureSkipVerify: insecureSkipVerify,
	})

	hosts, err := adminClient.ListHostsStatus(oc.Ctx)
	if err != nil {
		if oc.shouldSuppressBootstrapTransientDegrade(err) {
			return result.RequeueSoon(5)
		}
		if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonBootstrapNotReady, fmt.Sprintf("bootstrap readiness check failed: %v", err), false, false, false); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(5)
	}

	bootstrapHostSeen := false
	version := ""
	for _, host := range hosts {
		if isBootstrapHostStatus(host.Name, bootstrapHost) {
			bootstrapHostSeen = true
		}
		if isBootstrapHostStatus(host.Name, bootstrapHost) && !host.Online && !bootstrapHostConfirmedOnline(oc, adminClient, host.Name) {
			if oc.shouldSuppressBootstrapHostOfflineDegrade() {
				return result.RequeueSoon(5)
			}
			if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonBootstrapNotReady, "bootstrap hosts are not yet online", false, false, false); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(5)
		}
		if version == "" && host.Version != "" {
			version = host.Version
		}
	}

	if !bootstrapHostSeen {
		if oc.shouldSuppressBootstrapHostOfflineDegrade() {
			return result.RequeueSoon(5)
		}
		if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonBootstrapNotReady, fmt.Sprintf("bootstrap host %q status is not available yet", bootstrapHost), false, false, false); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(5)
	}

	if !isSupportedMarkLogicVersion(version) {
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonInvalidConfig, fmt.Sprintf("unsupported bootstrap MarkLogic version: %s", version), true, false, false); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	manageSecret, err := oc.ensureDynamicCredentialSecret(clusterName)
	if err != nil {
		if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to reconcile dynamic credential secret: %v", err), true, false, false); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(5)
	}
	manageUser := string(manageSecret.Data["username"])
	managePass := string(manageSecret.Data["password"])

	if err := adminClient.EnsureManageAdminUser(oc.Ctx, manageUser, managePass); err != nil {
		if isTransientManagementError(err) {
			if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonGroupConfigFailed, fmt.Sprintf("manage-admin user reconcile is pending: %v", err), true, false, false); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(5)
		}
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonGroupConfigFailed, fmt.Sprintf("manage-admin user reconcile failed: %v", err), true, false, false); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	groupClient := NewDynamicManagementClient(mlmanage.ClientOptions{
		Host: bootstrapHost,
		// Use bootstrap admin credentials for dynamic-host management APIs.
		// Some MarkLogic versions reject manage-admin for dynamic-host-token
		// issuance/removal even when group-level configuration calls succeed.
		Username:           adminUser,
		Password:           adminPass,
		UseTLS:             useTLS,
		InsecureSkipVerify: insecureSkipVerify,
	})

	groupName := resolvedMarkLogicGroupName(oc.MarklogicGroup)
	if oc.MarklogicGroup.DeletionTimestamp != nil {
		desiredReplicas := desiredDynamicReplicas(oc.MarklogicGroup)
		return oc.reconcileDynamicLifecycle(groupClient, clusterName, groupName, dynamicTokenDuration(oc.MarklogicGroup), desiredReplicas)
	}

	groupInfo, err := groupClient.GetGroup(oc.Ctx, groupName)
	if err != nil {
		if isTransientManagementError(err) {
			if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to inspect MarkLogic group: %v", err), true, false, false); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(5)
		}
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to inspect MarkLogic group: %v", err), true, false, false); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if groupInfo.Exists && groupInfo.ForestCount > 0 {
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonInvalidConfig, "dynamic group is mapped to a MarkLogic group that already has forests", true, false, false); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if !groupInfo.Exists {
		if err := groupClient.CreateGroup(oc.Ctx, groupName); err != nil {
			if isTransientManagementError(err) {
				if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to create MarkLogic group: %v", err), true, false, false); err != nil {
					return result.Error(err)
				}
				return result.RequeueSoon(5)
			}
			if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to create MarkLogic group: %v", err), true, false, false); err != nil {
				return result.Error(err)
			}
			return result.Done()
		}
	}

	if err := groupClient.EnableDynamicHosts(oc.Ctx, groupName); err != nil {
		if isTransientManagementError(err) {
			if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to enable allow-dynamic-hosts: %v", err), true, false, false); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(5)
		}
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to enable allow-dynamic-hosts: %v", err), true, false, false); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	bootstrapGroupName, err := groupClient.GetHostGroupName(oc.Ctx, bootstrapHost)
	if err != nil {
		if isTransientManagementError(err) {
			if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to resolve bootstrap host group: %v", err), true, false, true); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(5)
		}
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to resolve bootstrap host group: %v", err), true, false, true); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if err := groupClient.EnableAdminAPITokenAuthentication(oc.Ctx, groupName); err != nil {
		if isTransientManagementError(err) {
			if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to enable API-token-authentication: %v", err), true, false, true); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(5)
		}
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to enable API-token-authentication: %v", err), true, false, true); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if !strings.EqualFold(bootstrapGroupName, groupName) {
		if err := groupClient.EnableAdminAPITokenAuthentication(oc.Ctx, bootstrapGroupName); err != nil {
			if isTransientManagementError(err) {
				if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to enable API-token-authentication for bootstrap group %q: %v", bootstrapGroupName, err), true, false, true); err != nil {
					return result.Error(err)
				}
				return result.RequeueSoon(5)
			}
			if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonGroupConfigFailed, fmt.Sprintf("failed to enable API-token-authentication for bootstrap group %q: %v", bootstrapGroupName, err), true, false, true); err != nil {
				return result.Error(err)
			}
			return result.Done()
		}
	}

	desiredReplicas := desiredDynamicReplicas(oc.MarklogicGroup)
	tokenDuration := dynamicTokenDuration(oc.MarklogicGroup)
	if !isValidDynamicTokenDuration(tokenDuration) {
		if err := oc.setDynamicStatus(dynamicPhaseFailed, dynamicReasonInvalidConfig, fmt.Sprintf("invalid dynamic tokenDuration %q: must be an ISO 8601 duration", tokenDuration), true, true, true); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}
	return oc.reconcileDynamicLifecycle(groupClient, clusterName, groupName, tokenDuration, desiredReplicas)
}

func (oc *OperatorContext) reconcileDynamicLifecycle(groupClient mlmanage.Client, clusterName, groupName, tokenDuration string, desiredReplicas int32) result.ReconcileResult {
	pods, err := oc.listDynamicPods()
	if err != nil {
		if statusErr := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonJoinFailed, fmt.Sprintf("failed to list dynamic pods: %v", err), true, true, true); statusErr != nil {
			return result.Error(statusErr)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	if oc.MarklogicGroup.DeletionTimestamp != nil {
		return oc.reconcileDynamicDeletionLifecycle(groupClient, clusterName, groupName, desiredReplicas, pods)
	}

	if err := oc.ensureDynamicPodFinalizers(pods); err != nil {
		if statusErr := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonJoinFailed, fmt.Sprintf("failed to ensure pod cleanup finalizers: %v", err), true, true, true); statusErr != nil {
			return result.Error(statusErr)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	if err := oc.releaseUnexpectedDeletionFinalizers(pods, desiredReplicas); err != nil {
		if statusErr := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonJoinFailed, fmt.Sprintf("failed to release non-scale-down pod finalizers: %v", err), true, true, true); statusErr != nil {
			return result.Error(statusErr)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	members, err := groupClient.ListGroupHosts(oc.Ctx, groupName)
	if err != nil {
		localReadyReplicas := countLocalReadyPods(pods)
		currentReadyReplicas := int32(0)
		hosts := []marklogicv1.DynamicHostStatus{}
		if oc.MarklogicGroup.Status.Dynamic != nil {
			currentReadyReplicas = oc.MarklogicGroup.Status.Dynamic.ReadyReplicas
			hosts = oc.MarklogicGroup.Status.Dynamic.Hosts
		}
		phase := dynamicPhaseDegraded
		reason := dynamicReasonBootstrapNotReady
		if isPermanentAuthError(err) {
			phase = dynamicPhaseFailed
		}
		if statusErr := oc.setDynamicStatusDetailed(phase, reason, fmt.Sprintf("failed to query dynamic group membership: %v", err), true, true, true, desiredReplicas, localReadyReplicas, currentReadyReplicas, hosts); statusErr != nil {
			return result.Error(statusErr)
		}
		if phase == dynamicPhaseFailed {
			return result.Done()
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	previousHosts := []marklogicv1.DynamicHostStatus{}
	if oc.MarklogicGroup.Status.Dynamic != nil {
		previousHosts = oc.MarklogicGroup.Status.Dynamic.Hosts
	}
	hostStatuses, localReadyReplicas, readyReplicas, joinCandidates := oc.buildDynamicHostStatuses(pods, members, previousHosts)
	hostStatuses = pruneRemovedHostStatuses(hostStatuses, pods, members)
	hostStatuses = markDynamicPodStartupTimeouts(oc.MarklogicGroup, pods, hostStatuses, time.Now())

	// A planned scale-in drains and retires one host at a time before its pod may be deleted.
	if step, handled := oc.reconcileDynamicDrain(groupClient, clusterName, groupName, desiredReplicas, pods, members, hostStatuses, localReadyReplicas, readyReplicas); handled {
		return step
	}

	if desiredReplicas < int32(len(members)) || hasPodsAboveDesiredOrdinal(pods, desiredReplicas) {
		return oc.reconcileDynamicScaleDown(groupClient, clusterName, groupName, desiredReplicas, false, pods, members, hostStatuses, localReadyReplicas, readyReplicas)
	}

	staleReplacementCandidates := oc.staleEmptyDirReplacementCandidates(pods, members, previousHosts)
	if len(staleReplacementCandidates) > 0 {
		return oc.reconcileDynamicStaleReplacement(groupClient, clusterName, desiredReplicas, hostStatuses, localReadyReplicas, readyReplicas, staleReplacementCandidates)
	}

	restartRecoveryCandidates := oc.dynamicRestartRecoveryCandidates(pods, members, hostStatuses)
	if len(restartRecoveryCandidates) > 0 {
		return oc.reconcileDynamicRestartRecovery(groupClient, clusterName, groupName, tokenDuration, desiredReplicas, pods, members, hostStatuses, localReadyReplicas, readyReplicas, restartRecoveryCandidates)
	}

	if desiredReplicas <= readyReplicas {
		phase := dynamicPhaseIdle
		reason := ""
		message := "dynamic hosts are configured and at desired joined replicas"
		if hasFailedDynamicHost(hostStatuses) {
			phase = dynamicPhaseDegraded
			reason = dynamicReasonJoinFailed
			message = "one or more dynamic hosts failed and require intervention"
			if hasPodStartupTimeoutFailure(hostStatuses) {
				reason = dynamicReasonPodStartupTimeout
				message = "one or more dynamic pods did not reach local readiness before startup timeout"
			} else if hasRestartRecoverySignals(hostStatuses) {
				reason = dynamicReasonClusterRestart
				message = "restart recovery is degraded; one or more hosts require intervention"
			}
		}
		if err := oc.setDynamicStatusDetailed(phase, reason, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Continue()
	}

	if len(joinCandidates) == 0 {
		phase := dynamicPhaseReconciling
		reason := ""
		message := fmt.Sprintf("waiting for local-ready pods to join MarkLogic (%d/%d)", readyReplicas, desiredReplicas)
		if hasRestartRecoverySignals(hostStatuses) {
			reason = dynamicReasonClusterRestart
			message = fmt.Sprintf("restart recovery is waiting for local-ready pods (%d/%d)", readyReplicas, desiredReplicas)
		}
		if hasPodStartupTimeoutFailure(hostStatuses) {
			phase = dynamicPhaseDegraded
			reason = dynamicReasonPodStartupTimeout
			message = fmt.Sprintf("one or more dynamic pods did not reach local readiness before startup timeout (%d/%d)", readyReplicas, desiredReplicas)
		} else if hasFailedDynamicHost(hostStatuses) {
			phase = dynamicPhaseDegraded
			reason = dynamicReasonJoinFailed
			message = fmt.Sprintf("one or more hosts failed to join MarkLogic (%d/%d)", readyReplicas, desiredReplicas)
			if hasRestartRecoverySignals(hostStatuses) {
				reason = dynamicReasonClusterRestart
				message = fmt.Sprintf("restart recovery is degraded for one or more hosts (%d/%d)", readyReplicas, desiredReplicas)
			}
		}
		if err := oc.setDynamicStatusDetailed(phase, reason, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	pod := joinCandidates[0]
	hostFQDN := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
	currentAttempts := incrementDynamicHostAttempts(hostStatuses, pod.Name)
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateJoining, "joining host with dynamic token", "", currentAttempts)
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("joining %s into dynamic group", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}

	joinedHost, err := oc.joinDynamicPod(groupClient, clusterName, groupName, hostFQDN, tokenDuration)
	if err != nil {
		return oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}

	members, err = groupClient.ListGroupHosts(oc.Ctx, groupName)
	if err != nil {
		return oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}

	member, found := findGroupHostForPod(pod.Name, hostFQDN, members)
	if !found {
		if joinedHost.Name != "" {
			member = joinedHost
		} else {
			return oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, fmt.Errorf("host %s is not yet registered in MarkLogic", hostFQDN))
		}
	}

	hostStatuses, localReadyReplicas, readyReplicas, _ = oc.buildDynamicHostStatuses(pods, members, hostStatuses)
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateJoined, "", member.HostID, 0)

	if desiredReplicas <= readyReplicas {
		if err := oc.setDynamicStatusDetailed(dynamicPhaseIdle, "", "dynamic hosts are configured and at desired joined replicas", true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Continue()
	}

	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("joined %s, continuing scale-up (%d/%d)", pod.Name, readyReplicas, desiredReplicas), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

func (oc *OperatorContext) reconcileDynamicDeletionLifecycle(groupClient mlmanage.Client, clusterName, groupName string, desiredReplicas int32, pods []corev1.Pod) result.ReconcileResult {
	members, err := groupClient.ListGroupHosts(oc.Ctx, groupName)
	if err != nil {
		if oc.isOwningClusterDeletingOrGone() {
			return oc.releaseDynamicFinalizersWithoutBootstrap()
		}
		if statusErr := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonBootstrapNotReady, fmt.Sprintf("failed to query dynamic group membership during deletion cleanup: %v", err), true, true, true); statusErr != nil {
			return result.Error(statusErr)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	previousHosts := []marklogicv1.DynamicHostStatus{}
	if oc.MarklogicGroup.Status.Dynamic != nil {
		previousHosts = oc.MarklogicGroup.Status.Dynamic.Hosts
	}
	hostStatuses, localReadyReplicas, readyReplicas, _ := oc.buildDynamicHostStatuses(pods, members, previousHosts)
	hostStatuses = pruneRemovedHostStatuses(hostStatuses, pods, members)

	if len(members) > 0 {
		// During MarklogicGroup deletion we must drain all dynamic hosts,
		// independent of the last desired replica count.
		return oc.reconcileDynamicScaleDown(groupClient, clusterName, groupName, 0, true, pods, members, hostStatuses, localReadyReplicas, readyReplicas)
	}

	if err := oc.releaseDynamicPodFinalizers(pods); err != nil {
		if statusErr := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRemoveFailed, fmt.Sprintf("failed to release dynamic pod finalizers: %v", err), true, true, true, 0, localReadyReplicas, readyReplicas, hostStatuses); statusErr != nil {
			return result.Error(statusErr)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	if err := oc.setDynamicStatusDetailed(dynamicPhaseDeleting, "", "dynamic cleanup completed; releasing group finalizer", true, true, true, 0, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}

	removed, err := oc.removeDynamicGroupFinalizer()
	if err != nil {
		return result.Error(err)
	}
	if removed {
		return result.Done()
	}
	return result.Done()
}

func (oc *OperatorContext) reconcileDynamicScaleDown(groupClient mlmanage.Client, clusterName, groupName string, desiredReplicas int32, deleting bool, pods []corev1.Pod, members []mlmanage.GroupHost, hostStatuses []marklogicv1.DynamicHostStatus, localReadyReplicas, readyReplicas int32) result.ReconcileResult {
	storageRequiresRemove := deleting || !isDynamicPVCBacked(oc.MarklogicGroup)
	candidates := hostsAboveDesiredOrdinal(hostStatuses, desiredReplicas)

	if len(candidates) == 0 {
		phase := dynamicPhaseIdle
		reason := ""
		message := "dynamic scale-down cleanup is complete"
		if deleting {
			phase = dynamicPhaseDeleting
			message = "deletion cleanup in progress"
		}
		if hasFailedDynamicHost(hostStatuses) {
			phase = dynamicPhaseDegraded
			reason = dynamicReasonRemoveFailed
			message = "one or more dynamic hosts failed cleanup"
		}
		if err := oc.setDynamicStatusDetailed(phase, reason, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Continue()
	}

	for _, candidate := range candidates {
		pod := findDynamicPodByName(pods, candidate.PodName)
		member, memberFound := findGroupHostForPod(candidate.PodName, candidate.Hostname, members)
		hostID := candidate.HostID
		if hostID == "" && memberFound {
			hostID = member.HostID
		}

		if storageRequiresRemove {
			if memberFound {
				hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStateRemoving, "removing dynamic host from MarkLogic", hostID, incrementDynamicHostAttempts(hostStatuses, candidate.PodName))
				if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("removing dynamic host %s", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
					return result.Error(err)
				}

				if removeErr := oc.removeDynamicHostWithClusterFallback(groupClient, clusterName, hostID); removeErr != nil {
					if !isNoSuchHostManagementError(removeErr) {
						return oc.handleDynamicRemoveFailure(hostStatuses, candidate.PodName, candidate.Hostname, hostID, desiredReplicas, localReadyReplicas, readyReplicas, removeErr, deleting)
					}
				}
				hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStateRemoved, "host removed from MarkLogic; waiting for pod deletion", hostID, 0)
			}

			if pod != nil {
				if err := oc.releaseDynamicPodFinalizer(pod); err != nil {
					if statusErr := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRemoveFailed, fmt.Sprintf("failed to release pod finalizer for %s: %v", candidate.PodName, err), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); statusErr != nil {
						return result.Error(statusErr)
					}
					return result.RequeueSoon(dynamicJoinRequeueSeconds)
				}

				phase := dynamicPhaseReconciling
				if deleting {
					phase = dynamicPhaseDeleting
				}
				if err := oc.setDynamicStatusDetailed(phase, "", fmt.Sprintf("waiting for pod %s deletion after cleanup", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
					return result.Error(err)
				}
				return result.RequeueSoon(dynamicJoinRequeueSeconds)
			}

			if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("cleanup complete for host %s", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}

		hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStateRetained, "retaining host membership for pvc-backed scale-down", hostID, 0)
		if pod != nil {
			if err := oc.releaseDynamicPodFinalizer(pod); err != nil {
				if statusErr := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRemoveFailed, fmt.Sprintf("failed to release pod finalizer for %s: %v", candidate.PodName, err), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); statusErr != nil {
					return result.Error(statusErr)
				}
				return result.RequeueSoon(dynamicJoinRequeueSeconds)
			}

			if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("retaining pvc-backed host %s while waiting for pod deletion", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}

		if err := oc.setDynamicStatusDetailed(dynamicPhaseIdle, "", "pvc-backed dynamic hosts retained after scale-down", true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Continue()
	}

	return result.Continue()
}

func (oc *OperatorContext) reconcileDynamicStaleReplacement(groupClient mlmanage.Client, clusterName string, desiredReplicas int32, hostStatuses []marklogicv1.DynamicHostStatus, localReadyReplicas, readyReplicas int32, staleCandidates []marklogicv1.DynamicHostStatus) result.ReconcileResult {
	candidate := staleCandidates[0]
	hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStateRemoving, "removing stale host membership before rejoin", candidate.HostID, incrementDynamicHostAttempts(hostStatuses, candidate.PodName))
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("removing stale dynamic host entry for %s", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}

	if removeErr := oc.removeDynamicHostWithClusterFallback(groupClient, clusterName, candidate.HostID); removeErr != nil {
		return oc.handleDynamicRemoveFailure(hostStatuses, candidate.PodName, candidate.Hostname, candidate.HostID, desiredReplicas, localReadyReplicas, readyReplicas, removeErr, false)
	}

	hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStatePending, "stale host membership removed; waiting for token-based rejoin", "", 0)
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("stale host cleanup complete for %s; waiting for rejoin", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}

	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

func (oc *OperatorContext) staleEmptyDirReplacementCandidates(pods []corev1.Pod, members []mlmanage.GroupHost, previous []marklogicv1.DynamicHostStatus) []marklogicv1.DynamicHostStatus {
	if isDynamicPVCBacked(oc.MarklogicGroup) {
		return nil
	}

	statusByPod := map[string]marklogicv1.DynamicHostStatus{}
	for _, host := range previous {
		key := host.PodName
		if key == "" {
			key = hostnameToPodName(host.Hostname)
		}
		if key != "" {
			statusByPod[key] = host
		}
	}

	candidates := make([]marklogicv1.DynamicHostStatus, 0)
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		fqdn := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
		previousStatus, hasPrevious := statusByPod[pod.Name]
		member, memberFound := findGroupHostForPod(pod.Name, fqdn, members)
		if !isStaleEmptyDirReplacementMember(oc.MarklogicGroup, pod, previousStatus, hasPrevious, member, memberFound) {
			continue
		}
		candidates = append(candidates, marklogicv1.DynamicHostStatus{PodName: pod.Name, Hostname: fqdn, HostID: member.HostID, State: dynamicHostStateRejoinPending, Message: "stale host membership detected for recreated EmptyDir pod; removing stale host before rejoin", Attempts: previousStatus.Attempts})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		left := podOrdinal(candidates[i].PodName)
		right := podOrdinal(candidates[j].PodName)
		if left == right {
			return candidates[i].PodName < candidates[j].PodName
		}
		return left < right
	})

	return candidates
}

func isStaleEmptyDirReplacementMember(group *marklogicv1.MarklogicGroup, pod corev1.Pod, previousStatus marklogicv1.DynamicHostStatus, hasPrevious bool, member mlmanage.GroupHost, memberFound bool) bool {
	if group == nil || isDynamicPVCBacked(group) || !memberFound || !hasPrevious {
		return false
	}
	if pod.DeletionTimestamp != nil || !isPodLocallyReady(&pod) || pod.CreationTimestamp.IsZero() || previousStatus.LastUpdated == nil {
		return false
	}
	if !isDynamicHostMembershipState(previousStatus.State) {
		return false
	}
	if !pod.CreationTimestamp.Time.After(previousStatus.LastUpdated.Time) {
		return false
	}
	if strings.TrimSpace(member.HostID) == "" {
		return false
	}
	if strings.TrimSpace(previousStatus.HostID) != "" && strings.TrimSpace(previousStatus.HostID) != strings.TrimSpace(member.HostID) {
		return false
	}
	return true
}

func isDynamicHostMembershipState(state string) bool {
	switch strings.TrimSpace(state) {
	case dynamicHostStateJoined, dynamicHostStateRejoined, dynamicHostStateRetained:
		return true
	default:
		return false
	}
}

func (oc *OperatorContext) dynamicRestartRecoveryCandidates(pods []corev1.Pod, members []mlmanage.GroupHost, hostStatuses []marklogicv1.DynamicHostStatus) []corev1.Pod {
	hostStatusByPod := map[string]marklogicv1.DynamicHostStatus{}
	for _, host := range hostStatuses {
		hostStatusByPod[host.PodName] = host
	}

	candidates := make([]corev1.Pod, 0)
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil || !isPodLocallyReady(&pod) {
			continue
		}
		hostFQDN := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
		if _, found := findGroupHostForPod(pod.Name, hostFQDN, members); found {
			continue
		}
		hostStatus, hasStatus := hostStatusByPod[pod.Name]
		if !hasStatus || !isDynamicRestartRecoveryExpectedHost(hostStatus) {
			continue
		}
		if hostStatus.State == dynamicHostStateFailed && hostStatus.Attempts >= dynamicJoinRetryBudget {
			continue
		}
		candidates = append(candidates, pod)
	}

	return candidates
}

func isDynamicRestartRecoveryExpectedHost(host marklogicv1.DynamicHostStatus) bool {
	if strings.TrimSpace(host.HostID) != "" {
		return true
	}
	switch host.State {
	case dynamicHostStateJoined, dynamicHostStateRetained, dynamicHostStateRejoinPending, dynamicHostStateRejoining, dynamicHostStateRejoined:
		return true
	default:
		return false
	}
}

func (oc *OperatorContext) reconcileDynamicRestartRecovery(groupClient mlmanage.Client, clusterName, groupName, tokenDuration string, desiredReplicas int32, pods []corev1.Pod, members []mlmanage.GroupHost, hostStatuses []marklogicv1.DynamicHostStatus, localReadyReplicas, readyReplicas int32, restartCandidates []corev1.Pod) result.ReconcileResult {
	for _, candidate := range restartCandidates {
		hostFQDN := dynamicPodFQDN(oc.MarklogicGroup, candidate.Name)
		hostID := dynamicHostID(hostStatuses, candidate.Name)
		attempts := incrementDynamicHostAttempts(hostStatuses, candidate.Name)
		hostStatuses = setDynamicHostStatus(hostStatuses, candidate.Name, hostFQDN, dynamicHostStateRejoinPending, "membership lost; restart recovery rejoin pending", hostID, attempts)
	}

	pod := restartCandidates[0]
	hostFQDN := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
	hostID := dynamicHostID(hostStatuses, pod.Name)

	if isDynamicPVCBacked(oc.MarklogicGroup) {
		hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateRejoinPending, "clearing retained dynamic host state before restart recovery rejoin", hostID, incrementDynamicHostAttempts(hostStatuses, pod.Name))
		if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, fmt.Sprintf("clearing retained pvc state for %s before restart recovery rejoin", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}

		cleaned, cleanupErr := DynamicPVCRestartCleanup(oc, &pod)
		if cleanupErr != nil {
			return oc.handleDynamicRestartCleanupFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, cleanupErr)
		}
		if !cleaned {
			if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, fmt.Sprintf("waiting for retained pvc cleanup for %s", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}
	}

	currentAttempts := incrementDynamicHostAttempts(hostStatuses, pod.Name) + 1
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateRejoining, "rejoining host after restart membership loss", hostID, currentAttempts)
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, fmt.Sprintf("rejoining %s after restart membership loss", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}

	joinedHost, err := oc.joinDynamicPod(groupClient, clusterName, groupName, hostFQDN, tokenDuration)
	if err != nil {
		return oc.handleDynamicRestartJoinFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}

	members, err = groupClient.ListGroupHosts(oc.Ctx, groupName)
	if err != nil {
		return oc.handleDynamicRestartJoinFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}

	member, found := findGroupHostForPod(pod.Name, hostFQDN, members)
	if !found {
		if joinedHost.Name != "" {
			member = joinedHost
		} else {
			return oc.handleDynamicRestartJoinFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, fmt.Errorf("host %s is not yet registered in MarkLogic after restart recovery join", hostFQDN))
		}
	}

	hostStatuses, localReadyReplicas, readyReplicas, _ = oc.buildDynamicHostStatuses(pods, members, hostStatuses)
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateRejoined, "", member.HostID, 0)

	remainingRestartCandidates := oc.dynamicRestartRecoveryCandidates(pods, members, hostStatuses)
	if len(remainingRestartCandidates) == 0 && desiredReplicas <= readyReplicas {
		phase := dynamicPhaseIdle
		reason := ""
		message := "restart recovery completed; dynamic hosts are configured"
		if hasFailedDynamicHost(hostStatuses) {
			phase = dynamicPhaseDegraded
			reason = dynamicReasonClusterRestart
			message = "restart recovery completed with failed hosts requiring intervention"
		}
		if err := oc.setDynamicStatusDetailed(phase, reason, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		if phase == dynamicPhaseIdle {
			return result.Continue()
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, fmt.Sprintf("rejoined %s, continuing restart recovery (%d/%d)", pod.Name, readyReplicas, desiredReplicas), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

func (oc *OperatorContext) handleDynamicRestartCleanupFailure(hostStatuses []marklogicv1.DynamicHostStatus, podName, hostFQDN, hostID string, desiredReplicas, localReadyReplicas, readyReplicas int32, cleanupErr error) result.ReconcileResult {
	attempts := incrementDynamicHostAttempts(hostStatuses, podName) + 1
	message := fmt.Sprintf("restart recovery pvc cleanup failed for %s: %v", podName, cleanupErr)

	if attempts >= dynamicRestartCleanupRetryBudget {
		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, fmt.Sprintf("retry budget exhausted while cleaning retained pvc state for %s: %v", podName, cleanupErr), hostID, attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRetryBudgetExceeded, fmt.Sprintf("retry budget exhausted while cleaning retained pvc state for %s", podName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateRejoinPending, message, hostID, attempts)
	if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonClusterRestart, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

func (oc *OperatorContext) handleDynamicRestartJoinFailure(hostStatuses []marklogicv1.DynamicHostStatus, podName, hostFQDN, hostID string, desiredReplicas, localReadyReplicas, readyReplicas int32, joinErr error) result.ReconcileResult {
	attempts := incrementDynamicHostAttempts(hostStatuses, podName)
	message := fmt.Sprintf("restart recovery rejoin failed for %s: %v", podName, joinErr)

	if isPermanentAuthError(joinErr) {
		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, hostID, attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseFailed, dynamicReasonJoinFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if isTransientManagementError(joinErr) || isTokenExpiredError(joinErr) {
		if attempts >= dynamicJoinRetryBudget {
			hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, fmt.Sprintf("retry budget exhausted for restart recovery rejoin of %s: %v", podName, joinErr), hostID, attempts)
			if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRetryBudgetExceeded, fmt.Sprintf("retry budget exhausted while rejoining %s after restart membership loss", podName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}

		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateRejoinPending, message, hostID, attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonClusterRestart, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, hostID, attempts)
	if err := oc.setDynamicStatusDetailed(dynamicPhaseFailed, dynamicReasonJoinFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	return result.Done()
}

func (oc *OperatorContext) setDynamicStatus(phase, reason, message string, bootstrapReady, configured, dynamicHostsEnabled bool) error {
	current := oc.MarklogicGroup.Status.Dynamic
	desiredReplicas := int32(0)
	localReadyReplicas := int32(0)
	readyReplicas := int32(0)
	var hosts []marklogicv1.DynamicHostStatus
	if current != nil {
		desiredReplicas = current.DesiredReplicas
		localReadyReplicas = current.LocalReadyReplicas
		readyReplicas = current.ReadyReplicas
		hosts = current.Hosts
	}
	return oc.setDynamicStatusDetailed(phase, reason, message, bootstrapReady, configured, dynamicHostsEnabled, desiredReplicas, localReadyReplicas, readyReplicas, hosts)
}

func (oc *OperatorContext) setDynamicStatusDetailed(phase, reason, message string, bootstrapReady, configured, dynamicHostsEnabled bool, desiredReplicas, localReadyReplicas, readyReplicas int32, hosts []marklogicv1.DynamicHostStatus) error {
	var drain *marklogicv1.DynamicDrainStatus
	if current := oc.MarklogicGroup.Status.Dynamic; current != nil {
		// Membership updates must never drop the drain record.
		drain = current.Drain
	}
	return oc.writeDynamicStatus(phase, reason, message, bootstrapReady, configured, dynamicHostsEnabled, desiredReplicas, localReadyReplicas, readyReplicas, hosts, drain)
}

// writeDynamicStatus persists the dynamic status. A changed drain record is written with an
// optimistic lock so that a concurrent writer cannot be overwritten by a stale transition.
func (oc *OperatorContext) writeDynamicStatus(phase, reason, message string, bootstrapReady, configured, dynamicHostsEnabled bool, desiredReplicas, localReadyReplicas, readyReplicas int32, hosts []marklogicv1.DynamicHostStatus, drain *marklogicv1.DynamicDrainStatus) error {
	current := oc.MarklogicGroup.Status.Dynamic
	now := metav1.Now()

	lastTransitionTime := now.DeepCopy()
	if current != nil && current.LastTransitionTime != nil {
		lastTransitionTime = current.LastTransitionTime.DeepCopy()
	}
	if current == nil || current.Phase != phase || current.Reason != reason || current.Message != message {
		lastTransitionTime = now.DeepCopy()
	}

	hosts = reconcileDynamicHostLastUpdated(current, hosts, now)

	next := &marklogicv1.DynamicGroupStatus{
		Phase:               phase,
		Reason:              reason,
		Message:             message,
		LastTransitionTime:  lastTransitionTime,
		BootstrapReady:      bootstrapReady,
		Configured:          configured,
		DynamicHostsEnabled: dynamicHostsEnabled,
		DesiredReplicas:     desiredReplicas,
		LocalReadyReplicas:  localReadyReplicas,
		ReadyReplicas:       readyReplicas,
		Hosts:               hosts,
		Drain:               drain,
	}
	var currentDrain *marklogicv1.DynamicDrainStatus
	if current != nil {
		currentDrain = current.Drain
	}
	drainChanged := !reflect.DeepEqual(currentDrain, drain)
	dynamicUnchanged := current != nil && current.Phase == next.Phase && current.Reason == next.Reason && current.Message == next.Message && dynamicTimestampEqual(current.LastTransitionTime, next.LastTransitionTime) && current.BootstrapReady == next.BootstrapReady && current.Configured == next.Configured && current.DynamicHostsEnabled == next.DynamicHostsEnabled && current.DesiredReplicas == next.DesiredReplicas && current.LocalReadyReplicas == next.LocalReadyReplicas && current.ReadyReplicas == next.ReadyReplicas && reflect.DeepEqual(current.Hosts, next.Hosts) && !drainChanged

	patch := client.MergeFrom(oc.MarklogicGroup.DeepCopy())
	if drainChanged {
		patch = client.MergeFromWithOptions(oc.MarklogicGroup.DeepCopy(), client.MergeFromWithOptimisticLock{})
	}
	conditionChanged := oc.upsertDynamicHostsReadyCondition(next, now)
	if oc.upsertDynamicDrainConditions(drain, now) {
		conditionChanged = true
	}
	if dynamicUnchanged && !conditionChanged {
		return nil
	}

	oc.MarklogicGroup.Status.Dynamic = next
	if err := oc.Client.Status().Patch(oc.Ctx, oc.MarklogicGroup, patch); err != nil {
		return err
	}
	oc.emitDynamicLifecycleEvent(current, next)
	return nil
}

func (oc *OperatorContext) upsertDynamicHostsReadyCondition(next *marklogicv1.DynamicGroupStatus, now metav1.Time) bool {
	if next == nil {
		return false
	}

	status := dynamicHostsReadyConditionStatus(next)
	reason := dynamicHostsReadyConditionReason(next, status)
	message := strings.TrimSpace(next.Message)
	if message == "" {
		message = "dynamic host status updated"
	}

	newCondition := metav1.Condition{
		Type:               dynamicHostsReadyConditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: oc.MarklogicGroup.Generation,
		LastTransitionTime: now,
	}

	conditions := oc.MarklogicGroup.Status.Conditions
	for i := range conditions {
		if conditions[i].Type != dynamicHostsReadyConditionType {
			continue
		}

		existing := conditions[i]
		if existing.Status == newCondition.Status {
			newCondition.LastTransitionTime = existing.LastTransitionTime
		}
		if existing.Status == newCondition.Status && existing.Reason == newCondition.Reason && existing.Message == newCondition.Message && existing.ObservedGeneration == newCondition.ObservedGeneration {
			return false
		}
		conditions[i] = newCondition
		oc.MarklogicGroup.Status.Conditions = conditions
		return true
	}

	oc.MarklogicGroup.Status.Conditions = append(conditions, newCondition)
	return true
}

func dynamicHostsReadyConditionStatus(next *marklogicv1.DynamicGroupStatus) metav1.ConditionStatus {
	if next != nil && next.Phase == dynamicPhaseIdle && next.ReadyReplicas >= next.DesiredReplicas && !hasFailedDynamicHost(next.Hosts) {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

func dynamicHostsReadyConditionReason(next *marklogicv1.DynamicGroupStatus, status metav1.ConditionStatus) string {
	if status == metav1.ConditionTrue {
		return "DynamicHostsReady"
	}
	if next != nil && strings.TrimSpace(next.Reason) != "" {
		return strings.TrimSpace(next.Reason)
	}
	if next == nil {
		return "Unknown"
	}
	return dynamicPhaseEventReason(next.Phase)
}

func (oc *OperatorContext) emitDynamicLifecycleEvent(current, next *marklogicv1.DynamicGroupStatus) {
	if oc.Recorder == nil || next == nil {
		return
	}
	if current != nil && current.Phase == next.Phase && current.Reason == next.Reason {
		return
	}

	eventType := corev1.EventTypeNormal
	if next.Phase == dynamicPhaseDegraded || next.Phase == dynamicPhaseFailed {
		eventType = corev1.EventTypeWarning
	}

	reason := strings.TrimSpace(next.Reason)
	if reason == "" {
		reason = dynamicPhaseEventReason(next.Phase)
	}

	oc.Recorder.Eventf(
		oc.MarklogicGroup,
		eventType,
		reason,
		"dynamic lifecycle transitioned from phase=%s reason=%s to phase=%s reason=%s: %s",
		dynamicStatusValue(current, "phase"),
		dynamicStatusValue(current, "reason"),
		next.Phase,
		strings.TrimSpace(next.Reason),
		next.Message,
	)
}

func dynamicPhaseEventReason(phase string) string {
	switch strings.TrimSpace(phase) {
	case dynamicPhasePending:
		return "DynamicPending"
	case dynamicPhaseReconciling:
		return "DynamicReconciling"
	case dynamicPhaseIdle:
		return "DynamicIdle"
	case dynamicPhaseDeleting:
		return "DynamicDeleting"
	case dynamicPhaseDegraded:
		return "DynamicDegraded"
	case dynamicPhaseFailed:
		return "DynamicFailed"
	default:
		return "DynamicStatusUpdated"
	}
}

func dynamicStatusValue(status *marklogicv1.DynamicGroupStatus, field string) string {
	if status == nil {
		return ""
	}
	if field == "reason" {
		return strings.TrimSpace(status.Reason)
	}
	return strings.TrimSpace(status.Phase)
}

func dynamicTimestampEqual(left, right *metav1.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(right)
}

func reconcileDynamicHostLastUpdated(current *marklogicv1.DynamicGroupStatus, hosts []marklogicv1.DynamicHostStatus, now metav1.Time) []marklogicv1.DynamicHostStatus {
	if len(hosts) == 0 {
		return hosts
	}

	previousByKey := map[string]marklogicv1.DynamicHostStatus{}
	if current != nil {
		for _, host := range current.Hosts {
			key := dynamicHostStatusKey(host)
			if key != "" {
				previousByKey[key] = host
			}
		}
	}

	updatedHosts := make([]marklogicv1.DynamicHostStatus, 0, len(hosts))
	for _, host := range hosts {
		updated := host
		key := dynamicHostStatusKey(host)
		if previous, found := previousByKey[key]; found && dynamicHostEquivalentWithoutTimestamp(previous, host) && previous.LastUpdated != nil {
			updated.LastUpdated = previous.LastUpdated.DeepCopy()
		} else {
			updated.LastUpdated = now.DeepCopy()
		}
		updatedHosts = append(updatedHosts, updated)
	}

	return updatedHosts
}

func dynamicHostStatusKey(host marklogicv1.DynamicHostStatus) string {
	if host.PodName != "" {
		return "pod:" + host.PodName
	}
	if host.Hostname != "" {
		return "host:" + host.Hostname
	}
	if host.HostID != "" {
		return "id:" + host.HostID
	}
	return ""
}

func dynamicHostEquivalentWithoutTimestamp(left, right marklogicv1.DynamicHostStatus) bool {
	return left.PodName == right.PodName &&
		left.Hostname == right.Hostname &&
		left.HostID == right.HostID &&
		left.State == right.State &&
		left.Message == right.Message &&
		left.Attempts == right.Attempts
}

func (oc *OperatorContext) getOwningClusterName() (string, error) {
	for _, ownerRef := range oc.MarklogicGroup.OwnerReferences {
		if ownerRef.Kind == "MarklogicCluster" {
			return ownerRef.Name, nil
		}
	}
	if strings.HasSuffix(oc.MarklogicGroup.Spec.SecretName, "-admin") {
		return strings.TrimSuffix(oc.MarklogicGroup.Spec.SecretName, "-admin"), nil
	}
	return "", fmt.Errorf("unable to resolve owning MarklogicCluster for dynamic group")
}

func (oc *OperatorContext) ensureDynamicCredentialSecret(clusterName string) (*corev1.Secret, error) {
	secretName := dynamicCredentialSecretName(clusterName)
	nsName := types.NamespacedName{Name: secretName, Namespace: oc.MarklogicGroup.Namespace}
	desiredOwnerRef, hasDesiredOwnerRef := oc.dynamicCredentialSecretClusterOwnerRef()
	secret := &corev1.Secret{}
	if err := oc.Client.Get(oc.Ctx, nsName, secret); err == nil {
		reconciledOwnerRefs := reconcileDynamicCredentialSecretOwnerRefs(secret.GetOwnerReferences(), desiredOwnerRef, hasDesiredOwnerRef)
		if !reflect.DeepEqual(secret.GetOwnerReferences(), reconciledOwnerRefs) {
			secret.SetOwnerReferences(reconciledOwnerRefs)
			if err := oc.Client.Update(oc.Ctx, secret); err != nil {
				return nil, err
			}
		}
		return secret, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}

	labels := getSelectorLabels(clusterName)
	annotations := oc.GetOperatorAnnotations()
	secretMeta := generateObjectMeta(secretName, oc.MarklogicGroup.Namespace, labels, annotations)
	secretData := generateDynamicSecretData(clusterName)
	secretDef := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: secretMeta,
		Type:       corev1.SecretTypeOpaque,
		Data:       secretData,
	}
	if hasDesiredOwnerRef {
		secretDef.SetOwnerReferences([]metav1.OwnerReference{desiredOwnerRef})
	}

	if err := oc.Client.Create(oc.Ctx, secretDef); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}

	if err := oc.Client.Get(oc.Ctx, nsName, secret); err != nil {
		return nil, err
	}
	return secret, nil
}

func (oc *OperatorContext) dynamicCredentialSecretClusterOwnerRef() (metav1.OwnerReference, bool) {
	for _, ownerRef := range oc.MarklogicGroup.OwnerReferences {
		if ownerRef.Kind != "MarklogicCluster" {
			continue
		}
		clusterOwnerRef := ownerRef
		controller := true
		clusterOwnerRef.Controller = &controller
		return clusterOwnerRef, true
	}
	return metav1.OwnerReference{}, false
}

func reconcileDynamicCredentialSecretOwnerRefs(currentOwnerRefs []metav1.OwnerReference, desiredClusterOwnerRef metav1.OwnerReference, hasDesiredClusterOwnerRef bool) []metav1.OwnerReference {
	reconciled := make([]metav1.OwnerReference, 0, len(currentOwnerRefs)+1)
	for _, ownerRef := range currentOwnerRefs {
		if ownerRef.Kind == "MarklogicGroup" {
			continue
		}
		if hasDesiredClusterOwnerRef && ownerRef.Kind == "MarklogicCluster" {
			continue
		}
		reconciled = append(reconciled, ownerRef)
	}
	if hasDesiredClusterOwnerRef {
		reconciled = append(reconciled, desiredClusterOwnerRef)
	}
	return reconciled
}

func (oc *OperatorContext) readCredentialSecret(secretName string) (string, string, error) {
	secret := &corev1.Secret{}
	nsName := types.NamespacedName{Name: secretName, Namespace: oc.MarklogicGroup.Namespace}
	if err := oc.Client.Get(oc.Ctx, nsName, secret); err != nil {
		return "", "", err
	}
	username, hasUser := secret.Data["username"]
	password, hasPass := secret.Data["password"]
	if !hasUser || !hasPass {
		return "", "", fmt.Errorf("secret %s missing username/password", secretName)
	}
	return string(username), string(password), nil
}

func resolvedMarkLogicGroupName(group *marklogicv1.MarklogicGroup) string {
	if group.Spec.GroupConfig != nil && strings.TrimSpace(group.Spec.GroupConfig.Name) != "" {
		return group.Spec.GroupConfig.Name
	}
	if strings.TrimSpace(group.Spec.Name) != "" {
		return group.Spec.Name
	}
	return group.Name
}

func isSupportedMarkLogicVersion(version string) bool {
	version = strings.TrimSpace(version)
	if version == "" {
		return false
	}
	parts := strings.SplitN(version, ".", 2)
	majorPart := parts[0]
	majorPart = strings.TrimLeftFunc(majorPart, func(r rune) bool { return r < '0' || r > '9' })
	if majorPart == "" {
		return false
	}
	major, err := strconv.Atoi(majorPart)
	if err != nil {
		return false
	}
	return major >= minimumSupportedMarkLogicVersion
}

func isTransientManagementError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	if isNoSuchClusterManagementError(err) {
		return true
	}
	if strings.Contains(message, "timeout") || strings.Contains(message, "connection refused") || strings.Contains(message, "no such host") || strings.Contains(message, "temporary") {
		return true
	}
	statusMatch := statusCodeRegex.FindStringSubmatch(message)
	if len(statusMatch) != 2 {
		return false
	}
	statusCode, convErr := strconv.Atoi(statusMatch[1])
	if convErr != nil {
		return false
	}
	return statusCode == 429 || statusCode >= 500
}

func isPermanentAuthError(err error) bool {
	statusCode, ok := statusCodeFromError(err)
	if !ok {
		return false
	}
	return statusCode == 401 || statusCode == 403
}

func isTokenExpiredError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "token") && strings.Contains(message, "expired")
}

func isNoSuchHostManagementError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "xdmp-nosuchhost") || strings.Contains(message, "no such host")
}

func isNoSuchClusterManagementError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "xdmp-nosuchcluster") || strings.Contains(message, "no such cluster")
}

func statusCodeFromError(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	statusMatch := statusCodeRegex.FindStringSubmatch(strings.ToLower(err.Error()))
	if len(statusMatch) != 2 {
		return 0, false
	}
	statusCode, convErr := strconv.Atoi(statusMatch[1])
	if convErr != nil {
		return 0, false
	}
	return statusCode, true
}

// bootstrapHostConfirmedOnline checks the bootstrap host itself. The host listing reports only a
// cluster-wide offline count, so a stopped dynamic host whose membership is retained for PVC reuse
// would otherwise make the bootstrap host look offline and stop the dynamic lifecycle.
func bootstrapHostConfirmedOnline(oc *OperatorContext, client mlmanage.Client, hostName string) bool {
	online, err := client.GetHostOnline(oc.Ctx, hostName)
	return err == nil && online
}

func (oc *OperatorContext) shouldSuppressBootstrapTransientDegrade(err error) bool {
	if err == nil || !isTransientManagementError(err) {
		return false
	}

	return oc.isHealthyDynamicSteadyStatus()
}

func (oc *OperatorContext) shouldSuppressBootstrapHostOfflineDegrade() bool {
	return oc.isHealthyDynamicSteadyStatus()
}

func (oc *OperatorContext) isHealthyDynamicSteadyStatus() bool {
	if oc == nil || oc.MarklogicGroup == nil {
		return false
	}
	if oc.MarklogicGroup.DeletionTimestamp != nil {
		return false
	}

	current := oc.MarklogicGroup.Status.Dynamic
	if current == nil {
		return false
	}

	if current.Phase != dynamicPhaseIdle {
		if !(current.Phase == dynamicPhaseReconciling && current.Reason == dynamicReasonClusterRestart) {
			return false
		}
	}

	if current.ReadyReplicas < desiredDynamicReplicas(oc.MarklogicGroup) {
		return false
	}

	if hasFailedDynamicHost(current.Hosts) {
		return false
	}

	return true
}

func desiredDynamicReplicas(group *marklogicv1.MarklogicGroup) int32 {
	if group.Spec.Replicas != nil {
		return *group.Spec.Replicas
	}
	return 1
}

func dynamicTokenDuration(group *marklogicv1.MarklogicGroup) string {
	if group.Spec.Dynamic != nil && strings.TrimSpace(group.Spec.Dynamic.TokenDuration) != "" {
		return strings.TrimSpace(group.Spec.Dynamic.TokenDuration)
	}
	return "PT15M"
}

func isValidDynamicTokenDuration(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	if trimmed == "P" || trimmed == "PT" {
		return false
	}
	return iso8601DurationRegex.MatchString(trimmed)
}

func (oc *OperatorContext) reconcileDynamicScaleUp(groupClient mlmanage.Client, clusterName, groupName, tokenDuration string, desiredReplicas int32) result.ReconcileResult {
	pods, err := oc.listDynamicPods()
	if err != nil {
		if statusErr := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonJoinFailed, fmt.Sprintf("failed to list dynamic pods: %v", err), true, true, true); statusErr != nil {
			return result.Error(statusErr)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	members, err := groupClient.ListGroupHosts(oc.Ctx, groupName)
	if err != nil {
		localReadyReplicas := countLocalReadyPods(pods)
		currentReadyReplicas := int32(0)
		hosts := []marklogicv1.DynamicHostStatus{}
		if oc.MarklogicGroup.Status.Dynamic != nil {
			currentReadyReplicas = oc.MarklogicGroup.Status.Dynamic.ReadyReplicas
			hosts = oc.MarklogicGroup.Status.Dynamic.Hosts
		}
		phase := dynamicPhaseDegraded
		reason := dynamicReasonJoinFailed
		if isPermanentAuthError(err) {
			phase = dynamicPhaseFailed
		}
		if statusErr := oc.setDynamicStatusDetailed(phase, reason, fmt.Sprintf("failed to query dynamic group membership: %v", err), true, true, true, desiredReplicas, localReadyReplicas, currentReadyReplicas, hosts); statusErr != nil {
			return result.Error(statusErr)
		}
		if phase == dynamicPhaseFailed {
			return result.Done()
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	previousHosts := []marklogicv1.DynamicHostStatus{}
	if oc.MarklogicGroup.Status.Dynamic != nil {
		previousHosts = oc.MarklogicGroup.Status.Dynamic.Hosts
	}
	hostStatuses, localReadyReplicas, readyReplicas, joinCandidates := oc.buildDynamicHostStatuses(pods, members, previousHosts)
	hostStatuses = markDynamicPodStartupTimeouts(oc.MarklogicGroup, pods, hostStatuses, time.Now())

	if desiredReplicas <= readyReplicas {
		phase := dynamicPhaseIdle
		reason := ""
		message := "dynamic hosts are configured and at desired joined replicas"
		if hasFailedDynamicHost(hostStatuses) {
			phase = dynamicPhaseDegraded
			reason = dynamicReasonJoinFailed
			message = "one or more dynamic hosts failed and require intervention"
			if hasPodStartupTimeoutFailure(hostStatuses) {
				reason = dynamicReasonPodStartupTimeout
				message = "one or more dynamic pods did not reach local readiness before startup timeout"
			}
		}
		if err := oc.setDynamicStatusDetailed(phase, reason, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		if phase == dynamicPhaseIdle {
			return result.Continue()
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	if len(joinCandidates) == 0 {
		phase := dynamicPhaseReconciling
		reason := ""
		message := fmt.Sprintf("waiting for local-ready pods to join MarkLogic (%d/%d)", readyReplicas, desiredReplicas)
		if hasPodStartupTimeoutFailure(hostStatuses) {
			phase = dynamicPhaseDegraded
			reason = dynamicReasonPodStartupTimeout
			message = fmt.Sprintf("one or more dynamic pods did not reach local readiness before startup timeout (%d/%d)", readyReplicas, desiredReplicas)
		} else if hasFailedDynamicHost(hostStatuses) {
			phase = dynamicPhaseDegraded
			reason = dynamicReasonJoinFailed
			message = fmt.Sprintf("one or more hosts failed to join MarkLogic (%d/%d)", readyReplicas, desiredReplicas)
		}
		if err := oc.setDynamicStatusDetailed(phase, reason, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	pod := joinCandidates[0]
	hostFQDN := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
	currentAttempts := incrementDynamicHostAttempts(hostStatuses, pod.Name)
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateJoining, "joining host with dynamic token", "", currentAttempts)
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("joining %s into dynamic group", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}

	joinedHost, err := oc.joinDynamicPod(groupClient, clusterName, groupName, hostFQDN, tokenDuration)
	if err != nil {
		return oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}

	members, err = groupClient.ListGroupHosts(oc.Ctx, groupName)
	if err != nil {
		return oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}

	member, found := findGroupHostForPod(pod.Name, hostFQDN, members)
	if !found {
		if joinedHost.Name != "" {
			member = joinedHost
		} else {
			return oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, fmt.Errorf("host %s is not yet registered in MarkLogic", hostFQDN))
		}
	}

	hostStatuses, localReadyReplicas, readyReplicas, _ = oc.buildDynamicHostStatuses(pods, members, hostStatuses)
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateJoined, "", member.HostID, 0)

	if desiredReplicas <= readyReplicas {
		if err := oc.setDynamicStatusDetailed(dynamicPhaseIdle, "", "dynamic hosts are configured and at desired joined replicas", true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Continue()
	}

	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("joined %s, continuing scale-up (%d/%d)", pod.Name, readyReplicas, desiredReplicas), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

func (oc *OperatorContext) handleDynamicJoinFailure(hostStatuses []marklogicv1.DynamicHostStatus, podName, hostFQDN string, desiredReplicas, localReadyReplicas, readyReplicas int32, joinErr error) result.ReconcileResult {
	currentAttempts := incrementDynamicHostAttempts(hostStatuses, podName)
	attempts := currentAttempts + 1
	message := fmt.Sprintf("join failed for %s: %v", podName, joinErr)

	if isNoSuchClusterManagementError(joinErr) {
		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStatePending, message, "", currentAttempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonBootstrapNotReady, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	if isPermanentAuthError(joinErr) {
		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, "", attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseFailed, dynamicReasonJoinFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if isTransientManagementError(joinErr) || isTokenExpiredError(joinErr) {
		if attempts >= dynamicJoinRetryBudget {
			hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, fmt.Sprintf("retry budget exhausted for %s: %v", podName, joinErr), "", attempts)
			if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRetryBudgetExceeded, fmt.Sprintf("retry budget exhausted while joining %s", podName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}

		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStatePending, message, "", attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonJoinFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, "", attempts)
	if err := oc.setDynamicStatusDetailed(dynamicPhaseFailed, dynamicReasonJoinFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	return result.Done()
}

func (oc *OperatorContext) handleDynamicRemoveFailure(hostStatuses []marklogicv1.DynamicHostStatus, podName, hostFQDN, hostID string, desiredReplicas, localReadyReplicas, readyReplicas int32, removeErr error, deleting bool) result.ReconcileResult {
	attempts := incrementDynamicHostAttempts(hostStatuses, podName) + 1
	message := fmt.Sprintf("remove failed for %s: %v", podName, removeErr)

	phase := dynamicPhaseDegraded
	if deleting {
		phase = dynamicPhaseDeleting
	}

	if isPermanentAuthError(removeErr) {
		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, hostID, attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseFailed, dynamicReasonRemoveFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if isTransientManagementError(removeErr) {
		if attempts >= dynamicRemoveRetryBudget {
			hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, fmt.Sprintf("retry budget exhausted for %s: %v", podName, removeErr), hostID, attempts)
			if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRetryBudgetExceeded, fmt.Sprintf("retry budget exhausted while removing %s", podName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}

		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateRemoving, message, hostID, attempts)
		if err := oc.setDynamicStatusDetailed(phase, dynamicReasonRemoveFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, hostID, attempts)
	if err := oc.setDynamicStatusDetailed(dynamicPhaseFailed, dynamicReasonRemoveFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	return result.Done()
}

func (oc *OperatorContext) joinDynamicPod(groupClient mlmanage.Client, clusterName, groupName, hostFQDN, tokenDuration string) (mlmanage.GroupHost, error) {
	effectiveClusterName := clusterName
	token, tokenHost, err := oc.requestDynamicTokenWithHostFallback(groupClient, effectiveClusterName, groupName, hostFQDN, tokenDuration)
	if err != nil && isNoSuchClusterManagementError(err) {
		for _, fallbackClusterName := range oc.resolveDynamicClusterNameCandidates(groupClient, effectiveClusterName) {
			token, tokenHost, err = oc.requestDynamicTokenWithHostFallback(groupClient, fallbackClusterName, groupName, hostFQDN, tokenDuration)
			if err == nil {
				effectiveClusterName = fallbackClusterName
				break
			}
			if !isNoSuchClusterManagementError(err) {
				break
			}
		}
	}
	if err != nil {
		return mlmanage.GroupHost{}, err
	}

	err = groupClient.JoinDynamicHost(oc.Ctx, hostFQDN, token)
	if err != nil && isTokenExpiredError(err) {
		token, tokenErr := groupClient.RequestDynamicHostToken(oc.Ctx, effectiveClusterName, groupName, tokenHost, tokenDuration)
		if tokenErr != nil {
			return mlmanage.GroupHost{}, tokenErr
		}
		err = groupClient.JoinDynamicHost(oc.Ctx, hostFQDN, token)
	}
	if err != nil {
		return mlmanage.GroupHost{}, err
	}

	members, err := groupClient.ListGroupHosts(oc.Ctx, groupName)
	if err != nil {
		return mlmanage.GroupHost{}, err
	}
	member, found := findGroupHostForPod(hostnameToPodName(hostFQDN), hostFQDN, members)
	if !found {
		return mlmanage.GroupHost{}, fmt.Errorf("joined host %s not yet visible in group membership", hostFQDN)
	}
	return member, nil
}

func (oc *OperatorContext) requestDynamicTokenWithHostFallback(groupClient mlmanage.Client, clusterName, groupName, hostFQDN, tokenDuration string) (string, string, error) {
	tokenHost := hostFQDN
	token, err := groupClient.RequestDynamicHostToken(oc.Ctx, clusterName, groupName, tokenHost, tokenDuration)
	if err != nil && isNoSuchHostManagementError(err) && oc.MarklogicGroup != nil {
		bootstrapHost := strings.TrimSpace(oc.MarklogicGroup.Spec.BootstrapHost)
		if bootstrapHost != "" && !strings.EqualFold(bootstrapHost, tokenHost) {
			tokenHost = bootstrapHost
			token, err = groupClient.RequestDynamicHostToken(oc.Ctx, clusterName, groupName, tokenHost, tokenDuration)
		}
	}

	return token, tokenHost, err
}

func (oc *OperatorContext) resolveDynamicClusterNameCandidates(groupClient mlmanage.Client, currentClusterName string) []string {
	candidates := make([]string, 0, 4)
	seen := make(map[string]struct{})

	// ResolveClusterName (GET /manage/v2) returns the actual cluster name from the
	// version envelope "name" field and is more authoritative than ResolveClusterNameCandidates
	// (GET /manage/v2/clusters), which may return API-format envelope keys. Add it first
	// so callers try the authoritative name before falling back to list candidates.
	if resolvedClusterName, err := groupClient.ResolveClusterName(oc.Ctx); err == nil {
		candidates = appendUniqueDynamicClusterCandidate(candidates, seen, currentClusterName, resolvedClusterName)
	}

	if resolver, ok := groupClient.(interface {
		ResolveClusterNameCandidates(context.Context) ([]string, error)
	}); ok {
		if resolvedCandidates, err := resolver.ResolveClusterNameCandidates(oc.Ctx); err == nil {
			for _, candidate := range resolvedCandidates {
				candidates = appendUniqueDynamicClusterCandidate(candidates, seen, currentClusterName, candidate)
			}
		}
	}

	return candidates
}

func appendUniqueDynamicClusterCandidate(candidates []string, seen map[string]struct{}, currentClusterName, value string) []string {
	candidate := strings.TrimSpace(value)
	if candidate == "" || strings.EqualFold(candidate, currentClusterName) {
		return candidates
	}
	if _, exists := seen[candidate]; exists {
		return candidates
	}
	seen[candidate] = struct{}{}
	return append(candidates, candidate)
}

func (oc *OperatorContext) removeDynamicHostWithClusterFallback(groupClient mlmanage.Client, clusterName, hostID string) error {
	err := groupClient.RemoveDynamicHost(oc.Ctx, clusterName, hostID)
	if err == nil || !isNoSuchClusterManagementError(err) {
		return err
	}

	for _, fallbackClusterName := range oc.resolveDynamicClusterNameCandidates(groupClient, clusterName) {
		retryErr := groupClient.RemoveDynamicHost(oc.Ctx, fallbackClusterName, hostID)
		if retryErr == nil {
			return nil
		}
		err = retryErr
		if !isNoSuchClusterManagementError(retryErr) {
			return retryErr
		}
	}

	return err
}

func (oc *OperatorContext) listDynamicPods() ([]corev1.Pod, error) {
	labels := getSelectorLabelsByComponent(oc.MarklogicGroup.Spec.Name, true)
	podList := &corev1.PodList{}
	if err := oc.Client.List(oc.Ctx, podList, client.InNamespace(oc.MarklogicGroup.Namespace), client.MatchingLabels(labels)); err != nil {
		return nil, err
	}
	pods := make([]corev1.Pod, 0, len(podList.Items))
	for _, pod := range podList.Items {
		pods = append(pods, pod)
	}
	sort.SliceStable(pods, func(i, j int) bool {
		leftOrdinal := podOrdinal(pods[i].Name)
		rightOrdinal := podOrdinal(pods[j].Name)
		if leftOrdinal == rightOrdinal {
			return pods[i].Name < pods[j].Name
		}
		return leftOrdinal < rightOrdinal
	})
	return pods, nil
}

func (oc *OperatorContext) buildDynamicHostStatuses(pods []corev1.Pod, members []mlmanage.GroupHost, previous []marklogicv1.DynamicHostStatus) ([]marklogicv1.DynamicHostStatus, int32, int32, []corev1.Pod) {
	statusByPod := map[string]marklogicv1.DynamicHostStatus{}
	for _, host := range previous {
		key := host.PodName
		if key == "" {
			key = hostnameToPodName(host.Hostname)
		}
		if key != "" {
			statusByPod[key] = host
		}
	}

	statuses := make([]marklogicv1.DynamicHostStatus, 0, len(pods)+len(members))
	statusSeen := map[string]bool{}
	joinCandidates := []corev1.Pod{}
	localReadyReplicas := int32(0)
	readyReplicas := int32(0)

	for _, pod := range pods {
		fqdn := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
		previousStatus, hasPrevious := statusByPod[pod.Name]
		member, memberFound := findGroupHostForPod(pod.Name, fqdn, members)
		staleEmptyDirMember := isStaleEmptyDirReplacementMember(oc.MarklogicGroup, pod, previousStatus, hasPrevious, member, memberFound)
		locallyReady := isPodLocallyReady(&pod)
		if locallyReady {
			localReadyReplicas++
		}

		hostStatus := marklogicv1.DynamicHostStatus{
			PodName:  pod.Name,
			Hostname: fqdn,
			State:    dynamicHostStatePending,
		}
		if hasPrevious {
			hostStatus.Attempts = previousStatus.Attempts
			hostStatus.Message = previousStatus.Message
			hostStatus.HostID = previousStatus.HostID
		}

		if memberFound && !staleEmptyDirMember {
			hostStatus.State = dynamicHostStateJoined
			hostStatus.HostID = member.HostID
			hostStatus.Attempts = 0
			hostStatus.Message = ""
			if hasPrevious {
				if hostStatus.HostID == "" {
					hostStatus.HostID = previousStatus.HostID
				}
				preservePreviousState := false
				switch previousStatus.State {
				case dynamicHostStateRetained, dynamicHostStateRemoving, dynamicHostStateRemoved, dynamicHostStateRejoined:
					preservePreviousState = true
				case dynamicHostStateFailed:
					preservePreviousState = shouldPreserveFailedDynamicHostState(previousStatus, pod, member)
				}
				if preservePreviousState {
					hostStatus.State = previousStatus.State
					hostStatus.Attempts = previousStatus.Attempts
					hostStatus.Message = previousStatus.Message
				}
			}
			if locallyReady {
				readyReplicas++
			}
		} else if staleEmptyDirMember {
			hostStatus.State = dynamicHostStateRejoinPending
			hostStatus.HostID = member.HostID
			hostStatus.Message = "stale host membership detected for recreated EmptyDir pod; removing stale host before rejoin"
		} else if hasPrevious && previousStatus.State == dynamicHostStateFailed && previousStatus.Attempts >= dynamicJoinRetryBudget && !isNoSuchClusterFailureMessage(previousStatus.Message) {
			hostStatus.State = dynamicHostStateFailed
			if hostStatus.Message == "" {
				hostStatus.Message = "retry budget exhausted"
			}
		} else if !locallyReady {
			hostStatus.State = dynamicHostStatePending
			if hostStatus.Message == "" {
				hostStatus.Message = "waiting for pod local readiness"
			}
		} else if pod.DeletionTimestamp == nil {
			hostStatus.State = dynamicHostStatePending
			hostStatus.Message = ""
			joinCandidates = append(joinCandidates, pod)
		} else {
			hostStatus.State = dynamicHostStatePending
			if hostStatus.Message == "" {
				hostStatus.Message = "waiting for pod deletion to complete"
			}
		}

		statuses = append(statuses, hostStatus)
		statusSeen[pod.Name] = true
	}

	for _, member := range members {
		podName := hostnameToPodName(member.Name)
		if podName == "" || statusSeen[podName] {
			continue
		}
		if previousStatus, hasPrevious := statusByPod[podName]; hasPrevious && previousStatus.State == dynamicHostStateRetained {
			statuses = append(statuses, marklogicv1.DynamicHostStatus{PodName: podName, Hostname: member.Name, HostID: member.HostID, State: dynamicHostStateRetained, Message: previousStatus.Message, Attempts: previousStatus.Attempts})
		} else {
			statuses = append(statuses, marklogicv1.DynamicHostStatus{PodName: podName, Hostname: member.Name, HostID: member.HostID, State: dynamicHostStateJoined})
		}
		statusSeen[podName] = true
	}

	for _, previousStatus := range previous {
		podName := previousStatus.PodName
		if podName == "" {
			podName = hostnameToPodName(previousStatus.Hostname)
		}
		if podName == "" || statusSeen[podName] {
			continue
		}
		if previousStatus.State == dynamicHostStateRetained || previousStatus.State == dynamicHostStateFailed || previousStatus.State == dynamicHostStateRemoving || previousStatus.State == dynamicHostStateRemoved {
			statuses = append(statuses, previousStatus)
			statusSeen[podName] = true
		}
	}

	return statuses, localReadyReplicas, readyReplicas, joinCandidates
}

func shouldPreserveFailedDynamicHostState(previousStatus marklogicv1.DynamicHostStatus, pod corev1.Pod, member mlmanage.GroupHost) bool {
	if isNoSuchClusterFailureMessage(previousStatus.Message) {
		return false
	}

	if strings.Contains(strings.ToLower(previousStatus.Message), "restart recovery") {
		return false
	}

	if previousStatus.LastUpdated != nil && !pod.CreationTimestamp.IsZero() && pod.CreationTimestamp.Time.After(previousStatus.LastUpdated.Time) {
		return false
	}

	previousHostID := strings.TrimSpace(previousStatus.HostID)
	memberHostID := strings.TrimSpace(member.HostID)
	if previousHostID != "" && memberHostID != "" && previousHostID != memberHostID {
		return false
	}

	return true
}

func isNoSuchClusterFailureMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "nosuchcluster") || strings.Contains(lower, "no such cluster")
}

func pruneRemovedHostStatuses(hosts []marklogicv1.DynamicHostStatus, pods []corev1.Pod, members []mlmanage.GroupHost) []marklogicv1.DynamicHostStatus {
	memberByPod := map[string]bool{}
	for _, member := range members {
		memberByPod[hostnameToPodName(member.Name)] = true
	}
	podByName := map[string]bool{}
	for _, pod := range pods {
		podByName[pod.Name] = true
	}

	filtered := make([]marklogicv1.DynamicHostStatus, 0, len(hosts))
	for _, host := range hosts {
		if host.State == dynamicHostStateRemoved && !podByName[host.PodName] && !memberByPod[host.PodName] {
			continue
		}
		filtered = append(filtered, host)
	}
	return filtered
}

func hostsAboveDesiredOrdinal(hosts []marklogicv1.DynamicHostStatus, desiredReplicas int32) []marklogicv1.DynamicHostStatus {
	candidates := make([]marklogicv1.DynamicHostStatus, 0, len(hosts))
	for _, host := range hosts {
		if int32(podOrdinal(host.PodName)) >= desiredReplicas {
			candidates = append(candidates, host)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		left := podOrdinal(candidates[i].PodName)
		right := podOrdinal(candidates[j].PodName)
		if left == right {
			return candidates[i].PodName > candidates[j].PodName
		}
		return left > right
	})
	return candidates
}

func hasPodsAboveDesiredOrdinal(pods []corev1.Pod, desiredReplicas int32) bool {
	for _, pod := range pods {
		if int32(podOrdinal(pod.Name)) >= desiredReplicas {
			return true
		}
	}
	return false
}

func findDynamicPodByName(pods []corev1.Pod, podName string) *corev1.Pod {
	for i := range pods {
		if pods[i].Name == podName {
			return &pods[i]
		}
	}
	return nil
}

func isDynamicPVCBacked(group *marklogicv1.MarklogicGroup) bool {
	if group == nil || group.Spec.Persistence == nil {
		return false
	}
	return group.Spec.Persistence.Enabled
}

func (oc *OperatorContext) ensureDynamicGroupFinalizer() (bool, error) {
	if controllerutil.ContainsFinalizer(oc.MarklogicGroup, dynamicGroupCleanupFinalizer) {
		return false, nil
	}
	patch := client.MergeFrom(oc.MarklogicGroup.DeepCopy())
	controllerutil.AddFinalizer(oc.MarklogicGroup, dynamicGroupCleanupFinalizer)
	if err := oc.Client.Patch(oc.Ctx, oc.MarklogicGroup, patch); err != nil {
		return false, err
	}
	return true, nil
}

func (oc *OperatorContext) removeDynamicGroupFinalizer() (bool, error) {
	if !controllerutil.ContainsFinalizer(oc.MarklogicGroup, dynamicGroupCleanupFinalizer) {
		return false, nil
	}
	patch := client.MergeFrom(oc.MarklogicGroup.DeepCopy())
	controllerutil.RemoveFinalizer(oc.MarklogicGroup, dynamicGroupCleanupFinalizer)
	if err := oc.Client.Patch(oc.Ctx, oc.MarklogicGroup, patch); err != nil {
		return false, err
	}
	return true, nil
}

func (oc *OperatorContext) ensureDynamicPodFinalizers(pods []corev1.Pod) error {
	for i := range pods {
		pod := pods[i].DeepCopy()
		if pod.DeletionTimestamp != nil || controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) {
			continue
		}
		patch := client.MergeFrom(pod.DeepCopy())
		controllerutil.AddFinalizer(pod, dynamicHostCleanupFinalizer)
		if err := oc.Client.Patch(oc.Ctx, pod, patch); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (oc *OperatorContext) releaseUnexpectedDeletionFinalizers(pods []corev1.Pod, desiredReplicas int32) error {
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp == nil {
			continue
		}
		if int32(podOrdinal(pod.Name)) >= desiredReplicas {
			continue
		}
		if err := oc.releaseDynamicPodFinalizer(pod); err != nil {
			return err
		}
	}
	return nil
}

func (oc *OperatorContext) releaseDynamicPodFinalizer(pod *corev1.Pod) error {
	if pod == nil || !controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) {
		return nil
	}
	mutablePod := pod.DeepCopy()
	patch := client.MergeFrom(mutablePod.DeepCopy())
	controllerutil.RemoveFinalizer(mutablePod, dynamicHostCleanupFinalizer)
	if err := oc.Client.Patch(oc.Ctx, mutablePod, patch); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (oc *OperatorContext) releaseDynamicPodFinalizers(pods []corev1.Pod) error {
	for i := range pods {
		if err := oc.releaseDynamicPodFinalizer(&pods[i]); err != nil {
			return err
		}
	}
	return nil
}

func (oc *OperatorContext) isOwningClusterDeletingOrGone() bool {
	for _, ownerRef := range oc.MarklogicGroup.OwnerReferences {
		if ownerRef.Kind != "MarklogicCluster" {
			continue
		}
		cluster := &marklogicv1.MarklogicCluster{}
		err := oc.Client.Get(oc.Ctx, types.NamespacedName{Name: ownerRef.Name, Namespace: oc.MarklogicGroup.Namespace}, cluster)
		if apierrors.IsNotFound(err) {
			return true
		}
		if err != nil {
			return false
		}
		return cluster.DeletionTimestamp != nil
	}
	return false
}

func (oc *OperatorContext) releaseDynamicFinalizersWithoutBootstrap() result.ReconcileResult {
	pods, err := oc.listDynamicPods()
	if err != nil {
		return result.Error(err)
	}
	if err := oc.releaseDynamicPodFinalizers(pods); err != nil {
		return result.Error(err)
	}
	if err := oc.setDynamicStatus(dynamicPhaseDeleting, dynamicReasonBootstrapNotReady, "bootstrap infrastructure is unavailable during teardown; releasing dynamic finalizers", false, true, true); err != nil {
		return result.Error(err)
	}
	if _, err := oc.removeDynamicGroupFinalizer(); err != nil {
		return result.Error(err)
	}
	return result.Done()
}

func setDynamicHostStatus(hosts []marklogicv1.DynamicHostStatus, podName, hostFQDN, state, message, hostID string, attempts int32) []marklogicv1.DynamicHostStatus {
	for i := range hosts {
		if hosts[i].PodName != podName {
			continue
		}
		hosts[i].Hostname = hostFQDN
		hosts[i].State = state
		hosts[i].Message = message
		hosts[i].HostID = hostID
		hosts[i].Attempts = attempts
		return hosts
	}
	hosts = append(hosts, marklogicv1.DynamicHostStatus{PodName: podName, Hostname: hostFQDN, State: state, Message: message, HostID: hostID, Attempts: attempts})
	return hosts
}

func incrementDynamicHostAttempts(hosts []marklogicv1.DynamicHostStatus, podName string) int32 {
	for i := range hosts {
		if hosts[i].PodName == podName {
			return hosts[i].Attempts
		}
	}
	return 0
}

func hasFailedDynamicHost(hosts []marklogicv1.DynamicHostStatus) bool {
	for _, host := range hosts {
		if host.State == dynamicHostStateFailed {
			return true
		}
	}
	return false
}

func hasPodStartupTimeoutFailure(hosts []marklogicv1.DynamicHostStatus) bool {
	for _, host := range hosts {
		if host.State == dynamicHostStateFailed && strings.Contains(strings.ToLower(host.Message), dynamicPodStartupTimeoutMessage) {
			return true
		}
	}
	return false
}

func markDynamicPodStartupTimeouts(group *marklogicv1.MarklogicGroup, pods []corev1.Pod, hosts []marklogicv1.DynamicHostStatus, now time.Time) []marklogicv1.DynamicHostStatus {
	if group == nil || DynamicPodStartupTimeout <= 0 {
		return hosts
	}

	for _, pod := range pods {
		if pod.DeletionTimestamp != nil || isPodLocallyReady(&pod) || pod.CreationTimestamp.IsZero() {
			continue
		}

		if now.Sub(pod.CreationTimestamp.Time) < DynamicPodStartupTimeout {
			continue
		}

		hostFQDN := dynamicPodFQDN(group, pod.Name)
		hostID := dynamicHostID(hosts, pod.Name)
		message := fmt.Sprintf("%s: %s (%s)", dynamicPodStartupTimeoutMessage, pod.Name, DynamicPodStartupTimeout.String())
		hosts = setDynamicHostStatus(hosts, pod.Name, hostFQDN, dynamicHostStateFailed, message, hostID, incrementDynamicHostAttempts(hosts, pod.Name))
	}

	return hosts
}

func hasRestartRecoverySignals(hosts []marklogicv1.DynamicHostStatus) bool {
	for _, host := range hosts {
		switch host.State {
		case dynamicHostStateRejoinPending, dynamicHostStateRejoining, dynamicHostStateRejoined:
			return true
		case dynamicHostStateFailed:
			if strings.TrimSpace(host.HostID) != "" && strings.Contains(strings.ToLower(host.Message), "restart recovery") {
				return true
			}
		}
	}
	return false
}

func dynamicHostID(hosts []marklogicv1.DynamicHostStatus, podName string) string {
	for _, host := range hosts {
		if host.PodName == podName {
			return host.HostID
		}
	}
	return ""
}

func defaultDynamicPVCRestartCleanup(oc *OperatorContext, pod *corev1.Pod) (bool, error) {
	if oc == nil || pod == nil {
		return false, fmt.Errorf("operator context and pod are required for pvc restart cleanup")
	}
	ordinal := podOrdinal(pod.Name)
	if ordinal < 0 || ordinal == int(^uint(0)>>1) {
		return false, fmt.Errorf("failed to resolve pod ordinal for pvc restart cleanup: %s", pod.Name)
	}

	claimName := fmt.Sprintf("datadir-%s-%d", oc.MarklogicGroup.Spec.Name, ordinal)
	jobName := dynamicPVCRestartCleanupJobName(oc.MarklogicGroup.Spec.Name, pod.Name)
	nsName := types.NamespacedName{Name: jobName, Namespace: pod.Namespace}

	cleanupJob := &batchv1.Job{}
	err := oc.Client.Get(oc.Ctx, nsName, cleanupJob)
	if err == nil {
		if cleanupJob.Status.Succeeded > 0 {
			return true, nil
		}
		if cleanupJob.Status.Failed > 0 {
			return false, fmt.Errorf("pvc restart cleanup job %s failed", jobName)
		}
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}

	backoffLimit := int32(0)
	ttlSeconds := int32(300)
	cleanupCommand := "set -euo pipefail; find /var/opt/MarkLogic -mindepth 1 -maxdepth 1 ! -name Logs -exec rm -rf {} +"
	cleanupJob = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: pod.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":      "marklogic",
				"app.kubernetes.io/instance":  oc.MarklogicGroup.Spec.Name,
				"app.kubernetes.io/component": "dynamic-host",
				"marklogic.progress.com/task": "dynamic-restart-recovery-cleanup",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			TTLSecondsAfterFinished: &ttlSeconds,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app.kubernetes.io/name":      "marklogic",
						"app.kubernetes.io/instance":  oc.MarklogicGroup.Spec.Name,
						"app.kubernetes.io/component": "dynamic-host",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Tolerations:   oc.MarklogicGroup.Spec.Tolerations,
					Containers: []corev1.Container{{
						Name:    "cleanup",
						Image:   oc.MarklogicGroup.Spec.Image,
						Command: []string{"/bin/bash", "-c", cleanupCommand},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "datadir",
							MountPath: "/var/opt/MarkLogic",
						}},
					}},
					Volumes: []corev1.Volume{{
						Name:         "datadir",
						VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}},
					}},
				},
			},
		},
	}

	if err := controllerutil.SetControllerReference(oc.MarklogicGroup, cleanupJob, oc.Scheme); err != nil {
		return false, err
	}
	if err := oc.Client.Create(oc.Ctx, cleanupJob); err != nil && !apierrors.IsAlreadyExists(err) {
		return false, err
	}
	return false, nil
}

func dynamicPVCRestartCleanupJobName(groupName, podName string) string {
	base := fmt.Sprintf("%s-restart-clean-%s", groupName, podName)
	name := strings.ToLower(base)
	name = strings.ReplaceAll(name, ".", "-")
	if len(name) <= 63 {
		return name
	}
	suffix := dynamicPVCRestartCleanupJobSuffix(name, podName)
	prefixLen := 63 - len(suffix)
	if prefixLen <= 0 {
		return name[:63]
	}
	prefix := strings.TrimSuffix(name[:prefixLen], "-")
	if prefix == "" {
		prefix = "cleanup"
		if len(prefix)+len(suffix) > 63 {
			prefix = prefix[:63-len(suffix)]
		}
	}
	return prefix + suffix
}

func dynamicPVCRestartCleanupJobSuffix(name, podName string) string {
	sum := sha256.Sum256([]byte(name))
	hash := fmt.Sprintf("%x", sum[:4])

	ordinal := podOrdinal(podName)
	if ordinal >= 0 && ordinal != int(^uint(0)>>1) {
		return fmt.Sprintf("-%d-%s", ordinal, hash)
	}
	return "-" + hash
}

func countLocalReadyPods(pods []corev1.Pod) int32 {
	count := int32(0)
	for i := range pods {
		if isPodLocallyReady(&pods[i]) {
			count++
		}
	}
	return count
}

func dynamicPodFQDN(group *marklogicv1.MarklogicGroup, podName string) string {
	clusterDomain := strings.TrimSpace(group.Spec.ClusterDomain)
	if clusterDomain == "" {
		clusterDomain = "cluster.local"
	}
	return fmt.Sprintf("%s.%s.%s.svc.%s", podName, group.Spec.Name, group.Namespace, clusterDomain)
}

func hostnameToPodName(hostname string) string {
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		return ""
	}
	if strings.Contains(hostname, ".") {
		parts := strings.SplitN(hostname, ".", 2)
		return parts[0]
	}
	return hostname
}

func findGroupHostForPod(podName, hostFQDN string, members []mlmanage.GroupHost) (mlmanage.GroupHost, bool) {
	for _, member := range members {
		memberName := strings.ToLower(strings.TrimSpace(member.Name))
		if memberName == "" {
			continue
		}
		if memberName == strings.ToLower(hostFQDN) || memberName == strings.ToLower(podName) || strings.HasPrefix(memberName, strings.ToLower(podName)+".") {
			return member, true
		}
	}
	return mlmanage.GroupHost{}, false
}

func isPodLocallyReady(pod *corev1.Pod) bool {
	if pod == nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func isBootstrapHostStatus(hostName, bootstrapHost string) bool {
	hostNormalized := normalizeManagedHostName(hostName)
	bootstrapNormalized := normalizeManagedHostName(bootstrapHost)
	if hostNormalized == "" || bootstrapNormalized == "" {
		return false
	}
	if hostNormalized == bootstrapNormalized {
		return true
	}
	hostShort := hostnameToPodName(hostNormalized)
	bootstrapShort := hostnameToPodName(bootstrapNormalized)
	return hostShort != "" && bootstrapShort != "" && hostShort == bootstrapShort
}

func normalizeManagedHostName(value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	trimmed = strings.TrimPrefix(trimmed, "http://")
	trimmed = strings.TrimPrefix(trimmed, "https://")
	if slashIdx := strings.Index(trimmed, "/"); slashIdx >= 0 {
		trimmed = trimmed[:slashIdx]
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	return strings.TrimSuffix(trimmed, ".")
}

func podOrdinal(name string) int {
	index := strings.LastIndex(name, "-")
	if index == -1 || index == len(name)-1 {
		return int(^uint(0) >> 1)
	}
	ordinal, err := strconv.Atoi(name[index+1:])
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return ordinal
}

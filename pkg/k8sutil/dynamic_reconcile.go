// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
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
	dynamicReasonIdentityHistoryFull = "HostIdentityHistoryFull"
	dynamicReasonRemoveFailed        = "RemoveFailed"
	dynamicReasonPodStartupTimeout   = "PodStartupTimeout"
	dynamicReasonRetryBudgetExceeded = "RetryBudgetExhausted"
	dynamicReasonClusterRestart      = "ClusterRestartDetected"

	dynamicHostStatePending       = "pending"
	dynamicHostStateJoining       = "joining"
	dynamicHostStateJoined        = "joined"
	dynamicHostStateRejoinPending = "rejoin-pending"
	dynamicHostStateRejoining     = "rejoining"
	dynamicHostStateInitUncertain = "init-uncertain"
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

	opts, err := oc.dynamicManagementOptions(adminUser, adminPass)
	if err != nil {
		if clusterOwnerTearingDown {
			return oc.releaseDynamicFinalizersWithoutBootstrap()
		}
		return result.Error(err)
	}
	adminClient := NewDynamicManagementClient(opts)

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
		if isBootstrapHostStatus(host.Name, bootstrapHost) && !host.Online {
			online, probeErr := adminClient.GetHostOnline(oc.Ctx, host.Name)
			if probeErr != nil {
				return result.Error(fmt.Errorf("confirming bootstrap host online: %w", probeErr))
			}
			if !online {
				if oc.shouldSuppressBootstrapHostOfflineDegrade() {
					return result.RequeueSoon(5)
				}
				if err := oc.setDynamicStatus(dynamicPhaseDegraded, dynamicReasonBootstrapNotReady, "bootstrap hosts are not yet online", false, false, false); err != nil {
					return result.Error(err)
				}
				return result.RequeueSoon(5)
			}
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

	// Token issuance and retirement require bootstrap admin credentials on some versions.
	groupClient := NewDynamicManagementClient(opts)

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

	// Check once before adding a marker or releasing one for an unexpected
	// deletion. Steady Pods need no additional API read.
	for i := range pods {
		if pods[i].DeletionTimestamp != nil || !controllerutil.ContainsFinalizer(&pods[i], dynamicHostCleanupFinalizer) {
			if err := oc.verifyDynamicPodSelection(pods); err != nil {
				return result.Error(err)
			}
			break
		}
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
	if step := oc.checkInterruptedPVCCleanup(pods, members, previousHosts, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas); step.Completed() {
		return step
	}
	hostStatuses = pruneRemovedHostStatuses(hostStatuses, pods, members)
	hostStatuses = markDynamicPodStartupTimeouts(oc.MarklogicGroup, pods, hostStatuses, members, time.Now())

	if step, handled := oc.reconcileDynamicDrain(groupClient, clusterName, groupName, desiredReplicas, pods, members, hostStatuses, localReadyReplicas, readyReplicas); handled {
		return step
	}
	// PVC members outlive their Pods by design. Once the higher Pods are
	// gone, retained rows must not preempt joins or rechecks in scope.
	if hasPodsAboveDesiredOrdinal(pods, desiredReplicas) ||
		(!isDynamicPVCBacked(oc.MarklogicGroup) && hasExcessDynamicMembers(members, desiredReplicas)) {
		if err := oc.verifyDynamicPodSelection(pods); err != nil {
			return result.Error(err)
		}
		return oc.reconcileDynamicScaleDown(groupClient, clusterName, groupName, desiredReplicas, false, pods, members, hostStatuses, localReadyReplicas, readyReplicas)
	}

	staleReplacementCandidates := oc.staleEmptyDirReplacementCandidates(pods, members, previousHosts)
	for i, candidate := range staleReplacementCandidates {
		// This observation may have exhausted the history for just this
		// ordinal. Never dispatch its removal, even on the first such pass.
		if host, found := findDynamicHostStatusByPod(hostStatuses, candidate.PodName); found && !identityHistoryFull(host) {
			return oc.reconcileDynamicStaleReplacement(groupClient, clusterName, desiredReplicas, hostStatuses, localReadyReplicas, readyReplicas, staleReplacementCandidates[i:])
		}
	}

	restartRecoveryCandidates := oc.dynamicRestartRecoveryCandidates(pods, members, hostStatuses)
	if len(restartRecoveryCandidates) > 0 {
		return oc.reconcileDynamicRestartRecovery(groupClient, clusterName, groupName, tokenDuration, desiredReplicas, pods, members, hostStatuses, localReadyReplicas, readyReplicas, restartRecoveryCandidates, joinCandidates)
	}

	if len(joinCandidates) == 0 {
		var blocked int32
		var blockedPod string
		for _, host := range hostStatuses {
			// Retained records outside the requested set cannot account
			// for a pending replica's recheck.
			if identityHistoryFull(host) && podOrdinal(host.PodName) < int(desiredReplicas) {
				blocked++
				blockedPod = host.PodName
			}
		}
		if blocked != 0 {
			message := fmt.Sprintf("cannot safely distinguish host IDs for %s. Verify membership before resuming dynamic recovery", blockedPod)
			if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonIdentityHistoryFull, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			// A pending init temporarily suppresses its own join candidate.
			// Its sibling's intervention requirement must not cancel that timer.
			if readyReplicas+blocked < desiredReplicas {
				return result.RequeueSoon(dynamicJoinRequeueSeconds)
			}
			return result.Done()
		}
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

	return oc.reconcileDynamicJoinCandidate(groupClient, clusterName, groupName, tokenDuration, desiredReplicas, pods, hostStatuses, localReadyReplicas, readyReplicas, joinCandidates[0], "")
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

	// Membership can change while ListGroupHosts is in flight. Check
	// before either bulk release or the highest-ordinal cleanup.
	if err := oc.verifyDynamicPodSelection(pods); err != nil {
		return result.Error(err)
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

// A status ID can be an exclusion from a previous Pod. Only an unambiguous
// current group listing can identify the host to remove. The empty result
// means the member is absent, not that a matching row lacked its ID.
func liveDynamicRemovalID(group *marklogicv1.MarklogicGroup, podName string, members []mlmanage.GroupHost) (string, error) {
	member, found, err := verifiedGroupHostForPod(podName, dynamicPodFQDN(group, podName), members)
	if err != nil || !found {
		return "", err
	}
	if !strings.EqualFold(podName, fmt.Sprintf("%s-%d", group.Spec.Name, podOrdinal(podName))) || strings.TrimSpace(member.HostID) == "" {
		return "", fmt.Errorf("cannot verify the current host ID for %s", podName)
	}
	return strings.TrimSpace(member.HostID), nil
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
		if storageRequiresRemove {
			hostID, err := liveDynamicRemovalID(oc.MarklogicGroup, candidate.PodName, members)
			if err != nil {
				if statusErr := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRemoveFailed, err.Error(), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); statusErr != nil {
					return result.Error(statusErr)
				}
				return result.RequeueSoon(dynamicJoinRequeueSeconds)
			}
			if hostID == "" && (pod == nil || (deleting && !controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer))) {
				// During Group deletion the StatefulSet can keep a cleaned Pod
				// alive until the Group finalizer is released. Once the listing
				// confirms absence, move on to the next ordinal.
				continue
			}
			if hostID != "" {
				hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStateRemoving, "removing dynamic host from MarkLogic", hostID, incrementDynamicHostAttempts(hostStatuses, candidate.PodName))
				if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("removing dynamic host %s", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
					return result.Error(err)
				}

				if removeErr := oc.removeDynamicHostWithClusterFallback(groupClient, clusterName, hostID); removeErr != nil {
					if !isNoSuchHostManagementError(removeErr) {
						return oc.handleDynamicRemoveFailure(hostStatuses, candidate.PodName, candidate.Hostname, hostID, desiredReplicas, localReadyReplicas, readyReplicas, removeErr, deleting)
					}
				}
				message := "host removed from MarkLogic"
				if !deleting {
					message += "; waiting for pod deletion"
				}
				hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStateRemoved, message, hostID, 0)
			}

			if pod != nil {
				if err := oc.releaseDynamicPodFinalizer(pod); err != nil {
					if statusErr := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRemoveFailed, fmt.Sprintf("failed to release pod finalizer for %s: %v", candidate.PodName, err), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); statusErr != nil {
						return result.Error(statusErr)
					}
					return result.RequeueSoon(dynamicJoinRequeueSeconds)
				}

				phase := dynamicPhaseReconciling
				message := fmt.Sprintf("waiting for pod %s deletion after cleanup", candidate.PodName)
				if deleting {
					phase = dynamicPhaseDeleting
					message = fmt.Sprintf("rechecking group membership after cleanup of %s", candidate.PodName)
				}
				if err := oc.setDynamicStatusDetailed(phase, "", message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
					return result.Error(err)
				}
				return result.RequeueSoon(dynamicJoinRequeueSeconds)
			}

			if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("cleanup complete for host %s", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}

		if pod == nil {
			// A retained higher ordinal has no Pod finalizer to release.
			continue
		}
		hostID := candidate.HostID
		if member, found := findGroupHostForPod(candidate.PodName, candidate.Hostname, members); hostID == "" && found {
			hostID = member.HostID
		}
		hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStateRetained, "retaining host membership for pvc-backed scale-down", hostID, 0)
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

	return result.Continue()
}

func (oc *OperatorContext) reconcileDynamicStaleReplacement(groupClient mlmanage.Client, clusterName string, desiredReplicas int32, hostStatuses []marklogicv1.DynamicHostStatus, localReadyReplicas, readyReplicas int32, staleCandidates []marklogicv1.DynamicHostStatus) result.ReconcileResult {
	candidate := staleCandidates[0]
	if candidate.RemovalAttempts >= dynamicRemoveRetryBudget {
		return oc.reportStaleRemovalFailure(candidate, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas, fmt.Errorf("host %s is still listed after %d removal attempts", candidate.HostID, candidate.RemovalAttempts))
	}
	candidate.RemovalAttempts++
	hostStatuses = setDynamicHostStatus(hostStatuses, candidate.PodName, candidate.Hostname, dynamicHostStateRemoving, "removing stale host membership before rejoin", candidate.HostID, candidate.Attempts)
	for i := range hostStatuses {
		if hostStatuses[i].PodName == candidate.PodName {
			hostStatuses[i].RemovalAttempts = candidate.RemovalAttempts
		}
	}
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("removing stale dynamic host entry for %s", candidate.PodName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}

	if removeErr := oc.removeDynamicHostWithClusterFallback(groupClient, clusterName, candidate.HostID); removeErr != nil && !isNoSuchHostManagementError(removeErr) {
		return oc.reportStaleRemovalFailure(candidate, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas, removeErr)
	}

	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

func (oc *OperatorContext) reportStaleRemovalFailure(candidate marklogicv1.DynamicHostStatus, hosts []marklogicv1.DynamicHostStatus, desired, localReady, ready int32, removeErr error) result.ReconcileResult {
	state, phase, reason := dynamicHostStateRemoving, dynamicPhaseDegraded, dynamicReasonRemoveFailed
	message := fmt.Sprintf("removing stale membership for %s: %v", candidate.PodName, removeErr)
	if candidate.RemovalAttempts >= dynamicRemoveRetryBudget {
		state, reason = dynamicHostStateFailed, dynamicReasonRetryBudgetExceeded
		message = fmt.Sprintf("retry budget exhausted while %s", message)
	} else if !isTransientManagementError(removeErr) || isPermanentAuthError(removeErr) {
		state, phase = dynamicHostStateFailed, dynamicPhaseFailed
	}
	hosts = setDynamicHostStatus(hosts, candidate.PodName, candidate.Hostname, state, message, candidate.HostID, candidate.Attempts)
	if err := oc.setDynamicStatusDetailed(phase, reason, message, true, true, true, desired, localReady, ready, hosts); err != nil {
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
		if pod.DeletionTimestamp != nil || !isPodLocallyReady(&pod) {
			continue
		}
		fqdn := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
		previousStatus, hasPrevious := statusByPod[pod.Name]
		member, memberFound := findGroupHostForPod(pod.Name, fqdn, members)
		if !hasPrevious || !memberFound || strings.TrimSpace(member.HostID) == "" || !isStaleEmptyDirMember(pod, previousStatus, member) {
			continue
		}
		recordedRemoval := isRecordedStaleRemoval(previousStatus, member)
		if previousStatus.State == dynamicHostStateFailed && recordedRemoval {
			continue
		}
		candidate := marklogicv1.DynamicHostStatus{PodName: pod.Name, Hostname: fqdn, HostID: member.HostID, Attempts: previousStatus.Attempts}
		if recordedRemoval {
			candidate.RemovalAttempts = previousStatus.RemovalAttempts
		}
		candidates = append(candidates, candidate)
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

// dynamicUnknownMemberOwner marks a member known to belong to an earlier pod instance whose UID was
// never recorded. It never equals a real pod UID, so the member keeps being treated as stale until
// it is removed and the replacement joins.
const dynamicUnknownMemberOwner = "unknown-previous-instance"

// A replacement can claim a future join before init, but cannot acquire the
// old pod's HostID. Keep that distinction if the post-init status write fails.
const (
	// Once a stale member is removed, its ID is exclusion evidence only.
	// The replacement still needs its first join, not restart recovery.
	dynamicHostStateReplacementPending   = "replacement-pending"
	dynamicHostStateRejoiningReplacement = "rejoining-replacement"
	dynamicUnconfirmedReplacement        = "unconfirmed-replacement"
)

func unconfirmedReplacement(host marklogicv1.DynamicHostStatus) bool {
	return host.State == dynamicHostStateRejoiningReplacement || host.MemberPodUID == dynamicUnconfirmedReplacement
}

// A same-name observation without an ID cannot distinguish a replacement
// from the old host. It also cannot authorize a removal (see
// staleEmptyDirReplacementCandidates).
func couldBePreviousMember(previous marklogicv1.DynamicHostStatus, member mlmanage.GroupHost) bool {
	id := strings.TrimSpace(member.HostID)
	return id == "" || id == strings.TrimSpace(previous.HostID)
}

// A 1.3.x record can identify an earlier instance through startup or
// recovery failures, even without hostId. Retain this evidence for detecting
// replacements. Startup exemptions separately require a confirmed member.
func hasDynamicInstanceHistory(host marklogicv1.DynamicHostStatus) bool {
	return host.PodUID != "" || host.MemberPodUID != "" || !host.LastUpdated.IsZero() || host.HostID != "" || host.PendingInit != nil || host.IdentityHistory != nil
}

// Preserve additional identities only during an unresolved handover. HostID
// remains the current membership or removal target. A retry must never evict
// an older exclusion to make a new one fit.
const (
	maxAdditionalHostIDs = 16
	// Bound the raw supplemental ID and UID data to 4 KiB per unresolved
	// ordinal. Refuse oversized values instead of truncating identities.
	maxDynamicIdentityBytes = 128
)

func identityHistoryFull(host marklogicv1.DynamicHostStatus) bool {
	return host.IdentityHistory != nil && host.IdentityHistory.Exhausted
}

func markDynamicHistoryFailure(host *marklogicv1.DynamicHostStatus) {
	host.State = dynamicHostStateFailed
	host.Message = "host identity history exhausted. Verify membership before recovery"
}

func rememberDynamicHostID(host *marklogicv1.DynamicHostStatus, id, possibleUID string) {
	id = strings.TrimSpace(id)
	if id == "" || identityHistoryFull(*host) {
		return
	}
	if host.IdentityHistory == nil {
		host.IdentityHistory = &marklogicv1.DynamicHostIdentityHistory{}
	}
	history := host.IdentityHistory
	if _, seen := history.Observed[id]; seen {
		return
	}
	if len(history.Observed) >= maxAdditionalHostIDs || len(id) > maxDynamicIdentityBytes || len(possibleUID) > maxDynamicIdentityBytes {
		history.Exhausted = true
		return
	}
	if history.Observed == nil {
		history.Observed = make(map[string]string)
	}
	history.Observed[id] = possibleUID
}

// A token lookup failure does not associate a visible Pod with a subsequent
// membership observation. Only a prior membership or dispatch can do so.
func possibleDynamicMemberUID(host marklogicv1.DynamicHostStatus) string {
	if host.MemberPodUID == host.PodUID || unconfirmedReplacement(host) ||
		(host.PendingInit != nil && host.PendingInit.PodUID == host.PodUID) {
		return host.PodUID
	}
	return ""
}

// The active ID has its own slot. Move the displaced ID into the exclusion
// set and avoid counting a returning ID twice against the bound.
func replaceUnresolvedHostID(host *marklogicv1.DynamicHostStatus, previous marklogicv1.DynamicHostStatus, id string) {
	if history := host.IdentityHistory; history != nil {
		delete(history.Observed, strings.TrimSpace(id))
	}
	owner := ""
	if !unconfirmedReplacement(previous) && previous.RemovalAttempts == 0 && previous.MemberPodUID == previous.PodUID {
		owner = previous.PodUID
	}
	rememberDynamicHostID(host, previous.HostID, owner)
	if identityHistoryFull(*host) {
		// Rotation is all-or-nothing. In particular, retain the primary
		// ID and its owner when the displaced identity would not fit.
		host.HostID, host.MemberPodUID = previous.HostID, previous.MemberPodUID
		if previous.IdentityHistory != nil {
			host.IdentityHistory = previous.IdentityHistory.DeepCopy()
			host.IdentityHistory.Exhausted = true
		}
		return
	}
	host.HostID = id
}

// Seeing an ID while the Pod is absent cannot authorize a join. Even if
// the last attempted init took effect, no later UID can own that ID.
func excludedDynamicHostID(host marklogicv1.DynamicHostStatus, pod corev1.Pod, member mlmanage.GroupHost) bool {
	if host.IdentityHistory == nil {
		return false
	}
	owner, known := host.IdentityHistory.Observed[strings.TrimSpace(member.HostID)]
	return known && (owner == "" || owner != string(pod.UID)) && !dynamicPodPredatesLegacyRecord(pod, host)
}

// Membership ownership does not change with local readiness or removal retry state.
func isStaleEmptyDirMember(pod corev1.Pod, previous marklogicv1.DynamicHostStatus, member mlmanage.GroupHost) bool {
	if excludedDynamicHostID(previous, pod, member) || isRecordedStaleRemoval(previous, member) {
		return true
	}
	if unconfirmedReplacement(previous) {
		return previous.PodUID != string(pod.UID) || couldBePreviousMember(previous, member)
	}
	if previous.MemberPodUID != "" && pod.UID != "" {
		if previous.MemberPodUID == string(pod.UID) {
			return false
		}
		return previous.PendingInit == nil || previous.PendingInit.PodUID != string(pod.UID) || couldBePreviousMember(previous, member)
	}
	return dynamicPodReplaced(pod, previous) &&
		(strings.TrimSpace(previous.HostID) == "" || couldBePreviousMember(previous, member))
}

func isRecordedStaleRemoval(previous marklogicv1.DynamicHostStatus, member mlmanage.GroupHost) bool {
	return previous.RemovalAttempts > 0 && previous.HostID != "" && couldBePreviousMember(previous, member)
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
		if _, found, err := verifiedGroupHostForPod(pod.Name, hostFQDN, members); found || err != nil {
			continue
		}
		hostStatus, hasStatus := hostStatusByPod[pod.Name]
		if !hasStatus || identityHistoryFull(hostStatus) || !isDynamicRestartRecoveryExpectedHost(hostStatus) {
			continue
		}
		if pending := hostStatus.PendingInit; pending != nil && pending.PodUID == string(pod.UID) && time.Now().Before(pending.RecheckAfter.Time) {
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
	if host.State == dynamicHostStateReplacementPending {
		return false
	}
	if strings.TrimSpace(host.HostID) != "" {
		return true
	}
	switch host.State {
	case dynamicHostStateJoined, dynamicHostStateRetained, dynamicHostStateRejoinPending, dynamicHostStateRejoining, dynamicHostStateRejoiningReplacement, dynamicHostStateInitUncertain, dynamicHostStateRejoined:
		return true
	default:
		return false
	}
}

func (oc *OperatorContext) reconcileDynamicRestartRecovery(groupClient mlmanage.Client, clusterName, groupName, tokenDuration string, desiredReplicas int32, pods []corev1.Pod, members []mlmanage.GroupHost, hostStatuses []marklogicv1.DynamicHostStatus, localReadyReplicas, readyReplicas int32, restartCandidates, joinCandidates []corev1.Pod) result.ReconcileResult {
	for _, candidate := range restartCandidates {
		if dynamicHostPendingInit(hostStatuses, candidate) != nil {
			continue
		}
		hostFQDN := dynamicPodFQDN(oc.MarklogicGroup, candidate.Name)
		hostID := dynamicHostID(hostStatuses, candidate.Name)
		attempts := incrementDynamicHostAttempts(hostStatuses, candidate.Name)
		hostStatuses = setDynamicHostStatus(hostStatuses, candidate.Name, hostFQDN, dynamicHostStateRejoinPending, "membership lost; restart recovery rejoin pending", hostID, attempts)
	}

	pod := restartCandidates[0]
	hostFQDN := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
	hostID := dynamicHostID(hostStatuses, pod.Name)

	// The pre-dispatch checkpoint suppresses retries, including after a
	// leader change. Only a recorded transport failure after possible
	// dispatch may trigger recreation on a later, still-empty read.
	if pending := dynamicHostPendingInit(hostStatuses, pod); pending != nil && !isDynamicPVCBacked(oc.MarklogicGroup) {
		if wait := time.Until(pending.RecheckAfter.Time); wait > 0 {
			return result.RequeueSoon(int(math.Ceil(wait.Seconds())))
		}
		if host, _ := findDynamicHostStatusByPod(hostStatuses, pod.Name); host.State == dynamicHostStateInitUncertain {
			return oc.recreateStaleEmptyDirPod(&pod, hostStatuses, hostFQDN, hostID, host.Attempts, desiredReplicas, localReadyReplicas, readyReplicas, fmt.Errorf("host still absent after an init whose outcome was unknown"))
		}
	}

	if isDynamicPVCBacked(oc.MarklogicGroup) {
		waiting := func() error {
			return oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, fmt.Sprintf("waiting for retained pvc cleanup for %s", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses)
		}
		// Withdraw the previous membership even if an older CRD rejects
		// the subsequent cleanup checkpoint.
		status := oc.MarklogicGroup.Status.Dynamic
		if status != nil {
			if previous, ok := findDynamicHostStatusByPod(status.Hosts, pod.Name); ok &&
				(isDynamicHostMembershipState(previous.State) || previous.State == dynamicHostStateFailed) {
				if err := waiting(); err != nil {
					return result.Error(err)
				}
			}
		}
		cleaned, cleanupErr := oc.reconcilePVCCleanup(groupClient, groupName, &pod, hostStatuses, waiting)
		var preparation *dynamicInitPreparationError
		if errors.As(cleanupErr, &preparation) {
			return result.Error(oc.preservePVCCleanupRevocations(oc.MarklogicGroup, hostStatuses, preparation))
		}
		if errors.Is(cleanupErr, errPVCCleanupMemberReturned) {
			return oc.discardPVCCleanup(pod.Name, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas, cleanupErr)
		}
		if cleanupErr != nil {
			if errors.Is(cleanupErr, errPVCCleanupUnknownHost) || errors.Is(cleanupErr, errPVCCleanupReadDenied) {
				fresh, err := oc.independentPVCJoin(pods, restartCandidates, status, hostStatuses, joinCandidates, members)
				if err != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("cannot verify another PVC join: %w", err))
				} else if fresh != nil {
					// Preserve the old host's diagnostic and budget even while
					// a completely independent Pod makes progress.
					blocked := oc.handleDynamicRestartCleanupFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, cleanupErr)
					if _, err := blocked.Output(); err != nil {
						return blocked
					}
					return oc.reconcileDynamicJoinCandidate(groupClient, clusterName, groupName, tokenDuration, desiredReplicas, pods, hostStatuses, localReadyReplicas, readyReplicas, *fresh, pod.Name)
				}
			}
			return oc.handleDynamicRestartCleanupFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, cleanupErr)
		}
		if !cleaned {
			if err := waiting(); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}
	}

	currentAttempts := incrementDynamicHostAttempts(hostStatuses, pod.Name) + 1
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateRejoining, "rejoining host after restart membership loss", hostID, currentAttempts)
	joinedHost, err := oc.joinDynamicPod(groupClient, clusterName, groupName, hostFQDN, tokenDuration, hostStatuses, oc.dynamicInitDispatch(groupClient, pod, hostFQDN, hostStatuses, func() error {
		return oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, fmt.Sprintf("rejoining %s after restart membership loss", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses)
	}))
	if errors.Is(err, errPVCCleanupMemberReturned) {
		return oc.discardPVCCleanup(pod.Name, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}
	var preparationErr *dynamicInitPreparationError
	if errors.As(err, &preparationErr) {
		return result.Error(oc.preservePVCCleanupRevocations(oc.MarklogicGroup, hostStatuses, preparationErr))
	}
	if err != nil && !isDynamicPVCBacked(oc.MarklogicGroup) && isDynamicHostInitError(err) && !isPermanentAuthError(err) {
		// A failed init may still have taken effect, so membership decides what happens next.
		observed, listErr := groupClient.ListGroupHosts(oc.Ctx, groupName)
		member, joined, verifyErr := verifiedGroupHostForPod(pod.Name, hostFQDN, observed)
		if listErr == nil {
			listErr = verifyErr
		}
		switch {
		case listErr != nil && !isDynamicHostInitRejection(err) && currentAttempts < dynamicJoinRetryBudget:
			// Membership is unknown too; re-read it later instead of sending init again.
			return oc.recheckDynamicInitOutcome(hostStatuses, &pod, hostFQDN, hostID, currentAttempts, desiredReplicas, localReadyReplicas, readyReplicas, err)
		case listErr != nil:
		case joined:
			if recorded, _ := findDynamicHostStatusByPod(hostStatuses, pod.Name); isStaleEmptyDirMember(pod, recorded, member) {
				hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateRejoinPending, "a stale member is still present after rejected init", hostID, currentAttempts)
				if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, "waiting to remove stale membership before rejoin", true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
					return result.Error(err)
				}
				return result.RequeueSoon(dynamicJoinRequeueSeconds)
			}
			joinedHost, err = member, nil
		case currentAttempts >= dynamicJoinRetryBudget:
		case isDynamicHostInitRejection(err):
			return oc.recreateStaleEmptyDirPod(&pod, hostStatuses, hostFQDN, hostID, currentAttempts, desiredReplicas, localReadyReplicas, readyReplicas, err)
		default:
			return oc.recheckDynamicInitOutcome(hostStatuses, &pod, hostFQDN, hostID, currentAttempts, desiredReplicas, localReadyReplicas, readyReplicas, err)
		}
	}
	if err != nil {
		return oc.handleDynamicRestartJoinFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}
	members, member, err := oc.refreshDynamicJoin(groupClient, groupName, hostFQDN, joinedHost, hostStatuses)
	if err != nil {
		if isDynamicPVCBacked(oc.MarklogicGroup) {
			return oc.discardPVCCleanup(pod.Name, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas, err)
		}
		return oc.handleDynamicRestartJoinFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}

	if err := recordDynamicMemberOwner(hostStatuses, pod, member); err != nil {
		return oc.handleDynamicRestartJoinFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}
	previous := hostStatuses
	hostStatuses, localReadyReplicas, readyReplicas, _ = oc.buildDynamicHostStatuses(pods, members, previous)
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateRejoined, "", member.HostID, 0)
	if step := oc.checkInterruptedPVCCleanup(pods, members, previous, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas); step.Completed() {
		return step
	}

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

// isDynamicHostInitError reports a failure of the init call on the dynamic pod itself, as opposed to
// token or membership calls against the bootstrap cluster. After a cluster restart drops an EmptyDir
// host, its MarkLogic still holds the dropped host identity (the data directory survives container
// restarts), and re-initializing it was observed to fail with XDMP-NOHOST or to hang.
func isDynamicHostInitError(err error) bool {
	return err != nil && !mlmanage.IsDynamicInitNotSent(err) && strings.Contains(err.Error(), "/admin/v1/init")
}

// isDynamicHostInitRejection reports that MarkLogic answered the init call with an error status, as
// opposed to a timeout or transport failure where the outcome is unknown.
func isDynamicHostInitRejection(err error) bool {
	return err != nil && !mlmanage.IsDynamicInitRequestError(err) && strings.Contains(err.Error(), "/admin/v1/init returned status")
}

const dynamicInitOutcomeUnknownMessage = "init outcome unknown; rechecking membership"

// dynamicInitRecheckDelay is the minimum time between an init with unknown outcome and treating a
// still-absent host as not joined.
var dynamicInitRecheckDelay = 10 * time.Second

// Bound the entire dispatch, including the status write. Even if the
// post-init patch fails, the saved fence extends beyond the last possible
// client-side request completion by the full membership recheck interval.
const dynamicInitDispatchTimeout = 30 * time.Second

func dynamicInitCheckpoint(pod corev1.Pod, completion time.Time) *marklogicv1.DynamicHostPendingInit {
	// metav1.Time is persisted with one-second precision. Round up so
	// serialization never shortens the recheck window.
	after := completion.Add(dynamicInitRecheckDelay)
	if dynamicInitRecheckDelay > 0 {
		after = after.Add(time.Second - time.Nanosecond).Truncate(time.Second)
	}
	return &marklogicv1.DynamicHostPendingInit{PodUID: string(pod.UID), RecheckAfter: metav1.NewTime(after)}
}

// recheckDynamicInitOutcome records an init whose outcome is unknown for this pod instance and
// re-reads membership on a later pass instead of acting on the uncertain failure.
func (oc *OperatorContext) recheckDynamicInitOutcome(hostStatuses []marklogicv1.DynamicHostStatus, pod *corev1.Pod, hostFQDN, hostID string, attempts, desiredReplicas, localReadyReplicas, readyReplicas int32, initErr error) result.ReconcileResult {
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateInitUncertain, fmt.Sprintf("%s: %v", dynamicInitOutcomeUnknownMessage, initErr), hostID, attempts)
	for i := range hostStatuses {
		if hostStatuses[i].PodName == pod.Name {
			hostStatuses[i].PodUID = string(pod.UID)
			hostStatuses[i].PendingInit = dynamicInitCheckpoint(*pod, time.Now())
		}
	}
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, fmt.Sprintf("restart recovery init for %s did not complete; rechecking membership", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(int(math.Ceil(dynamicInitRecheckDelay.Seconds())))
}

// dynamicHostPendingInit returns the retry deadline for this exact pod instance.
func dynamicHostPendingInit(hosts []marklogicv1.DynamicHostStatus, pod corev1.Pod) *marklogicv1.DynamicHostPendingInit {
	for _, host := range hosts {
		if host.PodName == pod.Name && host.PendingInit != nil && pod.UID != "" && host.PendingInit.PodUID == string(pod.UID) {
			return host.PendingInit
		}
	}
	return nil
}

// recordedDynamicHostForPod returns the persisted status entry recorded for this exact pod instance.
func recordedDynamicHostForPod(group *marklogicv1.MarklogicGroup, pod corev1.Pod) (marklogicv1.DynamicHostStatus, bool) {
	if group == nil || group.Status.Dynamic == nil || pod.UID == "" {
		return marklogicv1.DynamicHostStatus{}, false
	}
	for _, host := range group.Status.Dynamic.Hosts {
		if host.PodName == pod.Name && host.PodUID == string(pod.UID) {
			return host, true
		}
	}
	return marklogicv1.DynamicHostStatus{}, false
}

// 1.3.x recorded neither UID. Equal timestamps do not establish which
// instance was present when the status was written.
func dynamicPodPredatesLegacyRecord(pod corev1.Pod, host marklogicv1.DynamicHostStatus) bool {
	return pod.UID != "" && host.PodUID == "" && host.MemberPodUID == "" &&
		!pod.CreationTimestamp.IsZero() && !host.LastUpdated.IsZero() && pod.CreationTimestamp.Time.Before(host.LastUpdated.Time)
}

// dynamicPodPassedStartup reports whether this pod instance already got past startup: it joined (the
// member owner is recorded for it and survives the host later dropping out of membership), was being
// rejoined (which requires readiness), or was sent an init. Losing readiness later is then
// not a startup timeout. rejoin-pending alone does not count, because it carries over to replacement
// pods that have not started yet.
func dynamicPodPassedStartup(group *marklogicv1.MarklogicGroup, pod corev1.Pod, members []mlmanage.GroupHost) bool {
	host, found := recordedDynamicHostForPod(group, pod)
	if !found {
		// A 1.3.x record has no UID. Require a Pod that predates a
		// confirmed join and the same ID in the live membership response.
		// The rebuilt status alone may have inherited a missing ID.
		if group == nil || group.Status.Dynamic == nil {
			return false
		}
		previous, ok := findDynamicHostStatusByPod(group.Status.Dynamic.Hosts, pod.Name)
		if !ok || !dynamicPodPredatesLegacyRecord(pod, previous) || !isDynamicHostMembershipState(previous.State) {
			return false
		}
		member, listed := findGroupHostForPod(pod.Name, dynamicPodFQDN(group, pod.Name), members)
		return listed && strings.TrimSpace(previous.HostID) != "" && previous.HostID == member.HostID
	}
	if host.MemberPodUID == string(pod.UID) || (host.PendingInit != nil && host.PendingInit.PodUID == string(pod.UID)) {
		return true
	}
	switch host.State {
	case dynamicHostStateJoined, dynamicHostStateRejoined, dynamicHostStateRetained, dynamicHostStateRejoining, dynamicHostStateRejoiningReplacement:
		return true
	}
	return false
}

// recreateStaleEmptyDirPod deletes an EmptyDir dynamic pod that is confirmed absent from membership
// after its restart recovery init failed.
// The StatefulSet recreates it with an empty data directory, and restart recovery then joins the new
// pod. Each recreation counts as an attempt, so the retry budget still bounds the cycle.
func (oc *OperatorContext) recreateStaleEmptyDirPod(pod *corev1.Pod, hostStatuses []marklogicv1.DynamicHostStatus, hostFQDN, hostID string, attempts, desiredReplicas, localReadyReplicas, readyReplicas int32, joinErr error) result.ReconcileResult {
	message := fmt.Sprintf("recreating %s with fresh local state after restart recovery init failed: %v", pod.Name, joinErr)
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateRejoinPending, message, hostID, attempts)
	for i := range hostStatuses {
		if hostStatuses[i].PodName == pod.Name {
			hostStatuses[i].PendingInit = nil
		}
	}
	if err := oc.setDynamicStatusDetailed(dynamicPhaseReconciling, dynamicReasonClusterRestart, fmt.Sprintf("recreating %s with fresh local state before restart recovery rejoin", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
		return result.Error(err)
	}
	uid := pod.UID
	if err := oc.Client.Delete(oc.Ctx, pod, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return oc.handleDynamicRestartJoinFailure(hostStatuses, pod.Name, hostFQDN, hostID, desiredReplicas, localReadyReplicas, readyReplicas, fmt.Errorf("failed to recreate pod with stale host identity: %w", err))
	}
	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

func (oc *OperatorContext) handleDynamicRestartCleanupFailure(hostStatuses []marklogicv1.DynamicHostStatus, podName, hostFQDN, hostID string, desiredReplicas, localReadyReplicas, readyReplicas int32, cleanupErr error) result.ReconcileResult {
	attempts := incrementDynamicHostAttempts(hostStatuses, podName) + 1
	message := fmt.Sprintf("restart recovery pvc cleanup failed for %s: %v", podName, cleanupErr)
	if apierrors.IsForbidden(cleanupErr) || errors.Is(cleanupErr, errPVCCleanupUnknownHost) {
		// Access or membership may recover without a Kubernetes event.
		// Do not turn an unknown former member into a first join by
		// exhausting the retry budget and then replacing its Pod.
		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateRejoinPending, message, hostID, attempts-1)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonClusterRestart, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(pvcRecoveryRecheckSeconds)
	}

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

	host, _ := findDynamicHostStatusByPod(hostStatuses, podName)
	if host.PVCCleanup != nil && host.State == dynamicHostStateInitUncertain {
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonClusterRestart, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	if isPermanentAuthError(joinErr) {
		hostStatuses = setDynamicHostStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, hostID, attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseFailed, dynamicReasonJoinFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if host.PendingInit != nil || isTransientManagementError(joinErr) || isTokenExpiredError(joinErr) {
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
		drain = current.Drain
	}
	return oc.writeDynamicStatus(phase, reason, message, bootstrapReady, configured, dynamicHostsEnabled, desiredReplicas, localReadyReplicas, readyReplicas, hosts, drain)
}

func dynamicCheckpointError(err error) error {
	if apierrors.IsBadRequest(err) || apierrors.IsInvalid(err) {
		// A strict PATCH error may contain the entire resource.
		return fmt.Errorf("Kubernetes rejected the dynamic host identity checkpoint (%s). Verify the installed MarklogicGroup CRD matches the operator", apierrors.ReasonForError(err))
	}
	return err
}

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
	// An older CRD silently prunes unknown status fields. Include even an
	// empty history in an EmptyDir dispatch checkpoint so that strict API
	// validation rejects the write before init can reach the Pod.
	var statusOptions []client.SubResourcePatchOption
	for i := range hosts {
		if hosts[i].PendingInit != nil && hosts[i].IdentityHistory == nil {
			hosts[i].IdentityHistory = &marklogicv1.DynamicHostIdentityHistory{}
		}
		if (hosts[i].IdentityHistory != nil || hosts[i].PVCCleanup != nil) && len(statusOptions) == 0 {
			statusOptions = append(statusOptions, client.FieldValidation(metav1.FieldValidationStrict))
		}
	}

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

	// Even an empty membership write must match our observation. Its
	// response supplies the Group version used to release the finalizer.
	observed := oc.MarklogicGroup.DeepCopy()
	patch := client.MergeFromWithOptions(observed, client.MergeFromWithOptimisticLock{})
	conditionChanged := oc.upsertDynamicHostsReadyCondition(next, now)
	if oc.upsertDynamicDrainConditions(drain, now) {
		conditionChanged = true
	}
	if dynamicUnchanged && !conditionChanged {
		return nil
	}

	oc.MarklogicGroup.Status.Dynamic = next
	expectedDrain := drain.DeepCopy()
	if err := oc.Client.Status().Patch(oc.Ctx, oc.MarklogicGroup, patch, statusOptions...); err != nil {
		if len(statusOptions) != 0 {
			err = dynamicCheckpointError(err)
		}
		return oc.preservePVCCleanupRevocations(observed, next.Hosts, err)
	}
	if oc.MarklogicGroup.UID != observed.UID {
		*oc.MarklogicGroup = *observed
		return fmt.Errorf("MarklogicGroup identity changed during dynamic status update")
	}
	if drainChanged {
		currentGroup := &marklogicv1.MarklogicGroup{}
		if err := oc.drainReader().Get(oc.Ctx, client.ObjectKeyFromObject(oc.MarklogicGroup), currentGroup); err != nil {
			return err
		}
		if err := validateDrainRecord(expectedDrain, dynamicDrainRecord(currentGroup)); err != nil {
			return err
		}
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
		previous, found := previousByKey[key]
		// A membership read without a Pod can fill in a missing legacy
		// ID. Keep the time of the last Pod observation if that is the
		// only change: it may predate a replacement already in flight.
		if found && previous.PodUID == "" && previous.MemberPodUID == "" && previous.LastUpdated != nil && previous.LastUpdated.Equal(host.LastUpdated) {
			if strings.TrimSpace(previous.HostID) == "" && strings.TrimSpace(host.HostID) != "" {
				previous.HostID = host.HostID
			}
			previous.IdentityHistory = host.IdentityHistory
		}
		if found && dynamicHostEquivalentWithoutTimestamp(previous, host) && previous.LastUpdated != nil {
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
		left.PodUID == right.PodUID &&
		left.MemberPodUID == right.MemberPodUID &&
		left.RemovalAttempts == right.RemovalAttempts &&
		reflect.DeepEqual(left.PendingInit, right.PendingInit) &&
		reflect.DeepEqual(left.IdentityHistory, right.IdentityHistory) &&
		reflect.DeepEqual(left.PVCCleanup, right.PVCCleanup) &&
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
	// Kubernetes credentials and malformed HTTP responses can also
	// mention expired tokens. Neither authorizes another init attempt.
	var preparationErr *dynamicInitPreparationError
	if err == nil || errors.As(err, &preparationErr) || mlmanage.IsDynamicInitRequestError(err) || mlmanage.IsCertificateVerificationError(err) {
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
	if err == nil || mlmanage.IsDynamicInitRequestError(err) {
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
	if step := oc.checkInterruptedPVCCleanup(pods, members, previousHosts, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas); step.Completed() {
		return step
	}
	hostStatuses = markDynamicPodStartupTimeouts(oc.MarklogicGroup, pods, hostStatuses, members, time.Now())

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

	return oc.reconcileDynamicJoinCandidate(groupClient, clusterName, groupName, tokenDuration, desiredReplicas, pods, hostStatuses, localReadyReplicas, readyReplicas, joinCandidates[0], "")
}

func (oc *OperatorContext) reconcileDynamicJoinCandidate(groupClient mlmanage.Client, clusterName, groupName, tokenDuration string, desiredReplicas int32, pods []corev1.Pod, hostStatuses []marklogicv1.DynamicHostStatus, localReadyReplicas, readyReplicas int32, pod corev1.Pod, blockedPVC string) result.ReconcileResult {
	hostFQDN := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
	currentAttempts := incrementDynamicHostAttempts(hostStatuses, pod.Name)
	hostStatuses = setPendingJoinStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateJoining, "joining host with dynamic token", currentAttempts)
	joinedHost, err := oc.joinDynamicPod(groupClient, clusterName, groupName, hostFQDN, tokenDuration, hostStatuses, oc.dynamicInitDispatch(groupClient, pod, hostFQDN, hostStatuses, func() error {
		return oc.setDynamicStatusDetailed(dynamicPhaseReconciling, "", fmt.Sprintf("joining %s into dynamic group", pod.Name), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses)
	}))
	var preparationErr *dynamicInitPreparationError
	if errors.As(err, &preparationErr) {
		return result.Error(oc.preservePVCCleanupRevocations(oc.MarklogicGroup, hostStatuses, preparationErr))
	}
	if err != nil {
		step := oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, err)
		if blockedPVC != "" && step.Completed() {
			if out, err := step.Output(); err == nil && out.RequeueAfter == 0 {
				return result.RequeueSoon(pvcRecoveryRecheckSeconds)
			}
		}
		return step
	}
	members, member, err := oc.refreshDynamicJoin(groupClient, groupName, hostFQDN, joinedHost, hostStatuses)
	if err != nil {
		if isDynamicPVCBacked(oc.MarklogicGroup) {
			return oc.discardPVCCleanup(pod.Name, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas, err)
		}
		return oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}

	if err := recordDynamicMemberOwner(hostStatuses, pod, member); err != nil {
		return oc.handleDynamicJoinFailure(hostStatuses, pod.Name, hostFQDN, desiredReplicas, localReadyReplicas, readyReplicas, err)
	}
	previous := hostStatuses
	hostStatuses, localReadyReplicas, readyReplicas, _ = oc.buildDynamicHostStatuses(pods, members, previous)
	hostStatuses = setDynamicHostStatus(hostStatuses, pod.Name, hostFQDN, dynamicHostStateJoined, "", member.HostID, 0)
	if step := oc.checkInterruptedPVCCleanup(pods, members, previous, hostStatuses, desiredReplicas, localReadyReplicas, readyReplicas); step.Completed() {
		return step
	}
	if blockedPVC != "" {
		if h, ok := findDynamicHostStatusByPod(hostStatuses, blockedPVC); ok && h.State == dynamicHostStateRejoinPending {
			if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonClusterRestart, h.Message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(pvcRecoveryRecheckSeconds)
		}
	}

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

// An ordinary join after a stale removal must retain the excluded host ID
// through token failures, retries and uncertain init outcomes.
func setPendingJoinStatus(hosts []marklogicv1.DynamicHostStatus, name, fqdn, state, message string, attempts int32) []marklogicv1.DynamicHostStatus {
	id := ""
	if host, _ := findDynamicHostStatusByPod(hosts, name); host.State == dynamicHostStateReplacementPending {
		id = host.HostID
		if state != dynamicHostStateFailed {
			state = dynamicHostStateReplacementPending
		}
	}
	return setDynamicHostStatus(hosts, name, fqdn, state, message, id, attempts)
}

func (oc *OperatorContext) handleDynamicJoinFailure(hostStatuses []marklogicv1.DynamicHostStatus, podName, hostFQDN string, desiredReplicas, localReadyReplicas, readyReplicas int32, joinErr error) result.ReconcileResult {
	host, _ := findDynamicHostStatusByPod(hostStatuses, podName)
	// A PVC init may have succeeded despite losing its reply or the first
	// membership read. Keep the dispatch evidence until membership settles.
	if isDynamicPVCBacked(oc.MarklogicGroup) && host.State == dynamicHostStateInitUncertain && pendingPVCInit(host) {
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonJoinFailed, host.Message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	currentAttempts := incrementDynamicHostAttempts(hostStatuses, podName)
	attempts := currentAttempts + 1
	message := fmt.Sprintf("join failed for %s: %v", podName, joinErr)

	if isNoSuchClusterManagementError(joinErr) {
		hostStatuses = setPendingJoinStatus(hostStatuses, podName, hostFQDN, dynamicHostStatePending, message, currentAttempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonBootstrapNotReady, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	if isPermanentAuthError(joinErr) {
		hostStatuses = setPendingJoinStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseFailed, dynamicReasonJoinFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.Done()
	}

	if host.PendingInit != nil || isTransientManagementError(joinErr) || isTokenExpiredError(joinErr) {
		if attempts >= dynamicJoinRetryBudget {
			hostStatuses = setPendingJoinStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, fmt.Sprintf("retry budget exhausted for %s: %v", podName, joinErr), attempts)
			if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonRetryBudgetExceeded, fmt.Sprintf("retry budget exhausted while joining %s", podName), true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
				return result.Error(err)
			}
			return result.RequeueSoon(dynamicJoinRequeueSeconds)
		}

		hostStatuses = setPendingJoinStatus(hostStatuses, podName, hostFQDN, dynamicHostStatePending, message, attempts)
		if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonJoinFailed, message, true, true, true, desiredReplicas, localReadyReplicas, readyReplicas, hostStatuses); err != nil {
			return result.Error(err)
		}
		return result.RequeueSoon(dynamicJoinRequeueSeconds)
	}

	hostStatuses = setPendingJoinStatus(hostStatuses, podName, hostFQDN, dynamicHostStateFailed, message, attempts)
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

func (oc *OperatorContext) joinDynamicPod(groupClient mlmanage.Client, clusterName, groupName, hostFQDN, tokenDuration string, hosts []marklogicv1.DynamicHostStatus, dispatch func(string) error) (mlmanage.GroupHost, error) {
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

	err = dispatch(token)
	if err != nil && isTokenExpiredError(err) {
		token, tokenErr := groupClient.RequestDynamicHostToken(oc.Ctx, effectiveClusterName, groupName, tokenHost, tokenDuration)
		if tokenErr != nil {
			return mlmanage.GroupHost{}, tokenErr
		}
		err = dispatch(token)
	}
	if err != nil {
		return mlmanage.GroupHost{}, err
	}

	members, err := oc.listDynamicJoinMembers(groupClient, groupName, hostnameToPodName(hostFQDN), hosts)
	if err != nil {
		return mlmanage.GroupHost{}, err
	}
	member, found := findGroupHostForPod(hostnameToPodName(hostFQDN), hostFQDN, members)
	if !found {
		return mlmanage.GroupHost{}, fmt.Errorf("joined host %s not yet visible in group membership", hostFQDN)
	}
	return member, nil
}

// A first join and a rejoin both establish membership. Preserve that fact
// for retained data even when the next group-wide refresh fails. Only the
// latest observation can make the PVC-backed host routable.
func (oc *OperatorContext) refreshDynamicJoin(groupClient mlmanage.Client, groupName, fqdn string, joined mlmanage.GroupHost, hosts []marklogicv1.DynamicHostStatus) ([]mlmanage.GroupHost, mlmanage.GroupHost, error) {
	name := hostnameToPodName(fqdn)
	pvc := isDynamicPVCBacked(oc.MarklogicGroup)
	if pvc {
		for i := range hosts {
			if hosts[i].PodName == name {
				hosts[i].PVCCleanup = nil
				hosts[i].HostID = joined.HostID
				break
			}
		}
	}
	members, err := oc.listDynamicJoinMembers(groupClient, groupName, name, hosts)
	if err != nil {
		return nil, mlmanage.GroupHost{}, err
	}
	member, found, err := verifiedGroupHostForPod(name, fqdn, members)
	if err != nil {
		return nil, mlmanage.GroupHost{}, err
	}
	if !found {
		if pvc || joined.Name == "" {
			return nil, mlmanage.GroupHost{}, fmt.Errorf("host %s is not registered in MarkLogic", fqdn)
		}
		member = joined
	}
	return members, member, nil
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
	emptyDir := !isDynamicPVCBacked(oc.MarklogicGroup)

	for _, pod := range pods {
		fqdn := dynamicPodFQDN(oc.MarklogicGroup, pod.Name)
		previousStatus, hasPrevious := statusByPod[pod.Name]
		member, memberFound, verifyErr := verifiedGroupHostForPod(pod.Name, fqdn, members)
		staleEmptyDirMember := emptyDir && hasPrevious && memberFound && isStaleEmptyDirMember(pod, previousStatus, member)
		locallyReady := isPodLocallyReady(&pod)
		if locallyReady {
			localReadyReplicas++
		}

		hostStatus := marklogicv1.DynamicHostStatus{
			PodName:  pod.Name,
			PodUID:   string(pod.UID),
			Hostname: fqdn,
			State:    dynamicHostStatePending,
		}
		if verifyErr != nil {
			// An inconsistent listing is neither a member nor proof of
			// absence. Preserve pending dispatches and legacy timestamps.
			if hasPrevious {
				hostStatus = *previousStatus.DeepCopy()
			}
			if !emptyDir && hasPrevious && isDynamicHostMembershipState(hostStatus.State) {
				hostStatus.State = dynamicHostStateRejoinPending
				hostStatus.Message = verifyErr.Error()
			} else if !hasPrevious || (hostStatus.PodUID != "" && isDynamicHostMembershipState(hostStatus.State)) {
				hostStatus.State = dynamicHostStatePending
				hostStatus.Message = verifyErr.Error()
			}
			statuses = append(statuses, hostStatus)
			statusSeen[pod.Name] = true
			continue
		}
		if hasPrevious {
			hostStatus.Attempts = previousStatus.Attempts
			hostStatus.Message = previousStatus.Message
			hostStatus.HostID = previousStatus.HostID
			hostStatus.MemberPodUID = previousStatus.MemberPodUID
			if emptyDir {
				hostStatus.IdentityHistory = previousStatus.IdentityHistory.DeepCopy()
			} else if !memberFound && previousStatus.PodUID == string(pod.UID) {
				hostStatus.PVCCleanup = previousStatus.PVCCleanup.DeepCopy()
			}
			// A 1.3.x record may only identify the old instance by time.
			// Preserve that evidence even when the first membership read is
			// empty, before the new UID and LastUpdated replace it.
			if emptyDir && hostStatus.MemberPodUID == "" && (staleEmptyDirMember ||
				(!memberFound && dynamicPodReplaced(pod, previousStatus))) {
				hostStatus.MemberPodUID = dynamicUnknownMemberOwner
				if previousStatus.PodUID != "" && previousStatus.PodUID != string(pod.UID) {
					hostStatus.MemberPodUID = previousStatus.PodUID
				}
			}
			if emptyDir && unconfirmedReplacement(previousStatus) {
				// The transient dispatch state may change while membership is
				// still absent. Preserve which identity cannot be credited.
				hostStatus.MemberPodUID = dynamicUnconfirmedReplacement
				if previousStatus.PodUID != string(pod.UID) {
					hostStatus.MemberPodUID = dynamicUnknownMemberOwner
				}
			}
			hostStatus.RemovalAttempts = previousStatus.RemovalAttempts
			if pending := previousStatus.PendingInit; pending != nil {
				if pending.PodUID == string(pod.UID) {
					hostStatus.PendingInit = pending.DeepCopy()
				} else {
					// The init belonged to the replaced pod; nothing about it applies to this one.
					hostStatus.Message = ""
				}
			}
		}
		// Restart recovery stays recorded until the host rejoins, whatever the pod's readiness or
		// deletion state, so its budget and host identity survive the pod being recreated.
		recovering := hasPrevious && previousStatus.State == dynamicHostStateRejoinPending
		recoveringPVC := !emptyDir && hasPrevious && requiresPVCRecovery(previousStatus)

		clearedRemoval := !memberFound && emptyDir && hostStatus.RemovalAttempts > 0
		if clearedRemoval {
			// Reset the removal budget without forgetting which ID must
			// stay excluded if membership temporarily disappears.
			hostStatus.RemovalAttempts = 0
			hostStatus.Message = ""
		}

		if identityHistoryFull(hostStatus) {
			markDynamicHistoryFailure(&hostStatus)
		} else if memberFound && !staleEmptyDirMember {
			hostStatus.State = dynamicHostStateJoined
			hostStatus.HostID = member.HostID
			hostStatus.MemberPodUID = string(pod.UID)
			hostStatus.RemovalAttempts = 0
			hostStatus.Attempts = 0
			hostStatus.Message = ""
			hostStatus.PendingInit = nil
			if hasPrevious {
				if hostStatus.HostID == "" {
					hostStatus.HostID = previousStatus.HostID
				}
				preservePreviousState := false
				switch previousStatus.State {
				case dynamicHostStateRetained, dynamicHostStateRemoved, dynamicHostStateRejoined:
					preservePreviousState = true
				case dynamicHostStateRemoving:
					// Only a stale-member removal is scoped to a specific old
					// HostID. An ordinary scale-in must keep excluding the pod.
					preservePreviousState = previousStatus.RemovalAttempts == 0 || isRecordedStaleRemoval(previousStatus, member)
				case dynamicHostStateFailed:
					preservePreviousState = shouldPreserveFailedDynamicHostState(previousStatus, pod, member)
				}
				if preservePreviousState {
					hostStatus.State = previousStatus.State
					hostStatus.Attempts = previousStatus.Attempts
					hostStatus.Message = previousStatus.Message
				}
			}
			if emptyDir && strings.TrimSpace(member.HostID) != "" {
				if locallyReady && pod.DeletionTimestamp == nil && isDynamicHostMembershipState(hostStatus.State) {
					hostStatus.IdentityHistory = nil
				} else if hasPrevious && !couldBePreviousMember(previousStatus, member) {
					// A second replacement can arrive before this Pod is ready.
					replaceUnresolvedHostID(&hostStatus, previousStatus, member.HostID)
				}
			}
			// A timed-out member is withheld from HAProxy. Keep the
			// readiness shortfall so reconciliation explicitly retries
			// while the owner or ID still needs confirmation.
			if locallyReady && !identityHistoryFull(hostStatus) && !isDynamicPodStartupTimeoutFailure(hostStatus) {
				readyReplicas++
			}
		} else if staleEmptyDirMember {
			if !isRecordedStaleRemoval(previousStatus, member) {
				hostStatus.RemovalAttempts = 0
			}
			if hostStatus.PodUID != "" && hostStatus.MemberPodUID == hostStatus.PodUID {
				// The stale ID becomes a removal target, never the current
				// Pod's membership. A not-ready Pod may see that ID on
				// multiple passes before a removal can be attempted.
				hostStatus.MemberPodUID = dynamicUnconfirmedReplacement
			}
			if id := strings.TrimSpace(member.HostID); id != "" && id != strings.TrimSpace(hostStatus.HostID) {
				// A different stale ID becomes the removal target. Keep
				// the prior ID excluded if it subsequently returns.
				replaceUnresolvedHostID(&hostStatus, previousStatus, member.HostID)
			}
			if (previousStatus.State == dynamicHostStateRemoving || previousStatus.State == dynamicHostStateFailed) &&
				(previousStatus.RemovalAttempts == 0 || hostStatus.RemovalAttempts > 0) {
				hostStatus.State = previousStatus.State
			} else {
				hostStatus.State = dynamicHostStateRejoinPending
				hostStatus.Message = "stale host membership detected for recreated EmptyDir pod; removing stale host before rejoin"
			}
		} else if emptyDir && hostStatus.PendingInit != nil &&
			(previousStatus.State == dynamicHostStateInitUncertain || time.Now().Before(hostStatus.PendingInit.RecheckAfter.Time)) {
			// Ordinary joins and restart recovery share the same per-UID
			// deadline, including after a stale membership is removed.
			hostStatus.State = previousStatus.State
			if clearedRemoval {
				hostStatus.State = dynamicHostStateRejoinPending
			}
		} else if !clearedRemoval && hasPrevious && previousStatus.State == dynamicHostStateFailed && previousStatus.Attempts >= dynamicJoinRetryBudget && !isNoSuchClusterFailureMessage(previousStatus.Message) && !dynamicPodReplaced(pod, previousStatus) {
			hostStatus.State = dynamicHostStateFailed
			if hostStatus.Message == "" {
				hostStatus.Message = "retry budget exhausted"
			}
		} else if !clearedRemoval && hasPrevious && previousStatus.State == dynamicHostStateFailed && dynamicPodReplaced(pod, previousStatus) {
			// A pod recreated after the failure starts with fresh local state, so it gets a fresh budget.
			hostStatus.Attempts = 0
			hostStatus.Message = ""
			if !locallyReady {
				hostStatus.Message = "waiting for pod local readiness"
			} else if pod.DeletionTimestamp == nil {
				joinCandidates = append(joinCandidates, pod)
			}
		} else if recoveringPVC {
			// A reset of readiness or a missing legacy ID cannot turn an
			// existing PVC member into an ordinary first join.
			hostStatus.State = dynamicHostStateRejoinPending
		} else if !locallyReady {
			hostStatus.State = dynamicHostStatePending
			if recovering {
				hostStatus.State = dynamicHostStateRejoinPending
			}
			if hostStatus.Message == "" {
				hostStatus.Message = "waiting for pod local readiness"
			}
		} else if pod.DeletionTimestamp == nil {
			hostStatus.State = dynamicHostStatePending
			hostStatus.Message = ""
			joinCandidates = append(joinCandidates, pod)
		} else {
			hostStatus.State = dynamicHostStatePending
			if recovering {
				hostStatus.State = dynamicHostStateRejoinPending
			}
			if hostStatus.Message == "" {
				hostStatus.Message = "waiting for pod deletion to complete"
			}
		}

		if !identityHistoryFull(previousStatus) && identityHistoryFull(hostStatus) {
			// This observation exhausted the history during an ID rotation.
			markDynamicHistoryFailure(&hostStatus)
		}
		if emptyDir && (clearedRemoval || previousStatus.State == dynamicHostStateReplacementPending) &&
			(hostStatus.State == dynamicHostStatePending || hostStatus.State == dynamicHostStateRejoinPending) {
			hostStatus.State = dynamicHostStateReplacementPending
		}
		if hostStatus.PendingInit != nil && hostStatus.State != dynamicHostStateInitUncertain &&
			!time.Now().Before(hostStatus.PendingInit.RecheckAfter.Time) {
			hostStatus.PendingInit = nil
		}
		statuses = append(statuses, hostStatus)
		statusSeen[pod.Name] = true
	}

	for _, member := range members {
		podName := strings.ToLower(hostnameToPodName(member.Name))
		if podName == "" || statusSeen[podName] {
			continue
		}
		previousStatus, hasPrevious := statusByPod[podName]
		if _, _, err := verifiedGroupHostForPod(podName, dynamicPodFQDN(oc.MarklogicGroup, podName), members); err != nil {
			if !hasPrevious {
				previousStatus = marklogicv1.DynamicHostStatus{PodName: podName, State: dynamicHostStatePending, Message: err.Error()}
			}
			statuses = append(statuses, previousStatus)
			statusSeen[podName] = true
			continue
		}
		id := strings.TrimSpace(member.HostID)
		if hasPrevious && emptyDir && identityHistoryFull(previousStatus) {
			statuses = append(statuses, previousStatus)
		} else if hasPrevious && emptyDir && id != "" && strings.TrimSpace(previousStatus.HostID) != "" && !couldBePreviousMember(previousStatus, member) {
			// No Pod is visible. This ID may confirm the last dispatch,
			// but it cannot confirm a subsequent Pod's dispatch.
			previousStatus.IdentityHistory = previousStatus.IdentityHistory.DeepCopy()
			rememberDynamicHostID(&previousStatus, id, possibleDynamicMemberUID(previousStatus))
			statuses = append(statuses, previousStatus)
		} else if hasPrevious && emptyDir && hasDynamicInstanceHistory(previousStatus) &&
			(previousStatus.MemberPodUID == "" || unconfirmedReplacement(previousStatus)) &&
			(strings.TrimSpace(previousStatus.HostID) == "" || couldBePreviousMember(previousStatus, member)) {
			// Fill in a missing ID without inventing a UID for a legacy
			// row or overwriting an ID already excluded by a replacement.
			if id != "" && strings.TrimSpace(previousStatus.HostID) == "" {
				previousStatus.HostID = id
				if unconfirmedReplacement(previousStatus) && previousStatus.PodUID != "" {
					// The first ID after dispatch can belong to that UID,
					// never to its successor. Keep the pending checkpoint
					// and withhold readiness until the Pod is seen again.
					previousStatus.MemberPodUID = previousStatus.PodUID
					if previousStatus.State == dynamicHostStateRejoiningReplacement {
						previousStatus.State = dynamicHostStateRejoining
					}
				}
			}
			statuses = append(statuses, previousStatus)
		} else if hasPrevious && previousStatus.State == dynamicHostStateRetained {
			statuses = append(statuses, marklogicv1.DynamicHostStatus{PodName: podName, Hostname: member.Name, HostID: member.HostID, State: dynamicHostStateRetained, Message: previousStatus.Message, Attempts: previousStatus.Attempts})
		} else if !emptyDir && oc.MarklogicGroup.DeletionTimestamp == nil && podOrdinal(podName) >= int(desiredDynamicReplicas(oc.MarklogicGroup)) {
			// Recover every retained PVC row even if the controller lost
			// its status while multiple higher ordinals were scaled in.
			statuses = append(statuses, marklogicv1.DynamicHostStatus{
				PodName: podName, Hostname: member.Name, HostID: member.HostID,
				State: dynamicHostStateRetained, Message: "retaining host membership for pvc-backed scale-down",
			})
		} else if hasPrevious && emptyDir && (previousStatus.RemovalAttempts > 0 || previousStatus.MemberPodUID != "" || (previousStatus.State == dynamicHostStateRejoinPending && previousStatus.PodUID != "")) {
			kept := previousStatus
			if !unconfirmedReplacement(kept) && kept.State != dynamicHostStateReplacementPending && strings.TrimSpace(member.HostID) != "" && (kept.RemovalAttempts == 0 || isRecordedStaleRemoval(kept, member)) {
				kept.HostID = member.HostID
			}
			if kept.MemberPodUID == "" && kept.RemovalAttempts == 0 {
				kept.MemberPodUID = kept.PodUID
			}
			statuses = append(statuses, kept)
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
		// A replacement and the old member can both be absent for a pass.
		// Lowering desired replicas does not retire a PVC or prove that
		// a previous init on that volume never reached the server.
		inScope := podOrdinal(podName) < int(desiredDynamicReplicas(oc.MarklogicGroup))
		if emptyDir && !inScope && (unconfirmedReplacement(previousStatus) || previousStatus.PendingInit != nil || previousStatus.IdentityHistory != nil) {
			continue
		}
		keepIdentity := (emptyDir && inScope && hasDynamicInstanceHistory(previousStatus)) ||
			(!emptyDir && requiresPVCRecovery(previousStatus))
		if keepIdentity && !emptyDir && isDynamicHostMembershipState(previousStatus.State) {
			previousStatus.State = dynamicHostStateRejoinPending
		}
		if keepIdentity || previousStatus.State == dynamicHostStateRetained || previousStatus.State == dynamicHostStateFailed || previousStatus.State == dynamicHostStateRemoving || previousStatus.State == dynamicHostStateRemoved || previousStatus.State == dynamicHostStateRejoinPending {
			statuses = append(statuses, previousStatus)
			statusSeen[podName] = true
		}
	}

	return statuses, localReadyReplicas, readyReplicas, joinCandidates
}

type dynamicInitPreparationError struct{ error }

func (e *dynamicInitPreparationError) Unwrap() error { return e.error }

func (oc *OperatorContext) dynamicInitDispatch(groupClient mlmanage.Client, pod corev1.Pod, fqdn string, hosts []marklogicv1.DynamicHostStatus, persist func() error) func(string) error {
	return func(token string) error {
		// Resolve the Pod's own TLS configuration before recording ownership.
		// A missing CA must not leave a checkpoint for an unsent init.
		joinClient := groupClient
		group := oc.MarklogicGroup
		if tls := group.Spec.Tls; tls != nil && tls.EnableOnDefaultAppServers {
			opts, err := managementOptions(oc.Ctx, oc.drainReader(), group.Namespace, fqdn, "", "", tls, false)
			if err != nil {
				return &dynamicInitPreparationError{err}
			}
			joinClient = NewDynamicManagementClient(opts)
		}
		// A token request can outlive the observation that allowed it.
		if host, ok := findDynamicHostStatusByPod(hosts, pod.Name); ok && host.PVCCleanup != nil {
			if err := oc.verifyPVCCleanup(groupClient, resolvedMarkLogicGroupName(group), &pod, hosts); err != nil {
				return &dynamicInitPreparationError{err}
			}
		}
		// A PVC preserves membership, but a token must still go to the Pod
		// observed for this attempt. Its DNS name can already point elsewhere.
		current := &corev1.Pod{}
		if err := oc.drainReader().Get(oc.Ctx, client.ObjectKeyFromObject(&pod), current); err != nil {
			return &dynamicInitPreparationError{fmt.Errorf("verifying dynamic init target %s: %w", pod.Name, err)}
		}
		if pod.UID == "" || current.UID != pod.UID || current.DeletionTimestamp != nil ||
			!isPodLocallyReady(current) || !net.ParseIP(current.Status.PodIP).IsGlobalUnicast() {
			return &dynamicInitPreparationError{fmt.Errorf("dynamic init target %s changed or has no ready Pod IP; retrying with a fresh observation", pod.Name)}
		}
		emptyDir := !isDynamicPVCBacked(group)
		for i := range hosts {
			if hosts[i].PodName != pod.Name {
				continue
			}
			previousOwner := hosts[i].MemberPodUID
			previousState := hosts[i].State
			ctx := oc.Ctx
			// Claim only after token acquisition, against the verified address used by init.
			hosts[i].MemberPodUID = string(pod.UID)
			if previousState == dynamicHostStateReplacementPending {
				// The checkpoint binds this attempted join to PodUID. Keep the
				// old HostID excluded even if the response or status write is lost.
				hosts[i].MemberPodUID = dynamicUnconfirmedReplacement
			} else if emptyDir && previousOwner != "" && previousOwner != string(pod.UID) {
				// A name alone cannot confirm this Pod's join even if the
				// earlier instance had no recorded host ID.
				hosts[i].State = dynamicHostStateRejoiningReplacement
			}
			if emptyDir {
				deadline := time.Now().Add(dynamicInitDispatchTimeout)
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, deadline)
				defer cancel()
				hosts[i].PendingInit = dynamicInitCheckpoint(pod, deadline)
			}
			if err := persist(); err != nil {
				return &dynamicInitPreparationError{err}
			}
			if err := ctx.Err(); err != nil {
				return &dynamicInitPreparationError{err}
			}
			err := joinClient.JoinDynamicHost(ctx, fqdn, current.Status.PodIP, token)
			if mlmanage.IsDynamicInitNotSent(err) || isDynamicHostInitRejection(err) {
				hosts[i].MemberPodUID = previousOwner
				hosts[i].State = previousState
				hosts[i].PendingInit = nil
				if !emptyDir {
					if writeErr := oc.clearRejectedPVCInit(pod, previousOwner); writeErr != nil {
						return &dynamicInitPreparationError{errors.Join(err, writeErr)}
					}
				}
				return err
			}
			if emptyDir {
				hosts[i].PendingInit = dynamicInitCheckpoint(pod, time.Now())
			} else if !isTokenExpiredError(err) {
				// Both first joins and recovery must now wait for membership.
				// A confirmed join replaces this provisional state below.
				hosts[i].State = dynamicHostStateInitUncertain
				hosts[i].Message = dynamicInitOutcomeUnknownMessage
			}
			if hosts[i].State == dynamicHostStateRejoiningReplacement {
				// Preserve the exclusion even if a later status (e.g. a
				// membership read failure) changes the host state.
				hosts[i].MemberPodUID = dynamicUnconfirmedReplacement
			}
			return err
		}
		return &dynamicInitPreparationError{fmt.Errorf("no host status for dynamic init target %s", pod.Name)}
	}
}

// Both first joins and restart recovery must check the observed identity
// before replacing the exclusion with the current Pod's UID.
func recordDynamicMemberOwner(hosts []marklogicv1.DynamicHostStatus, pod corev1.Pod, member mlmanage.GroupHost) error {
	for i := range hosts {
		if hosts[i].PodName != pod.Name {
			continue
		}
		if identityHistoryFull(hosts[i]) || excludedDynamicHostID(hosts[i], pod, member) || unconfirmedReplacement(hosts[i]) && isStaleEmptyDirMember(pod, hosts[i], member) {
			return fmt.Errorf("replacement %s has not acquired a new host ID", pod.Name)
		}
		hosts[i].MemberPodUID = string(pod.UID)
		hosts[i].PendingInit = nil
		return nil
	}
	return fmt.Errorf("no host status for dynamic join target %s", pod.Name)
}

// dynamicPodReplaced reports whether the pod is a different instance from the one the status was
// recorded for. Statuses written before pod UIDs were recorded fall back to creation time.
func dynamicPodReplaced(pod corev1.Pod, recorded marklogicv1.DynamicHostStatus) bool {
	if recorded.PodUID != "" {
		return recorded.PodUID != string(pod.UID)
	}
	return !recorded.LastUpdated.IsZero() && !pod.CreationTimestamp.IsZero() && pod.CreationTimestamp.Time.After(recorded.LastUpdated.Time)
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

	// A prior controller may have timed out an already joined Pod
	// during an upgrade. Clear only that failure on positive recovery.
	sameOwner := pod.UID != "" && previousStatus.PodUID == string(pod.UID) && previousStatus.MemberPodUID == string(pod.UID)
	if isDynamicPodStartupTimeoutFailure(previousStatus) && isPodLocallyReady(&pod) && pod.DeletionTimestamp == nil &&
		(sameOwner || dynamicPodPredatesLegacyRecord(pod, previousStatus)) &&
		previousStatus.PendingInit == nil && previousStatus.RemovalAttempts == 0 && previousHostID != "" && previousHostID == memberHostID {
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

func hasExcessDynamicMembers(members []mlmanage.GroupHost, desired int32) bool {
	if len(members) <= int(desired) {
		return false
	}
	// Conflicting rows for a desired Pod withhold its route. They must
	// still reach the normal membership recheck, not idle scale-down.
	names := make(map[string]struct{}, len(members))
	for _, member := range members {
		if name := strings.ToLower(hostnameToPodName(member.Name)); name != "" {
			names[name] = struct{}{}
		}
	}
	return len(names) > int(desired)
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
	group := oc.MarklogicGroup.DeepCopy()
	controllerutil.AddFinalizer(group, dynamicGroupCleanupFinalizer)
	return oc.patchDynamicGroupFinalizer(group)
}

func (oc *OperatorContext) removeDynamicGroupFinalizer() (bool, error) {
	if !controllerutil.ContainsFinalizer(oc.MarklogicGroup, dynamicGroupCleanupFinalizer) {
		return false, nil
	}
	group := oc.MarklogicGroup.DeepCopy()
	controllerutil.RemoveFinalizer(group, dynamicGroupCleanupFinalizer)
	return oc.patchDynamicGroupFinalizer(group)
}

func (oc *OperatorContext) patchDynamicGroupFinalizer(group *marklogicv1.MarklogicGroup) (bool, error) {
	patch := client.MergeFromWithOptions(oc.MarklogicGroup, client.MergeFromWithOptimisticLock{})
	if err := oc.Client.Patch(oc.Ctx, group, patch); err != nil {
		return false, err
	}
	*oc.MarklogicGroup = *group
	return true, nil
}

// A label selector can return fresh Pods of a replacement Group. A version
// check on those Pods alone cannot establish that our Group is still current.
// The StatefulSet may already be gone during namespace teardown.
func (oc *OperatorContext) verifyDynamicPodSelection(pods []corev1.Pod) error {
	if len(pods) == 0 {
		return nil
	}
	_, err := oc.currentDynamicGroup()
	return err
}

func (oc *OperatorContext) currentDynamicGroup() (*marklogicv1.MarklogicGroup, error) {
	group := oc.MarklogicGroup
	current := &marklogicv1.MarklogicGroup{}
	if err := oc.drainReader().Get(oc.Ctx, client.ObjectKeyFromObject(group), current); err != nil {
		return nil, err
	}
	if group.UID == "" || current.UID != group.UID || group.ResourceVersion == "" || current.ResourceVersion != group.ResourceVersion {
		return nil, apierrors.NewConflict(marklogicv1.GroupVersion.WithResource("marklogicgroups").GroupResource(), group.Name,
			fmt.Errorf("group changed while selecting dynamic Pods; retrying with a fresh observation"))
	}
	return current, nil
}

func (oc *OperatorContext) ensureDynamicPodFinalizers(pods []corev1.Pod) error {
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) {
			continue
		}
		updated := pod.DeepCopy()
		controllerutil.AddFinalizer(updated, dynamicHostCleanupFinalizer)
		if err := oc.patchDynamicPodFinalizer(pod, updated); err != nil {
			return err
		}
	}
	return nil
}

func (oc *OperatorContext) releaseUnexpectedDeletionFinalizers(pods []corev1.Pod, desiredReplicas int32) error {
	drain := dynamicDrainRecord(oc.MarklogicGroup)
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp == nil {
			continue
		}
		if int32(podOrdinal(pod.Name)) >= desiredReplicas {
			continue
		}
		// Raising the desired count can bring the drain target back in
		// scope. Only the active operation may verify its UID and release
		// its finalizer, including during cancellation or external deletion.
		if drain != nil && !dynamicDrainTerminal(drain.Phase) && drain.Target.PodName == pod.Name {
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
	updated := pod.DeepCopy()
	controllerutil.RemoveFinalizer(updated, dynamicHostCleanupFinalizer)
	return oc.patchDynamicPodFinalizer(pod, updated)
}

func (oc *OperatorContext) patchDynamicPodFinalizer(pod, updated *corev1.Pod) error {
	patch := client.MergeFromWithOptions(pod, client.MergeFromWithOptimisticLock{})
	if err := oc.Client.Patch(oc.Ctx, updated, patch); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	// The same reconcile may now release the finalizer during scale-down.
	*pod = *updated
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

// releaseDynamicFinalizersForNamespaceTeardown releases dynamic finalizers when the namespace is
// being deleted. Kubernetes deletes a namespace's pods before its other objects, so the bootstrap
// pod is gone while this group and its cluster still exist and are not marked for deletion; host
// removal can never succeed and the pods would otherwise block the namespace forever. It applies
// only to groups of a MarklogicCluster whose bootstrap host lives in the same namespace, so the
// MarkLogic cluster that holds the membership is deleted with it.
func (oc *OperatorContext) releaseDynamicFinalizersForNamespaceTeardown() (result.ReconcileResult, bool) {
	group := oc.MarklogicGroup
	owner := metav1.GetControllerOf(group)
	if owner == nil || owner.Kind != "MarklogicCluster" ||
		!strings.Contains(group.Spec.BootstrapHost, "."+group.Namespace+".svc.") {
		return result.Continue(), false
	}
	pods, err := oc.listDynamicPods()
	if err != nil {
		return result.Error(err), true
	}
	blocked := false
	for i := range pods {
		if pods[i].DeletionTimestamp != nil && controllerutil.ContainsFinalizer(&pods[i], dynamicHostCleanupFinalizer) {
			blocked = true
			break
		}
	}
	if !blocked {
		return result.Continue(), false
	}
	terminating, err := oc.namespaceTerminating()
	if err != nil {
		oc.ReqLogger.Error(err, "Could not determine whether the namespace is being deleted")
		return result.Continue(), false
	}
	if !terminating {
		return result.Continue(), false
	}
	return oc.releaseDynamicFinalizersWithoutBootstrap(), true
}

// namespaceTerminating asks NamespaceLifecycle admission through a dry-run create, which needs no
// access to the cluster-scoped Namespace object and therefore works in namespace scope too.
func (oc *OperatorContext) namespaceTerminating() (bool, error) {
	probe := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "marklogic-teardown-probe-", Namespace: oc.MarklogicGroup.Namespace}}
	err := oc.Client.Create(oc.Ctx, probe, client.DryRunAll)
	if err == nil {
		return false, nil
	}
	if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
		return true, nil
	}
	return false, err
}

func (oc *OperatorContext) releaseDynamicFinalizersWithoutBootstrap() result.ReconcileResult {
	pods, err := oc.listDynamicPods()
	if err != nil {
		return result.Error(err)
	}
	if err := oc.verifyDynamicPodSelection(pods); err != nil {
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
		if isDynamicPodStartupTimeoutFailure(host) {
			return true
		}
	}
	return false
}

func isDynamicPodStartupTimeoutFailure(host marklogicv1.DynamicHostStatus) bool {
	return (host.State == dynamicHostStateFailed || host.State == dynamicHostStateRejoinPending) && strings.Contains(strings.ToLower(host.Message), dynamicPodStartupTimeoutMessage)
}

func markDynamicPodStartupTimeouts(group *marklogicv1.MarklogicGroup, pods []corev1.Pod, hosts []marklogicv1.DynamicHostStatus, members []mlmanage.GroupHost, now time.Time) []marklogicv1.DynamicHostStatus {
	if group == nil || DynamicPodStartupTimeout <= 0 {
		return hosts
	}

	for _, pod := range pods {
		if pod.DeletionTimestamp != nil || isPodLocallyReady(&pod) || pod.CreationTimestamp.IsZero() {
			continue
		}

		if now.Sub(pod.CreationTimestamp.Time) < DynamicPodStartupTimeout || dynamicPodPassedStartup(group, pod, members) {
			continue
		}
		// Ordinary scale-in does not increment the stale-removal counter.
		if host, found := findDynamicHostStatusByPod(hosts, pod.Name); found && !isDynamicPVCBacked(group) &&
			(host.State == dynamicHostStateRemoving || host.State == dynamicHostStateRemoved ||
				(host.RemovalAttempts > 0 && host.State == dynamicHostStateFailed && !isDynamicPodStartupTimeoutFailure(host))) {
			continue
		}

		hostFQDN := dynamicPodFQDN(group, pod.Name)
		hostID := dynamicHostID(hosts, pod.Name)
		message := fmt.Sprintf("%s: %s (%s)", dynamicPodStartupTimeoutMessage, pod.Name, DynamicPodStartupTimeout.String())
		state := dynamicHostStateFailed
		// A legacy PVC row may have no ID or UID, even when the live
		// list still contains the name. Keep that evidence across timeout.
		if host, ok := findDynamicHostStatusByPod(hosts, pod.Name); ok && isDynamicPVCBacked(group) &&
			requiresPVCRecovery(host) && strings.TrimSpace(hostID) == "" {
			state = dynamicHostStateRejoinPending
		}
		hosts = setDynamicHostStatus(hosts, pod.Name, hostFQDN, state, message, hostID, incrementDynamicHostAttempts(hosts, pod.Name))
	}

	return hosts
}

func hasRestartRecoverySignals(hosts []marklogicv1.DynamicHostStatus) bool {
	for _, host := range hosts {
		switch host.State {
		case dynamicHostStateRejoinPending, dynamicHostStateRejoining, dynamicHostStateRejoiningReplacement, dynamicHostStateInitUncertain, dynamicHostStateRejoined:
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
	host, _ := findDynamicHostStatusByPod(hosts, podName)
	return host.HostID
}

func findDynamicHostStatusByPod(hosts []marklogicv1.DynamicHostStatus, podName string) (marklogicv1.DynamicHostStatus, bool) {
	for _, host := range hosts {
		if host.PodName == podName {
			return host, true
		}
	}
	return marklogicv1.DynamicHostStatus{}, false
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

// Lookups that only need a positive match reject a conflicting listing.
// Callers deciding whether a host is absent must also check the error.
func findGroupHostForPod(podName, hostFQDN string, members []mlmanage.GroupHost) (mlmanage.GroupHost, bool) {
	member, found, _ := verifiedGroupHostForPod(podName, hostFQDN, members)
	return member, found
}

func verifiedGroupHostForPod(podName, hostFQDN string, members []mlmanage.GroupHost) (mlmanage.GroupHost, bool, error) {
	var match mlmanage.GroupHost
	found := false
	for _, member := range members {
		name := strings.TrimSuffix(strings.TrimSpace(member.Name), ".")
		if name == "" || !strings.EqualFold(hostnameToPodName(name), podName) {
			continue
		}
		if found || (!strings.EqualFold(name, podName) && !strings.EqualFold(name, strings.TrimSuffix(hostFQDN, "."))) {
			return mlmanage.GroupHost{}, false, fmt.Errorf("cannot verify unique group membership for %s", podName)
		}
		match, found = member, true
	}
	if id := strings.TrimSpace(match.HostID); id != "" {
		for _, member := range members {
			if strings.TrimSpace(member.HostID) == id && !strings.EqualFold(hostnameToPodName(member.Name), podName) {
				return mlmanage.GroupHost{}, false, fmt.Errorf("another group member shares the host ID of %s", podName)
			}
		}
	}
	return match, found, nil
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

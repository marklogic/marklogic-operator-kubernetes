// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"errors"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func (oc *OperatorContext) ReconsileMarklogicGroupHandler() (reconcile.Result, error) {
	var resizeWait reconcile.Result
	outcome, reconcileErr := oc.reconcileMarklogicGroup(&resizeWait)
	scaleErr := oc.observeGroupScale()
	if scaleErr != nil {
		oc.ReqLogger.Error(scaleErr, "Failed to observe MarkLogicGroup scale")
	}
	unusedResult, unusedErr := oc.observeUnusedPrecreatedPVCs()
	progressResult, progressErr := oc.observeVolumeAttributesClasses(reconcileErr)
	for _, observation := range []reconcile.Result{resizeWait, unusedResult, progressResult} {
		if observation.RequeueAfter > 0 && (outcome.RequeueAfter == 0 || observation.RequeueAfter < outcome.RequeueAfter) {
			outcome.RequeueAfter = observation.RequeueAfter
		}
	}
	return outcome, errors.Join(reconcileErr, unusedErr, progressErr, scaleErr)
}

// reconcileMarklogicGroup runs the reconcile steps; a deferred volume resize is reported through resizeWait.
func (oc *OperatorContext) reconcileMarklogicGroup(resizeWait *reconcile.Result) (reconcile.Result, error) {
	oc.ReqLogger.Info("handler::ReconsileMarklogicGroupHandler")

	// Namespace teardown runs before any create/update reconciler: creates are rejected in a
	// terminating namespace and would otherwise return before the finalizers are released.
	if oc.MarklogicGroup.Spec.IsDynamic {
		if step, handled := oc.releaseDynamicFinalizersForNamespaceTeardown(); handled {
			return step.Output()
		}
	}

	if oc.MarklogicGroup.Spec.IsDynamic && oc.MarklogicGroup.DeletionTimestamp != nil {
		// During dynamic-group teardown, skip create/update reconcilers so
		// finalizer cleanup can complete even when the namespace is terminating.
		if dynamicResult := oc.ReconcileDynamicGroupConfig(); dynamicResult.Completed() {
			return dynamicResult.Output()
		}
		return reconcile.Result{Requeue: true}, nil
	}

	if step := oc.migrateLegacyDynamicDrain(); step.Completed() {
		return step.Output()
	}

	if result := oc.ReconcileServices(); result.Completed() {
		return result.Output()
	}
	err := setOperatorInternalStatus(oc, "Created")
	if err != nil {
		oc.ReqLogger.Error(err, "Failed to set operator internal status")
	}

	if result := oc.ReconcileConfigMap(); result.Completed() {
		return result.Output()
	}

	if logs := oc.MarklogicGroup.Spec.LogCollection; logs != nil && logs.Enabled {
		if result := oc.ReconcileFluentBitConfigMap(); result.Completed() {
			return result.Output()
		}
	}

	if step := oc.ReconcileVolumeResizeValidation(); step.Completed() {
		next, err := step.Output()
		if _, deferred := step.(resizeDeferredForVAC); !deferred || err != nil {
			return next, err
		}
		*resizeWait = next
	}

	result, err := oc.ReconcileStatefulset()
	if err != nil {
		return result, err
	}

	vacResult, vacErr := oc.ReconcileVolumeAttributesClasses()
	if oc.MarklogicGroup.Spec.IsDynamic {
		if dynamicResult := oc.ReconcileDynamicGroupConfig(); dynamicResult.Completed() {
			previousResult := result
			result, err = dynamicResult.Output()
			if previousResult.RequeueAfter > 0 && (result.RequeueAfter == 0 || previousResult.RequeueAfter < result.RequeueAfter) {
				result.RequeueAfter = previousResult.RequeueAfter
			}
		}
	}

	if vacResult.RequeueAfter > 0 && (result.RequeueAfter == 0 || vacResult.RequeueAfter < result.RequeueAfter) {
		result.RequeueAfter = vacResult.RequeueAfter
	}
	return result, errors.Join(err, vacErr)
}

func (cc *ClusterContext) ReconsileMarklogicClusterHandler() (reconcile.Result, error) {
	outcome := &reconcileOutcome{}
	cc.reconcileClusterCore(outcome)
	// Object storage is independent of the core steps: it always runs once the cluster context exists.
	outcome.add(cc.ReconcileObjectStorage())
	outcome.add(cc.observeVolumeAttributesClasses())
	outcome.addStep(cc.ReconcileDynamicScaleInCondition())
	return outcome.output()
}

// reconcileClusterCore keeps the dependencies between core steps but records every outcome
// instead of returning, so later independent work still runs.
func (cc *ClusterContext) reconcileClusterCore(outcome *reconcileOutcome) {
	if step := cc.ReconcileServiceAccount(); step.Completed() {
		outcome.addStep(step)
		return
	}
	if step := cc.ReconcileSecret(); step.Completed() {
		outcome.addStep(step)
		return
	}
	outcome.add(cc.ReconsileMarklogicCluster())
	if cc.MarklogicCluster.Spec.NetworkPolicy.Enabled {
		if step := cc.ReconcileNetworkPolicy(); step.Completed() {
			outcome.addStep(step)
			return
		}
	}
	if cc.MarklogicCluster.Spec.HAProxy != nil && cc.MarklogicCluster.Spec.HAProxy.Enabled {
		if step := cc.ReconcileHAProxy(); step.Completed() {
			outcome.addStep(step)
			if _, committed := step.(committedDrainPoll); !committed {
				return
			}
		}
		if cc.MarklogicCluster.Spec.HAProxy.Ingress.Enabled {
			outcome.addStep(cc.ReconcileIngress())
		}
	}
}

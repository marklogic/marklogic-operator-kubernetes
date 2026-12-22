// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/cisco-open/k8s-objectmatcher/patch"
	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type statefulSetParameters struct {
	Replicas                       *int32
	Name                           string
	IsDynamic                      bool
	PersistentVolumeClaim          corev1.PersistentVolumeClaim
	ServiceName                    string
	TerminationGracePeriodSeconds  *int64
	UpdateStrategy                 appsv1.StatefulSetUpdateStrategyType
	NodeSelector                   map[string]string
	Affinity                       *corev1.Affinity
	TopologySpreadConstraints      []corev1.TopologySpreadConstraint
	PriorityClassName              string
	ImagePullSecrets               []corev1.LocalObjectReference
	AdditionalVolumeClaimTemplates *[]corev1.PersistentVolumeClaim
	ServiceAccountName             string
	AutomountServiceAccountToken   *bool
	Tolerations                    []corev1.Toleration
}

type containerParameters struct {
	Name                   string
	Namespace              string
	ClusterDomain          string
	Image                  string
	ImagePullPolicy        corev1.PullPolicy
	Resources              *corev1.ResourceRequirements
	Persistence            *marklogicv1.Persistence
	Volumes                []corev1.Volume
	MountPaths             []corev1.VolumeMount
	LicenseKey             string
	Licensee               string
	BootstrapHost          string
	LivenessProbe          marklogicv1.ContainerProbe
	ReadinessProbe         marklogicv1.ContainerProbe
	LogCollection          *marklogicv1.LogCollection
	GroupConfig            *marklogicv1.GroupConfig
	PodSecurityContext     *corev1.PodSecurityContext
	SecurityContext        *corev1.SecurityContext
	EnableConverters       bool
	HugePages              *marklogicv1.HugePages
	PathBasedRouting       bool
	Tls                    *marklogicv1.Tls
	AdditionalVolumes      *[]corev1.Volume
	AdditionalVolumeMounts *[]corev1.VolumeMount
	SecretName             string
	IsDynamic              bool
}

func (oc *OperatorContext) ReconcileStatefulset() (reconcile.Result, error) {
	cr := oc.GetMarkLogicServer()
	logger := oc.ReqLogger
	groupLabels := cr.Labels
	if groupLabels == nil {
		groupLabels = getSelectorLabelsByComponent(cr.Spec.Name, cr.Spec.IsDynamic)
	}
	groupLabels["app.kubernetes.io/instance"] = cr.Spec.Name
	groupLabels["app.kubernetes.io/component"] = getMarkLogicComponentLabel(cr.Spec.IsDynamic)
	groupAnnotations := propagatedAnnotations(cr.GetAnnotations())
	delete(groupAnnotations, "banzaicloud.com/last-applied")
	objectMeta := generateObjectMeta(cr.Spec.Name, cr.Namespace, groupLabels, groupAnnotations)
	currentSts, err := oc.GetStatefulSet(cr.Namespace, objectMeta.Name)
	containerParams := generateContainerParams(cr)
	statefulSetParams := generateStatefulSetsParams(cr)
	statefulSetDef := generateStatefulSetsDef(objectMeta, statefulSetParams, marklogicServerAsOwner(cr), containerParams)
	validation, statusErr := oc.validateVolumeAttributesClassTemplates(statefulSetDef.Spec.VolumeClaimTemplates)
	if statusErr != nil {
		return result.Error(statusErr).Output()
	}
	for index := range statefulSetDef.Spec.VolumeClaimTemplates {
		if volumeAttributesClassProvisioningFallback(validation.templates[index]) {
			statefulSetDef.Spec.VolumeClaimTemplates[index].Spec.VolumeAttributesClassName = nil
		}
	}
	validationErr := validation.blocking
	if err != nil {
		if apierrors.IsNotFound(err) {
			if validationErr != nil {
				if !applyStatefulSetRecovery(cr, statefulSetDef) {
					return result.RequeueSoon(30).Output()
				}
				message := fmt.Sprintf("Recreating StatefulSet for resize recovery with its last verified VolumeAttributesClass selections; the desired selection remains invalid: %v", validationErr)
				logger.Info("WARNING: " + message)
				if oc.Recorder != nil {
					oc.Recorder.Event(cr, corev1.EventTypeWarning, "StatefulSetRecoveredWithPreviousVAC", message)
				}
			}
			err := oc.createStatefulSet(statefulSetDef, cr)
			if err != nil {
				logger.Error(err, "Failed to create statefulSet")
				return result.Error(err).Output()
			}
			oc.Recorder.Event(oc.MarklogicGroup, "Normal", "StatefulSetCreated", "MarkLogic statefulSet created successfully")
			return result.Done().Output()
		}
		logger.Error(err, "Cannot get statefulSet for MarkLogic")
		return result.Error(err).Output()
	}

	if err := validateClaimTemplateChanges(currentSts.Spec.VolumeClaimTemplates, statefulSetDef.Spec.VolumeClaimTemplates); err != nil {
		logger.Error(err, "Unsupported PVC claim-template change")
		if oc.Recorder != nil {
			oc.Recorder.Event(cr, corev1.EventTypeWarning, "UnsupportedClaimTemplateChange", err.Error())
		}
		return result.Error(err).Output()
	}
	reconcileResult := result.Done()
	prepared := true
	var preparationErr error
	if validationErr == nil {
		preparationErr = oc.ensureScaleUpDataPVCs(cr, currentSts, statefulSetDef.Spec.VolumeClaimTemplates)
	} else if statefulSetDef.Spec.Replicas != nil && currentSts.Spec.Replicas != nil && *statefulSetDef.Spec.Replicas > *currentSts.Spec.Replicas {
		prepared, preparationErr = oc.scaleUpPVCsAlreadyPrepared(cr, currentSts, statefulSetDef.Spec.VolumeClaimTemplates)
	}
	if preparationErr != nil || !prepared {
		if cr.UID == "" || currentSts.UID == "" || currentSts.DeletionTimestamp != nil || !metav1.IsControlledBy(currentSts, cr) {
			if preparationErr == nil {
				preparationErr = fmt.Errorf("cannot prepare scale-up PVCs for an unverified or terminating StatefulSet")
			}
			return result.Error(preparationErr).Output()
		}
		statefulSetDef.Spec.Replicas = currentSts.Spec.Replicas
		reconcileResult = result.RequeueSoon(30)
		if preparationErr != nil {
			logger.Error(preparationErr, "Cannot prepare data PVCs for scale-up; holding replicas at the live count")
			if oc.Recorder != nil {
				oc.Recorder.Eventf(cr, corev1.EventTypeWarning, "ScaleUpPVCPreparationFailed", "Scale-up held at %d replicas: %v", *currentSts.Spec.Replicas, preparationErr)
			}
		}
	}
	statefulSetDef.Spec.Ordinals = currentSts.Spec.Ordinals.DeepCopy()
	statefulSetDef.Spec.PersistentVolumeClaimRetentionPolicy = currentSts.Spec.PersistentVolumeClaimRetentionPolicy.DeepCopy()
	statefulSetDef.Spec.VolumeClaimTemplates = currentSts.Spec.DeepCopy().VolumeClaimTemplates

	patchDiff, err := patch.DefaultPatchMaker.Calculate(currentSts, statefulSetDef,
		patch.IgnoreStatusFields(),
		patch.IgnoreVolumeClaimTemplateTypeMetaAndStatus(),
		patch.IgnoreField("kind"))
	if holdDynamicStatefulSetReplicas(cr, currentSts) {
		statefulSetDef.Spec.Replicas = currentSts.Spec.Replicas
		patchDiff, err = patch.DefaultPatchMaker.Calculate(currentSts, statefulSetDef,
			patch.IgnoreStatusFields(),
			patch.IgnoreVolumeClaimTemplateTypeMetaAndStatus(),
			patch.IgnoreField("kind"))
	}
	if err != nil {
		logger.Error(err, "Error calculating patch")
		return result.Error(err).Output()
	}

	if !patchDiff.IsEmpty() {
		logger.Info("MarkLogic statefulSet spec is different from the MarkLogicGroup spec, updating the statefulSet")
		original := currentSts.DeepCopy()
		currentSts.Spec = statefulSetDef.Spec
		currentSts.ObjectMeta.Annotations = statefulSetDef.ObjectMeta.Annotations
		currentSts.ObjectMeta.Labels = statefulSetDef.ObjectMeta.Labels
		err := oc.Client.Patch(oc.Ctx, currentSts, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		if err != nil {
			logger.Error(err, "Error updating statefulSet")
			return result.Error(err).Output()
		}
	} else {
		logger.Info("MarkLogic statefulSet spec is the same as the current spec, no update needed")
	}
	logger.Info("Operator Status:", "Stage", cr.Status.Stage)
	if cr.Status.Stage == "STS_CREATED" {
		logger.Info("MarkLogic statefulSet created successfully, waiting for pods to be ready")
		pods := &corev1.PodList{}
		err := oc.Client.List(oc.Ctx, pods, client.InNamespace(cr.Namespace), client.MatchingLabels{
			"app.kubernetes.io/name":     "marklogic",
			"app.kubernetes.io/instance": cr.Spec.Name,
		})
		if err != nil {
			logger.Error(err, "Error getting pods for statefulset")
		}
		logger.Info("Pods in statefulSet", "count", len(pods.Items))
	}

	patchClient := client.MergeFrom(oc.MarklogicGroup.DeepCopy())
	updated := false
	if ready, reason, message := statefulSetReadiness(currentSts, cr.Spec.Replicas); !ready {
		logger.Info("MarkLogic statefulSet is not ready, setting condition and requeue")
		condition := metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  reason,
			Message: message,
		}
		updated = oc.setCondition(&condition)
		if updated {
			err := oc.Client.Status().Patch(oc.Ctx, oc.MarklogicGroup, patchClient)
			if err != nil {
				oc.ReqLogger.Error(err, "error updating the MarkLogic Operator Internal status")
			}
		}
		return reconcileResult.Output()
	} else {
		logger.Info("MarkLogic statefulSet is ready, setting condition")
		condition := metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  reason,
			Message: message,
		}
		updated = oc.setCondition(&condition)
	}
	if updated {
		err := oc.Client.Status().Patch(oc.Ctx, oc.MarklogicGroup, patchClient)
		if err != nil {
			oc.ReqLogger.Error(err, "error updating the MarkLogic Operator Internal status")
		}
	}

	return reconcileResult.Output()
}

const dataPVCGroupUIDAnnotation = "marklogic.progress.com/storage-group-uid"

// statefulSetReadiness reports whether the StatefulSet has converged on its desired replica count.
// A group scaled to zero is Ready once all pods are gone, matching Deployment availability semantics.
// groupReplicas is the replica count requested on the group; a scale-up held back below it is not Ready.
func statefulSetReadiness(sts *appsv1.StatefulSet, groupReplicas *int32) (ready bool, reason, message string) {
	const (
		notReadyReason = "MarkLogicGroupStatefulSetNotReady"
		notReadyMsg    = "MarkLogicGroup statefulSet is not ready"
	)
	desired := int32(1)
	if sts.Spec.Replicas != nil {
		desired = *sts.Spec.Replicas
	}
	status := sts.Status
	switch {
	case status.ObservedGeneration < sts.Generation:
		return false, notReadyReason, notReadyMsg
	case groupReplicas != nil && *groupReplicas > desired:
		return false, notReadyReason, notReadyMsg
	case desired == 0 && status.Replicas == 0:
		return true, "MarkLogicGroupScaledToZero", "MarkLogicGroup statefulSet is scaled to zero"
	case desired == 0, status.Replicas != desired, status.ReadyReplicas != desired:
		return false, notReadyReason, notReadyMsg
	}
	return true, "MarkLogicGroupStatefulSetReady", "MarkLogicGroup statefulSet is ready"
}

func validateClaimTemplateChanges(current, desired []corev1.PersistentVolumeClaim) error {
	if len(current) != len(desired) {
		return fmt.Errorf("StatefulSet claim templates are immutable: adding or removing templates requires an explicit storage migration")
	}
	currentByName := make(map[string]corev1.PersistentVolumeClaim, len(current))
	for _, template := range current {
		currentByName[template.Name] = template
	}
	for _, template := range desired {
		previous, found := currentByName[template.Name]
		if !found {
			return fmt.Errorf("PVC template %q is new or renamed; StatefulSet claim templates are immutable and require an explicit storage migration", template.Name)
		}
		delete(currentByName, template.Name)
		if !apiequality.Semantic.DeepEqual(claimTemplateSpecForComparison(previous.Spec), claimTemplateSpecForComparison(template.Spec)) {
			return fmt.Errorf("PVC template %q has unsupported non-VAC spec changes; StatefulSet claim templates are immutable except for separately reconciled VAC and storage-size changes; revert the change or migrate storage explicitly", template.Name)
		}
		for key, value := range template.Labels {
			if previousValue, exists := previous.Labels[key]; !exists || previousValue != value {
				return fmt.Errorf("PVC template %q label %q differs from its immutable StatefulSet template; revert the change or migrate storage explicitly", template.Name, key)
			}
		}
		for key, value := range template.Annotations {
			if previousValue, exists := previous.Annotations[key]; !exists || previousValue != value {
				return fmt.Errorf("PVC template %q annotation %q differs from its immutable StatefulSet template; revert the change or migrate storage explicitly", template.Name, key)
			}
		}
	}
	return nil
}

func claimTemplateSpecForComparison(spec corev1.PersistentVolumeClaimSpec) *corev1.PersistentVolumeClaimSpec {
	normalized := spec.DeepCopy()
	normalized.VolumeAttributesClassName = nil
	if size, exists := normalized.Resources.Requests[corev1.ResourceStorage]; exists && size.Sign() > 0 {
		normalized.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("1")
	}
	if len(normalized.Resources.Requests) == 0 {
		normalized.Resources.Requests = nil
	}
	if len(normalized.Resources.Limits) == 0 {
		normalized.Resources.Limits = nil
	}
	if normalized.VolumeMode == nil {
		mode := corev1.PersistentVolumeFilesystem
		normalized.VolumeMode = &mode
	}
	slices.Sort(normalized.AccessModes)
	if normalized.DataSourceRef != nil {
		if normalized.DataSourceRef.Namespace != nil && *normalized.DataSourceRef.Namespace == "" {
			normalized.DataSourceRef.Namespace = nil
		}
		if normalized.DataSourceRef.APIGroup != nil && *normalized.DataSourceRef.APIGroup == "" {
			normalized.DataSourceRef.APIGroup = nil
		}
	}
	if normalized.DataSource != nil {
		if normalized.DataSource.APIGroup != nil && *normalized.DataSource.APIGroup == "" {
			normalized.DataSource.APIGroup = nil
		}
		source := &corev1.TypedObjectReference{
			APIGroup: normalized.DataSource.APIGroup,
			Kind:     normalized.DataSource.Kind,
			Name:     normalized.DataSource.Name,
		}
		if normalized.DataSourceRef == nil {
			normalized.DataSourceRef = source
		}
		if apiequality.Semantic.DeepEqual(normalized.DataSourceRef, source) {
			normalized.DataSource = nil
		}
	}
	return normalized
}

func (oc *OperatorContext) ensureScaleUpDataPVCs(cr *marklogicv1.MarklogicGroup, currentSts *appsv1.StatefulSet, templates []corev1.PersistentVolumeClaim) error {
	if cr.Spec.Replicas == nil || currentSts.Spec.Replicas == nil || *cr.Spec.Replicas <= *currentSts.Spec.Replicas {
		return nil
	}
	for _, template := range templates {
		for _, liveTemplate := range currentSts.Spec.VolumeClaimTemplates {
			if liveTemplate.Name != template.Name {
				continue
			}
			liveClass, desiredClass := liveTemplate.Spec.VolumeAttributesClassName, template.Spec.VolumeAttributesClassName
			if liveClass == nil && desiredClass == nil || liveClass != nil && desiredClass != nil && *liveClass == *desiredClass {
				break
			}
			if cr.UID == "" || currentSts.DeletionTimestamp != nil {
				return fmt.Errorf("cannot precreate PVCs without a group UID or for a terminating StatefulSet")
			}
			if !metav1.IsControlledBy(currentSts, cr) {
				return fmt.Errorf("cannot precreate PVCs for a StatefulSet not controlled by this group")
			}
			start := int64(0)
			if currentSts.Spec.Ordinals != nil {
				start = int64(currentSts.Spec.Ordinals.Start)
			}
			for ordinal := start + int64(*currentSts.Spec.Replicas); ordinal < start+int64(*cr.Spec.Replicas); ordinal++ {
				claim := template.DeepCopy()
				claim.Name = fmt.Sprintf("%s-%s-%d", template.Name, currentSts.Name, ordinal)
				claim.Namespace = currentSts.Namespace
				if claim.Labels == nil {
					claim.Labels = map[string]string{}
				}
				for key, value := range currentSts.Spec.Selector.MatchLabels {
					claim.Labels[key] = value
				}
				if claim.Annotations == nil {
					claim.Annotations = map[string]string{}
				}
				claim.Annotations[dataPVCGroupUIDAnnotation] = string(cr.UID)
				if err := oc.Client.Create(oc.Ctx, claim); err != nil {
					if !apierrors.IsAlreadyExists(err) {
						return fmt.Errorf("create scale-up PVC %s: %w", claim.Name, err)
					}
					existing := &corev1.PersistentVolumeClaim{}
					if err := oc.volumeAttributesClassReader().Get(oc.Ctx, client.ObjectKeyFromObject(claim), existing); err != nil {
						return fmt.Errorf("read existing scale-up PVC %s: %w", claim.Name, err)
					}
					if err := verifyScaleUpPVC(cr, currentSts, &template, existing); err != nil {
						return err
					}
				}
			}
			break
		}
	}
	return nil
}

func verifyScaleUpPVC(cr *marklogicv1.MarklogicGroup, currentSts *appsv1.StatefulSet, template, existing *corev1.PersistentVolumeClaim) error {
	verified := cr.UID != "" && existing.Annotations[dataPVCGroupUIDAnnotation] == string(cr.UID)
	for _, owner := range existing.OwnerReferences {
		if owner.Kind == "MarklogicGroup" && cr.UID != "" && owner.UID == cr.UID || owner.Kind == "StatefulSet" && currentSts.UID != "" && owner.UID == currentSts.UID {
			verified = true
		} else {
			return fmt.Errorf("scale-up PVC %s has an unverified owner", existing.Name)
		}
	}
	if !verified {
		return fmt.Errorf("scale-up PVC %s has no verified group identity", existing.Name)
	}
	if existing.DeletionTimestamp != nil {
		return fmt.Errorf("scale-up PVC %s is terminating", existing.Name)
	}
	if template.Spec.StorageClassName != nil && (existing.Spec.StorageClassName == nil || *existing.Spec.StorageClassName != *template.Spec.StorageClassName) {
		return fmt.Errorf("scale-up PVC %s has a different StorageClass", existing.Name)
	}
	templateMode, existingMode := corev1.PersistentVolumeFilesystem, corev1.PersistentVolumeFilesystem
	if template.Spec.VolumeMode != nil {
		templateMode = *template.Spec.VolumeMode
	}
	if existing.Spec.VolumeMode != nil {
		existingMode = *existing.Spec.VolumeMode
	}
	if templateMode != existingMode {
		return fmt.Errorf("scale-up PVC %s has incompatible volume mode %s (required %s)", existing.Name, existingMode, templateMode)
	}
	for _, required := range template.Spec.AccessModes {
		compatible := false
		for _, available := range existing.Spec.AccessModes {
			compatible = compatible || available == required
		}
		if !compatible {
			return fmt.Errorf("scale-up PVC %s does not provide required access mode %s", existing.Name, required)
		}
	}
	requiredSize := template.Spec.Resources.Requests[corev1.ResourceStorage]
	availableSize := existing.Spec.Resources.Requests[corev1.ResourceStorage]
	if capacity := existing.Status.Capacity[corev1.ResourceStorage]; existing.Status.Phase == corev1.ClaimBound && !capacity.IsZero() {
		availableSize = capacity
	}
	if availableSize.Cmp(requiredSize) < 0 {
		return fmt.Errorf("scale-up PVC %s has insufficient storage %s (required %s); expand the retained claim before reuse", existing.Name, availableSize.String(), requiredSize.String())
	}
	return nil
}

func (oc *OperatorContext) scaleUpPVCsAlreadyPrepared(cr *marklogicv1.MarklogicGroup, currentSts *appsv1.StatefulSet, templates []corev1.PersistentVolumeClaim) (bool, error) {
	if cr.UID == "" || currentSts.DeletionTimestamp != nil || !metav1.IsControlledBy(currentSts, cr) {
		return false, nil
	}
	start := int64(0)
	if currentSts.Spec.Ordinals != nil {
		start = int64(currentSts.Spec.Ordinals.Start)
	}
	for _, template := range templates {
		for ordinal := start + int64(*currentSts.Spec.Replicas); ordinal < start+int64(*cr.Spec.Replicas); ordinal++ {
			existing := &corev1.PersistentVolumeClaim{}
			key := client.ObjectKey{Namespace: currentSts.Namespace, Name: fmt.Sprintf("%s-%s-%d", template.Name, currentSts.Name, ordinal)}
			if err := oc.volumeAttributesClassReader().Get(oc.Ctx, key, existing); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
			if err := verifyScaleUpPVC(cr, currentSts, &template, existing); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// holdDynamicStatefulSetReplicas keeps a dynamic group's live replica count. Only the planned
// scale-in state machine reduces it, one drained and retired host at a time, for both emptyDir
// and PVC-backed groups. A selected target must remain the highest ordinal until
// cancellation or retirement completes, even if the desired count increases.
func holdDynamicStatefulSetReplicas(cr *marklogicv1.MarklogicGroup, currentSts *appsv1.StatefulSet) bool {
	if cr == nil || currentSts == nil || !cr.Spec.IsDynamic || cr.Spec.Replicas == nil || currentSts.Spec.Replicas == nil {
		return false
	}
	if *cr.Spec.Replicas < *currentSts.Spec.Replicas {
		return true
	}
	drain := dynamicDrainRecord(cr)
	if legacyDynamicDrain(drain) {
		return drain.Phase != dynamicDrainPrepared
	}
	if drain == nil || dynamicDrainTerminal(drain.Phase) || drain.Target.StatefulSetUID != string(currentSts.UID) {
		return false
	}
	// This pass runs before the lifecycle observes Pod deletion. Even
	// during cancellation the selected ordinal can first appear or start
	// terminating, so keep it in place while the operation verifies it.
	if drain.UnplannedTermination || (drain.Target.PodName != "" && *cr.Spec.Replicas > *currentSts.Spec.Replicas) {
		return true
	}
	checkpoint := drain.Checkpoint
	if checkpoint == nil {
		return false
	}
	phase := drain.Phase
	if phase == marklogicv1.DynamicDrainPhaseBlocked {
		phase = drain.ResumePhase
	}
	// A removal may have been sent but not yet confirmed; growing the StatefulSet now would move
	// the target off the highest ordinal before its retirement completes.
	removalPending := checkpoint.MembershipAction == membershipActionRemove && checkpoint.DrainVerifiedAt != nil && phase == marklogicv1.DynamicDrainPhaseRetiringHost
	return checkpoint.RemovalRequested || checkpoint.AuthorizedAt != nil || checkpoint.MembershipConfirmedAt != nil || removalPending
}

func (oc *OperatorContext) setCondition(condition *metav1.Condition) bool {
	group := oc.MarklogicGroup
	condition.LastTransitionTime = metav1.Now()
	for _, existing := range group.Status.Conditions {
		if existing.Type != condition.Type {
			continue
		}
		if existing.Status == condition.Status && existing.Reason == condition.Reason && existing.Message == condition.Message {
			return false
		}
		if existing.Status == condition.Status {
			condition.LastTransitionTime = existing.LastTransitionTime
		}
	}
	group.SetCondition(*condition)
	return true
}

func (oc *OperatorContext) GetStatefulSet(namespace string, stateful string) (*appsv1.StatefulSet, error) {
	logger := oc.ReqLogger
	statefulInfo := &appsv1.StatefulSet{}
	err := oc.Client.Get(oc.Ctx, client.ObjectKey{Namespace: namespace, Name: stateful}, statefulInfo)
	if err != nil {
		logger.Info("MarkLogic statefulSet get action failed")
		return nil, err
	}
	if err := oc.verifyGroupResource(statefulInfo, "StatefulSet"); err != nil {
		return nil, err
	}
	logger.Info("MarkLogic statefulSet get action was successful")
	return statefulInfo, nil
}

func (oc *OperatorContext) createStatefulSet(statefulset *appsv1.StatefulSet, cr *marklogicv1.MarklogicGroup) error {
	logger := oc.ReqLogger
	err := oc.Client.Create(oc.Ctx, statefulset)
	if err != nil {
		logger.Error(err, "MarkLogic stateful creation failed")
		return err
	}
	cr.Status.Stage = "STS_CREATED"
	logger.Info("MarkLogic stateful successfully created")
	return nil
}

func generateStatefulSetsDef(stsMeta metav1.ObjectMeta, params statefulSetParameters, ownerDef metav1.OwnerReference, containerParams containerParameters) *appsv1.StatefulSet {
	statefulSet := &appsv1.StatefulSet{
		TypeMeta:   generateTypeMeta("StatefulSet", "apps/v1"),
		ObjectMeta: stsMeta,
		Spec: appsv1.StatefulSetSpec{
			Selector:            LabelSelectors(getSelectorLabelsByComponent(params.Name, params.IsDynamic)),
			ServiceName:         stsMeta.Name,
			Replicas:            params.Replicas,
			PodManagementPolicy: appsv1.ParallelPodManagement,
			UpdateStrategy:      appsv1.StatefulSetUpdateStrategy{Type: params.UpdateStrategy},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      stsMeta.GetLabels(),
					Annotations: stsMeta.GetAnnotations(),
				},
				Spec: corev1.PodSpec{
					Containers:                    generateContainerDef("marklogic-server", containerParams),
					TerminationGracePeriodSeconds: params.TerminationGracePeriodSeconds,
					SecurityContext:               containerParams.PodSecurityContext,
					Volumes:                       generateVolumes(stsMeta.Name, containerParams),
					NodeSelector:                  params.NodeSelector,
					Affinity:                      params.Affinity,
					TopologySpreadConstraints:     params.TopologySpreadConstraints,
					PriorityClassName:             params.PriorityClassName,
					ImagePullSecrets:              params.ImagePullSecrets,
					Tolerations:                   params.Tolerations,
				},
			},
		},
	}
	// add EmptyDir volume if persistence is not provided
	if containerParams.Persistence == nil || !containerParams.Persistence.Enabled {
		emptyDir := corev1.Volume{
			Name:         "datadir",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}
		statefulSet.Spec.Template.Spec.Volumes = append(statefulSet.Spec.Template.Spec.Volumes, emptyDir)
	} else {
		statefulSet.Spec.VolumeClaimTemplates = append(statefulSet.Spec.VolumeClaimTemplates, params.PersistentVolumeClaim)
	}
	if params.AdditionalVolumeClaimTemplates != nil {
		statefulSet.Spec.VolumeClaimTemplates = append(statefulSet.Spec.VolumeClaimTemplates, *params.AdditionalVolumeClaimTemplates...)
	}
	if params.ServiceAccountName != "" {
		statefulSet.Spec.Template.Spec.ServiceAccountName = params.ServiceAccountName
	}
	if params.AutomountServiceAccountToken != nil {
		statefulSet.Spec.Template.Spec.AutomountServiceAccountToken = params.AutomountServiceAccountToken
	}
	if containerParams.Tls != nil && containerParams.Tls.EnableOnDefaultAppServers {
		copyCertsVM := []corev1.VolumeMount{
			{
				Name:      "certs",
				MountPath: "/run/secrets/marklogic-certs/",
			},
			{
				Name:      "mladmin-secrets",
				MountPath: "/run/secrets/ml-secrets/",
			},
			{
				Name:      "helm-scripts",
				MountPath: "/tmp/helm-scripts/",
			},
		}
		if containerParams.Tls.CertSecretNames != nil {
			copyCertsVM = append(copyCertsVM, corev1.VolumeMount{
				Name:      "ca-cert-secret",
				MountPath: "/tmp/ca-cert-secret/",
			}, corev1.VolumeMount{
				Name:      "server-cert-secrets",
				MountPath: "/tmp/server-cert-secrets/",
			})
		}
		statefulSet.Spec.Template.Spec.InitContainers = []corev1.Container{
			{
				Name:            "copy-certs",
				Image:           "redhat/ubi9:9.9",
				ImagePullPolicy: "IfNotPresent",
				Command:         []string{"/bin/sh", "/tmp/helm-scripts/copy-certs.sh"},
				VolumeMounts:    copyCertsVM,
				Env: []corev1.EnvVar{
					{
						Name:      "POD_NAME",
						ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}},
					},
					{
						Name:  "MARKLOGIC_ADMIN_USERNAME_FILE",
						Value: "ml-secrets/username",
					},
					{
						Name:  "MARKLOGIC_ADMIN_PASSWORD_FILE",
						Value: "ml-secrets/password",
					},
					{
						Name:  "MARKLOGIC_FQDN_SUFFIX",
						Value: fmt.Sprintf("%s.%s.svc.%s", containerParams.Name, containerParams.Namespace, containerParams.ClusterDomain),
					},
				},
			},
		}
	}

	AddOwnerRefToObject(statefulSet, ownerDef)
	return statefulSet
}

func GetPodsForStatefulSet(ctx context.Context, namespace, name string) ([]corev1.Pod, error) {
	selector := fmt.Sprintf("app.kubernetes.io/name=marklogic,app.kubernetes.io/instance=%s", name)
	// List Pods with the label selector
	listOptions := metav1.ListOptions{LabelSelector: selector}
	pods, err := GenerateK8sClient().CoreV1().Pods(namespace).List(ctx, listOptions)
	if err != nil {
		return nil, err
	}

	return pods.Items, nil
}

func generateContainerDef(name string, containerParams containerParameters) []corev1.Container {
	containerDef := []corev1.Container{
		{
			Name:            name,
			Image:           containerParams.Image,
			ImagePullPolicy: containerParams.ImagePullPolicy,
			Command:         []string{"/tini", "--", "/bin/bash", "/tmp/helm-scripts/cluster-init-wrapper.sh"},
			Env:             getEnvironmentVariables(containerParams),
			Lifecycle:       getLifeCycleWithoutPostStart(),
			SecurityContext: getMarkLogicContainerSecurityContextOrDefault(containerParams.SecurityContext),
			VolumeMounts:    getVolumeMount(containerParams),
		},
	}
	if containerParams.Resources != nil {
		containerDef[0].Resources = *containerParams.Resources
	}

	if containerParams.LivenessProbe.Enabled {
		containerDef[0].LivenessProbe = getLivenessProbe(containerParams.LivenessProbe)
	}

	if containerParams.ReadinessProbe.Enabled {
		if containerParams.IsDynamic {
			containerDef[0].ReadinessProbe = getReadinessTCPProbe(containerParams.ReadinessProbe)
		} else {
			containerDef[0].ReadinessProbe = getReadinessProbe(containerParams.ReadinessProbe)
		}
	}

	if containerParams.LogCollection != nil && containerParams.LogCollection.Enabled {
		fluentBitContainerDef := corev1.Container{
			Name:            "fluent-bit",
			Image:           containerParams.LogCollection.Image,
			ImagePullPolicy: "IfNotPresent",
			Command:         []string{"/fluent-bit/bin/fluent-bit"},
			Args:            []string{"--config=/fluent-bit/etc/fluent-bit.yaml"},
			Env:             getFluentBitEnvironmentVariables(),
			SecurityContext: getFluentBitSecurityContextOrDefault(containerParams.LogCollection.SecurityContext),
			VolumeMounts:    getFluentBitVolumeMount(containerParams),
		}
		// Prevent user configuration from overriding operator-provided env vars.
		for _, envVar := range containerParams.LogCollection.Env {
			if envVar.Name == "POD_NAME" || envVar.Name == "NAMESPACE" {
				continue
			}
			fluentBitContainerDef.Env = append(fluentBitContainerDef.Env, envVar)
		}
		if containerParams.LogCollection.Resources != nil {
			fluentBitContainerDef.Resources = *containerParams.LogCollection.Resources
		}
		containerDef = append(containerDef, fluentBitContainerDef)
	}

	return containerDef
}

func generateStatefulSetsParams(cr *marklogicv1.MarklogicGroup) statefulSetParameters {
	// Always enforce automountServiceAccountToken to false for security
	falseValue := false

	params := statefulSetParameters{
		Replicas:                       cr.Spec.Replicas,
		Name:                           cr.Spec.Name,
		IsDynamic:                      cr.Spec.IsDynamic,
		ServiceAccountName:             cr.Spec.ServiceAccountName,
		AutomountServiceAccountToken:   &falseValue, // Always false for security
		TerminationGracePeriodSeconds:  cr.Spec.TerminationGracePeriodSeconds,
		UpdateStrategy:                 cr.Spec.UpdateStrategy,
		NodeSelector:                   cr.Spec.NodeSelector,
		Affinity:                       cr.Spec.Affinity,
		TopologySpreadConstraints:      cr.Spec.TopologySpreadConstraints,
		PriorityClassName:              cr.Spec.PriorityClassName,
		ImagePullSecrets:               cr.Spec.ImagePullSecrets,
		AdditionalVolumeClaimTemplates: cr.Spec.AdditionalVolumeClaimTemplates,
		Tolerations:                    cr.Spec.Tolerations,
	}
	if cr.Spec.Persistence != nil && cr.Spec.Persistence.Enabled {
		params.PersistentVolumeClaim = generatePVCTemplate(cr.Spec.Persistence)
	}
	if cr.Spec.AdditionalVolumeClaimTemplates != nil {
		claims := make([]corev1.PersistentVolumeClaim, len(*cr.Spec.AdditionalVolumeClaimTemplates))
		for index := range *cr.Spec.AdditionalVolumeClaimTemplates {
			(*cr.Spec.AdditionalVolumeClaimTemplates)[index].DeepCopyInto(&claims[index])
			if className := claims[index].Spec.VolumeAttributesClassName; className != nil && *className == "" {
				claims[index].Spec.VolumeAttributesClassName = nil
			}
		}
		params.AdditionalVolumeClaimTemplates = &claims
	}
	return params
}

func generateContainerParams(cr *marklogicv1.MarklogicGroup) containerParameters {
	containerParams := containerParameters{
		Image:                  cr.Spec.Image,
		Resources:              cr.Spec.Resources,
		Name:                   cr.Spec.Name,
		Namespace:              cr.Namespace,
		ClusterDomain:          cr.Spec.ClusterDomain,
		BootstrapHost:          cr.Spec.BootstrapHost,
		LivenessProbe:          cr.Spec.LivenessProbe,
		ReadinessProbe:         cr.Spec.ReadinessProbe,
		GroupConfig:            cr.Spec.GroupConfig,
		EnableConverters:       cr.Spec.EnableConverters,
		PodSecurityContext:     cr.Spec.PodSecurityContext,
		SecurityContext:        cr.Spec.ContainerSecurityContext,
		LogCollection:          cr.Spec.LogCollection,
		PathBasedRouting:       cr.Spec.PathBasedRouting,
		Tls:                    cr.Spec.Tls,
		AdditionalVolumes:      cr.Spec.AdditionalVolumes,
		AdditionalVolumeMounts: cr.Spec.AdditionalVolumeMounts,
		Persistence:            cr.Spec.Persistence,
		IsDynamic:              cr.Spec.IsDynamic,
	}

	// Set SecretName with fallback to default if not specified
	if cr.Spec.SecretName != "" {
		containerParams.SecretName = cr.Spec.SecretName
	} else {
		containerParams.SecretName = cr.ObjectMeta.Name + "-admin"
	}

	if cr.Spec.License != nil {
		containerParams.LicenseKey = cr.Spec.License.Key
		containerParams.Licensee = cr.Spec.License.Licensee
	}
	if cr.Spec.HugePages.Enabled {
		containerParams.HugePages = cr.Spec.HugePages
	}

	return containerParams
}

func getLifeCycle() *corev1.Lifecycle {
	return &corev1.Lifecycle{
		PostStart: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"/bin/bash", "/tmp/helm-scripts/cluster-config.sh"},
			},
		},
		PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"/bin/bash", "/tmp/helm-scripts/prestop-hook.sh"},
			},
		},
	}
}

// getLifeCycleWithoutPostStart returns lifecycle with only PreStop hook
// PostStart is handled in the wrapper script for ISTIO ambient mode compatibility
func getLifeCycleWithoutPostStart() *corev1.Lifecycle {
	return &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"/bin/bash", "/tmp/helm-scripts/prestop-hook.sh"},
			},
		},
	}
}

func generateVolumes(stsName string, containerParams containerParameters) []corev1.Volume {
	volumes := []corev1.Volume{}
	volumes = append(volumes, corev1.Volume{
		Name: "helm-scripts",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: fmt.Sprintf("%s-scripts", stsName),
				},
				DefaultMode: func(i int32) *int32 { return &i }(0755),
			},
		},
	}, corev1.Volume{
		Name: "mladmin-secrets",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: containerParams.SecretName,
			},
		},
	})
	if containerParams.HugePages != nil && containerParams.HugePages.Enabled {
		volumes = append(volumes, corev1.Volume{
			Name: "huge-pages",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium: corev1.StorageMediumHugePages,
				},
			},
		})
	}
	if containerParams.LogCollection != nil && containerParams.LogCollection.Enabled {
		volumes = append(volumes, corev1.Volume{
			Name: "fluent-bit",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: fluentBitConfigName(stsName),
					},
				},
			},
		})
	}
	if containerParams.AdditionalVolumes != nil {
		volumes = append(volumes, *containerParams.AdditionalVolumes...)
	}
	if containerParams.Tls != nil && containerParams.Tls.EnableOnDefaultAppServers {
		volumes = append(volumes, corev1.Volume{
			Name:         "certs",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
		if containerParams.Tls.CaSecretName != "" {
			volumes = append(volumes, corev1.Volume{
				Name: "ca-cert-secret",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: containerParams.Tls.CaSecretName,
					},
				},
			})
		}
		if len(containerParams.Tls.CertSecretNames) > 0 {
			projectionSources := []corev1.VolumeProjection{}
			for i, secretName := range containerParams.Tls.CertSecretNames {
				projectionSource := corev1.VolumeProjection{
					Secret: &corev1.SecretProjection{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: secretName,
						},
						Items: []corev1.KeyToPath{
							{
								Key:  "tls.crt",
								Path: fmt.Sprintf("tls_%d.crt", i),
							},
							{
								Key:  "tls.key",
								Path: fmt.Sprintf("tls_%d.key", i),
							},
						},
					},
				}
				projectionSources = append(projectionSources, projectionSource)
			}
			volumes = append(volumes, corev1.Volume{
				Name: "server-cert-secrets",
				VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{
						Sources: projectionSources,
					},
				},
			})
		}
	}

	return volumes
}

func generatePVCTemplate(persistence *marklogicv1.Persistence) corev1.PersistentVolumeClaim {
	pvcTemplate := corev1.PersistentVolumeClaim{}
	pvcTemplate.CreationTimestamp = metav1.Time{}
	pvcTemplate.ObjectMeta.Name = "datadir"

	if persistence == nil {
		return pvcTemplate
	}

	if persistence.StorageClassName != "" {
		pvcTemplate.Spec.StorageClassName = &persistence.StorageClassName
	}
	if persistence.VolumeAttributesClassName != nil && *persistence.VolumeAttributesClassName != "" {
		className := *persistence.VolumeAttributesClassName
		pvcTemplate.Spec.VolumeAttributesClassName = &className
	}
	pvcTemplate.Spec.AccessModes = persistence.AccessModes
	pvcTemplate.ObjectMeta.Annotations = persistence.Annotations
	pvcTemplate.Spec.Resources.Requests = corev1.ResourceList{
		corev1.ResourceStorage: resource.MustParse(persistence.Size),
	}
	return pvcTemplate
}

func getEnvironmentVariables(containerParams containerParameters) []corev1.EnvVar {
	envVars := []corev1.EnvVar{}
	groupName := "Default"
	enableXdqpSsl := true
	if containerParams.GroupConfig != nil {
		if containerParams.GroupConfig.Name != "" {
			groupName = containerParams.GroupConfig.Name
		}
		if containerParams.GroupConfig.EnableXdqpSsl != nil {
			enableXdqpSsl = *containerParams.GroupConfig.EnableXdqpSsl
		}
	}
	envVars = append(envVars, corev1.EnvVar{
		Name:  "MARKLOGIC_ADMIN_USERNAME_FILE",
		Value: "ml-secrets/username",
	}, corev1.EnvVar{
		Name:  "MARKLOGIC_ADMIN_PASSWORD_FILE",
		Value: "ml-secrets/password",
	}, corev1.EnvVar{
		Name:  "MARKLOGIC_FQDN_SUFFIX",
		Value: fmt.Sprintf("%s.%s.svc.%s", containerParams.Name, containerParams.Namespace, containerParams.ClusterDomain),
	}, corev1.EnvVar{
		Name:  "MARKLOGIC_INIT",
		Value: "false",
	}, corev1.EnvVar{
		Name:  "MARKLOGIC_JOIN_CLUSTER",
		Value: "false",
	}, corev1.EnvVar{
		Name:  "MARKLOGIC_GROUP",
		Value: groupName,
	}, corev1.EnvVar{
		Name:  "XDQP_SSL_ENABLED",
		Value: strconv.FormatBool(enableXdqpSsl),
	}, corev1.EnvVar{
		Name:  "INSTALL_CONVERTERS",
		Value: strconv.FormatBool(containerParams.EnableConverters),
	}, corev1.EnvVar{
		Name:  "PATH_BASED_ROUTING",
		Value: strconv.FormatBool(containerParams.PathBasedRouting),
	},
	)

	if containerParams.LicenseKey != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "LICENSE_KEY",
			Value: containerParams.LicenseKey,
		}, corev1.EnvVar{
			Name:  "LICENSEE",
			Value: containerParams.Licensee,
		})
	}

	if containerParams.BootstrapHost != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "MARKLOGIC_BOOTSTRAP_HOST",
			Value: containerParams.BootstrapHost,
		},
			corev1.EnvVar{
				Name:  "MARKLOGIC_CLUSTER_TYPE",
				Value: "non-bootstrap",
			})
	} else {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "MARKLOGIC_BOOTSTRAP_HOST",
			Value: fmt.Sprintf("%s-0.%s.%s.svc.%s", containerParams.Name, containerParams.Name, containerParams.Namespace, containerParams.ClusterDomain),
		}, corev1.EnvVar{
			Name:  "MARKLOGIC_CLUSTER_TYPE",
			Value: "bootstrap",
		})
	}

	if containerParams.IsDynamic {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "MARKLOGIC_DYNAMIC_HOST",
			Value: "true",
		})
	}

	if containerParams.Tls != nil && containerParams.Tls.EnableOnDefaultAppServers {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "MARKLOGIC_JOIN_TLS_ENABLED",
			Value: "true",
		}, corev1.EnvVar{
			Name:  "MARKLOGIC_JOIN_CACERT_FILE",
			Value: "marklogic-certs/cacert.pem",
		})
	} else {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "MARKLOGIC_JOIN_TLS_ENABLED",
			Value: "false",
		})
	}

	return envVars
}

func getFluentBitEnvironmentVariables() []corev1.EnvVar {

	envVars := []corev1.EnvVar{}
	envVars = append(envVars,
		corev1.EnvVar{
			Name:      "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}},
		},
		corev1.EnvVar{
			Name:      "NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}},
		},
	)
	return envVars
}

func getVolumeMount(containerParams containerParameters) []corev1.VolumeMount {
	var VolumeMounts []corev1.VolumeMount

	VolumeMounts = append(VolumeMounts,
		corev1.VolumeMount{
			Name:      "datadir",
			MountPath: "/var/opt/MarkLogic",
		},
		corev1.VolumeMount{
			Name:      "helm-scripts",
			MountPath: "/tmp/helm-scripts",
		},
		corev1.VolumeMount{
			Name:      "mladmin-secrets",
			MountPath: "/run/secrets/ml-secrets",
			ReadOnly:  true,
		},
	)
	if containerParams.HugePages != nil && containerParams.HugePages.Enabled {
		VolumeMounts = append(VolumeMounts,
			corev1.VolumeMount{
				Name:      "huge-pages",
				MountPath: containerParams.HugePages.MountPath,
			},
		)
	}
	if containerParams.Tls != nil && containerParams.Tls.EnableOnDefaultAppServers {
		VolumeMounts = append(VolumeMounts,
			corev1.VolumeMount{
				Name:      "certs",
				MountPath: "/run/secrets/marklogic-certs/",
			})
	}
	if containerParams.AdditionalVolumeMounts != nil {
		VolumeMounts = append(VolumeMounts, *containerParams.AdditionalVolumeMounts...)
	}
	return VolumeMounts
}

func getFluentBitVolumeMount(containerParams containerParameters) []corev1.VolumeMount {
	var VolumeMountsFluentBit []corev1.VolumeMount
	markLogicLogsPath := "/var/opt/MarkLogic/Logs"
	logsMount := corev1.VolumeMount{
		Name:      "datadir",
		MountPath: markLogicLogsPath,
		SubPath:   "Logs",
	}

	if containerParams.AdditionalVolumeMounts != nil {
		for _, mount := range *containerParams.AdditionalVolumeMounts {
			if mount.MountPath == markLogicLogsPath {
				logsMount = mount
				break
			}
		}
	}

	VolumeMountsFluentBit = append(VolumeMountsFluentBit,
		logsMount,
		corev1.VolumeMount{
			Name:      "fluent-bit",
			MountPath: "/fluent-bit/etc/",
		},
	)
	return VolumeMountsFluentBit
}

func getLivenessProbe(probe marklogicv1.ContainerProbe) *corev1.Probe {
	return &corev1.Probe{
		InitialDelaySeconds: probe.InitialDelaySeconds,
		PeriodSeconds:       probe.PeriodSeconds,
		FailureThreshold:    probe.FailureThreshold,
		TimeoutSeconds:      probe.TimeoutSeconds,
		SuccessThreshold:    probe.SuccessThreshold,
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.IntOrString{
					Type:   intstr.Int,
					IntVal: 8001,
				},
			},
		},
	}
}

func getReadinessProbe(probe marklogicv1.ContainerProbe) *corev1.Probe {
	return &corev1.Probe{
		InitialDelaySeconds: probe.InitialDelaySeconds,
		PeriodSeconds:       probe.PeriodSeconds,
		FailureThreshold:    probe.FailureThreshold,
		TimeoutSeconds:      probe.TimeoutSeconds,
		SuccessThreshold:    probe.SuccessThreshold,
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{
					"/bin/bash",
					"-c",
					// Only pass if MarkLogic is healthy AND the Wrapper finished successfully
					// curl -f
					"test -f /tmp/marklogic_ready && curl -s -f http://localhost:7997/",
				},
			},
		},
	}
}

func getReadinessTCPProbe(probe marklogicv1.ContainerProbe) *corev1.Probe {
	return &corev1.Probe{
		InitialDelaySeconds: probe.InitialDelaySeconds,
		PeriodSeconds:       probe.PeriodSeconds,
		FailureThreshold:    probe.FailureThreshold,
		TimeoutSeconds:      probe.TimeoutSeconds,
		SuccessThreshold:    probe.SuccessThreshold,
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.IntOrString{
					Type:   intstr.Int,
					IntVal: 8001,
				},
			},
		},
	}
}

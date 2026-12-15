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

package v1

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// +kubebuilder:validation:XValidation:rule="!has(self.dynamic) || self.isDynamic == true", message="dynamic can only be set when isDynamic is true"
// +kubebuilder:validation:XValidation:rule="!self.isDynamic || self.image.matches('^.+:(latest.*|((1[2-9]|[2-9][0-9])[.][0-9]+[.][0-9]+.*))$')", message="dynamic hosts require image tag latest or MarkLogic major version 12+"
// MarklogicGroupSpec defines the desired state of MarklogicGroup
type MarklogicGroupSpec struct {
	// +kubebuilder:default:=1
	// +kubebuilder:validation:Minimum=0
	Replicas    *int32            `json:"replicas,omitempty"`
	Name        string            `json:"name,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	// +kubebuilder:default:="cluster.local"
	ClusterDomain string `json:"clusterDomain,omitempty"`
	// +kubebuilder:default:="progressofficial/marklogic-db:12.1.0-ubi9-rootless-2.3.1"
	// +kubebuilder:validation:MaxLength=256
	Image string `json:"image"`
	// +kubebuilder:default:="IfNotPresent"
	ImagePullPolicy    string                        `json:"imagePullPolicy,omitempty"`
	ImagePullSecrets   []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	Auth               *AdminAuth                    `json:"auth,omitempty"`
	ServiceAccountName string                        `json:"serviceAccountName,omitempty"`
	// +kubebuilder:default:=false
	AutomountServiceAccountToken  *bool                        `json:"automountServiceAccountToken,omitempty"`
	Persistence                   *Persistence                 `json:"persistence,omitempty"`
	Resources                     *corev1.ResourceRequirements `json:"resources,omitempty"`
	TerminationGracePeriodSeconds *int64                       `json:"terminationGracePeriodSeconds,omitempty"`
	// +kubebuilder:validation:Enum=OnDelete;RollingUpdate
	// +kubebuilder:default:="OnDelete"
	UpdateStrategy appsv1.StatefulSetUpdateStrategyType `json:"updateStrategy,omitempty"`
	NetworkPolicy  NetworkPolicy                        `json:"networkPolicy,omitempty"`
	// +kubebuilder:default:={fsGroup: 2, fsGroupChangePolicy: "OnRootMismatch"}
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	// +kubebuilder:default:={runAsUser: 1000, runAsNonRoot: true, allowPrivilegeEscalation: false}
	ContainerSecurityContext  *corev1.SecurityContext           `json:"securityContext,omitempty"`
	Affinity                  *corev1.Affinity                  `json:"affinity,omitempty"`
	NodeSelector              map[string]string                 `json:"nodeSelector,omitempty"`
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	PriorityClassName         string                            `json:"priorityClassName,omitempty"`
	// +kubebuilder:default:={enabled: false, mountPath: "/dev/hugepages"}
	HugePages *HugePages `json:"hugePages,omitempty"`
	// +kubebuilder:default:={enabled: true, initialDelaySeconds: 30, timeoutSeconds: 5, periodSeconds: 30, successThreshold: 1, failureThreshold: 3}
	LivenessProbe ContainerProbe `json:"livenessProbe,omitempty"`
	// +kubebuilder:default:={enabled: true, initialDelaySeconds: 10, timeoutSeconds: 5, periodSeconds: 30, successThreshold: 1, failureThreshold: 3}
	ReadinessProbe ContainerProbe `json:"readinessProbe,omitempty"`
	// +kubebuilder:default:={enabled: false, image: "fluent/fluent-bit:5.2.1", resources: {requests: {cpu: "100m", memory: "200Mi"}, limits: {cpu: "200m", memory: "500Mi"}}, files: {errorLogs: true, accessLogs: true, requestLogs: true}, outputs: "stdout"}
	LogCollection *LogCollection `json:"logCollection,omitempty"`
	// +kubebuilder:default:={name: "Default", enableXdqpSsl: true}
	GroupConfig *GroupConfig `json:"groupConfig,omitempty"`
	// +kubebuilder:default:=false
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="isDynamic is immutable after creation"
	IsDynamic bool `json:"isDynamic,omitempty"`
	// +optional
	Dynamic                        *DynamicGroupConfig             `json:"dynamic,omitempty"`
	License                        *License                        `json:"license,omitempty"`
	EnableConverters               bool                            `json:"enableConverters,omitempty"`
	BootstrapHost                  string                          `json:"bootstrapHost,omitempty"`
	DoNotDelete                    *bool                           `json:"doNotDelete,omitempty"`
	Service                        Service                         `json:"service,omitempty"`
	PathBasedRouting               bool                            `json:"pathBasedRouting,omitempty"`
	AdditionalVolumes              *[]corev1.Volume                `json:"additionalVolumes,omitempty"`
	AdditionalVolumeMounts         *[]corev1.VolumeMount           `json:"additionalVolumeMounts,omitempty"`
	AdditionalVolumeClaimTemplates *[]corev1.PersistentVolumeClaim `json:"additionalVolumeClaimTemplates,omitempty"`
	SecretName                     string                          `json:"secretName,omitempty"`
	Tls                            *Tls                            `json:"tls,omitempty"`
	Tolerations                    []corev1.Toleration             `json:"tolerations,omitempty"`
}

// InternalState defines the observed state of MarklogicGroup
type InternalState string

type VolumeResizePhase string

const (
	VolumeResizePhaseValidating               VolumeResizePhase = "Validating"
	VolumeResizePhaseResizingPVCs             VolumeResizePhase = "ResizingPVCs"
	VolumeResizePhaseWaitingForPVCResize      VolumeResizePhase = "WaitingForPVCResize"
	VolumeResizePhaseSynchronizingStatefulSet VolumeResizePhase = "SynchronizingStatefulSet"
	VolumeResizePhaseRestartingPods           VolumeResizePhase = "RestartingPods"
	VolumeResizePhaseWaitingForPodsReady      VolumeResizePhase = "WaitingForPodsReady"
	VolumeResizePhaseVerifyingResizeOutcome   VolumeResizePhase = "VerifyingResizeOutcome"
	VolumeResizePhaseCompleted                VolumeResizePhase = "Completed"
	VolumeResizePhaseStalled                  VolumeResizePhase = "Stalled"
	VolumeResizePhaseFailed                   VolumeResizePhase = "Failed"
)

type VolumeResizeReason string

const (
	VolumeResizeReasonResizeFailed               VolumeResizeReason = "ResizeFailed"
	VolumeResizeReasonPartialResizeFailure       VolumeResizeReason = "PartialResizeFailure"
	VolumeResizeReasonResizeRateLimited          VolumeResizeReason = "ResizeRateLimited"
	VolumeResizeReasonStorageQuotaExceeded       VolumeResizeReason = "StorageQuotaExceeded"
	VolumeResizeReasonResizeForbidden            VolumeResizeReason = "ResizeForbidden"
	VolumeResizeReasonInvalidResizeRequest       VolumeResizeReason = "InvalidResizeRequest"
	VolumeResizeReasonStorageClassNotExpandable  VolumeResizeReason = "StorageClassNotExpandable"
	VolumeResizeReasonShrinkNotSupported         VolumeResizeReason = "ShrinkNotSupported"
	VolumeResizeReasonPVCNotBound                VolumeResizeReason = "PVCNotBound"
	VolumeResizeReasonConcurrentResize           VolumeResizeReason = "ConcurrentResize"
	VolumeResizeReasonStatefulSetSyncFailed      VolumeResizeReason = "StatefulSetSyncFailed"
	VolumeResizeReasonPodRecoveryFailed          VolumeResizeReason = "PodRecoveryFailed"
	VolumeResizeReasonTemplateUpdateInterrupted  VolumeResizeReason = "TemplateUpdateInterrupted"
	VolumeResizeReasonMarkLogicHealthCheckFailed VolumeResizeReason = "MarkLogicHealthCheckFailed"
	VolumeResizeReasonPaused                     VolumeResizeReason = "Paused"
	VolumeResizeReasonMaxRetriesExceeded         VolumeResizeReason = "MaxRetriesExceeded"
	VolumeResizeReasonMaxOperationTimeExceeded   VolumeResizeReason = "MaxOperationTimeExceeded"
)

type PVCResizeState string

const (
	PVCResizeStatePending              PVCResizeState = "Pending"
	PVCResizeStateResizeSubmitted      PVCResizeState = "ResizeSubmitted"
	PVCResizeStateWaitingForCheckpoint PVCResizeState = "WaitingForCheckpoint"
	PVCResizeStateCheckpointed         PVCResizeState = "Checkpointed"
	PVCResizeStateRestartPending       PVCResizeState = "RestartPending"
	PVCResizeStateRestarted            PVCResizeState = "Restarted"
	PVCResizeStateFailed               PVCResizeState = "Failed"
)

type PVCResizeCheckpointType string

const (
	PVCResizeCheckpointTypeOnlineComplete  PVCResizeCheckpointType = "OnlineComplete"
	PVCResizeCheckpointTypeOfflinePending  PVCResizeCheckpointType = "OfflinePending"
	PVCResizeCheckpointTypeOfflineComplete PVCResizeCheckpointType = "OfflineComplete"
)

type PVCResizeStatus struct {
	Name             string `json:"name,omitempty"`
	PodName          string `json:"podName,omitempty"`
	RequestedSize    string `json:"requestedSize,omitempty"`
	ObservedCapacity string `json:"observedCapacity,omitempty"`
	// +kubebuilder:validation:Enum=Pending;ResizeSubmitted;WaitingForCheckpoint;Checkpointed;RestartPending;Restarted;Failed
	State PVCResizeState `json:"state,omitempty"`
	// +kubebuilder:validation:Enum=OnlineComplete;OfflinePending;OfflineComplete
	CheckpointType     PVCResizeCheckpointType `json:"checkpointType,omitempty"`
	RestartRequired    bool                    `json:"restartRequired,omitempty"`
	LastReason         string                  `json:"lastReason,omitempty"`
	LastMessage        string                  `json:"lastMessage,omitempty"`
	LastTransitionTime *metav1.Time            `json:"lastTransitionTime,omitempty"`
}

type FailedPVCStatus struct {
	Name    string `json:"name,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type VolumeResizeStatus struct {
	OperationID        string `json:"operationID,omitempty"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	// +kubebuilder:validation:Enum=Validating;ResizingPVCs;WaitingForPVCResize;SynchronizingStatefulSet;RestartingPods;WaitingForPodsReady;VerifyingResizeOutcome;Completed;Stalled;Failed
	Phase   VolumeResizePhase `json:"phase,omitempty"`
	Message string            `json:"message,omitempty"`
	// +kubebuilder:validation:Enum=ResizeFailed;PartialResizeFailure;ResizeRateLimited;StorageQuotaExceeded;ResizeForbidden;InvalidResizeRequest;StorageClassNotExpandable;ShrinkNotSupported;PVCNotBound;ConcurrentResize;StatefulSetSyncFailed;PodRecoveryFailed;TemplateUpdateInterrupted;MarkLogicHealthCheckFailed;Paused;MaxRetriesExceeded;MaxOperationTimeExceeded
	Reason                     VolumeResizeReason `json:"reason,omitempty"`
	CurrentSize                string             `json:"currentSize,omitempty"`
	TargetSize                 string             `json:"targetSize,omitempty"`
	DeferredTargetSize         string             `json:"deferredTargetSize,omitempty"`
	DeferredObservedGeneration int64              `json:"deferredObservedGeneration,omitempty"`
	// +kubebuilder:validation:Enum=parallel;sequential
	ResizeStrategy   VolumeResizeStrategy `json:"resizeStrategy,omitempty"`
	TotalPVCs        int32                `json:"totalPvcs,omitempty"`
	PVCsCheckpointed int32                `json:"pvcsCheckpointed,omitempty"`
	ActivePVC        string               `json:"activePVC,omitempty"`
	PVCStatuses      []PVCResizeStatus    `json:"pvcStatuses,omitempty"`
	FailedPVCs       []FailedPVCStatus    `json:"failedPVCs,omitempty"`
	// Internal crash-recovery workflow markers for resize reconciliation.
	Markers []string `json:"markers,omitempty"`
	// Last verified claim-template configuration of the StatefulSet orphan-deleted for template synchronization.
	StatefulSetRecovery *StatefulSetRecoveryStatus `json:"statefulSetRecovery,omitempty"`
	Warnings            []string                   `json:"warnings,omitempty"`
	RetryCount          int32                      `json:"retryCount,omitempty"`
	NextRetryTime       *metav1.Time               `json:"nextRetryTime,omitempty"`
	LastTransitionTime  *metav1.Time               `json:"lastTransitionTime,omitempty"`
	FirstStartedTime    *metav1.Time               `json:"firstStartedTime,omitempty"`
	CompletionTime      *metav1.Time               `json:"completionTime,omitempty"`
}

type StatefulSetRecoveryStatus struct {
	StatefulSetUID string                        `json:"statefulSetUID"`
	ClaimTemplates []RecoveryClaimTemplateStatus `json:"claimTemplates"`
}

type RecoveryClaimTemplateStatus struct {
	Name                      string  `json:"name"`
	VolumeAttributesClassName *string `json:"volumeAttributesClassName,omitempty"`
}

type VolumeAttributesClassState string

const (
	VolumeAttributesClassPending    VolumeAttributesClassState = "Pending"
	VolumeAttributesClassInProgress VolumeAttributesClassState = "InProgress"
	VolumeAttributesClassCompleted  VolumeAttributesClassState = "Completed"
	VolumeAttributesClassFailed     VolumeAttributesClassState = "Failed"
	VolumeAttributesClassStalled    VolumeAttributesClassState = "Stalled"
	VolumeAttributesClassUnknown    VolumeAttributesClassState = "Unknown"
)

type PVCVolumeAttributesClassStatus struct {
	Name               string  `json:"name"`
	UID                string  `json:"uid,omitempty"`
	TemplateName       string  `json:"templateName"`
	DesiredClassName   string  `json:"desiredClassName"`
	RequestedClassName *string `json:"requestedClassName,omitempty"`
	CurrentClassName   *string `json:"currentClassName,omitempty"`
	ModifyVolumeError  bool    `json:"modifyVolumeError,omitempty"`
	// +kubebuilder:validation:Enum=Pending;InProgress;Completed;Failed;Stalled;Unknown
	State            VolumeAttributesClassState `json:"state"`
	Reason           string                     `json:"reason"`
	Message          string                     `json:"message"`
	LastProgressTime metav1.Time                `json:"lastProgressTime"`
}

type GroupVolumeAttributesClassStatus struct {
	Name               string `json:"name"`
	ObservedGeneration int64  `json:"observedGeneration"`
	// +kubebuilder:validation:Enum=Pending;InProgress;Completed;Failed;Stalled;Unknown
	State   VolumeAttributesClassState `json:"state"`
	Reason  string                     `json:"reason"`
	Message string                     `json:"message"`
}

type VolumeAttributesClassStatus struct {
	ObservedGeneration int64 `json:"observedGeneration"`
	// +kubebuilder:validation:Enum=Pending;InProgress;Completed;Failed;Stalled;Unknown
	State   VolumeAttributesClassState         `json:"state"`
	Reason  string                             `json:"reason"`
	Message string                             `json:"message"`
	PVCs    []PVCVolumeAttributesClassStatus   `json:"pvcs,omitempty"`
	Groups  []GroupVolumeAttributesClassStatus `json:"groups,omitempty"`
}

type UnusedPVCStatus struct {
	Name                      string                            `json:"name"`
	UID                       string                            `json:"uid"`
	TemplateName              string                            `json:"templateName"`
	Phase                     corev1.PersistentVolumeClaimPhase `json:"phase,omitempty"`
	VolumeName                string                            `json:"volumeName,omitempty"`
	VolumeAttributesClassName *string                           `json:"volumeAttributesClassName,omitempty"`
	Reason                    string                            `json:"reason"`
	Message                   string                            `json:"message"`
	FirstObservedTime         metav1.Time                       `json:"firstObservedTime"`
}

type StorageOperationStatus struct {
	ID              string                                 `json:"id"`
	PVCName         string                                 `json:"pvcName"`
	PVCUID          string                                 `json:"pvcUID"`
	AdmissionTarget *VolumeAttributesClassAdmissionFailure `json:"admissionTarget,omitempty"`
}

type VolumeAttributesClassAdmissionFailure struct {
	PVCName          string `json:"pvcName"`
	PVCUID           string `json:"pvcUID"`
	TemplateName     string `json:"templateName"`
	DesiredClassName string `json:"desiredClassName"`
	// +kubebuilder:validation:MaxLength=64
	Fingerprint string `json:"fingerprint"`
}

type StorageStatus struct {
	Operation                              *StorageOperationStatus                 `json:"operation,omitempty"`
	VolumeAttributesClass                  *VolumeAttributesClassStatus            `json:"volumeAttributesClass,omitempty"`
	UnusedPVCs                             []UnusedPVCStatus                       `json:"unusedPVCs,omitempty"`
	VolumeAttributesClassAdmissionFailures []VolumeAttributesClassAdmissionFailure `json:"volumeAttributesClassAdmissionFailures,omitempty"`
}

// MarklogicGroupStatus defines the observed state of MarklogicGroup
type MarklogicGroupStatus struct {
	// Replicas is the owned StatefulSet's observed pod count, including pods held for draining.
	// +optional
	Replicas int32 `json:"replicas"`
	// Selector is the serialized label selector for this group's pods.
	Selector string `json:"selector,omitempty"`
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file
	Conditions         []metav1.Condition       `json:"conditions,omitempty"`
	Stage              string                   `json:"stage,omitempty"`
	MarkLogicPods      []corev1.ObjectReference `json:"active,omitempty"`
	VolumeResizeStatus *VolumeResizeStatus      `json:"volumeResizeStatus,omitempty"`
	Storage            *StorageStatus           `json:"storage,omitempty"`

	// +optional
	MarklogicGroupStatus InternalState `json:"markLogicGroupStatus,omitempty"`
	// +optional
	Dynamic *DynamicGroupStatus `json:"dynamic,omitempty"`
}

type DynamicGroupStatus struct {
	Phase               string              `json:"phase,omitempty"`
	Reason              string              `json:"reason,omitempty"`
	Message             string              `json:"message,omitempty"`
	LastTransitionTime  *metav1.Time        `json:"lastTransitionTime,omitempty"`
	BootstrapReady      bool                `json:"bootstrapReady,omitempty"`
	Configured          bool                `json:"configured,omitempty"`
	DynamicHostsEnabled bool                `json:"dynamicHostsEnabled,omitempty"`
	DesiredReplicas     int32               `json:"desiredReplicas,omitempty"`
	LocalReadyReplicas  int32               `json:"localReadyReplicas,omitempty"`
	ReadyReplicas       int32               `json:"readyReplicas,omitempty"`
	Hosts               []DynamicHostStatus `json:"hosts,omitempty"`
	Drain               *DynamicDrainStatus `json:"drain,omitempty"`
}

// DynamicDrainPhase is the phase of a planned scale-in, including legacy phases
// accepted during checkpoint migration.
// +kubebuilder:validation:Enum=Prepared;RemovingHost;Pending;DrainingHAProxy;WaitingForWork;RetiringHost;DeletingPod;Completed;Blocked;Cancelling;Cancelled
type DynamicDrainPhase string

const (
	DynamicDrainPhasePending         DynamicDrainPhase = "Pending"
	DynamicDrainPhaseDrainingHAProxy DynamicDrainPhase = "DrainingHAProxy"
	DynamicDrainPhaseWaitingForWork  DynamicDrainPhase = "WaitingForWork"
	DynamicDrainPhaseRetiringHost    DynamicDrainPhase = "RetiringHost"
	DynamicDrainPhaseDeletingPod     DynamicDrainPhase = "DeletingPod"
	DynamicDrainPhaseCompleted       DynamicDrainPhase = "Completed"
	DynamicDrainPhaseBlocked         DynamicDrainPhase = "Blocked"
	DynamicDrainPhaseCancelling      DynamicDrainPhase = "Cancelling"
	DynamicDrainPhaseCancelled       DynamicDrainPhase = "Cancelled"
)

// +kubebuilder:validation:Enum=Unknown;Verified;NotApplicable
type DynamicDrainObservationState string

const (
	DynamicDrainObservationUnknown       DynamicDrainObservationState = "Unknown"
	DynamicDrainObservationVerified      DynamicDrainObservationState = "Verified"
	DynamicDrainObservationNotApplicable DynamicDrainObservationState = "NotApplicable"
)

// DynamicDrainStatus records one retirement. Flat identity fields are retained
// for upgrading legacy checkpoints; new operations use Target and Checkpoint.
type DynamicDrainStatus struct {
	OperationID              string                        `json:"operationId,omitempty"`
	Attempt                  int32                         `json:"attempt,omitempty"`
	ObservedGeneration       int64                         `json:"observedGeneration,omitempty"`
	RequestedReplicas        int32                         `json:"requestedReplicas,omitempty"`
	HeldReplicas             int32                         `json:"heldReplicas,omitempty"`
	Target                   DynamicDrainTarget            `json:"target,omitempty"`
	Phase                    DynamicDrainPhase             `json:"phase"`
	ResumePhase              DynamicDrainPhase             `json:"resumePhase,omitempty"`
	Reason                   string                        `json:"reason,omitempty"`
	Message                  string                        `json:"message,omitempty"`
	TimeoutSeconds           int32                         `json:"timeoutSeconds,omitempty"`
	StartedAt                *metav1.Time                  `json:"startedAt,omitempty"`
	Deadline                 *metav1.Time                  `json:"deadline,omitempty"`
	LastTransitionTime       *metav1.Time                  `json:"lastTransitionTime,omitempty"`
	LastObservationTime      *metav1.Time                  `json:"lastObservationTime,omitempty"`
	NextRetryAt              *metav1.Time                  `json:"nextRetryAt,omitempty"`
	RetryCount               int32                         `json:"retryCount,omitempty"`
	HAProxy                  *DynamicDrainHAProxyStatus    `json:"haproxy,omitempty"`
	MarkLogic                *DynamicDrainMarkLogicStatus  `json:"marklogic,omitempty"`
	LastError                *DynamicDrainError            `json:"lastError,omitempty"`
	Checkpoint               *DynamicDrainRetirementRecord `json:"retirementCheckpoint,omitempty"`
	LastHandledRetryToken    string                        `json:"lastHandledRetryToken,omitempty"`
	TrafficRestoreAuthorized bool                          `json:"trafficRestoreAuthorized,omitempty"`
	// UnplannedTermination records degraded cleanup of an externally terminating target.
	// It does not assert that traffic or work drained successfully.
	UnplannedTermination bool         `json:"unplannedTermination,omitempty"`
	CompletedAt          *metav1.Time `json:"completedAt,omitempty"`
	PodName              string       `json:"podName,omitempty"`
	PodUID               types.UID    `json:"podUID,omitempty"`
	Hostname             string       `json:"hostname,omitempty"`
	HostID               string       `json:"hostId,omitempty"`
	GroupName            string       `json:"groupName,omitempty"`
	StatefulSetUID       types.UID    `json:"statefulSetUID,omitempty"`
	ClusterName          string       `json:"clusterName,omitempty"`
	ClusterUID           types.UID    `json:"clusterUID,omitempty"`
	// +kubebuilder:validation:Minimum=1
	FromReplicas int32       `json:"fromReplicas,omitempty"`
	PVCBacked    bool        `json:"pvcBacked,omitempty"`
	ObservedAt   metav1.Time `json:"observedAt,omitempty,omitzero"`
}

type DynamicDrainTarget struct {
	PodName        string `json:"podName,omitempty"`
	PodUID         string `json:"podUID,omitempty"`
	Ordinal        int32  `json:"ordinal,omitempty"`
	Hostname       string `json:"hostname,omitempty"`
	HostID         string `json:"hostId,omitempty"`
	StatefulSetUID string `json:"statefulSetUID,omitempty"`
	GroupUID       string `json:"groupUID,omitempty"`
	GroupName      string `json:"groupName,omitempty"`
	ClusterName    string `json:"clusterName,omitempty"`
	ClusterUID     string `json:"clusterUID,omitempty"`
	PVCBacked      bool   `json:"pvcBacked,omitempty"`
}

type DynamicDrainHAProxyStatus struct {
	State               DynamicDrainObservationState `json:"state,omitempty"`
	ConfigHash          string                       `json:"configHash,omitempty"`
	ServingPods         int32                        `json:"servingPods,omitempty"`
	ConfirmedPods       int32                        `json:"confirmedPods,omitempty"`
	OldWorkers          *int32                       `json:"oldWorkers,omitempty"`
	Message             string                       `json:"message,omitempty"`
	LastSuccessfulCheck *metav1.Time                 `json:"lastSuccessfulCheck,omitempty"`
}

type DynamicDrainMarkLogicStatus struct {
	State               DynamicDrainObservationState `json:"state,omitempty"`
	HostID              string                       `json:"hostId,omitempty"`
	ActiveRequests      *int64                       `json:"activeRequests,omitempty"`
	QueuedTasks         *int64                       `json:"queuedTasks,omitempty"`
	ExecutingTasks      *int64                       `json:"executingTasks,omitempty"`
	Message             string                       `json:"message,omitempty"`
	LastSuccessfulCheck *metav1.Time                 `json:"lastSuccessfulCheck,omitempty"`
}

type DynamicDrainError struct {
	Component string       `json:"component,omitempty"`
	Reason    string       `json:"reason,omitempty"`
	Message   string       `json:"message,omitempty"`
	Time      *metav1.Time `json:"time,omitempty"`
}

type DynamicDrainRetirementRecord struct {
	RemovalRequested      bool         `json:"removalRequested,omitempty"`
	DrainVerifiedAt       *metav1.Time `json:"drainVerifiedAt,omitempty"`
	MembershipAction      string       `json:"membershipAction,omitempty"`
	MembershipConfirmedAt *metav1.Time `json:"membershipConfirmedAt,omitempty"`
	ReplicasFrom          int32        `json:"replicasFrom,omitempty"`
	ReplicasTo            int32        `json:"replicasTo,omitempty"`
	AuthorizedAt          *metav1.Time `json:"authorizedAt,omitempty"`
}

type DynamicHostStatus struct {
	PodName string `json:"podName,omitempty"`
	// PodUID identifies the pod instance this entry was last recorded for, so a recreated pod
	// with the same name can be told apart.
	PodUID string `json:"podUID,omitempty"`
	// MemberPodUID identifies the pod instance whose MarkLogic host the recorded membership belongs
	// to. A same-named member seen for another pod instance is a leftover of the replaced pod. The
	// value "unknown-previous-instance" marks a leftover whose owner was never recorded (status
	// written by 1.3.x).
	MemberPodUID string       `json:"memberPodUID,omitempty"`
	Hostname     string       `json:"hostname,omitempty"`
	HostID       string       `json:"hostId,omitempty"`
	State        string       `json:"state,omitempty"`
	Message      string       `json:"message,omitempty"`
	Attempts     int32        `json:"attempts,omitempty"`
	LastUpdated  *metav1.Time `json:"lastUpdated,omitempty"`
	// RemovalAttempts counts dispatch attempts for the stale member identified by HostID,
	// regardless of the request outcome. It resets when that member is no longer listed.
	RemovalAttempts int32 `json:"removalAttempts,omitempty"`
	// PendingInit records a restart-recovery init whose outcome is unknown. It belongs to the pod
	// instance the init was sent to and is dropped when that pod is replaced.
	PendingInit *DynamicHostPendingInit `json:"pendingInit,omitempty"`
	// IdentityHistory preserves additional host IDs across unresolved EmptyDir replacements.
	// It is cleared when membership is confirmed.
	IdentityHistory *DynamicHostIdentityHistory `json:"identityHistory,omitempty"`
	// PVCCleanup binds one membership loss to the cleanup of this Pod's retained data.
	// A confirmed membership ends that recovery, even if the Job still exists.
	PVCCleanup *DynamicHostPVCCleanup `json:"pvcCleanup,omitempty"`
}

// DynamicHostPVCCleanup records the target before submission. Only the UID
// returned by that create authorizes a completed Job to advance recovery.
type DynamicHostPVCCleanup struct {
	StatefulSetUID string `json:"statefulSetUID"`
	ClaimUID       string `json:"claimUID"`
	VolumeName     string `json:"volumeName"`
	VolumeUID      string `json:"volumeUID"`
	JobUID         string `json:"jobUID,omitempty"`
	// Interrupted prevents a late completion from authorizing another recovery.
	Interrupted bool `json:"interrupted,omitempty"`
}

// DynamicHostIdentityHistory records exclusions, never permission to route traffic.
type DynamicHostIdentityHistory struct {
	// Observed maps each additional host ID to the only Pod UID that could have joined
	// with it, or an empty string if it predates the pending join.
	// +kubebuilder:validation:MaxProperties=16
	Observed map[string]string `json:"observed,omitempty"`
	// Exhausted stops automatic recovery if another identity cannot be recorded safely.
	Exhausted bool `json:"exhausted,omitempty"`
}

// DynamicHostPendingInit identifies an init request whose outcome is unknown.
type DynamicHostPendingInit struct {
	// PodUID is the pod instance the init request was sent to.
	PodUID string `json:"podUID"`
	// RecheckAfter is the earliest time the host may be treated as not joined if it is still absent.
	RecheckAfter metav1.Time `json:"recheckAfter"`
}

func (status *MarklogicGroupStatus) SetCondition(condition metav1.Condition) {
	conditions := status.Conditions
	exist := false
	for i := range status.Conditions {
		if status.Conditions[i].Type == condition.Type {
			status.Conditions[i] = condition
			exist = true
		}
	}

	if !exist {
		conditions = append(conditions, condition)
	}

	status.Conditions = conditions
}

func (group *MarklogicGroup) SetCondition(condition metav1.Condition) {
	(&group.Status).SetCondition(condition)
}

func (status *MarklogicGroupStatus) GetConditionStatus(conditionType string) metav1.ConditionStatus {
	for _, condition := range status.Conditions {
		if condition.Type == conditionType {
			return condition.Status
		}
	}
	return metav1.ConditionUnknown
}

type GroupConfig struct {
	// +kubebuilder:default:="Default"
	Name string `json:"name,omitempty"`
	// +kubebuilder:default:=true
	// +optional
	EnableXdqpSsl *bool `json:"enableXdqpSsl,omitempty"`
}

type License struct {
	Key      string `json:"key,omitempty"`
	Licensee string `json:"licensee,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
//+kubebuilder:subresource:status
//+kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector

// MarklogicGroup is the Schema for the marklogicgroup API
type MarklogicGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MarklogicGroupSpec   `json:"spec,omitempty"`
	Status MarklogicGroupStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// MarklogicGroupList contains a list of MarklogicGroup
type MarklogicGroupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MarklogicGroup `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MarklogicGroup{}, &MarklogicGroupList{})
}

type MarkLogicConditionType string

// Observed State for MarkLogic Server
const (
	GroupReady         MarkLogicConditionType = "Ready"
	ServerInitialized  MarkLogicConditionType = "Initialized"
	ServerStopped      MarkLogicConditionType = "Stopped"
	ServerResuming     MarkLogicConditionType = "Resuming"
	ServerDecommission MarkLogicConditionType = "Decommission"
	ServerUpdating     MarkLogicConditionType = "Updating"
)

// Internal State for MarkLogic Server
const (
	StateStarting    InternalState = "Starting"
	StateConfiguring InternalState = "Configuring"
	StateReady       InternalState = "Ready"
	StateFailed      InternalState = "Failed"
)

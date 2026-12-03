// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package v1

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type ContainerProbe struct {
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:Minimum=0
	InitialDelaySeconds int32 `json:"initialDelaySeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	PeriodSeconds int32 `json:"periodSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	SuccessThreshold int32 `json:"successThreshold,omitempty"`
	// +kubebuilder:validation:Minimum=0
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
}

// VolumeResizeStrategy defines how PVC resize requests are submitted.
type VolumeResizeStrategy string

const (
	VolumeResizeStrategyParallel   VolumeResizeStrategy = "parallel"
	VolumeResizeStrategySequential VolumeResizeStrategy = "sequential"
)

type DynamicGroupConfig struct {
	// Autoscaling delegates replica ownership to an external autoscaler.
	// +optional
	Autoscaling *DynamicAutoscalingConfig `json:"autoscaling,omitempty"`
	// +kubebuilder:default:="PT15M"
	// +kubebuilder:validation:Pattern="^$|^P(?:[0-9]+Y)?(?:[0-9]+M)?(?:[0-9]+W)?(?:[0-9]+D)?(?:T(?:[0-9]+H)?(?:[0-9]+M)?(?:[0-9]+(?:\\.[0-9]+)?S)?)?$"
	// +kubebuilder:validation:XValidation:rule="self == '' || (self != 'P' && self != 'PT')",message="tokenDuration must include at least one ISO-8601 duration component"
	TokenDuration string `json:"tokenDuration,omitempty"`
	// DrainTimeoutSeconds bounds how long one planned scale-in operation may wait for its dynamic host
	// to drain. A timeout blocks the operation; it never authorizes pod deletion.
	// The value is captured when an operation attempt starts.
	// +kubebuilder:default:=300
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=86400
	// +optional
	DrainTimeoutSeconds *int32 `json:"drainTimeoutSeconds,omitempty"`
	// DrainPollIntervalSeconds is the interval between drain observations while work is still running.
	// Transient failures back off exponentially from this interval up to 30 seconds.
	// +kubebuilder:default:=5
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=60
	// +optional
	DrainPollIntervalSeconds *int32 `json:"drainPollIntervalSeconds,omitempty"`
}

type DynamicAutoscalingConfig struct {
	// Enabled preserves externally managed child replicas during parent reconciliation.
	// +kubebuilder:default:=false
	Enabled bool `json:"enabled,omitempty"`
}

// Storage is the inteface to add pvc and pv support in marklogic
type Persistence struct {
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:Required
	Size string `json:"size,omitempty"`
	// +kubebuilder:validation:Enum=parallel;sequential
	// +kubebuilder:default:=parallel
	ResizeStrategy   VolumeResizeStrategy `json:"resizeStrategy,omitempty"`
	StorageClassName string               `json:"storageClassName,omitempty"`
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	VolumeAttributesClassName *string `json:"volumeAttributesClassName,omitempty"`
	// +kubebuilder:default:={ReadWriteOnce}
	AccessModes []corev1.PersistentVolumeAccessMode `json:"accessModes,omitempty"`
	Annotations map[string]string                   `json:"annotations,omitempty"`
}

type HugePages struct {
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:default:="/dev/hugepages"
	MountPath string `json:"mountPath,omitempty"`
}

type Service struct {
	// +kubebuilder:default:= ClusterIP
	Type            corev1.ServiceType   `json:"type,omitempty"`
	AdditionalPorts []corev1.ServicePort `json:"additionalPorts,omitempty"`
	Annotations     map[string]string    `json:"annotations,omitempty"`
}

type VolumeMountWrapper struct {
	Volume    []corev1.Volume      `json:"volume,omitempty"`
	MountPath []corev1.VolumeMount `json:"mountPath,omitempty"`
}

type AdminAuth struct {
	SecretName     *string `json:"secretName,omitempty"`
	AdminUsername  *string `json:"adminUsername,omitempty"`
	AdminPassword  *string `json:"adminPassword,omitempty"`
	WalletPassword *string `json:"walletPassword,omitempty"`
}

type LogCollection struct {
	// +kubebuilder:default:=false
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:default:="fluent/fluent-bit:5.1.3"
	Image            string                        `json:"image,omitempty"`
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	SecurityContext  *corev1.SecurityContext       `json:"securityContext,omitempty"`
	// +kubebuilder:default:={"requests":{"cpu":"100m","memory":"200Mi"},"limits":{"cpu":"200m","memory":"500Mi"}}
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	Env       []corev1.EnvVar              `json:"env,omitempty"`
	// +kubebuilder:default:={errorLogs: true, accessLogs: true, requestLogs: true, crashLogs: true, auditLogs: true}
	Files   LogFilesConfig `json:"files,omitempty"`
	Outputs string         `json:"outputs,omitempty"`
	Filters string         `json:"filters,omitempty"`
	Inputs  string         `json:"inputs,omitempty"`
	Parsers string         `json:"parsers,omitempty"`
}

type LogFilesConfig struct {
	ErrorLogs   bool `json:"errorLogs,omitempty"`
	AccessLogs  bool `json:"accessLogs,omitempty"`
	RequestLogs bool `json:"requestLogs,omitempty"`
	CrashLogs   bool `json:"crashLogs,omitempty"`
	AuditLogs   bool `json:"auditLogs,omitempty"`
}

type NetworkPolicy struct {
	Enabled     bool                                    `json:"enabled,omitempty"`
	PolicyTypes []networkingv1.PolicyType               `json:"policyTypes,omitempty"`
	PodSelector metav1.LabelSelector                    `json:"podSelector,omitempty"`
	Ingress     []networkingv1.NetworkPolicyIngressRule `json:"ingress,omitempty"`
	Egress      []networkingv1.NetworkPolicyEgressRule  `json:"egress,omitempty"`
}
type HAProxy struct {
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:default:="haproxytech/haproxy:alpine-3.4.7"
	Image                    string                        `json:"image,omitempty"`
	ImagePullSecrets         []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	PodSecurityContext       *corev1.PodSecurityContext    `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext       `json:"securityContext,omitempty"`
	// +kubebuilder:default:=1
	ReplicaCount int32 `json:"replicas,omitempty"`
	// +kubebuilder:default:=80
	FrontendPort int32        `json:"frontendPort,omitempty"`
	AppServers   []AppServers `json:"appServers,omitempty"`
	// +kubebuilder:default:=false
	PathBasedRouting *bool               `json:"pathBasedRouting,omitempty"`
	Service          *corev1.ServiceType `json:"service,omitempty"`
	TcpPorts         *Tcpports           `json:"tcpPorts,omitempty"`
	// +kubebuilder:default:={client: 600, connect: 600, server: 600}
	Timeout Timeout `json:"timeout,omitempty"`
	// +kubebuilder:default:={enabled: false, secretName: "", certFileName: ""}
	Tls *TlsForHAProxy `json:"tls,omitempty"`
	// +kubebuilder:default:={enabled: false, port: 1024, auth: {enabled: false, username: "", password: ""}}
	Stats        Stats                       `json:"stats,omitempty"`
	Resources    corev1.ResourceRequirements `json:"resources,omitempty"`
	Affinity     *corev1.Affinity            `json:"affinity,omitempty"`
	NodeSelector map[string]string           `json:"nodeSelector,omitempty"`
	Tolerations  []corev1.Toleration         `json:"tolerations,omitempty"`
	Ingress      Ingress                     `json:"ingress,omitempty"`
}

// HAProxyGroup represents group-level HAProxy configuration that can override cluster settings
type HAProxyGroup struct {
	Enabled          bool         `json:"enabled,omitempty"`
	AppServers       []AppServers `json:"appServers,omitempty"`
	PathBasedRouting *bool        `json:"pathBasedRouting,omitempty"`
	TcpPorts         *Tcpports    `json:"tcpPorts,omitempty"`
}

type AppServers struct {
	Name       string `json:"name,omitempty"`
	Type       string `json:"type,omitempty"`
	Port       int32  `json:"port,omitempty"`
	TargetPort int32  `json:"targetPort,omitempty"`
	Path       string `json:"path,omitempty"`
}

type Stats struct {
	Enabled bool      `json:"enabled,omitempty"`
	Port    int32     `json:"port,omitempty"`
	Auth    StatsAuth `json:"auth,omitempty"`
}

type StatsAuth struct {
	Enabled  bool   `json:"enabled,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

type Tcpports struct {
	Enabled bool      `json:"enabled,omitempty"`
	Ports   []TcpPort `json:"ports,omitempty"`
}

type TcpPort struct {
	Port       int32  `json:"port,omitempty"`
	TargetPort int32  `json:"targetPort,omitempty"`
	Name       string `json:"name,omitempty"`
	Type       string `json:"type,omitempty"`
}

type Timeout struct {
	Client  int32 `json:"client,omitempty"`
	Connect int32 `json:"connect,omitempty"`
	Server  int32 `json:"server,omitempty"`
}

type TlsForHAProxy struct {
	Enabled      bool   `json:"enabled,omitempty"`
	SecretName   string `json:"secretName,omitempty"`
	CertFileName string `json:"certFileName,omitempty"`
}

type Ingress struct {
	// +kubebuilder:default:=false
	Enabled          bool                       `json:"enabled,omitempty"`
	IngressClassName string                     `json:"ingressClassName,omitempty"`
	Labels           map[string]string          `json:"labels,omitempty"`
	Annotations      map[string]string          `json:"annotations,omitempty"`
	Host             string                     `json:"host,omitempty"`
	TLS              []networkingv1.IngressTLS  `json:"tls,omitempty"`
	AdditionalHosts  []networkingv1.IngressRule `json:"additionalHosts,omitempty"`
}

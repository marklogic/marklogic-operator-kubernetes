// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"
	"maps"
	"slices"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

// generateHAProxyData generates the HAProxy Config Data
func generateHAProxyConfigMapData(ctx context.Context, cr *marklogicv1.MarklogicCluster) map[string]string {
	return generateHAProxyConfigMapDataExcluding(ctx, cr, map[string]map[int]bool{})
}

func generateHAProxyConfigMapDataExcluding(ctx context.Context, cr *marklogicv1.MarklogicCluster, excluded map[string]map[int]bool) map[string]string {
	var result string
	// HAProxy Config Data
	haProxyData := make(map[string]string)
	haProxyData["haproxy.cfg"] = `
global
  log stdout format raw local0
  maxconn 1024
`
	haProxyData["haproxy.cfg"] += "  stats socket " + haproxyreload.RuntimeDir + "/worker.sock mode 600 level admin expose-fd listeners\n"
	haProxyData["haproxy.cfg"] += "  server-state-file " + haproxyreload.RuntimeDir + "/" + haproxyreload.ServerStateFile + "\n"
	baseConfig := `
defaults
  log global
  load-server-state-from-file global
  option forwardfor
  timeout client {{ $.ClientTimeout}}s
  timeout connect {{ $.ConnectTimeout}}s
  timeout server {{ $.ServerTimeout}}s

resolvers dns
  # add nameserver from /etc/resolv.conf
  parse-resolv-conf

  hold valid    10s

  # Maximum size of a DNS answer allowed, in bytes
  accepted_payload_size 8192

  # How long to "hold" a backend server's up/down status depending on the name resolution status.
  # For example, if an NXDOMAIN response is returned, keep the backend server in its current state (up) for
  # at least another 30 seconds before marking it as down due to DNS not having a record for it.
  hold valid    10s
  hold other    30s
  hold refused  30s
  hold nx       30s
  hold timeout  30s
  hold obsolete 30s

  # How many times to retry a query
  resolve_retries 3

  # How long to wait between retries when no valid response has been received
  timeout retry 5s

  # How long to wait for a successful resolution
  timeout resolve 5s
`
	data := map[string]interface{}{
		"ClientTimeout":  cr.Spec.HAProxy.Timeout.Client,
		"ConnectTimeout": cr.Spec.HAProxy.Timeout.Connect,
		"ServerTimeout":  cr.Spec.HAProxy.Timeout.Server,
	}
	result += parseTemplateToString(baseConfig, data) + "\n"
	haProxyData["haproxy.cfg"] += result + "\n"

	haproxyConfig := generateHAProxyConfig(ctx, cr)
	haproxyConfig.Excluded = excluded

	haProxyData["haproxy.cfg"] += generateFrontendConfig(cr, haproxyConfig) + "\n"
	haProxyData["haproxy.cfg"] += generateBackendConfig(cr, haproxyConfig) + "\n"

	if cr.Spec.HAProxy.Stats.Enabled {
		haProxyData["haproxy.cfg"] += generateStatsConfig(cr)
	}

	haProxyData["haproxy.cfg"] += generateTcpConfig(cr, haproxyConfig) + "\n"

	return haProxyData
}

// haproxyContainerResources applies spec.haproxy.resources; without requests or limits the
// HAProxy container keeps the default 250m CPU / 128Mi memory requests.
func haproxyContainerResources(spec corev1.ResourceRequirements) corev1.ResourceRequirements {
	if len(spec.Requests) == 0 && len(spec.Limits) == 0 {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("128Mi"),
		}}
	}
	return corev1.ResourceRequirements{Requests: spec.Requests.DeepCopy(), Limits: spec.Limits.DeepCopy()}
}

func (cc *ClusterContext) createHAProxyDeploymentDef(meta metav1.ObjectMeta) *appsv1.Deployment {
	cr := cc.MarklogicCluster
	selectorLabels := getHAProxySelectorLabels(cr.GetObjectMeta().GetName())
	ownerDef := marklogicClusterAsOwner(cr)
	defaultMode := int32(420)
	deploymentDef := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "marklogic-haproxy",
			Namespace: cc.Request.Namespace,
			Labels:    meta.Labels,
			// The Deployment annotator mutates this map in place.
			Annotations: maps.Clone(meta.Annotations),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &cr.Spec.HAProxy.ReplicaCount,
			Selector: &metav1.LabelSelector{
				MatchLabels: selectorLabels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: meta.Labels,
				},
				Spec: corev1.PodSpec{
					SecurityContext: getHAProxyPodSecurityContextOrDefault(cr.Spec.HAProxy.PodSecurityContext),
					Containers: []corev1.Container{
						{
							Name:            "haproxy",
							Image:           cr.Spec.HAProxy.Image,
							SecurityContext: getHAProxyContainerSecurityContextOrDefault(cr.Spec.HAProxy.ContainerSecurityContext),
							Resources:       haproxyContainerResources(cr.Spec.HAProxy.Resources),
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "haproxy-config",
									MountPath: "/usr/local/etc/haproxy/haproxy.cfg",
									SubPath:   "haproxy.cfg",
								},
							},
						},
					},
					ImagePullSecrets: cr.Spec.HAProxy.ImagePullSecrets,
					Volumes: []corev1.Volume{
						{
							Name: "haproxy-config",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "marklogic-haproxy",
									},
									DefaultMode: &defaultMode,
								},
							},
						},
					},
				},
			},
		},
	}
	if cr.Spec.HAProxy.Affinity != nil {
		deploymentDef.Spec.Template.Spec.Affinity = cr.Spec.HAProxy.Affinity
	}
	if cr.Spec.HAProxy.NodeSelector != nil {
		deploymentDef.Spec.Template.Spec.NodeSelector = cr.Spec.HAProxy.NodeSelector
	}
	if cr.Spec.HAProxy.Tls != nil && cr.Spec.HAProxy.Tls.Enabled && cr.Spec.HAProxy.Tls.SecretName != "" {
		deploymentDef.Spec.Template.Spec.Volumes = append(deploymentDef.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: "ssl-certificate",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: cr.Spec.HAProxy.Tls.SecretName,
					Items: []corev1.KeyToPath{{
						Key:  cr.Spec.HAProxy.Tls.CertFileName,
						Path: cr.Spec.HAProxy.Tls.SecretName + "/" + cr.Spec.HAProxy.Tls.CertFileName,
					}},
				},
			},
		})
		deploymentDef.Spec.Template.Spec.Containers[0].VolumeMounts = append(
			deploymentDef.Spec.Template.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{
				Name:      "ssl-certificate",
				MountPath: "/usr/local/etc/ssl",
				ReadOnly:  true,
			},
		)
	}
	if cr.Spec.HAProxy.Tolerations != nil && len(cr.Spec.HAProxy.Tolerations) > 0 {
		deploymentDef.Spec.Template.Spec.Tolerations = cr.Spec.HAProxy.Tolerations
	}
	AddOwnerRefToObject(deploymentDef, ownerDef)
	return deploymentDef
}

// The Service targets HAProxy's bind ports. Only HAProxy uses the app server
// and TCP targetPorts when opening connections to MarkLogic.
func haproxyServicePorts(proxy *marklogicv1.HAProxy, config *HAProxyConfig) ([]corev1.ServicePort, error) {
	if config.pathError != nil {
		return nil, config.pathError
	}
	if len(config.BackendConfigMap) == 0 && len(config.TCPConfigMap) == 0 && !proxy.Stats.Enabled {
		return nil, fmt.Errorf("spec.haproxy has no enabled listeners")
	}
	var ports []corev1.ServicePort
	usedNames := map[string]bool{}
	add := func(name string, port int32) {
		if usedNames[name] || len(validation.IsDNS1123Label(name)) != 0 ||
			(name == "stats" && proxy.Stats.Enabled && port != proxy.Stats.Port) ||
			(name == "frontend" && config.IsPathBased && port != proxy.FrontendPort) {
			name = ""
		}
		usedNames[name] = true
		ports = append(ports, corev1.ServicePort{
			Name: name, Port: port, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(port),
		})
	}
	// Keep the order and names of cluster ports that are still listening.
	// The first port is also used for Kubernetes' SERVICE_PORT env variable.
	frontends := maps.Clone(config.FrontEndConfigMap)
	clusterPath := config.IsPathBased && proxy.PathBasedRouting != nil && *proxy.PathBasedRouting
	if clusterPath {
		add("frontend", proxy.FrontendPort)
	} else {
		for _, app := range proxy.AppServers {
			key := listenerKey(app.Port, app.TargetPort)
			if _, present := frontends[key]; present {
				add(app.Name, app.Port)
				delete(frontends, key)
			}
		}
	}
	if proxy.Stats.Enabled {
		add("stats", proxy.Stats.Port)
	}
	if config.IsPathBased && !clusterPath {
		add("frontend", proxy.FrontendPort)
	}
	// Groups sharing a listener have one frontend/listen section. Each one
	// needs only a single Service port, regardless of the number of backends.
	for _, key := range slices.Sorted(maps.Keys(frontends)) {
		frontend := frontends[key]
		add(frontend.PortName, int32(frontend.Port))
	}
	for _, key := range slices.Sorted(maps.Keys(config.TCPConfigMap)) {
		listener := config.TCPConfigMap[key][0]
		add(listener.PortName, int32(listener.Port))
	}
	bound := map[int32]bool{}
	for i := range ports {
		p := &ports[i]
		if p.Port < 1 || p.Port > 65535 || bound[p.Port] {
			return nil, fmt.Errorf("spec.haproxy has an invalid or conflicting listener on port %d", p.Port)
		}
		bound[p.Port] = true
		// Reserve valid user names before assigning names to anonymous,
		// invalid or duplicate entries. Multi-port Services require unique names.
		if p.Name == "" {
			p.Name = fmt.Sprintf("port-%d", p.Port)
			for suffix := 2; usedNames[p.Name]; suffix++ {
				p.Name = fmt.Sprintf("port-%d-%d", p.Port, suffix)
			}
			usedNames[p.Name] = true
		}
	}
	return ports, nil
}

func (cc *ClusterContext) generateHaproxyServiceDef(meta metav1.ObjectMeta) (*corev1.Service, error) {
	cr := cc.MarklogicCluster
	servicePort, err := haproxyServicePorts(cr.Spec.HAProxy, generateHAProxyConfig(cc.Ctx, cr))
	if err != nil {
		return nil, err
	}
	selectorLabels := getHAProxySelectorLabels(cr.GetObjectMeta().GetName())
	serviceDef := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "marklogic-haproxy",
			Namespace:   cc.Request.Namespace,
			Labels:      meta.Labels,
			Annotations: meta.Annotations,
		},
		Spec: corev1.ServiceSpec{
			Selector: selectorLabels,
			Ports:    servicePort,
			Type:     corev1.ServiceTypeClusterIP,
		},
	}
	return serviceDef, nil
}

func generateHAProxyConfigMap(objectMeta metav1.ObjectMeta, owner metav1.OwnerReference, data map[string]string) *corev1.ConfigMap {

	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:        objectMeta.Name,
			Namespace:   objectMeta.Namespace,
			Labels:      objectMeta.Labels,
			Annotations: objectMeta.Annotations,
			OwnerReferences: []metav1.OwnerReference{
				owner,
			},
		},
		Data: data,
	}
}

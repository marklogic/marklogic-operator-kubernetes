// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"
	"maps"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
)

// A path differing only by a trailing slash can fill a missing listener.
// It must not redirect an existing direct rule onto the shared frontend.
func (config *HAProxyConfig) ingressPort(proxy *marklogicv1.HAProxy, app marklogicv1.AppServers) (int32, bool) {
	_, direct := config.FrontEndConfigMap[listenerKey(app.Port, app.TargetPort)]
	preferPath := proxy.PathBasedRouting != nil && *proxy.PathBasedRouting
	if config.IsPathBased && config.pathTargets[routePrefix(app.Path)] == appTargetPort(app) &&
		(!direct || preferPath && config.pathGroups[app.Path] != nil) {
		return proxy.FrontendPort, true
	}
	return app.Port, direct
}

type sharedHostPaths struct {
	prefixes map[string]bool
	exact    []string
}

// A declaration on one host does not publish a path on other hosts.
// Only rules forwarding to the shared listener can reach its backends.
func (config *HAProxyConfig) sharedIngressPaths(proxy *marklogicv1.HAProxy) map[string]*sharedHostPaths {
	// Disabling Ingress management leaves the existing object in place.
	// It must not change which backend handles the same request.
	if !config.IsPathBased {
		return nil
	}
	hosts := make(map[string]*sharedHostPaths)
	add := func(host, path string, kind networkingv1.PathType) {
		if hosts[host] == nil {
			hosts[host] = &sharedHostPaths{prefixes: make(map[string]bool)}
		}
		switch kind {
		case networkingv1.PathTypePrefix:
			hosts[host].prefixes[routePrefix(path)] = true
		case networkingv1.PathTypeExact:
			hosts[host].exact = append(hosts[host].exact, path)
		}
	}
	for _, app := range proxy.AppServers {
		if port, ok := config.ingressPort(proxy, app); ok && port == proxy.FrontendPort {
			add(proxy.Ingress.Host, app.Path, networkingv1.PathTypePrefix)
		}
	}
	for _, rule := range proxy.Ingress.AdditionalHosts {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			svc := path.Backend.Service
			if path.PathType != nil && svc != nil && svc.Name == "marklogic-haproxy" &&
				(svc.Port.Name == "frontend" || svc.Port.Number == proxy.FrontendPort) {
				add(rule.Host, path.Path, *path.PathType)
			}
		}
	}
	return hosts
}

func withinRoutePrefix(path, prefix string) bool {
	return path == prefix || prefix == "/" || strings.HasPrefix(path, prefix+"/")
}

func (config *HAProxyConfig) backendPath(path string, published map[string]*sharedHostPaths) string {
	prefix := routePrefix(path)
	if prefix == path {
		return prefix
	}
	// Paths with the same target port can still serve different groups.
	// Merge aliases only if they already have the same backend pool.
	if groups := config.pathGroups[prefix]; groups != nil && !maps.Equal(groups, config.pathGroups[path]) {
		return path
	}
	// A deeper rule can only lose an existing backend to this prefix
	// if a parent already served its URL. A literal trailing slash
	// (including the old root match) did not serve ordinary descendants.
	parent := false
	for other := range config.pathGroups {
		if !strings.HasSuffix(other, "/") && strings.HasPrefix(prefix, other+"/") {
			parent = true
			break
		}
	}
	// HAProxy selects by path on a single shared frontend. An explicit
	// child on one host cannot expand an implicit route on another.
	explicit := false
	for _, host := range published {
		if host.prefixes[prefix] {
			explicit = true
			continue
		}
		for p := range host.prefixes {
			if withinRoutePrefix(prefix, p) || parent && withinRoutePrefix(p, prefix) {
				return path
			}
		}
		for _, p := range host.exact {
			if parent && withinRoutePrefix(p, prefix) {
				return path
			}
		}
	}
	// The frontend can also be reached through a retained Ingress or
	// directly. Preserve an unlisted child over an existing parent.
	if parent && !explicit {
		return path
	}
	return prefix
}

// Cluster apps determine which Ingress rules are generated. On a shared
// listener a Prefix can also match more specific group paths.
func ingressRules(proxy *marklogicv1.HAProxy, config *HAProxyConfig) ([]networkingv1.IngressRule, error) {
	if config.pathError != nil {
		return nil, config.pathError
	}
	pathType := networkingv1.PathTypePrefix
	var ingressRules []networkingv1.IngressRule
	published := make(map[string]int32)
	for i, appServer := range proxy.AppServers {
		if appServer.Path == "" {
			return nil, fmt.Errorf("spec.haproxy.appServers[%d].path is required for Prefix ingress routing", i)
		}
		prefix := routePrefix(appServer.Path)
		port, ok := config.ingressPort(proxy, appServer)
		if !ok {
			return nil, fmt.Errorf("spec.haproxy.appServers[%d] has no matching HTTP listener for Ingress path %q, port %d and targetPort %d", i, appServer.Path, appServer.Port, appTargetPort(appServer))
		}
		if previous, exists := published[prefix]; exists {
			if previous != port {
				return nil, fmt.Errorf("spec.haproxy.appServers[%d] repeats Ingress path %q on conflicting ports %d and %d", i, prefix, previous, port)
			}
			continue
		}
		published[prefix] = port
		ingressRules = append(ingressRules, networkingv1.IngressRule{
			Host: proxy.Ingress.Host,
			IngressRuleValue: networkingv1.IngressRuleValue{
				HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{
						{Path: prefix,
							PathType: &pathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: "marklogic-haproxy",
									Port: networkingv1.ServiceBackendPort{
										Number: port,
									},
								},
							},
						},
					},
				},
			},
		})
	}
	for i, rule := range proxy.Ingress.AdditionalHosts {
		if rule.Host == proxy.Ingress.Host && rule.HTTP != nil {
			for _, path := range rule.HTTP.Paths {
				if path.PathType == nil || *path.PathType != pathType {
					continue
				}
				port, found := published[routePrefix(path.Path)]
				if !found {
					continue
				}
				if !matchesGeneratedBackend(path.Backend.Service, port, proxy, config) {
					return nil, fmt.Errorf("spec.haproxy.ingress.additionalHosts[%d] conflicts with generated Ingress path %q", i, path.Path)
				}
			}
		}
		ingressRules = append(ingressRules, rule)
	}
	if len(ingressRules) == 0 {
		return nil, fmt.Errorf("spec.haproxy.ingress requires an appServer or additionalHosts rule")
	}
	return ingressRules, nil
}

func matchesGeneratedBackend(svc *networkingv1.IngressServiceBackend, port int32, proxy *marklogicv1.HAProxy, config *HAProxyConfig) bool {
	if svc == nil || svc.Name != "marklogic-haproxy" {
		return false
	}
	if svc.Port.Name == "" {
		return svc.Port.Number == port
	}
	ports, err := haproxyServicePorts(proxy, config)
	if err != nil {
		return false
	}
	for _, p := range ports {
		if p.Name == svc.Port.Name {
			return p.Port == port
		}
	}
	return false
}

func generateIngressDef(ingressMeta metav1.ObjectMeta, ownerRef metav1.OwnerReference, cr *marklogicv1.MarklogicCluster) (*networkingv1.Ingress, error) {
	rules, err := ingressRules(cr.Spec.HAProxy, effectiveHAProxyListeners(cr))
	if err != nil {
		return nil, err
	}
	ingressSpec := networkingv1.IngressSpec{
		Rules: rules,
	}
	if cr.Spec.HAProxy.Ingress.IngressClassName != "" {
		ingressSpec.IngressClassName = &cr.Spec.HAProxy.Ingress.IngressClassName
	}
	if cr.Spec.HAProxy.Ingress.TLS != nil {
		ingressSpec.TLS = cr.Spec.HAProxy.Ingress.TLS
	}
	ingressDef := &networkingv1.Ingress{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Ingress",
			APIVersion: networkingv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: ingressMeta,
		Spec:       ingressSpec,
	}
	ingressDef.SetOwnerReferences(append(ingressDef.GetOwnerReferences(), ownerRef))
	return ingressDef, nil
}

func (cc *ClusterContext) getIngress(namespace string, ingressName string) (*networkingv1.Ingress, error) {
	logger := cc.ReqLogger

	var ingress = &networkingv1.Ingress{}
	err := cc.Client.Get(cc.Ctx, types.NamespacedName{Name: ingressName, Namespace: namespace}, ingress)
	if err != nil {
		logger.Info("MarkLogic Ingress get action failed")
		return nil, err
	}
	logger.Info("MarkLogic Ingress get action is successful")
	return ingress, nil
}

func (cc *ClusterContext) generateIngress(ingressName string, cr *marklogicv1.MarklogicCluster) (*networkingv1.Ingress, error) {
	labels := cc.GetClusterLabels(cr.GetObjectMeta().GetName())
	for k, v := range cr.Spec.HAProxy.Ingress.Labels {
		if _, reserved := labels[k]; !reserved {
			labels[k] = v
		}
	}
	annotations := cr.Spec.HAProxy.Ingress.Annotations
	ingressObjectMeta := generateObjectMeta(ingressName, cr.Namespace, labels, annotations)
	return generateIngressDef(ingressObjectMeta, marklogicClusterAsOwner(cr), cr)
}

func (cc *ClusterContext) ReconcileIngress() result.ReconcileResult {
	logger := cc.ReqLogger
	logger.Info("Ingress::Reconciling MarkLogic Ingress")
	client := cc.Client
	cr := cc.MarklogicCluster
	ingressName := cr.ObjectMeta.Name
	ingressDef, err := cc.generateIngress(ingressName, cr)
	if err != nil {
		return result.Error(err)
	}
	currentIngress, err := cc.getIngress(cr.Namespace, ingressName)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("MarkLogic Ingress not found, creating a new one")
			if _, _, err := syncNetworkMetadata(&ingressDef.ObjectMeta, &ingressDef.ObjectMeta, cr.Spec.HAProxy.Ingress.IngressClassName); err != nil {
				return result.Error(err)
			}
			err = client.Create(cc.Ctx, ingressDef)
			if err != nil {
				logger.Info("MarkLogic Ingress creation has failed")
				return result.Error(err)
			}
			logger.Info("MarkLogic Ingress creation is successful")
			cc.Recorder.Event(cc.MarklogicCluster, "Normal", "IngressCreated", "MarkLogic Ingress creation is successful")
		} else {
			logger.Error(err, "MarkLogic Ingress creation has failed")
			return result.Error(err)
		}
	} else {
		logger.Info("MarkLogic Ingress already exists")
		if err := cc.verifyClusterResource(currentIngress); err != nil {
			return result.Error(err)
		}
		changed, previousClass, err := syncNetworkMetadata(&currentIngress.ObjectMeta, &ingressDef.ObjectMeta, cr.Spec.HAProxy.Ingress.IngressClassName)
		if err != nil {
			return result.Error(err)
		}
		if current := currentIngress.Spec.IngressClassName; ingressDef.Spec.IngressClassName == nil && current != nil && *current != previousClass {
			// Keep a default assigned at admission, including on older installs.
			ingressDef.Spec.IngressClassName = current
		}
		if changed || !equality.Semantic.DeepEqual(currentIngress.Spec, ingressDef.Spec) {
			currentIngress.Spec = ingressDef.Spec
			err := cc.Client.Update(cc.Ctx, currentIngress)
			if err != nil {
				logger.Error(err, "Error updating Ingress")
				return result.Error(err)
			}
			logger.Info("MarkLogic Ingress is updated")
		}
	}
	return result.Continue()
}

// Deprecated: createIngress is currently unused but kept for future use
// nolint:unused
func (cc *ClusterContext) createIngress(namespace string) error {
	logger := cc.ReqLogger
	client := cc.Client
	cr := cc.MarklogicCluster
	ingressName := cr.ObjectMeta.Name + "-ingress"
	ingress, err := cc.generateIngress(ingressName, cr)
	if err != nil {
		return err
	}
	err = client.Create(cc.Ctx, ingress)
	if err != nil {
		logger.Error(err, "MarkLogic ingress creation has failed")
		return err
	}
	logger.Info("MarkLogic service ingress is successful")
	return nil
}

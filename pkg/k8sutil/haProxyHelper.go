// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"text/template"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// effectiveHAProxyConfig represents the resolved configuration after merging cluster and group settings
type effectiveHAProxyConfig struct {
	AppServers       []marklogicv1.AppServers
	PathBasedRouting *bool
	TcpPorts         *marklogicv1.Tcpports
}

type HAProxyTemplate struct {
	FrontendName     string
	BackendName      string
	TcpName          string
	TargetPortNumber int
	PortNumber       int
	PortName         string
	Path             string
	PodName          string
	Index            int
	ServiceName      string
	NSName           string
	ClusterName      string
	SslCert          string
	sslEnabledServer bool
	IsPathBased      bool
}

type HAProxyConfig struct {
	IsPathBased       bool
	FrontEndConfigMap map[string]FrontEndConfig
	BackendConfigMap  map[string][]BackendConfig
	TCPConfigMap      map[string][]TCPConfig
	// Validate effective paths before merging backends. An empty path
	// and the root path would otherwise produce the same backend key.
	pathTargets map[string]int
	pathGroups  map[string]map[string]bool // exact spelling -> participating groups
	pathError   error
	// Excluded lists, per group, pod ordinals that must not receive traffic even though they
	// are within the group's replica count, such as a dynamic host whose retirement is underway.
	Excluded map[string]map[int]bool
}

func (c *HAProxyConfig) excluded(group string, ordinal int) bool {
	return c != nil && c.Excluded[group][ordinal]
}

type FrontEndConfig struct {
	FrontendName string
	PortName     string
	IsPathBased  bool
	Port         int
	TargetPort   int
	Path         string
	BackendName  string
}

type BackendConfig struct {
	BackendName string
	IsPathBased bool
	GroupName   string
	Port        int
	TargetPort  int
	Path        string
	Replicas    int
}

type TCPConfig struct {
	TcpName    string
	Port       int
	TargetPort int
	PortName   string
	PodName    string
	Replicas   int
	GroupName  string
}

func listenerKey(port, targetPort int32) string {
	if targetPort == 0 || targetPort == port {
		return fmt.Sprintf("%d", port)
	}
	return fmt.Sprintf("%d-%d", port, targetPort)
}

func appTargetPort(app marklogicv1.AppServers) int {
	if app.TargetPort == 0 {
		return int(app.Port)
	}
	return int(app.TargetPort)
}

func generateHAProxyConfig(ctx context.Context, cr *marklogicv1.MarklogicCluster) *HAProxyConfig {
	logger := log.FromContext(ctx)
	logger.Info("Generating HAProxy configuration")
	return effectiveHAProxyListeners(cr)
}

// A Prefix matches whole path elements. A single trailing separator
// does not change the prefix, and "/" must remain the root path.
func routePrefix(path string) string {
	if path == "/" || strings.HasSuffix(path, "//") {
		return path
	}
	return strings.TrimSuffix(path, "/")
}

func effectiveHAProxyListeners(cr *marklogicv1.MarklogicCluster) *HAProxyConfig {
	config := &HAProxyConfig{pathTargets: make(map[string]int), pathGroups: make(map[string]map[string]bool)}
	var paths []BackendConfig
	frontendMap := make(map[string]FrontEndConfig)
	backendMap := make(map[string][]BackendConfig)
	tcpMap := make(map[string][]TCPConfig)
	defaultAppServer := cr.Spec.HAProxy.AppServers
	groups := cr.Spec.MarkLogicGroups
	for _, group := range groups {
		if group == nil || group.HAProxy != nil && !group.HAProxy.Enabled {
			continue
		}
		replicas := 0
		if group.Replicas != nil {
			replicas = int(*group.Replicas)
		}

		// Create effective configuration by merging cluster and group settings
		effectiveConfig := createEffectiveHAProxyConfig(cr.Spec.HAProxy, group.HAProxy)

		// process tcp ports
		if effectiveConfig.TcpPorts != nil && effectiveConfig.TcpPorts.Enabled {
			tcpPorts := []marklogicv1.TcpPort{}
			if cr.Spec.HAProxy.TcpPorts != nil {
				tcpPorts = cr.Spec.HAProxy.TcpPorts.Ports
			}
			if effectiveConfig.TcpPorts != nil {
				tcpPorts = effectiveConfig.TcpPorts.Ports
			}
			for _, tcpPort := range tcpPorts {
				targetPort := int(tcpPort.TargetPort)
				if tcpPort.TargetPort == 0 {
					targetPort = int(tcpPort.Port)
				}
				key := listenerKey(tcpPort.Port, tcpPort.TargetPort)
				tcpConfig := TCPConfig{
					TcpName:    key,
					Port:       int(tcpPort.Port),
					TargetPort: targetPort,
					PortName:   tcpPort.Name,
					PodName:    group.Name,
					Replicas:   replicas,
					GroupName:  group.Name,
				}
				tcpMap[key] = append(tcpMap[key], tcpConfig)
			}
		}

		// process http ports with appServers
		appServers := effectiveConfig.AppServers
		groupPathBased := effectiveConfig.PathBasedRouting != nil && *effectiveConfig.PathBasedRouting
		if len(appServers) == 0 {
			appServers = defaultAppServer
		}
		seen := make(map[string]bool)
		for i, appServer := range appServers {
			targetPort := appTargetPort(appServer)
			backend := BackendConfig{
				GroupName: group.Name, Port: int(appServer.Port), TargetPort: targetPort,
				Path: appServer.Path, Replicas: replicas, IsPathBased: groupPathBased,
			}
			if groupPathBased {
				if !haproxyPathPattern.MatchString(appServer.Path) {
					return &HAProxyConfig{pathError: fmt.Errorf("spec.haproxy path-based listener for group %q requires a valid appServers[%d].path on port %d", group.Name, i, appServer.Port)}
				}
				prefix := routePrefix(appServer.Path)
				if target, exists := config.pathTargets[prefix]; exists && target != targetPort {
					return &HAProxyConfig{pathError: fmt.Errorf("spec.haproxy path %q has conflicting targets %d and %d", prefix, target, targetPort)}
				}
				config.IsPathBased = true
				config.pathTargets[prefix] = targetPort
				if config.pathGroups[appServer.Path] == nil {
					config.pathGroups[appServer.Path] = make(map[string]bool)
				}
				config.pathGroups[appServer.Path][group.Name] = true
				paths = append(paths, backend)
				continue
			}

			key := listenerKey(appServer.Port, appServer.TargetPort)
			if seen[key] {
				continue
			}
			seen[key] = true
			backend.BackendName = "marklogic-" + key + "-backend"
			if _, exists := frontendMap[key]; !exists {
				frontendMap[key] = FrontEndConfig{
					FrontendName: "marklogic-" + key + "-frontend",
					PortName:     appServer.Name,
					Port:         backend.Port,
					TargetPort:   targetPort,
					BackendName:  backend.BackendName,
				}
			}
			backendMap[key] = append(backendMap[key], backend)
		}
	}
	config.FrontEndConfigMap = frontendMap
	config.BackendConfigMap = backendMap
	config.TCPConfigMap = tcpMap

	// Resolve public paths only once all groups' direct listeners are known.
	published := config.sharedIngressPaths(cr.Spec.HAProxy)
	seen := make(map[[2]string]bool)
	for _, backend := range paths {
		backend.Path = config.backendPath(backend.Path, published)
		// Keep simple paths readable. Encode nested paths without losing
		// separators and keep '~' out of HAProxy identifiers.
		path := strings.TrimPrefix(backend.Path, "/")
		key := fmt.Sprintf("%d-%s-path", backend.TargetPort, path)
		if strings.ContainsAny(path, "/~") {
			key = fmt.Sprintf("%d-%x-encoded", backend.TargetPort, path)
		}
		// Equivalent prefixes must not emit the same Pod twice.
		id := [2]string{backend.GroupName, key}
		if seen[id] {
			continue
		}
		seen[id] = true
		backend.BackendName = "marklogic-" + key + "-backend"
		backendMap[key] = append(backendMap[key], backend)
	}
	return config
}

// generates frontend config for HAProxy depending on pathBasedRouting flag
// if pathBasedRouting is disabled, it will generate a frontend for each appServer
// otherwise, it will generate a single frontend with path based routing
func generateFrontendConfig(cr *marklogicv1.MarklogicCluster, config *HAProxyConfig) string {
	frontEndConfigs := config.FrontEndConfigMap
	var frontEndDef string
	var data *HAProxyTemplate
	var result string
	if config.IsPathBased {
		// front end configuration for path based routing
		frontEndDef = `
frontend marklogic-pathbased-frontend
  mode http
  option httplog
  bind :{{ .PortNumber}} {{ .SslCert }}`
		data = &HAProxyTemplate{
			PortNumber: int(cr.Spec.HAProxy.FrontendPort),
			SslCert:    getSSLConfig(cr.Spec.HAProxy.Tls),
		}
		result = parseTemplateToString(frontEndDef, data)
		// Other applications need the console/admin/manage paths for links.
		// If a port has multiple paths, only the selected backend knows which
		// path applies. Never trust a caller-supplied value for that header.
		headers := pathHeaders(config)
		for _, header := range slices.Sorted(maps.Keys(headers)) {
			path := headers[header]
			if path == "" {
				result += "\n  http-request del-header " + header
			} else {
				result += "\n  http-request set-header " + header + " " + path
			}
		}
		// HAProxy takes the first match. A parent prefix must not shadow
		// a more specific route. Emit one rule per shared backend.
		var routes []BackendConfig
		for _, key := range slices.Sorted(maps.Keys(config.BackendConfigMap)) {
			if backends := config.BackendConfigMap[key]; len(backends) > 0 && backends[0].IsPathBased {
				routes = append(routes, backends[0])
			}
		}
		sort.SliceStable(routes, func(i, j int) bool { return len(routes[i].Path) > len(routes[j].Path) })
		for _, route := range routes {
			if route.Path == "/" {
				result += "\n  use_backend " + route.BackendName + " if { path_beg / }"
				continue
			}
			result += parseTemplateToString(`
  use_backend {{.BackendName}} if { path {{.Path}} } || { path_beg {{.Path}}/ }`, route)
		}
	}
	// front end configuration for non-path based routing
	frontEndDef = `
frontend {{ .FrontendName }}
  mode http
  bind :{{ .PortNumber }} {{ .SslCert }}
  log-format "%ci:%cp [%tr] %ft %b/%s %TR/%Tw/%Tc/%Tr/%Ta %ST %B %CC %CS %tsc %ac/%fc/%bc/%sc/%rc %sq/%bq %hr %hs %{+Q}r"
  default_backend {{ .BackendName }}`
	for _, key := range slices.Sorted(maps.Keys(frontEndConfigs)) {
		frontend := frontEndConfigs[key]
		data = &HAProxyTemplate{
			FrontendName:     frontend.FrontendName,
			BackendName:      frontend.BackendName,
			PortNumber:       frontend.Port,
			TargetPortNumber: frontend.TargetPort,
			SslCert:          getSSLConfig(cr.Spec.HAProxy.Tls),
		}
		result += parseTemplateToString(frontEndDef, data) + "\n"
	}
	return result
}

// generates backend config for HAProxy depending on pathBasedRouting flag and appServers
func generateBackendConfig(cr *marklogicv1.MarklogicCluster, config *HAProxyConfig) string {
	backendConfigs := config.BackendConfigMap
	var result string

	backendTemplate := `
backend {{ .BackendName }}
  mode http
  balance leastconn
  option forwardfor
  cookie haproxy insert indirect httponly nocache maxidle 30m maxlife 4h
  stick-table type string len 32 size 10k expire 4h
  stick store-response res.cook(HostId)
  stick store-response res.cook(SessionID)
  stick match req.cook(HostId)
  stick match req.cook(SessionID)
  default-server check`
	headers := pathHeaders(config)
	for _, key := range slices.Sorted(maps.Keys(backendConfigs)) {
		backends := backendConfigs[key]
		data := &HAProxyTemplate{
			BackendName: backends[0].BackendName,
			PortNumber:  backends[0].Port,
			Path:        backends[0].Path,
		}
		currentTemplate := backendTemplate
		if backends[0].IsPathBased {
			// Select header behavior with the backend. A console at "/"
			// must not suppress rewrites on more specific non-console paths.
			if cr.Spec.HAProxy != nil && !slices.ContainsFunc(backends, isQueryConsole) {
				data.PortNumber = int(cr.Spec.HAProxy.FrontendPort)
				currentTemplate += `
  http-request set-header Host marklogic:{{.PortNumber}}
  http-request set-header Referer http://marklogic:{{.PortNumber}}`
			}
			if header := pathHeader(backends[0]); header != "" && headers[header] == "" {
				currentTemplate += "\n  http-request set-header " + header + " {{.Path}}"
			}
			if data.Path != "/" {
				currentTemplate += `
  http-request replace-path {{.Path}}(/)?(.*) /\2`
			}
		}
		result += parseTemplateToString(currentTemplate, data)
		for _, backend := range backends {
			name := backend.GroupName
			groupReplicas := backend.Replicas

			for i := 0; i < groupReplicas; i++ {
				if config.excluded(name, i) {
					continue
				}
				data := &HAProxyTemplate{
					PortNumber:       backend.TargetPort,
					PodName:          name,
					Path:             backend.Path,
					Index:            i,
					ServiceName:      name,
					NSName:           cr.ObjectMeta.Namespace,
					ClusterName:      cr.Spec.ClusterDomain,
					sslEnabledServer: cr.Spec.Tls != nil && cr.Spec.Tls.EnableOnDefaultAppServers,
				}
				result += getBackendServerConfigs(data)
			}
		}
		result += "\n"
	}

	return result
}

// "last" restores the address the previous worker resolved (see haproxyreload.ServerStateFile),
// so a reloaded worker does not answer 503 while it waits for DNS. libc is not used because
// it resolves every server synchronously during validation and startup.
func getBackendServerConfigs(data *HAProxyTemplate) string {
	backend := `
  server {{.PodName}}-{{.PortNumber}}-{{.Index}} {{.PodName}}-{{.Index}}.{{.ServiceName}}.{{.NSName}}.svc.{{.ClusterName}}:{{.PortNumber}} resolvers dns init-addr last,none cookie {{.PodName}}-{{.PortNumber}}-{{.Index}}`
	if data.sslEnabledServer {
		backend += " ssl verify none"
	}

	return parseTemplateToString(backend, data)
}

func isQueryConsole(backend BackendConfig) bool {
	return backend.Port == 8000 || backend.TargetPort == 8000
}

func pathHeader(backend BackendConfig) string {
	switch {
	case isQueryConsole(backend):
		return "X-ML-QC-Path"
	case backend.Port == 8001 || backend.TargetPort == 8001:
		return "X-ML-ADM-Path"
	case backend.Port == 8002 || backend.TargetPort == 8002:
		return "X-ML-MNG-Path"
	}
	return ""
}

func pathHeaders(config *HAProxyConfig) map[string]string {
	paths := map[string]string{}
	for _, backends := range config.BackendConfigMap {
		for _, backend := range backends {
			header := pathHeader(backend)
			if !backend.IsPathBased || header == "" {
				continue
			}
			if old, ok := paths[header]; ok && old != backend.Path {
				paths[header] = ""
			} else {
				paths[header] = backend.Path
			}
		}
	}
	return paths
}

func getBackendForTCP(data *HAProxyTemplate) string {
	backend := `
server ml-{{.PodName}}-{{.PortNumber}}-{{.Index}} {{.PodName}}-{{.Index}}.{{.ServiceName}}.{{.NSName}}.svc.{{.ClusterName}}:{{.PortNumber}} check resolvers dns init-addr last,none`
	return parseTemplateToString(backend, data)
}

// generates the stats config for HAProxy
func generateStatsConfig(cr *marklogicv1.MarklogicCluster) string {
	statsDef := `
frontend stats
  mode http
  bind *:{{ .StatsPort }} {{ .SslCert }}
  stats enable
  http-request use-service prometheus-exporter if { path /metrics }
  stats uri /
  stats refresh 10s
  stats admin if LOCALHOST
`
	data := map[string]interface{}{
		"StatsPort": cr.Spec.HAProxy.Stats.Port,
		"SslCert":   getSSLConfig(cr.Spec.HAProxy.Tls),
	}
	stats := parseTemplateToString(statsDef, data)
	if cr.Spec.HAProxy.Stats.Auth.Enabled {
		// The credential is checked against a salted hash, never the password itself,
		// and nothing the user typed passes through the template engine.
		stats = statsUserlist(cr) + stats + `  stats http-request auth realm "HAProxy Statistics" unless { http_auth(stats-users) }
`
	}
	return stats
}

// generates the tcp config for HAProxy
func generateTcpConfig(cr *marklogicv1.MarklogicCluster, config *HAProxyConfig) string {
	result := ""
	tcpConfigs := config.TCPConfigMap
	if len(tcpConfigs) == 0 {
		return result
	}
	for _, key := range slices.Sorted(maps.Keys(tcpConfigs)) {
		tcpConfigSlice := tcpConfigs[key]
		t := `
listen marklogic-TCP-{{.TcpName}}
  bind :{{ .PortNumber }} {{ .SslCert }}
  mode tcp
  balance leastconn`
		data := &HAProxyTemplate{
			PortNumber: tcpConfigSlice[0].Port,
			TcpName:    tcpConfigSlice[0].TcpName,
			SslCert:    getSSLConfig(cr.Spec.HAProxy.Tls),
		}
		result += parseTemplateToString(t, data)
		for _, tcpConfig := range tcpConfigSlice {
			for i := 0; i < tcpConfig.Replicas; i++ {
				if config.excluded(tcpConfig.GroupName, i) {
					continue
				}
				data := &HAProxyTemplate{
					PortNumber:  tcpConfig.TargetPort,
					PodName:     tcpConfig.PodName,
					Index:       i,
					ServiceName: tcpConfig.GroupName,
					NSName:      cr.ObjectMeta.Namespace,
					ClusterName: cr.Spec.ClusterDomain,
				}
				result += getBackendForTCP(data)
			}
		}
	}
	return result
}

func getSSLConfig(tls *marklogicv1.TlsForHAProxy) string {
	if tls == nil || !tls.Enabled {
		return ""
	} else {
		return "ssl crt /usr/local/etc/ssl/" + tls.SecretName + "/" + tls.CertFileName
	}
}

// parses the given template with the given data
func parseTemplateToString(templateStr string, data interface{}) string {
	t := template.Must(template.New("haproxyConfig").Parse(templateStr))
	buf := bytes.NewBufferString("")
	err := t.Execute(buf, data)
	if err != nil {
		panic(err)
	}
	return buf.String()
}

// createEffectiveHAProxyConfig merges cluster-level HAProxy config with group-level overrides
func createEffectiveHAProxyConfig(clusterConfig *marklogicv1.HAProxy, groupConfig *marklogicv1.HAProxyGroup) *effectiveHAProxyConfig {
	effective := &effectiveHAProxyConfig{
		AppServers:       clusterConfig.AppServers,
		PathBasedRouting: clusterConfig.PathBasedRouting,
		TcpPorts:         clusterConfig.TcpPorts,
	}

	if groupConfig != nil {
		// Override with group-specific settings if provided
		if len(groupConfig.AppServers) > 0 {
			effective.AppServers = groupConfig.AppServers
		}
		if groupConfig.PathBasedRouting != nil {
			effective.PathBasedRouting = groupConfig.PathBasedRouting
		}
		if groupConfig.TcpPorts != nil {
			effective.TcpPorts = groupConfig.TcpPorts
		}
	}

	return effective
}

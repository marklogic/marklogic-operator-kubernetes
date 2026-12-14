// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"embed"
	"strings"

	"github.com/cisco-open/k8s-objectmatcher/patch"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

//go:embed scripts/*
var scriptsFolder embed.FS

func (oc *OperatorContext) ReconcileConfigMap() result.ReconcileResult {
	logger := oc.ReqLogger
	client := oc.Client
	cr := oc.MarklogicGroup

	logger.Info("Reconciling MarkLogic ConfigMap")
	labels := oc.GetOperatorLabels(cr.Spec.Name)
	annotations := oc.GetOperatorAnnotations()
	configMapName := cr.Spec.Name + "-scripts"
	objectMeta := generateObjectMeta(configMapName, cr.Namespace, labels, annotations)
	nsName := types.NamespacedName{Name: objectMeta.Name, Namespace: objectMeta.Namespace}
	configmap := &corev1.ConfigMap{}
	err := client.Get(oc.Ctx, nsName, configmap)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("MarkLogic sripts ConfigMap is not found, creating a new one")
			configmapDef := oc.generateConfigMapDef(objectMeta, marklogicServerAsOwner(cr))
			err = oc.createConfigMap(configmapDef)
			if err != nil {
				logger.Info("MarkLogic scripts configmap creation is failed")
				return result.Error(err)
			}
			logger.Info("MarkLogic scripts configmap creation is successful")
		} else {
			logger.Error(err, "MarkLogic scripts configmap creation is failed")
			return result.Error(err)
		}
	} else {
		if err := oc.verifyGroupResource(configmap, "ConfigMap"); err != nil {
			return result.Error(err)
		}
		desiredConfigMap := oc.generateConfigMapDef(objectMeta, marklogicServerAsOwner(cr))
		if err := oc.updateConfigMapIfNeeded(configmap, desiredConfigMap, "MarkLogic ConfigMap"); err != nil {
			return result.Error(err)
		}
	}

	return result.Continue()
}

// configMap for fluent bit
func (oc *OperatorContext) ReconcileFluentBitConfigMap() result.ReconcileResult {
	logger := oc.ReqLogger
	client := oc.Client
	cr := oc.MarklogicGroup

	logger.Info("Reconciling Fluent Bit ConfigMap")
	labels := getFluentBitLabels(cr.Spec.Name)
	annotations := map[string]string{}
	configMapName := "fluent-bit"
	objectMeta := generateObjectMeta(configMapName, cr.Namespace, labels, annotations)
	nsName := types.NamespacedName{Name: objectMeta.Name, Namespace: objectMeta.Namespace}
	configmap := &corev1.ConfigMap{}
	err := client.Get(oc.Ctx, nsName, configmap)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("Fluent Bit ConfigMap is not found, creating a new one")
			fluentBitDef := oc.generateFluentBitDef(objectMeta, marklogicServerAsOwner(cr))
			err = oc.createConfigMap(fluentBitDef)
			if err != nil {
				logger.Info("Fluent Bit configmap creation is failed")
				return result.Error(err)
			}
			logger.Info("Fluent Bit configmap creation is successful")
		} else {
			logger.Error(err, "Fluent Bit configmap creation is failed")
			return result.Error(err)
		}
	} else {
		// ConfigMap exists, check if it needs to be updated
		desiredConfigMap := oc.generateFluentBitDef(objectMeta, marklogicServerAsOwner(cr))
		if err := oc.updateConfigMapIfNeeded(configmap, desiredConfigMap, "Fluent Bit ConfigMap"); err != nil {
			return result.Error(err)
		}
	}

	return result.Continue()
}

// updateConfigMapIfNeeded updates a ConfigMap if the desired state differs from current state
func (oc *OperatorContext) updateConfigMapIfNeeded(current, desired *corev1.ConfigMap, name string) error {
	logger := oc.ReqLogger
	client := oc.Client

	patchDiff, err := patch.DefaultPatchMaker.Calculate(current, desired,
		patch.IgnoreStatusFields(),
		patch.IgnoreVolumeClaimTemplateTypeMetaAndStatus(),
		patch.IgnoreField("kind"))
	if err != nil {
		logger.Error(err, "Error calculating patch for "+name)
		return err
	}

	if !patchDiff.IsEmpty() {
		logger.Info(name + " data has changed, updating it")
		current.Data = desired.Data
		if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(current); err != nil {
			logger.Error(err, "Failed to set last applied annotation for "+name)
		}
		err = client.Update(oc.Ctx, current)
		if err != nil {
			logger.Error(err, name+" update failed")
			return err
		}
		logger.Info(name + " update is successful")
	}

	return nil
}

func (oc *OperatorContext) generateFluentBitDef(configMapMeta metav1.ObjectMeta, ownerRef metav1.OwnerReference) *corev1.ConfigMap {

	fluentBitData := oc.getFluentBitData()
	fluentBitConfigmap := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ConfigMap",
			APIVersion: "v1",
		},
		ObjectMeta: configMapMeta,
		Data:       fluentBitData,
	}
	fluentBitConfigmap.SetOwnerReferences(append(fluentBitConfigmap.GetOwnerReferences(), ownerRef))
	return fluentBitConfigmap
}

func (oc *OperatorContext) generateConfigMapDef(configMapMeta metav1.ObjectMeta, ownerRef metav1.OwnerReference) *corev1.ConfigMap {

	configMapData := oc.getScriptsForConfigMap()
	configmap := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ConfigMap",
			APIVersion: "v1",
		},
		ObjectMeta: configMapMeta,
		Data:       configMapData,
	}
	configmap.SetOwnerReferences(append(configmap.GetOwnerReferences(), ownerRef))
	return configmap
}

func (oc *OperatorContext) createConfigMap(configMap *corev1.ConfigMap) error {
	logger := oc.ReqLogger
	client := oc.Client
	err := client.Create(oc.Ctx, configMap)
	if err != nil {
		logger.Error(err, "MarkLogic script configmap creation is failed")
		return err
	}
	logger.Info("MarkLogic script configmap creation is successful")
	return nil
}

func (cc *ClusterContext) createConfigMapForCC(configMap *corev1.ConfigMap) error {
	logger := cc.ReqLogger
	client := cc.Client
	err := client.Create(cc.Ctx, configMap)
	if err != nil {
		logger.Error(err, "MarkLogic script configmap creation is failed")
		return err
	}
	logger.Info("MarkLogic script configmap creation is successful")
	return nil
}

func (oc *OperatorContext) getScriptsForConfigMap() map[string]string {
	configMapData := make(map[string]string)
	logger := oc.ReqLogger
	files, err := scriptsFolder.ReadDir("scripts")
	if err != nil {
		logger.Error(err, "Error reading scripts directory")
	}
	for _, file := range files {
		logger.Info(file.Name())
		fileName := file.Name()
		fileData, err := scriptsFolder.ReadFile("scripts/" + fileName)
		if err != nil {
			logger.Error(err, "Error reading file")
		}
		configMapData[fileName] = string(fileData)
	}
	return configMapData
}

func (oc *OperatorContext) getFluentBitData() map[string]string {
	fluentBitData := make(map[string]string)

	// Main YAML configuration file
	fluentBitData["fluent-bit.yaml"] = `service:
  flush: 5
  log_level: info
  daemon: off
  parsers_file: parsers.yaml
  http_server: on
  http_listen: 127.0.0.1
  http_port: 2020
  hot_reload: on
  storage.metrics: on

pipeline:
  inputs:`
	if strings.TrimSpace(oc.MarklogicGroup.Spec.LogCollection.Inputs) != "" {
		fluentBitData["fluent-bit.yaml"] += "\n" + normalizeYAMLIndentation(oc.MarklogicGroup.Spec.LogCollection.Inputs, 4, 6)
	} else {
		if oc.MarklogicGroup.Spec.LogCollection.Files.ErrorLogs {
			fluentBitData["fluent-bit.yaml"] += `
    - name: tail
      path: /var/opt/MarkLogic/Logs/*ErrorLog.txt
      read_from_head: true
      tag: kube.marklogic.logs.error
      path_key: path
      parser: error_parser
      mem_buf_limit: 4MB`
		}

		if oc.MarklogicGroup.Spec.LogCollection.Files.AccessLogs {
			fluentBitData["fluent-bit.yaml"] += `
    - name: tail
      path: /var/opt/MarkLogic/Logs/*AccessLog.txt
      read_from_head: true
      tag: kube.marklogic.logs.access
      path_key: path
      parser: access_parser
      mem_buf_limit: 4MB`
		}

		if oc.MarklogicGroup.Spec.LogCollection.Files.RequestLogs {
			fluentBitData["fluent-bit.yaml"] += `
    - name: tail
      path: /var/opt/MarkLogic/Logs/*RequestLog.txt
      read_from_head: true
      tag: kube.marklogic.logs.request
      path_key: path
      parser: json_parser
      mem_buf_limit: 4MB`
		}

		if oc.MarklogicGroup.Spec.LogCollection.Files.CrashLogs {
			fluentBitData["fluent-bit.yaml"] += `
    - name: tail
      path: /var/opt/MarkLogic/Logs/CrashLog.txt
      read_from_head: true
      tag: kube.marklogic.logs.crash
      path_key: path
      mem_buf_limit: 4MB`
		}

		if oc.MarklogicGroup.Spec.LogCollection.Files.AuditLogs {
			fluentBitData["fluent-bit.yaml"] += `
    - name: tail
      path: /var/opt/MarkLogic/Logs/AuditLog.txt
      read_from_head: true
      tag: kube.marklogic.logs.audit
      path_key: path
      mem_buf_limit: 4MB`
		}
	}

	// Add FILTER sections
	fluentBitData["fluent-bit.yaml"] += `

  filters:`
	if strings.TrimSpace(oc.MarklogicGroup.Spec.LogCollection.Filters) != "" {
		fluentBitData["fluent-bit.yaml"] += "\n" + normalizeYAMLIndentation(oc.MarklogicGroup.Spec.LogCollection.Filters, 4, 6)
	} else {
		fluentBitData["fluent-bit.yaml"] += `
        - name: modify
          match: "*"
          add:
            - pod ${POD_NAME}
            - namespace ${NAMESPACE}
        - name: modify
          match: kube.marklogic.logs.error
          add:
            - tag kube.marklogic.logs.error
        - name: modify
          match: kube.marklogic.logs.access
          add:
            - tag kube.marklogic.logs.access
        - name: modify
          match: kube.marklogic.logs.request
          add:
            - tag kube.marklogic.logs.request
        - name: modify
          match: kube.marklogic.logs.audit
          add:
            - tag kube.marklogic.logs.audit
        - name: modify
          match: kube.marklogic.logs.crash
          add:
            - tag kube.marklogic.logs.crash
        `
	}

	// Add OUTPUT sections
	fluentBitData["fluent-bit.yaml"] += `

  outputs:`
	// Handle user-defined outputs from LogCollection.Outputs
	if strings.TrimSpace(oc.MarklogicGroup.Spec.LogCollection.Outputs) != "" {
		fluentBitData["fluent-bit.yaml"] += "\n" + normalizeYAMLIndentation(oc.MarklogicGroup.Spec.LogCollection.Outputs, 4, 6)
	} else {
		// Default stdout output if none specified
		fluentBitData["fluent-bit.yaml"] += `
    - name: stdout
      match: "*"
      format: json_lines`
	}

	// Parsers in YAML format
	fluentBitData["parsers.yaml"] = `parsers:`
	if strings.TrimSpace(oc.MarklogicGroup.Spec.LogCollection.Parsers) != "" {
		fluentBitData["parsers.yaml"] += "\n" + normalizeYAMLIndentation(oc.MarklogicGroup.Spec.LogCollection.Parsers, 2, 4)
	} else {
		fluentBitData["parsers.yaml"] += `
  - name: error_parser
    format: regex
    regex: ^(?<time>(.+?)(?=[a-zA-Z]))(?<log_level>(.+?)(?=:))(.+?)(?=[a-zA-Z])(?<log>.*)
    time_key: time
    time_format: "%Y-%m-%d %H:%M:%S.%L"

  - name: access_parser
    format: regex
    regex: ^(?<host>[^ ]*)(.+?)(?<=\- )(?<user>(.+?)(?=\[))(.+?)(?<=\[)(?<time>(.+?)(?=\]))(.+?)(?<=")(?<request>[^\ ]+[^\"]+)(.+?)(?=\d)(?<response_code>[^\ ]*)(.+?)(?=\d|-)(?<response_obj_size>[^\ ]*)(.+?)(?=")(?<request_info>.*)
    time_key: time
    time_format: "%d/%b/%Y:%H:%M:%S %z"

  - name: json_parser
    format: json
    time_key: time
    time_format: "%Y-%m-%dT%H:%M:%S%z"`
	}

	return fluentBitData
}

// normalizeYAMLIndentation embeds a YAML list fragment at the requested indentation while
// preserving each nonblank line's relative indentation.
//
// Parameters:
//   - yamlContent: The raw YAML content string to process
//   - listItemIndent: Number of spaces for YAML list items (lines starting with "- ")
//
// Returns: A string with normalized indentation, ready to embed in a larger YAML structure
//
// Example:
//
//	input := "- name: loki\n  host: loki.svc\n  port: 3100"
//	output := normalizeYAMLIndentation(input, 4, 6)
func normalizeYAMLIndentation(yamlContent string, listItemIndent, _ int) string {
	if yamlContent == "" {
		return ""
	}

	lines := strings.Split(yamlContent, "\n")
	processed := make([]string, 0, len(lines))
	minimumIndent := -1

	for _, raw := range lines {
		raw = strings.ReplaceAll(raw, "\t", "    ")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}

		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		if minimumIndent == -1 || indent < minimumIndent {
			minimumIndent = indent
		}
	}

	for _, raw := range lines {
		raw = strings.ReplaceAll(raw, "\t", "    ")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}

		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		processed = append(processed, strings.Repeat(" ", listItemIndent+indent-minimumIndent)+trimmed)
	}

	return strings.Join(processed, "\n")
}

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CheckGrafanaStartupLogs checks the Loki query's Line column. Grafana also
// echoes the search expression in frame metadata, even when no logs matched.
func CheckGrafanaStartupLogs(output string) error {
	var response struct {
		Error   string
		Results map[string]json.RawMessage
	}
	if json.Unmarshal([]byte(output), &response) != nil {
		return errors.New("invalid Grafana response")
	}
	var query struct {
		Status int
		Error  string
		Frames []struct {
			Schema struct {
				RefID  string
				Fields []struct{ Name string }
			}
			Data struct{ Values []json.RawMessage }
		}
	}
	if json.Unmarshal(response.Results["A"], &query) != nil {
		return errors.New("missing or invalid Grafana query A result")
	}
	if response.Error != "" || query.Error != "" || query.Status != http.StatusOK {
		return errors.New("Grafana query A did not succeed")
	}
	for _, frame := range query.Frames {
		if frame.Schema.RefID != "" && frame.Schema.RefID != "A" {
			continue
		}
		for i, field := range frame.Schema.Fields {
			if field.Name != "Line" || i >= len(frame.Data.Values) {
				continue
			}
			var lines []string
			if json.Unmarshal(frame.Data.Values[i], &lines) != nil {
				continue
			}
			for _, line := range lines {
				if strings.Contains(line, "Starting MarkLogic Server") {
					return nil
				}
			}
		}
	}
	return errors.New("Grafana query A returned no MarkLogic startup log lines")
}

// WaitForGrafanaPod follows replacements during startup instead of locking
// onto the first pod returned immediately after helm install.
func WaitForGrafanaPod(ctx context.Context, c client.Client) (string, error) {
	var name string
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.InNamespace("grafana"), client.MatchingLabels{"app.kubernetes.io/instance": "grafana"}); err != nil {
			return false, err
		}
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
				continue
			}
			for _, cond := range pod.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					name = pod.Name
					return true, nil
				}
			}
		}
		return false, nil
	})
	return name, err
}

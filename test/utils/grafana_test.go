// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCheckGrafanaStartupLogs(t *testing.T) {
	t.Parallel()
	const hit = `{"schema":{"refId":"A","fields":[{"name":"Line"}]},"data":{"values":[["Info: Starting MarkLogic Server 12"]]}}`
	const loki = `{
		"schema":{"refId":"A","meta":{"executedQueryString":"Starting MarkLogic Server"},
			"fields":[{"name":"labels"},{"name":"Time"},{"name":"Line"},{"name":"tsNs"},{"name":"labelTypes"},{"name":"id"}]},
		"data":{"values":[[{},{}],[1,2],["unrelated","Info: Starting MarkLogic Server 12"],["1","2"],[{},{}],["a","b"]]}
	}`
	const empty = `{"schema":{"meta":{"executedQueryString":"Starting MarkLogic Server"},"fields":[{"name":"Line"}]},"data":{"values":[[]]}}`
	success := func(frames string) string {
		return `{"results":{"A":{"status":200,"frames":[` + frames + `]}}}`
	}
	for _, tc := range []struct {
		name, output string
		wantOK       bool
	}{
		{"Loki columns", success(loki), true},
		{"later frame with Line first", success(empty + "," + hit), true},
		{"unrelated query failed", `{"results":{"B":{"status":500,"error":"private-log"},"A":{"status":200,"frames":[` + hit + `]}}}`, true},
		{"metadata only", success(empty), false},
		{"no frames", success(""), false},
		{"wrong column", success(`{"schema":{"fields":[{"name":"labels"},{"name":"Line"}]},"data":{"values":[["Starting MarkLogic Server"],["private-log"]]}}`), false},
		{"missing column", success(`{"schema":{"fields":[{"name":"Time"},{"name":"Line"}]},"data":{"values":[[1]]}}`), false},
		{"nested object", success(`{"schema":{"fields":[{"name":"Line"}]},"data":{"values":[[{"message":"Starting MarkLogic Server"}]]}}`), false},
		{"other query", `{"results":{"A":{"status":200},"B":{"status":200,"frames":[` + hit + `]}}}`, false},
		{"missing query A", `{"results":{"B":{"status":200,"frames":[` + hit + `]}}}`, false},
		{"other frame", success(strings.Replace(hit, `"A"`, `"B"`, 1)), false},
		{"failed status", strings.Replace(success(hit), "200", "500", 1), false},
		{"missing status", strings.Replace(success(hit), `"status":200,`, "", 1), false},
		{"query error", strings.Replace(success(hit), `"status"`, `"error":"private-log","status"`, 1), false},
		{"response error", strings.Replace(success(hit), `"results"`, `"error":"private-log","results"`, 1), false},
		{"malformed", "private-log Starting MarkLogic Server", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckGrafanaStartupLogs(tc.output)
			if (err == nil) != tc.wantOK {
				t.Fatalf("success = %v, want %v", err == nil, tc.wantOK)
			}
			if err != nil && strings.Contains(err.Error(), "private-log") {
				t.Fatal("Grafana response content leaked in error")
			}
		})
	}
}

func TestWaitForGrafanaPod(t *testing.T) {
	t.Parallel()
	pod := func(name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "grafana", Name: name, Labels: map[string]string{"app.kubernetes.io/instance": "grafana"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
	}
	other, wrong, old, pending := pod("other"), pod("wrong"), pod("old"), pod("pending")
	other.Namespace = "other"
	wrong.Labels = nil
	now := metav1.Now()
	old.DeletionTimestamp, old.Finalizers = &now, []string{"example.com/test"}
	pending.Status.Conditions = nil
	c := watchedClient(t, other, wrong, old, pending)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if name, err := WaitForGrafanaPod(ctx, c); !errors.Is(err, context.DeadlineExceeded) || name != "" {
		t.Fatalf("unexpected pod %q or error %v", name, err)
	}
	if err := c.Create(context.Background(), pod("ready")); err != nil {
		t.Fatal(err)
	}
	if name, err := WaitForGrafanaPod(context.Background(), c); err != nil || name != "ready" {
		t.Fatalf("unexpected pod %q or error %v", name, err)
	}
	denied := errors.New("denied")
	blocked := interceptor.NewClient(c, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return denied },
	})
	if _, err := WaitForGrafanaPod(context.Background(), blocked); !errors.Is(err, denied) {
		t.Fatal("list error was lost")
	}
}

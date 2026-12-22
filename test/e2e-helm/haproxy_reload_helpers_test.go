// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2ehelm

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	"github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
)

// The probes below run inside a MarkLogic pod, which can reach the HAProxy Service and
// has curl and bash, and report through files, so the test process only has to start them,
// stop them and read the result.

const trafficLoopScript = `rm -f /tmp/hr.stop /tmp/hr.codes
nohup sh -c 'while [ ! -e /tmp/hr.stop ]; do
  curl -s -o /dev/null -w "%{http_code}\n" --max-time 5 --anyauth -u "$0" "$1" >> /tmp/hr.codes
  sleep 0.1
done' '@AUTH@' '@URL@' >/dev/null 2>&1 </dev/null &`

// The connection is used continuously: MarkLogic closes an idle keep-alive connection after
// a few seconds, so only continuous use shows whether HAProxy itself cut it.
const tcpConnectionScript = `rm -f /tmp/hr.tcp.stop /tmp/hr.tcp
nohup bash -c '
exec 3<>/dev/tcp/@HOST@/@PORT@ || { echo connect-failed > /tmp/hr.tcp; exit 1; }
while [ ! -e /tmp/hr.tcp.stop ]; do
  printf "GET / HTTP/1.1\r\nHost: x\r\n\r\n" >&3 || { echo write-failed >> /tmp/hr.tcp; exit 1; }
  read -r -t 5 line <&3 || { echo no-response >> /tmp/hr.tcp; exit 1; }
  case "$line" in HTTP/1.*) echo ok >> /tmp/hr.tcp ;; *) echo "bad:$line" >> /tmp/hr.tcp; exit 1 ;; esac
  while read -r -t 0.3 _ <&3; do :; done
  sleep 0.5
done' >/dev/null 2>&1 </dev/null &`

func fill(script string, values map[string]string) string {
	for key, value := range values {
		script = strings.ReplaceAll(script, "@"+key+"@", value)
	}
	return script
}

// requestLoop sends requests through the HAProxy Service until stopped.
type requestLoop struct {
	t                         *testing.T
	namespace, pod, container string
}

func startRequestLoop(t *testing.T, namespace, pod, container, url, user, password string) *requestLoop {
	t.Helper()
	script := fill(trafficLoopScript, map[string]string{"AUTH": user + ":" + password, "URL": url})
	if _, err := utils.ExecCmdInPod(pod, namespace, container, script); err != nil {
		t.Fatalf("cannot start the request loop: %v", err)
	}
	return &requestLoop{t: t, namespace: namespace, pod: pod, container: container}
}

// stop ends the loop and returns how many requests were sent and which answers were not 200.
func (l *requestLoop) stop() (total int, bad []string) {
	l.t.Helper()
	if _, err := utils.ExecCmdInPod(l.pod, l.namespace, l.container, "touch /tmp/hr.stop; sleep 2"); err != nil {
		l.t.Fatalf("cannot stop the request loop: %v", err)
	}
	out, err := utils.ExecCmdInPod(l.pod, l.namespace, l.container, "cat /tmp/hr.codes")
	if err != nil {
		l.t.Fatalf("cannot read the request loop results: %v", err)
	}
	for _, code := range strings.Fields(out) {
		total++
		if code != "200" {
			bad = append(bad, code)
		}
	}
	return total, bad
}

// longLivedConnection keeps one TCP connection through an HAProxy `listen` port in use.
type longLivedConnection struct {
	t                         *testing.T
	namespace, pod, container string
}

func startLongLivedConnection(t *testing.T, namespace, pod, container, host string, port int32) *longLivedConnection {
	t.Helper()
	script := fill(tcpConnectionScript, map[string]string{"HOST": host, "PORT": strconv.Itoa(int(port))})
	if _, err := utils.ExecCmdInPod(pod, namespace, container, script); err != nil {
		t.Fatalf("cannot open the long-lived connection: %v", err)
	}
	return &longLivedConnection{t: t, namespace: namespace, pod: pod, container: container}
}

// exchanges returns how many requests were answered on the connection so far, and the
// first problem if the connection broke.
func (c *longLivedConnection) exchanges() (answered int, problem string) {
	c.t.Helper()
	out, err := utils.ExecCmdInPod(c.pod, c.namespace, c.container, "cat /tmp/hr.tcp 2>/dev/null || true")
	if err != nil {
		c.t.Fatalf("cannot read the long-lived connection results: %v", err)
	}
	for _, line := range strings.Fields(out) {
		if line == "ok" {
			answered++
		} else if problem == "" {
			problem = line
		}
	}
	return answered, problem
}

func (c *longLivedConnection) stop() (answered int, problem string) {
	c.t.Helper()
	if _, err := utils.ExecCmdInPod(c.pod, c.namespace, c.container, "touch /tmp/hr.tcp.stop; sleep 2"); err != nil {
		c.t.Fatalf("cannot stop the long-lived connection: %v", err)
	}
	return c.exchanges()
}

// holdPort occupies a TCP port inside an HAProxy container, so that a configuration that
// binds it passes validation but fails to activate on that pod only.
func holdPort(t *testing.T, namespace, pod string, port int32) (release func()) {
	t.Helper()
	command := fmt.Sprintf("nohup nc -lk -p %d >/dev/null 2>&1 </dev/null &", port)
	if _, err := utils.ExecCmdInPod(pod, namespace, "haproxy", command); err != nil {
		t.Fatalf("cannot occupy port %d in pod %s: %v", port, pod, err)
	}
	return func() {
		utils.ExecCmdInPod(pod, namespace, "haproxy", "kill $(pidof nc) 2>/dev/null || true")
	}
}

// httpStatus returns the status code HAProxy answers for url, as seen from a MarkLogic pod.
func httpStatus(t *testing.T, namespace, pod, container, url, user, password string) string {
	t.Helper()
	command := fmt.Sprintf(`curl -s -o /dev/null -w '%%{http_code}' --max-time 5 --anyauth -u %s:%s %s`, user, password, url)
	out, err := utils.ExecCmdInPod(pod, namespace, container, command)
	if err != nil {
		t.Fatalf("request to %s failed: %v", url, err)
	}
	return strings.TrimSpace(out)
}

func haproxyPods(ctx context.Context, t *testing.T, kube *resources.Resources) []corev1.Pod {
	t.Helper()
	pods := &corev1.PodList{}
	if err := kube.List(ctx, pods, resources.WithLabelSelector("app.kubernetes.io/component=haproxy")); err != nil {
		t.Fatalf("cannot list HAProxy pods: %v", err)
	}
	return pods.Items
}

// waitHAProxyReload waits until the HAProxy reload status of the cluster reports the phase for
// the current generation, and returns the status.
func waitHAProxyReload(ctx context.Context, t *testing.T, kube *resources.Resources, name, namespace, phase string) *marklogicv1.HAProxyReloadStatus {
	t.Helper()
	current := &marklogicv1.MarklogicCluster{}
	if err := kube.Get(ctx, name, namespace, current); err != nil {
		t.Fatal(err)
	}
	if err := wait.For(
		conditions.New(kube).ResourceMatch(current, func(object k8s.Object) bool {
			cluster := object.(*marklogicv1.MarklogicCluster)
			status := cluster.Status.HAProxyReload
			return status != nil && status.Phase == phase && status.ObservedGeneration == cluster.Generation
		}),
		wait.WithTimeout(3*time.Minute), wait.WithInterval(time.Second),
	); err != nil {
		var status *marklogicv1.HAProxyReloadStatus
		if kube.Get(ctx, name, namespace, current) == nil {
			status = current.Status.HAProxyReload
		}
		t.Fatalf("HAProxy did not report %s (last status %+v): %v", phase, status, err)
	}
	if err := kube.Get(ctx, name, namespace, current); err != nil {
		t.Fatal(err)
	}
	return current.Status.HAProxyReload
}

func patchHAProxySpec(ctx context.Context, t *testing.T, kube *resources.Resources, name, namespace string, haproxy any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"haproxy": haproxy}})
	if err != nil {
		t.Fatal(err)
	}
	current := &marklogicv1.MarklogicCluster{}
	if err := kube.Get(ctx, name, namespace, current); err != nil {
		t.Fatal(err)
	}
	if err := kube.Patch(ctx, current, k8s.Patch{PatchType: types.MergePatchType, Data: body}); err != nil {
		t.Fatalf("cannot patch spec.haproxy with %s: %v", body, err)
	}
}

func committedHAProxyConfig(ctx context.Context, t *testing.T, kube *resources.Resources, namespace string) string {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := kube.Get(ctx, "marklogic-haproxy", namespace, cm); err != nil {
		t.Fatal(err)
	}
	return cm.Data["haproxy.cfg"]
}

// waitPodsRun waits until every HAProxy pod reports that it runs the given configuration.
func waitPodsRun(ctx context.Context, t *testing.T, kube *resources.Resources, namespace, config string) {
	t.Helper()
	want := haproxyreload.Hash([]byte(config))
	var last []string
	err := wait.For(func(ctx context.Context) (bool, error) {
		statusMap := &corev1.ConfigMap{}
		if err := kube.Get(ctx, "marklogic-haproxy-reload-status", namespace, statusMap); err != nil {
			return false, err
		}
		pods := haproxyPods(ctx, t, kube)
		last = last[:0]
		for _, pod := range pods {
			var report haproxyreload.PodStatus
			_ = json.Unmarshal([]byte(statusMap.Data[pod.Name]), &report)
			if report.Hash != want {
				last = append(last, fmt.Sprintf("%s runs %.12s (%s)", pod.Name, report.Hash, report.Phase))
			}
		}
		return len(pods) > 0 && len(last) == 0, nil
	}, wait.WithTimeout(2*time.Minute), wait.WithInterval(2*time.Second))
	if err != nil {
		t.Fatalf("HAProxy pods do not all run the committed configuration %.12s: %v", want, last)
	}
}

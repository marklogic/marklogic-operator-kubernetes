// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

const (
	drainE2ENamespace      = "ml-dynamic-drain"
	drainE2EClusterName    = "ml-drain"
	drainE2EBootstrapGroup = "node"
	drainE2EDynamicGroup   = "dynamic"
	drainE2ETarget         = "dynamic-1"
	drainE2EPoll           = 3 * time.Second
	drainE2EReadyTimeout   = 12 * time.Minute
	drainE2EPhaseTimeout   = 4 * time.Minute
	// drainE2EWorkSeconds is how long the long-running request occupies the target.
	drainE2EWorkSeconds = 75
)

// TestDynamicHostGracefulDrain validates planned dynamic-host scale-in against real MarkLogic and
// HAProxy: deletion waits for HAProxy exclusion and for requests on the target, a timeout blocks
// without deleting, an explicit retry starts a new attempt, and raising replicas cancels the drain.
func TestDynamicHostGracefulDrain(t *testing.T) {
	trackTest(t)
	runTopLevelParallel(t)
	skipIfDynamicHostUnsupported(t)

	feature := features.New("Dynamic Host Graceful Drain").WithLabel("type", "dynamic-host")

	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if err := createDrainCluster(ctx, client); err != nil {
			t.Fatalf("setup failed: %v", err)
		}
		waitForDrainGroupIdle(ctx, t, client, 2)
		createDynamicAppServices(t)
		return ctx
	})

	feature.Assess("Scale-in waits for running work before deleting the pod", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		targetUID := drainPodUID(ctx, t, client, drainE2ETarget)
		work := startLongRequest(t, drainE2ETarget, drainE2EWorkSeconds)
		defer work.wait(t)
		waitForActiveRequest(t)

		setDrainReplicas(ctx, t, client, 1)
		waitForDrain(ctx, t, client, "WaitingForWork with active requests", drainE2EPhaseTimeout, func(d *marklogicv1.DynamicDrainStatus) bool {
			return d.Phase == marklogicv1.DynamicDrainPhaseWaitingForWork && d.MarkLogic != nil &&
				d.MarkLogic.ActiveRequests != nil && *d.MarkLogic.ActiveRequests > 0
		})
		drain := drainRecord(ctx, t, client)
		if drain.Target.PodName != drainE2ETarget || drain.Target.PodUID != targetUID || drain.HAProxy == nil ||
			drain.HAProxy.State != marklogicv1.DynamicDrainObservationVerified {
			t.Fatalf("unexpected drain record while waiting: %+v / %+v", drain.Target, drain.HAProxy)
		}
		if strings.Contains(committedHAProxyConfig(ctx, t, client), drainPodFQDN(drainE2ETarget)) {
			t.Fatal("HAProxy must not route to the target while it drains")
		}
		assertReplicasHeld(ctx, t, client, 2, 15*time.Second)

		waitForDrain(ctx, t, client, "Completed", time.Duration(drainE2EWorkSeconds)*time.Second+drainE2EPhaseTimeout, func(d *marklogicv1.DynamicDrainStatus) bool {
			return d.Phase == marklogicv1.DynamicDrainPhaseCompleted
		})
		if err := waitForPodDeleted(ctx, client, drainE2ENamespace, drainE2ETarget, time.Minute); err != nil {
			t.Fatalf("target pod remains: %v", err)
		}
		if got := drainStatefulSetReplicas(ctx, t, client); got != 1 {
			t.Fatalf("StatefulSet replicas = %d, want 1", got)
		}
		if hosts := drainGroupHosts(t); strings.Contains(hosts, drainPodFQDN(drainE2ETarget)) {
			t.Fatalf("the retired host is still a cluster member: %s", hosts)
		}
		if !work.succeeded() {
			t.Fatalf("the long request was interrupted: %s", work.output())
		}
		assertDrainEvents(ctx, t, client, "DynamicDrainStarted", "DynamicHAProxyDrained", "DynamicDrainWaitingForWork",
			"DynamicDrainReady", "DynamicHostRetired", "DynamicPodDeletionAuthorized", "DynamicDrainCompleted")
		return ctx
	})

	feature.Assess("A timed out drain blocks deletion until an explicit retry", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		setDrainTimeout(ctx, t, client, 20)
		setDrainReplicas(ctx, t, client, 2)
		waitForDrainGroupIdle(ctx, t, client, 2)
		waitForTargetAppServices(t)

		work := startLongRequest(t, drainE2ETarget, 50)
		defer work.wait(t)
		waitForActiveRequest(t)
		setDrainReplicas(ctx, t, client, 1)
		waitForDrain(ctx, t, client, "Blocked by timeout", drainE2EPhaseTimeout, func(d *marklogicv1.DynamicDrainStatus) bool {
			return d.Phase == marklogicv1.DynamicDrainPhaseBlocked && d.Reason == "DynamicDrainTimedOut"
		})
		assertReplicasHeld(ctx, t, client, 2, 10*time.Second)
		assertClusterScaleInBlocked(ctx, t, client, metav1.ConditionTrue)

		work.wait(t)
		blocked := drainRecord(ctx, t, client)
		if blocked.Phase != marklogicv1.DynamicDrainPhaseBlocked {
			t.Fatalf("a timed out operation must stay blocked after the work finished: %+v", blocked)
		}
		setDrainTimeout(ctx, t, client, 300)
		annotateDrainRetry(ctx, t, client, blocked.OperationID+"/e2e-1")
		waitForDrain(ctx, t, client, "Completed after retry", drainE2EPhaseTimeout, func(d *marklogicv1.DynamicDrainStatus) bool {
			return d.Phase == marklogicv1.DynamicDrainPhaseCompleted && d.Attempt == blocked.Attempt+1
		})
		assertClusterScaleInBlocked(ctx, t, client, metav1.ConditionFalse)
		return ctx
	})

	feature.Assess("Raising replicas cancels a drain before retirement", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		setDrainReplicas(ctx, t, client, 2)
		waitForDrainGroupIdle(ctx, t, client, 2)
		waitForTargetAppServices(t)
		targetUID := drainPodUID(ctx, t, client, drainE2ETarget)

		work := startLongRequest(t, drainE2ETarget, 45)
		defer work.wait(t)
		waitForActiveRequest(t)
		setDrainReplicas(ctx, t, client, 1)
		waitForDrain(ctx, t, client, "WaitingForWork", drainE2EPhaseTimeout, func(d *marklogicv1.DynamicDrainStatus) bool {
			return d.Phase == marklogicv1.DynamicDrainPhaseWaitingForWork
		})
		setDrainReplicas(ctx, t, client, 2)
		waitForDrain(ctx, t, client, "Cancelled", drainE2EPhaseTimeout, func(d *marklogicv1.DynamicDrainStatus) bool {
			return d.Phase == marklogicv1.DynamicDrainPhaseCancelled
		})
		if uid := drainPodUID(ctx, t, client, drainE2ETarget); uid != targetUID {
			t.Fatalf("cancellation must keep the same pod; UID %s, want %s", uid, targetUID)
		}
		if !strings.Contains(committedHAProxyConfig(ctx, t, client), drainPodFQDN(drainE2ETarget)) {
			t.Fatal("cancellation must restore the HAProxy route")
		}
		if hosts := drainGroupHosts(t); !strings.Contains(hosts, drainPodFQDN(drainE2ETarget)) {
			t.Fatalf("the host must remain a cluster member: %s", hosts)
		}
		return ctx
	})

	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		if t.Failed() {
			out, _ := exec.Command("kubectl", "-n", drainE2ENamespace, "get", "marklogicgroup", drainE2EDynamicGroup, "-o", "yaml").CombinedOutput()
			t.Logf("dynamic group:\n%s", out)
		}
		client := c.Client()
		if err := client.Resources().Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drainE2ENamespace}}); err != nil && !apierrors.IsNotFound(err) {
			t.Logf("Warning: failed to delete namespace %s: %v", drainE2ENamespace, err)
		}
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

func createDrainCluster(ctx context.Context, client klient.Client) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drainE2ENamespace, Labels: namespaceLabels()}}
	if err := client.Resources().Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create namespace: %w", err)
	}
	cluster := &marklogicv1.MarklogicCluster{
		TypeMeta:   metav1.TypeMeta{APIVersion: "marklogic.progress.com/v1", Kind: "MarklogicCluster"},
		ObjectMeta: metav1.ObjectMeta{Name: drainE2EClusterName, Namespace: drainE2ENamespace},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image:       dynamicHostTestImage(),
			Auth:        &marklogicv1.AdminAuth{AdminUsername: &adminUsername, AdminPassword: &adminPassword},
			Persistence: &marklogicv1.Persistence{Enabled: false, Size: "10Gi"},
			HAProxy: &marklogicv1.HAProxy{
				Enabled: true, ReplicaCount: 1, PathBasedRouting: ptr.To(false),
				AppServers: []marklogicv1.AppServers{{Name: "app-service", Port: 8000, Path: "/console"}},
			},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{Name: drainE2EBootstrapGroup, Replicas: ptr.To(int32(1)), IsBootstrap: true},
				{
					Name: drainE2EDynamicGroup, Replicas: ptr.To(int32(2)), IsDynamic: true,
					GroupConfig: &marklogicv1.GroupConfig{Name: drainE2EDynamicGroup, EnableXdqpSsl: ptr.To(true)},
					Dynamic:     &marklogicv1.DynamicGroupConfig{TokenDuration: "PT15M", DrainTimeoutSeconds: ptr.To(int32(300))},
				},
			},
		},
	}
	if err := client.Resources(drainE2ENamespace).Create(ctx, cluster); err != nil {
		return fmt.Errorf("create MarklogicCluster: %w", err)
	}
	return nil
}

func drainPodFQDN(pod string) string {
	return fmt.Sprintf("%s.%s.%s.svc.cluster.local", pod, drainE2EDynamicGroup, drainE2ENamespace)
}

func drainGroup(ctx context.Context, t *testing.T, client klient.Client) *marklogicv1.MarklogicGroup {
	t.Helper()
	group := &marklogicv1.MarklogicGroup{}
	if err := client.Resources(drainE2ENamespace).Get(ctx, drainE2EDynamicGroup, drainE2ENamespace, group); err != nil {
		t.Fatalf("get dynamic group: %v", err)
	}
	return group
}

func drainRecord(ctx context.Context, t *testing.T, client klient.Client) *marklogicv1.DynamicDrainStatus {
	t.Helper()
	group := drainGroup(ctx, t, client)
	if group.Status.Dynamic == nil || group.Status.Dynamic.Drain == nil {
		return nil
	}
	return group.Status.Dynamic.Drain
}

func waitForDrainGroupIdle(ctx context.Context, t *testing.T, client klient.Client, replicas int32) {
	t.Helper()
	deadline := time.Now().Add(drainE2EReadyTimeout)
	for time.Now().Before(deadline) {
		group := &marklogicv1.MarklogicGroup{}
		if err := client.Resources(drainE2ENamespace).Get(ctx, drainE2EDynamicGroup, drainE2ENamespace, group); err == nil && group.Status.Dynamic != nil {
			status := group.Status.Dynamic
			drainActive := status.Drain != nil && status.Drain.Phase != marklogicv1.DynamicDrainPhaseCompleted && status.Drain.Phase != marklogicv1.DynamicDrainPhaseCancelled
			if status.Phase == "Idle" && status.DesiredReplicas == replicas && status.ReadyReplicas == replicas && !drainActive {
				return
			}
		}
		time.Sleep(drainE2EPoll)
	}
	t.Fatalf("dynamic group did not reach Idle with %d ready replicas", replicas)
}

func waitForDrain(ctx context.Context, t *testing.T, client klient.Client, description string, timeout time.Duration, done func(*marklogicv1.DynamicDrainStatus) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *marklogicv1.DynamicDrainStatus
	for time.Now().Before(deadline) {
		if drain := drainRecord(ctx, t, client); drain != nil {
			last = drain
			if done(drain) {
				return
			}
		}
		time.Sleep(drainE2EPoll)
	}
	t.Fatalf("drain did not reach %s; last record: %+v", description, last)
}

func setDrainReplicas(ctx context.Context, t *testing.T, client klient.Client, replicas int32) {
	t.Helper()
	updateDrainCluster(ctx, t, client, func(group *marklogicv1.MarklogicGroups) { group.Replicas = ptr.To(replicas) })
}

func setDrainTimeout(ctx context.Context, t *testing.T, client klient.Client, seconds int32) {
	t.Helper()
	updateDrainCluster(ctx, t, client, func(group *marklogicv1.MarklogicGroups) {
		if group.Dynamic == nil {
			group.Dynamic = &marklogicv1.DynamicGroupConfig{}
		}
		group.Dynamic.DrainTimeoutSeconds = ptr.To(seconds)
	})
}

func updateDrainCluster(ctx context.Context, t *testing.T, client klient.Client, mutate func(*marklogicv1.MarklogicGroups)) {
	t.Helper()
	for attempt := 0; attempt < 5; attempt++ {
		cluster := &marklogicv1.MarklogicCluster{}
		if err := client.Resources(drainE2ENamespace).Get(ctx, drainE2EClusterName, drainE2ENamespace, cluster); err != nil {
			t.Fatalf("get cluster: %v", err)
		}
		for _, group := range cluster.Spec.MarkLogicGroups {
			if group != nil && group.Name == drainE2EDynamicGroup {
				mutate(group)
			}
		}
		err := client.Resources(drainE2ENamespace).Update(ctx, cluster)
		if err == nil {
			return
		}
		if !apierrors.IsConflict(err) {
			t.Fatalf("update cluster: %v", err)
		}
	}
	t.Fatal("update cluster: too many conflicts")
}

func annotateDrainRetry(ctx context.Context, t *testing.T, client klient.Client, token string) {
	t.Helper()
	for attempt := 0; attempt < 5; attempt++ {
		group := drainGroup(ctx, t, client)
		if group.Annotations == nil {
			group.Annotations = map[string]string{}
		}
		group.Annotations["marklogic.progress.com/drain-retry"] = token
		err := client.Resources(drainE2ENamespace).Update(ctx, group)
		if err == nil {
			return
		}
		if !apierrors.IsConflict(err) {
			t.Fatalf("annotate group: %v", err)
		}
	}
	t.Fatal("annotate group: too many conflicts")
}

func drainStatefulSetReplicas(ctx context.Context, t *testing.T, client klient.Client) int32 {
	t.Helper()
	sts := &appsv1.StatefulSet{}
	if err := client.Resources(drainE2ENamespace).Get(ctx, drainE2EDynamicGroup, drainE2ENamespace, sts); err != nil {
		t.Fatalf("get StatefulSet: %v", err)
	}
	return *sts.Spec.Replicas
}

func assertReplicasHeld(ctx context.Context, t *testing.T, client klient.Client, replicas int32, duration time.Duration) {
	t.Helper()
	for end := time.Now().Add(duration); time.Now().Before(end); time.Sleep(drainE2EPoll) {
		if got := drainStatefulSetReplicas(ctx, t, client); got != replicas {
			t.Fatalf("StatefulSet replicas = %d before the drain authorized deletion, want %d", got, replicas)
		}
	}
}

func drainPodUID(ctx context.Context, t *testing.T, client klient.Client, name string) string {
	t.Helper()
	pod := &corev1.Pod{}
	if err := client.Resources(drainE2ENamespace).Get(ctx, name, drainE2ENamespace, pod); err != nil {
		t.Fatalf("get pod %s: %v", name, err)
	}
	return string(pod.UID)
}

func committedHAProxyConfig(ctx context.Context, t *testing.T, client klient.Client) string {
	t.Helper()
	configMap := &corev1.ConfigMap{}
	if err := client.Resources(drainE2ENamespace).Get(ctx, "marklogic-haproxy", drainE2ENamespace, configMap); err != nil {
		t.Fatalf("get HAProxy configuration: %v", err)
	}
	return configMap.Data["haproxy.cfg"]
}

func assertClusterScaleInBlocked(ctx context.Context, t *testing.T, client klient.Client, status metav1.ConditionStatus) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		cluster := &marklogicv1.MarklogicCluster{}
		if err := client.Resources(drainE2ENamespace).Get(ctx, drainE2EClusterName, drainE2ENamespace, cluster); err == nil {
			if condition := meta.FindStatusCondition(cluster.Status.Conditions, "DynamicScaleInBlocked"); condition != nil && condition.Status == status {
				return
			}
		}
		time.Sleep(drainE2EPoll)
	}
	t.Fatalf("cluster condition DynamicScaleInBlocked did not become %s", status)
}

func assertDrainEvents(ctx context.Context, t *testing.T, client klient.Client, reasons ...string) {
	t.Helper()
	events := &corev1.EventList{}
	if err := client.Resources(drainE2ENamespace).List(ctx, events); err != nil {
		t.Fatalf("list events: %v", err)
	}
	seen := map[string]bool{}
	for _, event := range events.Items {
		if event.InvolvedObject.Kind == "MarklogicGroup" && event.InvolvedObject.Name == drainE2EDynamicGroup {
			seen[event.Reason] = true
		}
	}
	for _, reason := range reasons {
		if !seen[reason] {
			t.Errorf("missing event %s", reason)
		}
	}
}

// managementCurl runs curl in the bootstrap pod with the admin credentials.
func managementCurl(t *testing.T, args string) string {
	t.Helper()
	out, err := utils.ExecCmdInPod(drainE2EBootstrapGroup+"-0", drainE2ENamespace, "marklogic-server",
		fmt.Sprintf("curl -sS --anyauth -u '%s:%s' %s", adminUsername, adminPassword, args))
	if err != nil {
		t.Fatalf("management request failed: %v", err)
	}
	return out
}

// createDynamicAppServices creates an App-Services server for the dynamic group so that the test can
// run requests directly on a dynamic host.
func createDynamicAppServices(t *testing.T) {
	t.Helper()
	body := `{"server-name":"App-Services","port":8000,"root":"/","content-database":"Documents","modules-database":"Modules",` +
		`"url-rewriter":"/MarkLogic/rest-api/8000-rewriter.xml","error-handler":"/MarkLogic/rest-api/error-handler.xqy","rewrite-resolves-globally":true}`
	out := managementCurl(t, fmt.Sprintf(`-w '%%{http_code}' -X POST -H 'Content-Type: application/json' -d '%s' 'http://localhost:8002/manage/v2/servers?group-id=%s&server-type=http'`, body, drainE2EDynamicGroup))
	if !strings.HasSuffix(strings.TrimSpace(out), "201") {
		t.Fatalf("creating App-Services for the dynamic group failed: %s", out)
	}
	waitForTargetAppServices(t)
}

// waitForTargetAppServices waits until a (re)joined target serves App-Services requests.
func waitForTargetAppServices(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		if out, err := evalOnHost(drainE2ETarget, "xdmp:host-name()"); err == nil && strings.Contains(out, drainPodFQDN(drainE2ETarget)) {
			return
		}
		time.Sleep(drainE2EPoll)
	}
	t.Fatal("App-Services did not become available on the dynamic host")
}

func evalOnHost(pod, query string) (string, error) {
	return utils.ExecCmdInPod(pod, drainE2ENamespace, "marklogic-server",
		fmt.Sprintf("curl -sS --anyauth -u '%s:%s' --data-urlencode 'xquery=%s' http://localhost:8000/v1/eval", adminUsername, adminPassword, query))
}

func drainGroupHosts(t *testing.T) string {
	t.Helper()
	return managementCurl(t, fmt.Sprintf("'http://localhost:8002/manage/v2/hosts?group-id=%s&format=json'", drainE2EDynamicGroup))
}

// waitForActiveRequest waits until the request listing counts the long request on the target.
func waitForActiveRequest(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		out := managementCurl(t, fmt.Sprintf("'http://localhost:8002/manage/v2/requests?group-id=%s&host-id=%s&format=json'", drainE2EDynamicGroup, drainPodFQDN(drainE2ETarget)))
		var listing struct {
			List struct {
				Summary struct {
					Total struct {
						Value int `json:"value"`
					} `json:"total-requests"`
				} `json:"list-summary"`
			} `json:"request-default-list"`
		}
		if json.Unmarshal([]byte(out), &listing) == nil && listing.List.Summary.Total.Value > 0 {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("the long request did not start on the target")
}

type longRequest struct {
	done   chan struct{}
	result string
	err    error
}

// startLongRequest occupies the target with a request that sleeps for the given seconds.
func startLongRequest(t *testing.T, pod string, seconds int) *longRequest {
	t.Helper()
	request := &longRequest{done: make(chan struct{})}
	go func() {
		defer close(request.done)
		request.result, request.err = evalOnHost(pod, fmt.Sprintf(`xdmp:sleep(%d), "drain-e2e-finished"`, seconds*1000))
	}()
	return request
}

func (r *longRequest) wait(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(5 * time.Minute):
		t.Error("the long request did not return")
	}
}

func (r *longRequest) succeeded() bool {
	<-r.done
	return r.err == nil && strings.Contains(r.result, "drain-e2e-finished")
}

func (r *longRequest) output() string {
	<-r.done
	if r.err != nil {
		return r.err.Error()
	}
	return r.result
}

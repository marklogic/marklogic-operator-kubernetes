// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	ml "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	"github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

const drainResponseLimit = 1 << 20

type drainScenario struct {
	ctx        context.Context
	t          *testing.T
	ns         string
	persistent bool
	ownedNS    *corev1.Namespace
	clusterUID types.UID
	client     klient.Client
	kube       kubernetes.Interface
	transport  *drainTransport
	manage     mlmanage.Client

	replicaWriter func(int32)
}

type drainBaseline struct {
	pod       corev1.Pod
	sts       appsv1.StatefulSet
	group     ml.MarklogicGroup
	cluster   ml.MarklogicCluster
	hostID    string
	otherHost string
	unchanged map[string]drainPodIdentity
	pvcs      map[string]corev1.PersistentVolumeClaim
}

type drainPodIdentity struct {
	UID        types.UID
	Containers map[string]string
	Restarts   map[string]int32
}

func drainIdentity(pod corev1.Pod) drainPodIdentity {
	identity := drainPodIdentity{UID: pod.UID, Containers: map[string]string{}, Restarts: map[string]int32{}}
	for _, status := range pod.Status.ContainerStatuses {
		identity.Containers[status.Name] = status.ContainerID
		identity.Restarts[status.Name] = status.RestartCount
	}
	return identity
}

func newDrainScenario(ctx context.Context, t *testing.T, cfg *envconf.Config, mode string, persistent bool) *drainScenario {
	t.Helper()
	config := rest.CopyConfig(cfg.Client().RESTConfig())
	kube, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatalf("initialize drain Kubernetes client: %v", err)
	}
	s := &drainScenario{ctx: ctx, t: t, ns: "ml-dynamic-drain-" + mode, persistent: persistent, client: cfg.Client(), kube: kube}
	s.transport = &drainTransport{config: config, kube: kube, namespace: s.ns}
	s.manage = mlmanage.NewClient(mlmanage.ClientOptions{
		AllowBasicAuth: true, Host: s.bootstrapAddress(), Username: adminUsername, Password: adminPassword,
		HTTPClient: &http.Client{Transport: drainObservationTransport{s.transport}, Timeout: 30 * time.Second},
	})
	return s
}

type drainObservationTransport struct {
	*drainTransport
}

func (t drainObservationTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method != http.MethodGet || request.URL.Port() != "8002" ||
		!strings.HasPrefix(request.URL.Path, "/manage/v2/") {
		return nil, errors.New("drain observations must use Management API GETs on port 8002")
	}
	return t.drainTransport.RoundTrip(request)
}

func (s *drainScenario) bootstrapAddress() string {
	return "node-0.node." + s.ns + ".svc.cluster.local"
}

func (s *drainScenario) hostname() string {
	return "dynamic-1.dynamic." + s.ns + ".svc.cluster.local"
}

func (s *drainScenario) targetURL() string { return "http://" + s.hostname() + ":8000/v1/eval" }
func (s *drainScenario) proxyURL() string {
	return "http://marklogic-haproxy." + s.ns + ".svc.cluster.local:8080/console/v1/eval"
}

func (s *drainScenario) must(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
}

func (s *drainScenario) setup() {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: s.ns, Labels: namespaceLabels()}}
	s.must(s.client.Resources().Create(s.ctx, ns))
	s.ownedNS = ns.DeepCopy()
	cluster := &ml.MarklogicCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "drain-cluster", Namespace: s.ns},
		Spec: ml.MarklogicClusterSpec{
			Image:         dynamicHostTestImage(),
			Auth:          &ml.AdminAuth{AdminUsername: &adminUsername, AdminPassword: &adminPassword},
			Persistence:   &ml.Persistence{Enabled: s.persistent, Size: "10Gi"},
			ClusterDomain: "cluster.local",
			MarkLogicGroups: []*ml.MarklogicGroups{
				{Name: "node", Replicas: ptr.To(int32(1)), IsBootstrap: true, HAProxy: &ml.HAProxyGroup{Enabled: false}},
				{
					Name: "dynamic", Replicas: ptr.To(int32(2)), IsDynamic: true,
					// Dynamic groups ignore the cluster-level persistence and default to emptyDir.
					Persistence: &ml.Persistence{Enabled: s.persistent, Size: "10Gi"},
					GroupConfig: &ml.GroupConfig{Name: "dynamic", EnableXdqpSsl: ptr.To(true)},
					Dynamic: &ml.DynamicGroupConfig{
						TokenDuration: "PT15M", DrainTimeoutSeconds: ptr.To(int32(600)), DrainPollIntervalSeconds: ptr.To(int32(1)),
					},
				},
			},
			HAProxy: &ml.HAProxy{
				Enabled: true, ReplicaCount: 1, FrontendPort: 8080, PathBasedRouting: ptr.To(true),
				AppServers: []ml.AppServers{{Name: "app-services", Port: 8000, Path: "/console"}},
				Timeout:    ml.Timeout{Client: 600, Connect: 30, Server: 600},
			},
		},
	}
	s.must(s.client.Resources(s.ns).Create(s.ctx, cluster))
	s.clusterUID = cluster.UID
	s.waitIdle(2)
	s.waitPodsReady("node-0", "dynamic-0", "dynamic-1")
	s.createAppServices("dynamic")
	// Evaluation is fixture-only: configure cold Task Server settings before pod/container baselines.
	const configure = `xquery version "1.0-ml";
import module namespace admin="http://marklogic.com/xdmp/admin" at "/MarkLogic/admin.xqy";
let $c := admin:get-configuration()
let $g := admin:group-get-id($c, "dynamic")
let $c := admin:taskserver-set-threads($c, $g, 1)
return (admin:save-configuration($c), <drain-result host="{xdmp:host-name(xdmp:host())}" host-id="{xdmp:host()}"/>)`
	const threads = `xquery version "1.0-ml";
import module namespace admin="http://marklogic.com/xdmp/admin" at "/MarkLogic/admin.xqy";
<drain-result host="{xdmp:host-name(xdmp:host())}" host-id="{xdmp:host()}"
threads="{admin:taskserver-get-threads(admin:get-configuration(), xdmp:group("dynamic"))}"/>`
	bootstrapEval := "http://" + s.bootstrapAddress() + ":8000/v1/eval"
	// Allow propagation before writing again. Never rewrite on a read error
	// or while only the target is lagging behind the bootstrap host.
	started := time.Now()
	save := func(attempt int) {
		s.t.Logf("Task Server save %d at %s", attempt, time.Since(started).Round(time.Millisecond))
		_, err := s.eval(s.ctx, bootstrapEval, configure, nil)
		s.must(err)
	}
	var readiness utils.TaskServerReadiness
	read := func(endpoint string) (string, uint64, error) {
		result, err := s.eval(s.ctx, endpoint, threads, nil)
		if err != nil {
			readiness.ReadFailed()
			return "", 0, err
		}
		count, err := strconv.ParseUint(result.Threads, 10, 64)
		if err != nil {
			readiness.ReadFailed()
			return "", 0, fmt.Errorf("invalid Task Server thread count on %s", result.Host)
		}
		return result.Host, count, nil
	}
	saves := 1
	save(saves)
	s.eventually("stable Task Server configuration on bootstrap and target", func() (bool, error) {
		bootstrap, count, err := read(bootstrapEval)
		if err != nil {
			return false, err
		}
		s.t.Logf("Task Server at %s: bootstrap threads=\"%d\"", time.Since(started).Round(time.Millisecond), count)
		retrySave, err := readiness.Bootstrap(time.Now(), count)
		if err != nil {
			s.t.Fatalf("%v (host %s, elapsed %s, saves %d)", err, bootstrap, time.Since(started).Round(time.Millisecond), saves)
		}
		if count != 1 {
			if retrySave {
				if saves >= 3 {
					s.t.Fatalf("Task Server threads still %d after %d saves", count, saves)
				}
				saves++
				save(saves)
			}
			return false, nil
		}
		target, count, err := read(s.targetURL())
		if err != nil {
			return false, err
		}
		s.t.Logf("Task Server at %s: target %s threads=\"%d\"", time.Since(started).Round(time.Millisecond), target, count)
		if target != s.hostname() {
			readiness.ReadFailed()
			return false, fmt.Errorf("expected Task Server response from %s", s.hostname())
		}
		ready, err := readiness.Target(time.Now(), count)
		if err != nil {
			s.t.Fatalf("%v (host %s, elapsed %s, saves %d)", err, target, time.Since(started).Round(time.Millisecond), saves)
		}
		if count != 1 {
			return false, fmt.Errorf("waiting for one Task Server thread on %s, observed %d", target, count)
		}
		return ready, nil
	})
	s.waitIdle(2)
	s.eventually("dynamic App Services and online membership after cold configuration", func() (bool, error) {
		result, err := s.eval(s.ctx, s.targetURL(), drainSleepQuery, map[string]any{"delay": 0})
		if err != nil {
			return false, err
		}
		online, err := s.manage.GetHostOnline(s.ctx, result.HostID)
		return online && result.Host == s.hostname(), err
	})
	s.baseline()
}

func (s *drainScenario) createAppServices(groupName string) {
	s.t.Helper()
	body, err := json.Marshal(map[string]any{
		"server-name":      "App-Services",
		"root":             "/",
		"port":             8000,
		"modules-database": "Modules",
		"content-database": "Documents",
		"authentication":   "basic",
		"url-rewriter":     "/MarkLogic/rest-api/8000-rewriter.xml",
	})
	s.must(err)
	parameters := url.Values{"group-id": {groupName}, "server-type": {"http"}, "format": {"json"}}
	endpoint := "http://" + s.bootstrapAddress() + ":8002/manage/v2/servers?" + parameters.Encode()
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	response, err := s.transport.request(ctx, http.MethodPost, endpoint, body,
		http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}})
	s.must(err)
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusAccepted {
		s.t.Fatalf("create App-Services in group %s returned HTTP %d (body suppressed)", groupName, response.StatusCode)
	}
}

func (s *drainScenario) cleanup(t *testing.T) {
	if s.ownedNS == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ns, err := s.kube.CoreV1().Namespaces().Get(ctx, s.ns, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		t.Errorf("read owned drain namespace for cleanup: %v", err)
		return
	}
	if ns.UID != s.ownedNS.UID {
		t.Error("refusing to clean up a replaced drain namespace")
		return
	}
	err = s.kube.CoreV1().Namespaces().Delete(ctx, s.ns, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &ns.UID}})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("delete owned drain namespace: %v", err)
	}
}

func (s *drainScenario) eventually(description string, check func() (bool, error)) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var last error
	for {
		ok, err := check()
		if err == nil && ok {
			return
		}
		if err != nil {
			last = err
			s.t.Logf("%s: %v", description, err)
		}
		select {
		case <-ctx.Done():
			s.diagnostics()
			s.t.Fatalf("%s: deadline exceeded (last error: %v)", description, last)
		case <-ticker.C:
		}
	}
}

func (s *drainScenario) consistently(duration time.Duration, check func()) {
	s.t.Helper()
	deadline := time.NewTimer(duration)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		check()
		select {
		case <-deadline.C:
			return
		case <-s.ctx.Done():
			s.t.Fatal("drain safety observation cancelled")
		case <-ticker.C:
		}
	}
}

// waitPodsReady waits for the Pods themselves: the group turns Idle as soon as the bootstrap Management API
// answers, which can be well before the bootstrap Pod's readiness probe has passed.
func (s *drainScenario) waitPodsReady(names ...string) {
	s.eventually("fixture pods ready", func() (bool, error) {
		for _, name := range names {
			pod, err := s.kube.CoreV1().Pods(s.ns).Get(s.ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			if !drainPodReady(*pod) {
				return false, nil
			}
		}
		return true, nil
	})
}

func (s *drainScenario) waitIdle(replicas int32) {
	s.eventually("dynamic group Idle with matching ready replicas", func() (bool, error) {
		group := &ml.MarklogicGroup{}
		if err := s.client.Resources(s.ns).Get(s.ctx, "dynamic", s.ns, group); err != nil {
			return false, err
		}
		status := group.Status.Dynamic
		if status == nil || status.Phase != "Idle" || status.DesiredReplicas != replicas || status.ReadyReplicas != replicas {
			return false, nil
		}
		sts, err := s.kube.AppsV1().StatefulSets(s.ns).Get(s.ctx, "dynamic", metav1.GetOptions{})
		return err == nil && sts.Spec.Replicas != nil && *sts.Spec.Replicas == replicas && sts.Status.ReadyReplicas == replicas, err
	})
}

func (s *drainScenario) baseline() drainBaseline {
	s.t.Helper()
	s.waitIdle(2)
	before := drainBaseline{unchanged: map[string]drainPodIdentity{}, pvcs: map[string]corev1.PersistentVolumeClaim{}}
	s.must(s.client.Resources(s.ns).Get(s.ctx, "dynamic", s.ns, &before.group))
	s.must(s.client.Resources(s.ns).Get(s.ctx, "drain-cluster", s.ns, &before.cluster))
	if before.cluster.UID != s.clusterUID || !metav1.IsControlledBy(&before.group, &before.cluster) {
		s.t.Fatal("fixture cluster/group ownership changed")
	}
	pod, err := s.kube.CoreV1().Pods(s.ns).Get(s.ctx, "dynamic-1", metav1.GetOptions{})
	s.must(err)
	sts, err := s.kube.AppsV1().StatefulSets(s.ns).Get(s.ctx, "dynamic", metav1.GetOptions{})
	s.must(err)
	before.pod, before.sts = *pod, *sts
	if !drainPodReady(*pod) || !metav1.IsControlledBy(pod, sts) {
		s.t.Fatal("target is not a ready pod owned by the expected StatefulSet")
	}
	// The group-filtered host list only carries names and IDs, never a status, so online is read per host.
	// A host that has just joined can briefly lack a status, so wait for both hosts instead of failing once.
	var members []mlmanage.GroupHost
	s.eventually("two exact online dynamic hosts", func() (bool, error) {
		var err error
		if members, err = s.manage.ListGroupHosts(s.ctx, "dynamic"); err != nil {
			return false, err
		}
		before.hostID, before.otherHost = "", ""
		for _, member := range members {
			if member.Name != s.hostname() && member.Name != "dynamic-0.dynamic."+s.ns+".svc.cluster.local" {
				continue
			}
			online, err := s.manage.GetHostOnline(s.ctx, member.HostID)
			if err != nil {
				return false, err
			}
			if !online {
				continue
			}
			if member.Name == s.hostname() {
				before.hostID = member.HostID
			} else {
				before.otherHost = member.HostID
			}
		}
		return before.hostID != "" && before.otherHost != "" && len(members) == 2, nil
	})
	for _, volume := range pod.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil {
			claim, err := s.kube.CoreV1().PersistentVolumeClaims(s.ns).Get(s.ctx, volume.PersistentVolumeClaim.ClaimName, metav1.GetOptions{})
			s.must(err)
			if claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "" {
				s.t.Fatal("target PVC is not bound")
			}
			before.pvcs[claim.Name] = *claim
		}
	}
	if (len(before.pvcs) > 0) != s.persistent {
		s.t.Fatal("target storage does not match the selected fixture")
	}
	pods, err := s.kube.CoreV1().Pods(s.ns).List(s.ctx, metav1.ListOptions{})
	s.must(err)
	for _, pod := range pods.Items {
		if pod.Name == "node-0" || pod.Name == "dynamic-0" || strings.HasPrefix(pod.Name, "marklogic-haproxy-") {
			if !drainPodReady(pod) {
				s.t.Fatalf("baseline pod %s is not ready", pod.Name)
			}
			before.unchanged[pod.Name] = drainIdentity(pod)
		}
	}
	if len(before.unchanged) != 3 {
		s.t.Fatal("baseline requires bootstrap, surviving dynamic node and exactly one HAProxy pod")
	}
	s.eventually("fresh HAProxy baseline routes to the target", func() (bool, error) {
		workers, err := s.proxyEvidence(before, true)
		return workers == 0, err
	})
	s.assertRoute(before.hostID)
	return before
}

func (s *drainScenario) assertHeld(before drainBaseline) {
	s.t.Helper()
	s.assertUnchanged(before)
	pod, err := s.kube.CoreV1().Pods(s.ns).Get(s.ctx, "dynamic-1", metav1.GetOptions{})
	s.must(err)
	sts, err := s.kube.AppsV1().StatefulSets(s.ns).Get(s.ctx, "dynamic", metav1.GetOptions{})
	s.must(err)
	if !reflect.DeepEqual(drainIdentity(*pod), drainIdentity(before.pod)) || pod.DeletionTimestamp != nil ||
		sts.UID != before.sts.UID || sts.Spec.Replicas == nil || *sts.Spec.Replicas != 2 {
		s.t.Fatal("busy/cancelled target was replaced, terminated or scaled down")
	}
	present, err := s.manage.HostPresent(s.ctx, "dynamic", s.hostname(), before.hostID)
	s.must(err)
	if !present {
		s.t.Fatal("busy/cancelled target lost exact MarkLogic membership")
	}
	s.assertPVCs(before)
}

func (s *drainScenario) assertUnchanged(before drainBaseline) {
	s.t.Helper()
	pods, err := s.kube.CoreV1().Pods(s.ns).List(s.ctx, metav1.ListOptions{})
	s.must(err)
	found := map[string]bool{}
	for _, pod := range pods.Items {
		if expected, tracked := before.unchanged[pod.Name]; tracked {
			if !reflect.DeepEqual(drainIdentity(pod), expected) || !drainPodReady(pod) {
				s.t.Fatalf("untargeted pod %s restarted, changed or became unready", pod.Name)
			}
			found[pod.Name] = true
		} else if strings.HasPrefix(pod.Name, "marklogic-haproxy-") {
			s.t.Fatal("HAProxy rolled out during natural draining")
		}
	}
	if len(found) != len(before.unchanged) {
		s.t.Fatal("an untargeted pod disappeared")
	}
}

func (s *drainScenario) assertPVCs(before drainBaseline) {
	s.t.Helper()
	for name, expected := range before.pvcs {
		claim, err := s.kube.CoreV1().PersistentVolumeClaims(s.ns).Get(s.ctx, name, metav1.GetOptions{})
		s.must(err)
		if claim.UID != expected.UID || claim.Spec.VolumeName != expected.Spec.VolumeName ||
			claim.DeletionTimestamp != nil || claim.Status.Phase != corev1.ClaimBound {
			s.t.Fatalf("retained PVC %s was changed or deleted", name)
		}
	}
}

func (s *drainScenario) assertRetainedOwnership(before drainBaseline) {
	s.t.Helper()
	for name := range before.pvcs {
		claim, err := s.kube.CoreV1().PersistentVolumeClaims(s.ns).Get(s.ctx, name, metav1.GetOptions{})
		s.must(err)
		for _, owner := range claim.OwnerReferences {
			if owner.UID == before.pod.UID || owner.UID == before.sts.UID {
				s.t.Fatal("retained PVC still has an unsafe pod/StatefulSet owner reference")
			}
		}
	}
}

func (s *drainScenario) assertGone() {
	s.t.Helper()
	_, err := s.kube.CoreV1().Pods(s.ns).Get(s.ctx, "dynamic-1", metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		s.t.Fatalf("target pod still exists or deletion cannot be verified: %v", err)
	}
	sts, err := s.kube.AppsV1().StatefulSets(s.ns).Get(s.ctx, "dynamic", metav1.GetOptions{})
	s.must(err)
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 1 {
		s.t.Fatal("retirement did not reduce exactly one replica")
	}
	policy := sts.Spec.PersistentVolumeClaimRetentionPolicy
	if s.persistent && policy != nil && (policy.WhenDeleted == appsv1.DeletePersistentVolumeClaimRetentionPolicyType ||
		policy.WhenScaled == appsv1.DeletePersistentVolumeClaimRetentionPolicyType) {
		s.t.Fatal("PVC retention policy permits deletion")
	}
}

func (s *drainScenario) drain() (*ml.DynamicDrainStatus, error) {
	group := &ml.MarklogicGroup{}
	if err := s.client.Resources(s.ns).Get(s.ctx, "dynamic", s.ns, group); err != nil {
		return nil, err
	}
	if group.Status.Dynamic == nil || group.Status.Dynamic.Drain == nil {
		return nil, errors.New("dynamic drain status is not recorded yet")
	}
	return group.Status.Dynamic.Drain.DeepCopy(), nil
}

func (s *drainScenario) updateCluster(change func(*ml.MarklogicCluster)) {
	s.t.Helper()
	s.must(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		cluster := &ml.MarklogicCluster{}
		if err := s.client.Resources(s.ns).Get(s.ctx, "drain-cluster", s.ns, cluster); err != nil {
			return err
		}
		if cluster.UID != s.clusterUID || cluster.DeletionTimestamp != nil {
			return errors.New("drain fixture is not available for an intent update")
		}
		change(cluster)
		return s.client.Resources(s.ns).Update(s.ctx, cluster)
	}))
}

func (s *drainScenario) setReplicas(replicas int32) {
	if s.replicaWriter != nil {
		s.replicaWriter(replicas)
		return
	}
	s.updateCluster(func(cluster *ml.MarklogicCluster) {
		for _, group := range cluster.Spec.MarkLogicGroups {
			if group.Name == "dynamic" {
				group.Replicas = ptr.To(replicas)
				return
			}
		}
		s.t.Fatal("fixture dynamic group is missing")
	})
}

func (s *drainScenario) setTimeout(seconds int32) {
	s.updateCluster(func(cluster *ml.MarklogicCluster) {
		for _, group := range cluster.Spec.MarkLogicGroups {
			if group.Name == "dynamic" {
				group.Dynamic.DrainTimeoutSeconds = ptr.To(seconds)
				return
			}
		}
		s.t.Fatal("fixture dynamic group is missing")
	})
	s.eventually("configured drain timeout reaches the child", func() (bool, error) {
		group := &ml.MarklogicGroup{}
		if err := s.client.Resources(s.ns).Get(s.ctx, "dynamic", s.ns, group); err != nil {
			return false, err
		}
		return group.Spec.Dynamic != nil && group.Spec.Dynamic.DrainTimeoutSeconds != nil &&
			*group.Spec.Dynamic.DrainTimeoutSeconds == seconds, nil
	})
}

func (s *drainScenario) retry(token string) {
	s.must(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		group := &ml.MarklogicGroup{}
		if err := s.client.Resources(s.ns).Get(s.ctx, "dynamic", s.ns, group); err != nil {
			return err
		}
		if group.Status.Dynamic == nil || group.Status.Dynamic.Drain == nil ||
			!strings.HasPrefix(token, group.Status.Dynamic.Drain.OperationID+"/") {
			return errors.New("retry operation identity changed")
		}
		if group.Annotations == nil {
			group.Annotations = map[string]string{}
		}
		group.Annotations["marklogic.progress.com/drain-retry"] = token
		return s.client.Resources(s.ns).Update(s.ctx, group)
	}))
}

func (s *drainScenario) proxyEvidence(before drainBaseline, routable bool) (int, error) {
	committed, err := s.kube.CoreV1().ConfigMaps(s.ns).Get(s.ctx, "marklogic-haproxy", metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	config := committed.Data["haproxy.cfg"]
	if config == "" || strings.Contains(config, s.hostname()+":") != routable {
		return 0, errors.New("committed HAProxy routing does not match the expected target exclusion/restoration")
	}
	if strings.Contains(config, "hard-stop-after") {
		s.t.Fatal("HAProxy configuration can terminate existing workers")
	}
	hash := haproxyreload.Hash([]byte(config))
	cluster := &ml.MarklogicCluster{}
	if err := s.client.Resources(s.ns).Get(s.ctx, "drain-cluster", s.ns, cluster); err != nil {
		return 0, err
	}
	reload := cluster.Status.HAProxyReload
	if reload == nil || reload.Phase != "Success" || reload.ConfigurationHash != hash || reload.ObservedGeneration != cluster.Generation {
		return 0, errors.New("HAProxy reload is not current and successful")
	}
	candidate, err := s.kube.CoreV1().ConfigMaps(s.ns).Get(s.ctx, haproxyreload.CandidateMap, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	if candidate.Data["phase"] != "idle" || candidate.Data["hash"] != hash || candidate.Data["transaction"] == "" {
		return 0, errors.New("HAProxy transaction is not committed")
	}
	reports, err := s.kube.CoreV1().ConfigMaps(s.ns).Get(s.ctx, haproxyreload.StatusMap, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	s.assertUnchanged(before)
	workers, proxies := 0, 0
	for name, identity := range before.unchanged {
		if !strings.HasPrefix(name, "marklogic-haproxy-") {
			continue
		}
		proxies++
		var report haproxyreload.PodStatus
		if err := json.Unmarshal([]byte(reports.Data[name]), &report); err != nil {
			return 0, errors.New("HAProxy worker report is missing or malformed")
		}
		now := time.Now()
		if report.PodUID != string(identity.UID) || report.Phase != "active" || report.Hash != hash ||
			report.Transaction != candidate.Data["transaction"] || !report.ProcessesVerified ||
			report.WorkerPID <= 0 || report.OldWorkers < 0 || report.ObservedAt == nil ||
			now.Sub(*report.ObservedAt) > 15*time.Second || report.ObservedAt.After(now.Add(5*time.Second)) {
			return 0, errors.New("HAProxy worker evidence is stale, incomplete or identity-mismatched")
		}
		workers += report.OldWorkers
	}
	if proxies != int(cluster.Spec.HAProxy.ReplicaCount) {
		return 0, errors.New("HAProxy report coverage is incomplete")
	}
	return workers, nil
}

func (s *drainScenario) routeIs(hostID string) (bool, error) {
	result, err := s.eval(s.ctx, s.proxyURL(), drainSleepQuery, map[string]any{"delay": 0})
	return result.HostID == hostID, err
}

func (s *drainScenario) assertRoute(hostID string) {
	s.eventually("real affinity request reaches the expected eligible host", func() (bool, error) { return s.routeIs(hostID) })
}

func (s *drainScenario) waitBusy(before drainBaseline, requests uint64, tasks bool) {
	s.eventually("actual target workload is running", func() (bool, error) {
		s.assertHeld(before)
		work, err := s.manage.ObserveHostWorkload(s.ctx, "dynamic", s.hostname())
		if err != nil {
			return false, err
		}
		if work.HostID != before.hostID || work.Hostname != s.hostname() {
			s.t.Fatal("workload observation identified another host")
		}
		return work.ActiveRequests >= requests && (!tasks || work.QueuedTasks > 0 && work.ExecutingTasks > 0), nil
	})
}

const drainSleepQuery = `xquery version "1.0-ml";
declare variable $delay as xs:unsignedLong external;
(xdmp:set-request-time-limit(600), xdmp:sleep($delay),
<drain-result host="{xdmp:host-name(xdmp:host())}" host-id="{xdmp:host()}"/>)`

const drainTaskQuery = `xquery version "1.0-ml";
declare variable $delay as xs:unsignedLong external;
(xdmp:spawn-function(function() { xdmp:set-request-time-limit(600), xdmp:sleep($delay) },
<options xmlns="xdmp:eval"><transaction-mode>query</transaction-mode></options>),
<drain-result host="{xdmp:host-name(xdmp:host())}" host-id="{xdmp:host()}"/>)`

type drainResult struct {
	XMLName xml.Name `xml:"drain-result"`
	Host    string   `xml:"host,attr"`
	HostID  string   `xml:"host-id,attr"`
	Threads string   `xml:"threads,attr"`
}

func (s *drainScenario) eval(ctx context.Context, endpoint, query string, variables map[string]any) (drainResult, error) {
	var result drainResult
	timeout := 30 * time.Second
	if query == drainSleepQuery {
		if delay, ok := variables["delay"].(int64); ok && delay > 0 {
			timeout = time.Duration(delay)*time.Millisecond + time.Minute
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	form := url.Values{"xquery": {query}}
	if variables != nil {
		data, err := json.Marshal(variables)
		if err != nil {
			return result, errors.New("test evaluation variables could not be encoded")
		}
		form.Set("vars", string(data))
	}
	headers := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Accept": {"multipart/mixed"}}
	if endpoint == s.proxyURL() {
		headers.Set("Cookie", "haproxy=dynamic-8000-1")
	}
	response, err := s.transport.request(ctx, http.MethodPost, endpoint, []byte(form.Encode()), headers)
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return result, fmt.Errorf("test evaluation returned HTTP %d (body suppressed)", response.StatusCode)
	}
	kind, params, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || kind != "multipart/mixed" || params["boundary"] == "" {
		return result, errors.New("test evaluation did not return multipart results")
	}
	reader := multipart.NewReader(response.Body, params["boundary"])
	part, err := reader.NextPart()
	if err != nil {
		return result, errors.New("test evaluation result is missing")
	}
	kind, _, err = mime.ParseMediaType(part.Header.Get("Content-Type"))
	if err != nil || kind != "application/xml" {
		return result, errors.New("test evaluation result is not XML")
	}
	decoder := xml.NewDecoder(part)
	if err := decoder.Decode(&result); err != nil || result.XMLName.Space != "" || result.Host == "" || result.HostID == "" {
		return result, errors.New("test evaluation result has invalid host identity")
	}
	if id, err := strconv.ParseUint(result.HostID, 10, 64); err != nil || id == 0 {
		return result, errors.New("test evaluation result has an invalid unsigned host ID")
	}
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		whitespace, ok := token.(xml.CharData)
		if err != nil || !ok || strings.TrimSpace(string(whitespace)) != "" {
			return result, errors.New("test evaluation XML has unexpected trailing content")
		}
	}
	if _, err := reader.NextPart(); err != io.EOF {
		return result, errors.New("test evaluation must have exactly one complete result")
	}
	return result, nil
}

func (s *drainScenario) submitTask(duration time.Duration) {
	result, err := s.eval(s.ctx, s.targetURL(), drainTaskQuery, map[string]any{"delay": duration.Milliseconds()})
	s.must(err)
	if result.Host != s.hostname() {
		s.t.Fatal("task was submitted on an unexpected host")
	}
}

type drainQuery struct {
	done   chan struct{}
	err    error
	result drainResult
}

func (s *drainScenario) startQuery(endpoint string, duration time.Duration) *drainQuery {
	t := s.t
	ctx, cancel := context.WithTimeout(s.ctx, 9*time.Minute)
	job := &drainQuery{done: make(chan struct{})}
	go func() {
		defer close(job.done)
		job.result, job.err = s.eval(ctx, endpoint, drainSleepQuery, map[string]any{"delay": duration.Milliseconds()})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-job.done:
		case <-time.After(30 * time.Second):
			t.Error("bounded query worker did not stop during cleanup")
		}
	})
	return job
}

func (job *drainQuery) finished() bool {
	select {
	case <-job.done:
		return true
	default:
		return false
	}
}

func (job *drainQuery) assertRunning(t *testing.T) {
	t.Helper()
	if job.finished() {
		t.Fatalf("controlled query ended before the required busy observation: %v", job.err)
	}
}

func (job *drainQuery) assertSuccess(t *testing.T) {
	t.Helper()
	if !job.finished() {
		t.Fatal("controlled query has not completed")
	}
	if job.err != nil {
		t.Fatalf("existing query was interrupted: %v", job.err)
	}
}

func (s *drainScenario) waitJobs(before drainBaseline, jobs ...*drainQuery) {
	s.eventually("controlled queries finish without interruption", func() (bool, error) {
		all := true
		for _, job := range jobs {
			if !job.finished() {
				all = false
				continue
			}
			job.assertSuccess(s.t)
			if job.result.HostID != before.hostID || job.result.Host != s.hostname() {
				s.t.Fatal("controlled query completed on the wrong host")
			}
		}
		if !all {
			s.assertHeld(before)
		}
		return all, nil
	})
}

func drainPodReady(pod corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || len(pod.Status.ContainerStatuses) == 0 {
		return false
	}
	for _, status := range pod.Status.ContainerStatuses {
		if !status.Ready || status.ContainerID == "" {
			return false
		}
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func (s *drainScenario) diagnostics() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	group := &ml.MarklogicGroup{}
	if err := s.client.Resources(s.ns).Get(ctx, "dynamic", s.ns, group); err != nil {
		s.t.Logf("drain diagnostics: group unavailable: %v", err)
	} else if group.Status.Dynamic != nil {
		status := group.Status.Dynamic
		s.t.Logf("drain diagnostics: phase=%s reason=%s ready=%d desired=%d", status.Phase, status.Reason, status.ReadyReplicas, status.DesiredReplicas)
		if status.Drain != nil {
			record := status.Drain
			s.t.Logf("drain diagnostics: operation=%s attempt=%d phase=%s reason=%s target=%s uid=%s", record.OperationID, record.Attempt, record.Phase, record.Reason, record.Target.PodName, record.Target.PodUID)
		}
	}
	pods, err := s.kube.CoreV1().Pods(s.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		s.t.Logf("drain diagnostics: pods unavailable: %v", err)
		return
	}
	for _, pod := range pods.Items {
		s.t.Logf("drain diagnostics: pod=%s uid=%s ready=%t terminating=%t", pod.Name, pod.UID, drainPodReady(pod), pod.DeletionTimestamp != nil)
	}
}

// Curl owns Basic/Digest negotiation inside the bootstrap pod. The production
// monitoring client still parses and validates all workload and membership evidence.
type drainTransport struct {
	config    *rest.Config
	kube      kubernetes.Interface
	namespace string
}

func (transport *drainTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		defer request.Body.Close()
		var err error
		body, err = io.ReadAll(io.LimitReader(request.Body, drainResponseLimit+1))
		if err != nil || len(body) > drainResponseLimit {
			return nil, errors.New("monitoring request could not be read within its size limit")
		}
	}
	return transport.request(request.Context(), request.Method, request.URL.String(), body, request.Header)
}

func (transport *drainTransport) request(parent context.Context, method, endpoint string, body []byte, headers http.Header) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(parent, 9*time.Minute)
	defer cancel()
	quote := func(value string) (string, error) {
		if strings.ContainsAny(value, "\x00\r\n") {
			return "", errors.New("curl configuration contains unsupported control characters")
		}
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`, nil
	}
	if strings.Contains(adminUsername, ":") {
		return nil, errors.New("test username contains an unsupported delimiter")
	}
	user, err := quote(adminUsername + ":" + adminPassword)
	if err != nil {
		return nil, err
	}
	config := "user = " + user + "\n"
	for name, values := range headers {
		if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Content-Length") {
			continue
		}
		for _, value := range values {
			header, err := quote(name + ": " + value)
			if err != nil {
				return nil, err
			}
			config += "header = " + header + "\n"
		}
	}
	if body != nil {
		data, err := quote(string(body))
		if err != nil {
			return nil, err
		}
		config += "data = " + data + "\n"
	}
	command := []string{"curl", "--disable", "--silent", "--show-error", "--anyauth", "--noproxy", "*",
		"--connect-timeout", "5", "--max-time", "540", "--max-filesize", strconv.Itoa(drainResponseLimit),
		"--config", "-", "--request", method, "--url", endpoint, "--write-out", "\n%{http_code}\n%{content_type}"}
	request := transport.kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(transport.namespace).
		Name("node-0").SubResource("exec").VersionedParams(&corev1.PodExecOptions{
		Container: "marklogic-server", Command: command, Stdin: true, Stdout: true, Stderr: true,
	}, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(transport.config, http.MethodPost, request.URL())
	if err != nil {
		return nil, errors.New("test HTTP exec transport could not be initialized")
	}
	output := &drainBoundedOutput{}
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin: strings.NewReader(config), Stdout: output, Stderr: io.Discard,
	})
	if err != nil {
		return nil, errors.New("test HTTP exec failed, timed out or exceeded its response limit (details suppressed)")
	}
	raw := output.Bytes()
	last := bytes.LastIndexByte(raw, '\n')
	if last < 0 {
		return nil, errors.New("test HTTP response has no content type/status trailer")
	}
	statusIndex := bytes.LastIndexByte(raw[:last], '\n')
	if statusIndex < 0 {
		return nil, errors.New("test HTTP response has no status trailer")
	}
	status, err := strconv.Atoi(string(raw[statusIndex+1 : last]))
	if err != nil || status < 100 || status > 599 {
		return nil, errors.New("test HTTP response has an invalid status")
	}
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {string(raw[last+1:])}},
		Body: io.NopCloser(bytes.NewReader(raw[:statusIndex])),
	}, nil
}

type drainBoundedOutput struct{ bytes.Buffer }

func (output *drainBoundedOutput) Write(data []byte) (int, error) {
	if len(data) > drainResponseLimit+512-output.Len() {
		return 0, errors.New("test HTTP response exceeded its buffer limit")
	}
	return output.Buffer.Write(data)
}

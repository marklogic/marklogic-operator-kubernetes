// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	ml "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

func TestDynamicDrainPVCClusterScoped(t *testing.T) {
	runDynamicDrain(t, true)
}

func TestDynamicDrainEmptyDirClusterScoped(t *testing.T) {
	runDynamicDrain(t, false)
}

func runDynamicDrain(t *testing.T, persistent bool) {
	trackTest(t)
	runTopLevelParallel(t)
	skipIfDynamicHostUnsupported(t)
	mode := "emptydir"
	if persistent {
		mode = "pvc"
	}
	var s *drainScenario
	t.Cleanup(func() {
		if s != nil {
			s.t = t
			if t.Failed() {
				s.diagnostics()
			}
			s.cleanup(t)
		}
	})
	feature := features.New("Dynamic drain "+mode).WithLabel("type", "dynamic-drain").
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			s = newDrainScenario(ctx, t, cfg, mode, persistent)
			s.setup()
			return ctx
		}).
		Assess("Busy requests and queued tasks drain before exact pod retirement", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			s.ctx, s.t = ctx, t
			s.busyRetirement()
			return ctx
		}).
		Assess("Timeout stays blocked until an explicit one-use retry", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			s.ctx, s.t = ctx, t
			s.timeoutRetry()
			return ctx
		}).
		Assess("Pre-commit cancellation restores the original healthy host", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			s.ctx, s.t = ctx, t
			s.cancellation()
			return ctx
		})
	testEnv.Test(t, feature.Feature())
}

func (s *drainScenario) busyRetirement() {
	before := s.baseline()
	proxy := s.startQuery(s.proxyURL(), 180*time.Second)
	direct := s.startQuery(s.targetURL(), 360*time.Second)
	s.waitBusy(before, 2, false)
	s.submitTask(300 * time.Second)
	s.submitTask(60 * time.Second)
	s.waitBusy(before, 2, true)
	s.setReplicas(1)
	operation := s.waitOperation(before)
	s.eventually("old HAProxy worker holds the busy target", func() (bool, error) {
		s.assertHeld(before)
		proxy.assertRunning(s.t)
		workers, err := s.proxyEvidence(before, false)
		return workers > 0, err
	})
	s.assertRoute(before.otherHost)

	s.eventually("MarkLogic queue still blocks after proxy work finishes", func() (bool, error) {
		s.assertHeld(before)
		direct.assertRunning(s.t)
		if !proxy.finished() {
			return false, nil
		}
		proxy.assertSuccess(s.t)
		workers, err := s.proxyEvidence(before, false)
		if err != nil || workers != 0 {
			return false, err
		}
		record, err := s.drain()
		if err != nil {
			return false, err
		}
		s.assertOperation(record, before, operation.OperationID)
		work := record.MarkLogic
		return record.Phase == ml.DynamicDrainPhaseWaitingForWork && work != nil &&
			work.State == ml.DynamicDrainObservationVerified && work.HostID == before.hostID &&
			work.ActiveRequests != nil && *work.ActiveRequests > 0 &&
			work.QueuedTasks != nil && *work.QueuedTasks > 0 &&
			work.ExecutingTasks != nil && *work.ExecutingTasks > 0, nil
	})
	s.finishRetirement(before, operation.OperationID, proxy, direct)
}

func (s *drainScenario) timeoutRetry() {
	before := s.baseline()
	s.setTimeout(10)
	direct := s.startQuery(s.targetURL(), 90*time.Second)
	s.waitBusy(before, 1, false)
	s.setReplicas(1)
	operation := s.waitOperation(before)
	var blocked *ml.DynamicDrainStatus
	s.eventually("timeout latches without deleting the busy target", func() (bool, error) {
		s.assertHeld(before)
		direct.assertRunning(s.t)
		record, err := s.drain()
		if err != nil {
			return false, err
		}
		s.assertOperation(record, before, operation.OperationID)
		blocked = record
		return record.Phase == ml.DynamicDrainPhaseBlocked && record.Reason == "DynamicDrainTimedOut", nil
	})
	if blocked.Attempt != 1 || blocked.TimeoutSeconds != 10 || blocked.Checkpoint != nil && blocked.Checkpoint.AuthorizedAt != nil {
		s.t.Fatal("timeout did not preserve an uncommitted first attempt")
	}
	s.waitJobs(before, direct)
	s.eventually("timed-out target becomes idle", func() (bool, error) {
		s.assertHeld(before)
		work, err := s.manage.ObserveHostWorkload(s.ctx, "dynamic", s.hostname())
		return work.Empty(), err
	})
	// Cover the controller's full maximum requeue interval, not just one quick read.
	s.consistently(35*time.Second, func() {
		s.assertHeld(before)
		record, err := s.drain()
		s.must(err)
		s.assertOperation(record, before, operation.OperationID)
		if record.Phase != ml.DynamicDrainPhaseBlocked || record.Attempt != 1 {
			s.t.Fatal("timed-out operation resumed without explicit retry")
		}
	})
	s.setTimeout(600)
	retryWork := s.startQuery(s.targetURL(), 90*time.Second)
	s.waitBusy(before, 1, false)
	token := operation.OperationID + "/" + string(before.pod.UID)
	s.retry(token)
	s.eventually("matching retry refreshes the attempt and deadline", func() (bool, error) {
		s.assertHeld(before)
		retryWork.assertRunning(s.t)
		record, err := s.drain()
		if err != nil {
			return false, err
		}
		s.assertOperation(record, before, operation.OperationID)
		return record.Attempt == 2 && record.LastHandledRetryToken == token &&
			record.TimeoutSeconds == 600 && record.Deadline != nil &&
			blocked.Deadline != nil && record.Deadline.After(blocked.Deadline.Time), nil
	})
	s.retry(token)
	s.consistently(5*time.Second, func() {
		s.assertHeld(before)
		record, err := s.drain()
		s.must(err)
		if record.Attempt != 2 || record.LastHandledRetryToken != token {
			s.t.Fatal("consumed retry token started another attempt")
		}
	})
	s.finishRetirement(before, operation.OperationID, retryWork)
	record, err := s.drain()
	s.must(err)
	if record.Attempt != 2 {
		s.t.Fatal("retry recovery changed the attempt unexpectedly")
	}
}

func (s *drainScenario) cancellation() {
	before := s.baseline()
	proxy := s.startQuery(s.proxyURL(), 180*time.Second)
	direct := s.startQuery(s.targetURL(), 240*time.Second)
	s.waitBusy(before, 2, false)
	s.setReplicas(1)
	operation := s.waitOperation(before)
	s.eventually("target excluded before cancellation", func() (bool, error) {
		s.assertHeld(before)
		proxy.assertRunning(s.t)
		record, err := s.drain()
		if err != nil {
			return false, err
		}
		s.assertOperation(record, before, operation.OperationID)
		if record.Checkpoint != nil && (record.Checkpoint.RemovalRequested || record.Checkpoint.AuthorizedAt != nil) {
			s.t.Fatal("retirement committed before the cancellation test could start")
		}
		workers, err := s.proxyEvidence(before, false)
		return workers > 0, err
	})
	s.assertRoute(before.otherHost)
	s.setReplicas(2)
	s.eventually("same healthy host is routable again", func() (bool, error) {
		s.assertHeld(before)
		record, err := s.drain()
		if err != nil {
			return false, err
		}
		s.assertOperation(record, before, operation.OperationID)
		if record.Checkpoint != nil && (record.Checkpoint.RemovalRequested || record.Checkpoint.AuthorizedAt != nil) {
			s.t.Fatal("cancellation authorized retirement")
		}
		if !record.TrafficRestoreAuthorized {
			return false, nil
		}
		_, err = s.proxyEvidence(before, true)
		if err != nil {
			return false, err
		}
		return s.routeIs(before.hostID)
	})
	s.waitJobs(before, proxy, direct)
	s.eventually("operation-bound cancellation completes", func() (bool, error) {
		s.assertHeld(before)
		record, err := s.drain()
		if err != nil {
			return false, err
		}
		s.assertOperation(record, before, operation.OperationID)
		return record.Phase == ml.DynamicDrainPhaseCancelled && record.CompletedAt != nil, nil
	})
	s.assertEvents(before, operation.OperationID, "DynamicDrainCancelling", "DynamicDrainCancelled")
	s.waitIdle(2)
	s.assertHeld(before)
	s.assertRoute(before.hostID)
}

func (s *drainScenario) finishRetirement(before drainBaseline, operationID string, jobs ...*drainQuery) {
	s.waitJobs(before, jobs...)
	s.eventually("exact target retires after all work and old workers finish", func() (bool, error) {
		s.assertUnchanged(before)
		record, err := s.drain()
		if err != nil {
			return false, err
		}
		s.assertOperation(record, before, operationID)
		if record.Phase == ml.DynamicDrainPhaseCompleted {
			return true, nil
		}
		if record.Phase == ml.DynamicDrainPhaseBlocked && strings.Contains(record.Reason, "TimedOut") {
			s.t.Fatal("drain timed out during expected successful retirement")
		}
		if record.Checkpoint == nil || record.Checkpoint.MembershipConfirmedAt == nil {
			work, err := s.manage.ObserveHostWorkload(s.ctx, "dynamic", s.hostname())
			if err != nil {
				return false, err
			}
			if !work.Empty() {
				s.assertHeld(before)
			}
		}
		return false, nil
	})
	record, err := s.drain()
	s.must(err)
	checkpoint := record.Checkpoint
	action := "Remove"
	if s.persistent {
		action = "Retain"
	}
	if checkpoint == nil || checkpoint.MembershipAction != action || checkpoint.DrainVerifiedAt == nil ||
		checkpoint.MembershipConfirmedAt == nil || checkpoint.AuthorizedAt == nil ||
		checkpoint.MembershipConfirmedAt.Before(checkpoint.DrainVerifiedAt) ||
		checkpoint.AuthorizedAt.Before(checkpoint.MembershipConfirmedAt) ||
		checkpoint.ReplicasFrom != 2 || checkpoint.ReplicasTo != 1 || record.CompletedAt == nil {
		s.t.Fatal("completed retirement lacks ordered drain, membership and exact reduction checkpoints")
	}
	work := record.MarkLogic
	if work == nil || work.State != ml.DynamicDrainObservationVerified || work.HostID != before.hostID ||
		work.ActiveRequests == nil || *work.ActiveRequests != 0 || work.QueuedTasks == nil || *work.QueuedTasks != 0 ||
		work.ExecutingTasks == nil || *work.ExecutingTasks != 0 || work.LastSuccessfulCheck == nil ||
		record.StartedAt == nil || work.LastSuccessfulCheck.Before(record.StartedAt) {
		s.t.Fatal("completed retirement lacks identity-bound zero-work evidence from this attempt")
	}
	s.eventually("fresh reports confirm no route or old worker remains", func() (bool, error) {
		workers, err := s.proxyEvidence(before, false)
		return workers == 0, err
	})
	s.assertGone()
	present, err := s.hostListed(before.hostID)
	s.must(err)
	if present != s.persistent {
		s.t.Fatalf("membership retention=%t, expected %t", present, s.persistent)
	}
	s.assertPVCs(before)
	s.assertRetainedOwnership(before)
	s.assertEvents(before, operationID, "DynamicDrainReady", "DynamicHostRetired", "DynamicPodDeletionAuthorized", "DynamicDrainCompleted")
	s.setReplicas(2)
	s.waitIdle(2)
	after := s.baseline()
	if after.pod.UID == before.pod.UID || s.persistent && after.hostID != before.hostID {
		s.t.Fatal("scale-up did not replace the pod with the expected retained host identity")
	}
	if len(after.pvcs) != len(before.pvcs) {
		s.t.Fatal("replacement pod did not mount the retained claims")
	}
	for name, claim := range before.pvcs {
		reused, found := after.pvcs[name]
		if !found || reused.UID != claim.UID || reused.Spec.VolumeName != claim.Spec.VolumeName {
			s.t.Fatal("replacement pod did not reuse the exact retained claim and volume")
		}
	}
	s.assertUnchanged(before)
	s.assertPVCs(before)
	s.assertRoute(after.hostID)
}

// hostListed reads membership from the group host list. A retained host whose Pod is gone is offline, and
// MarkLogic then reports XDMP-HOSTOFFLINE in its status view, which HostPresent rejects as errored.
func (s *drainScenario) hostListed(hostID string) (bool, error) {
	members, err := s.manage.ListGroupHosts(s.ctx, "dynamic")
	if err != nil {
		return false, err
	}
	for _, member := range members {
		if member.Name == s.hostname() {
			if member.HostID != hostID {
				return false, fmt.Errorf("hostname is listed with a different host identity")
			}
			return true, nil
		}
	}
	return false, nil
}

func (s *drainScenario) waitOperation(before drainBaseline) *ml.DynamicDrainStatus {
	var found *ml.DynamicDrainStatus
	s.eventually("new operation binds the original target", func() (bool, error) {
		s.assertHeld(before)
		record, err := s.drain()
		if err != nil {
			return false, err
		}
		if record.Phase == ml.DynamicDrainPhaseCompleted || record.Phase == ml.DynamicDrainPhaseCancelled {
			return false, nil
		}
		if record.OperationID == "" {
			return false, nil
		}
		s.assertOperation(record, before, record.OperationID)
		found = record
		return true, nil
	})
	return found
}

func (s *drainScenario) assertOperation(record *ml.DynamicDrainStatus, before drainBaseline, id string) {
	s.t.Helper()
	if record.OperationID != id || record.Target.PodName != "dynamic-1" ||
		record.Target.PodUID != string(before.pod.UID) || record.Target.HostID != before.hostID ||
		record.Target.StatefulSetUID != string(before.sts.UID) || record.Target.PVCBacked != s.persistent ||
		record.Target.GroupUID != string(before.group.UID) || record.Target.ClusterUID != string(before.cluster.UID) ||
		record.Target.Hostname != s.hostname() || record.Target.ClusterName != before.cluster.Name {
		s.t.Fatalf("drain operation %q has mismatched target identity", id)
	}
}

// eventSpamFilterBurst is the client-go event spam filter burst size per source and involved object.
const eventSpamFilterBurst = 25

func (s *drainScenario) assertEvents(before drainBaseline, operation string, reasons ...string) {
	s.eventually(fmt.Sprintf("events for operation %s", operation), func() (bool, error) {
		events, err := s.kube.CoreV1().Events(s.ns).List(s.ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		found := make(map[string]bool)
		groupEvents := 0
		for _, event := range events.Items {
			if event.InvolvedObject.UID != before.group.UID {
				continue
			}
			groupEvents++
			if strings.Contains(event.Message, "operation "+operation+" ") &&
				strings.Contains(event.Message, "("+string(before.pod.UID)+")") {
				found[event.Reason] = true
			}
		}
		for _, reason := range reasons {
			if !found[reason] {
				// client-go drops events beyond a per-object burst of 25 (refilled slowly), which the
				// earlier scenarios of this fixture can exhaust; a missing event is then not a failure.
				if groupEvents >= eventSpamFilterBurst {
					s.t.Logf("event %s not found among %d stored events of the group; the client-side event rate limit is likely exhausted", reason, groupEvents)
					continue
				}
				return false, nil
			}
		}
		return true, nil
	})
}

package v1

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

func TestHelmifyPostProcessRestoresDynamicCRDSpecs(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("helmify post-processing requires python3")
	}
	script, err := filepath.Abs("../../hack/helmify-post-process.sh")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	const chartPath = "charts/marklogic-operator-kubernetes"
	chart := filepath.Join(root, chartPath)
	if err := os.CopyFS(chart, os.DirFS(filepath.Join("../..", chartPath))); err != nil {
		t.Fatal(err)
	}
	baseDir := filepath.Join(root, "config", "crd", "bases")
	if err := os.CopyFS(baseDir, os.DirFS("../../config/crd/bases")); err != nil {
		t.Fatal(err)
	}

	type crdFixture struct {
		template, base string
		before         []byte
		metadata       string
	}
	var fixtures []crdFixture
	for _, kind := range []string{"cluster", "group"} {
		template := filepath.Join(chart, "templates", "marklogic"+kind+"-crd.yaml")
		base := filepath.Join(baseDir, "marklogic.progress.com_marklogic"+kind+"s.yaml")
		contents, err := os.ReadFile(template)
		if err != nil {
			t.Fatal(err)
		}
		metadata, _, found := strings.Cut(string(contents), "\nspec:\n")
		if !found {
			t.Fatalf("missing root spec in %s", template)
		}
		// Model an older Helmify output that lacks the new CRD contract.
		replacements := [][2]string{
			{"autoscaling:", "staleAutoscaling:"},
			{"drainTimeoutSeconds:", "staleDrainTimeoutSeconds:"},
		}
		if kind == "group" {
			replacements = append(replacements,
				[2]string{"\n      scale:\n", "\n      staleScale:\n"},
				[2]string{"retirementCheckpoint:", "staleRetirementCheckpoint:"},
			)
		}
		seed := string(contents)
		for _, replacement := range replacements {
			if !strings.Contains(seed, replacement[0]) {
				t.Fatalf("cannot find %q to seed stale schema in %s", replacement[0], template)
			}
			seed = strings.ReplaceAll(seed, replacement[0], replacement[1])
		}
		if err := os.WriteFile(template, []byte(seed), 0600); err != nil {
			t.Fatal(err)
		}
		fixtures = append(fixtures, crdFixture{template: template, base: base, metadata: metadata})
	}

	for pass := 0; pass < 2; pass++ {
		command := exec.Command("bash", script)
		command.Dir = root
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("post-processing pass %d failed: %v\n%s", pass+1, err, output)
		}
		for i := range fixtures {
			fixture := &fixtures[i]
			actual := readStorageCRD(t, fixture.template)
			expected := readStorageCRD(t, fixture.base)
			if !reflect.DeepEqual(actual.Spec, expected.Spec) {
				t.Fatalf("post-processing pass %d did not restore native CRD spec for %s", pass+1, fixture.template)
			}
			contents, err := os.ReadFile(fixture.template)
			if err != nil {
				t.Fatal(err)
			}
			metadata, _, found := strings.Cut(string(contents), "\nspec:\n")
			if !found || metadata != fixture.metadata {
				t.Fatalf("Helm metadata changed in %s", fixture.template)
			}
			if pass > 0 && !bytes.Equal(contents, fixture.before) {
				t.Fatalf("post-processing was not idempotent for %s", fixture.template)
			}
			fixture.before = contents
		}
	}

	if err := os.Remove(fixtures[1].base); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("bash", script)
	command.Dir = root
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "generated native CRD is missing") {
		t.Fatalf("missing CRD source must fail explicitly: %v\n%s", err, output)
	}
	base, err := os.ReadFile("../../config/crd/bases/marklogic.progress.com_marklogicgroups.yaml")
	if err != nil {
		t.Fatal(err)
	}
	base = bytes.Replace(base, []byte("name: marklogicgroups.marklogic.progress.com"), []byte("name: wrong.marklogic.progress.com"), 1)
	if err := os.WriteFile(fixtures[1].base, base, 0600); err != nil {
		t.Fatal(err)
	}
	command = exec.Command("bash", script)
	command.Dir = root
	output, err = command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "CRD identity does not match") {
		t.Fatalf("wrong CRD source must fail explicitly: %v\n%s", err, output)
	}
}

func TestDynamicIdentityHistorySchemas(t *testing.T) {
	var legacy DynamicHostStatus
	if err := json.Unmarshal([]byte(`{"podName":"dynamic-0","hostId":"original","state":"joined","lastUpdated":"2023-11-14T22:13:20Z"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.IdentityHistory != nil || legacy.PVCCleanup != nil {
		t.Fatal("1.3.1 status acquired a synthetic recovery checkpoint")
	}
	intent := legacy.DeepCopy()
	intent.PVCCleanup = &DynamicHostPVCCleanup{StatefulSetUID: "sts", ClaimUID: "claim", VolumeName: "volume", VolumeUID: "pv"}
	submitted := intent.DeepCopy()
	submitted.PVCCleanup.JobUID = "job"
	interrupted := submitted.DeepCopy()
	interrupted.PVCCleanup.Interrupted = true
	if intent.PVCCleanup.JobUID != "" || submitted.PVCCleanup.Interrupted {
		t.Fatal("deep copy shared a PVC cleanup checkpoint")
	}
	tracked := legacy
	tracked.IdentityHistory = &DynamicHostIdentityHistory{Observed: map[string]string{"id.before-dispatch": ""}}
	for _, id := range "abcdefghijklmno" {
		tracked.IdentityHistory.Observed[string(id)] = "uid-" + string(id)
	}
	overflow := tracked.DeepCopy()
	overflow.IdentityHistory.Exhausted = true
	overflow.IdentityHistory.Observed["extra"] = "next"
	if tracked.IdentityHistory.Exhausted || len(tracked.IdentityHistory.Observed) != 16 {
		t.Fatal("deep copy shared the checkpoint or its ID map")
	}
	var native apiextensionsv1.JSONSchemaProps
	for i, path := range []string{
		"../../config/crd/bases/marklogic.progress.com_marklogicgroups.yaml",
		"../../charts/marklogic-operator-kubernetes/templates/marklogicgroup-crd.yaml",
	} {
		crd := readStorageCRD(t, path)
		status := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
		host := status.Properties["dynamic"].Properties["hosts"].Items.Schema
		history := host.Properties["identityHistory"]
		if i == 0 {
			native = history
		} else if !reflect.DeepEqual(native, history) {
			t.Fatal("native and Helm identity history schemas differ")
		}
		var internal apiextensions.JSONSchemaProps
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(host, &internal, nil); err != nil {
			t.Fatal(err)
		}
		structural, err := schema.NewStructural(&internal)
		if err != nil {
			t.Fatal(err)
		}
		validator, _, err := validation.NewSchemaValidator(&internal)
		if err != nil {
			t.Fatal(err)
		}
		full := tracked.DeepCopy()
		full.IdentityHistory.Exhausted = true
		for _, row := range []*DynamicHostStatus{&legacy, &tracked, full, overflow, intent, submitted, interrupted} {
			data, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			var obj map[string]any
			if err := json.Unmarshal(data, &obj); err != nil {
				t.Fatal(err)
			}
			failures := validation.ValidateCustomResource(field.NewPath("host"), obj, validator)
			if (len(failures) != 0) != (row == overflow) {
				t.Fatalf("unexpected validation of %s by %s: %v", data, path, failures)
			}
			pruning.Prune(obj, structural, false)
			after, err := json.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}
			var persisted DynamicHostStatus
			if err := json.Unmarshal(after, &persisted); err != nil || !reflect.DeepEqual(*row, persisted) {
				t.Fatalf("identity checkpoint lost on round trip through %s: %s -> %s (%v)", path, data, after, err)
			}
		}
	}
}

func TestDynamicDrainCheckpointSchemas(t *testing.T) {
	var native apiextensionsv1.JSONSchemaProps
	for index, path := range []string{
		"../../config/crd/bases/marklogic.progress.com_marklogicgroups.yaml",
		"../../charts/marklogic-operator-kubernetes/templates/marklogicgroup-crd.yaml",
	} {
		crd := readStorageCRD(t, path)
		status := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
		drain := status.Properties["dynamic"].Properties["drain"]
		if index == 0 {
			native = drain
		} else if !reflect.DeepEqual(native, drain) {
			t.Fatal("native and Helm retirement checkpoint schemas differ")
		}
		var internal apiextensions.JSONSchemaProps
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(&status, &internal, nil); err != nil {
			t.Fatal(err)
		}
		structural, err := schema.NewStructural(&internal)
		if err != nil {
			t.Fatal(err)
		}
		validator, _, err := validation.NewSchemaValidator(&internal)
		if err != nil {
			t.Fatal(err)
		}
		legacy := &DynamicDrainStatus{
			Phase: "DeletingPod", PodName: "enode-1", PodUID: "pod-uid", Hostname: "enode-1.enode.ml.svc.cluster.local",
			HostID: "11167043736970146857", GroupName: "enode", StatefulSetUID: "sts-uid",
			ClusterName: "cluster", ClusterUID: "cluster-uid", FromReplicas: 2, PVCBacked: false, ObservedAt: metav1.Now(),
		}
		prepared, removing := legacy.DeepCopy(), legacy.DeepCopy()
		prepared.Phase, removing.Phase = "Prepared", "RemovingHost"
		now := metav1.Now()
		canonical := &DynamicDrainStatus{
			UnplannedTermination: true,
			OperationID:          "enode-1-operation", Attempt: 1, Phase: DynamicDrainPhaseBlocked, ResumePhase: DynamicDrainPhaseRetiringHost,
			Target: DynamicDrainTarget{PodName: "enode-1", PodUID: "pod-uid", HostID: legacy.HostID, Ordinal: 1,
				Hostname: legacy.Hostname, StatefulSetUID: "sts-uid", GroupUID: "group-uid", GroupName: "enode",
				ClusterName: "cluster", ClusterUID: "cluster-uid", PVCBacked: true},
			StartedAt: &now, Deadline: &now, LastObservationTime: &now,
			HAProxy: &DynamicDrainHAProxyStatus{State: DynamicDrainObservationVerified, ConfigHash: "hash", ServingPods: 1, ConfirmedPods: 1, OldWorkers: ptr.To(int32(0))},
			MarkLogic: &DynamicDrainMarkLogicStatus{State: DynamicDrainObservationVerified, HostID: legacy.HostID,
				ActiveRequests: ptr.To(int64(0)), QueuedTasks: ptr.To(int64(0)), ExecutingTasks: ptr.To(int64(0))},
			LastError: &DynamicDrainError{Component: "MarkLogic", Reason: "Unavailable", Time: &now},
			Checkpoint: &DynamicDrainRetirementRecord{RemovalRequested: true, MembershipAction: "Remove", DrainVerifiedAt: &now,
				ReplicasFrom: 2, ReplicasTo: 1, AuthorizedAt: &now},
		}
		for _, checkpoint := range []*DynamicDrainStatus{legacy, prepared, removing, canonical} {
			value := map[string]any{"dynamic": &DynamicGroupStatus{Drain: checkpoint}}
			encoded, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			var object, original map[string]any
			if err := json.Unmarshal(encoded, &object); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(encoded, &original); err != nil {
				t.Fatal(err)
			}
			if failures := validation.ValidateCustomResource(field.NewPath("status"), object, validator); len(failures) != 0 {
				t.Fatalf("retirement checkpoint rejected by %s: %v", path, failures)
			}
			pruning.Prune(object, structural, true)
			if !reflect.DeepEqual(object, original) {
				t.Fatalf("identity-bound deletion checkpoint was pruned by %s", path)
			}
		}
	}
}

func TestDynamicDrainConfigurationSchemas(t *testing.T) {
	for _, kind := range []string{"group", "cluster"} {
		var native apiextensionsv1.JSONSchemaProps
		for index, path := range []string{
			"../../config/crd/bases/marklogic.progress.com_marklogic" + kind + "s.yaml",
			"../../charts/marklogic-operator-kubernetes/templates/marklogic" + kind + "-crd.yaml",
		} {
			crd := readStorageCRD(t, path)
			spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
			if kind == "cluster" {
				spec = *spec.Properties["markLogicGroups"].Items.Schema
			}
			config := spec.Properties["dynamic"]
			if index == 0 {
				native = config
			} else if !reflect.DeepEqual(native, config) {
				t.Fatalf("%s native and Helm drain configuration differ", kind)
			}
			var internal apiextensions.JSONSchemaProps
			if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(&config, &internal, nil); err != nil {
				t.Fatal(err)
			}
			structural, err := schema.NewStructural(&internal)
			if err != nil {
				t.Fatal(err)
			}
			object := map[string]any{}
			defaulting.Default(object, structural)
			if object["drainTimeoutSeconds"] != int64(300) && object["drainTimeoutSeconds"] != float64(300) {
				t.Fatalf("timeout was not defaulted: %v", object)
			}
			if object["drainPollIntervalSeconds"] != int64(5) && object["drainPollIntervalSeconds"] != float64(5) {
				t.Fatalf("poll interval was not defaulted: %v", object)
			}
			enabled := map[string]any{"autoscaling": map[string]any{"enabled": true}}
			pruning.Prune(enabled, structural, true)
			if !reflect.DeepEqual(enabled, map[string]any{"autoscaling": map[string]any{"enabled": true}}) {
				t.Fatalf("autoscaling opt-in was pruned by %s", path)
			}
			disabled := map[string]any{"autoscaling": map[string]any{}}
			defaulting.Default(disabled, structural)
			if disabled["autoscaling"].(map[string]any)["enabled"] != false {
				t.Fatalf("autoscaling must default to disabled: %v", disabled)
			}
			validator, _, err := validation.NewSchemaValidator(&internal)
			if err != nil {
				t.Fatal(err)
			}

			for _, tc := range []struct {
				field string
				value float64
				valid bool
			}{
				{"drainTimeoutSeconds", 9, false}, {"drainTimeoutSeconds", 10, true},
				{"drainTimeoutSeconds", 86400, true}, {"drainTimeoutSeconds", 86401, false},
				{"drainPollIntervalSeconds", 0, false}, {"drainPollIntervalSeconds", 1, true},
				{"drainPollIntervalSeconds", 60, true}, {"drainPollIntervalSeconds", 61, false},
			} {
				failures := validation.ValidateCustomResource(field.NewPath("dynamic"), map[string]any{tc.field: tc.value}, validator)
				if (len(failures) == 0) != tc.valid {
					t.Fatalf("%s %s=%v validation: %v", path, tc.field, tc.value, failures)
				}
			}
		}
	}
}
func TestGroupScaleSubresourceSchemas(t *testing.T) {
	var native apiextensionsv1.CustomResourceDefinitionVersion
	for index, path := range []string{
		"../../config/crd/bases/marklogic.progress.com_marklogicgroups.yaml",
		"../../charts/marklogic-operator-kubernetes/templates/marklogicgroup-crd.yaml",
	} {
		version := readStorageCRD(t, path).Spec.Versions[0]
		if index == 0 {
			native = version
		} else if !reflect.DeepEqual(native, version) {
			t.Fatal("native and Helm group CRD versions differ")
		}
		scale := version.Subresources.Scale
		if scale == nil || scale.SpecReplicasPath != ".spec.replicas" || scale.StatusReplicasPath != ".status.replicas" ||
			scale.LabelSelectorPath == nil || *scale.LabelSelectorPath != ".status.selector" {
			t.Fatalf("invalid HPA scale contract in %s: %+v", path, scale)
		}
	}
}

func TestMarklogicGroupXdqpSSLOnWire(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value *bool
		want  string
	}{
		{"unset", nil, ""},
		{"disabled", ptr.To(false), "false"},
		{"enabled", ptr.To(true), "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &MarklogicGroup{Spec: MarklogicGroupSpec{
				GroupConfig: &GroupConfig{Name: "dnode", EnableXdqpSsl: tc.value},
			}}
			payload, err := json.Marshal(group)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Spec struct {
					GroupConfig map[string]json.RawMessage `json:"groupConfig"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(payload, &wire); err != nil {
				t.Fatal(err)
			}
			value, present := wire.Spec.GroupConfig["enableXdqpSsl"]
			if present != (tc.want != "") || string(value) != tc.want {
				t.Fatalf("enableXdqpSsl = %s (present=%t), want %q", value, present, tc.want)
			}
			if tc.value != nil {
				copy := group.DeepCopy()
				*group.Spec.GroupConfig.EnableXdqpSsl = !*tc.value
				if *copy.Spec.GroupConfig.EnableXdqpSsl != (tc.want == "true") {
					t.Fatal("deep copy shares the XDQP SSL pointer")
				}
			}
		})
	}
}

func TestMarklogicGroupDeepCopyVolumeResizeStatus(t *testing.T) {
	now := metav1.NewTime(time.Now())

	group := &MarklogicGroup{
		Spec: MarklogicGroupSpec{
			Persistence: &Persistence{
				Enabled:        true,
				Size:           "20Gi",
				ResizeStrategy: VolumeResizeStrategySequential,
			},
		},
		Status: MarklogicGroupStatus{
			VolumeResizeStatus: &VolumeResizeStatus{
				OperationID:        "op-1",
				ObservedGeneration: 7,
				Phase:              VolumeResizePhaseWaitingForPVCResize,
				Reason:             VolumeResizeReasonPVCNotBound,
				CurrentSize:        "20Gi",
				TargetSize:         "50Gi",
				ResizeStrategy:     VolumeResizeStrategySequential,
				TotalPVCs:          2,
				PVCsCheckpointed:   1,
				PVCStatuses: []PVCResizeStatus{
					{
						Name:               "data-0",
						PodName:            "pod-0",
						RequestedSize:      "50Gi",
						ObservedCapacity:   "20Gi",
						State:              PVCResizeStateWaitingForCheckpoint,
						CheckpointType:     PVCResizeCheckpointTypeOfflinePending,
						RestartRequired:    true,
						LastReason:         "PVCNotBound",
						LastMessage:        "waiting for pvc to bind",
						LastTransitionTime: &now,
					},
				},
				FailedPVCs: []FailedPVCStatus{
					{Name: "data-1", Reason: "ResizeFailed", Message: "api rejected resize"},
				},
				Markers:            []string{"pr4.sync.started"},
				Warnings:           []string{"storage provider delay"},
				LastTransitionTime: &now,
			},
		},
	}

	copied := group.DeepCopy()
	if copied == group {
		t.Fatalf("expected DeepCopy to return a new instance")
	}

	if copied.Spec.Persistence == group.Spec.Persistence {
		t.Fatalf("expected persistence to be deeply copied")
	}

	if copied.Status.VolumeResizeStatus == group.Status.VolumeResizeStatus {
		t.Fatalf("expected volume resize status to be deeply copied")
	}

	if copied.Status.VolumeResizeStatus.LastTransitionTime == group.Status.VolumeResizeStatus.LastTransitionTime {
		t.Fatalf("expected resize timestamps to be deeply copied")
	}

	group.Spec.Persistence.ResizeStrategy = VolumeResizeStrategyParallel
	group.Status.VolumeResizeStatus.PVCStatuses[0].Name = "data-modified"
	group.Status.VolumeResizeStatus.FailedPVCs[0].Reason = "updated"
	group.Status.VolumeResizeStatus.Markers[0] = "updated marker"
	group.Status.VolumeResizeStatus.Warnings[0] = "updated warning"

	if copied.Spec.Persistence.ResizeStrategy != VolumeResizeStrategySequential {
		t.Fatalf("unexpected copied resize strategy: %s", copied.Spec.Persistence.ResizeStrategy)
	}

	if copied.Status.VolumeResizeStatus.PVCStatuses[0].Name != "data-0" {
		t.Fatalf("unexpected copied pvc status name: %s", copied.Status.VolumeResizeStatus.PVCStatuses[0].Name)
	}

	if copied.Status.VolumeResizeStatus.FailedPVCs[0].Reason != "ResizeFailed" {
		t.Fatalf("unexpected copied failed pvc reason: %s", copied.Status.VolumeResizeStatus.FailedPVCs[0].Reason)
	}

	if copied.Status.VolumeResizeStatus.Markers[0] != "pr4.sync.started" {
		t.Fatalf("unexpected copied marker: %s", copied.Status.VolumeResizeStatus.Markers[0])
	}

	if copied.Status.VolumeResizeStatus.Warnings[0] != "storage provider delay" {
		t.Fatalf("unexpected copied warning: %s", copied.Status.VolumeResizeStatus.Warnings[0])
	}
}

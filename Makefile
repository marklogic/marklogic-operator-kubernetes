# Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

# VERSION defines the project version for the bundle.
# Update this value when you upgrade the version of your project.
# To re-generate a bundle for another specific version without changing the standard setup, you can:
# - use the VERSION as arg of the bundle target (e.g make bundle VERSION=0.0.2)
# - use environment variables to overwrite this value (e.g export VERSION=0.0.2)
VERSION ?= 1.4.0

# Tool Versions
KUSTOMIZE_VERSION ?= v5.5.0
CONTROLLER_TOOLS_VERSION ?= v0.19.0
ISTIO_VERSION ?= 1.31.3
OPERATOR_SDK_VERSION ?= v1.34.2
GOLANGCI_LINT_VERSION ?= v1.62.2

# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.36.2

# VERIFY_HUGE_PAGES defines if hugepages test is enabled or not for e2e test
VERIFY_HUGE_PAGES ?= false

export E2E_DOCKER_IMAGE ?= $(IMG)
export E2E_KUSTOMIZE_VERSION ?= $(KUSTOMIZE_VERSION)
export E2E_CONTROLLER_TOOLS_VERSION ?= $(CONTROLLER_TOOLS_VERSION)
export E2E_MARKLOGIC_IMAGE_VERSION ?= progressofficial/marklogic-db:12.1.0-ubi9-rootless-2.3.1
export FLUENT_BIT_IMAGE ?= fluent/fluent-bit:5.2.1
export E2E_KUBERNETES_VERSION ?= v1.36.6
export E2E_ISTIO_AMBIENT ?= false
export E2E_TEST_TIMEOUT ?= 60m
export E2E_HELM_TEST_TIMEOUT ?= 60m
export E2E_SETUP_ISTIO ?= true
# Enables t.Parallel() for top-level tests in ./test/e2e. Set false to force sequential execution.
export E2E_TOP_LEVEL_PARALLEL ?= true
# Caps concurrent top-level tests when E2E_TOP_LEVEL_PARALLEL=true. Minikube
# runs independent profile shards in parallel, so each shard defaults to one worker.
export E2E_TOP_LEVEL_PARALLELISM ?= 1

# MINIKUBE_PROFILE names the minikube cluster/profile targeted by the e2e-* targets below.
# Override it to run independent e2e suites in parallel against separate minikube instances,
# e.g. `make e2e-setup-minikube MINIKUBE_PROFILE=e2e-cluster` and
# `make e2e-setup-minikube MINIKUBE_PROFILE=e2e-namespace` can be started concurrently, and the
# matching `make e2e-test-cluster MINIKUBE_PROFILE=e2e-cluster` /
# `make e2e-test-helm-namespace MINIKUBE_PROFILE=e2e-namespace` pass an explicit Go
# client context. Their shell subprocesses also need a dedicated KUBECONFIG with
# that current context (the focused object-storage target prepares one below).
MINIKUBE_PROFILE ?= minikube
# Focused object-storage and dynamic-drain targets pin the Go client and all shell tools
# to this context using a temporary kubeconfig; the shared kubeconfig is unchanged.
E2E_CONTEXT ?= $(MINIKUBE_PROFILE)

# MINIKUBE_REUSE keeps an existing minikube profile ("shard") running instead of deleting and
# recreating it on every setup/cleanup call. Two profiles doing `minikube start`/`delete`
# concurrently on the same host can contend on host-level locks (e.g. iptables/docker network
# setup), which serializes the very parallelism MINIKUBE_PROFILE is meant to provide. With
# MINIKUBE_REUSE=true, e2e-setup-minikube checks the profile host state and starts it whenever
# it is not Running.
# and e2e-cleanup-minikube leaves it running (Kubernetes-level state is still reset by each
# suite's TestMain teardown), so parallel shards only pay the start/stop cost once.
MINIKUBE_REUSE ?= false

# Total number of start attempts, including the first attempt.
MINIKUBE_START_MAX_ATTEMPTS ?= 2

# Backward-compatible alias kept for existing CI jobs; interpreted as total attempts.
MINIKUBE_START_RETRIES ?=

# Effective total attempts used by minikube start logic.
MINIKUBE_START_ATTEMPTS := $(if $(strip $(MINIKUBE_START_RETRIES)),$(MINIKUBE_START_RETRIES),$(MINIKUBE_START_MAX_ATTEMPTS))

MINIKUBE_START_WAIT_TIMEOUT ?= 10m0s
MINIKUBE_START_RETRY_DELAY_SECONDS ?= 20
MINIKUBE_MEMORY_MB ?= 8192
MINIKUBE_CPUS ?= 2

MINIKUBE_START_PROFILE_WITH_RETRIES = start_minikube_profile() { \
	attempt=1; \
	while [ $$attempt -le $(MINIKUBE_START_ATTEMPTS) ]; do \
		echo "=====Starting minikube profile $(MINIKUBE_PROFILE) (attempt $$attempt/$(MINIKUBE_START_ATTEMPTS), timeout $(MINIKUBE_START_WAIT_TIMEOUT))====="; \
		if minikube -p $(MINIKUBE_PROFILE) start --driver=docker --kubernetes-version=$(E2E_KUBERNETES_VERSION) --memory=$(MINIKUBE_MEMORY_MB) --cpus=$(MINIKUBE_CPUS) --wait-timeout=$(MINIKUBE_START_WAIT_TIMEOUT); then \
			return 0; \
		fi; \
		echo "=====Minikube start failed for profile $(MINIKUBE_PROFILE) on attempt $$attempt; deleting profile before retry====="; \
		minikube -p $(MINIKUBE_PROFILE) delete || true; \
		attempt=$$((attempt + 1)); \
		if [ $$attempt -le $(MINIKUBE_START_ATTEMPTS) ]; then \
			echo "=====Retrying in $(MINIKUBE_START_RETRY_DELAY_SECONDS)s====="; \
			sleep $(MINIKUBE_START_RETRY_DELAY_SECONDS); \
		fi; \
	done; \
	return 1; \
}

# E2E_SCOPE selects which operator install mode `make e2e-test` validates by default.
# Namespace-scoped (Helm, scope.type=namespace) is the default going forward; set
# E2E_SCOPE=cluster to run the cluster-scoped (kustomize/ClusterRole) suite instead.
E2E_SCOPE ?= namespace
E2E_UPGRADE_SOURCE_VERSION ?= 1.3.1
E2E_UPGRADE_CLUSTER_TEST_TIMEOUT ?= 90m
E2E_UPGRADE_HELM_NAMESPACE_TEST_TIMEOUT ?= 75m
E2E_UPGRADE_CLEANUP_TIMEOUT ?= 15m

# EKS / ECR configuration for Jenkins EKS test environment.
# Set AWS_ACCOUNT_ID in the environment (or pass on the make command line).
# Example: make e2e-setup-eks AWS_ACCOUNT_ID=123456789012
# If not set, it is auto-derived via: aws sts get-caller-identity.
EKS_CLUSTER_NAME ?= jenkins-kube-ninjas
EKS_NODEGROUP_NAME ?= ml-worker
EKS_NODE_COUNT ?= 4
EKS_NODE_READY_TIMEOUT ?= 600
EKS_WAIT_FOR_SCALE_DOWN ?= true
EKS_REGION ?= us-west-1
AWS_ACCOUNT_ID ?= $(shell aws sts get-caller-identity --query Account --output text 2>/dev/null)
ECR_REGISTRY ?= $(AWS_ACCOUNT_ID).dkr.ecr.$(EKS_REGION).amazonaws.com
EKS_OPERATOR_TAG ?= $(VERSION)
ECR_OPERATOR_IMAGE ?= $(ECR_REGISTRY)/$(EKS_CLUSTER_NAME)/marklogic-kubernetes-operator:$(EKS_OPERATOR_TAG)
E2E_TEST_PARALLELISM ?= 4
# Keep -v local to plain go test. Passing it through gotestsum overrides
# go test -json's test2json framing when parallel tests print partial lines.
GO_TEST ?= go test -v


# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
ifneq ($(origin CHANNELS), undefined)
BUNDLE_CHANNELS := --channels=$(CHANNELS)
endif

# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
ifneq ($(origin DEFAULT_CHANNEL), undefined)
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
endif
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

# IMAGE_TAG_BASE defines the docker.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# marklogic.com/marklogic-operator-kubernetes-bundle:$VERSION and marklogic.com/marklogic-operator-kubernetes-catalog:$VERSION.
IMAGE_TAG_BASE ?= ml-docker-db-dev-tierpoint.bed-artifactory.bedford.progress.com/ml-marklogic-operator-dev/marklogic-operator-kubernetes

# BUNDLE_IMG defines the image:tag used for the bundle.
# You can use it as an arg. (E.g make bundle-build BUNDLE_IMG=<some-registry>/<project-name-bundle>:<tag>)
BUNDLE_IMG ?= $(IMAGE_TAG_BASE)-bundle:v$(VERSION)

# BUNDLE_GEN_FLAGS are the flags passed to the operator-sdk generate bundle command
BUNDLE_GEN_FLAGS ?= -q --overwrite --version $(VERSION) $(BUNDLE_METADATA_OPTS)

# USE_IMAGE_DIGESTS defines if images are resolved via tags or digests
# You can enable this value if you would like to use SHA Based Digests
# To enable set flag to true
USE_IMAGE_DIGESTS ?= false
ifeq ($(USE_IMAGE_DIGESTS), true)
	BUNDLE_GEN_FLAGS += --use-image-digests
endif

# Image URL to use all building/pushing image targets
# Image for dev: ml-marklogic-operator-dev.bed-artifactory.bedford.progress.com/marklogic-operator-kubernetes
IMG ?= progressofficial/marklogic-operator-kubernetes:$(VERSION)
LOCAL_E2E_IMG ?= marklogic-operator-kubernetes:e2e-local
E2E_UPGRADE_TARGET_IMAGE ?= $(LOCAL_E2E_IMG)


# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd:generateEmbeddedObjectMeta=true webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: kill-envtest
kill-envtest: ## Kill any stale envtest kube-apiserver and etcd processes left by interrupted test runs.
	@pkill -f "$(LOCALBIN)/k8s/.*/kube-apiserver" 2>/dev/null || true
	@pkill -f "$(LOCALBIN)/k8s/.*/etcd" 2>/dev/null || true

.PHONY: test
test: manifests generate fmt vet envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" $(GO_TEST) $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# Only the offline tests are safe in the unit stage. The same build tag
# includes the real upgrade scenarios and their destructive cleanup target.
.PHONY: test-upgrade-runner
test-upgrade-runner: ## Test upgrade safeguards with isolated CLI fixtures.
	$(GO_TEST) -tags upgradee2e -count=1 ./test -run '^Test(EKSUpgradeImage|CleanupFailsClosed|ReusedSuiteOutput|UpgradeCRDGuard)$$'

# The tests that drive a real HAProxy (hitless reload, rollback, recovery, connection preservation)
# skip when no haproxy binary is on PATH, so `make test` may not run them. This target runs them in
# the HAProxy image the operator deploys and fails, instead of skipping, if haproxy is missing.
HAPROXY_IMAGE ?= haproxytech/haproxy:alpine-3.4.9
HAPROXY_TEST_DIR = $(LOCALBIN)/haproxy-tests
.PHONY: test-haproxy-integration
test-haproxy-integration: ## Run the real-HAProxy integration tests inside the HAProxy image.
	mkdir -p $(HAPROXY_TEST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(shell go env GOARCH) go test -c -o $(HAPROXY_TEST_DIR)/haproxyreload.test ./pkg/haproxyreload
	CGO_ENABLED=0 GOOS=linux GOARCH=$(shell go env GOARCH) go test -c -o $(HAPROXY_TEST_DIR)/k8sutil.test ./pkg/k8sutil
	docker run --rm --entrypoint /tests/haproxyreload.test -e HAPROXY_INTEGRATION=required \
		-v $(abspath $(HAPROXY_TEST_DIR)):/tests:ro $(HAPROXY_IMAGE) -test.v -test.timeout 10m
	docker run --rm --entrypoint /tests/k8sutil.test -e HAPROXY_INTEGRATION=required \
		-v $(abspath $(HAPROXY_TEST_DIR)):/tests:ro $(HAPROXY_IMAGE) -test.v \
		-test.run 'TestGeneratedConfigurationPassesRealHAProxyValidation'

# Utilize minikube or modify the e2e tests to load the image locally, enabling compatibility with other vendors.
# To run specific e2e test with label, try 	go test -v ./test/e2e -count=1 -args --labels="type=tls-multi-node"
# MINIKUBE_PROFILE lets independent e2e runs target separate minikube clusters in parallel: each
# target below passes -context=$(MINIKUBE_PROFILE) to `go test` so the run is pinned to its own
# cluster regardless of kubectl's shared current-context.
.PHONY: e2e-test  ## Run e2e tests (default: namespace-scoped via Helm). Set E2E_SCOPE=cluster to run the cluster-scoped suite instead.
e2e-test:
ifeq ($(E2E_SCOPE), cluster)
	$(MAKE) e2e-test-cluster MINIKUBE_PROFILE=$(MINIKUBE_PROFILE)
else
	$(MAKE) e2e-test-helm-namespace MINIKUBE_PROFILE=$(MINIKUBE_PROFILE)
endif

# Istio ambient mode is installed once, on the same minikube profile used by every other
# e2e-test-* target (see e2e-setup-minikube). Tests opt in to Istio by labeling their own
# namespace with istio.io/dataplane-mode=ambient (see isIstioAmbientEnabled/namespaceLabels
# in test/e2e), so this no longer needs a dedicated cluster/shard.
.PHONY: e2e-test-istio  # Run Istio ambient mode e2e tests
e2e-test-istio:
	@echo "=====Running Istio ambient mode e2e tests"
	@if minikube -p $(MINIKUBE_PROFILE) status >/dev/null 2>&1; then \
		echo "=====Loading operator image $(IMG) into minikube profile $(MINIKUBE_PROFILE)====="; \
		minikube -p $(MINIKUBE_PROFILE) image load $(IMG); \
	else \
		echo "=====Minikube profile $(MINIKUBE_PROFILE) not found or not running; skipping image load====="; \
	fi
	IMG=$(IMG) E2E_ISTIO_AMBIENT=true $(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout 30m ./test/e2e -run "Test(Istio|NonIstio)" -context=$(MINIKUBE_PROFILE)

# NOTE: There is intentionally no `e2e-test-namespace` target here.
# The `test/e2e` suite always deploys the operator via `make deploy`
# (kustomize, ClusterRole/ClusterRoleBinding, secure metrics on :8443)
# inside its TestMain, and does not honor E2E_SCOPE_TYPE / E2E_METRICS_SECURE
# / WATCH_NAMESPACE patching. To validate namespace-scoped RBAC and the
# insecure HTTP metrics endpoint, use `e2e-test-helm-namespace` below,
# which installs the operator via the Helm chart with scope.type=namespace
# and is what `make e2e-test` runs by default.

.PHONY: e2e-test-cluster  ## Run e2e tests against a cluster-scoped operator install (kustomize, ClusterRole/ClusterRoleBinding)
e2e-test-cluster:
	@echo "=====Running cluster E2E (VERIFY_HUGE_PAGES=$(VERIFY_HUGE_PAGES))"
ifeq ($(VERIFY_HUGE_PAGES), true)
	bash test/scripts/with-hugepages.sh '$(MINIKUBE_PROFILE)' '$(IMG)' \
		$(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout $(E2E_TEST_TIMEOUT) ./test/e2e -verifyHugePages -context=$(MINIKUBE_PROFILE)
else
	@echo "=====Running e2e test without hugepages test"
	@if minikube -p $(MINIKUBE_PROFILE) status >/dev/null 2>&1; then \
		echo "=====Loading operator image $(IMG) into minikube profile $(MINIKUBE_PROFILE)====="; \
		minikube -p $(MINIKUBE_PROFILE) image load $(IMG); \
	else \
		echo "=====Minikube profile $(MINIKUBE_PROFILE) not found or not running; skipping image load====="; \
	fi
	IMG=$(IMG) $(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout $(E2E_TEST_TIMEOUT) ./test/e2e -context=$(MINIKUBE_PROFILE)
endif

.PHONY: e2e-test-helm-namespace  ## Run namespace-scoped e2e tests via Helm chart install (validates Role/RoleBinding, no ClusterRole, insecure metrics on :8080)
e2e-test-helm-namespace:
	@echo "=====Running namespace-scoped e2e tests via Helm chart====="
	@if minikube -p $(MINIKUBE_PROFILE) status >/dev/null 2>&1; then \
		echo "=====Loading operator image $(IMG) into minikube profile $(MINIKUBE_PROFILE)====="; \
		minikube -p $(MINIKUBE_PROFILE) image load $(IMG); \
	else \
		echo "=====Minikube profile $(MINIKUBE_PROFILE) not found or not running; skipping image load====="; \
	fi
	E2E_DOCKER_IMAGE=$(IMG) $(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout $(E2E_HELM_TEST_TIMEOUT) ./test/e2e-helm -context=$(MINIKUBE_PROFILE)

.PHONY: e2e-test-upgrade  ## Run both upgrade validation scenarios (cluster + namespace) and then reuse the matching e2e suites.
e2e-test-upgrade:
	@$(MAKE) e2e-test-upgrade-cluster IMG=$(IMG)
	@$(MAKE) e2e-test-upgrade-helm-namespace IMG=$(IMG)

.PHONY: e2e-test-upgrade-cluster  ## Run the cluster-scoped upgrade validation and then reuse the cluster-scoped e2e suite.
# NOTE: this target shells out directly to kubectl/helm, so it relies on kubectl's current-context
# (rather than an explicit --context flag) and is not safe to run concurrently against multiple
# MINIKUBE_PROFILE clusters from the same shell.
e2e-test-upgrade-cluster:
	@echo "=====Running cluster-scoped upgrade validation (minikube profile: $(MINIKUBE_PROFILE))====="
	@TARGET_IMG='$(E2E_UPGRADE_TARGET_IMAGE)'; \
	if minikube -p $(MINIKUBE_PROFILE) status >/dev/null 2>&1; then \
		if ! docker image inspect "$$TARGET_IMG" >/dev/null 2>&1; then \
			if docker image inspect '$(LOCAL_E2E_IMG)' >/dev/null 2>&1; then \
				echo "=====Requested image $$TARGET_IMG is not in local Docker; falling back to $(LOCAL_E2E_IMG) for minikube upgrade test====="; \
				TARGET_IMG='$(LOCAL_E2E_IMG)'; \
			else \
				echo "=====Requested image $$TARGET_IMG is not in local Docker and fallback image $(LOCAL_E2E_IMG) is unavailable====="; \
				exit 1; \
			fi; \
		fi; \
		echo "=====Loading operator image $$TARGET_IMG into minikube profile $(MINIKUBE_PROFILE)====="; \
		minikube -p $(MINIKUBE_PROFILE) image load "$$TARGET_IMG"; \
	else \
		echo "=====Minikube profile $(MINIKUBE_PROFILE) not found or not running; skipping image load====="; \
	fi; \
	E2E_UPGRADE_SOURCE_VERSION='$(E2E_UPGRADE_SOURCE_VERSION)' \
	E2E_UPGRADE_TARGET_IMAGE="$$TARGET_IMG" \
	E2E_MARKLOGIC_IMAGE_VERSION='$(E2E_MARKLOGIC_IMAGE_VERSION)' \
	$(GO_TEST) -tags upgradee2e -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout $(E2E_UPGRADE_CLUSTER_TEST_TIMEOUT) ./test -run '^TestUpgradeClusterScope$$'

.PHONY: e2e-test-upgrade-helm-namespace  ## Run the namespace-scoped upgrade validation and then reuse the Helm namespace-scoped e2e suite.
# NOTE: this target shells out directly to kubectl/helm, so it relies on kubectl's current-context
# (rather than an explicit --context flag) and is not safe to run concurrently against multiple
# MINIKUBE_PROFILE clusters from the same shell.
e2e-test-upgrade-helm-namespace:
	@echo "=====Running namespace-scoped upgrade validation (minikube profile: $(MINIKUBE_PROFILE))====="
	@TARGET_IMG='$(E2E_UPGRADE_TARGET_IMAGE)'; \
	if minikube -p $(MINIKUBE_PROFILE) status >/dev/null 2>&1; then \
		if ! docker image inspect "$$TARGET_IMG" >/dev/null 2>&1; then \
			if docker image inspect '$(LOCAL_E2E_IMG)' >/dev/null 2>&1; then \
				echo "=====Requested image $$TARGET_IMG is not in local Docker; falling back to $(LOCAL_E2E_IMG) for minikube upgrade test====="; \
				TARGET_IMG='$(LOCAL_E2E_IMG)'; \
			else \
				echo "=====Requested image $$TARGET_IMG is not in local Docker and fallback image $(LOCAL_E2E_IMG) is unavailable====="; \
				exit 1; \
			fi; \
		fi; \
		echo "=====Loading operator image $$TARGET_IMG into minikube profile $(MINIKUBE_PROFILE)====="; \
		minikube -p $(MINIKUBE_PROFILE) image load "$$TARGET_IMG"; \
	else \
		echo "=====Minikube profile $(MINIKUBE_PROFILE) not found or not running; skipping image load====="; \
	fi; \
	E2E_UPGRADE_SOURCE_VERSION='$(E2E_UPGRADE_SOURCE_VERSION)' \
	E2E_UPGRADE_TARGET_IMAGE="$$TARGET_IMG" \
	E2E_MARKLOGIC_IMAGE_VERSION='$(E2E_MARKLOGIC_IMAGE_VERSION)' \
	$(GO_TEST) -tags upgradee2e -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout $(E2E_UPGRADE_HELM_NAMESPACE_TEST_TIMEOUT) ./test -run '^TestUpgradeNamespaceScope$$'

.PHONY: e2e-test-upgrade-cleanup  ## Delete upgrade-test releases and namespaces, optionally filtered by E2E_UPGRADE_RUN_ID.
e2e-test-upgrade-cleanup:
	@echo "=====Cleaning upgrade-test resources====="
	E2E_UPGRADE_RUN_ID=$(E2E_UPGRADE_RUN_ID) \
	$(GO_TEST) -tags upgradee2e -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout $(E2E_UPGRADE_CLEANUP_TIMEOUT) ./test -run '^TestCleanupUpgradeResources$$'

.PHONY: e2e-test-volume-resize  ## Run ONLY the cluster-scoped volume resize test (two namespaces in parallel)
e2e-test-volume-resize:
	@echo "=====Running cluster-scoped volume-resize e2e test (parallel, 2 namespaces)====="
	IMG=$(IMG) $(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout 30m ./test/e2e -run TestVolumeResizeClusterScoped -context=$(MINIKUBE_PROFILE)

.PHONY: e2e-test-object-storage
e2e-test-object-storage: ## Run object-storage tests in E2E_SCOPE (namespace by default), pinned to E2E_CONTEXT.
	@set -eu; \
	case "$(E2E_SCOPE)" in \
		namespace) object_storage_package=./test/e2e-helm; object_storage_timeout='$(E2E_HELM_TEST_TIMEOUT)' ;; \
		cluster) object_storage_package=./test/e2e; object_storage_timeout='$(E2E_TEST_TIMEOUT)' ;; \
		*) echo 'E2E_SCOPE must be namespace or cluster'; exit 1 ;; \
	esac; \
	umask 077; \
	object_storage_kubeconfig=$$(mktemp "$${TMPDIR:-/tmp}/object-storage-kubeconfig.XXXXXX"); \
	trap 'rm -f "$$object_storage_kubeconfig"' EXIT HUP INT TERM; \
	$(KUBECTL) --context='$(E2E_CONTEXT)' config view --minify --flatten --raw > "$$object_storage_kubeconfig"; \
	export KUBECONFIG="$$object_storage_kubeconfig"; \
	$(KUBECTL) config use-context '$(E2E_CONTEXT)' >/dev/null; \
	IMG='$(IMG)' E2E_DOCKER_IMAGE='$(IMG)' \
	$(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout "$$object_storage_timeout" \
		"$$object_storage_package" -run '^TestObjectStorage' -args --labels='type=object-storage' --context='$(E2E_CONTEXT)'

.PHONY: e2e-test-object-storage-local
e2e-test-object-storage-local: ## Always build/load the candidate operator image into MINIKUBE_PROFILE, then run focused object-storage tests.
	minikube -p '$(MINIKUBE_PROFILE)' status
	$(MAKE) docker-build IMG='$(LOCAL_E2E_IMG)'
	minikube -p '$(MINIKUBE_PROFILE)' image load '$(LOCAL_E2E_IMG)'
	$(MAKE) e2e-test-object-storage IMG='$(LOCAL_E2E_IMG)' E2E_CONTEXT='$(MINIKUBE_PROFILE)'

# Artifact upgrades use a separate runner without the normal E2E TestMain resets.
# Source artifact directory/image and credential fixture must be supplied by the caller.
E2E_OBJECT_STORAGE_UPGRADE_TARGET_DIR ?= $(CURDIR)
E2E_OBJECT_STORAGE_UPGRADE_TARGET_IMAGE ?= $(IMG)
.PHONY: e2e-test-object-storage-upgrade
e2e-test-object-storage-upgrade: ## Upgrade object-storage workloads between supplied source and candidate artifacts on a clean disposable cluster.
	@set -eu; \
	case '$(E2E_SCOPE)' in \
		namespace) object_storage_test=TestUpgradeNamespaceScope ;; \
		cluster) object_storage_test=TestUpgradeClusterScope ;; \
		*) echo 'E2E_SCOPE must be namespace or cluster'; exit 1 ;; \
	esac; \
	E2E_OBJECT_STORAGE_UPGRADE_RUN=true \
	E2E_OBJECT_STORAGE_UPGRADE_SCOPE='$(E2E_SCOPE)' \
	E2E_OBJECT_STORAGE_UPGRADE_CONTEXT='$(E2E_CONTEXT)' \
	E2E_OBJECT_STORAGE_UPGRADE_TARGET_DIR='$(E2E_OBJECT_STORAGE_UPGRADE_TARGET_DIR)' \
	E2E_OBJECT_STORAGE_UPGRADE_TARGET_IMAGE='$(E2E_OBJECT_STORAGE_UPGRADE_TARGET_IMAGE)' \
	$(GO_TEST) -count=1 -timeout $(E2E_TEST_TIMEOUT) ./test/objectstorage-upgrade -run "$$object_storage_test"

.PHONY: e2e-test-dynamic-drain e2e-test-dynamic-hpa
e2e-test-dynamic-hpa: ## Run real-HPA PVC/emptyDir scale-up and graceful busy scale-down tests.

e2e-test-dynamic-drain: ## Run cluster-scoped PVC/emptyDir graceful teardown, retry and cancellation tests in E2E_CONTEXT.
e2e-test-dynamic-hpa e2e-test-dynamic-drain:
	@set -eu; \
	umask 077; \
	drain_kubeconfig=$$(mktemp "$${TMPDIR:-/tmp}/dynamic-drain-kubeconfig.XXXXXX"); \
	trap 'rm -f "$$drain_kubeconfig"' EXIT HUP INT TERM; \
	$(KUBECTL) --context='$(E2E_CONTEXT)' config view --minify --flatten --raw > "$$drain_kubeconfig"; \
	export KUBECONFIG="$$drain_kubeconfig"; \
	$(KUBECTL) config use-context '$(E2E_CONTEXT)' >/dev/null; \
	if [ '$(E2E_CONTEXT)' = '$(MINIKUBE_PROFILE)' ]; then \
		minikube -p '$(MINIKUBE_PROFILE)' status; \
		minikube -p '$(MINIKUBE_PROFILE)' image load '$(IMG)'; \
	fi; \
	IMG='$(IMG)' E2E_DOCKER_IMAGE='$(IMG)' \
	$(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout '$(E2E_TEST_TIMEOUT)' \
		./test/e2e -run '^TestDynamic$(if $(filter e2e-test-dynamic-hpa,$@),HPA,Drain)(PVC|EmptyDir)ClusterScoped$$' \
		-args --labels='type=$(patsubst e2e-test-%,%,$@)' --context='$(E2E_CONTEXT)'

.PHONY: e2e-test-dynamic-drain-local
e2e-test-dynamic-drain-local: ## Always build/load the local candidate into MINIKUBE_PROFILE and run focused graceful teardown tests.
	minikube -p '$(MINIKUBE_PROFILE)' status
	$(MAKE) docker-build IMG='$(LOCAL_E2E_IMG)'
	$(MAKE) e2e-test-dynamic-drain IMG='$(LOCAL_E2E_IMG)' E2E_CONTEXT='$(MINIKUBE_PROFILE)'

.PHONY: e2e-test-dynamic-hpa-local
e2e-test-dynamic-hpa-local: ## Build/load the local candidate and run focused HPA tests on the selected Minikube profile.
	minikube -p '$(MINIKUBE_PROFILE)' status
	$(MAKE) docker-build IMG='$(LOCAL_E2E_IMG)'
	$(MAKE) e2e-test-dynamic-hpa IMG='$(LOCAL_E2E_IMG)' E2E_CONTEXT='$(MINIKUBE_PROFILE)'

.PHONY: e2e-test-dynamic-host  ## Run ONLY the cluster-scoped dynamic-host lifecycle test
e2e-test-dynamic-host:
	@if minikube -p '$(MINIKUBE_PROFILE)' status >/dev/null 2>&1; then \
		minikube -p '$(MINIKUBE_PROFILE)' image load --overwrite=true '$(IMG)'; \
	fi
	IMG='$(IMG)' E2E_DOCKER_IMAGE='$(IMG)' $(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) \
		-timeout 45m ./test/e2e -run '^TestDynamicHostLifecycleClusterScoped$$' -args --labels=type=dynamic-host --context='$(MINIKUBE_PROFILE)'

.PHONY: e2e-test-dynamic-host-local
e2e-test-dynamic-host-local: ## Rebuild and load the current operator into a running Minikube profile.
	minikube -p '$(MINIKUBE_PROFILE)' status
	$(MAKE) docker-build IMG='$(LOCAL_E2E_IMG)'
	$(MAKE) e2e-test-dynamic-host IMG='$(LOCAL_E2E_IMG)'

.PHONY: e2e-test-volume-resize-local  ## Build/load local operator image (minikube context) and run ONLY volume-resize test; ensures CSI hostpath is default SC
e2e-test-volume-resize-local:
	@echo "=====Preparing local image for volume-resize e2e test (controller image: $(LOCAL_E2E_IMG))====="
	@if docker image inspect $(LOCAL_E2E_IMG) >/dev/null 2>&1; then \
		echo "=====Reusing existing local operator image $(LOCAL_E2E_IMG)====="; \
	else \
		echo "=====Local image not found; building $(LOCAL_E2E_IMG)====="; \
		$(MAKE) docker-build IMG=$(LOCAL_E2E_IMG); \
	fi
	@if minikube -p $(MINIKUBE_PROFILE) status >/dev/null 2>&1; then \
		echo "=====Loading local operator image into minikube profile $(MINIKUBE_PROFILE)====="; \
		minikube -p $(MINIKUBE_PROFILE) image load $(LOCAL_E2E_IMG); \
		echo "=====Ensuring CSI hostpath driver is enabled for PVC expansion====="; \
		minikube -p $(MINIKUBE_PROFILE) addons enable csi-hostpath-driver 2>/dev/null || true; \
		kubectl --context=$(MINIKUBE_PROFILE) patch storageclass standard \
		  -p '{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"false"}}}' 2>/dev/null || true; \
		kubectl --context=$(MINIKUBE_PROFILE) patch storageclass csi-hostpath-sc \
		  -p '{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"true"}}}' 2>/dev/null || true; \
		kubectl --context=$(MINIKUBE_PROFILE) patch storageclass csi-hostpath-sc -p '{"allowVolumeExpansion":true}' 2>/dev/null || true; \
	else \
		echo "=====Minikube profile $(MINIKUBE_PROFILE) not found or not running; skipping minikube image load and storage class setup====="; \
	fi
	@echo "=====Running cluster-scoped volume-resize e2e test against local image====="
	IMG=$(LOCAL_E2E_IMG) $(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout 30m ./test/e2e -run TestVolumeResizeClusterScoped -context=$(MINIKUBE_PROFILE)

.PHONY: e2e-test-helm-volume-resize  ## Run ONLY the namespace-scoped volume resize test via Helm (two watched namespaces in parallel)
e2e-test-helm-volume-resize:
	@echo "=====Running namespace-scoped volume-resize e2e test via Helm (parallel, 2 watched namespaces)====="
	@if minikube -p $(MINIKUBE_PROFILE) status >/dev/null 2>&1; then \
		echo "=====Loading operator image $(IMG) into minikube profile $(MINIKUBE_PROFILE)====="; \
		minikube -p $(MINIKUBE_PROFILE) image load $(IMG); \
	else \
		echo "=====Minikube profile $(MINIKUBE_PROFILE) not found or not running; skipping image load====="; \
	fi
	E2E_DOCKER_IMAGE=$(IMG) $(GO_TEST) -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout 30m ./test/e2e-helm -run TestVolumeResizeNamespaceScoped -context=$(MINIKUBE_PROFILE)

.PHONY: e2e-test-jenkins-volume-resize  ## Run ONLY volume resize tests on Jenkins (cluster-scoped + namespace-scoped via Helm). Optimized for CI/CD pipeline.
e2e-test-jenkins-volume-resize: e2e-test-volume-resize e2e-test-helm-volume-resize
	@echo "=====Jenkins volume resize tests complete (cluster-scoped + namespace-scoped)====="

.PHONY: e2e-setup-minikube
e2e-setup-minikube: kustomize controller-gen build docker-build ## Setup a minikube cluster (profile: MINIKUBE_PROFILE). Set E2E_SETUP_ISTIO=true to install Istio ambient mode.
	minikube version
ifeq ($(MINIKUBE_REUSE), true)
	@$(MINIKUBE_START_PROFILE_WITH_RETRIES); \
	HOST_STATE="$$(minikube -p $(MINIKUBE_PROFILE) status --format='{{.Host}}' 2>/dev/null || echo Unknown)"; \
	if [ "$$HOST_STATE" = "Running" ]; then \
		echo "=====Reusing existing minikube shard $(MINIKUBE_PROFILE) (MINIKUBE_REUSE=true)====="; \
	else \
		echo "=====Minikube shard $(MINIKUBE_PROFILE) host state is '$$HOST_STATE'; starting it====="; \
		start_minikube_profile || (echo "ERROR: failed to start minikube profile $(MINIKUBE_PROFILE) after $(MINIKUBE_START_ATTEMPTS) attempts" && exit 1); \
	fi
else
	@$(MINIKUBE_START_PROFILE_WITH_RETRIES); \
	minikube -p $(MINIKUBE_PROFILE) delete || true; \
	start_minikube_profile || (echo "ERROR: failed to start minikube profile $(MINIKUBE_PROFILE) after $(MINIKUBE_START_ATTEMPTS) attempts" && exit 1)
endif
	@HOST_STATE="$$(minikube -p $(MINIKUBE_PROFILE) status --format='{{.Host}}' 2>/dev/null || echo Unknown)"; \
	[ "$$HOST_STATE" = "Running" ] || (echo "ERROR: minikube profile $(MINIKUBE_PROFILE) failed to reach Running state (Host=$$HOST_STATE)" && exit 1)
	minikube -p $(MINIKUBE_PROFILE) addons enable ingress
	minikube -p $(MINIKUBE_PROFILE) addons enable storage-provisioner
	minikube -p $(MINIKUBE_PROFILE) addons enable default-storageclass
	@echo "=====Enabling CSI hostpath driver (required for PVC volume expansion tests)"
	minikube -p $(MINIKUBE_PROFILE) addons enable volumesnapshots
	minikube -p $(MINIKUBE_PROFILE) addons enable csi-hostpath-driver
	@echo "=====Making csi-hostpath-sc the default StorageClass (allowVolumeExpansion=true)"
	kubectl --context=$(MINIKUBE_PROFILE) patch storageclass standard       -p '{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"false"}}}' || true
	kubectl --context=$(MINIKUBE_PROFILE) patch storageclass csi-hostpath-sc -p '{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"true"}}}'
	@echo "=====Ensuring csi-hostpath-sc has allowVolumeExpansion=true (some minikube versions ship it disabled)"
	kubectl --context=$(MINIKUBE_PROFILE) patch storageclass csi-hostpath-sc -p '{"allowVolumeExpansion":true}'
	@echo "=====Verifying allowVolumeExpansion is set on csi-hostpath-sc"
	@test "$$(kubectl --context=$(MINIKUBE_PROFILE) get storageclass csi-hostpath-sc -o jsonpath='{.allowVolumeExpansion}')" = "true" \
		|| (echo "ERROR: csi-hostpath-sc.allowVolumeExpansion is not true after patch" && exit 1)
	kubectl --context=$(MINIKUBE_PROFILE) get storageclass

ifeq ($(E2E_SETUP_ISTIO), true)
	$(MAKE) istioctl
	@echo "=====Installing Istio (ambient profile) so any test namespace can opt in via istio.io/dataplane-mode=ambient without recreating the cluster====="
	$(ISTIOCTL) --context=$(MINIKUBE_PROFILE) install --set profile=ambient -y
	kubectl --context=$(MINIKUBE_PROFILE) wait --for=condition=Ready pods --all -n istio-system --timeout=120s
	kubectl --context=$(MINIKUBE_PROFILE) get pods -n istio-system
else
	@echo "=====Skipping Istio install (E2E_SETUP_ISTIO=$(E2E_SETUP_ISTIO)); namespace-only and focused non-Istio suites do not require it====="
endif
	minikube -p $(MINIKUBE_PROFILE) image load $(IMG)
	minikube -p $(MINIKUBE_PROFILE) image load $(E2E_MARKLOGIC_IMAGE_VERSION)
	minikube -p $(MINIKUBE_PROFILE) image load "docker.io/haproxytech/haproxy:alpine-3.4.9"
	minikube -p $(MINIKUBE_PROFILE) image load $(FLUENT_BIT_IMAGE)
	minikube -p $(MINIKUBE_PROFILE) image ls

.PHONY: e2e-setup-minikube-istio
e2e-setup-minikube-istio: E2E_SETUP_ISTIO=true
e2e-setup-minikube-istio: e2e-setup-minikube ## Backward-compatible alias for explicitly installing Istio ambient mode during minikube setup.
	@echo "=====e2e-setup-minikube-istio is an alias of e2e-setup-minikube E2E_SETUP_ISTIO=true====="

.PHONY: e2e-cleanup-minikube
e2e-cleanup-minikube:
ifeq ($(MINIKUBE_REUSE), true)
	@echo "=====MINIKUBE_REUSE=true; leaving minikube shard $(MINIKUBE_PROFILE) running for reuse (Kubernetes-level state is reset by each suite's own TestMain teardown)====="
else
	@echo "=====Delete minikube cluster (profile: $(MINIKUBE_PROFILE))"
	minikube -p $(MINIKUBE_PROFILE) delete
endif

##@ EKS Testing

# Login to ECR. AWS_ACCOUNT_ID must be set in the environment.
.PHONY: ecr-login
ecr-login: ## Authenticate Docker to ECR.
	aws ecr get-login-password --region $(EKS_REGION) | \
	  $(CONTAINER_TOOL) login --username AWS --password-stdin $(ECR_REGISTRY)

# Scale EKS worker nodes up to EKS_NODE_COUNT and wait for them to be Ready.
.PHONY: eks-scale-up
eks-scale-up: ## Scale EKS worker nodes to EKS_NODE_COUNT.
	@echo "=====Waiting for nodegroup $(EKS_NODEGROUP_NAME) to be ACTIVE====="
	aws eks wait nodegroup-active --cluster-name $(EKS_CLUSTER_NAME) --nodegroup-name $(EKS_NODEGROUP_NAME) --region $(EKS_REGION)
	@echo "=====Scaling EKS worker nodes to $(EKS_NODE_COUNT)====="
	eksctl scale nodegroup \
	  --cluster $(EKS_CLUSTER_NAME) \
	  --name $(EKS_NODEGROUP_NAME) \
	  --nodes $(EKS_NODE_COUNT) \
	  --nodes-min 0 \
	  --nodes-max 6 \
	  --region $(EKS_REGION)
	@echo "=====Waiting up to $(EKS_NODE_READY_TIMEOUT)s for $(EKS_NODE_COUNT) Ready $(EKS_NODEGROUP_NAME) nodes====="
	@ready_nodes=0; timeout_seconds=$(EKS_NODE_READY_TIMEOUT); attempts=$$(( (timeout_seconds + 9) / 10 )); \
	for attempt in $$(seq 1 $$attempts); do \
		ready_nodes=$$(kubectl get nodes -l eks.amazonaws.com/nodegroup=$(EKS_NODEGROUP_NAME) --no-headers 2>/dev/null | awk '$$2 ~ /^Ready/ { count++ } END { print count + 0 }'); \
		if [ "$$ready_nodes" -ge "$(EKS_NODE_COUNT)" ]; then break; fi; \
		echo "Waiting for Ready nodes ($$ready_nodes/$(EKS_NODE_COUNT), attempt $$attempt/$$attempts)..."; \
		sleep 10; \
	done; \
	if [ "$$ready_nodes" -lt "$(EKS_NODE_COUNT)" ]; then \
		echo "Timed out waiting for $(EKS_NODE_COUNT) Ready $(EKS_NODEGROUP_NAME) nodes; found $$ready_nodes." >&2; \
		exit 1; \
	fi

# Scale EKS worker nodes to 0 to minimise cost when the cluster is idle.
.PHONY: eks-scale-down
eks-scale-down: ## Scale EKS worker nodes to 0.
	@echo "=====Waiting for nodegroup $(EKS_NODEGROUP_NAME) to be ACTIVE====="
	aws eks wait nodegroup-active --cluster-name $(EKS_CLUSTER_NAME) --nodegroup-name $(EKS_NODEGROUP_NAME) --region $(EKS_REGION)
	@echo "=====Scaling EKS worker nodes to 0====="
	eksctl scale nodegroup \
	  --cluster $(EKS_CLUSTER_NAME) \
	  --name $(EKS_NODEGROUP_NAME) \
	  --nodes 0 \
	  --nodes-min 0 \
	  --nodes-max 6 \
	  --region $(EKS_REGION)

ifeq ($(EKS_WAIT_FOR_SCALE_DOWN), true)
	@echo "=====Waiting for $(EKS_NODEGROUP_NAME) worker nodes to deregister====="
	@for attempt in $$(seq 1 80); do \
	  nodes=$$(kubectl --request-timeout=15s get nodes -l eks.amazonaws.com/nodegroup=$(EKS_NODEGROUP_NAME) -o name) || exit 1; \
	  if [ -z "$$nodes" ]; then echo "Worker nodes deregistered"; exit 0; fi; \
	  sleep 15; \
	done; echo "Timed out waiting for worker nodes to deregister" >&2; exit 1
else
	@echo "=====Skipping wait for worker node deregistration (EKS_WAIT_FOR_SCALE_DOWN=$(EKS_WAIT_FOR_SCALE_DOWN))====="
endif

# Update the local kubeconfig to point kubectl at the EKS cluster.
# Also installs a kubectl binary that matches the cluster's minor version to avoid
# the >±1 skew warning (and potential API incompatibilities).
.PHONY: eks-update-kubeconfig
eks-update-kubeconfig: | $(LOCALBIN) ## Configure kubectl for the EKS cluster.
	aws eks update-kubeconfig --name $(EKS_CLUSTER_NAME) --region $(EKS_REGION)
	@echo "=====Ensuring kubectl matches cluster version====="
	@K8S_VER=$$(aws eks describe-cluster --name $(EKS_CLUSTER_NAME) --region $(EKS_REGION) \
	    --query "cluster.version" --output text); \
	  TARGET_KUBECTL_VER="v$${K8S_VER}.0"; \
	  CURRENT_KUBECTL_VER="$$( [ -x $(LOCALBIN)/kubectl ] && $(LOCALBIN)/kubectl version --client --output=yaml 2>/dev/null | awk '/gitVersion:/ {print $$2; exit}' || true )"; \
	  echo "Cluster Kubernetes version: $$K8S_VER (target kubectl: $$TARGET_KUBECTL_VER)"; \
	  if [ "$$CURRENT_KUBECTL_VER" = "$$TARGET_KUBECTL_VER" ]; then \
	    echo "Reusing kubectl $$CURRENT_KUBECTL_VER from $(LOCALBIN)/kubectl"; \
	  else \
	    if [ -n "$$CURRENT_KUBECTL_VER" ]; then \
	      echo "Replacing kubectl $$CURRENT_KUBECTL_VER with $$TARGET_KUBECTL_VER"; \
	    else \
	      echo "kubectl not found in $(LOCALBIN); downloading $$TARGET_KUBECTL_VER"; \
	    fi; \
	    curl -fsSL "https://dl.k8s.io/release/$${TARGET_KUBECTL_VER}/bin/linux/amd64/kubectl" \
	      -o $(LOCALBIN)/kubectl && chmod +x $(LOCALBIN)/kubectl; \
	  fi; \
	  $(LOCALBIN)/kubectl version --client

# Build the operator image, push it to ECR, scale up workers, and update kubeconfig.
# The test framework calls 'make deploy' internally, which uses IMG; we export
# ECR_OPERATOR_IMAGE so that deployment targets the correct ECR image.
.PHONY: e2e-setup-eks
e2e-setup-eks: kustomize controller-gen build ecr-login eks-update-kubeconfig eks-scale-up ## Setup EKS cluster for e2e tests.
	@echo "=====Building operator image for EKS====="
	$(CONTAINER_TOOL) buildx build --platform="linux/amd64" --load -t $(ECR_OPERATOR_IMAGE) .
	@echo "=====Pushing operator image to ECR====="
	$(CONTAINER_TOOL) push $(ECR_OPERATOR_IMAGE)
	@echo "=====Waiting for AWS Load Balancer Controller webhook to be ready====="
	$(LOCALBIN)/kubectl wait --for=condition=Available deployment/aws-load-balancer-controller \
	  -n kube-system --timeout=120s
	@echo "=====EKS setup complete. Operator image: $(ECR_OPERATOR_IMAGE)====="

# Run the standard e2e tests against the EKS cluster.
# IMG is set to ECR_OPERATOR_IMAGE so that the test framework's internal 'make deploy'
# deploys the correct image from ECR.
EKS_TEST_ENV = PATH="$(LOCALBIN):$$PATH" E2E_RUNTIME=eks IMG="$(ECR_OPERATOR_IMAGE)" E2E_DOCKER_IMAGE="$(ECR_OPERATOR_IMAGE)" E2E_MARKLOGIC_IMAGE_VERSION="$(E2E_MARKLOGIC_IMAGE_VERSION)"

.PHONY: e2e-preflight-eks
e2e-preflight-eks: eks-update-kubeconfig ## Require idle workers and a clean cluster before taking ownership.
	@PATH="$(LOCALBIN):$$PATH" helm version --short
	PATH="$(LOCALBIN):$$PATH" python3 test/eks-config/check_boundary.py "$(AWS_ACCOUNT_ID)" "$(EKS_REGION)" "$(EKS_CLUSTER_NAME)" "$(EKS_NODEGROUP_NAME)"

.PHONY: e2e-verify-eks-clean
e2e-verify-eks-clean: ## Check the dedicated EKS context and wait for the previous suite to release resources.
	PATH="$(LOCALBIN):$$PATH" python3 test/eks-config/check_boundary.py "$(AWS_ACCOUNT_ID)" "$(EKS_REGION)" "$(EKS_CLUSTER_NAME)"

.PHONY: e2e-test-eks e2e-test-eks-namespace
e2e-test-eks: ## Run the cluster-scoped suite on EKS.
	$(EKS_TEST_ENV) $(GO_TEST) -count=1 -parallel $(E2E_TEST_PARALLELISM) -timeout $(E2E_TEST_TIMEOUT) ./test/e2e

e2e-test-eks-namespace: ## Install the local Helm chart using the ECR candidate.
	$(EKS_TEST_ENV) $(GO_TEST) -count=1 -parallel $(E2E_TEST_PARALLELISM) -timeout $(E2E_HELM_TEST_TIMEOUT) ./test/e2e-helm

# Reuse the upgrade runner directly. Never load a Minikube image or use its local fallback.
.PHONY: e2e-test-eks-upgrade-cluster e2e-test-eks-upgrade-namespace
e2e-test-eks-upgrade-cluster: EKS_UPGRADE_CASE = TestUpgradeClusterScope
e2e-test-eks-upgrade-cluster: EKS_UPGRADE_TIMEOUT = $(E2E_UPGRADE_CLUSTER_TEST_TIMEOUT)
e2e-test-eks-upgrade-namespace: EKS_UPGRADE_CASE = TestUpgradeNamespaceScope
e2e-test-eks-upgrade-namespace: EKS_UPGRADE_TIMEOUT = $(E2E_UPGRADE_HELM_NAMESPACE_TEST_TIMEOUT)
e2e-test-eks-upgrade-cluster e2e-test-eks-upgrade-namespace:
	$(EKS_TEST_ENV) E2E_UPGRADE_SOURCE_VERSION="$(E2E_UPGRADE_SOURCE_VERSION)" E2E_UPGRADE_TARGET_IMAGE="$(ECR_OPERATOR_IMAGE)" \
	  $(GO_TEST) -tags upgradee2e -count=1 -parallel $(E2E_TOP_LEVEL_PARALLELISM) -timeout $(EKS_UPGRADE_TIMEOUT) ./test -run '^$(EKS_UPGRADE_CASE)$$'

E2E_VAC_STORAGE_CLASS ?= ml-e2e-vac-gp3
E2E_VAC_STANDARD_CLASS ?= ml-e2e-vac-standard
E2E_VAC_PERFORMANCE_CLASS ?= ml-e2e-vac-performance
E2E_VAC_TEST_TIMEOUT ?= 90m

# Run the opt-in VolumeAttributesClass e2e suite on EKS (Kubernetes 1.34+ with the EBS CSI driver).
.PHONY: e2e-test-eks-vac e2e-test-eks-namespace-vac
e2e-test-eks-vac: EKS_VAC_PACKAGE = ./test/e2e
e2e-test-eks-vac: EKS_VAC_CASE = TestVolumeAttributesClassClusterScoped
e2e-test-eks-namespace-vac: EKS_VAC_PACKAGE = ./test/e2e-helm
e2e-test-eks-namespace-vac: EKS_VAC_CASE = TestVolumeAttributesClassNamespaceScoped
e2e-test-eks-vac e2e-test-eks-namespace-vac: ## Run the matching VAC suite on EKS.
	@echo "=====Applying VAC e2e storage profiles====="
	$(LOCALBIN)/kubectl apply -f test/eks-config/vac-profiles.yaml
	@echo "=====Running VAC e2e tests on EKS====="
	$(EKS_TEST_ENV) AWS_REGION=$(EKS_REGION) \
	  E2E_VAC_ENABLED=true E2E_VAC_STORAGE_CLASS=$(E2E_VAC_STORAGE_CLASS) \
	  E2E_VAC_STANDARD_CLASS=$(E2E_VAC_STANDARD_CLASS) E2E_VAC_PERFORMANCE_CLASS=$(E2E_VAC_PERFORMANCE_CLASS) \
	  $(GO_TEST) -count=1 -timeout $(E2E_VAC_TEST_TIMEOUT) $(EKS_VAC_PACKAGE) -run '^$(EKS_VAC_CASE)$$'

# Scale EKS worker nodes back to 0 after a test run.
# Note: Kubernetes resources (operator, test namespaces) are removed by the
# test framework's teardown during the test run itself. This target only scales
# the nodegroup to 0 to minimise cost; the EKS control plane keeps running.
.PHONY: e2e-cleanup-eks
e2e-cleanup-eks: eks-scale-down ## Scale EKS worker nodes to 0 after e2e tests.
	@echo "=====EKS worker nodes scaled to 0====="

# Build, push, scale up, configure Istio ambient mode, ready for Istio e2e tests.
.PHONY: e2e-setup-eks-istio
e2e-setup-eks-istio: kustomize controller-gen build istioctl ecr-login eks-update-kubeconfig eks-scale-up ## Setup EKS cluster with Istio ambient mode.
	@echo "=====Building operator image for EKS====="
	$(CONTAINER_TOOL) buildx build --platform="linux/amd64" --load -t $(ECR_OPERATOR_IMAGE) .
	@echo "=====Pushing operator image to ECR====="
	$(CONTAINER_TOOL) push $(ECR_OPERATOR_IMAGE)
	@echo "=====Waiting for AWS Load Balancer Controller webhook to be ready====="
	$(LOCALBIN)/kubectl wait --for=condition=Available deployment/aws-load-balancer-controller \
	  -n kube-system --timeout=120s
	@echo "=====Installing Istio with ambient profile====="
	$(ISTIOCTL) install --set profile=ambient -y
	@echo "=====Waiting for Istio components to be ready====="
	$(LOCALBIN)/kubectl wait --for=condition=Ready pods --all -n istio-system --timeout=120s
	@echo "=====Istio ambient mode installed on EKS====="
	$(LOCALBIN)/kubectl get pods -n istio-system

# Run Istio ambient mode e2e tests on EKS.
.PHONY: e2e-test-eks-istio
e2e-test-eks-istio: ## Run Istio ambient mode e2e tests on EKS.
	@echo "=====Running Istio ambient mode e2e tests on EKS====="
	$(EKS_TEST_ENV) E2E_ISTIO_AMBIENT=true \
	  $(GO_TEST) -count=1 -parallel $(E2E_TEST_PARALLELISM) -timeout 60m ./test/e2e -run "Test(Istio|NonIstio)"

GOLANGCI_LINT = $(shell pwd)/bin/golangci-lint
golangci-lint:
	@[ -f $(GOLANGCI_LINT) ] || { \
	set -e ;\
	GOBIN=$(shell dirname $(GOLANGCI_LINT)) go install github.com/golangci/golangci-lint/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) ;\
	}

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter & yamllint
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go version
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager. to build for linux, add --platform="linux/amd64"
	$(CONTAINER_TOOL) buildx build --platform="linux/amd64" --load -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name project-v3-builder
	$(CONTAINER_TOOL) buildx use project-v3-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm project-v3-builder
	rm Dockerfile.cross

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply --server-side -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
ifeq ($(E2E_RUNTIME),eks)
	# Check retained Helm CRDs before a conflicting apply can leave cluster RBAC behind.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply --server-side --dry-run=server -f - -o name
endif
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
ifeq ($(E2E_RUNTIME)/$(EKS_RENDER_ONLY),eks/true)
	# The EKS test harness creates and tracks each cluster RBAC object by UID.
	$(KUSTOMIZE) build config/default > "$$EKS_RENDER_FILE"
else
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply --server-side -f -
endif

.PHONY: undeploy
undeploy: ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Build Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
ISTIOCTL ?= $(LOCALBIN)/istioctl

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary. If wrong version is installed, it will be removed before downloading.
$(KUSTOMIZE): $(LOCALBIN)
	@if [ "$(KUSTOMIZE)" != "$(LOCALBIN)/kustomize" ]; then \
		if [ ! -x "$(KUSTOMIZE)" ]; then \
			echo "KUSTOMIZE is set to $(KUSTOMIZE) but that path is not executable."; \
			exit 1; \
		fi; \
		echo "Using external kustomize at $(KUSTOMIZE)"; \
	else \
		if test -x $(LOCALBIN)/kustomize && ! $(LOCALBIN)/kustomize version | grep -q $(KUSTOMIZE_VERSION); then \
			echo "$(LOCALBIN)/kustomize version is not expected $(KUSTOMIZE_VERSION). Removing it before installing."; \
			rm -rf $(LOCALBIN)/kustomize; \
		fi; \
		test -s $(LOCALBIN)/kustomize || GOBIN=$(LOCALBIN) GO111MODULE=on go install sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION); \
	fi

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary. If wrong version is installed, it will be overwritten.
$(CONTROLLER_GEN): $(LOCALBIN)
	test -s $(LOCALBIN)/controller-gen && $(LOCALBIN)/controller-gen --version | grep -q $(CONTROLLER_TOOLS_VERSION) || \
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

.PHONY: envtest
envtest: $(ENVTEST) ## Download envtest-setup locally if necessary.
$(ENVTEST): $(LOCALBIN)
	test -s $(LOCALBIN)/setup-envtest || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest

.PHONY: istioctl
istioctl: $(LOCALBIN) ## Download istioctl locally if necessary.
	@if [ -x "$(ISTIOCTL)" ] && "$(ISTIOCTL)" version --remote=false 2>/dev/null | grep -q "$(ISTIO_VERSION)"; then \
		echo "istioctl $(ISTIO_VERSION) already at $(ISTIOCTL)"; \
	else \
	{ \
	set -e ;\
	mkdir -p $(dir $(ISTIOCTL)) ;\
	OS=$$(uname | tr '[:upper:]' '[:lower:]') ;\
	if [ "$$OS" = "darwin" ]; then OS=osx; fi ;\
	ARCH=$$(go env GOARCH) ;\
	ARCHIVE="istio-$(ISTIO_VERSION)-$${OS}-$${ARCH}.tar.gz" ;\
	URL="https://github.com/istio/istio/releases/download/$(ISTIO_VERSION)/$${ARCHIVE}" ;\
	TMP_DIR=$$(mktemp -d) ;\
	echo "Downloading istioctl $(ISTIO_VERSION) for $${OS}-$${ARCH}..." ;\
	curl -sSLo "$$TMP_DIR/$${ARCHIVE}" "$${URL}" ;\
	curl -sSLo "$$TMP_DIR/$${ARCHIVE}.sha256" "$${URL}.sha256" ;\
	cd "$$TMP_DIR" ;\
	if command -v sha256sum >/dev/null 2>&1; then \
		sha256sum -c "$${ARCHIVE}.sha256" ;\
	else \
		shasum -a 256 -c "$${ARCHIVE}.sha256" ;\
	fi ;\
	tar xzf "$${ARCHIVE}" ;\
	cd - > /dev/null ;\
	mv "$$TMP_DIR/istio-$(ISTIO_VERSION)/bin/istioctl" "$(ISTIOCTL)" ;\
	rm -rf "$$TMP_DIR" ;\
	chmod +x "$(ISTIOCTL)" ;\
	echo "istioctl successfully installed to $(ISTIOCTL)" ;\
	} ; \
	fi

.PHONY: operator-sdk
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
operator-sdk: ## Download operator-sdk locally if necessary.
ifeq (,$(wildcard $(OPERATOR_SDK)))
ifeq (, $(shell which operator-sdk 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPERATOR_SDK)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPERATOR_SDK) https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$${OS}_$${ARCH} ;\
	chmod +x $(OPERATOR_SDK) ;\
	}
else
OPERATOR_SDK = $(shell which operator-sdk)
endif
endif

.PHONY: bundle
bundle: manifests kustomize operator-sdk ## Generate bundle manifests and metadata, then validate generated files.
	$(OPERATOR_SDK) generate kustomize manifests -q
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	$(KUSTOMIZE) build config/manifests | $(OPERATOR_SDK) generate bundle $(BUNDLE_GEN_FLAGS)
	$(OPERATOR_SDK) bundle validate ./bundle

.PHONY: bundle-build
bundle-build: ## Build the bundle image.
	docker build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: ## Push the bundle image.
	$(MAKE) docker-push IMG=$(BUNDLE_IMG)

.PHONY: opm
OPM = $(LOCALBIN)/opm
opm: ## Download opm locally if necessary.
ifeq (,$(wildcard $(OPM)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPM)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPM) https://github.com/operator-framework/operator-registry/releases/download/v1.23.0/$${OS}-$${ARCH}-opm ;\
	chmod +x $(OPM) ;\
	}
else
OPM = $(shell which opm)
endif
endif

# A comma-separated list of bundle images (e.g. make catalog-build BUNDLE_IMGS=example.com/operator-bundle:v0.1.0,example.com/operator-bundle:v0.2.0).
# These images MUST exist in a registry and be pull-able.
BUNDLE_IMGS ?= $(BUNDLE_IMG)

# The image tag given to the resulting catalog image (e.g. make catalog-build CATALOG_IMG=example.com/operator-catalog:v0.2.0).
CATALOG_IMG ?= $(IMAGE_TAG_BASE)-catalog:v$(VERSION)

# Set CATALOG_BASE_IMG to an existing catalog image tag to add $BUNDLE_IMGS to that image.
ifneq ($(origin CATALOG_BASE_IMG), undefined)
FROM_INDEX_OPT := --from-index $(CATALOG_BASE_IMG)
endif

# Build a catalog image by adding bundle images to an empty catalog using the operator package manager tool, 'opm'.
# This recipe invokes 'opm' in 'semver' bundle add mode. For more information on add modes, see:
# https://github.com/operator-framework/community-operators/blob/7f1438c/docs/packaging-operator.md#updating-your-existing-operator
.PHONY: catalog-build
catalog-build: opm ## Build a catalog image.
	$(OPM) index add --container-tool docker --mode semver --tag $(CATALOG_IMG) --bundles $(BUNDLE_IMGS) $(FROM_INDEX_OPT)

# Push the catalog image.
.PHONY: catalog-push
catalog-push: ## Push a catalog image.
	$(MAKE) docker-push IMG=$(CATALOG_IMG)

HELMIFY ?= $(LOCALBIN)/helmify

.PHONY: helmify
helmify: $(HELMIFY) ## Download helmify locally if necessary.
$(HELMIFY): $(LOCALBIN)
	test -s $(LOCALBIN)/helmify || GOBIN=$(LOCALBIN) go install github.com/arttor/helmify/cmd/helmify@latest

.PHONY: helm
helm: manifests kustomize helmify
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	$(KUSTOMIZE) build config/default | $(HELMIFY) -image-pull-secrets -original-name charts/marklogic-operator-kubernetes
	bash hack/helmify-post-process.sh

.PHONY: image-scan
image-scan: docker-build
	docker run --rm -v /var/run/docker.sock:/var/run/docker.sock anchore/grype:latest $(IMG)

# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# Directory used for generated clusterctl release assets.
CLUSTERCTL_PROVIDER ?= stackit
CLUSTERCTL_RELEASE_VERSION ?= v0.1.0
CLUSTERCTL_RELEASE_ROOT ?= dist/clusterctl
CLUSTERCTL_RELEASE_DIR ?= $(CLUSTERCTL_RELEASE_ROOT)/infrastructure-$(CLUSTERCTL_PROVIDER)/$(CLUSTERCTL_RELEASE_VERSION)
RELEASE_DIR ?= dist/release
RELEASE_ASSETS := \
	infrastructure-components.yaml \
	metadata.yaml \
	clusterclass.yaml \
	cluster-template.yaml \
	cluster-template-bastion.yaml \
	cluster-template-development.yaml \
	cluster-template-flatcar-workers.yaml \
	cluster-template-managed-network.yaml \
	cluster-template-topology.yaml \
	cilium-values.yaml \
	cloud-provider-stackit.yaml \
	install.yaml
WORKLOAD_KUBECONFIG ?=
STACKIT_WORKLOAD_CNI ?= cilium
CILIUM_VERSION ?= 1.19.4
CILIUM_VALUES ?= templates/addons/cilium-values.yaml
CALICO_MANIFEST ?= https://raw.githubusercontent.com/projectcalico/calico/v3.30.0/manifests/calico.yaml
ENABLE_WEBHOOKS ?= false
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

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
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= cluster-api-provider-stackit-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: test-e2e-workload-noderef
test-e2e-workload-noderef: setup-test-e2e manifests generate fmt vet ## Run billable workload NodeRef/Ready e2e. Requires STACKIT cloud env and credentials Secret.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) STACKIT_E2E_NODE_REF=true \
		go test -timeout=90m -tags=e2e ./test/e2e -v -ginkgo.v \
		--ginkgo.focus='align StackitMachine' --ginkgo.timeout=90m

.PHONY: test-e2e-workload-bastion
test-e2e-workload-bastion: setup-test-e2e manifests generate fmt vet ## Run billable workload Cluster lifecycle e2e with a provider-managed bastion.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) STACKIT_E2E_CREATE_CLUSTER=true STACKIT_E2E_BASTION=true \
		go test -timeout=90m -tags=e2e ./test/e2e -v -ginkgo.v \
		--ginkgo.focus='create and delete.*workload Cluster' --ginkgo.timeout=90m

.PHONY: test-e2e-workload-scale
test-e2e-workload-scale: setup-test-e2e manifests generate fmt vet ## Run billable workload worker scale/Ready e2e. Requires STACKIT cloud env and credentials Secret.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) STACKIT_E2E_SCALE_WORKLOAD=true \
		go test -timeout=90m -tags=e2e ./test/e2e -v -ginkgo.v \
		--ginkgo.focus='scale workload worker Nodes' --ginkgo.timeout=90m

.PHONY: test-e2e-workload-upgrade-workers
test-e2e-workload-upgrade-workers: setup-test-e2e manifests generate fmt vet ## Run billable workload worker upgrade/Ready e2e. Requires STACKIT cloud env and credentials Secret.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) STACKIT_E2E_UPGRADE_WORKLOAD_WORKERS=true \
		go test -timeout=90m -tags=e2e ./test/e2e -v -ginkgo.v \
		--ginkgo.focus='workload.*worker.*upgrade' --ginkgo.timeout=90m

.PHONY: test-e2e-workload-upgrade-control-plane
test-e2e-workload-upgrade-control-plane: setup-test-e2e manifests generate fmt vet ## Run billable workload control-plane upgrade/Ready e2e. Requires STACKIT cloud env and credentials Secret.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) STACKIT_E2E_UPGRADE_WORKLOAD_CONTROL_PLANE=true \
		go test -timeout=90m -tags=e2e ./test/e2e -v -ginkgo.v \
		--ginkgo.focus='workload.*control.*upgrade' --ginkgo.timeout=90m

.PHONY: test-e2e-workload-topology
test-e2e-workload-topology: setup-test-e2e manifests generate fmt vet ## Run billable ClusterClass topology workload Ready e2e. Requires STACKIT cloud env and credentials Secret.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) STACKIT_E2E_TOPOLOGY_WORKLOAD=true \
		go test -timeout=90m -tags=e2e ./test/e2e -v -ginkgo.v \
		--ginkgo.focus='topology.*workload' --ginkgo.timeout=90m

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: cleanup-stackit
cleanup-stackit: ## Delete STACKIT e2e resources by STACKIT API labels. Requires STACKIT_E2E_TEST_ID.
	go run ./cmd/cleanup-stackit

.PHONY: install-workload-cni
install-workload-cni: ## Install a CNI into a workload cluster. Requires WORKLOAD_KUBECONFIG or KUBECONFIG.
	WORKLOAD_KUBECONFIG="$(WORKLOAD_KUBECONFIG)" \
	STACKIT_WORKLOAD_CNI="$(STACKIT_WORKLOAD_CNI)" \
	CILIUM_VERSION="$(CILIUM_VERSION)" \
	CILIUM_VALUES="$(CILIUM_VALUES)" \
	CALICO_MANIFEST="$(CALICO_MANIFEST)" \
	CNI_MANIFEST="$(CNI_MANIFEST)" \
	hack/install-workload-cni.sh

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/manager/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	ENABLE_WEBHOOKS=$(ENABLE_WEBHOOKS) go run ./cmd/manager/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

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
	- $(CONTAINER_TOOL) buildx create --name cluster-api-provider-stackit-builder
	$(CONTAINER_TOOL) buildx use cluster-api-provider-stackit-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm cluster-api-provider-stackit-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	tmp_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp_dir"' EXIT; \
	cp -R config "$$tmp_dir/config"; \
	cd "$$tmp_dir/config/manager" && "$(KUSTOMIZE)" edit set image controller=${IMG}; \
	"$(KUSTOMIZE)" build "$$tmp_dir/config/default" > "$(CURDIR)/dist/install.yaml"

.PHONY: clusterctl-release
clusterctl-release: manifests generate kustomize ## Generate clusterctl release assets.
	rm -rf "$(CLUSTERCTL_RELEASE_DIR)"
	mkdir -p "$(CLUSTERCTL_RELEASE_DIR)"
	tmp_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp_dir"' EXIT; \
	cp -R config "$$tmp_dir/config"; \
	cd "$$tmp_dir/config/manager" && "$(KUSTOMIZE)" edit set image controller=${IMG}; \
	"$(KUSTOMIZE)" build "$$tmp_dir/config/default" > "$(CURDIR)/$(CLUSTERCTL_RELEASE_DIR)/infrastructure-components.yaml"
	cp metadata.yaml "$(CLUSTERCTL_RELEASE_DIR)/metadata.yaml"
	cp templates/clusterclass.yaml "$(CLUSTERCTL_RELEASE_DIR)/clusterclass.yaml"
	cp templates/cluster-template*.yaml "$(CLUSTERCTL_RELEASE_DIR)/"
	mkdir -p "$(CLUSTERCTL_RELEASE_DIR)/addons"
	cp templates/addons/*.yaml "$(CLUSTERCTL_RELEASE_DIR)/addons/"

.PHONY: release
release: ## Generate GitHub Release assets in dist/release.
	rm -rf "$(RELEASE_DIR)"
	$(MAKE) release-manifests IMG="$(IMG)"
	$(MAKE) release-templates
	$(MAKE) release-installer IMG="$(IMG)"
	$(MAKE) release-checksums

.PHONY: release-manifests
release-manifests: manifests generate kustomize ## Generate release manifests.
	mkdir -p "$(RELEASE_DIR)"
	tmp_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp_dir"' EXIT; \
	cp -R config "$$tmp_dir/config"; \
	cd "$$tmp_dir/config/manager" && "$(KUSTOMIZE)" edit set image controller=${IMG}; \
	"$(KUSTOMIZE)" build "$$tmp_dir/config/default" > "$(CURDIR)/$(RELEASE_DIR)/infrastructure-components.yaml"
	cp metadata.yaml "$(RELEASE_DIR)/metadata.yaml"

.PHONY: release-templates
release-templates: ## Copy release templates.
	mkdir -p "$(RELEASE_DIR)"
	cp templates/clusterclass.yaml "$(RELEASE_DIR)/"
	cp templates/cluster-template.yaml "$(RELEASE_DIR)/"
	cp templates/cluster-template-bastion.yaml "$(RELEASE_DIR)/"
	cp templates/cluster-template-development.yaml "$(RELEASE_DIR)/"
	cp templates/cluster-template-flatcar-workers.yaml "$(RELEASE_DIR)/"
	cp templates/cluster-template-managed-network.yaml "$(RELEASE_DIR)/"
	cp templates/cluster-template-topology.yaml "$(RELEASE_DIR)/"
	cp templates/addons/cilium-values.yaml "$(RELEASE_DIR)/"
	cp templates/addons/cloud-provider-stackit.yaml "$(RELEASE_DIR)/"

.PHONY: release-installer
release-installer: build-installer ## Add the standalone installer to the release assets.
	mkdir -p "$(RELEASE_DIR)"
	cp dist/install.yaml "$(RELEASE_DIR)/install.yaml"

.PHONY: release-checksums
release-checksums: ## Generate checksums for release assets.
	cd "$(RELEASE_DIR)" && sha256sum $(RELEASE_ASSETS) > checksums.txt

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.20.1

#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.11.4
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}
	@chmod -R u+w "$(LOCALBIN)/k8s"

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

.PHONY: serve-book
serve-book: ## Run a server with the documentation book
	$(MAKE) -C docs serve

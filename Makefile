# Image URL to use all building/pushing image targets.
IMG ?= redis-operator-controller-manager:latest

# Version of controller-gen / kustomize used by the code generation targets.
CONTROLLER_TOOLS_VERSION ?= v0.16.4
KUSTOMIZE_VERSION ?= v5.4.2

# The module path of this project.
#
# It is passed to controller-gen as an import path on purpose: a filesystem
# root that ends in "..." is mangled on Windows, because filepath.Abs() drops
# the trailing dots and the generator then only sees the root package
# ("-: no Go files in <root>"). See kubernetes-sigs/controller-tools#1484.
MODULE_PATH := $(shell go list -m)

# CONTAINER_TOOL defines the container tool to be used for building images.
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

LOCALBIN ?= $(shell pwd)/bin
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
KUSTOMIZE ?= $(LOCALBIN)/kustomize

.PHONY: all
all: build

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: tidy
tidy: ## Resolve module requirements and write go.sum (run this once after cloning).
	go mod tidy

.PHONY: manifests
manifests: controller-gen ## Generate CRDs and RBAC manifests from the markers in the Go code.
	$(CONTROLLER_GEN) rbac:roleName=redis-operator-manager-role crd paths=$(MODULE_PATH)/... output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate DeepCopy implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths=$(MODULE_PATH)/...

.PHONY: fmt
fmt: ## Run go fmt against the code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against the code.
	go vet ./...

.PHONY: test
test: ## Run the unit tests.
	go test ./... -coverprofile cover.out

.PHONY: build
build: fmt vet ## Build the manager binary into bin/manager.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: ## Run the controller against the cluster in ~/.kube/config.
	go run ./cmd/main.go

.PHONY: docker-build
docker-build: ## Build the controller image.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push the controller image.
	$(CONTAINER_TOOL) push ${IMG}

##@ Deployment

.PHONY: install
install: manifests kustomize ## Install the CRD into the cluster.
	$(KUSTOMIZE) build config/crd | kubectl apply -f -

.PHONY: uninstall
uninstall: kustomize ## Remove the CRD from the cluster.
	$(KUSTOMIZE) build config/crd | kubectl delete --ignore-not-found=true -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy the CRD and the controller to the cluster.
	cd config/manager && $(KUSTOMIZE) edit set image redis-operator-controller-manager=${IMG}
	$(KUSTOMIZE) build config/crd | kubectl apply -f -
	$(KUSTOMIZE) build config/default | kubectl apply -f -

.PHONY: undeploy
undeploy: kustomize ## Remove the controller and the CRD from the cluster.
	$(KUSTOMIZE) build config/default | kubectl delete --ignore-not-found=true -f -
	$(KUSTOMIZE) build config/crd | kubectl delete --ignore-not-found=true -f -

##@ Build Dependencies

$(LOCALBIN):
	mkdir -p $(LOCALBIN)

CONTROLLER_GEN: $(LOCALBIN)
	test -s $(CONTROLLER_GEN) || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

KUSTOMIZE: $(LOCALBIN)
	test -s $(KUSTOMIZE) || GOBIN=$(LOCALBIN) go install sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION)

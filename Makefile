
VERSION ?= $(shell  if [ ! -z $$(git tag --points-at HEAD) ] ; then git tag --points-at HEAD|cat ; else  git rev-parse --short HEAD|cat; fi )
SHA ?= $(shell git rev-parse --short HEAD)

ifeq ($V,1)
	Q =
	VV = -v
else
	Q = @
	VV =
endif

SRC = $(shell find . -name "*.go")
IMAGE ?= pivot

MINIKUBE := $(shell which minikube)
KUBECTL := $(shell which kubectl)
# make minikube's cluster, as in forge-operator's hack/minikube.sh.
K8S_VERSION ?= 1.37.3
CILIUM_VERSION ?= 1.20.5

build: pivot

pivot: $(SRC)
	$QCGO_ENABLED=0 go build $(VV) \
		-trimpath \
		-installsuffix cgo \
		-ldflags "-s -w -X main.Version=$(VERSION) -X main.Commit=$(SHA)" \
		-o $@ ./cmd/pivot/

pivot-%: $(SRC)
	$QGOOS=$(shell echo $@ | cut -d- -f2) GOARCH=$(shell echo $@ | cut -d- -f3) \
	CGO_ENABLED=0 go build $(VV) \
		-trimpath \
		-installsuffix cgo \
		-ldflags "-s -w -X main.Version=$(VERSION) -X main.Commit=$(SHA)" \
		-o $@ ./cmd/pivot/

cli: pivot-darwin-amd64 pivot-linux-amd64 pivot-darwin-arm64 pivot-linux-arm64

.PHONY: gosec lint
gosec:
	$Qgosec ./...

lint:
	$Qgolangci-lint run

container: Dockerfile pivot
	$Qdocker build -t $(IMAGE) .

.PHONY: test
test:
	$Qgo test $(VV) ./...

.PHONY: e2e
# e2e bootstraps a kind cluster with pivot and checks SSO and the GitOps
# loop; FORGE=gitea tests Gitea instead of Forgejo.
e2e: pivot
	$QPIVOT=./pivot hack/e2e/e2e.sh

.PHONY: minikube minikube-destroy minikube-registry tunnel registry-proxy
# minikube starts a 3-node minikube cluster, profile north, for development:
# kvm2 with Cilium on Linux, serving the Gateway API (the CRDs, and the
# cilium GatewayClass pivot run's Gateway is of), the registry addon, every
# PVC writable by rootless pods, and --remote, --argocd-host and
# --renovate-host (REMOTE=, ARGOCD_HOST=, RENOVATE_HOST=) resolving to the
# Gateway's Service in CoreDNS. macOS gets the ingress addon instead, for
# pivot run --expose ingress. It doesn't install anything pivot run does.
minikube: ## Spool up a local minikube cluster for development
	$QK8S_VERSION=$(K8S_VERSION) \
	  CILIUM_VERSION=$(CILIUM_VERSION) \
	  $(if $(filter command line environment,$(origin REMOTE)),REMOTE=$(REMOTE)) \
	  $(if $(filter command line environment,$(origin ARGOCD_HOST)),ARGOCD_HOST=$(ARGOCD_HOST)) \
	  $(if $(filter command line environment,$(origin RENOVATE_HOST)),RENOVATE_HOST=$(RENOVATE_HOST)) \
		hack/minikube.sh

# minikube-registry lets north's nodes pull images from the forge's
# registry once pivot run is done: each resolves --remote (REMOTE=) to the
# Gateway, and CRI-O trusts the pivot CA for it.
minikube-registry: ## Let the minikube nodes pull from the forge's registry
	$Q$(if $(filter command line environment,$(origin REMOTE)),REMOTE=$(REMOTE)) hack/minikube-registry.sh

minikube-destroy: ## Destroy the local minikube cluster
	$Q$(MINIKUBE) delete -p north

tunnel: ## Turn on minikube's tunnel, to reach the Gateway
	$Q$(MINIKUBE) tunnel -p north

registry-proxy: ## Turn on a port to push locally built images into the cluster
	$Q$(KUBECTL) port-forward --namespace kube-system service/registry 5000:80

.PHONY: clean real-clean
clean:
	$Qrm -rf pivot pivot-* infra postgres-operator blank.yaml .cni-north.yaml .ingress.yaml .coredns.yaml .Corefile cilium

real-clean: clean
	$Qgo clean -cache -testcache -modcache

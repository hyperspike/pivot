#!/bin/sh

export CILIUM_CLI_MODE=classic
# $0, not BASH_SOURCE, and no &>: /bin/sh may be dash, where neither works.
export SCRIPT_DIR=$( cd -- "$( dirname -- "$0" )" >/dev/null 2>&1 && pwd )
# Memory for every node. minikube node add has no --memory: the first one
# resets the profile to 2200MB, which the later ones copy, unless minikube's
# own memory setting is set, so it's passed to node add as MINIKUBE_MEMORY.
# The ISO's root filesystem takes about 1GB of it.
MEMORY=${MEMORY:-4g}
# The Gateway API's CRDs, which Cilium serves pivot's Gateway with, and which
# it needs installed before it starts. Cilium 1.20 supports v1.6; the
# standard channel has BackendTLSPolicy, which the Gateway checks the
# forge's and argocd-server's certificates with.
GATEWAY_API_VERSION=${GATEWAY_API_VERSION:-v1.6.3}
# The namespace pivot run puts the forge, and its Gateway, in: --namespace.
NAMESPACE=${NAMESPACE:-pivot}


bootcluster_linux() {
	name=$1
	clusterid=$2
	podcidr=$3
	servicecidr=$4

	helm repo add cilium https://helm.cilium.io/ || true
	helm repo update cilium
	helm pull cilium/cilium --untar

	echo "---
kind: ConfigMap
apiVersion: v1
metadata:
  name: blank-cni
  namespace: kube-system
data:
  description: This CM intentioanlly left blank to fake out minikube/kubeadm
" > blank.yaml
	minikube start --memory "$MEMORY" --container-runtime=cri-o \
		--kubernetes-version=v${K8S_VERSION} \
		--extra-config kubeadm.pod-network-cidr=$podcidr \
		--service-cluster-ip-range $servicecidr \
		--extra-config kubeadm.skip-phases=addon/kube-proxy \
		--network north-south \
		--subnet 10.59.0.0/16 \
		--host-only-cidr 10.59.0.0/16 \
		--dns-domain cluster.$name --cni=blank.yaml --profile=$name

	# Before Cilium's chart is rendered: --validate checks its GatewayClass
	# against the cluster's APIs.
	minikube kubectl -p $name -- apply --server-side -f \
		https://github.com/kubernetes-sigs/gateway-api/releases/download/${GATEWAY_API_VERSION}/standard-install.yaml
	echo "---
apiVersion: v1
kind: ConfigMap
metadata:
  name: bgp-config
  namespace: kube-system
data:
  config.yaml: |
    peers: []
    #- peer-address: 10.0.0.1
    #  peer-asn: 64512
    #  my-asn: 64512
    address-pools: []
    #- name: default
    #  protocol: bgp
    #  addresses:
    #  - 192.168.39.0/24
---
" > .cni-$name.yaml
	helm template cilium cilium --validate --version ${CILIUM_VERSION} --namespace kube-system \
		--set cluster.name=$name \
		--set cluster.id=$clusterid \
		--set externalIPs.enabled=true \
		--set ipam.operator.clusterPoolIPv4PodCIDRList=$podcidr  \
		--set ipv4NativeRoutingCIDR=10.0.0.0/8 \
		--set routingMode="native" \
		--set autoDirectNodeRoutes=true \
		--set operator.replicas=1 \
		--set socketLB.enabled=true \
		--set kubeProxyReplacement=true \
		--set k8sServiceHost=$(minikube ip -p $name) \
		--set gatewayAPI.enabled=true \
		--set gatewayAPI.gatewayClass.create=true \
		--set localRedirectPolicy=true \
		--set loadBalancer.l7.backend=envoy \
		--set-string extraConfig.enable-envoy-config=true \
		--set socketLB.hostNamespaceOnly=true \
		--set hostPort.enabled=true \
		--set externalIPs.enabled=true \
		--set bgpControlPlane.enabled=true \
		--set endpointRoutes.enabled=true \
		--set nodePort.enabled=true \
		--set k8sServicePort=8443 >> .cni-$name.yaml
	minikube kubectl  -p $name --  apply -f .cni-$name.yaml
	MINIKUBE_MEMORY=$MEMORY minikube node add -p $name
	MINIKUBE_MEMORY=$MEMORY minikube node add -p $name
	# PVCs on the worker nodes aren't writable by rootless pods without this.
	minikube kubectl -p $name -- apply -f ${SCRIPT_DIR}/storage.yaml
	# sleep 15 #@TODO build a watch loop
}

bootcluster_macos() {
	name=$1
	clusterid=$2
	podcidr=$3
	servicecidr=$4

	minikube start --memory "$MEMORY" --container-runtime=cri-o \
		--kubernetes-version=v${K8S_VERSION} \
		--extra-config kubeadm.pod-network-cidr=$podcidr \
		--service-cluster-ip-range $servicecidr \
		--network north-south \
		--subnet 10.59.0.0/16 \
		--host-only-cidr 10.59.0.0/16 \
		--dns-domain cluster.$name --cni=cilium --profile=$name
}

# ingress_nginx is for macOS, whose minikube runs its own Cilium, without
# the Gateway API: pivot run needs --expose ingress there.
ingress_nginx() {
	minikube addons enable ingress -p north
	# sed reads from a pipe, not -i: GNU and BSD (macOS) sed disagree on -i.
	kubectl get svc -n ingress-nginx ingress-nginx-controller -o yaml |
		sed -e 's/NodePort/LoadBalancer/' -e '/allocateNode/d' > .ingress.yaml
	kubectl apply -f .ingress.yaml
	kubectl apply -f ${SCRIPT_DIR}/ingress.yaml
	kubectl delete po -n ingress-nginx -l app.kubernetes.io/component=controller
}

addons() {
	kubectl delete pod -l k8s-app=kube-dns -n kube-system
	minikube addons enable registry -p north
	if [ "$OS" = "Darwin" ]; then
		ingress_nginx
	fi
	kubectl delete pod -l k8s-app=kube-dns -n kube-system
	# sed reads from a pipe, not -i: GNU and BSD (macOS) sed disagree on -i.
	kubectl get deployment -n kube-system coredns -o yaml |
		sed -e 's/\(replicas:\).*/\1 2/' > .coredns.yaml
	kubectl apply -f .coredns.yaml

}

# pivot needs --remote and --argocd-host to resolve from inside the cluster
# (argocd-server discovers the forge's OIDC provider there, and repo-server
# pulls infra from it), so point both at the Service Cilium makes for pivot's
# Gateway in CoreDNS, as hack/e2e/e2e.sh does for its ingress controller, and
# --renovate-host with them. The Service is there once pivot run has made the
# Gateway; until then the names don't resolve. REMOTE= ARGOCD_HOST=
# RENOVATE_HOST= (empty) skips it.
dns() {
	remote=${REMOTE-git.local.net}
	argocd=${ARGOCD_HOST-argocd.local.net}
	renovate=${RENOVATE_HOST-renovate.local.net}
	if [ -z "$remote$argocd$renovate" ]; then
		return
	fi
	svc=cilium-gateway-pivot.$NAMESPACE.svc.cluster.$1
	if [ "$OS" = "Darwin" ]; then
		svc=ingress-nginx-controller.ingress-nginx.svc.cluster.$1
	fi
	kubectl get configmap coredns -n kube-system -o jsonpath='{.data.Corefile}' |
		awk -v r="$remote" -v a="$argocd" -v n="$renovate" -v svc="$svc" '
			/^ *rewrite name exact / { next }
			/^ *kubernetes / && !done {
				if (r != "") print "    rewrite name exact " r " " svc
				if (a != "") print "    rewrite name exact " a " " svc
				if (n != "") print "    rewrite name exact " n " " svc
				done = 1
			}
			{ print }' > .Corefile
	kubectl create configmap coredns -n kube-system --from-file=Corefile=.Corefile \
		--dry-run=client -o yaml | kubectl apply -f -
	kubectl rollout restart -n kube-system deploy/coredns
	kubectl rollout status -n kube-system deploy/coredns --timeout=120s
}

OS=$(uname)

if [ "$OS" = "Darwin" ]; then
	bootcluster_macos north 1 10.60.0.0/16 10.96.0.0/16
elif [ "$OS" = "Linux" ]; then
	bootcluster_linux north 1 10.60.0.0/16 10.96.0.0/16
else
	echo "Unsupported OS"
	exit 1
fi

addons
dns north

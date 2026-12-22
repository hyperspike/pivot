#!/bin/sh
# Lets the kubelets of the north minikube cluster pull images from the
# forge's registry, after pivot run: each node resolves --remote to the
# ingress controller and trusts the pivot CA for it. pivot itself doesn't
# touch nodes; on a real cluster, see "The nodes" in docs/actions.md.
#
# A node's changes last until it restarts, so run it again after
# minikube stop and start. REMOTE= picks the host (git.local.net, pivot's
# default).
set -eu

remote=${REMOTE:-git.local.net}
profile=${PROFILE:-north}

# Socket load balancing reaches Service IPs from the node's own network
# namespace too (hack/minikube.sh sets socketLB.hostNamespaceOnly), so CRI-O
# can use the ingress controller's ClusterIP.
ip=$(kubectl get svc -n ingress-nginx ingress-nginx-controller -o jsonpath='{.spec.clusterIP}')
ca=$(kubectl get secret -n cert-manager pivot-ca -o jsonpath='{.data.ca\.crt}')
if [ -z "$ip" ] || [ -z "$ca" ]; then
	echo "no ingress controller IP or pivot CA: run make minikube and pivot run first" >&2
	exit 1
fi

for node in $(minikube node list -p "$profile" | cut -f1); do
	echo "$node: $remote -> $ip, trusting the pivot CA"
	minikube ssh -p "$profile" -n "$node" -- "
		sudo sed -i '/ $remote\$/d' /etc/hosts &&
		echo '$ip $remote' | sudo tee -a /etc/hosts >/dev/null &&
		sudo mkdir -p /etc/containers/certs.d/$remote &&
		echo '$ca' | base64 -d | sudo tee /etc/containers/certs.d/$remote/ca.crt >/dev/null"
done

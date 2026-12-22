#!/usr/bin/env bash
# End-to-end test: bootstrap a kind cluster with pivot, then check SSO and
# the GitOps loop. Run it with `make e2e`, or directly:
#
#   FORGE=gitea hack/e2e/e2e.sh
#
# It needs docker, kind, kubectl, curl and jq, and with IMAGE_UPDATER=1 git and
# gpg. See docs/README.md#end-to-end-test.
set -Eeuo pipefail

FORGE=${FORGE:-forgejo}
CLUSTER=${CLUSTER:-pivot-e2e}
REMOTE=${REMOTE:-git.pivot.test}
ARGOCD_HOST=${ARGOCD_HOST:-argocd.pivot.test}
PIVOT=${PIVOT:-./pivot}
# KEEP=1 leaves the cluster running after the test, to look around.
KEEP=${KEEP:-0}
# How long pivot check may take to report everything healthy.
HEALTH_TIMEOUT=${HEALTH_TIMEOUT:-1500}
# How long Argo CD may take to sync a merge. Argo CD polls about every 3
# minutes, so syncing within this shows the forge's webhook works.
SYNC_TIMEOUT=${SYNC_TIMEOUT:-90}
# GATEKEEPER=1 runs pivot with --gatekeeper, and checks its policies apply.
GATEKEEPER=${GATEKEEPER:-0}
# IMAGE_UPDATER=1 runs pivot with --image-updater, and checks the bot's push
# rule and that Argo CD syncs a commit signed with the bot's key. It needs
# git and gpg too.
IMAGE_UPDATER=${IMAGE_UPDATER:-0}
# The kind node image; empty for kind's default.
KIND_IMAGE=${KIND_IMAGE:-}
# ingress-nginx is what forge-operator's Ingress defaults to. The kind
# provider's manifest, pinned to the commit of controller-v1.15.1.
INGRESS_NGINX_MANIFEST=${INGRESS_NGINX_MANIFEST:-https://raw.githubusercontent.com/kubernetes/ingress-nginx/0a5901f3c64f11e92e487799b8da3f00cca37515/deploy/static/provider/kind/deploy.yaml}

NAMESPACE=pivot
ARGOCD=argocd
INGRESS_SVC=ingress-nginx-controller.ingress-nginx.svc.cluster.local

PIVOT=$(cd "$(dirname "$PIVOT")" && pwd)/$(basename "$PIVOT")
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/pivot-e2e.XXXXXX")}
ARTIFACTS=${ARTIFACTS:-$WORK/artifacts}
mkdir -p "$WORK" "$ARTIFACTS"
export KUBECONFIG=$WORK/kubeconfig
# pivot reads PIVOT_* from the environment; don't let the caller's leak in.
unset "${!PIVOT_@}"

log() { printf '\n==> %s\n' "$*" >&2; }
fail() { printf '\nFAIL: %s\n' "$*" >&2; exit 1; }

for tool in docker kind kubectl curl jq; do
	command -v "$tool" >/dev/null || fail "$tool is not installed"
done
[ -x "$PIVOT" ] || fail "no pivot binary at $PIVOT; run make first"
case $FORGE in forgejo | gitea) ;; *) fail "FORGE must be forgejo or gitea, not $FORGE" ;; esac

PF_PID=

# forge_name is the Forge pivot run created: the one with pivot's label, or
# gitea, as pivot v0.6.0 and earlier named it whichever forge ran. Its
# directory in infra/, its Application and its pod are named after it.
forge_name() {
	local name
	name=$(kubectl get forges -n "$NAMESPACE" -l pivot.hyperspike.io/forge=true \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
	echo "${name:-gitea}"
}

diagnostics() {
	log "diagnostics, also in $ARTIFACTS"
	local d=$ARTIFACTS
	kubectl get nodes -o wide >"$d/nodes.txt" 2>&1 || true
	kubectl get pods -A -o wide >"$d/pods.txt" 2>&1 || true
	kubectl get events -A --sort-by=.lastTimestamp >"$d/events.txt" 2>&1 || true
	kubectl get forges,users,orgs,repos,oauthapps -A -o yaml >"$d/forge-resources.yaml" 2>&1 || true
	kubectl get certificates,clusterissuers -A -o wide >"$d/certificates.txt" 2>&1 || true
	kubectl get ingress -A -o wide >"$d/ingresses.txt" 2>&1 || true
	kubectl get applications,applicationsets,appprojects -n "$ARGOCD" -o yaml >"$d/argocd-apps.yaml" 2>&1 || true
	kubectl get configmap coredns -n kube-system -o jsonpath='{.data.Corefile}' >"$d/Corefile" 2>&1 || true
	(cd "$WORK" && "$PIVOT" check) >"$d/pivot-check.txt" 2>&1 || true
	local ns pod
	kubectl get pods -A --no-headers -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name 2>/dev/null |
		while read -r ns pod; do
			case $ns in "$NAMESPACE" | "$ARGOCD" | forge-operator | cert-manager | cnpg-system | ingress-nginx | valkey-operator* | kube-system)
				kubectl logs -n "$ns" "$pod" --all-containers --prefix --tail=2000 >"$d/logs-$ns-$pod.txt" 2>&1 || true
				;;
			esac
		done
	echo "--- pods" >&2
	cat "$d/pods.txt" >&2
	echo "--- pivot check" >&2
	cat "$d/pivot-check.txt" >&2
	echo "--- Application conditions" >&2
	kubectl get applications -n "$ARGOCD" -o json 2>/dev/null | jq -r '.items[] |
		"\(.metadata.name): sync=\(.status.sync.status) revision=\(.status.sync.revision // .status.sync.revisions) health=\(.status.health.status)",
		(.status.conditions // [] | .[] | "  \(.type): \(.message)"),
		(.status.operationState // {} | select(.phase != null) | "  operation \(.phase): \(.message)")' >&2 || true
	echo "--- warning events" >&2
	kubectl get events -A --field-selector type=Warning --sort-by=.lastTimestamp 2>/dev/null | tail -40 >&2 || true
	for target in "$NAMESPACE/$(forge_name)-0" "forge-operator/deploy/forge-operator-controller-manager" \
		"$ARGOCD/deploy/argocd-server" "$ARGOCD/statefulset/argocd-application-controller"; do
		echo "--- logs $target" >&2
		kubectl logs -n "${target%%/*}" "${target#*/}" --all-containers --tail=60 >&2 2>/dev/null || true
	done
}

cleanup() {
	local rc=$?
	# A failing command here mustn't skip the rest: the diagnostics, the
	# cluster's deletion, and exiting with the test's status.
	set +e
	[ -n "$PF_PID" ] && kill "$PF_PID" 2>/dev/null || true
	if [ "$rc" -ne 0 ]; then
		diagnostics
	fi
	if [ "$KEEP" = 1 ]; then
		log "keeping cluster $CLUSTER; KUBECONFIG=$KUBECONFIG"
	else
		kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
	fi
	exit "$rc"
}
trap cleanup EXIT

# --- cluster -----------------------------------------------------------

log "creating kind cluster $CLUSTER"
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
  kubeadmConfigPatches:
  - |
    kind: InitConfiguration
    nodeRegistration:
      kubeletExtraArgs:
        node-labels: "ingress-ready=true"
EOF
kind create cluster --name "$CLUSTER" --config "$WORK/kind.yaml" --wait 120s ${KIND_IMAGE:+--image "$KIND_IMAGE"}

log "installing ingress-nginx"
kubectl apply -f "$INGRESS_NGINX_MANIFEST"
# The admission jobs delete themselves when they finish, and the controller
# doesn't start until they've made its webhook's certificate.
kubectl rollout status -n ingress-nginx deploy/ingress-nginx-controller --timeout=300s

# pivot needs --remote to resolve from inside the cluster (argocd-server
# discovers the forge's OIDC provider there, and the registry names it as its
# token endpoint), and --argocd-host for the SSO callback. Both go to the
# ingress controller.
log "pointing $REMOTE and $ARGOCD_HOST at the ingress controller in CoreDNS"
kubectl get configmap coredns -n kube-system -o jsonpath='{.data.Corefile}' |
	awk -v r="$REMOTE" -v a="$ARGOCD_HOST" -v svc="$INGRESS_SVC" '
		/^ *kubernetes / && !done {
			print "    rewrite name exact " r " " svc
			print "    rewrite name exact " a " " svc
			done = 1
		}
		{ print }' >"$WORK/Corefile"
grep -q "rewrite name exact $REMOTE" "$WORK/Corefile" || fail "couldn't add the rewrite to CoreDNS's Corefile"
kubectl create configmap coredns -n kube-system --from-file=Corefile="$WORK/Corefile" --dry-run=client -o yaml |
	kubectl apply -f -
kubectl rollout restart -n kube-system deploy/coredns
kubectl rollout status -n kube-system deploy/coredns --timeout=120s

# --- pivot -------------------------------------------------------------

cd "$WORK"
flags=(--forge "$FORGE" --remote "$REMOTE" --argocd-host "$ARGOCD_HOST")
pre_flags=(--remote "$REMOTE" --argocd-host "$ARGOCD_HOST")
if [ "$GATEKEEPER" = 1 ]; then
	flags+=(--gatekeeper)
	pre_flags+=(--gatekeeper)
fi
if [ "$IMAGE_UPDATER" = 1 ]; then
	flags+=(--image-updater)
	pre_flags+=(--image-updater)
fi

log "pivot check --pre"
"$PIVOT" check --pre "${pre_flags[@]}"

log "pivot run ${flags[*]}"
"$PIVOT" run "${flags[@]}"

log "waiting up to ${HEALTH_TIMEOUT}s for pivot check to pass"
deadline=$((SECONDS + HEALTH_TIMEOUT))
while :; do
	if "$PIVOT" check -f json >"$WORK/check.json" 2>/dev/null &&
		jq -e 'length > 0 and all(.outcome == "pass")' "$WORK/check.json" >/dev/null; then
		break
	fi
	if [ "$SECONDS" -ge "$deadline" ]; then
		"$PIVOT" check || true
		fail "pivot check didn't pass within ${HEALTH_TIMEOUT}s"
	fi
	jq -r '.[] | select(.outcome != "pass") | "  \(.outcome) \(.name): \(.detail)"' "$WORK/check.json" 2>/dev/null | head -5 >&2 || true
	sleep 20
done
"$PIVOT" check
FORGE_NAME=$(forge_name)
echo "the Forge is $FORGE_NAME" >&2
jq -e 'any(.name | startswith("Forge ")) and any(.name | startswith("OAuthApp ")) and
	any(.name == "pivot CA certificate") and any(.name == "Application \($app)")' --arg app "$FORGE_NAME" \
	"$WORK/check.json" >/dev/null ||
	fail "pivot check didn't report the CA, the Forge, the OAuthApps and the $FORGE_NAME Application"

if [ "$GATEKEEPER" = 1 ]; then
	log "checking Gatekeeper's policies"
	jq -e 'any(.name == "Application gatekeeper") and any(.name == "Application gatekeeper-policies")' \
		"$WORK/check.json" >/dev/null || fail "pivot check didn't report the gatekeeper and gatekeeper-policies Applications"
	# Gatekeeper generates a ValidatingAdmissionPolicy for each CEL template,
	# and a binding for each constraint, which the API server checks itself.
	deadline=$((SECONDS + 300))
	until kubectl get validatingadmissionpolicybinding -o name 2>/dev/null | grep -q pivot-privileged-container; do
		[ "$SECONDS" -lt "$deadline" ] || {
			kubectl get validatingadmissionpolicies,validatingadmissionpolicybindings >&2 || true
			kubectl get constrainttemplates -o yaml >"$ARTIFACTS/constrainttemplates.yaml" || true
			fail "Gatekeeper didn't generate a binding for pivot-privileged-container"
		}
		sleep 5
	done
	# The constraints only warn: a privileged Pod is admitted, with a warning.
	out=$(kubectl run gatekeeper-probe -n default --image=registry.k8s.io/pause:3.10 --restart=Never \
		--privileged --dry-run=server -o name 2>&1) || fail "a privileged Pod was refused, but the constraints only warn: $out"
	grep -q "Privileged container is not allowed" <<<"$out" ||
		fail "no warning about a privileged Pod: $out"
	echo "ok: the API server warns about a privileged Pod" >&2
	# The audit lists what's already running against the constraints.
	deadline=$((SECONDS + 180))
	until [ -n "$(kubectl get pivotcontainerlimits pivot-memory-limits -o jsonpath='{.status.auditTimestamp}' 2>/dev/null)" ]; do
		[ "$SECONDS" -lt "$deadline" ] || fail "Gatekeeper's audit didn't check pivot-memory-limits"
		sleep 10
	done
	kubectl get constraints >&2
fi

# Reach the ingress controller from here through a port-forward, with the
# right Host and SNI, and trust the pivot CA.
kubectl get secret -n cert-manager pivot-ca -o jsonpath='{.data.ca\.crt}' | base64 -d >"$WORK/ca.crt"
kubectl port-forward -n ingress-nginx svc/ingress-nginx-controller :443 >"$WORK/port-forward.log" 2>&1 &
PF_PID=$!
for _ in $(seq 30); do
	PORT=$(sed -n 's/^Forwarding from 127.0.0.1:\([0-9]*\).*/\1/p' "$WORK/port-forward.log" | head -1)
	[ -n "$PORT" ] && break
	sleep 1
done
[ -n "${PORT:-}" ] || fail "port-forward to the ingress controller didn't start: $(cat "$WORK/port-forward.log")"
https() { # https <host> <curl args...>
	local host=$1
	shift
	curl -sS --cacert "$WORK/ca.crt" --resolve "$host:$PORT:127.0.0.1" "$@"
}

# --- SSO ---------------------------------------------------------------

# argocd-server discovers the forge's OIDC provider when someone signs in, so
# an issuer the discovery document disagrees with fails here (#273).
log "checking SSO: https://$ARGOCD_HOST/auth/login"
read -r code location < <(https "$ARGOCD_HOST" -o "$WORK/login.body" -w '%{http_code} %{redirect_url}\n' \
	"https://$ARGOCD_HOST:$PORT/auth/login")
echo "status $code, Location $location" >&2
case $code in 302 | 303) ;; *) fail "GET /auth/login returned $code, not a redirect: $(head -c 500 "$WORK/login.body")" ;; esac
case $location in
"https://$REMOTE/login/oauth/authorize?"*) ;;
*) fail "GET /auth/login redirected to $location, not https://$REMOTE/login/oauth/authorize" ;;
esac
case $location in
*"redirect_uri=https%3A%2F%2F$ARGOCD_HOST%2Fauth%2Fcallback"*) ;;
*) fail "the authorize URL's redirect_uri isn't https://$ARGOCD_HOST/auth/callback: $location" ;;
esac
echo "ok: Argo CD sends sign-ins to the forge" >&2

# --- GitOps loop ---------------------------------------------------------

# A change through a pull request, merged by the forge, which signs the
# merge commit. Argo CD must sync it, by the webhook, before its poll.
log "checking the GitOps loop"
PASSWORD=$("$PIVOT" password)
api() { # api <method> <path> [json body]
	local args=(-u "pivot:$PASSWORD" -X "$1" -H 'Content-Type: application/json' -o "$WORK/api.out" -w '%{http_code}')
	[ $# -ge 3 ] && args+=(--data "$3")
	local code
	code=$(https "$REMOTE" "${args[@]}" "https://$REMOTE:$PORT/api/v1$2") || code=000
	if [ "${code:0:1}" != 2 ]; then
		echo "$1 $2: $code $(head -c 500 "$WORK/api.out")" >&2
		return 1
	fi
	cat "$WORK/api.out"
}
RUN_ID=$(date +%s)
BRANCH=e2e-$RUN_ID
FILE=$FORGE_NAME/$FORGE_NAME.yaml

file=$(api GET "/repos/infra/infra/contents/$FILE?ref=main")
old=$(jq -r .content <<<"$file" | base64 -d)
new=$(printf '%s\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: pivot-e2e\n  namespace: %s\ndata:\n  run: "%s"\n' \
	"$old" "$NAMESPACE" "$RUN_ID")
body=$(jq -n --arg content "$(printf '%s' "$new" | base64 | tr -d '\n')" --arg sha "$(jq -r .sha <<<"$file")" \
	--arg branch "$BRANCH" '{content: $content, sha: $sha, branch: "main", new_branch: $branch,
		message: "e2e: add a ConfigMap"}')
api PUT "/repos/infra/infra/contents/$FILE" "$body" >/dev/null
echo "committed $FILE to $BRANCH" >&2

pr=$(api POST /repos/infra/infra/pulls "$(jq -n --arg head "$BRANCH" \
	'{head: $head, base: "main", title: "e2e: add a ConfigMap"}')" | jq -r .number)
echo "opened pull request #$pr" >&2

# The forge signs the merge with its own key, which pivot run adds to
# argocd-gpg-keys-cm last. The repo server reads that ConfigMap from a volume,
# which the kubelet refreshes only every minute or two, so a merge right after
# pivot check passes can reach Argo CD before the key does. Wait for every key
# in the ConfigMap to be in the repo server's keyring: that's how long a user
# would wait for Argo CD to sync the forge's first signed commit.
KEYRING_TIMEOUT=${KEYRING_TIMEOUT:-300}
keys=$(kubectl get configmap argocd-gpg-keys-cm -n "$ARGOCD" -o json | jq -r '.data // {} | keys[]')
[ -n "$keys" ] || fail "argocd-gpg-keys-cm trusts no keys"
deadline=$((SECONDS + KEYRING_TIMEOUT))
start=$SECONDS
for key in $keys; do
	until kubectl exec -n "$ARGOCD" deploy/argocd-repo-server -c repo-server -- \
		gpg --homedir /app/config/gpg/keys --list-keys "$key" >/dev/null 2>&1; do
		[ "$SECONDS" -lt "$deadline" ] ||
			fail "the repo server hadn't imported key $key from argocd-gpg-keys-cm within ${KEYRING_TIMEOUT}s"
		sleep 5
	done
done
echo "the repo server trusts $(wc -w <<<"$keys") keys, after $((SECONDS - start))s" >&2

MERGED_AFTER=$(date -u +%Y-%m-%dT%H:%M:%SZ)
# The forge works out whether a new pull request can merge in the
# background, and refuses to merge it until it has.
merged=
for _ in $(seq 30); do
	if api POST "/repos/infra/infra/pulls/$pr/merge" '{"Do": "merge"}' >/dev/null 2>"$WORK/merge.err"; then
		merged=1
		break
	fi
	sleep 2
done
[ -n "$merged" ] || fail "couldn't merge pull request #$pr: $(cat "$WORK/merge.err")"
SHA=$(api GET "/repos/infra/infra/pulls/$pr" | jq -r .merge_commit_sha)
[ -n "$SHA" ] && [ "$SHA" != null ] || fail "pull request #$pr has no merge commit"
parents=$(api GET "/repos/infra/infra/git/commits/$SHA" | jq '.parents | length')
[ "$parents" = 2 ] || fail "merge of #$pr made $SHA with $parents parents, not a merge commit"
echo "merged #$pr as $SHA" >&2

start=$SECONDS
deadline=$((SECONDS + SYNC_TIMEOUT))
while :; do
	# One failed get, such as a blip in the API server, is retried.
	app=$(kubectl get application "$FORGE_NAME" -n "$ARGOCD" -o json 2>/dev/null) || app='{}'
	revision=$(jq -r .status.sync.revision <<<"$app")
	sync=$(jq -r .status.sync.status <<<"$app")
	run=$(kubectl get configmap pivot-e2e -n "$NAMESPACE" -o jsonpath='{.data.run}' 2>/dev/null || true)
	if [ "$revision" = "$SHA" ] && [ "$sync" = Synced ] && [ "$run" = "$RUN_ID" ]; then
		break
	fi
	if [ "$SECONDS" -ge "$deadline" ]; then
		jq '.status.conditions, .status.operationState.message' <<<"$app" >&2 || true
		fail "Argo CD didn't sync $SHA within ${SYNC_TIMEOUT}s: the $FORGE_NAME Application is $sync at $revision"
	fi
	sleep 3
done
echo "ok: Argo CD synced $SHA in $((SECONDS - start))s" >&2

# Argo CD also polls, so a sync alone doesn't show the webhook worked: it
# must have asked for the Application's refresh when the push came in.
server_log=$(kubectl logs -n "$ARGOCD" -l app.kubernetes.io/name=argocd-server --since-time="$MERGED_AFTER" --tail=-1)
if ! grep -q "Requested app '$FORGE_NAME' refresh" <<<"$server_log"; then
	grep -i -E 'webhook|push event' <<<"$server_log" >&2 || true
	fail "Argo CD synced $SHA, but not because of the forge's webhook: argocd-server didn't refresh the $FORGE_NAME Application"
fi
echo "ok: the forge's webhook made Argo CD refresh the $FORGE_NAME Application" >&2

if [ "$IMAGE_UPDATER" = 1 ]; then
	log "checking Image Updater's bot"
	kubectl rollout status -n "$ARGOCD" deploy/argocd-image-updater-controller --timeout=300s
	for s in argocd-image-updater-signing-key argocd-image-updater-git argocd-image-updater-registry; do
		kubectl get secret -n "$ARGOCD" "$s" >/dev/null || fail "no Secret $ARGOCD/$s"
	done
	BOT_TOKEN=$(kubectl get secret -n "$ARGOCD" argocd-image-updater-git -o jsonpath='{.data.password}' | base64 -d)
	bot_create() { # bot_create <path>: create a file on main as the bot, through the API
		local body
		body=$(jq -n --arg content "$(printf 'e2e %s\n' "$RUN_ID" | base64 | tr -d '\n')" \
			'{content: $content, branch: "main", message: "e2e: as the bot"}')
		https "$REMOTE" -H "Authorization: token $BOT_TOKEN" -H 'Content-Type: application/json' -X POST \
			--data "$body" -o "$WORK/bot.out" -w '%{http_code}' "https://$REMOTE:$PORT/api/v1/repos/infra/infra/contents/$1"
	}
	# The same call for a write-back file works, so a refusal below is the
	# push rule's.
	code=$(bot_create e2e-probe/.argocd-source-api.yaml) || code=000
	[ "${code:0:1}" = 2 ] || fail "the bot couldn't create a write-back file on main: $code $(head -c 500 "$WORK/bot.out")"
	for path in e2e-probe/notes.yaml init/.argocd-source-init.yaml "$FORGE_NAME/.argocd-source-$FORGE_NAME.yaml"; do
		code=$(bot_create "$path") || code=000
		[ "${code:0:1}" != 2 ] || fail "the bot could create $path on main"
	done
	echo "ok: the forge refuses the bot's other changes to main" >&2

	# As Image Updater would: a commit of a write-back file, signed with the
	# bot's key, pushed to main over git.
	export GNUPGHOME=$WORK/gnupg
	mkdir -m 700 "$GNUPGHOME"
	kubectl get secret -n "$ARGOCD" argocd-image-updater-signing-key -o jsonpath='{.data.private\.asc}' |
		base64 -d | gpg --batch --import 2>/dev/null
	# The keyring is new, so the bot's is the only key in it.
	KEY_ID=$(gpg --batch --list-secret-keys --with-colons | awk -F: '$1 == "sec" { print $5; exit }')
	[ -n "$KEY_ID" ] || fail "couldn't import the bot's signing key"
	git_bot=(git -c http.sslCAInfo="$WORK/ca.crt" -c http.curloptResolve="$REMOTE:$PORT:127.0.0.1"
		-c user.name=image-updater -c user.email=image-updater@noreply.invalid)
	"${git_bot[@]}" clone -q "https://image-updater:$BOT_TOKEN@$REMOTE:$PORT/infra/infra.git" "$WORK/bot-clone"
	mkdir -p "$WORK/bot-clone/e2e-probe"
	printf 'kustomize:\n  images:\n  - registry.k8s.io/pause:3.10\n' >"$WORK/bot-clone/e2e-probe/.argocd-source-e2e-probe.yaml"
	"${git_bot[@]}" -C "$WORK/bot-clone" add e2e-probe
	"${git_bot[@]}" -C "$WORK/bot-clone" commit -q -S"$KEY_ID" -m "e2e: a write-back as the bot"
	"${git_bot[@]}" -C "$WORK/bot-clone" push -q origin main || fail "the forge refused the bot's write-back to main"
	BOT_SHA=$(git -C "$WORK/bot-clone" rev-parse HEAD)
	echo "the bot pushed $BOT_SHA, signed with $KEY_ID" >&2

	# Argo CD checks the signature of the head of main when it resolves it.
	kubectl annotate application "$FORGE_NAME" -n "$ARGOCD" argocd.argoproj.io/refresh=hard --overwrite >/dev/null
	deadline=$((SECONDS + SYNC_TIMEOUT))
	while :; do
		app=$(kubectl get application "$FORGE_NAME" -n "$ARGOCD" -o json 2>/dev/null) || app='{}'
		revision=$(jq -r .status.sync.revision <<<"$app")
		sync=$(jq -r .status.sync.status <<<"$app")
		errors=$(jq -r '[.status.conditions[]? | select(.type | test("Error"))] | length' <<<"$app")
		if [ "$revision" = "$BOT_SHA" ] && [ "$sync" = Synced ] && [ "$errors" = 0 ]; then
			break
		fi
		if [ "$SECONDS" -ge "$deadline" ]; then
			jq '.status.conditions' <<<"$app" >&2 || true
			fail "Argo CD didn't accept the bot's commit $BOT_SHA: the $FORGE_NAME Application is $sync at $revision"
		fi
		sleep 3
	done
	echo "ok: Argo CD syncs a commit signed with the bot's key" >&2
fi

log "PASS: pivot run ${flags[*]}"

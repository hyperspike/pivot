package kubernetes

import (
	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Argo CD's cache is a Valkey that valkey-operator runs, not the chart's
// Redis. It's standalone, cluster mode off: Argo CD's Redis client and
// argocd-agent's principal's speak to one server or to Sentinel, not to a
// Valkey Cluster. With ProfileHA the one primary has replicas, Sentinels
// fail it over, and HAProxy sends the Service's connections to whichever
// server is the primary, so the clients connect to the Service as they
// would to a single server. A cache, so it keeps nothing on disk. It's
// named as the chart's Redis was, so its Service is what the principal
// reaches by default, argocd-redis:6379.
const (
	// ArgoRedis is the Valkey, its Service, and the Secret holding its
	// password, which pivot makes, so it isn't committed.
	ArgoRedis = "argocd-redis"
	// ArgoRedisKey is the key of the password in ArgoRedis's Secret: the
	// one the Argo CD chart reads an external Redis's password from.
	ArgoRedisKey = "redis-password"
	// ArgoRedisFile holds the Valkey in Argo CD's directory of the infra
	// repo.
	ArgoRedisFile = ArgoRedis + ".yaml"

	argoRedisList = "argocd-redis"

	// With ProfileHA: the primary's replicas, the Sentinels (three, so a
	// majority survives losing one) and the HAProxy pods.
	argoRedisReplicas  = 2
	argoRedisSentinels = 3
	argoRedisHAProxies = 2
)

// ArgoRedisValkey is Argo CD's Valkey for p. Only Argo CD's pods and
// argocd-agent's principal may connect to it. valkey-operator can't add or
// remove Sentinel once the Valkey exists.
func ArgoRedisValkey(p Profile) *unstructured.Unstructured {
	client := func(label, value string) interface{} {
		return map[string]interface{}{"podSelector": map[string]interface{}{
			"matchLabels": map[string]interface{}{label: value},
		}}
	}
	spec := map[string]interface{}{
		"standalone":  true,
		"emptyDir":    map[string]interface{}{},
		"persistence": map[string]interface{}{"mode": "none"},
		"servicePassword": map[string]interface{}{
			NAME: ArgoRedis, secretKeyKey: ArgoRedisKey,
		},
		"networkPolicy": map[string]interface{}{
			enabledKey: true,
			"clients": []interface{}{
				client("app.kubernetes.io/part-of", ARGOCD),
				client("app.kubernetes.io/name", principalName),
			},
		},
	}
	if p == ProfileHA {
		spec["replicas"] = int64(argoRedisReplicas)
		spec["sentinel"] = map[string]interface{}{
			"replicas": int64(argoRedisSentinels),
			"haproxy":  map[string]interface{}{"replicas": int64(argoRedisHAProxies)},
		}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       kindValkey,
		// No app.kubernetes.io/part-of: argocd. valkey-operator copies
		// the Valkey's labels to what it makes, its Secrets among them,
		// and Argo CD reads every Secret of its namespace with that label
		// as its settings.
		METADATA: map[string]interface{}{NAME: ArgoRedis, NAMESPACE: ARGOCD},
		SPEC:     spec,
	}}
}

// argoRedisSecret is the Secret holding the Valkey's password.
func argoRedisSecret(password string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION:    "v1",
		KIND:          kindSecret,
		METADATA:      map[string]interface{}{NAME: ArgoRedis, NAMESPACE: ARGOCD},
		TYPE:          secretOpaque,
		stringDataKey: map[string]interface{}{ArgoRedisKey: password},
	}}
}

// CreateArgoRedis creates Argo CD's namespace, the Secret with password,
// and the Valkey for the K8s's profile (UseProfile), before Argo CD, which
// waits for the Secret. An existing
// Secret is kept, with its password. valkey-operator must be installed.
func (k *K8s) CreateArgoRedis(password string) error {
	if err := k.CreateNamespace(ARGOCD); err != nil {
		return err
	}
	if err := k.create(secretsGVR, argoRedisSecret(password)); err != nil {
		return err
	}
	vk := ArgoRedisValkey(k.profile)
	k.list[argoRedisList] = []*unstructured.Unstructured{vk}
	k.record(vk)
	return k.createForge("valkeys", vk)
}

// ArgoRedisYAML returns the Valkey CreateArgoRedis created, as YAML for
// the infra repo.
func (k *K8s) ArgoRedisYAML() ([]byte, error) {
	if len(k.list[argoRedisList]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateArgoRedis first")
	}
	y, err := goyaml.Marshal(k.list[argoRedisList][0].Object)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	return append([]byte("---\n"), y...), nil
}

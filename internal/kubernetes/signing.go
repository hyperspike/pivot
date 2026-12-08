package kubernetes

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// argoGPGKeysCM is the ConfigMap Argo CD loads the GnuPG public keys it
// trusts from, each keyed by its key ID.
const argoGPGKeysCM = "argocd-gpg-keys-cm"

var configMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// GPGKey is an OpenPGP public key Argo CD trusts to sign the infra repo.
type GPGKey struct {
	// ID is the primary key's 16 hex digit ID, which argocd-gpg-keys-cm
	// is keyed by.
	ID string
	// SignerIDs are the IDs of the key and its signing subkeys: a
	// signature is made by one of them, and the AppProject's
	// sourceIntegrity policy matches the one that made it.
	SignerIDs []string
	// Public is the ASCII-armored public key.
	Public []byte
}

func gpgKeyData(keys []GPGKey) map[string]interface{} {
	data := map[string]interface{}{}
	for _, key := range keys {
		data[key.ID] = string(key.Public)
	}
	return data
}

// ArgoGPGKeysPatch returns a patch for argocd-gpg-keys-cm that adds keys
// to Argo CD's keyring.
func ArgoGPGKeysPatch(keys []GPGKey) ([]byte, error) {
	return goyaml.Marshal(map[string]interface{}{
		APIVERSION: "v1",
		KIND:       "ConfigMap",
		// No namespace, as for ArgoTLSPatch.
		METADATA: map[string]interface{}{NAME: argoGPGKeysCM},
		DATA:     gpgKeyData(keys),
	})
}

// TrustGPGKeys adds keys to the live argocd-gpg-keys-cm. Argo CD is
// installed by then, and ApplyKustomize doesn't update objects that
// already exist, so a key committed after the install isn't loaded until
// Argo CD syncs argocd/, which it won't do before it trusts the key.
func (k *K8s) TrustGPGKeys(keys []GPGKey) error {
	if k.dryRun {
		k.log.Infow("Dry run: Patching resource", NAMESPACE, ARGOCD, KIND, "ConfigMap", NAME, argoGPGKeysCM)
		return nil
	}
	patch, err := json.Marshal(map[string]interface{}{DATA: gpgKeyData(keys)})
	if err != nil {
		return errors.Wrap(err, "")
	}
	_, err = k.client.Resource(configMapsGVR).Namespace(ARGOCD).Patch(
		k.ctx, argoGPGKeysCM, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
	if err != nil {
		return errors.Wrapf(err, "patching %s/%s", ARGOCD, argoGPGKeysCM)
	}
	return nil
}

// sourceIntegrity is the AppProject policy that has Argo CD sync only
// commits signed by one of keyIDs. It checks only the commit at the target
// revision ("head"), not its ancestors: the commits of a pull request
// aren't signed, only the merge commit the forge makes.
func (k *K8s) sourceIntegrity(keyIDs []string) (map[string]interface{}, error) {
	if len(keyIDs) == 0 {
		return nil, fmt.Errorf("no commit signing keys to trust")
	}
	ids := append([]string(nil), keyIDs...)
	sort.Strings(ids)
	keys := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, id)
	}
	return map[string]interface{}{
		"git": map[string]interface{}{
			"policies": []interface{}{
				map[string]interface{}{
					"repos": []interface{}{map[string]interface{}{"url": k.RepoURL()}},
					"gpg": map[string]interface{}{
						"mode": "head",
						"keys": keys,
					},
				},
			},
		},
	}, nil
}

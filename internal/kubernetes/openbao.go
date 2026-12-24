package kubernetes

import (
	"fmt"
	"strings"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Secrets in OpenBao (#228). With --secrets openbao, the pivot CA is
// OpenBao's PKI engine, whose root key is generated inside OpenBao and
// can't be read out of it, instead of a key cert-manager keeps in a Secret.
// bank-vaults' vault-operator runs OpenBao: it initializes it, keeps the
// unseal keys in a Secret beside it and unseals it whenever it restarts, and
// configures it from the Vault resource's externalConfig, which is committed
// to the infra repo like everything else.
//
// The pivot-ca ClusterIssuer keeps its name but issues through OpenBao,
// signing in with a ServiceAccount token, so everything issued from it
// stays as it is. The pivot-ca Certificate becomes a certificate OpenBao
// issues, so its Secret's ca.crt is OpenBao's root, where pivot, and pivot
// upgrade, have always read the pivot CA from.
//
// OpenBao also holds apps' secrets, which External Secrets Operator syncs
// into Secrets. One OpenBao role lets the eso-reader ServiceAccount of any
// namespace read the secrets under that namespace's name, and only those.
const (
	// SecretsOpenBao is --secrets openbao.
	SecretsOpenBao = "openbao"

	// OpenBaoNamespace holds OpenBao, vault-operator and the unseal keys.
	OpenBaoNamespace = "openbao"
	// openBaoName is the Vault resource's name, and so its StatefulSet's,
	// Service's and ServiceAccount's. The operator names OpenBao's TLS
	// Secret openBaoName-tls, and copies it to the namespaces in
	// caNamespaces.
	openBaoName = "openbao"
	openBaoTLS  = openBaoName + "-tls"
	// OpenBaoAddr is OpenBao's in-cluster address. The operator's
	// certificate is for the Service's name.namespace.
	OpenBaoAddr = "https://" + openBaoName + "." + OpenBaoNamespace + ":8200"

	// OpenBaoImage and bankVaultsImage are what the Vault resource runs:
	// OpenBao itself, and bank-vaults, which unseals and configures it.
	// The operator runs bankVaultsImage by default too; it's set so a new
	// operator doesn't change it unasked.
	OpenBaoImage    = "quay.io/openbao/openbao:2.7.4"
	bankVaultsImage = "ghcr.io/bank-vaults/bank-vaults:v1.33.1"

	// pkiRole is the OpenBao PKI role the pivot-ca issuer signs with, and
	// caIssuerSA the ServiceAccount it signs in to OpenBao as, in
	// cert-manager's namespace.
	pkiRole    = "pivot"
	caIssuerSA = "pivot-ca-issuer"
	// certManagerRole and esoRole are OpenBao's Kubernetes auth roles for
	// cert-manager and External Secrets Operator.
	certManagerRole = "cert-manager"
	esoRole         = "eso"
	// ESOReader is the ServiceAccount a namespace's SecretStore signs in
	// to OpenBao as: it can read secret/<namespace>/*.
	ESOReader = "eso-reader"

	// openBaoList keys the objects of OpenBao in K8s.list.
	openBaoList = "openbao"
	// openBaoUID and openBaoGID are the openbao user and group of
	// OpenBaoImage.
	openBaoUID = 100
	openBaoGID = 1000
	// rootTTL is how long OpenBao's root lasts, as the pivot CA it
	// replaces did: ten years.
	rootTTL = "87600h"
)

// rbacGroup is the API group of Roles and their bindings.
const rbacGroup = "rbac.authorization.k8s.io"

// Keys and values of the objects openbao.go makes.
const (
	dnsNamesKey = "dnsNames"
	// secretKeyKey is a secret reference's key.
	secretKeyKey = "key"
	// kubernetesAuth is OpenBao's Kubernetes auth method: its type, its
	// mount, and its key in cert-manager's and ESO's auth.
	kubernetesAuth = "kubernetes"
	sizeKey        = "size"
	algorithmKey   = "algorithm"
	ecdsa          = "ECDSA"
)

// issuerAudience is the audience of the tokens cert-manager signs in to
// OpenBao with, for the pivot-ca ClusterIssuer: cert-manager's default.
// OpenBao's cert-manager role accepts no other, so a token minted for
// something else can't be replayed to it.
const issuerAudience = "vault://" + CAName

// openBaoObjects are the objects beside vault-operator's chart in the
// openbao directory: OpenBao's ServiceAccount, what it may do, and the
// Vault resource the operator runs it from.
func openBaoObjects() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		serviceAccount(openBaoName, OpenBaoNamespace),
		// bank-vaults keeps the unseal keys and the root token in
		// openbao-unseal-keys, in this namespace.
		role(openBaoName, OpenBaoNamespace, []interface{}{map[string]interface{}{
			"apiGroups": []interface{}{""},
			"resources": []interface{}{secretsKey},
			"verbs":     []interface{}{"get", "list", "create", "update", "patch"},
		}}),
		roleBinding(openBaoName, OpenBaoNamespace, openBaoName, openBaoName, OpenBaoNamespace),
		// OpenBao's Kubernetes auth method checks the tokens it's given
		// with TokenReviews, as OpenBao's ServiceAccount.
		{Object: map[string]interface{}{
			APIVERSION: rbacGroup + "/v1",
			KIND:       "ClusterRoleBinding",
			METADATA:   map[string]interface{}{NAME: "openbao-auth-delegator"},
			"roleRef": map[string]interface{}{
				"apiGroup": rbacGroup, KIND: "ClusterRole", NAME: "system:auth-delegator",
			},
			"subjects": []interface{}{map[string]interface{}{
				KIND: "ServiceAccount", NAME: openBaoName, NAMESPACE: OpenBaoNamespace,
			}},
		}},
		vaultResource(),
	}
}

// vaultResource is the Vault resource vault-operator runs OpenBao from.
func vaultResource() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "vault.banzaicloud.com/v1alpha1",
		KIND:       "Vault",
		METADATA:   map[string]interface{}{NAME: openBaoName, NAMESPACE: OpenBaoNamespace},
		SPEC: map[string]interface{}{
			sizeKey:           int64(1),
			"image":           OpenBaoImage,
			"bankVaultsImage": bankVaultsImage,
			// OpenBao's image reads its configuration from here; the
			// operator's default is Vault's /vault/config.
			"configPath":     "/openbao/config",
			"serviceAccount": openBaoName,
			"serviceType":    "ClusterIP",
			"statsdDisabled": true,
			// OpenBao's image chowns its directories, then drops to the
			// openbao user, which needs capabilities a pod may not have.
			// It starts as openbao instead, and fsGroup gives it its
			// volume.
			"vaultEnvsConfig": []interface{}{map[string]interface{}{NAME: "SKIP_CHOWN", "value": "true"}},
			"vaultContainerSpec": map[string]interface{}{
				NAME: "vault",
				"securityContext": map[string]interface{}{
					"runAsUser":    int64(openBaoUID),
					"runAsGroup":   int64(openBaoGID),
					"runAsNonRoot": true,
				},
			},
			// The operator copies OpenBao's CA here, for the pivot-ca
			// issuer to check OpenBao's certificate with.
			"caNamespaces": []interface{}{CertManagerNamespace},
			"volumeClaimTemplates": []interface{}{map[string]interface{}{
				METADATA: map[string]interface{}{NAME: "openbao-raft"},
				SPEC: map[string]interface{}{
					"accessModes": []interface{}{"ReadWriteOnce"},
					"resources": map[string]interface{}{
						"requests": map[string]interface{}{"storage": "1Gi"},
					},
				},
			}},
			"volumeMounts": []interface{}{map[string]interface{}{
				NAME: "openbao-raft", "mountPath": "/openbao/file",
			}},
			"unsealConfig": map[string]interface{}{
				kubernetesAuth: map[string]interface{}{"secretNamespace": OpenBaoNamespace},
			},
			"config": map[string]interface{}{
				"disable_mlock": true,
				"storage": map[string]interface{}{
					"raft": map[string]interface{}{PATH: "/openbao/file"},
				},
				"listener": map[string]interface{}{
					"tcp": map[string]interface{}{
						"address": "0.0.0.0:8200",
						// The operator mounts its certificate at Vault's
						// path, whatever configPath is.
						"tls_cert_file": "/vault/tls/server.crt",
						"tls_key_file":  "/vault/tls/server.key",
					},
				},
				"api_addr":     OpenBaoAddr,
				"cluster_addr": "https://${.Env.POD_NAME}:8201",
				"ui":           false,
			},
			"externalConfig": openBaoConfig(),
		},
	}}
}

// openBaoConfig is what bank-vaults configures OpenBao with: the PKI engine
// that is the pivot CA, the KV engine apps' secrets go in, and who may use
// them.
func openBaoConfig() map[string]interface{} {
	// bank-vaults replaces the accessor template with the Kubernetes auth
	// mount's accessor, which OpenBao names a token's entity alias by.
	ns := "{{identity.entity.aliases.${ accessor `kubernetes/` }.metadata.service_account_namespace}}"
	return map[string]interface{}{
		"policies": []interface{}{
			map[string]interface{}{NAME: "pivot-ca", "rules": strings.Join([]string{
				`path "pki/sign/` + pkiRole + `" { capabilities = ["create", "update"] }`,
				"",
			}, "\n")},
			// A namespace's eso-reader reads its own namespace's
			// secrets, and nothing else.
			map[string]interface{}{NAME: "eso-namespace", "rules": strings.Join([]string{
				`path "secret/data/` + ns + `/*" { capabilities = ["read"] }`,
				`path "secret/metadata/` + ns + `/*" { capabilities = ["read", "list"] }`,
				"",
			}, "\n")},
		},
		"auth": []interface{}{map[string]interface{}{
			TYPE: kubernetesAuth,
			"roles": []interface{}{
				map[string]interface{}{
					NAME:                               certManagerRole,
					"bound_service_account_names":      []interface{}{caIssuerSA},
					"bound_service_account_namespaces": []interface{}{CertManagerNamespace},
					"audience":                         issuerAudience,
					"policies":                         []interface{}{"pivot-ca"},
					"ttl":                              "20m",
				},
				// Any namespace's eso-reader: the policy keeps each to
				// its own secrets.
				map[string]interface{}{
					NAME:                               esoRole,
					"bound_service_account_names":      []interface{}{ESOReader},
					"bound_service_account_namespaces": []interface{}{"*"},
					"policies":                         []interface{}{"eso-namespace"},
					"ttl":                              "20m",
				},
			},
		}},
		secretsKey: []interface{}{
			map[string]interface{}{
				PATH: "secret", TYPE: "kv", descriptionKey: "Apps' secrets, under their namespace's name.",
				"options": map[string]interface{}{"version": int64(2)},
			},
			map[string]interface{}{
				PATH: "pki", TYPE: "pki", descriptionKey: "The pivot CA.",
				"config": map[string]interface{}{"max_lease_ttl": rootTTL},
				"configuration": map[string]interface{}{
					"config": []interface{}{map[string]interface{}{
						NAME:                      "urls",
						"issuing_certificates":    OpenBaoAddr + "/v1/pki/ca",
						"crl_distribution_points": OpenBaoAddr + "/v1/pki/crl",
					}},
					// internal: OpenBao keeps the root's key, and never
					// returns it.
					"root/generate": []interface{}{map[string]interface{}{
						NAME:          "internal",
						"common_name": CAName,
						"key_type":    "ec",
						"key_bits":    int64(256),
						"ttl":         rootTTL,
					}},
					// What pivot-ca issues: any host name, as the pivot
					// CA did, since --remote and --argocd-host are the
					// user's, for the keys cert-manager generates.
					"roles": []interface{}{map[string]interface{}{
						NAME:                pkiRole,
						"allow_any_name":    true,
						"enforce_hostnames": true,
						// cert-manager's Certificates often name only
						// DNS names, as the pivot-ca one does.
						"require_cn":    false,
						"allow_ip_sans": true,
						"key_type":      "any",
						"max_ttl":       "8760h",
					}},
				},
			},
		},
	}
}

// openBaoCAObjects are the pivot CA's objects with OpenBao, in
// cert-manager's namespace: the pivot-ca ClusterIssuer, which signs with
// OpenBao's PKI role, the ServiceAccount it signs in to OpenBao as, and
// the pivot-ca Certificate, whose Secret's ca.crt is OpenBao's root.
func openBaoCAObjects() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		serviceAccount(caIssuerSA, CertManagerNamespace),
		// cert-manager mints the issuer's tokens itself, for this
		// ServiceAccount only.
		role(caIssuerSA, CertManagerNamespace, []interface{}{map[string]interface{}{
			"apiGroups":     []interface{}{""},
			"resources":     []interface{}{"serviceaccounts/token"},
			"resourceNames": []interface{}{caIssuerSA},
			"verbs":         []interface{}{"create"},
		}}),
		roleBinding(caIssuerSA, CertManagerNamespace, caIssuerSA, "cert-manager", CertManagerNamespace),
		{Object: map[string]interface{}{
			APIVERSION: certManagerGroup + "/v1",
			KIND:       kindClusterIssuer,
			METADATA:   map[string]interface{}{NAME: CAName},
			SPEC: map[string]interface{}{"vault": map[string]interface{}{
				SERVER: OpenBaoAddr,
				PATH:   "pki/sign/" + pkiRole,
				"caBundleSecretRef": map[string]interface{}{
					NAME: openBaoTLS, secretKeyKey: "ca.crt",
				},
				"auth": map[string]interface{}{kubernetesAuth: map[string]interface{}{
					"role":      certManagerRole,
					"mountPath": "/v1/auth/kubernetes",
					"serviceAccountRef": map[string]interface{}{
						NAME: caIssuerSA, "audiences": []interface{}{issuerAudience},
					},
				}},
			}},
		}},
		// Not a CA: OpenBao signs it like any other, and cert-manager
		// puts the root in its Secret's ca.crt, which is what's read.
		// Issuing it also proves the issuer works before anything else
		// depends on it.
		{Object: map[string]interface{}{
			APIVERSION: certManagerGroup + "/v1",
			KIND:       kindCertificate,
			METADATA:   map[string]interface{}{NAME: CAName, NAMESPACE: CertManagerNamespace},
			SPEC: map[string]interface{}{
				dnsNamesKey:   []interface{}{CAName + "." + CertManagerNamespace + ".svc"},
				secretNameKey: CAName,
				"privateKey":  map[string]interface{}{algorithmKey: ecdsa, sizeKey: int64(256)},
				usagesKey:     []interface{}{usageSign},
				issuerRefKey:  clusterIssuerRef(CAName),
			},
		}},
	}
}

func serviceAccount(name, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       "ServiceAccount",
		METADATA:   map[string]interface{}{NAME: name, NAMESPACE: namespace},
	}}
}

func role(name, namespace string, rules []interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: rbacGroup + "/v1",
		KIND:       "Role",
		METADATA:   map[string]interface{}{NAME: name, NAMESPACE: namespace},
		"rules":    rules,
	}}
}

// roleBinding binds the Role name to the ServiceAccount sa in saNamespace.
func roleBinding(name, namespace, roleName, sa, saNamespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: rbacGroup + "/v1",
		KIND:       "RoleBinding",
		METADATA:   map[string]interface{}{NAME: name, NAMESPACE: namespace},
		"roleRef":  map[string]interface{}{"apiGroup": rbacGroup, KIND: "Role", NAME: roleName},
		"subjects": []interface{}{map[string]interface{}{
			KIND: "ServiceAccount", NAME: sa, NAMESPACE: saNamespace,
		}},
	}}
}

// CreateOpenBao applies the objects OpenBao runs from. vault-operator's
// chart must be installed: its CRD has to be there. It doesn't wait for
// OpenBao to start; CreateOpenBaoCA does.
func (k *K8s) CreateOpenBao() error {
	objs := openBaoObjects()
	k.list[openBaoList] = objs
	return k.applyEach(OpenBaoNamespace, objs)
}

// OpenBaoYAML returns the objects CreateOpenBao applied, for the infra
// repo.
func (k *K8s) OpenBaoYAML() ([]byte, error) {
	if len(k.list[openBaoList]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateOpenBao first")
	}
	return marshalAll(k.list[openBaoList])
}

// CreateOpenBaoCA makes OpenBao the pivot CA, in CreateCA's place: it
// applies the pivot-ca issuer and Certificate, waits for the Certificate,
// which needs OpenBao up, unsealed and configured, and returns OpenBao's
// root, in PEM. WriteCAToFile writes the objects. In a dry run it returns
// no certificate.
func (k *K8s) CreateOpenBaoCA() ([]byte, error) {
	objs := openBaoCAObjects()
	k.list["ca"] = objs
	if err := k.applyEach(CertManagerNamespace, objs); err != nil {
		return nil, err
	}
	if k.dryRun {
		return nil, nil
	}
	return k.readCA()
}

// applyEach applies objs in order, in namespace if they have none, and
// waits for each to be ready. Each is retried while what serves it starts:
// a CRD that was just installed, or cert-manager's webhook.
func (k *K8s) applyEach(namespace string, objs []*unstructured.Unstructured) error {
	for _, obj := range objs {
		what := fmt.Sprintf("%s %s to be applied", obj.GetKind(), obj.GetName())
		var a *applied
		if err := k.retry(what, func() error {
			var err error
			a, err = k.apply(namespace, obj)
			return err
		}); err != nil {
			return err
		}
		if a == nil {
			continue
		}
		if err := k.waitReady(*a); err != nil {
			return err
		}
	}
	return nil
}

// SecretStoreName is the SecretStore pivot app add gives an app's
// namespace, for its ExternalSecrets to read OpenBao through.
const SecretStoreName = "openbao"

// AppSecretsYAML is what pivot app add commits for an app's secrets, in
// namespace: its eso-reader ServiceAccount, which the eso role accepts and
// whose policy lets it read secret/<namespace>/*, and a SecretStore that
// signs in to OpenBao as it. The store checks OpenBao's certificate with
// the ca.crt of OpenBao's TLS Secret, which vault-operator copies to each
// of the Vault resource's caNamespaces: the namespace must be one.
func AppSecretsYAML(namespace string) ([]byte, error) {
	return marshalAll([]*unstructured.Unstructured{
		serviceAccount(ESOReader, namespace),
		{Object: map[string]interface{}{
			APIVERSION: "external-secrets.io/v1",
			KIND:       "SecretStore",
			METADATA:   map[string]interface{}{NAME: SecretStoreName, NAMESPACE: namespace},
			SPEC: map[string]interface{}{"provider": map[string]interface{}{"vault": map[string]interface{}{
				SERVER:    OpenBaoAddr,
				PATH:      "secret",
				"version": "v2",
				"caProvider": map[string]interface{}{
					TYPE: kindSecret, NAME: openBaoTLS, secretKeyKey: "ca.crt",
				},
				"auth": map[string]interface{}{kubernetesAuth: map[string]interface{}{
					"mountPath":         kubernetesAuth,
					"role":              esoRole,
					"serviceAccountRef": map[string]interface{}{NAME: ESOReader},
				}},
			}}},
		}},
	})
}

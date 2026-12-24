package kubernetes

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/chart"
)

// With pivot run --image-updater, Argo CD Image Updater commits new image
// tags to the infra repo's main branch as a bot of its own: a second
// identity that writes to infra (#241). The bot may read the infra org's
// registry and write the infra repo, and the branch protection lets it
// push to main only commits that change nothing but Image Updater's
// write-back files. Argo CD syncs main only at a signed commit, so the
// bot signs with a key of its own, which Argo CD trusts.
const (
	// ImageUpdaterBot is the bot Image Updater pulls and commits as.
	ImageUpdaterBot = "image-updater"
	// ImageUpdaterTeam is the infra org's team that may read the org's
	// registry and do nothing else, which ImageUpdaterBot is in.
	ImageUpdaterTeam = "image-updater"
	// ImageUpdaterEmail is ImageUpdaterBot's address, and its commits'.
	// Nobody gets mail at it, so it can't be used to reset the bot's
	// password.
	ImageUpdaterEmail = ImageUpdaterBot + "@noreply.invalid"

	// ImageUpdaterSigningSecret is the Secret, in Argo CD's namespace,
	// with the bot's private signing key, under ImageUpdaterSigningKey.
	// pivot run creates it and doesn't commit it.
	ImageUpdaterSigningSecret = "argocd-image-updater-signing-key" // #nosec G101 -- a Secret's name
	// ImageUpdaterSigningKey is the key of the armored private key in
	// ImageUpdaterSigningSecret, which the chart's values mount.
	ImageUpdaterSigningKey = "private.asc"
	// ImageUpdaterGitSecret is the Secret, in Argo CD's namespace, Image
	// Updater pushes with: the bot's write:repository token, in the
	// username and password keys git write-back reads.
	ImageUpdaterGitSecret = "argocd-image-updater-git" // #nosec G101 -- a Secret's name
	// ImageUpdaterRegistrySecret is the Secret, in Argo CD's namespace,
	// Image Updater reads the registry with: the bot's read:package token,
	// as username:token under ImageUpdaterRegistryKey.
	ImageUpdaterRegistrySecret = "argocd-image-updater-registry" // #nosec G101 -- a Secret's name
	// ImageUpdaterRegistryKey is ImageUpdaterRegistrySecret's key.
	ImageUpdaterRegistryKey = "creds"

	// imageUpdaterGitToken and imageUpdaterRegistryToken are the bot's
	// tokens, which forge-operator writes to Secrets in the forge's
	// namespace.
	imageUpdaterGitToken      = "git"
	imageUpdaterRegistryToken = "registry"

	// ImageUpdaterWriteBack are the files the bot may push to main:
	// Image Updater's write-back files, .argocd-source-<app>.yaml, in an
	// app's directory. Forgejo and Gitea match them lower-cased, and their
	// * matches neither / nor ., so an app's name can't hide another path.
	ImageUpdaterWriteBack = "**/.argocd-source-*.yaml"

	// Keys of forge-operator's and the chart's specs.
	scopesKey       = "scopes"
	includeAllRepos = "includeAllRepos"
	membersKey      = "members"
	configKey       = "config"

	// imageUpdaterGroup is the API group of the ImageUpdater kind.
	imageUpdaterGroup = "argocd-image-updater.argoproj.io"
)

// imageUpdaterTokenSecret is the Secret forge-operator writes the bot's
// token named token to.
func imageUpdaterTokenSecret(token string) string {
	return ImageUpdaterBot + "-" + token + "-token"
}

// UseImageUpdater has CreateGitea create ImageUpdaterBot, with access to
// the infra org's registry and the infra repo, for pivot run
// --image-updater.
func (k *K8s) UseImageUpdater() {
	k.imageUpdater = true
}

// imageUpdaterUser is ImageUpdaterBot's User: a bot, with a read:package
// token for the registry and a write:repository one for the infra repo.
// On Forgejo the second is limited to the infra repo too; Gitea can't
// limit a token to repositories, but the bot can write no other repo.
func (k *K8s) imageUpdaterUser(forge Forge) *unstructured.Unstructured {
	git := map[string]interface{}{
		NAME:          imageUpdaterGitToken,
		scopesKey:     []interface{}{"write:repository"},
		secretNameKey: imageUpdaterTokenSecret(imageUpdaterGitToken),
	}
	if forge == Forgejo {
		git["repositories"] = []interface{}{infraOrg + "/infra"}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       kindUser,
		METADATA:   map[string]interface{}{NAME: ImageUpdaterBot, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			"bot":      true,
			emailKey:   ImageUpdaterEmail,
			"fullName": "Argo CD Image Updater",
			"tokens": []interface{}{
				map[string]interface{}{
					NAME:          imageUpdaterRegistryToken,
					scopesKey:     []interface{}{"read:package"},
					secretNameKey: imageUpdaterTokenSecret(imageUpdaterRegistryToken),
				},
				git,
			},
			instanceKey: map[string]interface{}{NAME: k.forge},
		},
	}}
}

// imageUpdaterTeam is ImageUpdaterTeam: read access to the infra org's
// packages, and none to its repos.
func imageUpdaterTeam() map[string]interface{} {
	return map[string]interface{}{
		NAME:            ImageUpdaterTeam,
		descriptionKey:  "Read the org's registry, for Argo CD Image Updater",
		permissionKey:   readOnly,
		includeAllRepos: false,
		"unitsMap":      map[string]interface{}{"repo.packages": readOnly},
		membersKey:      []string{ImageUpdaterBot},
	}
}

// allowImageUpdater gives ImageUpdaterBot write access to repo, the infra
// Repo's spec, and lets it push ImageUpdaterWriteBack files to main
// whatever the rule's push allowlist says, except in the directories of the
// pivot AppProject's Applications (imageUpdaterProtected). Anyone else with
// write access can push them too: the admin team, who can push anything
// through a pull request anyway.
func allowImageUpdater(spec map[string]interface{}) {
	collaborators, _ := spec["collaborators"].([]interface{})
	spec["collaborators"] = append(collaborators,
		map[string]interface{}{"user": ImageUpdaterBot, permissionKey: "write"})
	for _, p := range spec["branchProtections"].([]interface{}) {
		p := p.(map[string]interface{})
		p["unprotectedFilePatterns"] = ImageUpdaterWriteBack
		p["protectedFilePatterns"] = imageUpdaterProtected()
	}
}

// imageUpdaterProtected are the files no push to main may change, which
// would otherwise match ImageUpdaterWriteBack: Argo CD's overrides
// (.argocd-source.yaml and .argocd-source-<app>.yaml) in the directories of
// the pivot AppProject's Applications, every component's whether pivot run
// installed it or not. Overrides there could patch the AppProject, Argo CD
// or the forge, so the bot is held to the apps AppProject's Applications,
// which can't reach beyond their namespaces. The forge checks these before
// it lets a push change only unprotected files, and a pull request that
// changes them can't be merged either.
func imageUpdaterProtected() string {
	dirs := PivotDirs()
	patterns := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		patterns = append(patterns, dir+"/.argocd-source*.yaml")
	}
	return strings.Join(patterns, ";")
}

// PivotDirs are the infra repo's directories of the pivot AppProject's
// Applications, sorted: init/, the forge's, workloads/,
// gatekeeper-policies/ and every component's, whether pivot run installed
// it or not. Apps pivot app add adds are in directories of their own.
func PivotDirs() []string {
	dirs := map[string]bool{INIT: true, Forgejo.Name(): true, Gitea.Name(): true, Workloads: true,
		GatekeeperPolicies: true}
	for _, r := range chart.Releases {
		dirs[r.Name] = true
	}
	out := make([]string, 0, len(dirs))
	for dir := range dirs {
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

// ImageUpdaterSettings are the values pivot generates for Image Updater:
// its config, with the forge's registry at remote, which it reads as
// ImageUpdaterBot and whose certificate chains to ca (nil if it's publicly
// trusted), and the bot's name, address and signing key, keyID, for its
// commits.
func ImageUpdaterSettings(remote string, ca []byte, keyID string) map[string]interface{} {
	registry := map[string]interface{}{
		NAME:          "forge",
		"prefix":      remote,
		"api_url":     "https://" + remote,
		"credentials": "secret:" + ARGOCD + "/" + ImageUpdaterRegistrySecret + "#" + ImageUpdaterRegistryKey,
		// Read again this often, so a token pivot replaces is picked up.
		"credsexpire": "1h",
		"default":     true,
	}
	if len(ca) > 0 {
		registry["ca_data"] = string(ca)
	}
	return map[string]interface{}{
		configKey: map[string]interface{}{
			"git.user":                  ImageUpdaterBot,
			"git.email":                 ImageUpdaterEmail,
			"git.commit-signing-method": "openpgp",
			"git.commit-signing-key":    keyID,
			"registries":                []interface{}{registry},
		},
	}
}

// CreateImageUpdaterSigningKey creates ImageUpdaterSigningSecret, with
// private, the bot's armored private key. It isn't committed. One that's
// there already is left alone.
func (k *K8s) CreateImageUpdaterSigningKey(private []byte) error {
	return k.create(secretsGVR, &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       kindSecret,
		METADATA:   map[string]interface{}{NAME: ImageUpdaterSigningSecret, NAMESPACE: ARGOCD},
		TYPE:       secretOpaque,
		stringDataKey: map[string]interface{}{
			ImageUpdaterSigningKey: string(private),
		},
	}})
}

// imageUpdaterTokenWait bounds how long CreateImageUpdaterCredentials waits
// for forge-operator to mint the bot's tokens.
var imageUpdaterTokenWait = 5 * time.Minute

// CreateImageUpdaterCredentials copies the bot's tokens, once
// forge-operator has written them, into the Secrets Image Updater reads in
// Argo CD's namespace, in the shape it reads them: ImageUpdaterGitSecret
// and ImageUpdaterRegistrySecret. Neither is committed. Call it after the
// infra repo is pushed, which has forge-operator create the bot.
func (k *K8s) CreateImageUpdaterCredentials() error {
	if k.dryRun {
		return nil
	}
	tokens := map[string][2]string{}
	for _, token := range []string{imageUpdaterGitToken, imageUpdaterRegistryToken} {
		user, secret, err := k.waitToken(imageUpdaterTokenSecret(token))
		if err != nil {
			return err
		}
		tokens[token] = [2]string{user, secret}
	}
	git, registry := tokens[imageUpdaterGitToken], tokens[imageUpdaterRegistryToken]
	for _, s := range []*unstructured.Unstructured{
		{Object: map[string]interface{}{
			APIVERSION: "v1",
			KIND:       kindSecret,
			METADATA:   map[string]interface{}{NAME: ImageUpdaterGitSecret, NAMESPACE: ARGOCD},
			TYPE:       secretOpaque,
			stringDataKey: map[string]interface{}{
				"username": git[0],
				// #nosec G101 -- the key git write-back reads the token from
				passwordKey: git[1],
				// Verify the forge's certificate, which
				// Image Updater doesn't for a password.
				"insecure": "false",
			},
		}},
		{Object: map[string]interface{}{
			APIVERSION: "v1",
			KIND:       kindSecret,
			METADATA:   map[string]interface{}{NAME: ImageUpdaterRegistrySecret, NAMESPACE: ARGOCD},
			TYPE:       secretOpaque,
			stringDataKey: map[string]interface{}{
				ImageUpdaterRegistryKey: registry[0] + ":" + registry[1],
			},
		}},
	} {
		if err := k.create(secretsGVR, s); err != nil {
			return err
		}
	}
	return nil
}

// waitToken waits for name, a token Secret forge-operator writes in the
// forge's namespace, and returns its username and token.
func (k *K8s) waitToken(name string) (user, token string, err error) {
	deadline := time.Now().Add(imageUpdaterTokenWait)
	for {
		secret, gerr := k.client.Resource(secretsGVR).Namespace(k.namespace).Get(k.ctx, name, metav1.GetOptions{})
		if gerr == nil {
			u, uerr := secretValue(secret, "username")
			t, terr := secretValue(secret, SampleTokenKey)
			if uerr == nil && terr == nil && len(u) > 0 && len(t) > 0 {
				return string(u), string(t), nil
			}
			gerr = fmt.Errorf("secret %s/%s has no username or token yet", k.namespace, name)
		} else if !apierrors.IsNotFound(gerr) {
			return "", "", errors.Wrapf(gerr, "reading %s/%s", k.namespace, name)
		}
		if time.Now().After(deadline) {
			return "", "", fmt.Errorf("forge-operator didn't mint %s's token in %s; check the User %s/%s: %w",
				ImageUpdaterBot, imageUpdaterTokenWait, k.namespace, ImageUpdaterBot, gerr)
		}
		k.log.Infow("waiting", "for", name, "error", gerr)
		select {
		case <-k.ctx.Done():
			return "", "", k.ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

// ImageUpdatersFile is the file, in Image Updater's directory, of the
// ImageUpdaters, which say which Applications' images to update and how.
// pivot run commits it with an example only, commented out.
const ImageUpdatersFile = "imageupdaters.yaml"

// ImageUpdatersYAML is ImageUpdatersFile as pivot run commits it: an
// example ImageUpdater, commented out, for an app named shop whose image
// is in the infra org's registry at remote.
func ImageUpdatersYAML(remote string) []byte {
	return []byte(`# ImageUpdaters: which Applications' images Argo CD Image Updater updates,
# and how. See docs/image-updater.md. Each must be in the argocd namespace,
# as its Applications are; this directory's kustomization puts it there.
#
# This one would update the shop app's image to the newest semver tag in the
# infra org's registry, and commit it to shop/.argocd-source-shop.yaml on main:
#
# apiVersion: argocd-image-updater.argoproj.io/v1alpha1
# kind: ImageUpdater
# metadata:
#   name: shop
# spec:
#   writeBackConfig:
#     method: git:secret:argocd/` + ImageUpdaterGitSecret + `
#     gitConfig:
#       branch: main
#   applicationRefs:
#     - namePattern: shop
#       images:
#         - alias: shop
#           imageName: ` + remote + `/` + infraOrg + `/shop
#           commonUpdateSettings:
#             updateStrategy: semver
`)
}

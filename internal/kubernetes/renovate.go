package kubernetes

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// With pivot run --renovate, Renovate opens pull requests against the
// infra repo for the apps' dependencies, from a scheduled workflow on the
// forge's Actions runners (#229). It runs as a bot of its own, which may
// push branches to infra and open pull requests and issues there, but not
// push to main: its updates are merged like anyone's, by a merge commit
// the forge signs. It leaves pivot's own directories alone, which pivot
// upgrade moves, and the forge registry's images, which Image Updater
// follows; for pivot itself it only lists a newer release in its
// Dependency Dashboard issue, as a reminder to run pivot upgrade.
// It needs no GitHub token: pivot's releases are read as git tags.
const (
	// RenovateBot is the bot Renovate runs as.
	RenovateBot = "renovate"
	// RenovateEmail is RenovateBot's address, and its commits'. Nobody
	// gets mail at it, so it can't be used to reset the bot's password.
	RenovateEmail = RenovateBot + "@noreply.invalid"
	// RenovateRepo is the infra org's repo whose workflow runs Renovate.
	// It's apart from infra, since the bots that may push branches to
	// infra could otherwise add a workflow that reads RenovateBot's token.
	RenovateRepo = "renovate"
	// RenovateConfigFile is Renovate's config, at the infra repo's root.
	RenovateConfigFile = "renovate.json"
	// RenovateImage is the Renovate release the workflow runs, by digest.
	RenovateImage = "ghcr.io/renovatebot/renovate:45.49.2@sha256:36209f003fb949f83095fa8b8d93c4fd5c9a7107b8a018ba95c0651161dc1652"

	// renovateTokenSecret is the Secret forge-operator writes RenovateBot's
	// token to, in the forge's namespace, and renovateTokenName the token.
	renovateTokenSecret = RenovateBot + "-token" // #nosec G101 -- a Secret's name
	renovateTokenName   = "renovate"
	// RenovateTokenVar is the Actions secret, and RenovateEndpointVar the
	// variable, the workflow reads.
	RenovateTokenVar    = "RENOVATE_TOKEN"
	RenovateEndpointVar = "RENOVATE_ENDPOINT"
	// renovateRotateHours is how often forge-operator replaces the bot's
	// token: 30 days. The old one stays valid for an hour, forge-operator's
	// default, which outlasts a Renovate run.
	renovateRotateHours int64 = 720

	kindUser   = "User"
	privateKey = "private"
	secretsKey = "secrets"
)

// renovateScopes are the token scopes Renovate needs on Forgejo and Gitea
// 1.20 and later: https://docs.renovatebot.com/modules/platform/forgejo/.
// It needs no read:package: the forge registry's images are Image
// Updater's.
var renovateScopes = []interface{}{"write:repository", "write:issue", "read:user", "read:organization"}

// UseRenovate has CreateGitea create RenovateBot, with write access to the
// infra repo, and RenovateRepo, for pivot run --renovate.
func (k *K8s) UseRenovate() {
	k.renovate = true
}

// renovateUser is RenovateBot's User: a bot with one token, which
// forge-operator replaces every renovateRotateHours, and which the Repo's
// Actions secret follows. It isn't limited to the infra repo, as the image
// updater's is on Forgejo: forge-operator limits only a token with nothing
// but issue and repository scopes, and Renovate needs read:user and
// read:organization too. The bot can write no repo but infra anyway.
func (k *K8s) renovateUser() *unstructured.Unstructured {
	token := map[string]interface{}{
		NAME:               renovateTokenName,
		scopesKey:          renovateScopes,
		secretNameKey:      renovateTokenSecret,
		"rotateAfterHours": renovateRotateHours,
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       kindUser,
		METADATA:   map[string]interface{}{NAME: RenovateBot, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			"bot": true,
			// Renovate's docs ask for a full name and an address.
			emailKey:    RenovateEmail,
			"fullName":  "Renovate",
			"tokens":    []interface{}{token},
			instanceKey: map[string]interface{}{NAME: k.forge},
		},
	}}
}

// renovateRepo is RenovateRepo: private to the infra org's owners, with
// Actions, RenovateBot's token as the Actions secret RenovateTokenVar, and
// the forge's API, at remote, as the variable RenovateEndpointVar. pivot
// run pushes its workflow (RenovateSource); forge-operator makes it empty.
func (k *K8s) renovateRepo(remote string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       "Repo",
		METADATA:   map[string]interface{}{NAME: RenovateRepo, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			descriptionKey: "Runs Renovate on a schedule against infra/infra",
			privateKey:     true,
			"org":          map[string]interface{}{NAME: infraOrg},
			"settings": map[string]interface{}{
				"hasActions":      true,
				"hasPullRequests": false,
				"hasIssues":       false,
				"hasWiki":         false,
				"hasPackages":     false,
			},
			"actions": map[string]interface{}{
				secretsKey: []interface{}{map[string]interface{}{
					NAME: RenovateTokenVar,
					"secretKeyRef": map[string]interface{}{
						NAME:         renovateTokenSecret,
						secretKeyKey: SampleTokenKey,
					},
				}},
				"variables": []interface{}{
					map[string]interface{}{NAME: RenovateEndpointVar, valueKey: "https://" + remote + "/api/v1/"},
				},
			},
		},
	}}
}

// allowRenovate gives RenovateBot write access to repo, the infra Repo's
// spec, so it may push its branches and open pull requests. main's push
// allowlist doesn't name it, so it can't push there. It turns Actions off
// for infra too, which runs no workflows: a bot's branch can't run one.
func allowRenovate(spec map[string]interface{}) {
	collaborators, _ := spec["collaborators"].([]interface{})
	spec["collaborators"] = append(collaborators,
		map[string]interface{}{"user": RenovateBot, permissionKey: "write"})
	spec["settings"].(map[string]interface{})["hasActions"] = false
}

// renovatePlatform is Renovate's platform for forge.
func renovatePlatform(forge Forge) string {
	if forge == Gitea {
		return "gitea"
	}
	return "forgejo"
}

// renovateSchedule is when the workflow runs Renovate: every six hours, at
// a minute off the hour, when schedules bunch.
const renovateSchedule = "23 */6 * * *"

// RenovateSource returns the files of RenovateRepo, by path: a workflow that
// runs Renovate against infra/infra on renovateSchedule, and when started
// by hand, and a README.
func RenovateSource(forge Forge) map[string][]byte {
	workflow := `# Runs Renovate against infra/infra as the ` + RenovateBot + ` bot, which may push
# branches there and open pull requests, but not push to main. Renovate's
# config is infra/infra's ` + RenovateConfigFile + `. The Repo in infra's ` + forge.Name() + `/
# directory sets ` + RenovateTokenVar + ` and ` + RenovateEndpointVar + `; the runners give the job the
# forge's CA, if it has a private one, in NODE_EXTRA_CA_CERTS and GIT_SSL_CAINFO.
name: renovate
on:
  schedule:
    - cron: "` + renovateSchedule + `"
  workflow_dispatch:
jobs:
  renovate:
    runs-on: ubuntu-latest
    container:
      image: ` + RenovateImage + `
    steps:
      - name: Renovate
        run: renovate
        env:
          RENOVATE_PLATFORM: ` + renovatePlatform(forge) + `
          RENOVATE_ENDPOINT: ${{ vars.` + RenovateEndpointVar + ` }}
          RENOVATE_TOKEN: ${{ secrets.` + RenovateTokenVar + ` }}
          RENOVATE_REPOSITORIES: ` + infraOrg + `/infra
          RENOVATE_GIT_AUTHOR: Renovate <` + RenovateEmail + `>
          # infra/infra has its config already, so no onboarding pull request.
          RENOVATE_ONBOARDING: "false"
          RENOVATE_REQUIRE_CONFIG: required
          LOG_LEVEL: info
`
	return map[string][]byte{
		forge.WorkflowsDir() + "/renovate.yaml": []byte(workflow),
		"README.md": []byte("# renovate\n\nRuns Renovate against `infra/infra`, from `pivot run --renovate`. `" +
			forge.WorkflowsDir() + "/renovate.yaml`\nruns every six hours; start it by hand from the Actions tab. " +
			"Renovate's config\nis `" + RenovateConfigFile + "` in `infra/infra`. See pivot's docs/renovate.md.\n"),
	}
}

// pivotRowPattern matches the pivot release in the infra repo's README, in
// the row git.PivotRow writes, for Renovate's regex manager.
const pivotRowPattern = `\| \[pivot\]\(https://github\.com/hyperspike/pivot\) \| \[(?<currentValue>v[^\]]+)\]`

// RenovateConfig returns RenovateConfigFile for the infra repo, whose forge
// registry is at remote: Renovate's recommended config, but not in
// PivotDirs, nor for the forge registry's images, with the pivot release
// in the README held for approval in the Dependency Dashboard.
func RenovateConfig(remote string) ([]byte, error) {
	dirs := PivotDirs()
	ignore := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		// A glob, not a bare dir/: Renovate also ignores a path that
		// contains an ignorePaths entry, so argocd/ would ignore
		// shop-argocd/ too.
		ignore = append(ignore, dir+"/**")
	}
	config := map[string]interface{}{
		"$schema": "https://docs.renovatebot.com/renovate-schema.json",
		"extends": []string{"config:recommended"},
		descriptionKey: []string{
			"From pivot run --renovate; see pivot's docs/renovate.md.",
			"pivot's directories are pivot upgrade's to move, and the forge registry's images Image Updater's.",
		},
		"ignorePaths": ignore,
		// Plain manifests, which the kubernetes manager matches only
		// when asked to.
		"kubernetes": map[string]interface{}{"managerFilePatterns": []string{`/\.ya?ml$/`}},
		// The object form: Renovate 44.232 and later migrate the old
		// dependencyDashboardHeader to it.
		"dependencyDashboard": map[string]interface{}{"header": "Renovate's updates for the apps in this repo. A new pivot release under " +
			"Pending Approval is a reminder to install it and run `pivot upgrade`, which moves pivot's components " +
			"and this README's pivot row; approving it here would only edit the row."},
		"customManagers": []interface{}{map[string]interface{}{
			"customType":          "regex",
			descriptionKey:        "The pivot release the README says the repo was bootstrapped or upgraded with",
			"managerFilePatterns": []string{`/^README\.md$/`},
			"matchStrings":        []string{pivotRowPattern},
			// Its tags, from git: Renovate's GitHub datasources skip
			// every lookup without a GitHub token, which pivot has
			// none to give it. pivot is tagged only for its releases.
			"datasourceTemplate":  "git-tags",
			"depNameTemplate":     "hyperspike/pivot",
			"packageNameTemplate": "https://github.com/hyperspike/pivot",
		}},
		"packageRules": []interface{}{
			map[string]interface{}{
				descriptionKey:      "The forge registry's images are Image Updater's",
				"matchPackageNames": []string{"/^" + regexp.QuoteMeta(strings.ToLower(remote)) + "\\//"},
				"enabled":           false,
			},
			map[string]interface{}{
				descriptionKey:                "pivot moves with pivot upgrade, not a pull request",
				"matchManagers":               []string{"custom.regex"},
				"matchDepNames":               []string{"hyperspike/pivot"},
				"dependencyDashboardApproval": true,
			},
		},
	}
	// Not HTML-escaped, so the named group reads (?<currentValue>…).
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(config); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

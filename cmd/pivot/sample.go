package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// sample is what pivot app add --sample adds besides the app's directory,
// worked out from the infra repo's Forge.
type sample struct {
	// forge is the forge the repo's Forge runs, remote its public host.
	forge  kubernetes.Forge
	remote string
	// files are the files it changes or adds in the infra repo, by path:
	// the bot and the source Repo in the forge's directory, the forge's
	// kustomization, and its file, whose Org gets the bot as a packager.
	files map[string][]byte
	// objects are the app's manifests, for its directory.
	objects map[string][]byte
}

// sampleScaffold works out a sample app for o.app from repo. The repo must
// have Actions runners, from pivot run --actions, to build it.
func sampleScaffold(repo *git.Spool, o appOptions) (*sample, error) {
	if o.app.Name == "infra" {
		return nil, fmt.Errorf("%w: the infra org already has a repo named infra", git.ErrNotApp)
	}
	rf, err := findRepoForge(repo)
	if err != nil {
		return nil, err
	}
	objs, err := manifestObjects(rf.data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rf.file, err)
	}
	runner := false
	for i := range objs {
		switch {
		case objs[i].GetKind() == "Runner":
			runner = true
		case objs[i].GetKind() == "Repo" && objs[i].GetName() == o.app.Name,
			objs[i].GetKind() == "User" && objs[i].GetName() == kubernetes.SampleBot(o.app.Name):
			return nil, fmt.Errorf("%w: %s already has a %s named %s", git.ErrNotApp,
				rf.file, objs[i].GetKind(), objs[i].GetName())
		}
	}
	if !runner {
		return nil, fmt.Errorf("--sample needs Actions runners to build the app, and %s has no Runner: "+
			"bootstrap with pivot run --actions, or add one (see docs/actions.md)", rf.file)
	}
	remote, _, _ := unstructured.NestedString(rf.forge.Object, "spec", "ingress", "host")
	if remote == "" {
		return nil, fmt.Errorf("%s: the Forge has no spec.ingress.host, the public host the nodes pull "+
			"images from", rf.file)
	}
	forge := kubernetes.Gitea
	if img, _, _ := unstructured.NestedString(rf.forge.Object, "spec", "image"); strings.Contains(img, "forgejo") {
		forge = kubernetes.Forgejo
	}

	dir := filepath.Dir(rf.file)
	repoFile := filepath.Join(dir, sampleRepoFile(o.app.Name))
	if _, err := repo.ReadFile(repoFile); err == nil {
		return nil, fmt.Errorf("%w: %s already exists", git.ErrNotApp, repoFile)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	forgeObjects, err := kubernetes.SampleForgeYAML(rf.forge.GetName(), remote, o.app.Name)
	if err != nil {
		return nil, err
	}
	forgeFile, err := git.AddPackager(rf.data, rf.file, kubernetes.InfraOrg, kubernetes.PackagersTeam,
		kubernetes.SampleBot(o.app.Name))
	if err != nil {
		return nil, err
	}
	kustFile := filepath.Join(dir, "kustomization.yaml")
	kust, err := repo.ReadFile(kustFile)
	if err != nil {
		return nil, err
	}
	if kust, err = git.AddResource(kust, sampleRepoFile(o.app.Name)); err != nil {
		return nil, fmt.Errorf("%s: %w", kustFile, err)
	}
	objects, err := kubernetes.SampleAppFiles(o.app.Name, kubernetes.SampleImage(remote, o.app.Name)+":main")
	if err != nil {
		return nil, err
	}
	return &sample{
		forge:  forge,
		remote: remote,
		files: map[string][]byte{
			repoFile: forgeObjects,
			rf.file:  forgeFile,
			kustFile: kust,
		},
		objects: objects,
	}, nil
}

// sampleRepoFile is the file, in the forge's directory, of a sample app's
// bot and source Repo.
func sampleRepoFile(app string) string {
	return app + "-repo.yaml"
}

// writeSampleSource writes the sample's source repo to o.sourceDir, with a
// remote, local, for the forge through pivot proxy, which trusts the CA
// the infra repo trusts for it.
func writeSampleSource(repo *git.Spool, o appOptions, s *sample) error {
	ca, err := repo.CA(localForge + "/")
	if err != nil {
		return err
	}
	url := localForge + "/" + kubernetes.InfraOrg + "/" + o.app.Name + ".git"
	return git.InitSource(o.sourceDir, url, kubernetes.SampleSource(s.forge, o.app.Name), ca,
		"Sample app "+o.app.Name+", from pivot app add --sample")
}

// localForge is the forge, through pivot proxy.
const localForge = "https://localhost:3000"

// printSampleNext tells the user how to finish a sample app.
func printSampleNext(out io.Writer, o appOptions, s *sample) {
	printf(out, `
--sample also committed, to the same branch, the app's Deployment and Service,
a bot, %s, that may push to the infra org's registry and nothing else, and the
app's source repo, infra/%s, with the bot's token as an Actions secret. It
gave the %s namespace a Secret, %s, to pull the image with as %s.

The source is in %s/. Once the pull request is merged and Argo CD has
synced the forge's directory, which makes the repo, push it:

  pivot proxy &
  git -C %s push local main

The push runs %s/build.yaml on the forge's runners, which builds the image and
pushes it as %s:main. The nodes pull it from there, so
they need to resolve %s and trust its certificate: see "The nodes" in
docs/actions.md. Until the first build, the Deployment's pod can't pull it.
`, kubernetes.SampleBot(o.app.Name), o.app.Name, o.app.Namespace, kubernetes.SamplePullSecret,
		kubernetes.ArgoReader, o.sourceDir, o.sourceDir, s.forge.WorkflowsDir(),
		kubernetes.SampleImage(s.remote, o.app.Name), s.remote)
}

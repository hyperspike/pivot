package git

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"go.uber.org/zap"
	kusttypes "sigs.k8s.io/kustomize/api/types"
	sigsyaml "sigs.k8s.io/yaml"
)

type Spool struct {
	Repo   *git.Repository
	Path   string
	Remote string
	// CABundle is the PEM CA bundle used to verify the remote's TLS
	// certificate when pushing. When empty the system roots are used.
	CABundle []byte
	// Versions are the component releases the repo installs, resolved.
	Versions Versions
	// signKey signs every commit; see newSigningKey.
	signKey *openpgp.Entity
	ctx     context.Context
	log     *zap.SugaredLogger
}

var (
	Email = "pivot@hyperspike.io"
	Name  = "Pivot GitOps"
)

func RepoExists(path string) bool {
	exists := false
	_, err := git.PlainOpen(path)
	if err == nil {
		exists = true
	}
	return exists
}

// CreateRepo creates a new git repository at path and adds the GitOps
// tooling at versions, which it resolves first (see Versions.Resolve). It
// fails if path already holds a git repository.
func CreateRepo(ctx context.Context, log *zap.SugaredLogger, path string, versions Versions) (*Spool, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	log = log.Named("git").With("path", path)
	v, err := versions.Resolve()
	if err != nil {
		return nil, err
	}
	log.Infow("component versions", "argocd", v.ArgoCD, "cert-manager", v.CertManager,
		"valkey-operator", v.ValkeyOperator, "cloudnative-pg", v.CNPG,
		"forge-operator", v.ForgeOperator, "crucible", v.Crucible, "argocd-agent", v.ArgoCDAgent,
		"external-dns", v.ExternalDNS, "vault-operator", v.VaultOperator, "external-secrets", v.ExternalSecrets)
	repo, err := git.PlainInitWithOptions(path, &git.PlainInitOptions{
		Bare: false,
		InitOptions: git.InitOptions{
			DefaultBranch: plumbing.Main,
		},
	})
	if err != nil {
		log.Errorw("failed to create git repo", "error", err)
		return nil, err
	}
	key, err := newSigningKey()
	if err != nil {
		return nil, err
	}
	s := &Spool{
		Path:     path,
		Repo:     repo,
		Versions: v,
		signKey:  key,
		ctx:      ctx,
		log:      log,
	}
	if err = s.readme(v); err != nil {
		return nil, err
	}
	return s, nil
}

// readmeFile is the README pivot writes at the repo's root.
const readmeFile = "README.md"

// DocsURL is pivot's documentation, which the README and AGENTS.md link.
const DocsURL = "https://docs.hyperspike.io/pivot/"

// AgentsFile is the repo's instructions for coding agents, and for people,
// on how to change it: AGENTS.md, which most agents read. ClaudeFile and
// GeminiFile, which Claude Code and Gemini CLI read instead, import it.
const (
	AgentsFile = "AGENTS.md"
	ClaudeFile = "CLAUDE.md"
	GeminiFile = "GEMINI.md"
)

//go:embed agents/AGENTS.md
var agentsMD []byte

// agentFiles are the files at the repo's root, by name, that tell agents
// how to work in it. CLAUDE.md and GEMINI.md import AGENTS.md, with the
// @ syntax each reads, so there's one copy to keep.
func agentFiles() map[string][]byte {
	pointer := func(file, ref string) []byte {
		return []byte("# " + file + "\n\nThis repo's instructions for agents are in [" + AgentsFile + "](" +
			AgentsFile + "), which this imports.\n\n" + ref + "\n")
	}
	return map[string][]byte{
		AgentsFile: agentsMD,
		ClaudeFile: pointer(ClaudeFile, "@"+AgentsFile),
		GeminiFile: pointer(GeminiFile, "@./"+AgentsFile),
	}
}

// readme makes the repo's first commit: README.md, which lists v, and the
// agentFiles.
func (s *Spool) readme(v Versions) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	files := agentFiles()
	files[readmeFile] = []byte("# Pivot GitOps\n\nThe cluster's GitOps repo, which Argo CD applies. To change it, see [" +
		AgentsFile + "](" + AgentsFile + ") and pivot's documentation at [docs.hyperspike.io/pivot](" + DocsURL + ").\n\n" +
		"Bootstrapped by pivot with:\n\n" + v.Markdown())
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err = os.WriteFile(filepath.Join(s.Path, name), files[name], 0600); err != nil {
			s.log.Errorw("failed to write "+name, "error", err)
			return err
		}
		if _, err = w.Add(name); err != nil {
			s.log.Errorw("failed to add "+name, "error", err)
			return err
		}
	}
	if err = s.commit("Initial commit"); err != nil {
		s.log.Errorw("failed to commit the README and the agents' instructions", "error", err)
		return err
	}
	return nil
}

func (s *Spool) commit(msg string) error {
	s.log.Infow("committing", "message", msg)
	w, err := s.Repo.Worktree()
	if err != nil {
		s.log.Errorw("failed to get worktree", "error", err)
		return err
	}
	if _, err = w.Commit(msg, &git.CommitOptions{
		Author: &object.Signature{
			Name:  Name,
			Email: Email,
			When:  time.Now(),
		},
		SignKey: s.signKey,
	}); err != nil {
		s.log.Errorw("failed to commit", "error", err)
		return err
	}
	return nil
}

func (s *Spool) AddRemote(name, remote string) error {
	if name == "" {
		name = "origin"
	}
	_, err := s.Repo.CreateRemote(&config.RemoteConfig{
		Name: name,
		URLs: []string{remote},
	})
	s.Remote = remote
	return err
}

// TrustCA saves ca in the repository's .git directory and points git's
// http.<url>.sslCAInfo at it, so plain `git push` to url verifies the
// server against ca. It also sets CABundle for pushes made by pivot.
func (s *Spool) TrustCA(url string, ca []byte) error {
	s.CABundle = ca
	abs, err := filepath.Abs(filepath.Join(s.Path, ".git", "pivot-ca.crt"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(abs, ca, 0600); err != nil {
		return err
	}
	cfg, err := s.Repo.Config()
	if err != nil {
		return err
	}
	cfg.Raw.Section("http").Subsection(url).SetOption("sslCAInfo", abs)
	return s.Repo.SetConfig(cfg)
}

func (s *Spool) PushBasic(remote, user, pass string) error {
	remoteObj, err := s.Repo.Remote(remote)
	if err != nil {
		s.log.Errorw("failed to get remote", "error", err, "remote", remote)
		return err
	}
	s.log.Infow("pushing", "remote", remote, "url", remoteObj.Config().URLs[0])
	auth := &githttp.BasicAuth{
		Username: user,
		Password: pass,
	}
	err = s.Repo.Push(&git.PushOptions{
		RemoteName: remote,
		CABundle:   s.CABundle,
		Auth:       auth,
	})
	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		// The remote already has every commit, for example because an
		// earlier try landed but its response was lost.
		return nil
	}
	// The caller retries, and reports the error if it gives up.
	return err
}

// Unpushed lists, newest first, the subjects of the commits on HEAD that
// remote's main branch doesn't have, as far as the last push or fetch knows.
func (s *Spool) Unpushed(remote string) ([]string, error) {
	head, err := s.Repo.Head()
	if err != nil {
		return nil, err
	}
	var pushed plumbing.Hash
	ref, err := s.Repo.Reference(plumbing.NewRemoteReferenceName(remote, plumbing.Main.Short()), true)
	switch {
	case err == nil:
		pushed = ref.Hash()
	case errors.Is(err, plumbing.ErrReferenceNotFound):
		// Nothing pushed yet: every commit is unpushed.
	default:
		return nil, err
	}
	iter, err := s.Repo.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		return nil, err
	}
	var subjects []string
	err = iter.ForEach(func(c *object.Commit) error {
		if c.Hash == pushed {
			return storer.ErrStop
		}
		subject, _, _ := strings.Cut(c.Message, "\n")
		subjects = append(subjects, c.Hash.String()[:7]+" "+subject)
		return nil
	})
	return subjects, err
}

func (s *Spool) AddExisting(path string) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	if _, err = w.Add(filepath.Clean(path)); err != nil {
		return err
	}
	if err = s.commit("Adding " + path); err != nil {
		return err
	}
	return nil
}

// ValuesFile is the file in a component's directory that holds the values
// its chart is rendered with.
const ValuesFile = "values.yaml"

// AddComponent adds dir, the directory of a component installed from its
// chart, and commits it. It holds the chart's values, and a kustomization
// of the objects pivot adds beside the chart: to start with, the namespace
// the chart is installed in, with labels. Argo CD renders the chart with the values, and
// applies the kustomization as well.
func (s *Spool) AddComponent(dir, namespace string, labels map[string]string, values []byte) error {
	metadata := map[string]interface{}{"name": namespace}
	if len(labels) > 0 {
		metadata["labels"] = labels
	}
	ns, err := sigsyaml.Marshal(map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   metadata,
	})
	if err != nil {
		return err
	}
	return s.AddSharedComponent(dir, namespace, values, "namespace.yaml", ns)
}

// AddSharedComponent is AddComponent for a component in a namespace another
// component's directory has, since only one Application can own it. The
// directory holds file, with the component's other objects, in its place.
func (s *Spool) AddSharedComponent(dir, namespace string, values []byte, file string, objects []byte) error {
	return s.addDirectory(dir, namespace, file, objects, map[string][]byte{ValuesFile: values})
}

// AddDirectory adds dir, a directory of plain manifests in namespace, and
// commits it: file, which holds objects, and a kustomization of it.
func (s *Spool) AddDirectory(dir, namespace, file string, objects []byte) error {
	return s.addDirectory(dir, namespace, file, objects, nil)
}

// AddManifests adds dir, a directory of plain manifests with no namespace
// of its own, such as cluster-scoped policies, and commits it: files, by
// name, and a kustomization of every one of them that ends in .yaml.
func (s *Spool) AddManifests(dir string, files map[string][]byte) error {
	resources := make([]string, 0, len(files))
	for name := range files {
		if strings.HasSuffix(name, ".yaml") {
			resources = append(resources, name)
		}
	}
	if len(resources) == 0 {
		return fmt.Errorf("adding %s: no manifests", dir)
	}
	sort.Strings(resources)
	k, err := sigsyaml.Marshal(&kusttypes.Kustomization{Resources: resources})
	if err != nil {
		return err
	}
	out := map[string][]byte{filepath.Join(dir, "kustomization.yaml"): k}
	for name, content := range files {
		if name == "kustomization.yaml" || filepath.Base(name) != name {
			return fmt.Errorf("adding %s: bad file name %q", dir, name)
		}
		out[filepath.Join(dir, name)] = content
	}
	return s.Commit("adding "+dir, out)
}

// addDirectory is AddDirectory with more files, by name, that the
// kustomization doesn't list.
func (s *Spool) addDirectory(dir, namespace, file string, objects []byte, more map[string][]byte) error {
	k, err := sigsyaml.Marshal(&kusttypes.Kustomization{
		Namespace: namespace,
		Resources: []string{file},
	})
	if err != nil {
		return err
	}
	files := map[string][]byte{
		filepath.Join(dir, file):                 objects,
		filepath.Join(dir, "kustomization.yaml"): k,
	}
	for name, content := range more {
		files[filepath.Join(dir, name)] = content
	}
	return s.Commit("adding "+dir, files)
}

// WriteValues replaces dir's values.yaml with values and commits it, if
// that changes it.
func (s *Spool) WriteValues(dir string, values []byte) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	if err := s.writeFile(dir, ValuesFile, values); err != nil {
		return err
	}
	file := filepath.Join(dir, ValuesFile)
	if _, err = w.Add(file); err != nil {
		return err
	}
	status, err := w.Status()
	if err != nil {
		return err
	}
	if fs, ok := status[filepath.ToSlash(file)]; !ok || fs.Staging == git.Unmodified {
		return nil
	}
	return s.commit("updating " + file)
}

// writeFile writes content to dir/name in the repository, making dir if
// it isn't there.
func (s *Spool) writeFile(dir, name string, content []byte) error {
	f := filepath.Join(s.Path, dir, name)
	if !inRepo(s.Path, f) {
		return fmt.Errorf("invalid file path %s", f)
	}
	if err := os.MkdirAll(filepath.Dir(f), 0750); err != nil {
		return err
	}
	return os.WriteFile(f, content, 0600)
}

func dirIncludes(files []os.DirEntry, name string) bool {
	for _, file := range files {
		if file.Name() == name {
			return true
		}
	}
	return false
}

func (s *Spool) GenerateKustomize(namespace, path string) error {
	return s.createKustomizationWithNamespace(path, namespace, "adding "+path+" kustomization")
}

func (s *Spool) createKustomizationWithNamespace(path, namespace, msg string) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	fk := filepath.Join(s.Path, path, "kustomization.yaml")
	if strings.Count(fk, "/") > 1 {
		if err := os.MkdirAll(filepath.Dir(fk), 0750); err != nil {
			return err
		}
	}
	if !strings.HasPrefix(fk, s.Path) {
		return fmt.Errorf("invalid file path %s", fk)
	}
	fhk, err := os.OpenFile(filepath.Clean(fk), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer func() {
		err := fhk.Close()
		if err != nil {
			s.log.Errorw("error closing file", "error", err)
		}
	}()
	if _, err = fhk.Write([]byte("namespace: " + namespace + "\nresources:\n")); err != nil {
		return err
	}
	files, err := os.ReadDir(filepath.Join(s.Path, path))
	if err != nil {
		return err
	}
	if dirIncludes(files, "namespace.yaml") {
		str := "- namespace.yaml\n"
		if _, err = fhk.Write([]byte(str)); err != nil {
			return err
		}
	}
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		if file.Name() == "kustomization.yaml" {
			continue
		}
		if file.Name() == "namespace.yaml" {
			continue
		}
		str := "- " + file.Name() + "\n"
		if _, err = fhk.Write([]byte(str)); err != nil {
			return err
		}
	}
	if _, err = w.Add(path + "/kustomization.yaml"); err != nil {
		return err
	}
	if err = s.commit(msg); err != nil {
		return err
	}
	return nil
}

// AddToKustomization writes content to dir/file, lists the file under
// section ("resources" or "patches") in dir/kustomization.yaml, and commits
// both.
func (s *Spool) AddToKustomization(dir, file, section string, content []byte) error {
	return s.addToKustomization(dir, file, section, content, nil)
}

// addToKustomization is AddToKustomization with the objects a patch
// applies to, which a JSON patch needs and a strategic merge patch names
// itself.
func (s *Spool) addToKustomization(dir, file, section string, content []byte, target *kusttypes.Selector) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	f := filepath.Join(s.Path, dir, file)
	if !inRepo(s.Path, f) {
		return fmt.Errorf("invalid file path %s", f)
	}
	if err := os.MkdirAll(filepath.Dir(f), 0750); err != nil {
		return err
	}
	if err := os.WriteFile(f, content, 0600); err != nil {
		return err
	}
	kf := filepath.Join(s.Path, dir, "kustomization.yaml")
	raw, err := os.ReadFile(filepath.Clean(kf))
	if err != nil {
		return err
	}
	k := kusttypes.Kustomization{}
	if err := sigsyaml.Unmarshal(raw, &k); err != nil {
		return err
	}
	switch section {
	case "resources":
		if !includes(k.Resources, file) {
			k.Resources = append(k.Resources, file)
		}
	case "patches":
		found := false
		for _, p := range k.Patches {
			if p.Path == file {
				found = true
			}
		}
		if !found {
			k.Patches = append(k.Patches, kusttypes.Patch{Path: file, Target: target})
		}
	default:
		return fmt.Errorf("unsupported kustomization section %q", section)
	}
	out, err := sigsyaml.Marshal(&k)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Clean(kf), out, 0600); err != nil {
		return err
	}
	if _, err = w.Add(filepath.Join(dir, file)); err != nil {
		return err
	}
	if _, err = w.Add(filepath.Join(dir, "kustomization.yaml")); err != nil {
		return err
	}
	status, err := w.Status()
	if err != nil {
		return err
	}
	changed := false
	for _, p := range []string{filepath.Join(dir, file), filepath.Join(dir, "kustomization.yaml")} {
		if fs, ok := status[filepath.ToSlash(p)]; ok && fs.Staging != git.Unmodified && fs.Staging != git.Untracked {
			changed = true
		}
	}
	if !changed {
		return nil // already present, nothing to commit
	}
	return s.commit("adding " + filepath.Join(dir, file))
}

func includes(list []string, item string) bool {
	for _, i := range list {
		if i == item {
			return true
		}
	}
	return false
}

func (s *Spool) createKustomization(path, msg string) error {
	return s.createKustomizationWithNamespace(path, path, msg)
}

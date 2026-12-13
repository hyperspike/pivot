package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	"sigs.k8s.io/kustomize/kyaml/resid"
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
		"forge-operator", v.ForgeOperator)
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
	if err = s.addUrl(
		"https://raw.githubusercontent.com/argoproj/argo-cd/"+v.ArgoCD+"/manifests/install.yaml",
		"argocd/argocd.yaml",
		"adding argo-cd "+v.ArgoCD); err != nil {
		return nil, err
	}
	if err = s.addNamespace("argocd", "adding argo-cd namespace"); err != nil {
		s.log.Errorw("failed to add argo-cd namespace", "error", err)
		return nil, err
	}
	if err = s.createKustomization("argocd", "adding argo-cd kustomization"); err != nil {
		return nil, err
	}
	if err = s.addUrl(
		"https://github.com/cert-manager/cert-manager/releases/download/"+v.CertManager+"/cert-manager.yaml",
		"cert-manager/cert-manager.yaml",
		"adding cert-manager "+v.CertManager); err != nil {
		return nil, err
	}
	if err = s.createKustomization(certManagerDir, "adding cert-manager kustomization"); err != nil {
		return nil, err
	}
	if err = s.fixCertManagerLeaderElection(); err != nil {
		return nil, err
	}
	if err = s.addUrl(
		"https://github.com/hyperspike/valkey-operator/releases/download/"+v.ValkeyOperator+"/install.yaml",
		"valkey-operator/valkey-operator.yaml",
		"adding valkey-operator "+v.ValkeyOperator); err != nil {
		return nil, err
	}
	if err = s.createKustomization("valkey-operator", "adding valkey kustomization"); err != nil {
		return nil, err
	}
	// CloudNativePG runs Gitea's database. Its release manifest creates
	// and uses the cnpg-system namespace, so the kustomization keeps it
	// there rather than moving it to one named after the directory.
	if err = s.addUrl(CNPGManifestURL(v.CNPG), CNPGDir+"/"+CNPGDir+".yaml",
		"adding cloudnative-pg "+v.CNPG); err != nil {
		return nil, err
	}
	if err = s.createKustomizationWithNamespace(CNPGDir, CNPGNamespace,
		"adding cloudnative-pg kustomization"); err != nil {
		return nil, err
	}
	if err = s.addUrl(
		"https://github.com/hyperspike/forge-operator/releases/download/"+v.ForgeOperator+"/install.yaml",
		"forge-operator/forge-operator.yaml",
		"adding forge-operator "+v.ForgeOperator); err != nil {
		return nil, err
	}
	if err = s.createKustomization("forge-operator", "adding forge-operator kustomization"); err != nil {
		return nil, err
	}
	return s, nil
}

// certManagerDir is the infra directory, and the namespace, cert-manager is
// installed in.
const certManagerDir = "cert-manager"

// certManagerLeaderElection appends a flag to the first container. The
// release manifest already sets it to kube-system, and the last one wins.
// Appending needs neither the flag's position nor the other arguments, so
// it still applies when the manifest is upgraded.
const certManagerLeaderElection = `- op: add
  path: /spec/template/spec/containers/0/args/-
  value: --leader-election-namespace=` + certManagerDir + "\n"

// fixCertManagerLeaderElection has cert-manager and its cainjector take
// their leader-election leases in cert-manager's namespace. The release
// manifest uses kube-system, with Roles there that allow it, but the
// kustomization's namespace moves those Roles to cert-manager. Without
// this neither can become leader, and no certificate is issued.
func (s *Spool) fixCertManagerLeaderElection() error {
	return s.addToKustomization(certManagerDir, "leader-election.yaml", "patches",
		[]byte(certManagerLeaderElection), &kusttypes.Selector{
			ResId: resid.ResId{
				Gvk: resid.Gvk{Group: "apps", Kind: "Deployment"},
				// A regular expression, which kustomize anchors.
				Name: "cert-manager|cert-manager-cainjector",
			},
		})
}

const (
	// CNPGDir is the infra directory, and the Argo CD Application, that
	// installs CloudNativePG.
	CNPGDir = "cloudnative-pg"
	// CNPGNamespace is where CloudNativePG's release manifest installs the
	// operator.
	CNPGNamespace = "cnpg-system"
)

// CNPGManifestURL is the release manifest of CloudNativePG version, a tag
// such as v1.30.2. Its file name has the version without the "v".
func CNPGManifestURL(version string) string {
	return "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/" +
		version + "/cnpg-" + strings.TrimPrefix(version, "v") + ".yaml"
}

// Add a README.md file to the repository
func (s *Spool) readme(v Versions) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	f := filepath.Join(s.Path, "README.md")
	if err = os.WriteFile(f, []byte("# Pivot GitOps\n\nBootstrapped by pivot with:\n\n"+v.Markdown()), 0600); err != nil {
		s.log.Errorw("failed to write README.md", "error", err)
		return err
	}
	if _, err = w.Add("README.md"); err != nil {
		s.log.Errorw("failed to add README.md", "error", err)
		return err
	}
	if err = s.commit("Initial commit"); err != nil {
		s.log.Errorw("failed to commit README.md", "error", err)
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
	if err != nil {
		s.log.Errorw("failed to push", "error", err)
	}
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

func (s *Spool) addUrl(url, filePath, msg string) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	readBody, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if err := res.Body.Close(); err != nil {
		return err
	}
	// A wrong version tag is a 404 here; don't commit the error page.
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, res.Status)
	}
	f := filepath.Join(s.Path, filePath)
	if strings.Count(f, "/") > 1 {
		if err := os.MkdirAll(filepath.Dir(f), 0750); err != nil {
			return err
		}
	}
	if err = os.WriteFile(f, readBody, 0600); err != nil {
		return err
	}
	s.log.Infow("added file", "file", f)
	if _, err = w.Add(filePath); err != nil {
		return err
	}
	if err = s.commit(msg); err != nil {
		return err
	}
	return nil
}

func (s *Spool) addNamespace(path, msg string) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	f := filepath.Join(s.Path, path, "namespace.yaml")
	if strings.Count(f, "/") > 1 {
		if err := os.MkdirAll(filepath.Dir(f), 0750); err != nil {
			return err
		}
	}
	if !strings.HasPrefix(f, s.Path) {
		return fmt.Errorf("invalid file path %s", f)
	}
	fh, err := os.OpenFile(filepath.Clean(f), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer func() {
		err := fh.Close()
		if err != nil {
			s.log.Errorw("error closing file", "error", err)
		}
	}()
	if _, err = fh.Write([]byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + path + "\n")); err != nil {
		return err
	}
	if _, err = w.Add(path + "/namespace.yaml"); err != nil {
		return err
	}
	if err = s.commit(msg); err != nil {
		return err
	}
	return nil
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
	if !strings.HasPrefix(filepath.Clean(f), filepath.Clean(s.Path)+string(filepath.Separator)) {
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

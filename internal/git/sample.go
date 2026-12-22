package git

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"

	kusttypes "sigs.k8s.io/kustomize/api/types"
)

// AddPackager returns data, the forge's file in the repo, with member in
// the team of the org Org that may push to the org's registry and do
// nothing else: team, created if it isn't there, with read access to none
// of the org's repos and write access to its packages. It's an error if
// the file has no such Org, or team is a team with other access.
func AddPackager(data []byte, file, org, team, member string) ([]byte, error) {
	out, found, err := editDoc(data, isDoc("Org", org), func(rn *kyaml.RNode) (bool, error) {
		teams, err := rn.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "spec", "teams"))
		if err != nil {
			return false, err
		}
		for _, t := range teams.Content() {
			n := kyaml.NewRNode(t)
			if kyaml.GetValue(n.Field("name").Value) != team {
				continue
			}
			if err := checkPackagers(n, team); err != nil {
				return false, err
			}
			members, err := n.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "members"))
			if err != nil {
				return false, err
			}
			for _, m := range members.Content() {
				if m.Value == member {
					return false, nil
				}
			}
			return true, appendBlock(members, kyaml.NewStringRNode(member))
		}
		t, err := kyaml.FromMap(map[string]interface{}{
			"name":            team,
			"description":     "Push packages, such as images, to the org's registry",
			"permission":      "read",
			"includeAllRepos": false,
			"unitsMap":        map[string]interface{}{"repo.packages": "write"},
			"members":         []interface{}{member},
		})
		if err != nil {
			return false, err
		}
		return true, appendBlock(teams, t)
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if !found {
		return nil, fmt.Errorf("%s: no Org %s", file, org)
	}
	return out, nil
}

// checkPackagers returns an error if t, the team AddPackager adds to, is
// one with access to the org's repos, which a bot added to it would get.
func checkPackagers(t *kyaml.RNode, team string) error {
	if v := t.Field("includeAllRepos"); v != nil && kyaml.GetValue(v.Value) == "true" {
		return fmt.Errorf("team %s includes all the org's repos; pivot only adds bots to a team that "+
			"may push packages and nothing else", team)
	}
	if v := t.Field("permission"); v != nil && kyaml.GetValue(v.Value) != "read" {
		return fmt.Errorf("team %s has %s permission; pivot only adds bots to a team that "+
			"may push packages and nothing else", team, kyaml.GetValue(v.Value))
	}
	return nil
}

// AddResource returns data, a kustomization.yaml, with file in its
// resources, if it isn't there.
func AddResource(data []byte, file string) ([]byte, error) {
	k := kusttypes.Kustomization{}
	if err := sigsyaml.Unmarshal(data, &k); err != nil {
		return nil, err
	}
	if includes(k.Resources, file) {
		return data, nil
	}
	k.Resources = append(k.Resources, file)
	return sigsyaml.Marshal(&k)
}

// InitSource makes a git repository at path, which mustn't exist, with
// files, by their path, in its first commit, and the remote local at url.
// If ca isn't empty, git trusts it for url, as the infra repo trusts the
// pivot CA. Its commits aren't signed: Argo CD doesn't sync it.
func InitSource(path, url string, files map[string][]byte, ca []byte, msg string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	repo, err := git.PlainInitWithOptions(path, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.Main},
	})
	if err != nil {
		return err
	}
	w, err := repo.Worktree()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f := filepath.Join(path, name)
		if !inRepo(path, f) {
			return fmt.Errorf("invalid file path %s", f)
		}
		if err := os.MkdirAll(filepath.Dir(f), 0750); err != nil {
			return err
		}
		if err := os.WriteFile(f, files[name], 0600); err != nil {
			return err
		}
		if _, err := w.Add(name); err != nil {
			return err
		}
	}
	if _, err := w.Commit(msg, &git.CommitOptions{
		Author: &object.Signature{Name: Name, Email: Email, When: time.Now()},
	}); err != nil {
		return err
	}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "local", URLs: []string{url}}); err != nil {
		return err
	}
	if len(ca) == 0 {
		return nil
	}
	caFile, err := filepath.Abs(filepath.Join(path, ".git", "pivot-ca.crt"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(caFile, ca, 0600); err != nil {
		return err
	}
	cfg, err := repo.Config()
	if err != nil {
		return err
	}
	cfg.Raw.Section("http").Subsection(url).SetOption("sslCAInfo", caFile)
	return repo.SetConfig(cfg)
}

// CA returns the CA the repo trusts for pushes to url, as TrustCA saved
// it, or nil if it trusts none.
func (s *Spool) CA(url string) ([]byte, error) {
	cfg, err := s.Repo.Config()
	if err != nil {
		return nil, err
	}
	file := cfg.Raw.Section("http").Subsection(url).Option("sslCAInfo")
	if file == "" {
		return nil, nil
	}
	return os.ReadFile(filepath.Clean(file))
}

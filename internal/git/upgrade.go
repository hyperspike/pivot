package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"go.uber.org/zap"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// InitFile is the file in the infra repo that holds the pivot AppProject
// and the ApplicationSets, the charts one among them.
const InitFile = "init/init.yaml"

// OpenRepo opens the infra repo at path, which pivot run made, for pivot
// upgrade. Its commits aren't signed: they go to a branch, and reach main
// through a pull request whose merge commit the forge signs.
func OpenRepo(ctx context.Context, log *zap.SugaredLogger, path string) (*Spool, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	repo, err := git.PlainOpen(path)
	if err != nil {
		return nil, fmt.Errorf("opening the infra repo at %s: %w", path, err)
	}
	return &Spool{Path: path, Repo: repo, ctx: ctx, log: log.Named("git").With("path", path)}, nil
}

// Clean returns an error naming the files that have changes git hasn't
// committed, if any do.
func (s *Spool) Clean() error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	status, err := w.Status()
	if err != nil {
		return err
	}
	var dirty []string
	for file, fs := range status {
		// go-git marks an untracked file Untracked in both, and such a
		// file, a .DS_Store say, changes nothing pivot upgrade commits.
		if fs.Staging == git.Untracked && fs.Worktree == git.Untracked {
			continue
		}
		if fs.Staging != git.Unmodified || fs.Worktree != git.Unmodified {
			dirty = append(dirty, file)
		}
	}
	if len(dirty) == 0 {
		return nil
	}
	sort.Strings(dirty)
	return fmt.Errorf("%s has changes that aren't committed: %s", s.Path, strings.Join(dirty, ", "))
}

// ErrBranchExists is returned by NewBranch for a branch that's already there.
var ErrBranchExists = errors.New("the branch already exists")

// CanBranch returns an error if branch isn't a valid name for a new
// branch, or is already there (ErrBranchExists).
func (s *Spool) CanBranch(branch string) error {
	name := plumbing.NewBranchReferenceName(branch)
	if err := name.Validate(); err != nil {
		return fmt.Errorf("branch %q: %w", branch, err)
	}
	_, err := s.Repo.Reference(name, false)
	switch {
	case err == nil:
		return fmt.Errorf("%s: %w", branch, ErrBranchExists)
	case errors.Is(err, plumbing.ErrReferenceNotFound):
		return nil
	default:
		return err
	}
}

// NewBranch creates branch at HEAD and checks it out.
func (s *Spool) NewBranch(branch string) error {
	if err := s.CanBranch(branch); err != nil {
		return err
	}
	name := plumbing.NewBranchReferenceName(branch)
	head, err := s.Repo.Head()
	if err != nil {
		return err
	}
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	return w.Checkout(&git.CheckoutOptions{Hash: head.Hash(), Branch: name, Create: true, Keep: true})
}

// ReadFile returns the content of file, a path in the repo.
func (s *Spool) ReadFile(file string) ([]byte, error) {
	f := filepath.Join(s.Path, file)
	if !strings.HasPrefix(filepath.Clean(f), filepath.Clean(s.Path)+string(filepath.Separator)) {
		return nil, fmt.Errorf("invalid file path %s", f)
	}
	return os.ReadFile(filepath.Clean(f))
}

// Commit writes files, by their path in the repo, and commits them with
// msg.
func (s *Spool) Commit(msg string, files map[string][]byte) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := s.writeFile(filepath.Dir(name), filepath.Base(name), files[name]); err != nil {
			return err
		}
		if _, err := w.Add(name); err != nil {
			return err
		}
	}
	return s.commit(msg)
}

// ChartElement is one element of the charts ApplicationSet: a component
// Argo CD installs from its chart in the forge's registry.
type ChartElement struct {
	// Path is the component's directory, its Application and its release.
	Path      string `json:"path"`
	Namespace string `json:"namespace"`
	ChartURL  string `json:"chartURL"`
	// Digest is the digest of the chart's OCI manifest Argo CD pulls.
	Digest string `json:"digest"`
}

// ErrNoCharts is returned for an init.yaml without a charts ApplicationSet:
// a repo bootstrapped before the components were installed from their
// charts (#164), which vendors their manifests instead.
var ErrNoCharts = errors.New("no charts ApplicationSet: the repo vendors the components' manifests")

// ChartElements returns the elements of the ApplicationSet named appSet in
// initYAML.
func ChartElements(initYAML []byte, appSet string) ([]ChartElement, error) {
	for _, doc := range splitDocs(initYAML) {
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Generators []struct {
					List *struct {
						Elements []ChartElement `json:"elements"`
					} `json:"list"`
				} `json:"generators"`
			} `json:"spec"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &o); err != nil {
			return nil, fmt.Errorf("%s: %w", InitFile, err)
		}
		if o.Kind != "ApplicationSet" || o.Metadata.Name != appSet {
			continue
		}
		for _, g := range o.Spec.Generators {
			if g.List != nil {
				return g.List.Elements, nil
			}
		}
		return nil, fmt.Errorf("%s: the %s ApplicationSet has no list generator", InitFile, appSet)
	}
	return nil, ErrNoCharts
}

// SetDigest replaces the digest old, which initYAML must hold exactly
// once, with new. It edits the text rather than the YAML, so nothing else
// in the file changes.
func SetDigest(initYAML []byte, old, new string) ([]byte, error) {
	// Horizontal space only: \s would match a newline, and could join
	// the digest's line to the next.
	re := regexp.MustCompile(`(?m)^([ \t]*-?[ \t]*digest:[ \t]*)["']?` + regexp.QuoteMeta(old) + `["']?[ \t]*$`)
	if n := len(re.FindAllIndex(initYAML, -1)); n != 1 {
		return nil, fmt.Errorf("%s: want the digest %s once, found it %d times", InitFile, old, n)
	}
	return re.ReplaceAll(initYAML, []byte("${1}"+new)), nil
}

// GroupKind is a cluster-scoped kind, as the AppProject's
// clusterResourceWhitelist lists it.
type GroupKind struct{ Group, Kind string }

// Allowed is what an AppProject is missing for a chart: cluster-scoped
// kinds and namespaces it doesn't allow.
type Allowed struct {
	Kinds      []GroupKind
	Namespaces []string
}

// Empty reports whether a has nothing in it.
func (a Allowed) Empty() bool { return len(a.Kinds) == 0 && len(a.Namespaces) == 0 }

// AllowInProject adds want's kinds and namespaces to the AppProject named
// project in initYAML, those it doesn't allow yet, and returns the file
// and what it added. Only the AppProject's document is rewritten, and only
// if something is added.
func AllowInProject(initYAML []byte, project string, want Allowed) ([]byte, Allowed, error) {
	docs := splitDocs(initYAML)
	for i, doc := range docs {
		rn, err := kyaml.Parse(doc)
		if err != nil {
			return nil, Allowed{}, fmt.Errorf("%s: %w", InitFile, err)
		}
		if rn.GetKind() != "AppProject" || rn.GetName() != project {
			continue
		}
		added, err := allow(rn, want)
		if err != nil {
			return nil, Allowed{}, fmt.Errorf("%s: the %s AppProject: %w", InitFile, project, err)
		}
		if added.Empty() {
			return initYAML, added, nil
		}
		out, err := rn.String()
		if err != nil {
			return nil, Allowed{}, err
		}
		docs[i] = out
		return joinDocs(docs), added, nil
	}
	return nil, Allowed{}, fmt.Errorf("%s: no %s AppProject", InitFile, project)
}

func allow(rn *kyaml.RNode, want Allowed) (Allowed, error) {
	var added Allowed
	kinds, err := rn.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "spec", "clusterResourceWhitelist"))
	if err != nil {
		return added, err
	}
	have := map[GroupKind]bool{}
	for _, e := range kinds.Content() {
		el := kyaml.NewRNode(e)
		have[GroupKind{Group: field(el, "group"), Kind: field(el, "kind")}] = true
	}
	for _, gk := range want.Kinds {
		if have[gk] || have[GroupKind{Group: gk.Group, Kind: "*"}] || have[GroupKind{Group: "*", Kind: "*"}] {
			continue
		}
		have[gk] = true
		el, err := orderedMap("group", gk.Group, "kind", gk.Kind)
		if err != nil {
			return added, err
		}
		if err := kinds.PipeE(kyaml.Append(el.YNode())); err != nil {
			return added, err
		}
		added.Kinds = append(added.Kinds, gk)
	}
	dests, err := rn.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "spec", "destinations"))
	if err != nil {
		return added, err
	}
	server := "https://kubernetes.default.svc"
	haveNS := map[string]bool{}
	for _, e := range dests.Content() {
		el := kyaml.NewRNode(e)
		if s := field(el, "server"); s != "" {
			server = s
		}
		haveNS[field(el, "namespace")] = true
	}
	for _, ns := range want.Namespaces {
		if haveNS[ns] || haveNS["*"] {
			continue
		}
		haveNS[ns] = true
		el, err := orderedMap("namespace", ns, "server", server)
		if err != nil {
			return added, err
		}
		if err := dests.PipeE(kyaml.Append(el.YNode())); err != nil {
			return added, err
		}
		added.Namespaces = append(added.Namespaces, ns)
	}
	return added, nil
}

// orderedMap returns a map of string fields, from key, value pairs, in
// their order: kyaml.NewMapRNode ranges over a Go map, so its key order,
// and the file pivot upgrade commits, would change from run to run.
func orderedMap(kv ...string) (*kyaml.RNode, error) {
	rn := kyaml.NewMapRNode(nil)
	for i := 0; i+1 < len(kv); i += 2 {
		if err := rn.PipeE(kyaml.SetField(kv[i], kyaml.NewStringRNode(kv[i+1]))); err != nil {
			return nil, err
		}
	}
	return rn, nil
}

// field returns a map node's string field, or "".
func field(rn *kyaml.RNode, name string) string {
	f := rn.Field(name)
	if f == nil || f.Value == nil {
		return ""
	}
	return f.Value.YNode().Value
}

// splitDocs splits a multi-document YAML file into its documents, without
// the separators and empty documents.
func splitDocs(b []byte) []string {
	var docs []string
	for _, d := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(string(b), -1) {
		if strings.TrimSpace(d) != "" {
			docs = append(docs, strings.TrimLeft(d, "\n"))
		}
	}
	return docs
}

// joinDocs is the inverse of splitDocs, in the form pivot run writes:
// each document after a "---" line.
func joinDocs(docs []string) []byte {
	var b bytes.Buffer
	for _, d := range docs {
		b.WriteString("---\n")
		b.WriteString(strings.TrimRight(d, "\n"))
		b.WriteString("\n")
	}
	return b.Bytes()
}

// readmeRow matches the row of the component released from repo in the
// infra repo README's version table, with the version in group 2.
func readmeRow(repo string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^(\| \[[^\]]+\]\(https://github\.com/` + regexp.QuoteMeta(repo) +
		`\) \| )\[([^\]]*)\]\(https://github\.com/` + regexp.QuoteMeta(repo) + `/releases/tag/[^)]*\)( \|)$`)
}

// ReadmeVersion returns the version of the component released from repo
// that the infra repo's README lists, if it does.
func ReadmeVersion(readme []byte, repo string) (string, bool) {
	m := readmeRow(repo).FindSubmatch(readme)
	if m == nil {
		return "", false
	}
	return string(m[2]), true
}

// SetReadmeVersion sets the version of the component released from repo,
// a GitHub owner/name, in the table the infra repo's README lists them in,
// and reports whether it found the component's row.
func SetReadmeVersion(readme []byte, repo, tag string) ([]byte, bool) {
	re := readmeRow(repo)
	if !re.Match(readme) {
		return readme, false
	}
	row := "${1}[" + tag + "](https://github.com/" + repo + "/releases/tag/" + tag + ")${3}"
	return re.ReplaceAll(readme, []byte(row)), true
}

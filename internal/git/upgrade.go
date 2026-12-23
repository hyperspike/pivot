package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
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

// DeleteBranch deletes branch, which mustn't be checked out.
func (s *Spool) DeleteBranch(branch string) error {
	name := plumbing.NewBranchReferenceName(branch)
	head, err := s.Repo.Head()
	if err != nil {
		return err
	}
	if head.Name() == name {
		return fmt.Errorf("can't delete %s: it's checked out", branch)
	}
	return s.Repo.Storer.RemoveReference(name)
}

// ErrNotOnMain is returned by OnMain when HEAD isn't the main branch.
var ErrNotOnMain = errors.New("HEAD isn't the main branch")

// ErrBehind is returned by OnMain when main lacks commits remote's main has.
var ErrBehind = errors.New("main is behind the forge's")

// OnMain returns an error unless HEAD is the main branch and has every
// commit remote's main has, as far as the last fetch knows, so a branch
// made from it starts from what the forge has merged.
func (s *Spool) OnMain(remote string) error {
	head, err := s.Repo.Head()
	if err != nil {
		return err
	}
	if head.Name() != plumbing.NewBranchReferenceName(plumbing.Main.Short()) {
		return fmt.Errorf("%w: it's %s", ErrNotOnMain, head.Name().Short())
	}
	ref, err := s.Repo.Reference(plumbing.NewRemoteReferenceName(remote, plumbing.Main.Short()), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if ref.Hash() == head.Hash() {
		return nil
	}
	theirs, err := s.Repo.CommitObject(ref.Hash())
	if err != nil {
		return err
	}
	ours, err := s.Repo.CommitObject(head.Hash())
	if err != nil {
		return err
	}
	ok, err := theirs.IsAncestor(ours)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s/main has commits main doesn't", ErrBehind, remote)
	}
	return nil
}

// CheckoutMain checks out the main branch, discarding any change pivot
// upgrade left in tracked files. Untracked files stay: a forced checkout
// in go-git deletes them, and Clean lets a repo with them through.
func (s *Spool) CheckoutMain() error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	status, err := w.Status()
	if err != nil {
		return err
	}
	var changed []string
	for file, fs := range status {
		if fs.Staging == git.Untracked && fs.Worktree == git.Untracked {
			continue
		}
		if fs.Staging != git.Unmodified || fs.Worktree != git.Unmodified {
			changed = append(changed, file)
		}
	}
	if len(changed) > 0 {
		head, err := s.Repo.Head()
		if err != nil {
			return err
		}
		sort.Strings(changed)
		if err := w.Reset(&git.ResetOptions{Commit: head.Hash(), Mode: git.HardReset, Files: changed}); err != nil {
			return err
		}
	}
	return w.Checkout(&git.CheckoutOptions{Branch: plumbing.NewBranchReferenceName(plumbing.Main.Short())})
}

// ReadFile returns the content of file, a path in the repo.
func (s *Spool) ReadFile(file string) ([]byte, error) {
	f := filepath.Join(s.Path, file)
	if !inRepo(s.Path, f) {
		return nil, fmt.Errorf("invalid file path %s", f)
	}
	return os.ReadFile(filepath.Clean(f))
}

// inRepo reports whether f is a path below root. Comparing with Rel, not a
// prefix, keeps a root of "." working: filepath.Join drops it, so
// "./README.md" comes out as "README.md", which has no "./" prefix.
func inRepo(root, f string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(f))
	return err == nil && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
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

// SetImage replaces the image old, which must be the value of exactly one
// image key in data, file in the repo, with new. As SetDigest, it edits the
// text, so nothing else in the file changes, and keeps the value's quotes.
func SetImage(data []byte, file, old, new string) ([]byte, error) {
	re := regexp.MustCompile(`(?m)^([ \t]*-?[ \t]*image:[ \t]*["']?)` + regexp.QuoteMeta(old) + `(["']?[ \t]*(#.*)?)$`)
	if n := len(re.FindAllIndex(data, -1)); n != 1 {
		return nil, fmt.Errorf("%s: want the image %s once, found it %d times", file, old, n)
	}
	return re.ReplaceAll(data, []byte("${1}"+new+"${2}")), nil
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
	var added Allowed
	out, found, err := editDoc(initYAML, func(rn *kyaml.RNode) bool {
		return rn.GetKind() == "AppProject" && rn.GetName() == project
	}, func(rn *kyaml.RNode) (bool, error) {
		var err error
		if added, err = allow(rn, want); err != nil {
			return false, fmt.Errorf("the %s AppProject: %w", project, err)
		}
		return !added.Empty(), nil
	})
	if err != nil {
		return nil, Allowed{}, fmt.Errorf("%s: %w", InitFile, err)
	}
	if !found {
		return nil, Allowed{}, fmt.Errorf("%s: no %s AppProject", InitFile, project)
	}
	return out, added, nil
}

// editDoc runs edit on the first document of b, a multi-document YAML
// file, that match matches, and rewrites that document if edit reports a
// change. Only that document changes: the rest of the file, separators and
// blank lines included, stays byte for byte. found says whether a document
// matched.
func editDoc(b []byte, match func(*kyaml.RNode) bool, edit func(*kyaml.RNode) (bool, error)) (out []byte, found bool, err error) {
	for _, span := range docSpans(b) {
		doc := b[span[0]:span[1]]
		if onlyComments(doc) {
			continue
		}
		rn, err := kyaml.Parse(string(doc))
		if err != nil {
			return nil, false, err
		}
		if !match(rn) {
			continue
		}
		changed, err := edit(rn)
		if err != nil {
			return nil, true, err
		}
		if !changed {
			return b, true, nil
		}
		text, err := rn.String()
		if err != nil {
			return nil, true, err
		}
		lead := len(doc) - len(bytes.TrimLeft(doc, "\n"))
		trail := len(doc) - len(bytes.TrimRight(doc, " \t\r\n"))
		var buf bytes.Buffer
		buf.Write(b[:span[0]+lead])
		buf.WriteString(strings.TrimRight(text, "\n"))
		buf.Write(b[span[1]-trail:])
		return buf.Bytes(), true, nil
	}
	return b, false, nil
}

// WebhookMove is what MoveWebhookHost found in a Forge.
type WebhookMove struct {
	// Changed says the file changed: the host was added to
	// spec.webhookHosts, or pivot's [webhook] ALLOWED_HOST_LIST removed.
	Changed bool
	// Removed says pivot's [webhook] ALLOWED_HOST_LIST was removed.
	Removed bool
	// Kept is a [webhook] ALLOWED_HOST_LIST that isn't pivot's, left as
	// it is: Gitea 28 ignores it, and it replaces the list forge-operator
	// writes for the other forges.
	Kept string
}

// MoveWebhookHost moves the Forge in data, file in the repo, from the
// [webhook] ALLOWED_HOST_LIST pivot used to set, legacy, in spec.config,
// to host in spec.webhookHosts, which forge-operator writes in the form
// each forge release reads. A [webhook] ALLOWED_HOST_LIST other than
// legacy is kept, and reported; host is added either way.
func MoveWebhookHost(data []byte, file, legacy, host string) ([]byte, WebhookMove, error) {
	var move WebhookMove
	out, found, err := editDoc(data, func(rn *kyaml.RNode) bool {
		return rn.GetKind() == "Forge"
	}, func(rn *kyaml.RNode) (bool, error) {
		var err error
		move, err = moveWebhookHost(rn, legacy, host)
		return move.Changed, err
	})
	if err != nil {
		return nil, WebhookMove{}, fmt.Errorf("%s: %w", file, err)
	}
	if !found {
		return nil, WebhookMove{}, fmt.Errorf("%s: no Forge", file)
	}
	return out, move, nil
}

func moveWebhookHost(rn *kyaml.RNode, legacy, host string) (WebhookMove, error) {
	var move WebhookMove
	spec := rn.Field("spec")
	if spec == nil || spec.Value == nil {
		return move, errors.New("the Forge has no spec")
	}
	if config := spec.Value.Field("config"); config != nil && config.Value != nil {
		sections, err := config.Value.Elements()
		if err != nil {
			return move, fmt.Errorf("spec.config: %w", err)
		}
		var keep []*kyaml.Node
		for _, section := range sections {
			settings := section.Field("settings")
			if field(section, "section") != "webhook" || settings == nil || settings.Value == nil {
				keep = append(keep, section.YNode())
				continue
			}
			switch list := field(settings.Value, "ALLOWED_HOST_LIST"); list {
			case "":
			case legacy:
				if _, err := settings.Value.Pipe(kyaml.Clear("ALLOWED_HOST_LIST")); err != nil {
					return move, err
				}
				move.Removed, move.Changed = true, true
			default:
				move.Kept = list
			}
			if len(settings.Value.YNode().Content) == 0 {
				continue
			}
			keep = append(keep, section.YNode())
		}
		if len(keep) == 0 {
			if _, err := spec.Value.Pipe(kyaml.Clear("config")); err != nil {
				return move, err
			}
		} else {
			config.Value.YNode().Content = keep
		}
	}
	hosts, err := spec.Value.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "webhookHosts"))
	if err != nil {
		return move, fmt.Errorf("spec.webhookHosts: %w", err)
	}
	var have []string
	for _, n := range hosts.YNode().Content {
		have = append(have, n.Value)
	}
	if !slices.Contains(have, host) {
		if err := hosts.PipeE(kyaml.Append(kyaml.NewStringRNode(host).YNode())); err != nil {
			return move, err
		}
		move.Changed = true
	}
	return move, nil
}

// docSpans returns where each document of a multi-document YAML file is,
// as [start, end) offsets: the text between "---" lines, without them.
func docSpans(b []byte) [][2]int {
	var spans [][2]int
	start := 0
	for _, sep := range docSeparator.FindAllIndex(b, -1) {
		spans = append(spans, [2]int{start, sep[0]})
		start = sep[1]
	}
	return append(spans, [2]int{start, len(b)})
}

var docSeparator = regexp.MustCompile(`(?m)^---[ \t]*$`)

// onlyComments reports whether doc, a YAML document, has nothing but
// comments and blank lines.
func onlyComments(doc []byte) bool {
	for _, line := range strings.Split(string(doc), "\n") {
		if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "#") {
			return false
		}
	}
	return true
}

func allow(rn *kyaml.RNode, want Allowed) (Allowed, error) {
	var added Allowed
	kinds, err := rn.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "spec", "clusterResourceWhitelist"))
	if err != nil {
		return added, err
	}
	// Argo CD matches the whitelist's groups and kinds as globs.
	var have []GroupKind
	for _, e := range kinds.Content() {
		el := kyaml.NewRNode(e)
		have = append(have, GroupKind{Group: field(el, "group"), Kind: field(el, "kind")})
	}
	whitelisted := func(gk GroupKind) bool {
		for _, h := range have {
			if globMatch(h.Group, gk.Group) && globMatch(h.Kind, gk.Kind) {
				return true
			}
		}
		return false
	}
	for _, gk := range want.Kinds {
		if whitelisted(gk) {
			continue
		}
		have = append(have, gk)
		el, err := orderedMap("group", gk.Group, "kind", gk.Kind)
		if err != nil {
			return added, err
		}
		if err := appendBlock(kinds, el); err != nil {
			return added, err
		}
		added.Kinds = append(added.Kinds, gk)
	}
	dests, err := rn.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "spec", "destinations"))
	if err != nil {
		return added, err
	}
	// Only the in-cluster destinations cover the namespaces pivot's
	// charts go in, and Argo CD matches their namespaces as globs.
	var patterns []string
	for _, e := range dests.Content() {
		el := kyaml.NewRNode(e)
		if !inCluster(field(el, "server"), field(el, "name")) {
			continue
		}
		patterns = append(patterns, field(el, "namespace"))
	}
	covered := func(ns string) bool {
		for _, p := range patterns {
			if globMatch(p, ns) {
				return true
			}
		}
		return false
	}
	for _, ns := range want.Namespaces {
		if covered(ns) {
			continue
		}
		patterns = append(patterns, ns)
		el, err := orderedMap("namespace", ns, "server", inClusterServer)
		if err != nil {
			return added, err
		}
		if err := appendBlock(dests, el); err != nil {
			return added, err
		}
		added.Namespaces = append(added.Namespaces, ns)
	}
	return added, nil
}

// appendBlock appends el to the sequence list, in block style: a list
// that was empty is parsed as "[]", in flow style, which would put what's
// appended on one line.
func appendBlock(list, el *kyaml.RNode) error {
	list.YNode().Style = 0
	return list.PipeE(kyaml.Append(el.YNode()))
}

// globMatch reports whether s matches the AppProject glob pattern; a
// malformed pattern matches nothing.
func globMatch(pattern, s string) bool {
	ok, err := path.Match(pattern, s)
	return err == nil && ok
}

// inClusterServer is the server Argo CD names its own cluster by.
const inClusterServer = "https://kubernetes.default.svc"

// inCluster reports whether an AppProject destination, by its server or
// name, is Argo CD's own cluster.
func inCluster(server, name string) bool {
	return server == inClusterServer || server == "*" || server == "" && (name == "in-cluster" || name == "*")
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
	for _, d := range docSeparator.Split(string(b), -1) {
		if strings.TrimSpace(d) != "" {
			docs = append(docs, strings.TrimLeft(d, "\n"))
		}
	}
	return docs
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

// readmeTableHeader starts the version table of the infra repo's README.
const readmeTableHeader = "| Component | Version |\n|---|---|\n"

// SetPivotRelease records tag, a pivot release, as the one the infra repo
// was last bootstrapped or upgraded with: it sets the README's pivot row, or
// adds it at the top of the version table if a repo from an earlier pivot,
// or from a build that wasn't a release, has none. It reports whether the
// README has a version table to put it in.
func SetPivotRelease(readme []byte, tag string) ([]byte, bool) {
	if out, ok := SetReadmeVersion(readme, PivotRepo, tag); ok {
		return out, true
	}
	i := bytes.Index(readme, []byte(readmeTableHeader))
	if i < 0 {
		return readme, false
	}
	end := i + len(readmeTableHeader)
	out := append([]byte{}, readme[:end]...)
	out = append(out, PivotRow(tag)...)
	return append(out, readme[end:]...), true
}

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// repoForge is the Forge an infra repo holds, and the file it's in.
type repoForge struct {
	// file is the Forge's file in the repo, such as forgejo/forgejo.yaml,
	// and data what it holds: the Forge and the objects that go with it.
	file string
	data []byte
	// forge is the Forge itself.
	forge *unstructured.Unstructured
}

// findRepoForge finds the Forge in the infra repo. pivot run commits it to
// a directory named after it: forgejo/ or gitea/ now, and gitea/
// whichever forge ran before, so it's in one of those. It's an error if
// neither is there, or both are, or the file doesn't hold one Forge.
func findRepoForge(repo *git.Spool) (repoForge, error) {
	var found []repoForge
	var tried []string
	for _, f := range kubernetes.Forges {
		file := kubernetes.ForgeFile(f.Name())
		tried = append(tried, file)
		data, err := repo.ReadFile(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return repoForge{}, err
		}
		found = append(found, repoForge{file: file, data: data})
	}
	switch len(found) {
	case 0:
		return repoForge{}, fmt.Errorf("the infra repo has no %s, so it holds no Forge; is it one pivot run made?",
			strings.Join(tried, " or "))
	case 1:
	default:
		files := make([]string, 0, len(found))
		for _, f := range found {
			files = append(files, f.file)
		}
		return repoForge{}, fmt.Errorf("the infra repo has both %s, so pivot can't tell which is its Forge; "+
			"remove the one that isn't", strings.Join(files, " and "))
	}
	rf := found[0]
	if rf.file == kubernetes.ForgeFile(kubernetes.Hagane.Name()) {
		return repoForge{}, fmt.Errorf("the infra repo's forge is a Hagane (%s), which this command doesn't work "+
			"with yet; see docs/design/hagane.md", rf.file)
	}
	objs, err := manifestObjects(rf.data)
	if err != nil {
		return repoForge{}, fmt.Errorf("%s: %w", rf.file, err)
	}
	for i := range objs {
		if objs[i].GetKind() != kindForge {
			continue
		}
		if rf.forge != nil {
			return repoForge{}, fmt.Errorf("%s has more than one Forge", rf.file)
		}
		rf.forge = &objs[i]
	}
	if rf.forge == nil {
		return repoForge{}, fmt.Errorf("%s has no Forge", rf.file)
	}
	return rf, nil
}

// kindForge is forge-operator's kind for a forge.
const kindForge = "Forge"

// manifestObjects decodes every object in a multi-document YAML file,
// skipping empty documents.
func manifestObjects(data []byte) ([]unstructured.Unstructured, error) {
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var out []unstructured.Unstructured
	for {
		o := unstructured.Unstructured{}
		err := dec.Decode(&o.Object)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if len(o.Object) > 0 {
			out = append(out, o)
		}
	}
}

package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/chart"
)

// The first commit has AGENTS.md, and CLAUDE.md and GEMINI.md, which
// import it, beside the README.
func TestCreateRepoAgentFiles(t *testing.T) {
	dir := t.TempDir()
	s, err := CreateRepo(context.Background(), zap.NewNop().Sugar(), dir, DefaultVersions)
	if err != nil {
		t.Fatal(err)
	}
	head, err := s.Repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if c.NumParents() != 0 {
		t.Errorf("the agent files aren't in the first commit")
	}
	for name, want := range map[string]string{
		AgentsFile: "# AGENTS.md",
		ClaudeFile: "\n@AGENTS.md\n",
		GeminiFile: "\n@./AGENTS.md\n",
		readmeFile: "Bootstrapped by pivot",
	} {
		f, err := c.File(name)
		if err != nil {
			t.Errorf("%s isn't committed: %v", name, err)
			continue
		}
		committed, err := f.Contents()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(committed, want) {
			t.Errorf("%s has no %q:\n%s", name, want, committed)
		}
		onDisk, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(onDisk) != committed {
			t.Errorf("%s on disk differs from the commit: %v", name, err)
		}
	}
	if err := s.Clean(); err != nil {
		t.Errorf("fresh repo: %v", err)
	}
}

// The README and AGENTS.md both link pivot's documentation.
func TestDocsLinked(t *testing.T) {
	if !strings.Contains(string(agentsMD), "]("+DocsURL+")") {
		t.Errorf("AGENTS.md doesn't link %s", DocsURL)
	}
	s, err := CreateRepo(context.Background(), zap.NewNop().Sugar(), t.TempDir(), DefaultVersions)
	if err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile(filepath.Join(s.Path, readmeFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "]("+DocsURL+")") || !strings.Contains(string(readme), "| Component | Version |") {
		t.Errorf("README.md doesn't link %s, or lost its versions:\n%s", DocsURL, readme)
	}
}

// AGENTS.md names the comment pivot puts above the settings it generates,
// as ValuesWith writes it.
func TestAgentsNamesSettingsComment(t *testing.T) {
	comment := strings.TrimSuffix(strings.TrimPrefix(chart.SettingsComment, "# "), "\n")
	if !strings.Contains(string(agentsMD), "`# "+comment+"`") {
		t.Errorf("AGENTS.md doesn't quote the settings comment %q", chart.SettingsComment)
	}
}

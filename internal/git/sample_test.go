package git

import (
	"strings"
	"testing"
)

const packagerOrg = `apiVersion: hyperspike.io/v1
kind: Org
metadata:
  name: infra
spec:
  teams:
  - name: packagers
    permission: read
    includeAllRepos: false
    unitsMap:
      repo.packages: write
    members:
    - shop-ci
`

// A second sample's bot joins the packagers; one that's there already
// changes nothing.
func TestAddPackagerExistingTeam(t *testing.T) {
	out, err := AddPackager([]byte(packagerOrg), "f.yaml", "infra", "packagers", "blog-ci")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "    - shop-ci\n    - blog-ci\n") || strings.Count(string(out), "name: packagers") != 1 {
		t.Errorf("got:\n%s", out)
	}
	same, err := AddPackager(out, "f.yaml", "infra", "packagers", "blog-ci")
	if err != nil || string(same) != string(out) {
		t.Errorf("adding blog-ci again changed it (%v):\n%s", err, same)
	}
}

// A team of the same name with access to the org's repos isn't one to put
// a bot in.
func TestAddPackagerRefusesBroadTeam(t *testing.T) {
	for _, broad := range []string{
		strings.Replace(packagerOrg, "includeAllRepos: false", "includeAllRepos: true", 1),
		strings.Replace(packagerOrg, "permission: read", "permission: write", 1),
	} {
		if _, err := AddPackager([]byte(broad), "f.yaml", "infra", "packagers", "blog-ci"); err == nil {
			t.Errorf("added to:\n%s", broad)
		}
	}
	if _, err := AddPackager([]byte(packagerOrg), "f.yaml", "other", "packagers", "blog-ci"); err == nil {
		t.Error("no error for a missing Org")
	}
}

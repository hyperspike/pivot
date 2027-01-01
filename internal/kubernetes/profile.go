package kubernetes

import (
	"fmt"
	"strings"
)

// Profile is how much of each component pivot run runs: --profile.
type Profile string

const (
	// ProfileCutdown is for a small cluster, such as single-node k3s: the
	// forge's Postgres has no replica, and Argo CD runs without Dex,
	// which pivot doesn't use (Argo CD signs people in through the forge
	// itself), or the notifications controller unless --notify needs it.
	ProfileCutdown Profile = "cutdown"
	// ProfileStandard is what pivot run installed before ProfileCutdown
	// became the default.
	ProfileStandard Profile = "standard"
	// ProfileHA runs two of each Argo CD component that can share the
	// work, with PodDisruptionBudgets, Argo CD's cache with Sentinel and
	// HAProxy (see ArgoRedisValkey), and a Valkey for the forge's cache,
	// sessions and queue. The forge itself is one pod, whatever
	// the profile: forge-operator runs Gitea and Forgejo as one replica.
	ProfileHA Profile = "ha"
)

// DefaultProfile is --profile's default: ProfileCutdown, since pivot uses
// neither Dex nor, without --notify, the notifications controller, and a
// database replica only matters to a cluster that keeps its nodes.
const DefaultProfile = ProfileCutdown

// Profiles are the profiles there are, in the order --profile lists them.
var Profiles = []Profile{ProfileCutdown, ProfileStandard, ProfileHA}

// ParseProfile parses --profile. Empty is DefaultProfile.
func ParseProfile(s string) (Profile, error) {
	if s == "" {
		return DefaultProfile, nil
	}
	for _, p := range Profiles {
		if Profile(strings.ToLower(s)) == p {
			return p, nil
		}
	}
	names := make([]string, len(Profiles))
	for i, p := range Profiles {
		names[i] = string(p)
	}
	return "", fmt.Errorf("unknown profile %q: use %s", s, strings.Join(names, ", "))
}

// ForgeValkey reports whether the Forge runs a Valkey for its cache,
// sessions and queue: with ProfileHA, or if --valkey asks for one.
func (p Profile) ForgeValkey(asked bool) bool {
	return asked || p == ProfileHA
}

// postgresInstances is the number of instances of the forge's Postgres,
// or 0 to leave forge-operator's default, a primary and a replica.
func (p Profile) postgresInstances() int64 {
	if p == ProfileCutdown {
		return 1
	}
	return 0
}

// haganeCellRouters is the gitdb routers a Hagane runs, or 0 to leave
// them unset. ProfileCutdown leaves them, so forge-operator (v0.14.0 and
// later) makes the install one pod: serve, gitdb's node, router and
// reconciler, and distribution for the charts, beside its Postgres. The
// other profiles ask for the cell's two, which makes the install a cell,
// as before: one pod can't yet grow into one.
func (p Profile) haganeCellRouters() int64 {
	if p == ProfileStandard || p == ProfileHA {
		return 2
	}
	return 0
}

// enabledKey turns a component of a chart on or off.
const enabledKey = "enabled"

// haReplicas is how many pods ProfileHA runs of each Argo CD component
// that can share its work.
const haReplicas = 2

// haComponents are the Argo CD chart's components that ProfileHA runs
// haReplicas of. The application controller isn't one: more replicas
// shard it by cluster, which only spreads the load, and a shard's clusters
// wait for its pod to come back.
var haComponents = []string{SERVER, "repoServer", "applicationSet"}

// argoValues adds p's settings to values, the Argo CD chart's values pivot
// generates. notify is whether --notify needs the notifications controller.
func (p Profile) argoValues(values map[string]interface{}, notify bool) {
	switch p {
	case ProfileCutdown:
		values["dex"] = map[string]interface{}{enabledKey: false}
		if !notify {
			values["notifications"] = map[string]interface{}{enabledKey: false}
		}
	case ProfileHA:
		for _, c := range haComponents {
			m, _ := values[c].(map[string]interface{})
			if m == nil {
				m = map[string]interface{}{}
				values[c] = m
			}
			m["replicas"] = haReplicas
			m["pdb"] = map[string]interface{}{enabledKey: true, "minAvailable": 1}
		}
	}
}

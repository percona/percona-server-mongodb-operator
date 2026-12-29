package membergroup

import (
	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

// Set is the ordered, validated set of groups for one replica set.
type Set struct {
	implicit    bool
	rsName      string
	groups      []Group
	byName      map[string]int
	byComponent map[string]int
}

func (s *Set) ImplicitVotes() bool { return s.implicit }

func (s *Set) ReplsetName() string { return s.rsName }

func (s *Set) Len() int { return len(s.groups) }

func (s *Set) All() []Group { return s.groups }

func (s *Set) StatefulSetNames() []string {
	names := make([]string, 0, len(s.groups))
	for i := range s.groups {
		names = append(names, s.groups[i].STSName)
	}
	return names
}

// DataBearingStatefulSetNames returns the StatefulSet names of the groups
// that hold data, which are the only ones with PVCs.
func (s *Set) DataBearingStatefulSetNames() []string {
	var names []string
	for _, g := range s.DataBearing() {
		names = append(names, g.STSName)
	}
	return names
}

func (s *Set) ByName(name string) (Group, bool) {
	i, ok := s.byName[name]
	if !ok {
		return Group{}, false
	}
	return s.groups[i], true
}

func (s *Set) ByComponent(component string) (Group, bool) {
	i, ok := s.byComponent[component]
	if !ok {
		return Group{}, false
	}
	return s.groups[i], true
}

func (s *Set) ByLabels(ls map[string]string) (Group, bool) {
	return s.ByComponent(ls[naming.LabelKubernetesComponent])
}

func (s *Set) DataBearing() []Group {
	return s.filter((*Group).DataBearing)
}

// PrimaryEligible returns the groups whose configuration permits an election
// and that have at least one member.
// To be used only as a filter.
func (s *Set) PrimaryEligible() []Group {
	return s.filter(func(g *Group) bool { return g.Replicas > 0 && g.PrimaryEligible() })
}

func (s *Set) MemberCount() int32 {
	return s.count(func(*Group) bool { return true })
}

// DataBearingMemberCount counts the members that hold data, voting or not.
func (s *Set) DataBearingMemberCount() int32 {
	return s.count((*Group).DataBearing)
}

func (s *Set) VoterCount() int32 {
	return s.count(func(g *Group) bool { return g.Member.Votes > 0 })
}

// PrimaryEligibleMemberCount counts the members whose configuration permits
// an election.
func (s *Set) PrimaryEligibleMemberCount() int32 {
	return s.count((*Group).PrimaryEligible)
}

func (s *Set) DataBearingVoterCount() int32 {
	return s.count(func(g *Group) bool { return g.DataBearing() && g.Member.Votes > 0 })
}

func (s *Set) ArbiterMemberCount() int32 {
	return s.count(func(g *Group) bool { return g.Member.ArbiterOnly })
}

func (s *Set) nonVotingMemberCount() int32 {
	return s.count(func(g *Group) bool { return g.DataBearing() && g.Member.Votes == 0 })
}

func (s *Set) filter(keep func(*Group) bool) []Group {
	var out []Group
	for i := range s.groups {
		if keep(&s.groups[i]) {
			out = append(out, s.groups[i])
		}
	}
	return out
}

func (s *Set) count(match func(*Group) bool) int32 {
	var n int32
	for i := range s.groups {
		if match(&s.groups[i]) {
			n += s.groups[i].Replicas
		}
	}
	return n
}

func (s *Set) IsPSA() bool {
	if s.implicit {
		mongod, ok := s.ByName(api.ReservedGroupMongod)
		if !ok || mongod.Replicas != 2 {
			return false
		}
		arbiter, ok := s.ByName(api.ReservedGroupArbiter)
		if !ok || arbiter.Replicas != 1 {
			return false
		}
		_, hasNonVoting := s.ByName(api.ReservedGroupNonVoting)
		return !hasNonVoting
	}

	return s.DataBearingVoterCount() == 2 &&
		s.ArbiterMemberCount() == 1 &&
		s.nonVotingMemberCount() == 0
}

package membergroup

import (
	"slices"
	"strings"

	"github.com/pkg/errors"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

// Resolve maps a defaulted (cr, rs) pair to its member groups.
func Resolve(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) (*Set, error) {
	if cr == nil {
		return nil, errors.New("resolve member groups: cr is nil")
	}
	if rs == nil {
		return nil, errors.New("resolve member groups: replset spec is nil")
	}

	set := &Set{rsName: rs.Name, implicit: rs.UseImplicitVotePolicy()}

	var instances []api.InstanceSpec
	if rs.InstanceMode() {
		// Sorted by name so that reordering the list cannot change iteration
		// order, member IDs or rollout sequence.
		instances = slices.SortedFunc(slices.Values(rs.Instances), func(a, b api.InstanceSpec) int {
			return strings.Compare(a.Name, b.Name)
		})
	} else {
		instances = legacyInstances(rs)
	}

	set.groups = make([]Group, 0, len(instances))
	set.byName = make(map[string]int, len(instances))
	set.byComponent = make(map[string]int, len(instances))
	for i := range instances {
		g := newGroup(cr, rs, &instances[i])
		if _, dup := set.byName[g.Name]; dup {
			return nil, errors.Errorf("replset %s: duplicate group name %q", rs.Name, g.Name)
		}
		if _, dup := set.byComponent[g.Component]; dup {
			return nil, errors.Errorf("replset %s: duplicate component label %q", rs.Name, g.Component)
		}
		set.byName[g.Name] = len(set.groups)
		set.byComponent[g.Component] = len(set.groups)
		set.groups = append(set.groups, g)
	}

	return set, nil
}

func newGroup(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, inst *api.InstanceSpec) Group {
	g := Group{
		Name:                     inst.Name,
		Replset:                  rs.Name,
		Component:                naming.GroupComponent(rs, inst.Name),
		STSName:                  naming.GroupStatefulSetName(cr, rs, inst.Name),
		ConfigName:               naming.GroupConfigMapName(cr, rs, inst.Name),
		Labels:                   naming.GroupLabels(cr, rs, inst.Name),
		Replicas:                 inst.Replicas,
		MultiAZ:                  *inst.MultiAZ.DeepCopy(),
		Configuration:            inst.Configuration,
		LivenessProbe:            inst.LivenessProbe.DeepCopy(),
		ReadinessProbe:           inst.ReadinessProbe.DeepCopy(),
		StartupProbe:             inst.StartupProbe.DeepCopy(),
		PodSecurityContext:       inst.PodSecurityContext.DeepCopy(),
		ContainerSecurityContext: inst.ContainerSecurityContext.DeepCopy(),
		Env:                      slices.Clone(inst.Env),
		EnvFrom:                  slices.Clone(inst.EnvFrom),
		Member:                   inst.ResolveMember(),
	}
	g.ContainerName = naming.GroupContainerName(inst.Name, g.Member.ArbiterOnly)

	if g.DataBearing() {
		g.VolumeSpec = inst.VolumeSpec.DeepCopy()
		g.VPA = inst.VPA.DeepCopy()
		g.LogStorage = api.LogPVC(cr, inst.LogStorage).DeepCopy()
		g.JournalStorage = api.JournalPVC(cr, inst.JournalStorage).DeepCopy()
	}

	return g
}

func legacyInstances(rs *api.ReplsetSpec) []api.InstanceSpec {
	mongod := api.InstanceSpec{
		MultiAZ:                  rs.MultiAZ,
		Name:                     api.ReservedGroupMongod,
		Replicas:                 rs.GetMongodSize(),
		VolumeSpec:               rs.VolumeSpec,
		Configuration:            rs.Configuration,
		ReadinessProbe:           rs.ReadinessProbe,
		LivenessProbe:            rs.LivenessProbe,
		StartupProbe:             rs.StartupProbe,
		PodSecurityContext:       rs.PodSecurityContext,
		ContainerSecurityContext: rs.ContainerSecurityContext,
		Env:                      rs.Env,
		EnvFrom:                  rs.EnvFrom,
		JournalStorage:           rs.JournalStorage,
		LogStorage:               rs.LogStorage,
		VPA:                      rs.VPA,
	}
	instances := []api.InstanceSpec{mongod}

	if rs.Arbiter.Enabled {
		arbiter := mongod
		arbiter.Name = api.ReservedGroupArbiter
		arbiter.Replicas = rs.Arbiter.Size
		arbiter.MultiAZ = rs.Arbiter.MultiAZ
		instances = append(instances, arbiter)
	}

	if nv := rs.NonVoting; nv.Enabled {
		instances = append(instances, api.InstanceSpec{
			MultiAZ:                  nv.MultiAZ,
			Name:                     api.ReservedGroupNonVoting,
			Replicas:                 nv.Size,
			VolumeSpec:               nv.VolumeSpec,
			Configuration:            nv.Configuration,
			ReadinessProbe:           nv.ReadinessProbe,
			LivenessProbe:            nv.LivenessProbe,
			StartupProbe:             nv.StartupProbe,
			PodSecurityContext:       nv.PodSecurityContext,
			ContainerSecurityContext: nv.ContainerSecurityContext,
			Env:                      rs.Env,
			EnvFrom:                  rs.EnvFrom,
			JournalStorage:           nv.JournalStorage,
			LogStorage:               nv.LogStorage,
			VPA:                      nv.VPA,
		})
	}

	if h := rs.Hidden; h.Enabled {
		instances = append(instances, api.InstanceSpec{
			MultiAZ:                  h.MultiAZ,
			Name:                     api.ReservedGroupHidden,
			Replicas:                 h.Size,
			VolumeSpec:               h.VolumeSpec,
			Configuration:            h.Configuration,
			ReadinessProbe:           h.ReadinessProbe,
			LivenessProbe:            h.LivenessProbe,
			StartupProbe:             h.StartupProbe,
			PodSecurityContext:       h.PodSecurityContext,
			ContainerSecurityContext: h.ContainerSecurityContext,
			Env:                      rs.Env,
			EnvFrom:                  rs.EnvFrom,
			JournalStorage:           h.JournalStorage,
			LogStorage:               h.LogStorage,
			VPA:                      h.VPA,
		})
	}

	return instances
}

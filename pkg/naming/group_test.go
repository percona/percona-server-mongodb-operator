package naming_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

func TestGroupIdentity(t *testing.T) {
	cr := &api.PerconaServerMongoDB{Name: "cluster1", Namespace: "psmdb"}
	legacy := &api.ReplsetSpec{Name: "rs0"}

	tests := map[string]struct {
		rs          *api.ReplsetSpec
		group       string
		arbiterOnly bool

		wantSTS       string
		wantComponent string
		wantContainer string
		wantConfigMap string
		wantPod       string
	}{
		"mongod keeps the bare replset name": {
			rs: legacy, group: api.ReservedGroupMongod,
			wantSTS: "cluster1-rs0", wantComponent: "mongod", wantContainer: "mongod",
			wantConfigMap: "cluster1-rs0-mongod", wantPod: "cluster1-rs0-1",
		},
		"nonVoting uses the short alias": {
			rs: legacy, group: api.ReservedGroupNonVoting,
			wantSTS: "cluster1-rs0-nv", wantComponent: "nonVoting", wantContainer: "mongod-nv",
			wantConfigMap: "cluster1-rs0-nv", wantPod: "cluster1-rs0-nv-1",
		},
		"hidden": {
			rs: legacy, group: api.ReservedGroupHidden,
			wantSTS: "cluster1-rs0-hidden", wantComponent: "hidden", wantContainer: "mongod-hidden",
			wantConfigMap: "cluster1-rs0-hidden", wantPod: "cluster1-rs0-hidden-1",
		},
		"legacy arbiter shares the mongod config map": {
			rs: legacy, group: api.ReservedGroupArbiter,
			wantSTS: "cluster1-rs0-arbiter", wantComponent: "arbiter", wantContainer: "mongod-arbiter",
			wantConfigMap: "cluster1-rs0-mongod", wantPod: "cluster1-rs0-arbiter-1",
		},
		"instances arbiter beside mongod shares the mongod config map": {
			rs: &api.ReplsetSpec{Name: "rs0", Instances: []api.InstanceSpec{
				{Name: api.ReservedGroupMongod}, {Name: api.ReservedGroupArbiter},
			}},
			group:   api.ReservedGroupArbiter,
			wantSTS: "cluster1-rs0-arbiter", wantComponent: "arbiter", wantContainer: "mongod-arbiter",
			wantConfigMap: "cluster1-rs0-mongod", wantPod: "cluster1-rs0-arbiter-1",
		},
		"instances arbiter without mongod gets its own config map": {
			rs: &api.ReplsetSpec{Name: "rs0", Instances: []api.InstanceSpec{
				{Name: "hot"}, {Name: api.ReservedGroupArbiter},
			}},
			group:   api.ReservedGroupArbiter,
			wantSTS: "cluster1-rs0-arbiter", wantComponent: "arbiter", wantContainer: "mongod-arbiter",
			wantConfigMap: "cluster1-rs0-arbiter", wantPod: "cluster1-rs0-arbiter-1",
		},
		"custom group": {
			rs: legacy, group: "hot",
			wantSTS: "cluster1-rs0-hot", wantComponent: "hot", wantContainer: "mongod",
			wantConfigMap: "cluster1-rs0-hot", wantPod: "cluster1-rs0-hot-1",
		},
		"custom arbiter-only group stays out of the mongod container": {
			rs: legacy, group: "arb", arbiterOnly: true,
			wantSTS: "cluster1-rs0-arb", wantComponent: "arb", wantContainer: "mongod-arbiter",
			wantConfigMap: "cluster1-rs0-arb", wantPod: "cluster1-rs0-arb-1",
		},
		"custom group nv collides with nonVoting": {
			rs: legacy, group: "nv",
			wantSTS: "cluster1-rs0-nv", wantComponent: "nv", wantContainer: "mongod",
			wantConfigMap: "cluster1-rs0-nv", wantPod: "cluster1-rs0-nv-1",
		},
		"config server mongod": {
			rs:      &api.ReplsetSpec{Name: api.ConfigReplSetName, ClusterRole: api.ClusterRoleConfigSvr},
			group:   api.ReservedGroupMongod,
			wantSTS: "cluster1-cfg", wantComponent: "cfg", wantContainer: "mongod",
			wantConfigMap: "cluster1-cfg-mongod", wantPod: "cluster1-cfg-1",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.wantSTS, naming.GroupStatefulSetName(cr, tt.rs, tt.group))
			assert.Equal(t, tt.wantComponent, naming.GroupComponent(tt.rs, tt.group))
			assert.Equal(t, tt.wantContainer, naming.GroupContainerName(tt.group, tt.arbiterOnly))
			assert.Equal(t, tt.wantConfigMap, naming.GroupConfigMapName(cr, tt.rs, tt.group))
			assert.Equal(t, tt.wantPod, naming.GroupPodName(cr, tt.rs, tt.group, 1))

			ls := naming.GroupLabels(cr, tt.rs, tt.group)
			assert.Equal(t, tt.wantComponent, ls[naming.LabelKubernetesComponent])
			assert.Equal(t, tt.rs.Name, ls[naming.LabelKubernetesReplset])
			assert.Equal(t, cr.Name, ls[naming.LabelKubernetesInstance])
		})
	}
}

func TestLegacyStatefulSetNames(t *testing.T) {
	cr := &api.PerconaServerMongoDB{Name: "cluster1"}
	rs := &api.ReplsetSpec{Name: "rs0"}

	tests := map[string]struct {
		got  string
		want string
	}{
		"mongod":    {naming.MongodStatefulSetName(cr, rs), "cluster1-rs0"},
		"nonVoting": {naming.NonVotingStatefulSetName(cr, rs), "cluster1-rs0-nv"},
		"hidden":    {naming.HiddenStatefulSetName(cr, rs), "cluster1-rs0-hidden"},
		"arbiter":   {naming.ArbiterStatefulSetName(cr, rs), "cluster1-rs0-arbiter"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.got)
		})
	}
}

func TestGroupVPAStatusKey(t *testing.T) {
	cr := &api.PerconaServerMongoDB{Name: "cluster1"}

	tests := map[string]struct {
		sts  string
		want string
	}{
		"mongod matches the legacy key":    {"cluster1-rs0", naming.VPAStatusKey("rs0", naming.ComponentMongod)},
		"nonVoting matches the legacy key": {"cluster1-rs0-nv", naming.VPAStatusKey("rs0", naming.ComponentNonVoting)},
		"hidden matches the legacy key":    {"cluster1-rs0-hidden", naming.VPAStatusKey("rs0", naming.ComponentHidden)},
		"custom group":                     {"cluster1-rs0-hot", "rs0-hot"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, naming.GroupVPAStatusKey(cr, tt.sts))
		})
	}
}

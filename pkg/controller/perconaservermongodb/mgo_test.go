package perconaservermongodb

import (
	"context"
	"encoding/json"
	"net"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"

	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	mongoFake "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo/fake"
)

func TestMongoExpression(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		function string
		argument any
		expected string
	}{
		{
			name:     "replica set configuration",
			function: "rs.initiate",
			argument: map[string]any{
				"_id": "rs0",
				"members": []map[string]any{
					{"_id": 0, "host": "mongo-0:27017", "arbiterOnly": false},
				},
				"version": 1,
			},
			expected: `rs.initiate({"_id":"rs0","members":[{"_id":0,"arbiterOnly":false,"host":"mongo-0:27017"}],"version":1})`,
		},
		{
			name:     "user credentials with special characters",
			function: `db.getSiblingDB("admin").createUser`,
			argument: map[string]any{
				"user":  "user'Admin",
				"pwd":   "quote\"back\\slash\n\t$(false);`false`$HOME",
				"roles": []string{"userAdminAnyDatabase"},
			},
			expected: `db.getSiblingDB("admin").createUser({"pwd":"quote\"back\\slash\n\t$(false);` + "`false`" + `$HOME","roles":["userAdminAnyDatabase"],"user":"user'Admin"})`,
		},
		{
			name:     "string argument with special characters",
			function: "print",
			argument: `<>&"'\`,
			expected: `print("\u003c\u003e\u0026\"'\\")`,
		},
		{
			name:     "nil argument",
			function: "print",
			expected: "print(null)",
		},
		{
			name:     "empty document",
			function: "rs.initiate",
			argument: map[string]any{},
			expected: "rs.initiate({})",
		},
		{
			name:     "empty array",
			function: "print",
			argument: []string{},
			expected: "print([])",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			expression, err := mongoExpression(tt.function, tt.argument)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, expression)
		})
	}

	t.Run("unsupported argument", func(t *testing.T) {
		t.Parallel()

		expression, err := mongoExpression("rs.initiate", map[string]any{"unsupported": make(chan int)})
		require.ErrorContains(t, err, "marshal mongo expression argument")
		assert.Empty(t, expression)
		var unsupportedTypeErr *json.UnsupportedTypeError
		assert.ErrorAs(t, err, &unsupportedTypeErr)
	})
}

func TestCompareTags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		mongoTags    mongo.ReplsetTags
		selectorTags api.PrimaryPreferTagSelectorSpec
		expected     bool
	}{
		{
			name:         "empty tags",
			mongoTags:    mongo.ReplsetTags{},
			selectorTags: api.PrimaryPreferTagSelectorSpec{},
			expected:     false,
		},
		{
			name:         "selector with podName",
			mongoTags:    mongo.ReplsetTags{},
			selectorTags: api.PrimaryPreferTagSelectorSpec{"podName": "test"},
			expected:     false,
		},
		{
			name:         "match selector with podName",
			mongoTags:    mongo.ReplsetTags{"podName": "test"},
			selectorTags: api.PrimaryPreferTagSelectorSpec{"podName": "test"},
			expected:     true,
		},
		{
			name:         "match selector with podName and other tags",
			mongoTags:    mongo.ReplsetTags{"podName": "test", "other": "tag"},
			selectorTags: api.PrimaryPreferTagSelectorSpec{"podName": "test"},
			expected:     true,
		},
		{
			name:         "match two selectors with podName and other tags",
			mongoTags:    mongo.ReplsetTags{"podName": "test", "other": "tag"},
			selectorTags: api.PrimaryPreferTagSelectorSpec{"podName": "test", "other": "tag"},
			expected:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := compareTags(tt.mongoTags, tt.selectorTags); got != tt.expected {
				t.Errorf("compareTags() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestDefaultRWConcern(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		spec             *api.DefaultRWConcern
		wantReadConcern  string
		wantWriteConcern string
		wantWTimeout     int
	}{
		"nil spec falls back to majority": {
			spec:             nil,
			wantReadConcern:  mongo.DefaultReadConcern,
			wantWriteConcern: mongo.DefaultWriteConcern,
		},
		"empty fields fall back to majority": {
			spec:             &api.DefaultRWConcern{},
			wantReadConcern:  mongo.DefaultReadConcern,
			wantWriteConcern: mongo.DefaultWriteConcern,
		},
		"only read overridden": {
			spec:             &api.DefaultRWConcern{ReadConcern: "local"},
			wantReadConcern:  "local",
			wantWriteConcern: mongo.DefaultWriteConcern,
		},
		"only write w overridden": {
			spec:             &api.DefaultRWConcern{WriteConcern: &api.DefaultWriteConcernSpec{W: "1"}},
			wantReadConcern:  mongo.DefaultReadConcern,
			wantWriteConcern: "1",
		},
		"wtimeout overridden": {
			spec:             &api.DefaultRWConcern{WriteConcern: &api.DefaultWriteConcernSpec{W: "majority", WTimeout: 5000}},
			wantReadConcern:  mongo.DefaultReadConcern,
			wantWriteConcern: "majority",
			wantWTimeout:     5000,
		},
		"empty writeConcern struct keeps defaults": {
			spec:             &api.DefaultRWConcern{WriteConcern: &api.DefaultWriteConcernSpec{}},
			wantReadConcern:  mongo.DefaultReadConcern,
			wantWriteConcern: mongo.DefaultWriteConcern,
		},
		"all overridden": {
			spec: &api.DefaultRWConcern{
				ReadConcern:  "local",
				WriteConcern: &api.DefaultWriteConcernSpec{W: "1", WTimeout: 250},
			},
			wantReadConcern:  "local",
			wantWriteConcern: "1",
			wantWTimeout:     250,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{DefaultRWConcern: tt.spec},
			}
			gotRead, gotWrite, gotWTimeout := defaultRWConcern(cr)
			assert.Equal(t, tt.wantReadConcern, gotRead)
			assert.Equal(t, tt.wantWriteConcern, gotWrite)
			assert.Equal(t, tt.wantWTimeout, gotWTimeout)
		})
	}
}

// rwInstance builds an instance group for the write-concern table.
func rwInstance(name string, replicas int32, cfg *api.MemberConfigSpec) api.InstanceSpec {
	return api.InstanceSpec{Name: name, Replicas: replicas, RSConfig: cfg}
}

func TestShouldSetDefaultRWConcern(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		shardingEnabled bool
		arbiterEnabled  bool
		// instances replaces the legacy topology when set
		instances     []api.InstanceSpec
		externalNodes []*api.ExternalNode
		rwConcern     *api.DefaultRWConcern
		want          bool
	}{
		"PSS, no custom concern": {
			want: false,
		},
		"PSA, no custom concern": {
			arbiterEnabled: true,
			want:           true,
		},
		"PSS, custom concern": {
			rwConcern: &api.DefaultRWConcern{WriteConcern: &api.DefaultWriteConcernSpec{W: "1"}},
			want:      true,
		},
		"PSA, custom concern": {
			arbiterEnabled: true,
			rwConcern:      &api.DefaultRWConcern{WriteConcern: &api.DefaultWriteConcernSpec{W: "1"}},
			want:           true,
		},
		"external arbiter, no custom concern": {
			externalNodes: []*api.ExternalNode{{ArbiterOnly: true}},
			want:          true,
		},
		"external node without arbiter, no custom concern": {
			externalNodes: []*api.ExternalNode{{ArbiterOnly: false}},
			want:          false,
		},
		"external arbiter among data-bearing external nodes": {
			externalNodes: []*api.ExternalNode{{ArbiterOnly: false}, {ArbiterOnly: true}},
			want:          true,
		},
		"external arbiter, custom concern": {
			externalNodes: []*api.ExternalNode{{ArbiterOnly: true}},
			rwConcern:     &api.DefaultRWConcern{WriteConcern: &api.DefaultWriteConcernSpec{W: "1"}},
			want:          true,
		},
		"sharded, PSA": {
			shardingEnabled: true,
			arbiterEnabled:  true,
			want:            false,
		},
		"sharded, external arbiter": {
			shardingEnabled: true,
			externalNodes:   []*api.ExternalNode{{ArbiterOnly: true}},
			want:            false,
		},
		"sharded, custom concern": {
			shardingEnabled: true,
			rwConcern:       &api.DefaultRWConcern{WriteConcern: &api.DefaultWriteConcernSpec{W: "1"}},
			want:            false,
		},
		"instances with an arbiter group": {
			instances: []api.InstanceSpec{
				rwInstance("mongod", 2, nil),
				rwInstance("arb", 1, &api.MemberConfigSpec{
					ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}),
			},
			want: true,
		},
		"instances without an arbiter group": {
			instances: []api.InstanceSpec{rwInstance("hot", 3, nil)},
			want:      false,
		},
		"instances with a custom concern": {
			instances: []api.InstanceSpec{rwInstance("hot", 3, nil)},
			rwConcern: &api.DefaultRWConcern{WriteConcern: &api.DefaultWriteConcernSpec{W: "1"}},
			want:      true,
		},
		"sharded instances with an arbiter group": {
			shardingEnabled: true,
			instances: []api.InstanceSpec{
				rwInstance("mongod", 2, nil),
				rwInstance("arb", 1, &api.MemberConfigSpec{
					ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}),
			},
			want: false,
		},
		"a nil external node is skipped": {
			externalNodes: []*api.ExternalNode{nil, {ArbiterOnly: true}},
			want:          true,
		},
		"only a nil external node": {
			externalNodes: []*api.ExternalNode{nil},
			want:          false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					Sharding:         api.Sharding{Enabled: tc.shardingEnabled},
					DefaultRWConcern: tc.rwConcern,
				},
			}
			arbiter := api.Arbiter{Enabled: tc.arbiterEnabled}
			if tc.arbiterEnabled {
				arbiter.Size = 1
			}
			rs := &api.ReplsetSpec{
				Arbiter:       arbiter,
				ExternalNodes: tc.externalNodes,
			}
			if tc.instances != nil {
				rs = &api.ReplsetSpec{
					Instances:     tc.instances,
					ExternalNodes: tc.externalNodes,
				}
			}

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)

			assert.Equal(t, tc.want, shouldSetDefaultRWConcern(cr, set, rs))
		})
	}
}

func TestGetRoles(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		crVersion string
		role      api.SystemUserRole
		expected  []mongo.Role
	}{
		"RoleDatabaseAdmin": {
			role: api.RoleDatabaseAdmin,
			expected: []mongo.Role{
				{DB: "admin", Role: "readWriteAnyDatabase"},
				{DB: "admin", Role: "readAnyDatabase"},
				{DB: "admin", Role: "restore"},
				{DB: "admin", Role: "backup"},
				{DB: "admin", Role: "dbAdminAnyDatabase"},
				{DB: "admin", Role: string(api.RoleClusterMonitor)},
			},
		},
		"RoleClusterMonitor with version >= 1.20.0": {
			crVersion: "1.20.0",
			role:      api.RoleClusterMonitor,
			expected: []mongo.Role{
				{DB: "admin", Role: "explainRole"},
				{DB: "local", Role: "read"},
				{DB: "admin", Role: "directShardOperations"},
				{DB: "admin", Role: string(api.RoleClusterMonitor)},
			},
		},
		"RoleClusterMonitor with version < 1.20.0": {
			crVersion: "1.19.0",
			role:      api.RoleClusterMonitor,
			expected: []mongo.Role{
				{DB: "admin", Role: "explainRole"},
				{DB: "local", Role: "read"},
				{DB: "admin", Role: string(api.RoleClusterMonitor)},
			},
		},
		"RoleBackup": {
			role: api.RoleBackup,
			expected: []mongo.Role{
				{DB: "admin", Role: "readWrite"},
				{DB: "admin", Role: string(api.RoleClusterMonitor)},
				{DB: "admin", Role: "restore"},
				{DB: "admin", Role: "pbmAnyAction"},
				{DB: "admin", Role: string(api.RoleBackup)},
			},
		},
		"RoleClusterAdmin": {
			crVersion: "1.19.0",
			role:      api.RoleClusterAdmin,
			expected: []mongo.Role{
				{DB: "admin", Role: string(api.RoleClusterAdmin)},
			},
		},
		"RoleClusterAdmin with version >= 1.20.0": {
			crVersion: "1.20.0",
			role:      api.RoleClusterAdmin,
			expected: []mongo.Role{
				{DB: "admin", Role: "directShardOperations"},
				{DB: "admin", Role: string(api.RoleClusterAdmin)},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaServerMongoDB{Spec: api.PerconaServerMongoDBSpec{CRVersion: tt.crVersion}}
			actual := getRoles(cr, tt.role)
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestUpdateConfigMembersExternalNodeLimit(t *testing.T) {
	ctx := context.Background()
	cr := newTestCR()
	cr.Spec.ClusterServiceDNSMode = api.DNSModeInternal
	cr.Spec.ClusterServiceDNSSuffix = "svc.cluster.local"
	rs := cr.Spec.Replsets[0]
	rs.Size = new(int32(49))
	objects := fakePodsForRS(cr, rs)
	objects = append(objects, fakeStatefulset(cr, rs, rs.GetMongodSize(), "", naming.ComponentMongod))
	r := buildFakeClient(objects...)
	pods, err := psmdb.GetRSPods(ctx, r.client, cr, rs.Name)
	require.NoError(t, err)
	require.Len(t, pods.Items, 49)

	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)

	initialConfig := mongo.RSConfig{Version: 1}
	for i := range pods.Items {
		member, err := r.getConfigMemberForPod(ctx, cr, rs, set, i, &pods.Items[i])
		require.NoError(t, err)
		initialConfig.Members = append(initialConfig.Members, member)
	}
	initialConfig.Members.UpdateVotes(ctx, initialConfig.Members, false, "")
	externalNodes := []*api.ExternalNode{
		{Host: "external-0.example.com", Port: 27017},
		{Host: "external-1.example.com", Port: 27017},
	}

	tests := map[string]struct {
		externalNodes   int
		expectedMembers int
	}{
		"below limit": {externalNodes: 0, expectedMembers: 49},
		"at limit":    {externalNodes: 1, expectedMembers: 50},
		"above limit": {externalNodes: 2, expectedMembers: 50},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rs.ExternalNodes = externalNodes[:tc.externalNodes]
			cli := mongoFake.NewClientWithConfig(initialConfig)

			// AddNew adds one member per call; repeat to check the 51st stays excluded.
			for range 2 {
				_, _, _, err := r.updateConfigMembers(ctx, cli, cr, rs, set, pods.Items)
				require.NoError(t, err)
				config, err := cli.ReadConfig(ctx)
				require.NoError(t, err)

				var hosts []string
				for _, member := range config.Members {
					hosts = append(hosts, member.Host)
				}
				assert.Len(t, config.Members, tc.expectedMembers)
				if tc.externalNodes > 0 {
					assert.Contains(t, hosts, "external-0.example.com:27017")
				}
				assert.NotContains(t, hosts, "external-1.example.com:27017")
			}
		})
	}
}

// PVC resize and shrink delete the statefulset with orphaned pods. If the
// cache drops it mid-reconcile, the replset pods can no longer be listed;
// members must not be removed or lose their votes because of it.
func TestUpdateConfigMembersStatefulSetOrphanDeleted(t *testing.T) {
	ctx := t.Context()
	cr := newTestCR()
	cr.Spec.ClusterServiceDNSMode = api.DNSModeInternal
	cr.Spec.ClusterServiceDNSSuffix = "svc.cluster.local"
	rs := cr.Spec.Replsets[0]
	rs.Size = new(int32(3))
	pods := fakePodsForRS(cr, rs)

	withSts := buildFakeClient(append(pods, fakeStatefulset(cr, rs, rs.GetMongodSize(), "", naming.ComponentMongod))...)
	podList, err := psmdb.GetRSPods(ctx, withSts.client, cr, rs.Name)
	require.NoError(t, err)
	require.Len(t, podList.Items, 3)

	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)

	initialConfig := mongo.RSConfig{Version: 1}
	for i := range podList.Items {
		member, err := withSts.getConfigMemberForPod(ctx, cr, rs, set, i, &podList.Items[i])
		require.NoError(t, err)
		initialConfig.Members = append(initialConfig.Members, member)
	}
	initialConfig.Members.UpdateVotes(ctx, initialConfig.Members, false, "")

	r := buildFakeClient(pods...)
	noSts, err := psmdb.GetRSPods(ctx, r.client, cr, rs.Name)
	require.NoError(t, err)
	require.Empty(t, noSts.Items, "pods must not be listable without the statefulset")
	cli := mongoFake.NewClientWithConfig(initialConfig)

	_, _, _, err = r.updateConfigMembers(ctx, cli, cr, rs, set, podList.Items)
	require.NoError(t, err)

	config, err := cli.ReadConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, initialConfig.Members, config.Members)
}

func TestCompareRoles(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		x        []mongo.Role
		y        []mongo.Role
		expected bool
	}{
		"length is different": {
			x: []mongo.Role{
				{DB: "admin", Role: string(api.RoleClusterAdmin)},
			},
			y: []mongo.Role{
				{DB: "admin", Role: "directShardOperations"},
				{DB: "admin", Role: string(api.RoleClusterAdmin)},
			},
			expected: false,
		},
		"order is different": {
			x: []mongo.Role{
				{DB: "admin", Role: string(api.RoleClusterAdmin)},
				{DB: "admin", Role: "directShardOperations"},
			},
			y: []mongo.Role{
				{DB: "admin", Role: "directShardOperations"},
				{DB: "admin", Role: string(api.RoleClusterAdmin)},
			},
			expected: true,
		},
		"one role is different": {
			x: []mongo.Role{
				{DB: "admin", Role: "readWriteAnyDatabase"},
				{DB: "admin", Role: "readAnyDatabase"},
				{DB: "admin", Role: "restore"},
				{DB: "admin", Role: "backup"},
				{DB: "admin", Role: "dbAdminAnyDatabase"},
				{DB: "admin", Role: string(api.RoleClusterMonitor)},
			},
			y: []mongo.Role{
				{DB: "admin", Role: "readWriteAnyDatabase"},
				{DB: "admin", Role: "readAnyDatabase"},
				{DB: "admin", Role: "restore"},
				{DB: "admin", Role: "backup"},
				{DB: "admin", Role: "dbAdminAnyDatabase2"},
				{DB: "admin", Role: string(api.RoleClusterMonitor)},
			},
			expected: false,
		},
		"order is different across databases": {
			x: []mongo.Role{
				{DB: "admin", Role: "readWrite"},
				{DB: "local", Role: "backup"},
				{DB: "admin", Role: "clusterMonitor"},
				{DB: "config", Role: "read"},
			},
			y: []mongo.Role{
				{DB: "config", Role: "read"},
				{DB: "admin", Role: "clusterMonitor"},
				{DB: "local", Role: "backup"},
				{DB: "admin", Role: "readWrite"},
			},
			expected: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			actual := compareRoles(tt.x, tt.y)
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestLiveMembers(t *testing.T) {
	t.Parallel()

	managed := func(id int, host, podName string) mongo.ConfigMember {
		return mongo.ConfigMember{
			ID:   id,
			Host: host,
			Tags: mongo.ReplsetTags{"podName": podName},
		}
	}

	tests := []struct {
		name              string
		rsStatus          mongo.Status
		cnf               mongo.RSConfig
		rs                *api.ReplsetSpec
		expectedLive      int
		expectedRSMembers map[string]api.ReplsetMemberStatus
	}{
		{
			name: "primary secondary secondary all live",
			cnf: mongo.RSConfig{Members: mongo.ConfigMembers{
				managed(0, "rs0-0:27017", "rs0-0"),
				managed(1, "rs0-1:27017", "rs0-1"),
				managed(2, "rs0-2:27017", "rs0-2"),
			}},
			rsStatus: mongo.Status{Members: []*mongo.Member{
				{Id: 0, Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				{Id: 1, Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
				{Id: 2, Name: "rs0-2:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
			}},
			rs:           &api.ReplsetSpec{},
			expectedLive: 3,
			expectedRSMembers: map[string]api.ReplsetMemberStatus{
				"rs0-0": {Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				"rs0-1": {Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
				"rs0-2": {Name: "rs0-2:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
			},
		},
		{
			name: "non-live states are not counted",
			cnf: mongo.RSConfig{Members: mongo.ConfigMembers{
				managed(0, "rs0-0:27017", "rs0-0"),
				managed(1, "rs0-1:27017", "rs0-1"),
				managed(2, "rs0-2:27017", "rs0-2"),
			}},
			rsStatus: mongo.Status{Members: []*mongo.Member{
				{Id: 0, Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				{Id: 1, Name: "rs0-1:27017", State: mongo.MemberStateRecovering, StateStr: "RECOVERING"},
				{Id: 2, Name: "rs0-2:27017", State: mongo.MemberStateDown, StateStr: "(not reachable/healthy)"},
			}},
			rs:           &api.ReplsetSpec{},
			expectedLive: 1,
			expectedRSMembers: map[string]api.ReplsetMemberStatus{
				"rs0-0": {Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				"rs0-1": {Name: "rs0-1:27017", State: mongo.MemberStateRecovering, StateStr: "RECOVERING"},
				"rs0-2": {Name: "rs0-2:27017", State: mongo.MemberStateDown, StateStr: "(not reachable/healthy)"},
			},
		},
		{
			name: "in-cluster arbiter is counted",
			cnf: mongo.RSConfig{Members: mongo.ConfigMembers{
				managed(0, "rs0-0:27017", "rs0-0"),
				managed(1, "rs0-1:27017", "rs0-1"),
				{ID: 2, Host: "rs0-arbiter-0:27017", ArbiterOnly: true},
			}},
			rsStatus: mongo.Status{Members: []*mongo.Member{
				{Id: 0, Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				{Id: 1, Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
				{Id: 2, Name: "rs0-arbiter-0:27017", State: mongo.MemberStateArbiter, StateStr: "ARBITER"},
			}},
			rs:           &api.ReplsetSpec{},
			expectedLive: 3,
			expectedRSMembers: map[string]api.ReplsetMemberStatus{
				"rs0-0": {Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				"rs0-1": {Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
			},
		},
		{
			name: "external member is skipped",
			cnf: mongo.RSConfig{Members: mongo.ConfigMembers{
				managed(0, "rs0-0:27017", "rs0-0"),
				managed(1, "rs0-1:27017", "rs0-1"),
				{ID: 2, Host: "external.example.com:27017", Tags: mongo.ReplsetTags{"external": "true"}},
			}},
			rsStatus: mongo.Status{Members: []*mongo.Member{
				{Id: 0, Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				{Id: 1, Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
				{Id: 2, Name: "external.example.com:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
			}},
			rs:           &api.ReplsetSpec{},
			expectedLive: 2,
			expectedRSMembers: map[string]api.ReplsetMemberStatus{
				"rs0-0": {Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				"rs0-1": {Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
			},
		},
		{
			name: "external arbiter is skipped",
			cnf: mongo.RSConfig{Members: mongo.ConfigMembers{
				managed(0, "rs0-0:27017", "rs0-0"),
				managed(1, "rs0-1:27017", "rs0-1"),
				{ID: 2, Host: "arbiter.example.com:27017", ArbiterOnly: true},
			}},
			rsStatus: mongo.Status{Members: []*mongo.Member{
				{Id: 0, Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				{Id: 1, Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
				{Id: 2, Name: "arbiter.example.com:27017", State: mongo.MemberStateArbiter, StateStr: "ARBITER"},
			}},
			rs: &api.ReplsetSpec{
				ExternalNodes: []*api.ExternalNode{
					{Host: "arbiter.example.com", Port: 27017, ArbiterOnly: true},
				},
			},
			expectedLive: 2,
			expectedRSMembers: map[string]api.ReplsetMemberStatus{
				"rs0-0": {Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				"rs0-1": {Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
			},
		},
		{
			name: "non-arbiter external node does not skip in-cluster arbiter",
			cnf: mongo.RSConfig{Members: mongo.ConfigMembers{
				managed(0, "rs0-0:27017", "rs0-0"),
				managed(1, "rs0-1:27017", "rs0-1"),
				{ID: 2, Host: "rs0-arbiter-0:27017", ArbiterOnly: true},
			}},
			rsStatus: mongo.Status{Members: []*mongo.Member{
				{Id: 0, Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				{Id: 1, Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
				{Id: 2, Name: "rs0-arbiter-0:27017", State: mongo.MemberStateArbiter, StateStr: "ARBITER"},
			}},
			rs: &api.ReplsetSpec{
				ExternalNodes: []*api.ExternalNode{
					{Host: "data.example.com", Port: 27017, ArbiterOnly: false},
				},
			},
			expectedLive: 3,
			expectedRSMembers: map[string]api.ReplsetMemberStatus{
				"rs0-0": {Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				"rs0-1": {Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
			},
		},
		{
			name: "arbiter external node with port in host",
			cnf: mongo.RSConfig{Members: mongo.ConfigMembers{
				managed(0, "rs0-0:27017", "rs0-0"),
				managed(1, "rs0-1:27017", "rs0-1"),
				{ID: 2, Host: "arbiter.example.com:27017", ArbiterOnly: true},
			}},
			rsStatus: mongo.Status{Members: []*mongo.Member{
				{Id: 0, Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				{Id: 1, Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
				{Id: 2, Name: "arbiter.example.com:27017", State: mongo.MemberStateArbiter, StateStr: "ARBITER"},
			}},
			rs: &api.ReplsetSpec{
				ExternalNodes: []*api.ExternalNode{
					{Host: "arbiter.example.com:27017", Port: 27017, ArbiterOnly: true},
				},
			},
			expectedLive: 2,
			expectedRSMembers: map[string]api.ReplsetMemberStatus{
				"rs0-0": {Name: "rs0-0:27017", State: mongo.MemberStatePrimary, StateStr: "PRIMARY"},
				"rs0-1": {Name: "rs0-1:27017", State: mongo.MemberStateSecondary, StateStr: "SECONDARY"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsMembers := make(map[string]api.ReplsetMemberStatus)
			live := countLiveMembers(tt.rsStatus, tt.cnf, tt.rs, rsMembers)
			assert.Equal(t, tt.expectedLive, live)
			assert.Equal(t, tt.expectedRSMembers, rsMembers)
		})
	}
}

func TestIsUnsafePSA(t *testing.T) {
	t.Parallel()

	arbiter := func(name string, replicas int32) api.InstanceSpec {
		return api.InstanceSpec{Name: name, Replicas: replicas, RSConfig: &api.MemberConfigSpec{
			ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}}
	}
	data := func(name string, replicas int32) api.InstanceSpec {
		return api.InstanceSpec{Name: name, Replicas: replicas, VolumeSpec: memberVol(),
			RSConfig: &api.MemberConfigSpec{Votes: new(int32(1)), Priority: new(int32(2))}}
	}
	nonVoting := func(name string, replicas int32) api.InstanceSpec {
		return api.InstanceSpec{Name: name, Replicas: replicas, VolumeSpec: memberVol(),
			RSConfig: &api.MemberConfigSpec{Votes: new(int32(0)), Priority: new(int32(0))}}
	}

	for _, tt := range []struct {
		name      string
		legacy    func(*api.PerconaServerMongoDB)
		instances []api.InstanceSpec
		unsafe    bool
		want      bool
	}{
		{
			name: "legacy PSA",
			legacy: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Size = new(int32(2))
				cr.Spec.Replsets[0].Arbiter = api.Arbiter{Enabled: true, Size: 1}
			},
			unsafe: true, want: true,
		},
		{
			name: "the same topology without the unsafe flag",
			legacy: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Size = new(int32(2))
				cr.Spec.Replsets[0].Arbiter = api.Arbiter{Enabled: true, Size: 1}
			},
			unsafe: false, want: false,
		},
		{
			name: "three data members and an arbiter is not a PSA",
			legacy: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Size = new(int32(3))
				cr.Spec.Replsets[0].Arbiter = api.Arbiter{Enabled: true, Size: 1}
			},
			unsafe: true, want: false,
		},
		{
			name: "a non-voting member takes it out of PSA",
			legacy: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Size = new(int32(2))
				cr.Spec.Replsets[0].Arbiter = api.Arbiter{Enabled: true, Size: 1}
				cr.Spec.Replsets[0].NonVoting = api.NonVotingSpec{Enabled: true, Size: 1}
			},
			unsafe: true, want: false,
		},
		{
			// As on main: hidden members are not taken into account, so an
			// existing cluster's votes don't change on upgrade.
			name: "hidden members don't take a legacy replset out of PSA",
			legacy: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Size = new(int32(2))
				cr.Spec.Replsets[0].Arbiter = api.Arbiter{Enabled: true, Size: 1}
				cr.Spec.Replsets[0].Hidden = api.HiddenSpec{Enabled: true, Size: 2, VolumeSpec: memberVol()}
			},
			unsafe: true, want: true,
		},
		{
			name: "one mongod member, an arbiter and a hidden member is not a PSA",
			legacy: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Size = new(int32(1))
				cr.Spec.Replsets[0].Arbiter = api.Arbiter{Enabled: true, Size: 1}
				cr.Spec.Replsets[0].Hidden = api.HiddenSpec{Enabled: true, Size: 1, VolumeSpec: memberVol()}
			},
			unsafe: true, want: false,
		},
		{
			name: "an enabled nonvoting block takes it out of PSA even with no members",
			legacy: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Size = new(int32(2))
				cr.Spec.Replsets[0].Arbiter = api.Arbiter{Enabled: true, Size: 1}
				cr.Spec.Replsets[0].NonVoting = api.NonVotingSpec{Enabled: true, Size: 0, VolumeSpec: memberVol()}
			},
			unsafe: true, want: false,
		},
		{
			name: "reserved-name instances with a hidden group match their legacy twin",
			instances: []api.InstanceSpec{
				{Name: "mongod", Replicas: 2, VolumeSpec: memberVol()},
				{Name: "arbiter", Replicas: 1},
				{Name: "hidden", Replicas: 1, VolumeSpec: memberVol()},
			},
			unsafe: true, want: true,
		},
		{
			name: "custom-name instances count a hidden voter",
			instances: []api.InstanceSpec{
				data("hot", 2), arbiter("arb", 1),
				{Name: "backup", Replicas: 1, VolumeSpec: memberVol(),
					RSConfig: &api.MemberConfigSpec{Hidden: new(true), Votes: new(int32(1)), Priority: new(int32(0))}},
			},
			unsafe: true, want: false,
		},
		{
			name:      "instances under the reserved names",
			instances: []api.InstanceSpec{data("mongod", 2), arbiter("arbiter", 1)},
			unsafe:    true, want: true,
		},
		{
			name:      "instances under custom names",
			instances: []api.InstanceSpec{data("hot", 2), arbiter("arb", 1)},
			unsafe:    true, want: true,
		},
		{
			name:      "two data voters split across groups",
			instances: []api.InstanceSpec{data("hot", 1), data("cold", 1), arbiter("arb", 1)},
			unsafe:    true, want: true,
		},
		{
			name:      "three data voters across groups is not a PSA",
			instances: []api.InstanceSpec{data("hot", 2), data("cold", 1), arbiter("arb", 1)},
			unsafe:    true, want: false,
		},
		{
			name:      "two arbiters is not a PSA",
			instances: []api.InstanceSpec{data("hot", 2), arbiter("arb", 2)},
			unsafe:    true, want: false,
		},
		{
			name:      "no arbiter is not a PSA",
			instances: []api.InstanceSpec{data("hot", 2)},
			unsafe:    true, want: false,
		},
		{
			name:      "a non-voting group takes instances out of PSA",
			instances: []api.InstanceSpec{data("hot", 2), arbiter("arb", 1), nonVoting("ro", 1)},
			unsafe:    true, want: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var cr *api.PerconaServerMongoDB
			if tt.instances != nil {
				cr = instanceCR(t, "psa-cr", "psa", tt.instances, unsafeSize)
			} else {
				cr = legacyCR(t, "psa-cr", "psa", func(c *api.PerconaServerMongoDB) {
					c.Spec.Unsafe.ReplsetSize = true
					tt.legacy(c)
				})
			}
			cr.Spec.Unsafe.ReplsetSize = tt.unsafe

			set, err := membergroup.Resolve(cr, cr.Spec.Replsets[0])
			require.NoError(t, err)

			assert.Equal(t, tt.want, isUnsafePSA(cr, set))
		})
	}
}

func memberVol() *api.VolumeSpec {
	return &api.VolumeSpec{PersistentVolumeClaim: api.PVCSpec{
		PersistentVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		}}}
}

func dataGroup(name string, replicas int32, priority int32) api.InstanceSpec {
	return api.InstanceSpec{
		Name: name, Replicas: replicas, VolumeSpec: memberVol(),
		RSConfig: &api.MemberConfigSpec{Votes: new(int32(1)), Priority: new(priority)},
	}
}

func TestBootstrapPod(t *testing.T) {
	t.Parallel()

	type podSpec struct {
		group   string
		ordinal int
		ready   bool
	}

	for _, tt := range []struct {
		name      string
		instances []api.InstanceSpec
		pods      []podSpec
		wantPod   string
		wantGroup string
		wantErr   string
	}{
		{
			name:      "the lowest ready ordinal of the only group",
			instances: []api.InstanceSpec{dataGroup("mongod", 3, 2)},
			pods: []podSpec{
				{"mongod", 0, true}, {"mongod", 1, true}, {"mongod", 2, true},
			},
			wantPod: "boot-cr-rs0-0", wantGroup: "mongod",
		},
		{
			name:      "a pod that is not ready is skipped",
			instances: []api.InstanceSpec{dataGroup("mongod", 3, 2)},
			pods: []podSpec{
				{"mongod", 0, false}, {"mongod", 1, true}, {"mongod", 2, true},
			},
			wantPod: "boot-cr-rs0-1", wantGroup: "mongod",
		},
		{
			name:      "a pod beyond the declared replica count is skipped",
			instances: []api.InstanceSpec{dataGroup("mongod", 2, 2)},
			pods: []podSpec{
				{"mongod", 0, false}, {"mongod", 1, false}, {"mongod", 2, true},
			},
			wantErr: "no ready primary-eligible member pod",
		},
		{
			name: "the highest-priority group goes first",
			instances: []api.InstanceSpec{
				dataGroup("warm", 1, 5), dataGroup("hot", 1, 10), dataGroup("cold", 1, 2),
			},
			pods: []podSpec{
				{"cold", 0, true}, {"hot", 0, true}, {"warm", 0, true},
			},
			wantPod: "boot-cr-rs0-hot-0", wantGroup: "hot",
		},
		{
			name: "groups of equal priority break the tie by name",
			instances: []api.InstanceSpec{
				dataGroup("b", 1, 5), dataGroup("a", 1, 5), dataGroup("c", 1, 5),
			},
			pods: []podSpec{
				{"a", 0, true}, {"b", 0, true}, {"c", 0, true},
			},
			wantPod: "boot-cr-rs0-a-0", wantGroup: "a",
		},
		{
			name: "never an arbiter",
			instances: []api.InstanceSpec{
				dataGroup("data", 3, 2),
				{Name: "arb", Replicas: 1, RSConfig: &api.MemberConfigSpec{
					ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}},
			},
			pods:    []podSpec{{"arb", 0, true}},
			wantErr: "no ready primary-eligible member pod",
		},
		{
			name: "never a hidden member",
			instances: []api.InstanceSpec{
				dataGroup("data", 3, 2),
				{Name: "hid", Replicas: 1, VolumeSpec: memberVol(), RSConfig: &api.MemberConfigSpec{
					Hidden: new(true), Votes: new(int32(1)), Priority: new(int32(0))}},
			},
			pods:    []podSpec{{"hid", 0, true}},
			wantErr: "no ready primary-eligible member pod",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			cr := instanceCR(t, "boot-cr", "boot", tt.instances, unsafeSize)
			rs := cr.Spec.Replsets[0]

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)

			objs := []client.Object{cr}
			for _, p := range tt.pods {
				pod := groupPod(cr, rs, resolveGroup(t, cr, rs, p.group), p.ordinal)
				if !p.ready {
					pod = notReady(pod)
				}
				objs = append(objs, pod)
			}
			r := buildFakeClient(objs...)

			pod, group, err := r.bootstrapPod(ctx, cr, rs, set)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPod, pod.Name)
			assert.Equal(t, tt.wantGroup, group.Name)
		})
	}
}

func TestBootstrapPodChecksTheGroupsContainer(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	cr := instanceCR(t, "boot-cr", "boot", []api.InstanceSpec{dataGroup("mongod", 1, 2)}, unsafeSize)
	rs := cr.Spec.Replsets[0]

	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)

	group := resolveGroup(t, cr, rs, "mongod")
	pod := groupPod(cr, rs, group, 0)

	// The pod is ready, but the running container is not the group's.
	pod.Spec.Containers[0].Name = "something-else"
	pod.Status.ContainerStatuses[0].Name = "something-else"

	r := buildFakeClient(cr, pod)

	_, _, err = r.bootstrapPod(ctx, cr, rs, set)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no ready primary-eligible member pod")
}

func TestRemoveUndesiredMembers(t *testing.T) {
	t.Parallel()

	const namespace = "psmdb"

	cr := &api.PerconaServerMongoDB{
		Name: "my-cluster-name", Namespace: namespace,
		Spec: api.PerconaServerMongoDBSpec{
			ClusterServiceDNSSuffix: "svc.cluster.local",
			ClusterServiceDNSMode:   api.DNSModeInternal,
		},
	}
	replset := &api.ReplsetSpec{Name: "rs0"}

	// host derives a member host the same way the operator writes it into the config, so
	// the cases exercise the matching rather than a hardcoded DNS format.
	host := func(t *testing.T, podName string) string {
		t.Helper()
		h, err := psmdb.MongoHost(context.Background(), nil, cr, cr.Spec.ClusterServiceDNSMode, replset, false, corev1.Pod{
			Name: podName, Namespace: namespace,
		})
		require.NoError(t, err)
		return h
	}

	pods := func(names ...string) []corev1.Pod {
		out := make([]corev1.Pod, 0, len(names))
		for _, name := range names {
			out = append(out, corev1.Pod{Name: name, Namespace: namespace})
		}
		return out
	}

	// member describes a replset config entry. An empty pod leaves it untagged, the way the
	// operator writes arbiters and external nodes; an empty host is derived from the pod.
	type member struct {
		pod  string
		host string
	}

	resolve := func(t *testing.T, m member) string {
		t.Helper()
		if m.host != "" {
			return m.host
		}
		return host(t, m.pod)
	}

	cases := []struct {
		name          string
		pods          []corev1.Pod
		externalNodes []*api.ExternalNode
		members       []member
		// want lists the members expected to survive, in order.
		want []member
	}{
		{
			name:    "every member has a pod",
			pods:    pods("rs0-0", "rs0-1", "rs0-2"),
			members: []member{{pod: "rs0-0"}, {pod: "rs0-1"}, {pod: "rs0-2"}},
			want:    []member{{pod: "rs0-0"}, {pod: "rs0-1"}, {pod: "rs0-2"}},
		},
		{
			name:    "members whose pods are gone are dropped",
			pods:    pods("rs0-0"),
			members: []member{{pod: "rs0-0"}, {pod: "rs0-1"}, {pod: "rs0-2"}},
			want:    []member{{pod: "rs0-0"}},
		},
		{
			name:    "hidden member is dropped alongside mongod members",
			pods:    pods("rs0-0"),
			members: []member{{pod: "rs0-0"}, {pod: "rs0-1"}, {pod: "rs0-2"}, {pod: "rs0-hidden-0"}},
			want:    []member{{pod: "rs0-0"}},
		},
		{
			// MongoHost returns the address a member should have. Mid-transition the config
			// still holds the old one, and the transition itself steps the primary down, so
			// recovery can run right then. Matching on the host would drop a live member.
			name: "member whose host is mid-change is kept",
			pods: pods("rs0-0", "rs0-1", "rs0-2"),
			members: []member{
				{pod: "rs0-0"},
				{pod: "rs0-1", host: "rs0-1.old-domain.example.com:27017"},
				{pod: "rs0-2"},
			},
			want: []member{
				{pod: "rs0-0"},
				{pod: "rs0-1", host: "rs0-1.old-domain.example.com:27017"},
				{pod: "rs0-2"},
			},
		},
		{
			name: "untagged member is kept while its pod exists",
			pods: pods("rs0-0", "rs0-arbiter-0"),
			members: []member{
				{pod: "rs0-0"},
				{pod: "rs0-1"},
				{host: host(t, "rs0-arbiter-0")},
			},
			want: []member{{pod: "rs0-0"}, {host: host(t, "rs0-arbiter-0")}},
		},
		{
			name: "untagged member is dropped once its pod is gone",
			pods: pods("rs0-0"),
			members: []member{
				{pod: "rs0-0"},
				{host: host(t, "rs0-arbiter-0")},
			},
			want: []member{{pod: "rs0-0"}},
		},
		{
			name:          "external nodes are kept, they have no pod by definition",
			pods:          pods("rs0-0"),
			externalNodes: []*api.ExternalNode{{Host: "external-1", Port: 27017}},
			members:       []member{{pod: "rs0-0"}, {pod: "rs0-1"}, {host: "external-1:27017"}},
			want:          []member{{pod: "rs0-0"}, {host: "external-1:27017"}},
		},
		{
			name:    "config is left alone when no member has a pod",
			pods:    pods("rs0-0"),
			members: []member{{host: "stale-1:27017"}, {host: "stale-2:27017"}},
			want:    []member{{host: "stale-1:27017"}, {host: "stale-2:27017"}},
		},
		{
			name:    "no pods at all leaves the config alone",
			pods:    nil,
			members: []member{{pod: "rs0-0"}, {pod: "rs0-1"}},
			want:    []member{{pod: "rs0-0"}, {pod: "rs0-1"}},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rs := replset.DeepCopy()
			rs.ExternalNodes = c.externalNodes

			cfg := mongo.RSConfig{}
			for i, m := range c.members {
				cm := mongo.ConfigMember{
					ID:       i,
					Host:     resolve(t, m),
					Votes:    mongo.DefaultVotes,
					Priority: mongo.DefaultPriority,
				}
				if m.pod != "" {
					cm.Tags = mongo.ReplsetTags{"podName": m.pod}
				}
				cfg.Members = append(cfg.Members, cm)
			}

			want := make([]string, 0, len(c.want))
			for _, m := range c.want {
				want = append(want, resolve(t, m))
			}

			r := &ReconcilePerconaServerMongoDB{}
			r.removeUndesiredMembers(context.Background(), cr, rs, c.pods, &cfg)

			got := make([]string, 0, len(cfg.Members))
			for _, m := range cfg.Members {
				got = append(got, m.Host)
			}

			assert.Equal(t, want, got, "members left in config")
			assert.NotEmptyf(t, cfg.Members, "config must never be left without members")
		})
	}
}

// fakeResolver is a test double for dnsResolver.
type fakeResolver struct {
	ips     []net.IPAddr
	err     error
	gotHost string
}

func (f *fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	f.gotHost = host
	return f.ips, f.err
}

func TestHostResolvable(t *testing.T) {
	t.Parallel()

	const host = "my-cluster-rs0-0.psmdb.svc.clusterset.local"

	tests := map[string]struct {
		resolver    *fakeResolver
		expectedOK  bool
		expectedErr bool
	}{
		"resolves to an IP": {
			resolver:    &fakeResolver{ips: []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}},
			expectedOK:  true,
			expectedErr: false,
		},
		"resolves to multiple IPs": {
			resolver: &fakeResolver{ips: []net.IPAddr{
				{IP: net.ParseIP("10.0.0.1")},
				{IP: net.ParseIP("10.0.0.2")},
			}},
			expectedOK:  true,
			expectedErr: false,
		},
		"lookup error": {
			resolver:    &fakeResolver{err: errors.New("no such host")},
			expectedOK:  false,
			expectedErr: true,
		},
		"no addresses without error": {
			resolver:    &fakeResolver{ips: nil},
			expectedOK:  false,
			expectedErr: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ok, err := hostResolvable(context.Background(), tt.resolver, host)

			if tt.expectedErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.expectedOK, ok)
			assert.Equal(t, host+".", tt.resolver.gotHost)
		})
	}
}

func TestReconcilerResolverDefault(t *testing.T) {
	t.Parallel()

	// no resolver configured -> falls back to the system default resolver
	r := &ReconcilePerconaServerMongoDB{}
	assert.Same(t, net.DefaultResolver, r.resolver())

	// configured resolver is returned as-is
	fake := &fakeResolver{}
	r.dnsResolver = fake
	assert.Same(t, fake, r.resolver())
}

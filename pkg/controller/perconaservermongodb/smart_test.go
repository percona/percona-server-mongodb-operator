package perconaservermongodb

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	mongoFake "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo/fake"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

// TestCanRestartMember covers what an unavailable voter holds back. Its own
// group always waits. Another group waits only if one more restart would leave
// too few data-bearing voters to acknowledge a majority write.
func TestCanRestartMember(t *testing.T) {
	t.Parallel()

	arbiterInstance := func(name string, replicas int32) api.InstanceSpec {
		return api.InstanceSpec{Name: name, Replicas: replicas, RSConfig: &api.MemberConfigSpec{
			ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}}
	}
	hiddenInstance := func(name string, replicas int32) api.InstanceSpec {
		return api.InstanceSpec{Name: name, Replicas: replicas, VolumeSpec: memberVol(),
			RSConfig: &api.MemberConfigSpec{Hidden: new(true), Votes: new(int32(1)), Priority: new(int32(0))}}
	}
	reserved := func(name string, replicas int32) api.InstanceSpec {
		return api.InstanceSpec{Name: name, Replicas: replicas, VolumeSpec: memberVol()}
	}

	for _, tt := range []struct {
		name      string
		instances []api.InstanceSpec
		// ready maps a group name to how many of its pods are ready. A group
		// absent from the map gets no StatefulSet and no pods.
		ready map[string]int32
		// update is the group to restart a member of, mongod if empty.
		update string
		want   bool
	}{
		{
			// Every restart costs a two-member set its write majority, but
			// with nothing else down there is nothing to wait for.
			name:      "every member ready",
			instances: []api.InstanceSpec{voting("mongod", 2), arbiterInstance("arb", 1)},
			ready:     map[string]int32{"mongod": 2, "arb": 1},
			want:      true,
		},
		{
			// Non-voting members cannot cost quorum, so their readiness is not
			// consulted at all.
			name:      "every voter ready, a non-voting group down",
			instances: []api.InstanceSpec{voting("mongod", 3), nonVotingInst("nv", 2)},
			ready:     map[string]int32{"mongod": 3, "nv": 0},
			want:      true,
		},
		{
			name:      "a voter down does not hold back a non-voting group",
			instances: []api.InstanceSpec{voting("mongod", 3), nonVotingInst("nv", 2)},
			ready:     map[string]int32{"mongod": 2, "nv": 2},
			update:    "nv",
			want:      true,
		},
		{
			// Quorum could spare it, but a group waits for its own members.
			name:      "a voter of the group being updated is down",
			instances: []api.InstanceSpec{voting("mongod", 5)},
			ready:     map[string]int32{"mongod": 4},
			want:      false,
		},
		{
			// Majority is 3 of 5, and 3 of the 4 data members stay up.
			name:      "four data members, the arbiter down",
			instances: []api.InstanceSpec{voting("mongod", 4), arbiterInstance("arb", 1)},
			ready:     map[string]int32{"mongod": 4, "arb": 0},
			want:      true,
		},
		{
			name:      "four data members, one of them down, updating the arbiter",
			instances: []api.InstanceSpec{voting("mongod", 4), arbiterInstance("arb", 1)},
			ready:     map[string]int32{"mongod": 3, "arb": 1},
			update:    "arb",
			want:      true,
		},
		{
			name:      "two data members, the arbiter down",
			instances: []api.InstanceSpec{voting("mongod", 2), arbiterInstance("arb", 1)},
			ready:     map[string]int32{"mongod": 2, "arb": 0},
			want:      false,
		},
		{
			name:      "one of two hidden voters down",
			instances: []api.InstanceSpec{voting("mongod", 3), hiddenInstance("hid", 2)},
			ready:     map[string]int32{"mongod": 3, "hid": 1},
			want:      true,
		},
		{
			name:      "both hidden voters down",
			instances: []api.InstanceSpec{voting("mongod", 3), hiddenInstance("hid", 2)},
			ready:     map[string]int32{"mongod": 3, "hid": 0},
			want:      false,
		},
		{
			// 3 of 5 votes would stay up, but only 2 of them can acknowledge.
			name:      "a hidden voter down next to an arbiter",
			instances: []api.InstanceSpec{voting("mongod", 3), hiddenInstance("hid", 1), arbiterInstance("arb", 1)},
			ready:     map[string]int32{"mongod": 3, "hid": 0, "arb": 1},
			want:      false,
		},
		{
			// 7 of the 9 vote, so the majority is 4. Counting 9 votes would
			// leave room for a restart that the real 7 don't have.
			name:      "more members than votes",
			instances: []api.InstanceSpec{reserved(api.ReservedGroupMongod, 5), reserved(api.ReservedGroupHidden, 4)},
			ready:     map[string]int32{"mongod": 5, "hidden": 1},
			want:      false,
		},
		{
			name:      "a declared voting group has no workload yet",
			instances: []api.InstanceSpec{voting("mongod", 3), voting("hot", 3)},
			ready:     map[string]int32{"mongod": 3},
			want:      false,
		},
		{
			name:      "a voting group scaled to zero is skipped",
			instances: []api.InstanceSpec{voting("mongod", 3), voting("hot", 0)},
			ready:     map[string]int32{"mongod": 3},
			want:      true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr := instanceCR(t, "sm-cr", "sm", tt.instances, unsafeSize)
			rs := cr.Spec.Replsets[0]

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)

			r := buildFakeClient(append(groupObjs(t, cr, rs, tt.ready), cr)...)

			voters, err := r.replsetVoters(t.Context(), cr, rs, set)
			require.NoError(t, err)

			group := resolveGroup(t, cr, rs, cmp.Or(tt.update, naming.GroupMongod))
			assert.Equal(t, tt.want, canRestartMember(group, voters))
		})
	}
}

// groupObjs returns the StatefulSets and pods of the groups in ready, which maps
// a group name to how many of its pods are ready.
func groupObjs(t *testing.T, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, ready map[string]int32) []client.Object {
	t.Helper()

	var objs []client.Object
	for name, n := range ready {
		g := resolveGroup(t, cr, rs, name)
		objs = append(objs, groupSTS(cr, rs, g, g.Replicas, n))
		for i := range g.Replicas {
			pod := groupPod(cr, rs, g, int(i))
			if i >= n {
				pod = notReady(pod)
			}
			objs = append(objs, pod)
		}
	}
	return objs
}

// TestCanRestartMemberLiveConfig covers replica sets whose live config doesn't
// match the votes in the CR.
func TestCanRestartMemberLiveConfig(t *testing.T) {
	t.Parallel()

	arbiter := api.InstanceSpec{Name: "arb", Replicas: 1, RSConfig: &api.MemberConfigSpec{
		ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}}

	member := func(pod string, votes int) mongo.ConfigMember {
		return mongo.ConfigMember{Host: "old-host-of-" + pod, Votes: votes, Tags: mongo.ReplsetTags{"podName": pod}}
	}
	external := func(host string) mongo.ConfigMember {
		return mongo.ConfigMember{Host: host, Votes: 1, Tags: mongo.ReplsetTags{"external": "true"}}
	}
	// matched by host, since arbiters have no tags
	arbiterMember := mongo.ConfigMember{
		Host: "sm-cr-rs0-arb-0.sm-cr-rs0.sm.svc.cluster.local:27017", Votes: 1, ArbiterOnly: true}
	mongods := func(n int) []mongo.ConfigMember {
		var out []mongo.ConfigMember
		for i := range n {
			out = append(out, member("sm-cr-rs0-"+strconv.Itoa(i), 1))
		}
		return out
	}

	for _, tt := range []struct {
		name      string
		instances []api.InstanceSpec
		ready     map[string]int32
		live      []mongo.ConfigMember
		// down are the hosts the replica set status reports as down.
		down []string
		// uninitialized replica sets and unreadable configs use the CR's votes.
		uninitialized bool
		unreadable    bool
		update        string
		want          bool
		wantNames     []string
	}{
		{
			// Votes 1→0 is declared but not applied: 5 votes, 3 left up, and
			// restarting a mongod would leave 2.
			name:      "a group losing its votes still votes",
			instances: []api.InstanceSpec{voting("mongod", 3), nonVotingInst("hot", 2)},
			ready:     map[string]int32{"mongod": 3, "hot": 0},
			live:      append(mongods(3), member("sm-cr-rs0-hot-0", 1), member("sm-cr-rs0-hot-1", 1)),
			want:      false,
			wantNames: []string{"sm-cr-rs0-hot-0", "sm-cr-rs0-hot-1"},
		},
		{
			name:      "updating a group that is losing its votes",
			instances: []api.InstanceSpec{voting("mongod", 3), nonVotingInst("hot", 1)},
			ready:     map[string]int32{"mongod": 2, "hot": 1},
			live:      append(mongods(3), member("sm-cr-rs0-hot-0", 1)),
			update:    "hot",
			want:      false,
			wantNames: []string{"sm-cr-rs0-2"},
		},
		{
			// Votes 0→1 is declared but not applied.
			name:      "a group gaining votes doesn't vote yet",
			instances: []api.InstanceSpec{voting("mongod", 3), voting("hot", 2)},
			ready:     map[string]int32{"mongod": 3, "hot": 0},
			live:      append(mongods(3), member("sm-cr-rs0-hot-0", 0), member("sm-cr-rs0-hot-1", 0)),
			want:      true,
		},
		{
			name:      "a group that hasn't joined doesn't vote yet",
			instances: []api.InstanceSpec{voting("mongod", 3), voting("hot", 1)},
			ready:     map[string]int32{"mongod": 3},
			live:      mongods(3),
			want:      true,
		},
		{
			name:      "a voter whose pod is missing",
			instances: []api.InstanceSpec{voting("mongod", 3), voting("hot", 1)},
			ready:     map[string]int32{"mongod": 3},
			live:      append(mongods(3), member("sm-cr-rs0-hot-0", 1)),
			want:      false,
			wantNames: []string{"sm-cr-rs0-hot-0"},
		},
		{
			name:      "a removed group is still in the config",
			instances: []api.InstanceSpec{voting("mongod", 3)},
			ready:     map[string]int32{"mongod": 3},
			live:      append(mongods(3), member("sm-cr-rs0-gone-0", 1), member("sm-cr-rs0-gone-1", 1)),
			want:      false,
			wantNames: []string{"sm-cr-rs0-gone-0", "sm-cr-rs0-gone-1"},
		},
		{
			name:      "an arbiter that is up is matched by host",
			instances: []api.InstanceSpec{voting("mongod", 2), arbiter},
			ready:     map[string]int32{"mongod": 2, "arb": 1},
			live:      append(mongods(2), arbiterMember),
			want:      true,
		},
		{
			name:      "an arbiter that is down is matched by host",
			instances: []api.InstanceSpec{voting("mongod", 2), arbiter},
			ready:     map[string]int32{"mongod": 2, "arb": 0},
			live:      append(mongods(2), arbiterMember),
			want:      false,
			wantNames: []string{"sm-cr-rs0-arb-0"},
		},
		{
			name:      "external voters keep the majority",
			instances: []api.InstanceSpec{voting("mongod", 2), voting("hot", 1)},
			ready:     map[string]int32{"mongod": 2, "hot": 0},
			live:      append(mongods(2), member("sm-cr-rs0-hot-0", 1), external("ext-0"), external("ext-1")),
			want:      true,
			wantNames: []string{"sm-cr-rs0-hot-0"},
		},
		{
			name:      "an external voter is down as well",
			instances: []api.InstanceSpec{voting("mongod", 2), voting("hot", 1)},
			ready:     map[string]int32{"mongod": 2, "hot": 0},
			live:      append(mongods(2), member("sm-cr-rs0-hot-0", 1), external("ext-0"), external("ext-1")),
			down:      []string{"ext-1"},
			want:      false,
			wantNames: []string{"sm-cr-rs0-hot-0", "ext-1"},
		},
		{
			// This cluster can't bring the other site back, so a lost site
			// must not hold back its updates.
			name:      "only external voters are down",
			instances: []api.InstanceSpec{voting("mongod", 3)},
			ready:     map[string]int32{"mongod": 3},
			live:      append(mongods(3), external("ext-0"), external("ext-1")),
			down:      []string{"ext-0", "ext-1"},
			want:      true,
			wantNames: []string{"ext-0", "ext-1"},
		},
		{
			name:          "an uninitialized replica set uses the CR",
			instances:     []api.InstanceSpec{voting("mongod", 3), voting("hot", 1)},
			ready:         map[string]int32{"mongod": 3, "hot": 0},
			live:          mongods(3),
			uninitialized: true,
			want:          false,
			wantNames:     []string{"sm-cr-rs0-hot-0"},
		},
		{
			name:       "an unreadable config falls back to the CR",
			instances:  []api.InstanceSpec{voting("mongod", 3), voting("hot", 1)},
			ready:      map[string]int32{"mongod": 3, "hot": 0},
			live:       mongods(3),
			unreadable: true,
			want:       false,
			wantNames:  []string{"sm-cr-rs0-hot-0"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr := instanceCR(t, "sm-cr", "sm", tt.instances, unsafeSize)
			rs := cr.Spec.Replsets[0]
			cr.Status.Replsets = map[string]api.ReplsetStatus{rs.Name: {Initialized: !tt.uninitialized}}

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)

			provider := newPrimaryProvider()
			provider.config = new(mongo.RSConfig)
			for i, m := range tt.live {
				m.ID = i
				provider.config.Members = append(provider.config.Members, m)

				state := mongo.MemberStateSecondary
				if slices.Contains(tt.down, m.Host) {
					state = mongo.MemberStateDown
				}
				provider.status.Members = append(provider.status.Members, &mongo.Member{Id: i, Name: m.Host, State: state})
			}
			if tt.unreadable {
				provider.withUnreadableConfig("sm-cr-rs0-0", "sm-cr-rs0-1", "sm-cr-rs0-2")
			}

			r := buildFakeClient(append(groupObjs(t, cr, rs, tt.ready), cr)...)
			r.mongoClientProvider = provider

			voters, err := r.replsetVoters(t.Context(), cr, rs, set)
			require.NoError(t, err)
			assert.Equal(t, tt.wantNames, unavailableVoterNames(voters))

			group := resolveGroup(t, cr, rs, cmp.Or(tt.update, naming.GroupMongod))
			assert.Equal(t, tt.want, canRestartMember(group, voters))
		})
	}
}

// TestIsArbiterPod covers the check that keeps arbiters out of freeze and
// step-down. An arbiter cannot even be connected to as clusterAdmin, so getting
// this wrong turns a routine update into an error.
func TestIsArbiterPod(t *testing.T) {
	t.Parallel()

	instances := []api.InstanceSpec{
		voting("mongod", 3),
		{Name: "arb", Replicas: 1, RSConfig: &api.MemberConfigSpec{
			ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}},
	}

	for _, tt := range []struct {
		name string
		// group to build the pod from, or "" to build an orphan
		group string
		// container is used only for the orphan rows
		container string
		want      bool
	}{
		{name: "a pod of an arbiter group", group: "arb", want: true},
		{name: "a pod of a data-bearing group", group: "mongod", want: false},
		{
			// A group deleted from the CR leaves pods behind that resolve to no
			// group. They must still not be frozen or stepped down.
			name: "an orphan pod running the arbiter container", container: naming.ContainerArbiter, want: true,
		},
		{
			name: "an orphan pod running mongod", container: naming.ContainerMongod, want: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr := instanceCR(t, "sm-cr", "sm", instances, unsafeSize)
			rs := cr.Spec.Replsets[0]

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)

			var pod *corev1.Pod
			if tt.group != "" {
				pod = groupPod(cr, rs, resolveGroup(t, cr, rs, tt.group), 0)
			} else {
				pod = groupPod(cr, rs, resolveGroup(t, cr, rs, "mongod"), 0)
				pod.Labels[naming.LabelKubernetesComponent] = "gone"
				pod.Spec.Containers[0].Name = tt.container
			}

			assert.Equal(t, tt.want, isArbiterPod(pod, set))
		})
	}
}
func TestIsMemberContainer(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{
		naming.ContainerMongod:      true,
		naming.ContainerMongos:      true,
		naming.ContainerNonVoting:   true,
		naming.ContainerArbiter:     true,
		naming.ContainerHidden:      true,
		naming.ContainerBackupAgent: false,
		"pmm-client":                false,
		"":                          false,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, want, isMemberContainer(name))
		})
	}
}

func TestSetPrimary(t *testing.T) {
	t.Parallel()

	instances := []api.InstanceSpec{
		voting("mongod", 3),
		{Name: "hid", Replicas: 1, VolumeSpec: memberVol(), RSConfig: &api.MemberConfigSpec{
			Hidden: new(true), Votes: new(int32(1)), Priority: new(int32(0))}},
		{Name: "arb", Replicas: 1, RSConfig: &api.MemberConfigSpec{
			ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}},
	}

	for _, tt := range []struct {
		name string
		// primaries are the pods reporting isMaster
		primaries []string
		// expected is the pod the primary should end up on
		expected      string
		wantStepDown  []string
		wantFreezes   []string
		wantNoFreezes bool
	}{
		{
			// Nothing to do, and nothing may be disturbed.
			name:          "the expected pod is already primary",
			primaries:     []string{"sm-cr-rs0-0"},
			expected:      "sm-cr-rs0-0",
			wantNoFreezes: true,
		},
		{
			name:         "every other electable member is frozen, then the primary steps down",
			primaries:    []string{"sm-cr-rs0-1"},
			expected:     "sm-cr-rs0-0",
			wantStepDown: []string{"sm-cr-rs0-1"},
			// neither the expected primary nor the current one, and never the arbiter
			wantFreezes: []string{"sm-cr-rs0-2", "sm-cr-rs0-hid-0"},
		},
		{
			name:         "the primary is found in another group",
			primaries:    []string{"sm-cr-rs0-hid-0"},
			expected:     "sm-cr-rs0-0",
			wantStepDown: []string{"sm-cr-rs0-hid-0"},
			wantFreezes:  []string{"sm-cr-rs0-1", "sm-cr-rs0-2"},
		},
		{
			name:          "no primary is observed",
			primaries:     nil,
			expected:      "sm-cr-rs0-0",
			wantNoFreezes: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			cr := instanceCR(t, "sm-cr", "sm", instances, unsafeSize)
			rs := cr.Spec.Replsets[0]

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)

			objs := []client.Object{cr}
			var expectedPod *corev1.Pod
			for _, g := range set.GetAll() {
				objs = append(objs, groupSTS(cr, rs, g, g.Replicas, g.Replicas))
				for i := range int(g.Replicas) {
					pod := groupPod(cr, rs, g, i)
					if pod.Name == tt.expected {
						expectedPod = pod
					}
					objs = append(objs, pod)
				}
			}
			require.NotNil(t, expectedPod, "fixture must contain the expected primary")

			r := buildFakeClient(objs...)
			provider := newPrimaryProvider(tt.primaries...)
			r.mongoClientProvider = provider

			require.NoError(t, r.setPrimary(ctx, cr, rs, set, *expectedPod))

			if tt.wantNoFreezes {
				assert.Empty(t, provider.freezes, "nothing may be frozen")
				assert.Empty(t, provider.stepDowns, "nothing may be stepped down")
				return
			}

			assert.ElementsMatch(t, tt.wantFreezes, provider.freezes)
			assert.Equal(t, tt.wantStepDown, provider.stepDowns)
			assert.NotContains(t, provider.freezes, "sm-cr-rs0-arb-0",
				"an arbiter can be neither frozen nor stepped down")
		})
	}
}

func TestSmartMongosUpdateUnsetsMongosFirst(t *testing.T) {
	tests := map[string]func(cr *api.PerconaServerMongoDB){
		"mongos is scaled to zero": func(cr *api.PerconaServerMongoDB) {
			cr.Spec.Sharding.Mongos.Size = 0
		},
		"update strategy is not smart": func(cr *api.PerconaServerMongoDB) {
			cr.Spec.UpdateStrategy = appsv1.RollingUpdateStatefulSetStrategyType
		},
		// e.g. mongos was created after the TLS secrets were recreated
		"mongos statefulset has no changes": func(cr *api.PerconaServerMongoDB) {},
	}

	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newTestCR()
			cr.Annotations = map[string]string{api.AnnotationUpdateMongosFirst: "true"}
			cr.Spec.UpdateStrategy = api.SmartUpdateStatefulSetStrategyType
			cr.Spec.Sharding = api.Sharding{
				Enabled: true,
				Mongos:  &api.MongosSpec{Size: 2},
			}
			mutate(cr)

			r := buildFakeClient(cr)

			require.NoError(t, r.smartMongosUpdate(t.Context(), cr, &appsv1.StatefulSet{}))

			stored := new(api.PerconaServerMongoDB)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), stored))
			assert.NotContains(t, stored.Annotations, api.AnnotationUpdateMongosFirst)
			assert.NotContains(t, cr.Annotations, api.AnnotationUpdateMongosFirst)
		})
	}
}

func TestSmartUpdateWaitsForReplsetMembers(t *testing.T) {
	ctx := context.Background()

	rs := &api.ReplsetSpec{Name: "rs0", Size: new(int32(3)), LivenessProbe: new(api.LivenessProbeExtended)}
	cr := &api.PerconaServerMongoDB{
		Name:      "some-name",
		Namespace: "some-namespace",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion:      version.Version(),
			UpdateStrategy: api.SmartUpdateStatefulSetStrategyType,
			Replsets:       []*api.ReplsetSpec{rs},
		},
		Status: api.PerconaServerMongoDBStatus{
			Replsets: map[string]api.ReplsetStatus{
				// Members are dropped from the stored status when the replset
				// reconciliation returns none, e.g. while waiting to be added as a shard.
				"rs0": {Initialized: true},
			},
		},
	}

	sts := mockReadyReplsetSts("some-name-rs0", cr.Namespace, cr.Name, rs.Name, "mongod", 3)
	sts.Status.Replicas = 3
	sts.Status.UpdateRevision = "new-revision"

	objs := []client.Object{cr, sts}
	for i := range 3 {
		pod := mockReadyReplsetPod("some-name-rs0-"+strconv.Itoa(i), cr.Namespace, cr.Name, rs.Name, "mongod")
		pod.Labels["controller-revision-hash"] = "old-revision"
		objs = append(objs, pod)
	}

	r := buildFakeClient(objs...)

	// Pods that haven't joined the replset have no users, so checking them
	// for primary would fail authentication and block the reconcile.
	set, err := membergroup.Resolve(cr, rs)
	if err != nil {
		t.Fatalf("resolve member groups: %v", err)
	}
	group, ok := set.GetByName(naming.GroupMongod)
	if !ok {
		t.Fatal("mongod group not resolved")
	}
	if err := r.smartUpdate(ctx, cr, sts, rs, group); err != nil {
		t.Fatalf("smart update should wait for replset members, got error: %v", err)
	}
}

func TestSmartUpdateWaitsForObservedStatefulSet(t *testing.T) {
	data, journal := config.MongodDataVolClaimName, config.MongodJournalVolClaimName

	tests := map[string]struct {
		observedGeneration int64
		updateRevision     string
		wantErrMsg         string
		wantDeleted        []string
	}{
		"status not observed waits": {
			observedGeneration: 2,
			updateRevision:     "intermediate-revision",
		},
		"status observed starts the rollout": {
			observedGeneration: 3,
			updateRevision:     "new-revision",
			wantErrMsg:         "failed to apply changes: wait pod restart: reach pod wait limit",
			wantDeleted:        []string{"some-name-rs0-2"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rs := &api.ReplsetSpec{Name: "rs0", Size: new(int32(3)), LivenessProbe: &api.LivenessProbeExtended{}}
			rs.LivenessProbe.InitialDelaySeconds = 1

			pods := []corev1.Pod{claimRolloutPod(0, data, journal), claimRolloutPod(1, data, journal), claimRolloutPod(2, data, journal)}
			members := make(map[string]api.ReplsetMemberStatus, len(pods))
			for _, pod := range pods {
				members[pod.Name] = api.ReplsetMemberStatus{}
			}

			cr := &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion:      version.Version(),
					UpdateStrategy: api.SmartUpdateStatefulSetStrategyType,
					Replsets:       []*api.ReplsetSpec{rs},
				},
				Status: api.PerconaServerMongoDBStatus{
					Replsets: map[string]api.ReplsetStatus{"rs0": {Initialized: true, Members: members}},
				},
			}

			sts := claimRolloutSts(3)
			sts.Generation = 3
			sts.Status.ObservedGeneration = tc.observedGeneration
			sts.Status.UpdateRevision = tc.updateRevision

			objs := []client.Object{cr, sts}
			for i := range pods {
				objs = append(objs, &pods[i])
			}
			r := buildFakeClient(objs...)
			r.mongoClientProvider = &primaryMongoProvider{primary: "some-name-rs0-0"}

			err := r.smartUpdate(t.Context(), cr, sts, rs, smartUpdateGroup(t, cr, rs, sts))
			if tc.wantErrMsg != "" {
				require.EqualError(t, err, tc.wantErrMsg)
			} else {
				require.NoError(t, err)
			}

			for _, pod := range pods {
				getErr := r.client.Get(t.Context(), client.ObjectKeyFromObject(&pod), new(corev1.Pod))
				if slices.Contains(tc.wantDeleted, pod.Name) {
					assert.True(t, k8serrors.IsNotFound(getErr), "pod %s should be deleted", pod.Name)
				} else {
					assert.NoError(t, getErr, "pod %s should be kept", pod.Name)
				}
			}
		})
	}
}

func TestSmartMongosUpdateWaitsForObservedStatefulSet(t *testing.T) {
	cr := newTestCR()
	cr.Annotations = map[string]string{api.AnnotationUpdateMongosFirst: "true"}
	cr.Spec.UpdateStrategy = api.SmartUpdateStatefulSetStrategyType
	cr.Spec.Sharding = api.Sharding{
		Enabled: true,
		Mongos:  &api.MongosSpec{Size: 2},
	}

	sts := &appsv1.StatefulSet{}
	sts.Name = cr.Name + "-mongos"
	sts.Namespace = cr.Namespace
	sts.Generation = 2
	sts.Status.ObservedGeneration = 1
	sts.Status.UpdateRevision = "old-revision"

	objs := []client.Object{cr}
	for i := range 2 {
		pod := &corev1.Pod{}
		pod.Name = cr.Name + "-mongos-" + strconv.Itoa(i)
		pod.Namespace = cr.Namespace
		pod.Labels = naming.MongosLabels(cr)
		pod.Labels["controller-revision-hash"] = "old-revision"
		objs = append(objs, pod)
	}
	r := buildFakeClient(objs...)

	require.NoError(t, r.smartMongosUpdate(t.Context(), cr, sts))

	stored := new(api.PerconaServerMongoDB)
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), stored))
	assert.Contains(t, stored.Annotations, api.AnnotationUpdateMongosFirst)

	pods, err := r.getMongosPods(t.Context(), cr)
	require.NoError(t, err)
	assert.Len(t, pods.Items, 2)
}

func claimRolloutPod(ordinal int, volumes ...string) corev1.Pod {
	pod := mockReadyReplsetPod("some-name-rs0-"+strconv.Itoa(ordinal), "some-namespace", "some-name", "rs0", "mongod")
	pod.Labels[appsv1.PodIndexLabel] = strconv.Itoa(ordinal)
	pod.Labels["controller-revision-hash"] = "old-revision"
	for _, v := range volumes {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: v})
	}
	return *pod
}

// smartUpdateGroup resolves the member group sts runs, as reconcileReplset does.
func smartUpdateGroup(t *testing.T, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, sts *appsv1.StatefulSet) membergroup.Group {
	t.Helper()

	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)
	group, ok := set.GetByLabels(sts.Labels)
	require.Truef(t, ok, "no member group for statefulset %s (have %v)", sts.Name, set.GetNames())
	return group
}

func claimRolloutSts(replicas int32) *appsv1.StatefulSet {
	sts := mockReadyReplsetSts("some-name-rs0", "some-namespace", "some-name", "rs0", "mongod", replicas)
	sts.Spec.Replicas = new(int32(3))
	sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: maps.Clone(sts.Labels)}
	sts.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{
		{Name: config.MongodDataVolClaimName},
		{Name: config.MongodJournalVolClaimName},
	}
	sts.Status.Replicas = replicas
	sts.Status.UpdateRevision = "new-revision"
	return sts
}

func TestPodBlockingClaimRollout(t *testing.T) {
	data, journal := config.MongodDataVolClaimName, config.MongodJournalVolClaimName

	tests := map[string]struct {
		sts     *appsv1.StatefulSet
		pods    []corev1.Pod
		wantPod string
	}{
		"all pods present": {
			sts:  claimRolloutSts(3),
			pods: []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data), claimRolloutPod(2, data)},
		},
		"pod missing and every pod lacks the claim": {
			sts:     claimRolloutSts(2),
			pods:    []corev1.Pod{claimRolloutPod(1, data), claimRolloutPod(0, data)},
			wantPod: "some-name-rs0-0",
		},
		"pod missing and the lowest pod is already updated": {
			sts:     claimRolloutSts(2),
			pods:    []corev1.Pod{claimRolloutPod(0, data, journal), claimRolloutPod(1, data)},
			wantPod: "some-name-rs0-1",
		},
		"pod missing but every pod has its claims": {
			sts:  claimRolloutSts(2),
			pods: []corev1.Pod{claimRolloutPod(0, data, journal), claimRolloutPod(1, data, journal)},
		},
		"replicas unset": {
			sts: func() *appsv1.StatefulSet {
				sts := claimRolloutSts(2)
				sts.Spec.Replicas = nil
				return sts
			}(),
			pods: []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := podBlockingClaimRollout(tc.sts, tc.pods)
			assert.Equal(t, tc.wantPod != "", ok)
			assert.Equal(t, tc.wantPod, got.Name)
		})
	}
}

func TestSmartUpdateUnblocksClaimRollout(t *testing.T) {
	data := config.MongodDataVolClaimName

	tests := map[string]struct {
		component   string
		pods        []corev1.Pod
		objs        []client.Object
		pvcShrink   bool
		primary     string
		wantErrMsg  string
		wantDeleted []string
		wantEvents  []string
	}{
		"running backup keeps the pod": {
			pods: []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
			objs: []client.Object{&api.PerconaServerMongoDBBackup{
				Name:      "running",
				Namespace: "some-namespace",
				Spec:      api.PerconaServerMongoDBBackupSpec{ClusterName: "some-name"},
				Status:    api.PerconaServerMongoDBBackupStatus{State: api.BackupStateRunning},
			}},
		},
		"pvc shrink keeps the pod": {
			pods:      []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
			pvcShrink: true,
		},
		// A missing voter puts quorum at risk: recreating another voter is
		// left to a human, who is told which pod unblocks the statefulset.
		"voting statefulset short of a pod waits for a manual fix": {
			pods: []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
		},
		"voting primary missing the claim is not stepped down": {
			pods:    []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
			primary: "some-name-rs0-0",
		},
		"non-voting statefulset short of a pod recreates the lowest pod missing the claim": {
			component:   naming.ComponentNonVoting,
			pods:        []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
			wantErrMsg:  "wait pod restart: reach pod wait limit",
			wantDeleted: []string{"some-name-rs0-0"},
		},
		"all pods present waits for replset members": {
			pods: []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data), claimRolloutPod(2, data)},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rs := &api.ReplsetSpec{Name: "rs0", Size: new(int32(3)), LivenessProbe: &api.LivenessProbeExtended{}}
			rs.LivenessProbe.InitialDelaySeconds = 1
			cr := &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion:      version.Version(),
					UpdateStrategy: api.SmartUpdateStatefulSetStrategyType,
					Replsets:       []*api.ReplsetSpec{rs},
				},
				Status: api.PerconaServerMongoDBStatus{
					// the replset reconcile reports no members while a pod is missing
					Replsets: map[string]api.ReplsetStatus{"rs0": {Initialized: true}},
				},
			}

			if tc.pvcShrink {
				cr.Status.PVCShrink = map[string]api.PVCShrinkState{"some-name-rs0": {}}
			}

			sts := claimRolloutSts(int32(len(tc.pods)))
			objs := append([]client.Object{cr}, tc.objs...)
			if tc.component == naming.ComponentNonVoting {
				rs.NonVoting = api.NonVotingSpec{Enabled: true, Size: 3}
				rs.NonVoting.LivenessProbe = rs.LivenessProbe
				sts.Name = "some-name-rs0-nv"
				sts.Labels[naming.LabelKubernetesComponent] = naming.ComponentNonVoting
				sts.Spec.Selector.MatchLabels[naming.LabelKubernetesComponent] = naming.ComponentNonVoting
				for i := range tc.pods {
					tc.pods[i].Labels[naming.LabelKubernetesComponent] = naming.ComponentNonVoting
				}
				// every voter is available
				voters := mockReadyReplsetSts("some-name-rs0", "some-namespace", "some-name", "rs0", "mongod", 3)
				voters.Spec.Selector = &metav1.LabelSelector{MatchLabels: maps.Clone(voters.Labels)}
				objs = append(objs, voters)
			}
			objs = append(objs, sts)
			for i := range tc.pods {
				objs = append(objs, &tc.pods[i])
			}
			provider := &primaryMongoProvider{primary: tc.primary}
			r := buildFakeClient(objs...)
			r.mongoClientProvider = provider

			err := r.smartUpdate(t.Context(), cr, sts, rs, smartUpdateGroup(t, cr, rs, sts))
			if tc.wantErrMsg != "" {
				require.EqualError(t, err, tc.wantErrMsg)
			} else {
				require.NoError(t, err)
			}

			for _, pod := range tc.pods {
				getErr := r.client.Get(t.Context(), client.ObjectKeyFromObject(&pod), new(corev1.Pod))
				if slices.Contains(tc.wantDeleted, pod.Name) {
					assert.True(t, k8serrors.IsNotFound(getErr), "pod %s should be deleted", pod.Name)
				} else {
					assert.NoError(t, getErr, "pod %s should be kept", pod.Name)
				}
			}
			assert.Equal(t, tc.wantEvents, provider.events)
		})
	}
}

type primaryMongoProvider struct {
	primary string
	next    string
	events  []string
}

func (p *primaryMongoProvider) Mongo(_ context.Context, _ *api.PerconaServerMongoDB, _ *api.ReplsetSpec, _ api.SystemUserRole, _ ...mongo.ConfigOption) (mongo.Client, error) {
	return &primaryMongoClient{Client: mongoFake.NewClient(), p: p}, nil
}

func (p *primaryMongoProvider) Mongos(_ context.Context, _ *api.PerconaServerMongoDB, _ api.SystemUserRole, _ ...mongo.ConfigOption) (mongo.Client, error) {
	return mongoFake.NewClient(), nil
}

func (p *primaryMongoProvider) Standalone(_ context.Context, _ *api.PerconaServerMongoDB, _ api.SystemUserRole, host string, _ bool, _ ...mongo.ConfigOption) (mongo.Client, error) {
	pod, _, _ := strings.Cut(host, ".")
	return &primaryMongoClient{Client: mongoFake.NewClient(), p: p, pod: pod}, nil
}

type primaryMongoClient struct {
	mongo.Client
	p   *primaryMongoProvider
	pod string
}

func (c *primaryMongoClient) IsMaster(context.Context) (*mongo.IsMasterResp, error) {
	return &mongo.IsMasterResp{IsMaster: c.pod == c.p.primary}, nil
}

func (c *primaryMongoClient) Freeze(context.Context, int) error {
	c.p.events = append(c.p.events, "freeze "+c.pod)
	return nil
}

func (c *primaryMongoClient) StepDown(context.Context, int, bool) error {
	c.p.events = append(c.p.events, "stepdown "+c.p.primary)
	c.p.primary = c.p.next
	return nil
}

type stepDownForceProvider struct {
	primaryMongoProvider
	force []bool
}

func (p *stepDownForceProvider) Mongo(context.Context, *api.PerconaServerMongoDB, *api.ReplsetSpec, api.SystemUserRole, ...mongo.ConfigOption) (mongo.Client, error) {
	return &stepDownForceClient{Client: mongoFake.NewClient(), p: p}, nil
}

type stepDownForceClient struct {
	mongo.Client
	p *stepDownForceProvider
}

func (c *stepDownForceClient) StepDown(_ context.Context, _ int, force bool) error {
	c.p.force = append(c.p.force, force)
	return nil
}

// TestStepDownPrimaryForce covers when the step-down is forced: only if no
// other member can take the primary over, so there is nothing to wait for.
func TestStepDownPrimaryForce(t *testing.T) {
	tests := map[string]struct {
		rs   *api.ReplsetSpec
		want bool
	}{
		"a single mongod": {
			rs:   &api.ReplsetSpec{Name: "rs0", Size: new(int32(1))},
			want: true,
		},
		"three mongods": {
			rs:   &api.ReplsetSpec{Name: "rs0", Size: new(int32(3))},
			want: false,
		},
		"a single mongod and a hidden member, which votes but can't be elected": {
			rs: &api.ReplsetSpec{Name: "rs0", Size: new(int32(1)),
				Hidden: api.HiddenSpec{Enabled: true, Size: 1}},
			want: true,
		},
		"one primary-eligible instance among priority 0 voters": {
			rs: &api.ReplsetSpec{Name: "rs0", Instances: []api.InstanceSpec{
				{Name: "hot", Replicas: 1},
				{Name: "cold", Replicas: 2, RSConfig: &api.MemberConfigSpec{Priority: new(int32(0))}},
			}},
			want: true,
		},
		"primary-eligible instances in different groups": {
			rs: &api.ReplsetSpec{Name: "rs0", Instances: []api.InstanceSpec{
				{Name: "a", Replicas: 1},
				{Name: "b", Replicas: 1},
			}},
			want: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaServerMongoDB{Name: "some-name", Namespace: "some-namespace"}
			set, err := membergroup.Resolve(cr, tt.rs)
			require.NoError(t, err)

			provider := new(stepDownForceProvider)
			r := buildFakeClient(cr)
			r.mongoClientProvider = provider

			require.NoError(t, r.stepDownPrimary(t.Context(), cr, tt.rs, set))
			assert.Equal(t, []bool{tt.want}, provider.force)
		})
	}
}

func TestSmartUpdateMissingClaims(t *testing.T) {
	data, journal := config.MongodDataVolClaimName, config.MongodJournalVolClaimName

	tests := map[string]struct {
		component string
		primary   string
		next      string
		// hiddenReady adds two hidden voters, this many of them ready.
		hiddenReady *int32
		wantEvents  []string
	}{
		"updates with a hidden voter down that quorum can spare": {
			component:   naming.ComponentMongod,
			hiddenReady: new(int32(1)),
			wantEvents:  []string{"delete some-name-rs0-0", "delete some-name-rs0-1", "delete some-name-rs0-2"},
		},
		"waits with more hidden voters down than quorum can spare": {
			component:   naming.ComponentMongod,
			hiddenReady: new(int32(0)),
		},
		"steps down a low ordinal primary before updating it": {
			component: naming.ComponentMongod,
			primary:   "some-name-rs0-0",
			next:      "some-name-rs0-1",
			wantEvents: []string{
				"stepdown some-name-rs0-0",
				"delete some-name-rs0-0",
				"stepdown some-name-rs0-1",
				"delete some-name-rs0-1",
				"delete some-name-rs0-2",
			},
		},
		"external primary updates every pod in ordinal order": {
			component:  naming.ComponentMongod,
			wantEvents: []string{"delete some-name-rs0-0", "delete some-name-rs0-1", "delete some-name-rs0-2"},
		},
		"updates the primary last": {
			component: naming.ComponentMongod,
			primary:   "some-name-rs0-2",
			next:      "some-name-rs0-0",
			wantEvents: []string{
				"delete some-name-rs0-0",
				"delete some-name-rs0-1",
				"stepdown some-name-rs0-2",
				"delete some-name-rs0-2",
			},
		},
		"non-voting members update in ordinal order": {
			component:  naming.ComponentNonVoting,
			wantEvents: []string{"delete some-name-rs0-0", "delete some-name-rs0-1", "delete some-name-rs0-2"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			rs := &api.ReplsetSpec{Name: "rs0", Size: new(int32(3)), LivenessProbe: &api.LivenessProbeExtended{}, TerminationGracePeriodSeconds: new(int64(1))}
			rs.LivenessProbe.InitialDelaySeconds = 10
			if tt.component == naming.ComponentNonVoting {
				rs.NonVoting = api.NonVotingSpec{Enabled: true, Size: 3}
				rs.NonVoting.LivenessProbe = rs.LivenessProbe
			}

			pods := []corev1.Pod{claimRolloutPod(2, data), claimRolloutPod(0, data), claimRolloutPod(1, data)}
			members := map[string]api.ReplsetMemberStatus{}
			for _, pod := range pods {
				pod.Labels[naming.LabelKubernetesComponent] = tt.component
				members[pod.Name] = api.ReplsetMemberStatus{}
			}

			cr := &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion:      version.Version(),
					UpdateStrategy: api.SmartUpdateStatefulSetStrategyType,
					Replsets:       []*api.ReplsetSpec{rs},
				},
				Status: api.PerconaServerMongoDBStatus{
					Replsets: map[string]api.ReplsetStatus{"rs0": {Initialized: true, Members: members}},
				},
			}

			sts := claimRolloutSts(3)
			sts.Labels[naming.LabelKubernetesComponent] = tt.component

			objs := []client.Object{cr, sts}
			for i := range pods {
				objs = append(objs, &pods[i])
			}
			if tt.hiddenReady != nil {
				rs.Hidden = api.HiddenSpec{Enabled: true, Size: 2}
				hidden := mockReadyReplsetSts("some-name-rs0-hidden", "some-namespace", "some-name", "rs0", naming.ComponentHidden, *tt.hiddenReady)
				hidden.Spec.Selector = &metav1.LabelSelector{MatchLabels: maps.Clone(hidden.Labels)}
				objs = append(objs, hidden)
				for i := range *tt.hiddenReady {
					objs = append(objs, mockReadyReplsetPod("some-name-rs0-hidden-"+strconv.Itoa(int(i)), "some-namespace", "some-name", "rs0", naming.ComponentHidden))
				}
			}

			provider := &primaryMongoProvider{primary: tt.primary, next: tt.next}
			r := buildFakeClient(objs...)
			r.mongoClientProvider = provider
			r.client = interceptorClient(t, r.client, func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if err := c.Delete(ctx, obj, opts...); err != nil {
					return err
				}
				provider.events = append(provider.events, "delete "+obj.GetName())

				ordinal, err := strconv.Atoi(obj.GetLabels()[appsv1.PodIndexLabel])
				require.NoError(t, err)

				restarted := claimRolloutPod(ordinal, data, journal)
				restarted.Labels[naming.LabelKubernetesComponent] = tt.component
				restarted.Labels["controller-revision-hash"] = sts.Status.UpdateRevision
				restarted.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: naming.ContainerMongod, Ready: true}}
				return c.Create(ctx, &restarted)
			})

			require.NoError(t, r.smartUpdate(t.Context(), cr, sts, rs, smartUpdateGroup(t, cr, rs, sts)))
			assert.Equal(t, tt.wantEvents, provider.events)
		})
	}
}

func TestWaitPodRestartIgnoresStatusConflict(t *testing.T) {
	t.Parallel()

	pod := &corev1.Pod{
		Name:      "some-name-rs0-0",
		Namespace: "some-namespace",
		Labels:    map[string]string{"controller-revision-hash": "rev-2"},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: naming.ContainerMongod, Ready: true}},
		},
	}
	existing := &api.PerconaServerMongoDB{Name: "some-name", Namespace: "some-namespace"}
	existing.Spec.Replsets = []*api.ReplsetSpec{{Name: "rs0", Size: new(int32(3))}}
	r := buildFakeClient(existing, pod)
	ctx := t.Context()

	cr := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), cr))

	edited := cr.DeepCopy()
	edited.Annotations = map[string]string{"foo": "bar"}
	require.NoError(t, r.client.Update(ctx, edited))

	assert.NoError(t, r.waitPodRestart(ctx, cr, "rev-2", pod.DeepCopy(), 3))
}

func TestWaitPodRestartStopsStatusUpdatesAfterConflict(t *testing.T) {
	t.Parallel()

	pod := &corev1.Pod{Name: "some-name-rs0-0", Namespace: "some-namespace"}
	existing := &api.PerconaServerMongoDB{Name: "some-name", Namespace: "some-namespace"}
	existing.Spec.Replsets = []*api.ReplsetSpec{{Name: "rs0", Size: new(int32(3))}}
	r := buildFakeClient(existing, pod)
	ctx := t.Context()

	cr := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), cr))

	edited := cr.DeepCopy()
	edited.Annotations = map[string]string{"foo": "bar"}
	require.NoError(t, r.client.Update(ctx, edited))

	statusWrites := 0
	r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			statusWrites++
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	err := r.waitPodRestart(ctx, cr, "rev-2", pod.DeepCopy(), 3)
	require.EqualError(t, err, "reach pod wait limit")
	assert.Equal(t, 1, statusWrites)
}

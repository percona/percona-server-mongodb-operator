package perconaservermongodb

import (
	"maps"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

func TestStepDownDecision(t *testing.T) {
	t.Parallel()

	stalled := errors.Wrap(mongo.ErrReplicationStalled, "no electable secondary applied oplog in 30s")
	timeout := errors.Wrap(mongo.ErrCatchUpTimeout, "in 2m0s, lag 1h0m0s")
	readErr := errors.New("get replset status: connection refused")

	cases := []struct {
		name         string
		waitErr      error
		sslChanged   bool
		notMember    string
		wantForce    bool
		wantPostpone string
		wantErr      error
		// reasonAsked is whether the members must be checked
		reasonAsked bool
	}{
		{name: "secondary caught up"},
		{name: "secondary caught up after SSL change", sslChanged: true},
		{name: "no other electable member", waitErr: mongo.ErrNoOtherElectableMember, wantForce: true},
		{name: "no other electable member after SSL change", waitErr: mongo.ErrNoOtherElectableMember, sslChanged: true, wantForce: true},
		{
			name:       "stalled after SSL change, members are fine",
			waitErr:    stalled,
			sslChanged: true,
			wantForce:  true, reasonAsked: true,
		},
		{
			name:       "stalled after SSL change, a member is not working",
			waitErr:    stalled,
			sslChanged: true,
			notMember:  "rs0-2 is RECOVERING", reasonAsked: true,
			wantPostpone: "rs0-2 is RECOVERING",
		},
		{name: "stalled without SSL change", waitErr: stalled, wantPostpone: "no electable secondary applied oplog in 30s"},
		{name: "timeout", waitErr: timeout, wantPostpone: "lag 1h0m0s"},
		{name: "timeout after SSL change is not forced", waitErr: timeout, sslChanged: true, wantPostpone: "lag 1h0m0s"},
		{name: "replset state can't be read", waitErr: readErr, wantErr: readErr},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			asked := false
			force, postpone, err := stepDownDecision(tt.waitErr, tt.sslChanged, func() string {
				asked = true
				return tt.notMember
			})

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantForce, force)
			if tt.wantPostpone == "" {
				assert.Empty(t, postpone)
			} else {
				assert.Contains(t, postpone, tt.wantPostpone)
				assert.False(t, force, "a postponed step down is never forced")
			}
			assert.Equal(t, tt.reasonAsked, asked)
		})
	}
}

func TestIsSSLChanged(t *testing.T) {
	t.Parallel()

	sfs := func(ssl, internal string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				naming.AnnotationSSLHash:         ssl,
				naming.AnnotationSSLInternalHash: internal,
			}},
		}}}
	}
	pod := func(ssl, internal string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			naming.AnnotationSSLHash:         ssl,
			naming.AnnotationSSLInternalHash: internal,
		}}}
	}

	cases := []struct {
		name string
		sfs  *appsv1.StatefulSet
		pod  *corev1.Pod
		want bool
	}{
		{name: "same hashes", sfs: sfs("a", "b"), pod: pod("a", "b")},
		{name: "ssl hash changed", sfs: sfs("a2", "b"), pod: pod("a", "b"), want: true},
		{name: "internal ssl hash changed", sfs: sfs("a", "b2"), pod: pod("a", "b"), want: true},
		{name: "pod without the hashes is outdated", sfs: sfs("a", "b"), pod: &corev1.Pod{}, want: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, isSSLChanged(tt.sfs, tt.pod))
		})
	}
}

// membersFixture is a replset with three data pods, a non-voting, a hidden and an arbiter pod,
// and an external data node and an external arbiter.
func membersFixture() (*api.PerconaServerMongoDB, *api.ReplsetSpec, []client.Object) {
	const ns, crName = "ns", "cluster"

	rs := &api.ReplsetSpec{
		Name:      "rs0",
		Size:      3,
		NonVoting: api.NonVotingSpec{Enabled: true, Size: 1},
		Hidden:    api.HiddenSpec{Enabled: true, Size: 1},
		Arbiter:   api.Arbiter{Enabled: true, Size: 1},
		ExternalNodes: []*api.ExternalNode{
			{Host: "ext-data.example.com", Port: 27017, Priority: 0, Votes: 0},
			{Host: "ext-arbiter.example.com:27018", ArbiterOnly: true},
		},
	}
	cr := &api.PerconaServerMongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: ns},
		Spec: api.PerconaServerMongoDBSpec{
			ClusterServiceDNSMode: api.DNSModeInternal,
			Replsets:              []*api.ReplsetSpec{rs},
		},
	}

	var objs []client.Object
	for _, c := range []struct {
		component string
		pods      []string
	}{
		{naming.ComponentMongod, []string{"cluster-rs0-0", "cluster-rs0-1", "cluster-rs0-2"}},
		{naming.ComponentNonVoting, []string{"cluster-rs0-nv-0"}},
		{naming.ComponentHidden, []string{"cluster-rs0-hidden-0"}},
		{naming.ComponentArbiter, []string{"cluster-rs0-arbiter-0"}},
	} {
		objs = append(objs, mockReadyReplsetSts("sts-"+c.component, ns, crName, "rs0", c.component, int32(len(c.pods))))
		for _, name := range c.pods {
			objs = append(objs, mockReadyReplsetPod(name, ns, crName, "rs0", c.component))
		}
	}

	return cr, rs, objs
}

// healthyStatuses is the replset status every member reports of itself when it is a working secondary.
func healthyStatuses() map[string]mongo.Status {
	statuses := map[string]mongo.Status{}
	for _, name := range []string{"cluster-rs0-0", "cluster-rs0-2", "cluster-rs0-nv-0", "cluster-rs0-hidden-0", "ext-data"} {
		statuses[name] = memberStatus(mongo.MemberStateSecondary)
	}
	return statuses
}

func memberStatus(state mongo.MemberState) mongo.Status {
	return mongo.Status{MyState: state, Members: []*mongo.Member{{Name: "member", Self: true, State: state}}}
}

func TestReplsetMembers(t *testing.T) {
	t.Parallel()

	cr, rs, objs := membersFixture()
	r := buildFakeClient(objs...)

	members, err := r.replsetMembers(t.Context(), cr, rs, "cluster-rs0-1")
	require.NoError(t, err)

	names := make([]string, 0, len(members))
	for _, m := range members {
		names = append(names, m.name)
	}
	assert.ElementsMatch(t, []string{
		"cluster-rs0-0", "cluster-rs0-2", "cluster-rs0-nv-0", "cluster-rs0-hidden-0", "ext-data.example.com:27017",
	}, names, "all data bearing members but the primary and the arbiters")

	for _, m := range members {
		if m.name == "ext-data.example.com:27017" {
			assert.Equal(t, m.name, m.host, "an external node is reached at its own address")
			continue
		}
		assert.Equal(t, psmdb.GetAddr(cr, m.name, "rs0", rs.GetPort()), m.host)
	}
}

func TestStepDownPrimary(t *testing.T) {
	t.Parallel()

	stalled := errors.Wrap(mongo.ErrReplicationStalled, "no electable secondary applied oplog in 30s")
	timeout := errors.Wrap(mongo.ErrCatchUpTimeout, "in 2m0s, lag 1h0m0s")
	boom := errors.New("get replset status: connection refused")

	with := func(update func(*primaryMongoProvider)) func() *primaryMongoProvider {
		return func() *primaryMongoProvider {
			p := &primaryMongoProvider{
				primary:     "cluster-rs0-1",
				statuses:    healthyStatuses(),
				connectErrs: map[string]error{},
				statusErrs:  map[string]error{},
			}
			update(p)
			return p
		}
	}

	cases := []struct {
		name       string
		crVersion  string
		sslChanged bool
		provider   func() *primaryMongoProvider

		wantStepped   bool
		wantForces    []bool
		wantErr       string
		wantPostponed string
	}{
		{
			name:      "before 1.24.0 the primary is stepped down without waiting",
			crVersion: "1.23.0",
			provider:  with(func(p *primaryMongoProvider) { p.waitErr = timeout }),

			wantStepped: true,
			wantForces:  []bool{false},
		},
		{
			name:      "caught up secondary, the step down is not forced",
			crVersion: "1.24.0",
			provider:  with(func(*primaryMongoProvider) {}),

			wantStepped: true,
			wantForces:  []bool{false},
		},
		{
			name:      "no other electable member, the step down is forced",
			crVersion: "1.24.0",
			provider:  with(func(p *primaryMongoProvider) { p.waitErr = mongo.ErrNoOtherElectableMember }),

			wantStepped: true,
			wantForces:  []bool{true},
		},
		{
			name:      "catch up timeout postpones",
			crVersion: "1.24.0",
			provider:  with(func(p *primaryMongoProvider) { p.waitErr = timeout }),

			wantPostponed: "in 2m0s",
		},
		{
			name:      "stall without an SSL change postpones",
			crVersion: "1.24.0",
			provider:  with(func(p *primaryMongoProvider) { p.waitErr = stalled }),

			wantPostponed: "no electable secondary applied oplog",
		},
		{
			name:       "stall after an SSL change with working members is forced",
			crVersion:  "1.24.0",
			sslChanged: true,
			provider:   with(func(p *primaryMongoProvider) { p.waitErr = stalled }),

			wantStepped: true,
			wantForces:  []bool{true},
		},
		{
			name:       "stall after an SSL change postpones when a member is REMOVED",
			crVersion:  "1.24.0",
			sslChanged: true,
			provider: with(func(p *primaryMongoProvider) {
				p.waitErr = stalled
				p.statusErrs["cluster-rs0-2"] = errors.Wrap(mongo.ErrInvalidReplsetConfig, "get replset status")
			}),

			wantPostponed: "cluster-rs0-2 does not see itself in the replset config (REMOVED)",
		},
		{
			name:       "stall after an SSL change postpones when a hidden member is down",
			crVersion:  "1.24.0",
			sslChanged: true,
			provider: with(func(p *primaryMongoProvider) {
				p.waitErr = stalled
				p.connectErrs["cluster-rs0-hidden-0"] = errors.New("connection refused")
			}),

			wantPostponed: "can't connect to cluster-rs0-hidden-0",
		},
		{
			name:       "stall after an SSL change postpones when an external node is not a secondary",
			crVersion:  "1.24.0",
			sslChanged: true,
			provider: with(func(p *primaryMongoProvider) {
				p.waitErr = stalled
				p.statuses["ext-data"] = memberStatus(mongo.MemberStateRecovering)
			}),

			wantPostponed: "ext-data.example.com:27017 is RECOVERING",
		},
		{
			name:       "stall after an SSL change postpones when a member status can't be read",
			crVersion:  "1.24.0",
			sslChanged: true,
			provider: with(func(p *primaryMongoProvider) {
				p.waitErr = stalled
				p.statusErrs["cluster-rs0-nv-0"] = boom
			}),

			wantPostponed: "can't get replset status of cluster-rs0-nv-0",
		},
		{
			name:      "a failed read of the replset is an error",
			crVersion: "1.24.0",
			provider:  with(func(p *primaryMongoProvider) { p.waitErr = boom }),

			wantErr: "wait secondary catch up: get replset status: connection refused",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cr, rs, objs := membersFixture()
			cr.Spec.CRVersion = tt.crVersion

			provider := tt.provider()
			recorder := events.NewFakeRecorder(10)
			r := buildFakeClient(objs...)
			r.mongoClientProvider = provider
			r.recorder = recorder

			sfs := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "cluster-rs0"}}
			sfs.Spec.Template.Annotations = map[string]string{naming.AnnotationSSLHash: "a", naming.AnnotationSSLInternalHash: "b"}
			primary := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cluster-rs0-1", Annotations: maps.Clone(sfs.Spec.Template.Annotations)}}
			if tt.sslChanged {
				primary.Annotations[naming.AnnotationSSLHash] = "old"
			}

			stepped, err := r.stepDownPrimary(t.Context(), cr, sfs, rs, primary)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantStepped, stepped)
			assert.Equal(t, tt.wantForces, provider.forces)

			if tt.wantPostponed == "" {
				assert.Empty(t, recorder.Events, "no event when the primary is not postponed")
				return
			}
			require.Len(t, recorder.Events, 1)
			event := <-recorder.Events
			assert.Contains(t, event, "SmartUpdatePostponed")
			assert.Contains(t, event, tt.wantPostponed)
		})
	}
}

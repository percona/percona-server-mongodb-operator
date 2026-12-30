package perconaservermongodb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
)

func instanceShrinkCR(t *testing.T) *api.PerconaServerMongoDB {
	t.Helper()
	return instanceCR(t, "shrink-cr", "shrink", []api.InstanceSpec{
		voting("hot", 3),
		nonVotingInst("analytics", 1),
		{Name: "arb", Replicas: 1, RSConfig: &api.MemberConfigSpec{
			ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}},
	}, unsafeSize)
}

// A shrink of an instance group outlives its statefulset, which is
// orphan-deleted to change its claim template. Its state must survive the
// stale-state cleanup at the start of every reconcile.
func TestClearStalePVCShrinkStatesInstanceGroups(t *testing.T) {
	t.Parallel()

	cr := instanceShrinkCR(t)
	rs := cr.Spec.Replsets[0]
	hot := naming.GroupStatefulSetName(cr, rs, "hot")
	analytics := naming.GroupStatefulSetName(cr, rs, "analytics")
	removed := naming.GroupStatefulSetName(cr, rs, "cold")

	state := api.PVCShrinkState{Phase: "secondaries", TargetSize: "3Gi"}
	for _, name := range []string{hot, analytics, removed} {
		cr.SetPVCShrinkState(name, state)
	}

	clearStalePVCShrinkStates(t.Context(), cr, cr.Spec.Replsets)

	_, ok := cr.GetPVCShrinkState(hot)
	assert.True(t, ok, "a live instance group keeps its shrink state")
	_, ok = cr.GetPVCShrinkState(analytics)
	assert.True(t, ok, "a live non-voting instance group keeps its shrink state")
	_, ok = cr.GetPVCShrinkState(removed)
	assert.False(t, ok, "a removed instance group loses its shrink state")
}

// Health checks of two groups see the same heartbeats, so only one statefulset
// of a replset shrinks at a time, whichever groups they run.
func TestShrinkingReplsetStatefulSetInstanceGroups(t *testing.T) {
	t.Parallel()

	cr := instanceShrinkCR(t)
	rs := cr.Spec.Replsets[0]
	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)

	hot := resolveGroup(t, cr, rs, "hot")
	analytics := resolveGroup(t, cr, rs, "analytics")
	cr.SetPVCShrinkState(analytics.STSName, api.PVCShrinkState{Phase: "secondaries", TargetSize: "3Gi"})

	sc := shrinkContext{
		cr:            cr,
		sts:           newStatefulSet(cr.Namespace, hot.STSName, hot.Labels, sizeOf("3Gi")),
		replset:       rs,
		set:           set,
		group:         &hot,
		isRSComponent: true,
	}
	other, err := shrinkingReplsetStatefulSet(sc)
	require.NoError(t, err)
	assert.Equal(t, analytics.STSName, other)

	assert.True(t, replsetPVCShrinkInProgress(cr, set))
}

// An instance group gets no log or journal claim yet: reconciling it twice must
// not orphan-delete its statefulset to "remove" claims it never had.
func TestRecreateStsForStorageIgnoresInstanceGroups(t *testing.T) {
	t.Parallel()

	cr := instanceShrinkCR(t)
	rs := cr.Spec.Replsets[0]
	r := buildFakeClient(append([]client.Object{cr}, tlsSecrets(cr, nil)...)...)

	for _, name := range []string{"hot", "arb"} {
		group := resolveGroup(t, cr, rs, name)
		assert.Nil(t, group.LogStorage, name)
		assert.Nil(t, group.JournalStorage, name)

		for range 2 {
			sts, err := r.reconcileStatefulSet(t.Context(), cr, rs, group)
			require.NoError(t, err, name)
			for _, vct := range sts.Spec.VolumeClaimTemplates {
				assert.NotEqual(t, config.MongodLogVolClaimName, vct.Name, name)
				assert.NotEqual(t, config.MongodJournalVolClaimName, vct.Name, name)
			}
		}

		err := r.client.Get(t.Context(), client.ObjectKey{Name: group.STSName, Namespace: cr.Namespace}, new(appsv1.StatefulSet))
		require.NoError(t, err, "statefulset %s must not be deleted", group.STSName)
	}
}

// The statefulset of a shrinking group is orphan-deleted while its claim
// template changes. The replset must stay in Init rather than read as Ready
// from the statefulsets that are left.
func TestRsStatusInitWhileShrinkingStatefulSetIsGone(t *testing.T) {
	t.Parallel()

	cr := instanceShrinkCR(t)
	rs := cr.Spec.Replsets[0]
	hot := resolveGroup(t, cr, rs, "hot")
	analytics := resolveGroup(t, cr, rs, "analytics")

	// only the non-shrinking group's statefulset exists
	sts := newStatefulSet(cr.Namespace, analytics.STSName, analytics.Labels, sizeOf("3Gi"))
	r := buildFakeClient(cr, sts)
	cr.SetPVCShrinkState(hot.STSName, api.PVCShrinkState{Phase: "secondaries", TargetSize: "3Gi"})

	status, err := r.rsStatus(t.Context(), cr, rs)
	require.NoError(t, err)
	assert.Equal(t, api.AppStateInit, status.Status)
}

func sizeOf(q string) resource.Quantity { return resource.MustParse(q) }

package perconaservermongodb

import (
	"context"
	"io"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestRestoreBootstrapReplicas(t *testing.T) {
	t.Parallel()

	full := &api.ReplsetSpec{
		Name:      "rs0",
		Size:      3,
		Arbiter:   api.Arbiter{Enabled: true, Size: 1},
		Hidden:    api.HiddenSpec{Enabled: true, Size: 1},
		NonVoting: api.NonVotingSpec{Enabled: true, Size: 2},
	}
	listed := map[string]string{naming.AnnotationRestoreBootstrap: "cfg,rs0"}

	tests := map[string]struct {
		crVersion   string
		annotations map[string]string
		rs          *api.ReplsetSpec
		component   string
		current     *appsv1.StatefulSet
		expected    int32
		ok          bool
	}{
		"mongod starts a majority": {
			annotations: listed,
			rs:          full,
			component:   naming.ComponentMongod,
			expected:    3, ok: true,
		},
		"config server starts a majority": {
			annotations: listed,
			rs:          full,
			component:   api.ConfigReplSetName,
			expected:    3, ok: true,
		},
		"arbiter waits": {
			annotations: listed,
			rs:          full,
			component:   naming.ComponentArbiter,
			expected:    0, ok: true,
		},
		"hidden waits": {
			annotations: listed,
			rs:          full,
			component:   naming.ComponentHidden,
			expected:    0, ok: true,
		},
		"non-voting is not capped": {
			annotations: listed,
			rs:          full,
			component:   naming.ComponentNonVoting,
		},
		"search is not capped": {
			annotations: listed,
			rs:          full,
			component:   naming.ComponentSearch,
		},
		"replset not listed": {
			annotations: map[string]string{naming.AnnotationRestoreBootstrap: "cfg"},
			rs:          full,
			component:   naming.ComponentMongod,
		},
		"no annotation": {
			rs:        full,
			component: naming.ComponentMongod,
		},
		"older crVersion": {
			crVersion:   "1.23.0",
			annotations: listed,
			rs:          full,
			component:   naming.ComponentMongod,
		},
		"listed single member starts its member": {
			annotations: listed,
			rs:          &api.ReplsetSpec{Name: "rs0", Size: 1},
			component:   naming.ComponentMongod,
		},
		"listed two members start both": {
			annotations: listed,
			rs:          &api.ReplsetSpec{Name: "rs0", Size: 2},
			component:   naming.ComponentMongod,
		},
		"capped statefulset stays capped": {
			annotations: listed,
			rs:          full,
			component:   naming.ComponentMongod,
			current:     stsWithReplicas(3),
			expected:    3, ok: true,
		},
		"running statefulset is not scaled down": {
			annotations: listed,
			rs:          full,
			component:   naming.ComponentMongod,
			current:     stsWithReplicas(4),
		},
		"running arbiter is not scaled down": {
			annotations: listed,
			rs:          full,
			component:   naming.ComponentArbiter,
			current:     stsWithReplicas(1),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			crVersion := tt.crVersion
			if crVersion == "" {
				crVersion = "1.24.0"
			}
			cr := &api.PerconaServerMongoDB{Spec: api.PerconaServerMongoDBSpec{CRVersion: crVersion}}

			replicas, ok := restoreBootstrapReplicas(cr, tt.annotations, tt.rs, tt.component, tt.current)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.expected, replicas)
		})
	}
}

func stsWithReplicas(replicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &replicas}}
}

// The restore controller annotates the cluster, then deletes the statefulsets. A
// reconcile that read the cluster from the cache before the annotation must still
// recreate the statefulset with a majority only.
func TestReconcileStatefulSetRestoreBootstrap(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		annotated bool
		replicas  int32 // replicas of the existing statefulset, 0 means none
		expected  int32
	}{
		"stale cluster recreates the statefulset with a majority": {
			annotated: true,
			expected:  2,
		},
		"no bootstrap creates every member": {
			expected: 3,
		},
		"capped statefulset stays capped": {
			annotated: true,
			replicas:  2,
			expected:  2,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			const ns = "restore-bootstrap"

			cr, err := readDefaultCR(ns+"-cr", ns)
			require.NoError(t, err)
			cr.Spec.CRVersion = "1.24.0"
			require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))

			rs := cr.Spec.Replset("rs0")
			require.EqualValues(t, 3, rs.Size)
			ls := naming.MongodLabels(cr, rs)

			stored := cr.DeepCopy()
			if tt.annotated {
				stored.Annotations = map[string]string{naming.AnnotationRestoreBootstrap: "rs0"}
			}
			objs := append([]client.Object{stored}, tlsSecrets(cr, nil)...)
			if tt.replicas > 0 {
				objs = append(objs, &appsv1.StatefulSet{
					Name:      naming.MongodStatefulSetName(cr, rs),
					Namespace: ns,
					Spec:      appsv1.StatefulSetSpec{Replicas: &tt.replicas},
				})
				// The cluster in memory is as fresh as the one on the API server here.
				cr.Annotations = stored.Annotations
			}
			r := buildFakeClient(objs...)

			_, err = r.reconcileStatefulSet(ctx, cr, rs, ls)
			require.NoError(t, err)

			sts := new(appsv1.StatefulSet)
			require.NoError(t, r.client.Get(ctx, client.ObjectKey{Namespace: ns, Name: naming.MongodStatefulSetName(cr, rs)}, sts))
			assert.Equal(t, tt.expected, *sts.Spec.Replicas)
		})
	}
}

type rsStatusClient struct {
	mongo.Client
	status mongo.Status
	err    error
}

func (c *rsStatusClient) RSStatus(context.Context) (mongo.Status, error) {
	return c.status, c.err
}

func (c *rsStatusClient) Disconnect(context.Context) error { return nil }

type rsStatusProvider struct {
	cli mongo.Client
	err error
}

func (p *rsStatusProvider) Mongo(context.Context, *api.PerconaServerMongoDB, *api.ReplsetSpec, api.SystemUserRole, ...mongo.ConfigOption) (mongo.Client, error) {
	return p.cli, p.err
}

func (p *rsStatusProvider) Mongos(context.Context, *api.PerconaServerMongoDB, api.SystemUserRole, ...mongo.ConfigOption) (mongo.Client, error) {
	return nil, errors.New("unexpected mongos connection")
}

func (p *rsStatusProvider) Standalone(context.Context, *api.PerconaServerMongoDB, api.SystemUserRole, string, bool, ...mongo.ConfigOption) (mongo.Client, error) {
	return nil, errors.New("unexpected standalone connection")
}

func TestRestoreBootstrapInProgress(t *testing.T) {
	t.Parallel()

	primary := &mongo.Member{Name: "rs0-0:27017", State: mongo.MemberStatePrimary}
	committed := &mongo.StatusOptimes{
		LastCommittedOpTime: &mongo.Optime{Timestamp: bson.Timestamp{T: 1796671450, I: 1}, Term: 3},
	}
	mustNotConnect := &rsStatusProvider{err: errors.New("must not connect")}

	tests := map[string]struct {
		annotation string
		size       int32
		crashing   bool
		provider   *rsStatusProvider
		inProgress bool
		err        string
		remaining  string // annotation after the call, "" means removed
		condition  bool
	}{
		"no annotation": {
			size:     3,
			provider: mustNotConnect,
		},
		"not listed": {
			annotation: "rs1",
			size:       3,
			provider:   mustNotConnect,
			remaining:  "rs1",
		},
		"listed but no bootstrap needed": {
			annotation: "rs0",
			size:       1,
			provider:   mustNotConnect,
		},
		"no connection yet": {
			annotation: "rs0",
			size:       3,
			provider:   &rsStatusProvider{err: errors.New("connection refused")},
			inProgress: true,
			remaining:  "rs0",
			condition:  true,
		},
		"rs status fails": {
			annotation: "rs0",
			size:       3,
			provider:   &rsStatusProvider{cli: &rsStatusClient{err: errors.New("not yet")}},
			inProgress: true,
			remaining:  "rs0",
			condition:  true,
		},
		"primary without a committed write": {
			annotation: "rs0",
			size:       3,
			provider: &rsStatusProvider{cli: &rsStatusClient{status: mongo.Status{
				Members: []*mongo.Member{primary},
				Optimes: &mongo.StatusOptimes{LastCommittedOpTime: &mongo.Optime{Term: -1}},
			}}},
			inProgress: true,
			remaining:  "rs0",
			condition:  true,
		},
		"pod in CrashLoopBackOff": {
			annotation: "rs0",
			size:       3,
			crashing:   true,
			provider:   mustNotConnect,
			inProgress: true,
			err:        "CrashLoopBackOff",
			remaining:  "rs0",
			condition:  true,
		},
		"committed write finishes the bootstrap": {
			annotation: "rs0,rs1",
			size:       3,
			provider: &rsStatusProvider{cli: &rsStatusClient{status: mongo.Status{
				Members: []*mongo.Member{primary},
				Optimes: committed,
			}}},
			inProgress: true,
			remaining:  "rs1",
			condition:  true,
		},
		"last replset clears the condition": {
			annotation: "rs0",
			size:       3,
			provider: &rsStatusProvider{cli: &rsStatusClient{status: mongo.Status{
				Members: []*mongo.Member{primary},
				Optimes: committed,
			}}},
			inProgress: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := &api.PerconaServerMongoDB{Name: "some-name", Namespace: "ns"}
			if tt.annotation != "" {
				cr.Annotations = map[string]string{naming.AnnotationRestoreBootstrap: tt.annotation}
			}
			cr.Spec.CRVersion = "1.24.0"
			cr.Spec.Replsets = []*api.ReplsetSpec{{Name: "rs0", Size: tt.size}, {Name: "rs1", Size: 3}}
			rs := cr.Spec.Replsets[0]

			objs := []client.Object{cr.DeepCopy()}
			if tt.crashing {
				pod := fakeMongodPod(cr, rs, "some-name-rs0-1")
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
				}
				objs = append(objs, fakeStatefulset(cr, rs, 2, "rev", naming.ComponentMongod), pod)
			}

			r := buildFakeClient(objs...)
			r.mongoClientProvider = tt.provider
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))

			got, err := r.restoreBootstrapInProgress(t.Context(), cr, rs)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.inProgress, got)

			stored := new(api.PerconaServerMongoDB)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), stored))
			assert.Equal(t, tt.remaining, stored.Annotations[naming.AnnotationRestoreBootstrap])
			assert.Equal(t, tt.condition, cr.Status.FindCondition(api.ConditionTypeRestoreBootstrap) != nil)
		})
	}
}

func TestFinishRestoreBootstrap(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		annotation string
		finished   string
		patchErr   error
		expected   string
		removed    bool
	}{
		"keeps the other replsets": {
			annotation: "cfg,rs0,rs1",
			finished:   "rs0",
			expected:   "rs1,cfg",
		},
		"last replset removes the annotation": {
			annotation: "rs0",
			finished:   "rs0",
			removed:    true,
		},
		"drops replsets that are gone from the spec": {
			annotation: "rs0,old",
			finished:   "rs0",
			removed:    true,
		},
		"failed patch keeps the annotation": {
			annotation: "rs0,rs1",
			finished:   "rs0",
			patchErr:   errors.New("conflict"),
			expected:   "rs0,rs1",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := &api.PerconaServerMongoDB{
				Name:        "some-name",
				Namespace:   "ns",
				Annotations: map[string]string{naming.AnnotationRestoreBootstrap: tt.annotation},
			}
			cr.Spec.CRVersion = "1.24.0"
			cr.Spec.Replsets = []*api.ReplsetSpec{{Name: "rs0", Size: 3}, {Name: "rs1", Size: 3}}
			cr.Spec.Sharding.Enabled = true
			cr.Spec.Sharding.ConfigsvrReplSet = &api.ReplsetSpec{Name: api.ConfigReplSetName, Size: 3, ClusterRole: api.ClusterRoleConfigSvr}

			r := buildFakeClient(cr.DeepCopy())
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
			if tt.patchErr != nil {
				r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						return tt.patchErr
					},
				})
			}

			err := r.finishRestoreBootstrap(t.Context(), cr, tt.finished)
			if tt.patchErr != nil {
				require.ErrorIs(t, err, tt.patchErr)
			} else {
				require.NoError(t, err)
			}

			got := new(api.PerconaServerMongoDB)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
			value, ok := got.Annotations[naming.AnnotationRestoreBootstrap]
			assert.Equal(t, !tt.removed, ok)
			assert.Equal(t, tt.expected, value)
			assert.Equal(t, value, cr.Annotations[naming.AnnotationRestoreBootstrap], "in-memory CR matches the stored one")
		})
	}
}

func TestReconcileClusterWaitsForRestoreBootstrap(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	tests := map[string]struct {
		crashing bool
		state    api.AppState
		err      string
	}{
		"waits without a reconfig": {
			state: api.AppStateInit,
		},
		"crashing pod is an error": {
			crashing: true,
			state:    api.AppStateError,
			err:      "CrashLoopBackOff",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			provider := &initMongoClientProvider{clusterAdminErr: errors.New("dial: no reachable servers")}
			r, cr, rs := setupReplsetInitTest(t, provider, &replsetInitExecRecorder{})
			rs.Size = 3
			cr.Annotations = map[string]string{naming.AnnotationRestoreBootstrap: rs.Name}
			if tt.crashing {
				pod := fakeMongodPod(cr, rs, cr.Name+"-"+rs.Name+"-1")
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
				}
				require.NoError(t, r.client.Create(t.Context(), pod))
			}

			state, members, err := r.reconcileCluster(t.Context(), cr, rs, nil)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.state, state)
			assert.Nil(t, members)
			assert.False(t, cr.Status.Replsets[rs.Name].Initialized, "the replset is not initialized during the bootstrap")
		})
	}
}

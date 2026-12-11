package perconaservermongodb

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	mongoFake "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo/fake"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestSortPodsByOrdinal(t *testing.T) {
	t.Parallel()

	ordinalPod := func(i int) corev1.Pod {
		return corev1.Pod{
			Name:   "pod-" + strconv.Itoa(i),
			Labels: map[string]string{appsv1.PodIndexLabel: strconv.Itoa(i)},
		}
	}

	testCases := []struct {
		desc        string
		pods        []corev1.Pod
		expectedOrd []string
		less        func(i, j int) bool
	}{
		{
			desc: "ascending",
			pods: []corev1.Pod{
				ordinalPod(0),
				ordinalPod(1),
				ordinalPod(2),
				ordinalPod(3),
				ordinalPod(4),
				ordinalPod(5),
				ordinalPod(6),
				ordinalPod(7),
				ordinalPod(8),
				ordinalPod(9),
				ordinalPod(10),
			},
			expectedOrd: []string{
				"pod-0",
				"pod-1",
				"pod-2",
				"pod-3",
				"pod-4",
				"pod-5",
				"pod-6",
				"pod-7",
				"pod-8",
				"pod-9",
				"pod-10",
			},
			less: func(i, j int) bool {
				return i < j
			},
		},
		{
			desc: "descending",
			pods: []corev1.Pod{
				ordinalPod(0),
				ordinalPod(1),
				ordinalPod(2),
				ordinalPod(3),
				ordinalPod(4),
				ordinalPod(5),
				ordinalPod(6),
				ordinalPod(7),
				ordinalPod(8),
				ordinalPod(9),
				ordinalPod(10),
			},
			expectedOrd: []string{
				"pod-10",
				"pod-9",
				"pod-8",
				"pod-7",
				"pod-6",
				"pod-5",
				"pod-4",
				"pod-3",
				"pod-2",
				"pod-1",
				"pod-0",
			},
			less: func(i, j int) bool {
				return i > j
			},
		},
	}

	for _, tc := range testCases {
		in := tc.pods
		sortPodsByOrdinal(in, tc.less)
		for i := range in {
			if in[i].Name != tc.expectedOrd[i] {
				t.Errorf("%s: expected pod at index %d to be %s, got %s", tc.desc, i, tc.expectedOrd[i], in[i].Name)
			}
		}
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

	rs := &api.ReplsetSpec{Name: "rs0", Size: 3, LivenessProbe: new(api.LivenessProbeExtended)}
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
	if err := r.smartUpdate(ctx, cr, sts, rs); err != nil {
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
			rs := &api.ReplsetSpec{Name: "rs0", Size: 3, LivenessProbe: &api.LivenessProbeExtended{}}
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

			err := r.smartUpdate(t.Context(), cr, sts, rs)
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
		pods        []corev1.Pod
		objs        []client.Object
		pvcShrink   bool
		primary     string
		waitErr     error
		wantErrMsg  string
		wantDeleted []string
		wantEvents  []string
	}{
		"postponed step down keeps the primary missing the claim": {
			pods:    []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
			primary: "some-name-rs0-0",
			waitErr: mongo.ErrCatchUpTimeout,
		},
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
		"statefulset short of a pod recreates the lowest pod missing the claim": {
			pods:        []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
			wantErrMsg:  "wait pod restart: reach pod wait limit",
			wantDeleted: []string{"some-name-rs0-0"},
		},
		"primary missing the claim is stepped down before it is recreated": {
			pods:        []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data)},
			primary:     "some-name-rs0-0",
			wantErrMsg:  "wait pod restart: reach pod wait limit",
			wantDeleted: []string{"some-name-rs0-0"},
			wantEvents:  []string{"stepdown some-name-rs0-0"},
		},
		"all pods present waits for replset members": {
			pods: []corev1.Pod{claimRolloutPod(0, data), claimRolloutPod(1, data), claimRolloutPod(2, data)},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rs := &api.ReplsetSpec{Name: "rs0", Size: 3, LivenessProbe: &api.LivenessProbeExtended{}}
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
			objs := append([]client.Object{cr, sts}, tc.objs...)
			for i := range tc.pods {
				objs = append(objs, &tc.pods[i])
			}
			provider := &primaryMongoProvider{primary: tc.primary, waitErr: tc.waitErr}
			r := buildFakeClient(objs...)
			r.mongoClientProvider = provider

			err := r.smartUpdate(t.Context(), cr, sts, rs)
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

	// waitErr is what WaitSecondaryCatchUp returns.
	waitErr error
	// forces holds the force flag of every step down.
	forces []bool
	// connectErrs, statusErrs and statuses are per member, by pod name or external host:port, for the clients
	// opened with Standalone. A member without an entry gets the fake client's answers.
	connectErrs map[string]error
	statusErrs  map[string]error
	statuses    map[string]mongo.Status
}

func (p *primaryMongoProvider) Mongo(_ context.Context, _ *api.PerconaServerMongoDB, _ *api.ReplsetSpec, _ api.SystemUserRole, _ ...mongo.ConfigOption) (mongo.Client, error) {
	return &primaryMongoClient{Client: mongoFake.NewClient(), p: p}, nil
}

func (p *primaryMongoProvider) Mongos(_ context.Context, _ *api.PerconaServerMongoDB, _ api.SystemUserRole, _ ...mongo.ConfigOption) (mongo.Client, error) {
	return mongoFake.NewClient(), nil
}

func (p *primaryMongoProvider) Standalone(_ context.Context, _ *api.PerconaServerMongoDB, _ api.SystemUserRole, host string, _ bool, _ ...mongo.ConfigOption) (mongo.Client, error) {
	pod, _, _ := strings.Cut(host, ".")
	if err := p.connectErrs[pod]; err != nil {
		return nil, err
	}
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

func (c *primaryMongoClient) WaitSecondaryCatchUp(context.Context, time.Duration, time.Duration, time.Duration) error {
	return c.p.waitErr
}

func (c *primaryMongoClient) RSStatus(ctx context.Context) (mongo.Status, error) {
	if err := c.p.statusErrs[c.pod]; err != nil {
		return mongo.Status{}, err
	}
	if status, ok := c.p.statuses[c.pod]; ok {
		return status, nil
	}
	return c.Client.RSStatus(ctx)
}

func (c *primaryMongoClient) StepDown(_ context.Context, _ int, force bool) error {
	c.p.forces = append(c.p.forces, force)
	c.p.events = append(c.p.events, "stepdown "+c.p.primary)
	c.p.primary = c.p.next
	return nil
}

func TestSmartUpdateMissingClaims(t *testing.T) {
	data, journal := config.MongodDataVolClaimName, config.MongodJournalVolClaimName

	tests := map[string]struct {
		component  string
		primary    string
		next       string
		waitErr    error
		wantEvents []string
	}{
		"postponed step down keeps the primary": {
			component: naming.ComponentMongod,
			primary:   "some-name-rs0-0",
			next:      "some-name-rs0-1",
			waitErr:   mongo.ErrCatchUpTimeout,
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
			rs := &api.ReplsetSpec{Name: "rs0", Size: 3, LivenessProbe: &api.LivenessProbeExtended{}, TerminationGracePeriodSeconds: new(int64(1))}
			rs.LivenessProbe.InitialDelaySeconds = 10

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

			provider := &primaryMongoProvider{primary: tt.primary, next: tt.next, waitErr: tt.waitErr}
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

			require.NoError(t, r.smartUpdate(t.Context(), cr, sts, rs))
			assert.Equal(t, tt.wantEvents, provider.events)
		})
	}
}

func TestSmartUpdatePostponesPrimaryStepDown(t *testing.T) {
	data, journal := config.MongodDataVolClaimName, config.MongodJournalVolClaimName

	tests := map[string]struct {
		waitErr     error
		wantDeleted []string
		wantEvents  []string
		wantErrMsg  string
	}{
		"secondaries caught up steps the primary down and updates it": {
			wantDeleted: []string{"some-name-rs0-0"},
			wantEvents:  []string{"stepdown some-name-rs0-0"},
			wantErrMsg:  "failed to apply changes: wait pod restart: reach pod wait limit",
		},
		"lagging secondaries keep the primary": {
			waitErr: mongo.ErrCatchUpTimeout,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rs := &api.ReplsetSpec{Name: "rs0", Size: 3, LivenessProbe: &api.LivenessProbeExtended{}}
			rs.LivenessProbe.InitialDelaySeconds = 1

			// the secondaries are updated, the primary is the only pod left
			pods := []corev1.Pod{claimRolloutPod(0, data, journal), claimRolloutPod(1, data, journal), claimRolloutPod(2, data, journal)}
			for _, i := range []int{1, 2} {
				pods[i].Labels["controller-revision-hash"] = "new-revision"
				pods[i].Status.ContainerStatuses = []corev1.ContainerStatus{{Name: naming.ContainerMongod, Ready: true}}
			}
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
			sts.Status.ObservedGeneration = 3

			objs := []client.Object{cr, sts}
			for i := range pods {
				objs = append(objs, &pods[i])
			}
			provider := &primaryMongoProvider{primary: "some-name-rs0-0", waitErr: tc.waitErr}
			r := buildFakeClient(objs...)
			r.mongoClientProvider = provider

			err := r.smartUpdate(t.Context(), cr, sts, rs)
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
			assert.Equal(t, tc.wantEvents, provider.events)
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
	existing.Spec.Replsets = []*api.ReplsetSpec{{Name: "rs0", Size: 3}}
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
	existing.Spec.Replsets = []*api.ReplsetSpec{{Name: "rs0", Size: 3}}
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

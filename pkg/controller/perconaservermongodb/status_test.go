package perconaservermongodb

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	cmscheme "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned/scheme"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake" // nolint
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	mcs "sigs.k8s.io/mcs-api/pkg/apis/v1alpha1"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	fakeBackup "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup/fake"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	faketls "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls/fake"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

var testScheme = sync.OnceValue(func() *runtime.Scheme {
	s := runtime.NewScheme()

	if err := scheme.AddToScheme(s); err != nil {
		panic(err)
	}

	s.AddKnownTypes(api.SchemeGroupVersion,
		new(api.PerconaServerMongoDB),
		new(api.PerconaServerMongoDBBackup),
		new(api.PerconaServerMongoDBBackupList),
		new(api.PerconaServerMongoDBRestore),
		new(api.PerconaServerMongoDBRestoreList),
		new(mcs.ServiceExport),
		new(mcs.ServiceExportList),
		new(mcs.ServiceImport),
		new(mcs.ServiceImportList),
	)

	if err := cmscheme.AddToScheme(s); err != nil {
		panic(err)
	}

	metav1.AddToGroupVersion(s, api.SchemeGroupVersion)

	return s
})

// creates a fake client to mock API calls with the mock objects
func buildFakeClient(objs ...client.Object) *ReconcilePerconaServerMongoDB {
	s := testScheme()

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(objs...).Build()

	return &ReconcilePerconaServerMongoDB{
		client:                 cl,
		apiReader:              cl,
		scheme:                 s,
		lockers:                newLockStore(),
		recorder:               &events.FakeRecorder{},
		newPBM:                 fakeBackup.NewPBM,
		newCertManagerCtrlFunc: faketls.NewCertManagerController,
		pvcUsageBackoff:        testPVCUsageBackoff,
		podRestartPoll:         testPodRestartPoll,
		discovery:              fakeDiscovery(true),
	}
}

// fakeDiscovery serves core v1 pods, with the pods/resize subresource if resize is true.
func fakeDiscovery(resize bool) discovery.DiscoveryInterfaceWithContext {
	resources := []metav1.APIResource{{Name: "pods"}, {Name: "pods/status"}}
	if resize {
		resources = append(resources, metav1.APIResource{Name: "pods/resize"})
	}
	return &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: resources,
	}}}}
}

func mockReadyReplsetSts(name, namespace, crName, rsName, component string, replicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		Name:      name,
		Namespace: namespace,
		Labels: map[string]string{
			naming.LabelKubernetesInstance:  crName,
			naming.LabelKubernetesReplset:   rsName,
			naming.LabelKubernetesComponent: component,
		},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: api.SchemeGroupVersion.String(),
			Kind:       "PerconaServerMongoDB",
			Name:       crName,
			Controller: new(true),
		}},
		Status: appsv1.StatefulSetStatus{
			ReadyReplicas:     replicas,
			UpdatedReplicas:   replicas,
			CurrentReplicas:   replicas,
			AvailableReplicas: replicas,
		},
	}
}

func mockReadyReplsetPod(name, namespace, crName, rsName, component string) *corev1.Pod {
	return &corev1.Pod{
		Name:      name,
		Namespace: namespace,
		Labels: map[string]string{
			naming.LabelKubernetesName:      "percona-server-mongodb",
			naming.LabelKubernetesManagedBy: "percona-server-mongodb-operator",
			naming.LabelKubernetesPartOf:    "percona-server-mongodb",
			naming.LabelKubernetesInstance:  crName,
			naming.LabelKubernetesReplset:   rsName,
			naming.LabelKubernetesComponent: component,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.ContainersReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
}

func TestUpdateStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		cr            *api.PerconaServerMongoDB
		reconcileErr  error
		clusterState  api.AppState
		expectedState api.AppState
		runtimeObjs   []client.Object
	}{
		{
			name: "single replset-initializing",
			cr: &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					Replsets: []*api.ReplsetSpec{
						{
							Name: "rs0",
							Size: new(int32(3)),
						},
					},
					Sharding: api.Sharding{
						Enabled: false,
					},
				},
			},
			clusterState:  api.AppStateInit,
			expectedState: api.AppStateInit,
		},
		{
			name: "single replset-reconcile error",
			cr: &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					Replsets: []*api.ReplsetSpec{
						{
							Name: "rs0",
							Size: new(int32(3)),
						},
					},
					Sharding: api.Sharding{
						Enabled: false,
					},
				},
			},
			reconcileErr:  fmt.Errorf("test"),
			clusterState:  api.AppStateInit,
			expectedState: api.AppStateError,
		},
		{
			name: "single replset-ready",
			cr: &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					Replsets: []*api.ReplsetSpec{
						{
							Name: "rs0",
							Size: new(int32(3)),
						},
					},
					Sharding: api.Sharding{
						Enabled: false,
					},
					Backup: api.BackupSpec{
						Enabled: false,
					},
				},
				Status: api.PerconaServerMongoDBStatus{
					Host: "some-name-rs0.some-namespace",
				},
			},
			clusterState:  api.AppStateReady,
			expectedState: api.AppStateReady,
			runtimeObjs: []client.Object{
				mockReadyReplsetSts("some-name-rs0", "some-namespace", "some-name", "rs0", "mongod", 3),
				mockReadyReplsetPod("some-name-rs0-0", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-1", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-2", "some-namespace", "some-name", "rs0", "mongod"),
			},
		},
		{
			name: "single replset-backup version is empty",
			cr: &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					Replsets: []*api.ReplsetSpec{
						{
							Name: "rs0",
							Size: new(int32(3)),
						},
					},
					Sharding: api.Sharding{
						Enabled: false,
					},
					Backup: api.BackupSpec{
						Enabled: true,
					},
				},
				Status: api.PerconaServerMongoDBStatus{
					Host: "some-name-rs0.some-namespace",
				},
			},
			clusterState:  api.AppStateReady,
			expectedState: api.AppStateInit,
			runtimeObjs: []client.Object{
				mockReadyReplsetSts("some-name-rs0", "some-namespace", "some-name", "rs0", "mongod", 3),
				mockReadyReplsetPod("some-name-rs0-0", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-1", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-2", "some-namespace", "some-name", "rs0", "mongod"),
			},
		},
		{
			name: "single replset-no storages",
			cr: &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					Replsets: []*api.ReplsetSpec{
						{
							Name: "rs0",
							Size: new(int32(3)),
						},
					},
					Sharding: api.Sharding{
						Enabled: false,
					},
					Backup: api.BackupSpec{
						Enabled: true,
					},
				},
				Status: api.PerconaServerMongoDBStatus{
					Host:          "some-name-rs0.some-namespace",
					BackupVersion: "2.12.0",
				},
			},
			clusterState:  api.AppStateReady,
			expectedState: api.AppStateReady,
			runtimeObjs: []client.Object{
				mockReadyReplsetSts("some-name-rs0", "some-namespace", "some-name", "rs0", "mongod", 3),
				mockReadyReplsetPod("some-name-rs0-0", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-1", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-2", "some-namespace", "some-name", "rs0", "mongod"),
			},
		},
		{
			name: "single replset-backup config hash is empty",
			cr: &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					Replsets: []*api.ReplsetSpec{
						{
							Name: "rs0",
							Size: new(int32(3)),
						},
					},
					Sharding: api.Sharding{
						Enabled: false,
					},
					Backup: api.BackupSpec{
						Enabled: true,
						Storages: map[string]api.BackupStorageSpec{
							"s3": api.BackupStorageSpec{
								S3: api.BackupStorageS3Spec{
									Bucket: "operator-testing",
								},
							},
						},
					},
				},
				Status: api.PerconaServerMongoDBStatus{
					Host:          "some-name-rs0.some-namespace",
					BackupVersion: "2.12.0",
				},
			},
			clusterState:  api.AppStateReady,
			expectedState: api.AppStateInit,
			runtimeObjs: []client.Object{
				mockReadyReplsetSts("some-name-rs0", "some-namespace", "some-name", "rs0", "mongod", 3),
				mockReadyReplsetPod("some-name-rs0-0", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-1", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-2", "some-namespace", "some-name", "rs0", "mongod"),
			},
		},
		{
			name: "single replset-PBM is ready",
			cr: &api.PerconaServerMongoDB{
				Name:      "some-name",
				Namespace: "some-namespace",
				Spec: api.PerconaServerMongoDBSpec{
					Replsets: []*api.ReplsetSpec{
						{
							Name: "rs0",
							Size: new(int32(3)),
						},
					},
					Sharding: api.Sharding{
						Enabled: false,
					},
					Backup: api.BackupSpec{
						Enabled: true,
						Storages: map[string]api.BackupStorageSpec{
							"s3": api.BackupStorageSpec{
								S3: api.BackupStorageS3Spec{
									Bucket: "operator-testing",
								},
							},
						},
					},
				},
				Status: api.PerconaServerMongoDBStatus{
					Host:             "some-name-rs0.some-namespace",
					BackupVersion:    "2.12.0",
					BackupConfigHash: "9a8a1b4b11b0605c99c5f7575a5c83be0a2567115984ee0046b50f80a3503eb5",
				},
			},
			clusterState:  api.AppStateReady,
			expectedState: api.AppStateReady,
			runtimeObjs: []client.Object{
				mockReadyReplsetSts("some-name-rs0", "some-namespace", "some-name", "rs0", "mongod", 3),
				mockReadyReplsetPod("some-name-rs0-0", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-1", "some-namespace", "some-name", "rs0", "mongod"),
				mockReadyReplsetPod("some-name-rs0-2", "some-namespace", "some-name", "rs0", "mongod"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := append([]client.Object{tt.cr}, tt.runtimeObjs...)
			r := buildFakeClient(objs...)
			err := r.updateStatus(t.Context(), tt.cr, tt.reconcileErr, tt.clusterState)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedState, tt.cr.Status.State)
		})
	}
}

func TestWriteStatusRecreatedCR(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "some-name", Namespace: "some-namespace"}
	r := buildFakeClient(existing)
	ctx := t.Context()

	stale := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))
	require.NoError(t, r.client.Delete(ctx, stale.DeepCopy()))
	require.NoError(t, r.client.Create(ctx, &api.PerconaServerMongoDB{Name: "some-name", Namespace: "some-namespace"}))

	stale.Status.Replsets = map[string]api.ReplsetStatus{"rs0": {Initialized: true}}
	err := r.writeStatus(ctx, stale)
	require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)

	got := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
	assert.Empty(t, got.Status.Replsets)
}

// The reconcile keeps using cr after a status write, so its in-memory spec defaults must survive it.
func TestWriteStatusKeepsInMemorySpec(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	r := buildFakeClient(existing)
	ctx := t.Context()

	cr := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), cr))
	readAt := cr.ResourceVersion
	cr.Spec.Image = "defaulted-image"
	cr.Status.State = api.AppStateReady

	require.NoError(t, r.writeStatus(ctx, cr))

	assert.Equal(t, "defaulted-image", cr.Spec.Image)
	assert.NotEqual(t, readAt, cr.ResourceVersion)

	got := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
	assert.Equal(t, api.AppStateReady, got.Status.State)
	assert.Empty(t, got.Spec.Image)
	assert.Equal(t, got.ResourceVersion, cr.ResourceVersion)
}

// A reconcile can start from a cached CR that misses the PVC shrink state
// written by the previous reconcile. Its status write must fail instead of
// dropping or rolling back that state.
func TestWriteStatusKeepsNewerPVCShrinkState(t *testing.T) {
	t.Parallel()

	rs0Progress := api.PVCShrinkState{TargetSize: "30Gi", Phase: "secondaries", ProcessedPods: []string{"sh-rs0-2"}, PrimaryPod: "sh-rs0-0"}
	rs1Started := api.PVCShrinkState{TargetSize: "30Gi", Phase: "secondaries", ProcessedPods: []string{}, PrimaryPod: "sh-rs1-0"}

	tests := map[string]struct {
		staleShrink map[string]api.PVCShrinkState
	}{
		"stale copy without shrink state": {
			staleShrink: nil,
		},
		"stale copy with older shrink progress": {
			staleShrink: map[string]api.PVCShrinkState{
				"sh-rs0": {TargetSize: "30Gi", Phase: "secondaries", ProcessedPods: []string{}, PrimaryPod: "sh-rs0-0"},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
			r := buildFakeClient(existing)
			ctx := t.Context()

			stale := &api.PerconaServerMongoDB{}
			require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))

			current := stale.DeepCopy()
			current.Status.PVCShrink = map[string]api.PVCShrinkState{"sh-rs0": rs0Progress, "sh-rs1": rs1Started}
			require.NoError(t, r.client.Status().Update(ctx, current))

			stale.Status.PVCShrink = tt.staleShrink
			stale.Status.State = api.AppStateInit
			err := r.writeStatus(ctx, stale)
			require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)

			got := &api.PerconaServerMongoDB{}
			require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
			assert.Equal(t, current.Status.PVCShrink, got.Status.PVCShrink)
		})
	}
}

func TestWriteStatusRemovesFinishedPVCShrinkState(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	existing.Status.PVCShrink = map[string]api.PVCShrinkState{
		"sh-rs0": {TargetSize: "30Gi", Phase: "primary", PrimaryPod: "sh-rs0-0"},
		"sh-rs1": {TargetSize: "30Gi", Phase: "secondaries", PrimaryPod: "sh-rs1-0"},
	}
	r := buildFakeClient(existing)
	ctx := t.Context()

	cr := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), cr))
	cr.ClearPVCShrinkState("sh-rs0")

	require.NoError(t, r.writeStatus(ctx, cr))

	got := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
	assert.Equal(t, map[string]api.PVCShrinkState{"sh-rs1": existing.Status.PVCShrink["sh-rs1"]}, got.Status.PVCShrink)
}

func fakeVolumeSpec(t *testing.T) *api.VolumeSpec {
	q, err := resource.ParseQuantity("1Gi")
	if err != nil {
		t.Fatal(err)
	}
	return &api.VolumeSpec{
		PersistentVolumeClaim: api.PVCSpec{
			PersistentVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceStorage: q,
					},
				},
			},
		},
	}
}

func TestConnectionEndpoint(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cr := &api.PerconaServerMongoDB{
		Name: "psmdb-mock", Namespace: "psmdb",
		Spec: api.PerconaServerMongoDBSpec{
			Image:     "some-image",
			CRVersion: version.Version(),
			Replsets: []*api.ReplsetSpec{
				{
					Name:       "rs0",
					Size:       new(int32(3)),
					VolumeSpec: fakeVolumeSpec(t),
				},
			},
			Sharding: api.Sharding{Enabled: false},
		},
	}

	tests := []struct {
		name        string
		cr          *api.PerconaServerMongoDB
		expected    string
		withoutPods bool
	}{
		{
			name:     "test connection endpoint",
			cr:       cr.DeepCopy(),
			expected: "psmdb-mock-rs0.psmdb.svc.cluster.local",
		},
		{
			name: "cluster-ip expose",
			cr: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Expose.Enabled = true
				cr.Spec.Replsets[0].Expose.ExposeType = corev1.ServiceTypeClusterIP
			}),
			expected: "psmdb-mock-rs0-0.psmdb-mock-rs0.psmdb.svc.cluster.local:27017,psmdb-mock-rs0-1.psmdb-mock-rs0.psmdb.svc.cluster.local:27017,psmdb-mock-rs0-2.psmdb-mock-rs0.psmdb.svc.cluster.local:27017",
		},
		{
			name: "load balancer expose without pods",
			cr: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Expose.Enabled = true
				cr.Spec.Replsets[0].Expose.ExposeType = corev1.ServiceTypeLoadBalancer
			}),
			withoutPods: true,
			expected:    "",
		},
		{
			name: "load balancer expose",
			cr: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Expose.Enabled = true
				cr.Spec.Replsets[0].Expose.ExposeType = corev1.ServiceTypeLoadBalancer
			}),
			expected: "some-ip:0,some-ip:0,some-ip:0",
		},
		{
			name: "load balancer expose with multicluster",
			cr: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].Expose.Enabled = true
				cr.Spec.Replsets[0].Expose.ExposeType = corev1.ServiceTypeLoadBalancer
				cr.Spec.MultiCluster.Enabled = true
				cr.Spec.MultiCluster.DNSSuffix = "some-dns-suffix"
			}),
			expected: "psmdb-mock-rs0-0.psmdb.some-dns-suffix:27017,psmdb-mock-rs0-1.psmdb.some-dns-suffix:27017,psmdb-mock-rs0-2.psmdb.some-dns-suffix:27017",
		},
		{
			name: "load balancer expose for sharding",
			cr: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Sharding.Enabled = true
				cr.Spec.Sharding.Mongos = &api.MongosSpec{
					Size: 3,
					Expose: api.MongosExpose{
						Expose: api.Expose{
							ExposeType: corev1.ServiceTypeLoadBalancer,
						},
					},
				}
				cr.Spec.Sharding.ConfigsvrReplSet = &api.ReplsetSpec{
					Size:       new(int32(3)),
					VolumeSpec: fakeVolumeSpec(t),
				}
			}),
			expected: "mongos-ip:27017",
		},
		{
			name: "cluster ip expose for sharding",
			cr: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Sharding.Enabled = true
				cr.Spec.Sharding.Mongos = &api.MongosSpec{
					Size: 3,
					Expose: api.MongosExpose{
						Expose: api.Expose{
							ExposeType: corev1.ServiceTypeClusterIP,
						},
					},
				}
				cr.Spec.Sharding.ConfigsvrReplSet = &api.ReplsetSpec{
					Size:       new(int32(3)),
					VolumeSpec: fakeVolumeSpec(t),
				}
			}),
			expected: "psmdb-mock-mongos.psmdb.svc.cluster.local:27017",
		},
		{
			name: "loadbalancer expose for sharding with service per pod",
			cr: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Sharding.Enabled = true
				cr.Spec.Sharding.Mongos = &api.MongosSpec{
					Size: 3,
					Expose: api.MongosExpose{
						ServicePerPod: true,
						Expose: api.Expose{
							ExposeType: corev1.ServiceTypeLoadBalancer,
						},
					},
				}
				cr.Spec.Sharding.ConfigsvrReplSet = &api.ReplsetSpec{
					Size:       new(int32(3)),
					VolumeSpec: fakeVolumeSpec(t),
				}
			}),
			expected: "mongos-ip:27017,mongos-ip:27017,mongos-ip:27017",
		},
		{
			name: "cluster ip expose for sharding with service per pod",
			cr: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Sharding.Enabled = true
				cr.Spec.Sharding.Mongos = &api.MongosSpec{
					Size: 3,
					Expose: api.MongosExpose{
						ServicePerPod: true,
						Expose: api.Expose{
							ExposeType: corev1.ServiceTypeClusterIP,
						},
					},
				}
				cr.Spec.Sharding.ConfigsvrReplSet = &api.ReplsetSpec{
					Size:       new(int32(3)),
					VolumeSpec: fakeVolumeSpec(t),
				}
			}),
			expected: "psmdb-mock-mongos-0.psmdb.svc.cluster.local:27017,psmdb-mock-mongos-1.psmdb.svc.cluster.local:27017,psmdb-mock-mongos-2.psmdb.svc.cluster.local:27017",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := tt.cr
			if err := cr.CheckNSetDefaults(ctx, version.PlatformKubernetes); err != nil {
				t.Fatal(err)
			}
			obj := []client.Object{cr}

			if !tt.withoutPods {
				pods := fakePodsForRS(cr, cr.Spec.Replsets[0])
				obj = append(obj, pods...)
				if cr.Spec.Replsets[0].Expose.Enabled {
					services := []client.Object{}
					for _, pod := range pods {
						services = append(services, fakeSvc(pod.GetName(), pod.GetNamespace(), cr.Spec.Replsets[0].Expose.ExposeType, "some-ip", "some-hostname"))
					}
					obj = append(obj, services...)
					if cr.Spec.MultiCluster.Enabled {
						for _, svc := range services {
							obj = append(obj, &mcs.ServiceImport{
								Name:      svc.GetName(),
								Namespace: svc.GetNamespace(),
							})
						}
					}
				}
			}

			if cr.Spec.Sharding.Enabled {
				pods := fakePodsForMongos(cr)
				obj = append(obj, pods...)
				if cr.Spec.Sharding.Mongos.Expose.ServicePerPod {
					for _, pod := range pods {
						obj = append(obj, fakeSvc(pod.GetName(), pod.GetNamespace(), cr.Spec.Sharding.Mongos.Expose.ExposeType, "mongos-ip", "mongos-hostname"))
					}
				} else {
					obj = append(obj, fakeSvc(cr.Name+"-mongos", cr.Namespace, corev1.ServiceTypeLoadBalancer, "mongos-ip", "mongos-hostname"))
				}
			}

			r := buildFakeClient(obj...)
			endpoint, err := r.connectionEndpoint(ctx, cr)
			if err != nil {
				t.Fatal(err)
			}
			if endpoint != tt.expected {
				t.Fatalf("connectionEndpoint got %s, want %s", endpoint, tt.expected)
			}
		})
	}
}

func fakeSvc(name, namespace string, svcType corev1.ServiceType, ip, hostname string) *corev1.Service {
	ingress := []corev1.LoadBalancerIngress{
		{
			IP:       ip,
			Hostname: hostname,
		},
	}
	clusterIP := ""
	if svcType == corev1.ServiceTypeClusterIP {
		clusterIP = ip
		ingress = nil
	}
	return &corev1.Service{
		Name:      name,
		Namespace: namespace,
		Spec: corev1.ServiceSpec{
			Type:      svcType,
			ClusterIP: clusterIP,
			Ports: []corev1.ServicePort{
				{
					Name: "mongos",
					Port: 27017,
				},
			},
		},
		Status: corev1.ServiceStatus{
			LoadBalancer: corev1.LoadBalancerStatus{
				Ingress: ingress,
			},
		},
	}
}

// builds the group's StatefulSet and its pods with the set
// rolling out updateRevision and every pod still labeled podRevision.
func groupAtRevision(
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	g membergroup.Group,
	updateRevision, podRevision string,
	updatedReplicas int32,
) []client.Object {
	sts := groupSTS(cr, rs, g, g.Replicas, g.Replicas)
	sts.Status.UpdateRevision = updateRevision
	sts.Status.UpdatedReplicas = updatedReplicas

	objs := []client.Object{sts}
	for i := range int(g.Replicas) {
		pod := groupPod(cr, rs, g, i)
		pod.Labels["controller-revision-hash"] = podRevision
		objs = append(objs, pod)
	}
	return objs
}

func TestIsAwaitingSmartUpdate(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cr := &api.PerconaServerMongoDB{
		Name:       "psmdb-mock",
		Namespace:  "psmdb",
		Generation: 1,
		Spec: api.PerconaServerMongoDBSpec{
			Backup: api.BackupSpec{
				Enabled: false,
			},
			CRVersion: version.Version(),
			Image:     "percona/percona-server-mongodb:latest",
			Replsets: []*api.ReplsetSpec{
				{
					Name:       "rs0",
					Size:       new(int32(3)),
					VolumeSpec: fakeVolumeSpec(t),
				},
			},
			UpdateStrategy: api.SmartUpdateStatefulSetStrategyType,
			UpgradeOptions: api.UpgradeOptions{
				SetFCV: true,
			},
			Sharding: api.Sharding{Enabled: false},
		},
		Status: api.PerconaServerMongoDBStatus{
			MongoVersion:       "4.2",
			ObservedGeneration: 1,
			State:              api.AppStateReady,
			MongoImage:         "percona/percona-server-mongodb:4.0",
		},
	}
	sts := fakeStatefulset(cr, cr.Spec.Replsets[0], cr.Spec.Replsets[0].GetMongodSize(), "some-revision", "mongod")
	pods := fakePodsForRS(cr, cr.Spec.Replsets[0])

	// An instances[] topology with a second group:w
	instCR := instanceCR(t, "psmdb-inst", "psmdb", []api.InstanceSpec{voting("mongod", 1), voting("hot", 1)},
		unsafeSize, func(c *api.PerconaServerMongoDB) {
			c.Spec.UpdateStrategy = api.SmartUpdateStatefulSetStrategyType
		})
	instRS := instCR.Spec.Replsets[0]
	instMongod := resolveGroup(t, instCR, instRS, "mongod")
	instHot := resolveGroup(t, instCR, instRS, "hot")

	// The missing-StatefulSet case below only proves anything if the absent
	// group is enumerated before the present one.
	instSet, err := membergroup.Resolve(instCR, instRS)
	require.NoError(t, err)
	require.Equal(t, []string{instHot.STSName, instMongod.STSName}, instSet.GetStatefulSetNames())

	unsharded, err := readDefaultCR("psmdb-unsharded", "psmdb")
	require.NoError(t, err)
	unsharded.Spec.UpdateStrategy = api.SmartUpdateStatefulSetStrategyType
	require.NoError(t, unsharded.CheckNSetDefaults(ctx, version.PlatformKubernetes))
	unsharded.Spec.Sharding.Enabled = false
	unshardedCfg := unsharded.Spec.Sharding.ConfigsvrReplSet
	unshardedCfgGroup := resolveGroup(t, unsharded, unshardedCfg, naming.GroupMongod)

	testCases := []struct {
		desc     string
		expected bool
		mock     func(cl client.Client) error
		cluster  *api.PerconaServerMongoDB
		objects  []client.Object
	}{
		{
			desc:     "smart update is disabled",
			expected: false,
			cluster: updateResource(cr.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Spec.UpdateStrategy = ""
			}),
		},
		{
			desc:     "statefulset has not changed",
			expected: false,
			mock: func(cl client.Client) error {
				for _, pod := range pods {
					labels := pod.GetLabels()
					labels["controller-revision-hash"] = "some-revision"
					pod.SetLabels(labels)
					if err := cl.Update(ctx, pod); err != nil {
						return err
					}
				}
				return nil
			},
			cluster: cr.DeepCopy(),
		},
		{
			desc:     "statefulset has changed, no pods updated",
			expected: true,
			mock: func(cl client.Client) error {
				for _, pod := range pods {
					labels := pod.GetLabels()
					labels["controller-revision-hash"] = "previous-revision"
					pod.SetLabels(labels)
					if err := cl.Update(ctx, pod); err != nil {
						return err
					}
				}
				fakeSts := sts.DeepCopyObject().(*appsv1.StatefulSet)
				fakeSts.Status.UpdatedReplicas = 0
				return cl.Status().Update(ctx, fakeSts)
			},
			cluster: cr.DeepCopy(),
		},
		{
			desc:     "statefulset has changed, some pods updated",
			expected: false,
			mock: func(cl client.Client) error {
				outdatedPod := pods[2]

				labels := outdatedPod.GetLabels()
				labels["controller-revision-hash"] = "previous-revision"
				outdatedPod.SetLabels(labels)
				if err := cl.Update(ctx, outdatedPod); err != nil {
					return err
				}
				fakeSts := sts.DeepCopyObject().(*appsv1.StatefulSet)
				fakeSts.Status.UpdatedReplicas = 2
				return cl.Status().Update(ctx, fakeSts)
			},
			cluster: cr.DeepCopy(),
		},
		{
			desc:     "a pending update in a non-base group is seen",
			expected: true,
			cluster:  instCR,
			objects: slices.Concat(
				groupAtRevision(instCR, instRS, instMongod, "rev-2", "rev-2", 1),
				groupAtRevision(instCR, instRS, instHot, "rev-2", "rev-1", 0),
			),
		},
		{
			desc:     "a missing statefulset does not hide a pending update in another group",
			expected: true,
			cluster:  instCR,
			objects:  groupAtRevision(instCR, instRS, instMongod, "rev-2", "rev-1", 0),
		},
		{
			desc:     "a configsvr statefulset is not enumerated while sharding is disabled",
			expected: false,
			cluster:  unsharded,
			objects:  groupAtRevision(unsharded, unshardedCfg, unshardedCfgGroup, "rev-2", "rev-1", 0),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			// Setup mocks
			objs := []client.Object{tc.cluster}
			if tc.objects != nil {
				objs = append(objs, tc.objects...)
			} else {
				objs = append(objs, sts)
				objs = append(objs, pods...)
			}
			r := buildFakeClient(objs...)
			if tc.mock != nil {
				err := tc.mock(r.client)
				assert.NoError(t, err)
			}

			actual, err := r.isAwaitingSmartUpdate(ctx, tc.cluster)
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, actual)
		})

	}
}

func TestImageUpgradeCondition(t *testing.T) {
	const (
		namespace   = "psmdb"
		clusterName = "psmdb-mock"
		newImage    = "example/new:1"
		oldImage    = "example/old:1"
	)

	cr := &api.PerconaServerMongoDB{
		Name:      clusterName,
		Namespace: namespace,
		Spec: api.PerconaServerMongoDBSpec{
			Replsets: []*api.ReplsetSpec{{Name: "rs0", Size: new(int32(1))}},
		},
	}

	labelsFor := func(component string) map[string]string {
		return map[string]string{
			naming.LabelKubernetesInstance:  clusterName,
			naming.LabelKubernetesComponent: component,
		}
	}
	containers := func(images map[string]string) []corev1.Container {
		cs := make([]corev1.Container, 0, len(images))
		for name, image := range images {
			cs = append(cs, corev1.Container{Name: name, Image: image})
		}
		return cs
	}
	sts := func(name, component string, images map[string]string, init map[string]string) *appsv1.StatefulSet {
		ls := labelsFor(component)
		initContainers := containers(init)
		return &appsv1.StatefulSet{
			Name:      name,
			Namespace: namespace,
			Labels:    ls,
			Spec: appsv1.StatefulSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: ls},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: ls},
					Spec: corev1.PodSpec{
						InitContainers: initContainers,
						Containers:     containers(images),
					},
				},
			},
		}
	}
	pod := func(name, component string, images map[string]string, init map[string]string) *corev1.Pod {
		return &corev1.Pod{
			Name:      name,
			Namespace: namespace,
			Labels:    labelsFor(component),
			Spec: corev1.PodSpec{
				InitContainers: containers(init),
				Containers:     containers(images),
			},
		}
	}

	tests := []struct {
		name            string
		objs            []client.Object
		state           api.AppState
		priorUpgrade    bool
		message         string
		expectCondition bool
	}{
		{
			name: "images match",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
			},
			state: api.AppStateReady,
		},
		{
			name: "images match, cluster not ready, no prior upgrade",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
			},
			state: api.AppStateInit,
		},
		{
			name: "images match, cluster not ready, upgrade finishing",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
			},
			state:           api.AppStateInit,
			priorUpgrade:    true,
			expectCondition: true,
			message:         "Image upgrade is waiting for the cluster to be ready",
		},
		{
			name: "images match, cluster ready, clears prior upgrade",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
			},
			state:        api.AppStateReady,
			priorUpgrade: true,
		},
		{
			name: "single container image change",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      oldImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
			},
			expectCondition: true,
			message:         "Image upgrade is in progress for container(s) mongod",
		},
		{
			name: "multiple container image changes",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
					"pmm-client":                newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      oldImage,
					naming.ContainerBackupAgent: oldImage,
					"pmm-client":                newImage,
				}, nil),
			},
			expectCondition: true,
			message:         "Image upgrade is in progress for container(s) backup-agent, mongod",
		},
		{
			name: "init container image change",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod: newImage,
				}, map[string]string{"init": newImage}),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod: newImage,
				}, map[string]string{"init": oldImage}),
			},
			expectCondition: true,
			message:         "Image upgrade is in progress for container(s) init",
		},
		{
			name: "container added by template",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod: newImage,
				}, nil),
			},
			expectCondition: true,
			message:         "Image upgrade is in progress for container(s) backup-agent",
		},
		{
			name: "outdated containers are unioned across pods",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      oldImage,
					naming.ContainerBackupAgent: newImage,
				}, nil),
				pod("psmdb-mock-rs0-1", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod:      newImage,
					naming.ContainerBackupAgent: oldImage,
				}, nil),
			},
			expectCondition: true,
			message:         "Image upgrade is in progress for container(s) backup-agent, mongod",
		},
		{
			name: "replset and mongos changes are combined",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod: oldImage,
				}, nil),
				sts("psmdb-mock-mongos", naming.ComponentMongos, map[string]string{
					naming.ContainerMongos: newImage,
				}, nil),
				pod("psmdb-mock-mongos-0", naming.ComponentMongos, map[string]string{
					naming.ContainerMongos: oldImage,
				}, nil),
			},
			expectCondition: true,
			message:         "Image upgrade is in progress for container(s) mongod, mongos",
		},
		{
			name: "pods outside the statefulset selector are ignored",
			objs: []client.Object{
				sts("psmdb-mock-rs0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod: newImage,
				}, nil),
				pod("psmdb-mock-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod: newImage,
				}, nil),
				pod("unrelated", "other", map[string]string{
					naming.ContainerMongod: oldImage,
				}, nil),
			},
			state: api.AppStateReady,
		},
		{
			name: "statefulsets from another cluster are ignored",
			objs: []client.Object{
				func() *appsv1.StatefulSet {
					other := sts("other-rs0", naming.ComponentMongod, map[string]string{
						naming.ContainerMongod: newImage,
					}, nil)
					other.Labels[naming.LabelKubernetesInstance] = "other-cluster"
					return other
				}(),
				pod("other-rs0-0", naming.ComponentMongod, map[string]string{
					naming.ContainerMongod: oldImage,
				}, nil),
			},
			state: api.AppStateReady,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := cr.DeepCopy()
			cluster.Status.State = tt.state
			if tt.priorUpgrade {
				cluster.Status.AddCondition(api.ClusterCondition{
					Type:    api.ConditionTypeImageUpgradeInProgress,
					Status:  api.ConditionTrue,
					Reason:  "ImageUpgrade",
					Message: "stale",
				})
			}

			objs := append([]client.Object{cluster}, tt.objs...)
			r := buildFakeClient(objs...)

			err := r.updateImageUpgradeCondition(t.Context(), cluster)
			require.NoError(t, err)

			cond := cluster.Status.FindCondition(api.ConditionTypeImageUpgradeInProgress)
			if !tt.expectCondition {
				assert.Nil(t, cond)
				return
			}
			require.NotNil(t, cond)
			assert.Equal(t, api.ConditionTrue, cond.Status)
			assert.Equal(t, "ImageUpgrade", cond.Reason)
			assert.Equal(t, tt.message, cond.Message)
		})
	}
}

func TestOutdatedContainerNames(t *testing.T) {
	pod := func(init, containers []corev1.Container) *corev1.Pod {
		return &corev1.Pod{Spec: corev1.PodSpec{
			InitContainers: init,
			Containers:     containers,
		}}
	}
	container := func(name, image string) corev1.Container {
		return corev1.Container{Name: name, Image: image}
	}

	tests := []struct {
		name    string
		pod     *corev1.Pod
		desired map[string]string
		want    []string
	}{
		{
			name: "matching images",
			pod: pod(nil, []corev1.Container{
				container(naming.ContainerMongod, "new"),
				container(naming.ContainerBackupAgent, "new"),
			}),
			desired: map[string]string{
				naming.ContainerMongod:      "new",
				naming.ContainerBackupAgent: "new",
			},
		},
		{
			name: "container image differs",
			pod: pod(nil, []corev1.Container{
				container(naming.ContainerMongod, "old"),
				container(naming.ContainerBackupAgent, "new"),
			}),
			desired: map[string]string{
				naming.ContainerMongod:      "new",
				naming.ContainerBackupAgent: "new",
			},
			want: []string{naming.ContainerMongod},
		},
		{
			name: "init container image differs",
			pod: pod(
				[]corev1.Container{container("mongo-init", "old")},
				[]corev1.Container{container(naming.ContainerMongod, "new")},
			),
			desired: map[string]string{
				"mongo-init":           "new",
				naming.ContainerMongod: "new",
			},
			want: []string{"mongo-init"},
		},
		{
			name: "names are unique and sorted",
			pod: pod(
				[]corev1.Container{
					container(naming.ContainerMongod, "old"),
					container("mongo-init", "old"),
				},
				[]corev1.Container{
					container(naming.ContainerMongod, "old"),
					container(naming.ContainerBackupAgent, "old"),
				},
			),
			desired: map[string]string{
				naming.ContainerMongod:      "new",
				"mongo-init":                "new",
				naming.ContainerBackupAgent: "new",
			},
			want: []string{naming.ContainerBackupAgent, "mongo-init", naming.ContainerMongod},
		},
		{
			name:    "empty pod image is ignored",
			pod:     pod(nil, []corev1.Container{container(naming.ContainerMongod, "")}),
			desired: map[string]string{naming.ContainerMongod: "new"},
		},
		{
			name: "container removed from the template is ignored",
			pod: pod(nil, []corev1.Container{
				container(naming.ContainerMongod, "new"),
				container("pmm-client", "old"),
			}),
			desired: map[string]string{naming.ContainerMongod: "new"},
		},
		{
			name: "container added by the template",
			pod:  pod(nil, []corev1.Container{container(naming.ContainerMongod, "new")}),
			desired: map[string]string{
				naming.ContainerMongod:      "new",
				naming.ContainerBackupAgent: "new",
			},
			want: []string{naming.ContainerBackupAgent},
		},
		{
			name:    "missing init container",
			pod:     pod(nil, []corev1.Container{container(naming.ContainerMongod, "new")}),
			desired: map[string]string{"mongo-init": "new", naming.ContainerMongod: "new"},
			want:    []string{"mongo-init"},
		},
		{
			name:    "empty inputs",
			pod:     pod(nil, nil),
			desired: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, outdatedContainerNames(tt.pod, tt.desired))
		})
	}
}

// Every CR write in a reconcile keeps cr.ResourceVersion current, otherwise
// the next writeStatus in that reconcile conflicts.
func TestCRWritesKeepResourceVersion(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		annotations map[string]string
		write       func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error
	}{
		"writeStatus": {
			write: func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error {
				cr.Status.State = api.AppStateInit
				return r.writeStatus(ctx, cr)
			},
		},
		"patchCR": {
			write: func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error {
				orig := cr.DeepCopy()
				cr.Spec.Image = "new-image"
				return r.patchCR(ctx, cr, orig)
			},
		},
		"setUpdateMongosFirst": {
			write: func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error {
				return r.setUpdateMongosFirst(ctx, cr)
			},
		},
		"unsetUpdateMongosFirst": {
			annotations: map[string]string{api.AnnotationUpdateMongosFirst: "true"},
			write: func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error {
				return r.unsetUpdateMongosFirst(ctx, cr)
			},
		},
		"writeStorageRequest": {
			write: func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error {
				return r.writeStorageRequest(ctx, cr, "mongos log storage", resource.MustParse("2Gi"), mongosLogClaim)
			},
		},
		"deleteStatefulSetForResize": {
			write: func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error {
				sts := &appsv1.StatefulSet{Name: "sh-rs0", Namespace: "ns"}
				sts.Spec.Template.Annotations = map[string]string{naming.AnnotationKubectlRestartedAt: "2026-11-25T00:00:00Z"}
				if err := r.client.Create(ctx, sts); err != nil {
					return err
				}
				if err := r.deleteStatefulSetForResize(ctx, cr, sts); err != nil {
					return err
				}
				if cr.Annotations[api.AnnotationPreservedRestartedAt("sh-rs0")] == "" {
					return fmt.Errorf("restartedAt not preserved: %v", cr.Annotations)
				}
				return nil
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns", Annotations: tt.annotations}
			existing.Spec.Sharding.Enabled = true
			existing.Spec.Sharding.Mongos = &api.MongosSpec{
				Logs: &api.MongosLogsSpec{PersistentVolumeClaim: &sizedVol("1Gi").PersistentVolumeClaim},
			}
			r := buildFakeClient(existing)
			ctx := t.Context()

			cr := &api.PerconaServerMongoDB{}
			require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), cr))
			before := cr.ResourceVersion

			require.NoError(t, tt.write(ctx, r, cr))
			require.NotEqual(t, before, cr.ResourceVersion)

			cr.Status.State = api.AppStateReady
			require.NoError(t, r.writeStatus(ctx, cr))
		})
	}
}

func mongosLogClaim(cr *api.PerconaServerMongoDB) (*api.PVCSpec, error) {
	return cr.Spec.Sharding.Mongos.LogStorage(), nil
}

// A stale reconcile must not get a current resourceVersion from a storage
// write: its status write would then drop newer shrink state.
func TestWriteStorageRequestStale(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	existing.Spec.Sharding.Mongos = &api.MongosSpec{
		Logs: &api.MongosLogsSpec{PersistentVolumeClaim: &sizedVol("1Gi").PersistentVolumeClaim},
	}
	r := buildFakeClient(existing)
	ctx := t.Context()

	stale := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))

	current := stale.DeepCopy()
	current.SetPVCShrinkState("sh-rs1", api.PVCShrinkState{TargetSize: "2Gi", Phase: "secondaries"})
	require.NoError(t, r.client.Status().Update(ctx, current))

	err := r.writeStorageRequest(ctx, stale, "mongos log storage", resource.MustParse("2Gi"), mongosLogClaim)
	require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)
	err = r.writeStatus(ctx, stale)
	require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)

	got := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
	assert.Equal(t, current.Status.PVCShrink, got.Status.PVCShrink)
	for name, cr := range map[string]*api.PerconaServerMongoDB{"stored": got, "in memory": stale} {
		size := cr.Spec.Sharding.Mongos.LogStorage().Resources.Requests[corev1.ResourceStorage]
		assert.Equal(t, "1Gi", size.String(), name)
	}
}

// The reconcile usually reads the stale CR from the same stale cache, so the
// API server refuses the update. The retry must not succeed on the newer CR.
func TestWriteStorageRequestStaleCache(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	existing.Spec.Sharding.Mongos = &api.MongosSpec{
		Logs: &api.MongosLogsSpec{PersistentVolumeClaim: &sizedVol("1Gi").PersistentVolumeClaim},
	}
	r := buildFakeClient(existing)
	ctx := t.Context()

	stale := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))
	cached := stale.DeepCopy()

	current := stale.DeepCopy()
	current.SetPVCShrinkState("sh-rs1", api.PVCShrinkState{TargetSize: "2Gi", Phase: "secondaries"})
	require.NoError(t, r.client.Status().Update(ctx, current))

	reads, updates := 0, 0
	r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if reads++; reads == 1 {
				cached.DeepCopyInto(obj.(*api.PerconaServerMongoDB))
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates++
			return cl.Update(ctx, obj, opts...)
		},
	})

	err := r.writeStorageRequest(ctx, stale, "mongos log storage", resource.MustParse("2Gi"), mongosLogClaim)
	require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)
	assert.Equal(t, 1, updates)
	assert.Equal(t, cached.ResourceVersion, stale.ResourceVersion)

	got := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
	assert.Equal(t, current.Status.PVCShrink, got.Status.PVCShrink)
}

// The cache can lag behind the operator's own previous write.
func TestWriteStorageRequestWaitsForCache(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	existing.Spec.Sharding.Mongos = &api.MongosSpec{
		Logs: &api.MongosLogsSpec{PersistentVolumeClaim: &sizedVol("1Gi").PersistentVolumeClaim},
	}
	r := buildFakeClient(existing)
	ctx := t.Context()

	cr := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), cr))
	old := cr.DeepCopy()

	orig := cr.DeepCopy()
	cr.Spec.Image = "new-image"
	require.NoError(t, r.patchCR(ctx, cr, orig))

	reads := 0
	r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if reads++; reads == 1 {
				old.DeepCopyInto(obj.(*api.PerconaServerMongoDB))
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})

	require.NoError(t, r.writeStorageRequest(ctx, cr, "mongos log storage", resource.MustParse("2Gi"), mongosLogClaim))

	got := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
	assert.Equal(t, "new-image", got.Spec.Image)
	size := got.Spec.Sharding.Mongos.LogStorage().Resources.Requests[corev1.ResourceStorage]
	assert.Equal(t, "2Gi", size.String())
}

func TestPatchCRStale(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	existing.Spec.Image = "old-image"
	r := buildFakeClient(existing)
	ctx := t.Context()

	stale := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))

	current := stale.DeepCopy()
	current.Annotations = map[string]string{"foo": "bar"}
	require.NoError(t, r.client.Update(ctx, current))

	orig := stale.DeepCopy()
	stale.Spec.Image = "new-image"
	err := r.patchCR(ctx, stale, orig)
	require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)

	got := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
	assert.Equal(t, "old-image", got.Spec.Image)
}

func TestWriteStatusDeletedCR(t *testing.T) {
	t.Parallel()

	r := buildFakeClient()
	cr := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns", ResourceVersion: "1"}

	assert.NoError(t, r.writeStatus(t.Context(), cr))
}

func TestPatchCRWithoutChangesSkipsPatch(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	r := buildFakeClient(existing)
	ctx := t.Context()

	stale := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))

	current := stale.DeepCopy()
	current.Annotations = map[string]string{"foo": "bar"}
	require.NoError(t, r.client.Update(ctx, current))

	before := stale.ResourceVersion
	require.NoError(t, r.patchCR(ctx, stale, stale.DeepCopy()))
	assert.Equal(t, before, stale.ResourceVersion)
}

func TestUpdateMongosFirstStaleKeepsAnnotations(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		annotations map[string]string
		write       func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error
	}{
		"setUpdateMongosFirst": {
			write: func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error {
				return r.setUpdateMongosFirst(ctx, cr)
			},
		},
		"unsetUpdateMongosFirst": {
			annotations: map[string]string{api.AnnotationUpdateMongosFirst: "true"},
			write: func(ctx context.Context, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB) error {
				return r.unsetUpdateMongosFirst(ctx, cr)
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns", Annotations: tt.annotations}
			existing.Spec.Sharding.Enabled = true
			r := buildFakeClient(existing)
			ctx := t.Context()

			stale := &api.PerconaServerMongoDB{}
			require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))

			current := stale.DeepCopy()
			current.Spec.Image = "new-image"
			require.NoError(t, r.client.Update(ctx, current))

			err := tt.write(ctx, r, stale)
			require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)
			assert.Equal(t, tt.annotations, stale.Annotations)

			got := &api.PerconaServerMongoDB{}
			require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), got))
			assert.Equal(t, tt.annotations, got.Annotations)
		})
	}
}

func TestDeleteStatefulSetForResizeStaleCR(t *testing.T) {
	t.Parallel()

	existing := &api.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	r := buildFakeClient(existing)
	ctx := t.Context()

	stale := &api.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))
	current := stale.DeepCopy()
	current.Spec.Image = "new-image"
	require.NoError(t, r.client.Update(ctx, current))

	sts := &appsv1.StatefulSet{Name: "sh-rs0", Namespace: "ns"}
	sts.Spec.Template.Annotations = map[string]string{naming.AnnotationKubectlRestartedAt: "2026-11-25T00:00:00Z"}
	require.NoError(t, r.client.Create(ctx, sts))

	err := r.deleteStatefulSetForResize(ctx, stale, sts)
	require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)
	assert.Empty(t, stale.Annotations, "a failed patch must not leave the annotation in memory")
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(sts), &appsv1.StatefulSet{}),
		"statefulset must not be deleted without preserving restartedAt")
}

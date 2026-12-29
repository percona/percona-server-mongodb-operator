package perconaservermongodb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestDeleteOrphanPVCs(t *testing.T) {
	t.Parallel()

	claims := []string{config.MongodDataVolClaimName, config.MongodLogVolClaimName, config.MongodJournalVolClaimName}
	pvcName := func(claim, sts string, ordinal int) string { return fmt.Sprintf("%s-%s-%d", claim, sts, ordinal) }

	// workload describes one group's live state: the StatefulSet's replicas
	// (nil: no StatefulSet), which pods exist and which ordinals have PVCs.
	type workload struct {
		group       string
		stsReplicas *int32
		pods        []int
		pvcs        []int
	}

	legacy := func(size int32, mutate ...func(*api.ReplsetSpec)) func(t *testing.T) *api.PerconaServerMongoDB {
		return func(t *testing.T) *api.PerconaServerMongoDB {
			return legacyCR(t, "orphan-cr", "orphan-pvcs", func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Unsafe.ReplsetSize = true
				rs := cr.Spec.Replsets[0]
				rs.Size = new(size)
				for _, m := range mutate {
					m(rs)
				}
			})
		}
	}
	nonVoting := func(size int32) func(*api.ReplsetSpec) {
		return func(rs *api.ReplsetSpec) {
			rs.NonVoting.Enabled = true
			rs.NonVoting.Size = size
			rs.NonVoting.VolumeSpec = rs.VolumeSpec.DeepCopy()
		}
	}

	tests := map[string]struct {
		cr          func(t *testing.T) *api.PerconaServerMongoDB
		noFinalizer bool
		shrinking   string
		workloads   []workload
		// deleted lists group:ordinal pairs whose claims must be gone; every
		// other PVC must be kept.
		deleted []string
	}{
		"pods a mongod scale-down removed lose all their claims": {
			cr:        legacy(1),
			workloads: []workload{{group: api.ReservedGroupMongod, stsReplicas: new(int32(1)), pods: []int{0}, pvcs: []int{0, 1, 2}}},
			deleted:   []string{"mongod:1", "mongod:2"},
		},
		"a pod missing below the desired size keeps its PVCs": {
			cr:        legacy(3),
			workloads: []workload{{group: api.ReservedGroupMongod, stsReplicas: new(int32(3)), pods: []int{1, 2}, pvcs: []int{0, 1, 2}}},
		},
		"a nonvoting scale-down leaves another group's missing pod alone": {
			cr: legacy(3, nonVoting(1)),
			workloads: []workload{
				{group: api.ReservedGroupMongod, stsReplicas: new(int32(3)), pods: []int{1, 2}, pvcs: []int{0, 1, 2}},
				{group: api.ReservedGroupNonVoting, stsReplicas: new(int32(1)), pods: []int{0}, pvcs: []int{0, 1}},
			},
			deleted: []string{"nonVoting:1"},
		},
		"a removed pod that still exists keeps its PVCs until it is gone": {
			cr:        legacy(1),
			workloads: []workload{{group: api.ReservedGroupMongod, stsReplicas: new(int32(1)), pods: []int{0, 1}, pvcs: []int{0, 1}}},
		},
		"a statefulset not yet scaled down keeps the PVCs it still owns": {
			cr:        legacy(1),
			workloads: []workload{{group: api.ReservedGroupMongod, stsReplicas: new(int32(3)), pods: []int{0}, pvcs: []int{0, 1, 2}}},
		},
		"an instance group scale-down": {
			cr: func(t *testing.T) *api.PerconaServerMongoDB {
				return instanceCR(t, "orphan-cr", "orphan-pvcs",
					[]api.InstanceSpec{voting("hot", 3), voting("cold", 1)}, unsafeSize)
			},
			workloads: []workload{
				{group: "hot", stsReplicas: new(int32(3)), pods: []int{0, 1, 2}, pvcs: []int{0, 1, 2}},
				{group: "cold", stsReplicas: new(int32(1)), pods: []int{0}, pvcs: []int{0, 1}},
			},
			deleted: []string{"cold:1"},
		},
		"a group whose statefulset is being recreated is skipped": {
			cr:        legacy(1),
			workloads: []workload{{group: api.ReservedGroupMongod, pvcs: []int{0, 1}}},
		},
		"a group being shrunk is skipped": {
			cr:        legacy(1),
			shrinking: api.ReservedGroupMongod,
			workloads: []workload{{group: api.ReservedGroupMongod, stsReplicas: new(int32(1)), pods: []int{0}, pvcs: []int{0, 1}}},
		},
		"without the finalizer nothing is deleted": {
			cr:          legacy(1),
			noFinalizer: true,
			workloads:   []workload{{group: api.ReservedGroupMongod, stsReplicas: new(int32(1)), pods: []int{0}, pvcs: []int{0, 1}}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := tt.cr(t)
			if !tt.noFinalizer {
				cr.Finalizers = []string{naming.FinalizerDeletePVC}
			}
			rs := cr.Spec.Replsets[0]
			size := resource.MustParse("1Gi")

			objs := []client.Object{cr}
			var all []string
			wantDeleted := map[string]bool{}
			for _, w := range tt.workloads {
				g := resolveGroup(t, cr, rs, w.group)
				if w.stsReplicas != nil {
					objs = append(objs, groupSTS(cr, rs, g, *w.stsReplicas, *w.stsReplicas))
				}
				if tt.shrinking == w.group {
					cr.SetPVCShrinkState(g.STSName, api.PVCShrinkState{Phase: "secondaries"})
				}
				for _, i := range w.pods {
					objs = append(objs, newPod(cr.Namespace, fmt.Sprintf("%s-%d", g.STSName, i), g.Labels))
				}
				for _, i := range w.pvcs {
					for _, claim := range claims {
						name := pvcName(claim, g.STSName, i)
						objs = append(objs, newPVC(cr.Namespace, name, g.Labels, size, size))
						all = append(all, name)
						if slices.Contains(tt.deleted, fmt.Sprintf("%s:%d", w.group, i)) {
							wantDeleted[name] = true
						}
					}
				}
			}

			r := buildFakeClient(objs...)
			require.NoError(t, r.deleteOrphanPVCs(t.Context(), cr))

			for _, name := range all {
				err := r.client.Get(t.Context(), client.ObjectKey{Namespace: cr.Namespace, Name: name}, new(corev1.PersistentVolumeClaim))
				if wantDeleted[name] {
					assert.True(t, k8serrors.IsNotFound(err), "PVC %s must be deleted", name)
				} else {
					assert.NoError(t, err, "PVC %s must be kept", name)
				}
			}
		})
	}
}

// Pausing scales every group to zero in memory. The PVCs are what the cluster
// resumes from, so none of them is an orphan, whatever the finalizers say.
func TestReconcilePausedKeepsPVCs(t *testing.T) {
	t.Parallel()

	const (
		crName = "some-cluster"
		ns     = "paused-pvcs"
		size   = 3
	)

	tests := map[string]struct {
		mutate func(cr *api.PerconaServerMongoDB)
		// rs0Pods is how many rs0 pods are not terminated yet
		rs0Pods int
	}{
		"unsharded": {
			mutate: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Sharding.Enabled = false
				cr.Spec.Pause = true
			},
		},
		"sharded": {
			mutate: func(cr *api.PerconaServerMongoDB) { cr.Spec.Pause = true },
		},
		"instances": {
			mutate: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Sharding.Enabled = false
				cr.Spec.Pause = true
				rs := cr.Spec.Replsets[0]
				rs.Instances = []api.InstanceSpec{voting(api.ReservedGroupMongod, size)}
				rs.Size = nil
				rs.VolumeSpec = nil
			},
		},
		// the toggle pauses the cluster in memory until its pods are gone
		"sharding is being enabled": {
			mutate: func(cr *api.PerconaServerMongoDB) {
				cr.Status.AddCondition(api.ClusterCondition{Type: api.AppStateSharding, Status: api.ConditionFalse})
			},
			rs0Pods: 1,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR(crName, ns)
			require.NoError(t, err)
			cr.Finalizers = []string{naming.FinalizerDeletePVC}
			tt.mutate(cr)

			defaulted := cr.DeepCopy()
			require.NoError(t, defaulted.CheckNSetDefaults(t.Context(), version.PlatformKubernetes))

			objs := []client.Object{cr}
			var want []string
			for _, rs := range defaulted.GetAllReplsets() {
				group := resolveGroup(t, defaulted, rs, api.ReservedGroupMongod)
				pods := 0
				if rs.Name == "rs0" {
					pods = tt.rs0Pods
				}
				objs = append(objs, groupSTS(defaulted, rs, group, int32(pods), int32(pods)))
				for i := range pods {
					objs = append(objs, notReady(groupPod(defaulted, rs, group, i)))
				}
				for i := range size {
					name := fmt.Sprintf("%s-%s-%d", config.MongodDataVolClaimName, group.STSName, i)
					storage := resource.MustParse("3Gi")
					objs = append(objs, newPVC(ns, name, group.Labels, storage, storage))
					want = append(want, name)
				}
			}

			r := buildFakeClient(objs...)
			r.serverVersion = &version.ServerVersion{Platform: version.PlatformKubernetes}
			r.crons = NewCronRegistry()

			for range 2 {
				_, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cr)})
				require.NoError(t, err)
			}

			sts := new(appsv1.StatefulSet)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: crName + "-rs0"}, sts))
			require.Equal(t, int32(0), *sts.Spec.Replicas, "the pause must have scaled rs0 down")

			pvcs := new(corev1.PersistentVolumeClaimList)
			require.NoError(t, r.client.List(t.Context(), pvcs, client.InNamespace(ns)))
			got := make([]string, 0, len(pvcs.Items))
			for _, pvc := range pvcs.Items {
				got = append(got, pvc.Name)
			}
			assert.ElementsMatch(t, want, got)
		})
	}
}

func TestRecreateStsForStorageDeleteErrors(t *testing.T) {
	t.Parallel()

	const ns = "log-storage"

	gr := schema.GroupResource{Group: "apps", Resource: "statefulsets"}
	errInternal := errors.New("etcd unavailable")

	tests := map[string]struct {
		deleteErr     error
		wantRecreated bool
		wantErr       error
	}{
		"statefulset replaced under us": {
			deleteErr: k8serrors.NewConflict(gr, "some-cluster-rs0", errors.New("uid precondition")),
		},
		"statefulset already gone": {
			deleteErr: k8serrors.NewNotFound(gr, "some-cluster-rs0"),
		},
		"delete fails": {
			deleteErr: errInternal,
			wantErr:   errInternal,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR("some-cluster", ns)
			require.NoError(t, err)
			cr.Spec.Replsets[0].LogStorage = logStorageSpec("2Gi")

			sts := logStorageSts("some-cluster-rs0", ns, naming.ComponentMongod, config.MongodDataVolClaimName)
			r := buildFakeClient(cr, sts.DeepCopy())
			r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					return tt.deleteErr
				},
			})

			recreated, err := r.recreateStsForStorageIfNeeded(t.Context(), cr, sts.DeepCopy(), mustStsGroup(t, cr, sts))
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRecreated, recreated)
		})
	}
}

func TestReconcileExtraPVCsSkips(t *testing.T) {
	t.Parallel()

	const ns = "aux-pvcs"

	tests := map[string]struct {
		component string
		noSpec    bool
		setup     func(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet)
		wantSize  string
	}{
		"resizes when nothing blocks it": {
			component: naming.ComponentMongod,
			wantSize:  "5Gi",
		},
		"no storage spec": {
			component: naming.ComponentMongod,
			noSpec:    true,
			wantSize:  "3Gi",
		},
		"arbiter": {
			component: naming.ComponentArbiter,
			wantSize:  "3Gi",
		},
		"data shrink in progress": {
			component: naming.ComponentMongod,
			setup: func(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) {
				cr.SetPVCShrinkState(sts.Name, api.PVCShrinkState{})
			},
			wantSize: "3Gi",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR("some-cluster", ns)
			require.NoError(t, err)
			// the groups exist only while their role is enabled
			cr.Spec.Replsets[0].NonVoting.Enabled = true
			cr.Spec.Replsets[0].Hidden.Enabled = true
			cr.Spec.Replsets[0].Arbiter.Enabled = true
			cr.Spec.Replsets[0].LogStorage = logStorageSpec("5Gi")
			cr.Spec.StorageScaling = &api.StorageScalingSpec{EnableVolumeScaling: true}

			ls := naming.GroupLabels(cr, cr.Spec.Replsets[0], api.ReservedGroupMongod)
			ls[naming.LabelKubernetesComponent] = tt.component
			sts := logStorageSts("some-cluster-rs0", ns, tt.component,
				config.MongodDataVolClaimName, config.MongodLogVolClaimName)
			sts.Labels = ls
			if tt.setup != nil {
				tt.setup(cr, sts)
			}

			pod := newPod(ns, sts.Name+"-0", ls)
			size := resource.MustParse("3Gi")
			logPVC := newPVC(ns, config.MongodLogVolClaimName+"-"+pod.Name, ls, size, size)

			r := buildFakeClient(cr, sts, pod, logPVC)

			pvcSpec := api.LogPVC(cr, cr.Spec.Replsets[0].LogStorage)
			if tt.noSpec {
				pvcSpec = nil
			}
			require.NoError(t, r.reconcileExtraPVCs(t.Context(), cr, sts, mustStsGroup(t, cr, sts), config.MongodLogVolClaimName, pvcSpec))

			got := new(corev1.PersistentVolumeClaim)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(logPVC), got))
			gotSize := got.Spec.Resources.Requests[corev1.ResourceStorage]
			assert.Equal(t, tt.wantSize, gotSize.String())
		})
	}
}

func TestRevertJournalVolumeTemplate(t *testing.T) {
	t.Parallel()

	const ns = "journal-revert"

	journalSize := func(cr *api.PerconaServerMongoDB, component string) resource.Quantity {
		rs := cr.Spec.Replsets[0]
		storage := rs.JournalStorage
		switch component {
		case naming.ComponentNonVoting:
			storage = rs.NonVoting.JournalStorage
		case naming.ComponentHidden:
			storage = rs.Hidden.JournalStorage
		}
		return storage.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
	}

	tests := map[string]struct {
		component string
		noJournal bool
		wantErr   error
	}{
		"mongod":    {component: naming.ComponentMongod},
		"nonvoting": {component: naming.ComponentNonVoting},
		"hidden":    {component: naming.ComponentHidden},
		"journal storage removed": {
			component: naming.ComponentMongod,
			noJournal: true,
			wantErr:   errMissingStorageSpec,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR("some-cluster", ns)
			require.NoError(t, err)
			// the groups exist only while their role is enabled
			cr.Spec.Replsets[0].NonVoting.Enabled = true
			cr.Spec.Replsets[0].Hidden.Enabled = true
			cr.Spec.Replsets[0].Arbiter.Enabled = true
			if !tt.noJournal {
				cr.Spec.Replsets[0].JournalStorage = journalSpec("5Gi")
				cr.Spec.Replsets[0].NonVoting.JournalStorage = journalSpec("5Gi")
				cr.Spec.Replsets[0].Hidden.JournalStorage = journalSpec("5Gi")
			}

			sts := logStorageSts("some-cluster-rs0", ns, tt.component, config.MongodDataVolClaimName, config.MongodJournalVolClaimName)
			r := buildFakeClient(cr)

			err = r.revertVolumeTemplate(t.Context(), cr, sts, config.MongodJournalVolClaimName, resource.MustParse("3Gi"))
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			updated := new(api.PerconaServerMongoDB)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), updated))

			want := resource.MustParse("3Gi")
			assert.True(t, want.Equal(journalSize(updated, tt.component)), "reverted component journal")
			for _, other := range []string{naming.ComponentMongod, naming.ComponentNonVoting, naming.ComponentHidden} {
				if other == tt.component {
					continue
				}
				untouched := resource.MustParse("5Gi")
				assert.True(t, untouched.Equal(journalSize(updated, other)), "%s journal must not change", other)
			}
		})
	}
}

// The instances[] twin of TestRevertVolumeTemplate, TestRevertJournalVolumeTemplate
// and TestRevertLogVolumeTemplatePerComponent. The reverted instance is not the
// first one, so that a write to the wrong list entry is seen.
func TestRevertVolumeTemplateInstanceGroup(t *testing.T) {
	t.Parallel()

	sizes := func(rs *api.ReplsetSpec) map[string]string {
		got := map[string]string{}
		for _, inst := range rs.Instances {
			for claim, pvc := range map[string]*api.PVCSpec{
				config.MongodDataVolClaimName:    &inst.VolumeSpec.PersistentVolumeClaim,
				config.MongodJournalVolClaimName: inst.JournalStorage.PersistentVolumeClaim,
				config.MongodLogVolClaimName:     inst.LogStorage.PersistentVolumeClaim,
			} {
				size := pvc.Resources.Requests[corev1.ResourceStorage]
				got[inst.Name+" "+claim] = size.String()
			}
		}
		return got
	}

	for _, claim := range []string{config.MongodDataVolClaimName, config.MongodJournalVolClaimName, config.MongodLogVolClaimName} {
		t.Run(claim, func(t *testing.T) {
			t.Parallel()

			instances := []api.InstanceSpec{voting("hot", 1), voting("cold", 1), voting("backup", 1)}
			for i := range instances {
				instances[i].VolumeSpec = sizedVol("5Gi")
				instances[i].JournalStorage = journalSpec("5Gi")
				instances[i].LogStorage = logStorageSpec("5Gi")
			}
			cr := instanceCR(t, "some-cluster", "instance-revert", instances)
			rs := cr.Spec.Replsets[0]
			want := sizes(rs)
			want["cold "+claim] = "3Gi"

			sts := groupSTS(cr, rs, resolveGroup(t, cr, rs, "cold"), 1, 1)
			r := buildFakeClient(cr)
			require.NoError(t, r.revertVolumeTemplate(t.Context(), cr, sts, claim, resource.MustParse("3Gi")))

			updated := new(api.PerconaServerMongoDB)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), updated))
			assert.Equal(t, want, sizes(updated.Spec.Replsets[0]))
		})
	}
}

func TestRecreateStsForStorageNeedsSmartUpdate(t *testing.T) {
	t.Parallel()

	const ns = "log-storage"

	tests := map[string]struct {
		strategy      appsv1.StatefulSetUpdateStrategyType
		replicas      int32
		wantRecreated bool
		wantErr       error
	}{
		"smart update recreates": {
			strategy:      api.SmartUpdateStatefulSetStrategyType,
			replicas:      3,
			wantRecreated: true,
		},
		"rolling update with pods is rejected": {
			strategy: appsv1.RollingUpdateStatefulSetStrategyType,
			replicas: 3,
			wantErr:  errStorageChangeNeedsSmartUpdate,
		},
		"on delete with pods is rejected": {
			strategy: appsv1.OnDeleteStatefulSetStrategyType,
			replicas: 3,
			wantErr:  errStorageChangeNeedsSmartUpdate,
		},
		"rolling update without pods recreates": {
			strategy:      appsv1.RollingUpdateStatefulSetStrategyType,
			wantRecreated: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR("some-cluster", ns)
			require.NoError(t, err)
			cr.Spec.UpdateStrategy = tt.strategy
			cr.Spec.Replsets[0].LogStorage = logStorageSpec("2Gi")

			sts := logStorageSts("some-cluster-rs0", ns, naming.ComponentMongod, config.MongodDataVolClaimName)
			sts.Status.Replicas = tt.replicas
			r := buildFakeClient(cr, sts.DeepCopy())

			recreated, err := r.recreateStsForStorageIfNeeded(t.Context(), cr, sts.DeepCopy(), mustStsGroup(t, cr, sts))
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(sts), new(appsv1.StatefulSet)), "statefulset must be kept")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRecreated, recreated)
		})
	}
}

func TestReconcileMongosStatefulsetLogStorageNeedsSmartUpdate(t *testing.T) {
	t.Parallel()

	const ns = "mongos-log-storage"

	tests := map[string]struct {
		strategy    appsv1.StatefulSetUpdateStrategyType
		wantDeleted bool
		wantErr     error
	}{
		"smart update recreates": {
			strategy:    api.SmartUpdateStatefulSetStrategyType,
			wantDeleted: true,
		},
		"rolling update with pods is rejected": {
			strategy: appsv1.RollingUpdateStatefulSetStrategyType,
			wantErr:  errStorageChangeNeedsSmartUpdate,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR("some-cluster", ns)
			require.NoError(t, err)
			require.True(t, cr.Spec.Sharding.Enabled)
			cr.Spec.UpdateStrategy = tt.strategy
			cr.Spec.Sharding.Mongos.Logs = &api.MongosLogsSpec{PersistentVolumeClaim: logStorageSpec("2Gi").PersistentVolumeClaim}

			sts := psmdb.MongosStatefulset(cr)
			sts.Status.Replicas = 3
			r := buildFakeClient(cr, sts)

			err = r.reconcileMongosStatefulset(t.Context(), cr)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			err = r.client.Get(t.Context(), client.ObjectKeyFromObject(sts), new(appsv1.StatefulSet))
			assert.Equal(t, tt.wantDeleted, k8serrors.IsNotFound(err), "statefulset deleted, got %v", err)
		})
	}
}

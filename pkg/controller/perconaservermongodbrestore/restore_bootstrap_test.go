package perconaservermongodbrestore

import (
	"context"
	"fmt"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

func restoreBootstrapCluster(crVersion string) *psmdbv1.PerconaServerMongoDB {
	cluster := &psmdbv1.PerconaServerMongoDB{
		Name:      "my-cluster",
		Namespace: "default",
		Spec: psmdbv1.PerconaServerMongoDBSpec{
			CRVersion: crVersion,
			Replsets:  []*psmdbv1.ReplsetSpec{{Name: "rs0", Size: 3}, {Name: "rs1", Size: 3}},
		},
	}
	cluster.Spec.Sharding.Enabled = true
	cluster.Spec.Sharding.ConfigsvrReplSet = &psmdbv1.ReplsetSpec{
		Name:        psmdbv1.ConfigReplSetName,
		Size:        3,
		ClusterRole: psmdbv1.ClusterRoleConfigSvr,
	}
	return cluster
}

func TestAnnotateRestoreBootstrap(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		crVersion string
		expected  string
		annotated bool
	}{
		"lists every replset": {
			crVersion: "1.24.0",
			expected:  "rs0,rs1,cfg",
			annotated: true,
		},
		"older crVersion keeps the old behavior": {
			crVersion: "1.23.0",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cluster := restoreBootstrapCluster(tt.crVersion)
			r := fakeReconciler(cluster)

			require.NoError(t, r.annotateRestoreBootstrap(t.Context(), cluster))

			got := &psmdbv1.PerconaServerMongoDB{}
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cluster), got))
			value, ok := got.Annotations[naming.AnnotationRestoreBootstrap]
			assert.Equal(t, tt.annotated, ok)
			assert.Equal(t, tt.expected, value)
		})
	}
}

func TestAnnotateRestoreBootstrapPatch(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		annotation string
		patchErr   error
		patches    int
	}{
		"already annotated is not patched": {
			annotation: "rs0,rs1,cfg",
		},
		"stale annotation is patched": {
			annotation: "rs0",
			patches:    1,
		},
		"patch error is returned": {
			patchErr: errors.New("forbidden"),
			patches:  1,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cluster := restoreBootstrapCluster("1.24.0")
			if tt.annotation != "" {
				cluster.Annotations = map[string]string{naming.AnnotationRestoreBootstrap: tt.annotation}
			}
			r := fakeReconciler(cluster)
			patches := 0
			r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					if tt.patchErr != nil {
						return tt.patchErr
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})

			err := r.annotateRestoreBootstrap(t.Context(), cluster)
			if tt.patchErr != nil {
				require.ErrorIs(t, err, tt.patchErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.patches, patches)
		})
	}
}

// Both restore types must annotate the cluster before they delete a statefulset, and
// must delete none when the annotation fails.
func TestDeleteStatefulSetsAnnotatesFirst(t *testing.T) {
	t.Parallel()

	deleteFuncs := map[string]func(*ReconcilePerconaServerMongoDBRestore, context.Context, *psmdbv1.PerconaServerMongoDB) error{
		"snapshot": (*ReconcilePerconaServerMongoDBRestore).deleteStatefulSetsForSnapshotRestore,
		"physical": (*ReconcilePerconaServerMongoDBRestore).deleteStatefulSetsForPhysicalRestore,
	}

	for name, deleteStatefulSets := range deleteFuncs {
		for _, patchErr := range []error{nil, errors.New("forbidden")} {
			t.Run(fmt.Sprintf("%s, patch error %v", name, patchErr), func(t *testing.T) {
				t.Parallel()

				cluster := restoreBootstrapCluster("1.24.0")
				var objs []client.Object
				objs = append(objs, cluster)
				for _, rs := range cluster.GetAllReplsets() {
					objs = append(objs, &appsv1.StatefulSet{
						Name:      naming.MongodStatefulSetName(cluster, rs),
						Namespace: cluster.Namespace,
					})
				}

				r := fakeReconciler(objs...)
				deleted := 0
				r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if patchErr != nil {
							return patchErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						got := &psmdbv1.PerconaServerMongoDB{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), got))
						assert.Contains(t, got.Annotations, naming.AnnotationRestoreBootstrap,
							"statefulset %s deleted before the cluster was annotated", obj.GetName())
						deleted++
						return c.Delete(ctx, obj, opts...)
					},
				})

				err := deleteStatefulSets(r, t.Context(), cluster)
				if patchErr != nil {
					require.ErrorIs(t, err, patchErr)
					assert.Zero(t, deleted)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, len(cluster.GetAllReplsets()), deleted)
			})
		}
	}
}

func TestEnsureResyncPBMStorage(t *testing.T) {
	t.Parallel()

	cluster := restoreBootstrapCluster("1.24.0")
	cluster.Annotations = map[string]string{naming.AnnotationRestoreBootstrap: "rs0"}
	r := fakeReconciler(cluster)

	require.NoError(t, r.ensureResyncPBMStorage(t.Context(), cluster))

	got := &psmdbv1.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cluster), got))
	assert.Equal(t, map[string]string{
		psmdbv1.AnnotationResyncPBM:       "true",
		naming.AnnotationRestoreBootstrap: "rs0",
	}, got.Annotations)
}

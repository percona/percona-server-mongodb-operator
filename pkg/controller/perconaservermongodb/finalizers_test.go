package perconaservermongodb

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	pkgSecret "github.com/percona/percona-server-mongodb-operator/pkg/secret"
	"github.com/percona/percona-server-mongodb-operator/pkg/secret/vault"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestCheckFinalizers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	crName := "check-finalizers"
	ns := crName + "-ns"

	defaultCR, err := readDefaultCR(crName, ns)
	if err != nil {
		t.Fatal(err)
	}

	obj := append(
		fakePodsForRS(defaultCR, defaultCR.Spec.Replsets[0]),
		fakeStatefulset(defaultCR, defaultCR.Spec.Replsets[0], defaultCR.Spec.Replsets[0].GetMongodSize(), "", ""),
	)

	tests := []struct {
		name string
		cr   *api.PerconaServerMongoDB

		expectedShouldReconcile bool
		expectedFinalizers      []string
	}{
		{
			name: "no-finalizers",
			cr: updateObj(t, defaultCR.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Finalizers = nil
			}),
			expectedShouldReconcile: false,
		},
		{
			name: "delete-pvc pass",
			cr: updateObj(t, defaultCR.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Finalizers = []string{naming.FinalizerDeletePVC}
			}),
			expectedShouldReconcile: false,
			expectedFinalizers:      nil,
		},
		{
			name: "delete pods fails",
			cr: updateObj(t, defaultCR.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Finalizers = []string{naming.FinalizerDeletePSMDBPodsInOrder}
			}),
			expectedFinalizers: []string{naming.FinalizerDeletePSMDBPodsInOrder},
		},
		{
			name: "cr with error state, delete pods fails with delete-pvc",
			cr: updateObj(t, defaultCR.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Finalizers = []string{naming.FinalizerDeletePSMDBPodsInOrder}
				cr.Status.State = api.AppStateError
			}),
			expectedFinalizers: []string{},
		},
		{
			name: "delete pods fails with delete-pvc",
			cr: updateObj(t, defaultCR.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Finalizers = []string{naming.FinalizerDeletePVC, naming.FinalizerDeletePSMDBPodsInOrder}
			}),
			expectedFinalizers: []string{naming.FinalizerDeletePSMDBPodsInOrder, naming.FinalizerDeletePVC},
		},
		{
			name: "cr with error state, delete pods fails with delete-pvc",
			cr: updateObj(t, defaultCR.DeepCopy(), func(cr *api.PerconaServerMongoDB) {
				cr.Finalizers = []string{naming.FinalizerDeletePVC, naming.FinalizerDeletePSMDBPodsInOrder}
				cr.Status.State = api.AppStateError
			}),
			expectedFinalizers: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := buildFakeClient(append(obj, tt.cr)...)

			cr := &api.PerconaServerMongoDB{}
			if err := r.client.Get(ctx, types.NamespacedName{Name: crName, Namespace: ns}, cr); err != nil {
				t.Fatal(err)
			}

			if err := cr.CheckNSetDefaults(ctx, version.PlatformKubernetes); err != nil {
				t.Fatal(err)
			}

			shouldReconcile, err := r.checkFinalizers(ctx, cr)
			if err != nil {
				t.Fatal("unexpected error:", err.Error())
			}
			if shouldReconcile != tt.expectedShouldReconcile {
				t.Fatal("unexpected shouldReconcile:", shouldReconcile)
			}

			if err := r.client.Get(ctx, types.NamespacedName{Name: crName, Namespace: ns}, cr); err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(cr.Finalizers, tt.expectedFinalizers) {
				t.Fatal("unexpected finalizers:", cr.Finalizers, "; expected:", tt.expectedFinalizers)
			}
		})
	}
}

func TestReconcileStopsAfterFinalizersRemoved(t *testing.T) {
	t.Parallel()

	crName := "deleted-cluster"
	ns := crName + "-ns"

	cr, err := readDefaultCR(crName, ns)
	require.NoError(t, err)
	cr.Finalizers = []string{naming.FinalizerDeletePVC}
	cr.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	r := buildFakeClient(cr)
	r.serverVersion = &version.ServerVersion{Platform: version.PlatformKubernetes}
	r.crons = NewCronRegistry()

	res, err := r.Reconcile(t.Context(), reconcile.Request{Name: crName, Namespace: ns})
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, res)

	err = r.client.Get(t.Context(), types.NamespacedName{Name: crName, Namespace: ns}, &api.PerconaServerMongoDB{})
	assert.True(t, k8serrors.IsNotFound(err), "expected cr to be deleted, got %v", err)

	stsList := &appsv1.StatefulSetList{}
	require.NoError(t, r.client.List(t.Context(), stsList, client.InNamespace(ns)))
	assert.Empty(t, stsList.Items)
}

func TestReconcileVaultCriticalError(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		saName   string
		deleting bool
	}{
		"deleting, serviceAccountName not set":  {saName: "", deleting: true},
		"deleting, service account not present": {saName: "vault-sync", deleting: true},
		"live, service account not present":     {saName: "vault-sync", deleting: false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			crName := "vault-cluster"
			ns := crName + "-ns"

			cr, err := readDefaultCR(crName, ns)
			require.NoError(t, err)
			cr.Finalizers = []string{naming.FinalizerDeletePVC}
			if tt.deleting {
				cr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			cr.Spec.VaultSpec = &api.VaultSpec{
				EndpointURL: "http://vault.invalid:8200",
				SyncUsersSpec: api.SyncUsersSpec{
					Role:               "operator",
					ServiceAccountName: tt.saName,
				},
			}

			r := buildFakeClient(cr)
			r.serverVersion = &version.ServerVersion{Platform: version.PlatformKubernetes}
			r.crons = NewCronRegistry()
			r.secretProviderHandler = pkgSecret.NewProviderHandler(new(vault.Provider))

			_, err = r.Reconcile(t.Context(), reconcile.Request{Name: crName, Namespace: ns})

			if !tt.deleting {
				assert.True(t, pkgSecret.IsCriticalErr(err), "expected critical vault error, got %v", err)
				return
			}
			require.NoError(t, err)
			err = r.client.Get(t.Context(), types.NamespacedName{Name: crName, Namespace: ns}, &api.PerconaServerMongoDB{})
			assert.True(t, k8serrors.IsNotFound(err), "expected cr to be deleted, got %v", err)
		})
	}
}

func TestDeleteSecretsIgnoresNotFoundOnDelete(t *testing.T) {
	newCR := func() *api.PerconaServerMongoDB {
		cr := newTestCR()
		cr.Spec.Secrets.Users = cr.Name + "-users"
		return cr
	}
	objsFor := func(cr *api.PerconaServerMongoDB) []client.Object {
		objs := []client.Object{cr}
		for _, name := range []string{
			cr.Spec.Secrets.Users,
			"internal-" + cr.Name,
			"internal-" + cr.Name + "-users",
			cr.Name + "-mongodb-encryption-key",
		} {
			objs = append(objs, &corev1.Secret{
				Name: name, Namespace: cr.Namespace,
			})
		}
		return objs
	}

	t.Run("delete returns NotFound", func(t *testing.T) {
		cr := newCR()
		r := buildFakeClient(objsFor(cr)...)
		r.client = interceptorClient(t, r.client, func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			return k8serrors.NewNotFound(corev1.Resource("secrets"), obj.GetName())
		})

		require.NoError(t, r.deleteSecrets(t.Context(), cr))
	})

	t.Run("delete fails for another reason", func(t *testing.T) {
		cr := newCR()
		r := buildFakeClient(objsFor(cr)...)
		r.client = interceptorClient(t, r.client, func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
			return errors.New("boom")
		})

		require.Error(t, r.deleteSecrets(t.Context(), cr))
	})
}

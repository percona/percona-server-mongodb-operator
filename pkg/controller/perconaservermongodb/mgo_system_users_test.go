package perconaservermongodb

import (
	"context"
	"io"
	"maps"
	"slices"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

// TestReconcileClusterInitFailsOnMissingSystemUserCredentials checks that a
// system user whose credentials are missing from the internal secret makes
// bootstrap fail instead of marking the replset initialized without that user.
func TestReconcileClusterInitFailsOnMissingSystemUserCredentials(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	exec := &replsetInitExecRecorder{authCheckErr: errors.New("Authentication failed")}
	provider := &initMongoClientProvider{clusterAdminErr: errors.New("dial: no reachable servers")}
	r, cr, rs := setupReplsetInitTest(t, provider, exec)

	removeSecretKeys(t, r, psmdbv1.InternalUserSecretName(cr), cr.Namespace, roleKeys(psmdbv1.RoleClusterAdmin)...)

	_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
	require.Error(t, err)
	require.ErrorIs(t, err, errCredentialsNotFound)
	assert.Contains(t, err.Error(), "create system users")
	assert.Contains(t, err.Error(), string(psmdbv1.RoleClusterAdmin))

	assert.False(t, cr.Status.Replsets[rs.Name].Initialized, "in-memory initialized must stay false")
	assert.False(t, readInitializedFromAPI(t, r, cr, rs.Name), "persisted initialized must stay false")
	assert.False(t, hasInitCondition(cr, rs.Name))
}

// TestReconcileClusterInitSkipsCredentialsPendingSync checks that bootstrap
// completes when a role other than clusterAdmin has credentials in the users
// secret that the internal secret does not have yet.
func TestReconcileClusterInitSkipsCredentialsPendingSync(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	users := newUserStoreClient()
	exec := &replsetInitExecRecorder{authCheckErr: errors.New("Authentication failed")}
	provider := &initMongoClientProvider{clusterAdminErr: errors.New("dial: no reachable servers"), userAdminClient: users}
	r, cr, rs := setupReplsetInitTest(t, provider, exec)

	createUsersSecret(t, r, cr)
	removeSecretKeys(t, r, psmdbv1.InternalUserSecretName(cr), cr.Namespace, roleKeys(psmdbv1.RoleClusterMonitor)...)

	_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
	require.NoError(t, err)
	assert.True(t, cr.Status.Replsets[rs.Name].Initialized)
	assert.ElementsMatch(t, []string{"clusterAdmin", "backup", "databaseAdmin"}, createdUsers(users))
}

// TestReconcileClusterRunningRecoversAfterUsersSecretRefill covers the call on
// an initialized replset: credentials missing from both secrets fail the
// reconcile. Once reconcileUsersSecret refills the users secret, the role is
// pending sync and the next reconcile no longer fails on it.
func TestReconcileClusterRunningRecoversAfterUsersSecretRefill(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	users := newUserStoreClient()
	provider := &initMongoClientProvider{userAdminClient: users}
	r, cr, rs := setupReplsetInitTest(t, provider, &replsetInitExecRecorder{})
	cr.Status.Replsets[rs.Name] = psmdbv1.ReplsetStatus{Initialized: true}

	createUsersSecret(t, r, cr)
	removeSecretKeys(t, r, psmdbv1.InternalUserSecretName(cr), cr.Namespace, roleKeys(psmdbv1.RoleClusterMonitor)...)
	removeSecretKeys(t, r, cr.Spec.Secrets.Users, cr.Namespace, roleKeys(psmdbv1.RoleClusterMonitor)...)

	_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
	require.Error(t, err)
	require.ErrorIs(t, err, errCredentialsNotFound)
	assert.Contains(t, err.Error(), "create system users")

	require.NoError(t, r.reconcileUsersSecret(t.Context(), cr))
	usersSecret := getSecret(t, r, cr.Spec.Secrets.Users, cr.Namespace)
	_, err = getCredentials(usersSecret, psmdbv1.RoleClusterMonitor)
	require.NoError(t, err, "reconcileUsersSecret refills the missing keys")

	_, _, err = r.reconcileCluster(t.Context(), cr, rs, nil)
	if err != nil {
		assert.NotContains(t, err.Error(), "create system users")
	}
	assert.ElementsMatch(t, []string{"clusterAdmin", "backup", "databaseAdmin"}, createdUsers(users))
}

func TestCreateOrUpdateSystemUsersCredentials(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	allCoreUsers := []string{"clusterAdmin", "clusterMonitor", "backup", "databaseAdmin"}

	tests := map[string]struct {
		crVersion string
		search    bool
		// usersSecret creates the users secret with every key, search included.
		usersSecret          bool
		syncSearch           bool
		removeInternal       []string
		removeUsers          []string
		deleteInternalSecret bool
		usersSecretGetErr    error

		wantErrIs    error
		wantNotFound bool
		wantUsers    []string
	}{
		"missing clusterAdmin credentials return an error": {
			removeInternal: roleKeys(psmdbv1.RoleClusterAdmin),
			wantErrIs:      errCredentialsNotFound,
		},
		"clusterAdmin pending sync returns an error": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleClusterAdmin),
			wantErrIs:      errCredentialsNotFound,
		},
		"clusterMonitor missing from both secrets returns an error": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleClusterMonitor),
			removeUsers:    roleKeys(psmdbv1.RoleClusterMonitor),
			wantErrIs:      errCredentialsNotFound,
			wantUsers:      []string{"clusterAdmin"},
		},
		"missing backup credentials without a users secret return an error": {
			removeInternal: roleKeys(psmdbv1.RoleBackup),
			wantErrIs:      errCredentialsNotFound,
			wantUsers:      []string{"clusterAdmin", "clusterMonitor"},
		},
		"databaseAdmin missing from both secrets returns an error after earlier users are created": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleDatabaseAdmin),
			removeUsers:    roleKeys(psmdbv1.RoleDatabaseAdmin),
			wantErrIs:      errCredentialsNotFound,
			wantUsers:      []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"databaseAdmin is managed at crVersion 1.13.0": {
			crVersion:      "1.13.0",
			removeInternal: roleKeys(psmdbv1.RoleDatabaseAdmin),
			wantErrIs:      errCredentialsNotFound,
			wantUsers:      []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"databaseAdmin is not managed before crVersion 1.13.0": {
			crVersion:      "1.12.0",
			removeInternal: roleKeys(psmdbv1.RoleDatabaseAdmin),
			wantUsers:      []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"backup username without password returns an error": {
			removeInternal: []string{psmdbv1.EnvMongoDBBackupPassword},
			wantErrIs:      errCredentialsNotFound,
			wantUsers:      []string{"clusterAdmin", "clusterMonitor"},
		},
		"backup password without username returns an error": {
			removeInternal: []string{psmdbv1.EnvMongoDBBackupUser},
			wantErrIs:      errCredentialsNotFound,
			wantUsers:      []string{"clusterAdmin", "clusterMonitor"},
		},
		"clusterMonitor pending sync is skipped": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleClusterMonitor),
			wantUsers:      []string{"clusterAdmin", "backup", "databaseAdmin"},
		},
		"search pending sync is skipped": {
			search:      true,
			usersSecret: true,
			wantUsers:   allCoreUsers,
		},
		"search missing from both secrets returns an error": {
			search:    true,
			wantErrIs: errCredentialsNotFound,
			wantUsers: allCoreUsers,
		},
		"search user is created once its credentials are synced": {
			search:      true,
			usersSecret: true,
			syncSearch:  true,
			wantUsers:   append(slices.Clone(allCoreUsers), string(psmdbv1.RoleSearch)),
		},
		"missing internal secret returns an error": {
			deleteInternalSecret: true,
			wantNotFound:         true,
		},
		"users secret read error returns an error": {
			usersSecret:       true,
			removeInternal:    roleKeys(psmdbv1.RoleClusterMonitor),
			usersSecretGetErr: errors.New("etcd timeout"),
			wantUsers:         []string{"clusterAdmin"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			users := newUserStoreClient()
			r, cr, rs := setupReplsetInitTest(t, &initMongoClientProvider{userAdminClient: users}, &replsetInitExecRecorder{})
			if tt.crVersion != "" {
				cr.Spec.CRVersion = tt.crVersion
			}
			if tt.search {
				cr.Spec.Search = &psmdbv1.SearchSpec{Enabled: true}
			}
			internalName := psmdbv1.InternalUserSecretName(cr)
			if tt.usersSecret {
				createUsersSecret(t, r, cr)
				removeSecretKeys(t, r, cr.Spec.Secrets.Users, cr.Namespace, tt.removeUsers...)
			}
			if tt.syncSearch {
				setSecretKeys(t, r, internalName, cr.Namespace, searchCredentials())
			}
			removeSecretKeys(t, r, internalName, cr.Namespace, tt.removeInternal...)
			if tt.deleteInternalSecret {
				require.NoError(t, r.client.Delete(t.Context(), getSecret(t, r, internalName, cr.Namespace)))
			}
			if tt.usersSecretGetErr != nil {
				r.client = failGetOf(r.client, cr.Spec.Secrets.Users, tt.usersSecretGetErr)
			}

			err := r.createOrUpdateSystemUsers(t.Context(), cr, rs)
			switch {
			case tt.wantErrIs != nil:
				require.ErrorIs(t, err, tt.wantErrIs)
			case tt.wantNotFound:
				require.Error(t, err)
				assert.True(t, k8serrors.IsNotFound(err), "want a NotFound error, got %v", err)
			case tt.usersSecretGetErr != nil:
				require.ErrorIs(t, err, tt.usersSecretGetErr)
			default:
				require.NoError(t, err)
			}
			assert.ElementsMatch(t, tt.wantUsers, createdUsers(users))
		})
	}
}

func createdUsers(c *userStoreClient) []string {
	return slices.Collect(maps.Keys(c.users))
}

func roleKeys(role psmdbv1.SystemUserRole) []string {
	return []string{role.EnvKeyUsername(), role.EnvKeyPassword()}
}

func searchCredentials() map[string][]byte {
	return map[string][]byte{
		psmdbv1.EnvMongoDBSearchUser:     []byte(psmdbv1.RoleSearch),
		psmdbv1.EnvMongoDBSearchPassword: []byte("search123"),
	}
}

// createUsersSecret creates the users secret with every system user key,
// search included, as reconcileUsersSecret leaves it.
func createUsersSecret(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB) {
	t.Helper()
	secret := internalUsersSecret(cr)
	secret.Name = cr.Spec.Secrets.Users
	maps.Copy(secret.Data, searchCredentials())
	require.NoError(t, r.client.Create(t.Context(), secret))
}

func getSecret(t *testing.T, r *ReconcilePerconaServerMongoDB, name, namespace string) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{}
	require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Name: name, Namespace: namespace}, secret))
	return secret
}

func removeSecretKeys(t *testing.T, r *ReconcilePerconaServerMongoDB, name, namespace string, keys ...string) {
	t.Helper()
	if len(keys) == 0 {
		return
	}
	secret := getSecret(t, r, name, namespace)
	for _, k := range keys {
		delete(secret.Data, k)
	}
	require.NoError(t, r.client.Update(t.Context(), secret))
}

func setSecretKeys(t *testing.T, r *ReconcilePerconaServerMongoDB, name, namespace string, kv map[string][]byte) {
	t.Helper()
	secret := getSecret(t, r, name, namespace)
	maps.Copy(secret.Data, kv)
	require.NoError(t, r.client.Update(t.Context(), secret))
}

// failGetOf makes every Get of the secret with the given name return err.
func failGetOf(cl client.Client, name string, err error) client.Client {
	return interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok && key.Name == name {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

// TestReconcileClusterInitFailsOnMissingSystemUserCredentials checks that a
// system user whose credentials are missing from the internal secret makes
// bootstrap fail instead of marking the replset initialized without that user.
// clusterMonitor and backup also fail when only the users secret has their
// keys, because reconcileUsers cannot copy them before the users exist.
func TestReconcileClusterInitFailsOnMissingSystemUserCredentials(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	tests := map[string]struct {
		role        psmdbv1.SystemUserRole
		usersSecret bool
	}{
		"clusterAdmin missing":                  {role: psmdbv1.RoleClusterAdmin},
		"clusterAdmin only in the users secret": {role: psmdbv1.RoleClusterAdmin, usersSecret: true},
		"clusterMonitor only in the users secret": {
			role:        psmdbv1.RoleClusterMonitor,
			usersSecret: true,
		},
		"backup only in the users secret": {role: psmdbv1.RoleBackup, usersSecret: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			exec := &replsetInitExecRecorder{authCheckErr: errors.New("Authentication failed")}
			provider := &initMongoClientProvider{
				clusterAdminErr: errors.New("dial: no reachable servers"),
				userAdminErr:    errors.New("userAdmin client requested"),
			}
			r, cr, rs := setupReplsetInitTest(t, provider, exec)
			if tt.usersSecret {
				createUsersSecret(t, r, cr)
			}
			removeSecretKeys(t, r, cr, psmdbv1.InternalUserSecretName(cr), roleKeys(tt.role)...)

			_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
			require.ErrorIs(t, err, errCredentialsNotFound)
			assert.Contains(t, err.Error(), "create system users")
			assert.Contains(t, err.Error(), string(tt.role))
			if tt.usersSecret {
				assert.Contains(t, err.Error(), "delete "+psmdbv1.InternalUserSecretName(cr), "the error says how to recover")
			} else {
				assert.NotContains(t, err.Error(), "delete ", "no recovery hint when the users secret lacks the keys")
			}
			assert.False(t, cr.Status.Replsets[rs.Name].Initialized, "initialized must stay false")
			assert.False(t, hasInitCondition(cr, rs.Name))
		})
	}
}

// TestReconcileClusterInitRecoversByDeletingInternalSecret follows the recovery
// hint of the bootstrap error: delete the internal secret, reconcileUsers
// recreates it from the users secret, and the next reconcile initializes the
// replset with every system user.
func TestReconcileClusterInitRecoversByDeletingInternalSecret(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	users := newUserStoreClient()
	exec := &replsetInitExecRecorder{authCheckErr: errors.New("Authentication failed")}
	provider := &initMongoClientProvider{clusterAdminErr: errors.New("dial: no reachable servers"), userAdminClient: users}
	r, cr, rs := setupReplsetInitTest(t, provider, exec)
	createUsersSecret(t, r, cr)
	internal := psmdbv1.InternalUserSecretName(cr)
	removeSecretKeys(t, r, cr, internal, roleKeys(psmdbv1.RoleClusterMonitor)...)

	_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
	require.ErrorIs(t, err, errCredentialsNotFound)
	require.Contains(t, err.Error(), "delete "+internal)
	require.False(t, cr.Status.Replsets[rs.Name].Initialized)

	require.NoError(t, r.client.Delete(t.Context(), getTestSecret(t, r, cr, internal)))
	require.NoError(t, r.reconcileUsers(t.Context(), cr, []*psmdbv1.ReplsetSpec{rs}))
	_, err = getCredentials(getTestSecret(t, r, cr, internal), psmdbv1.RoleClusterMonitor)
	require.NoError(t, err, "reconcileUsers recreates the internal secret with the keys")

	_, _, err = r.reconcileCluster(t.Context(), cr, rs, nil)
	require.NoError(t, err)
	assert.True(t, cr.Status.Replsets[rs.Name].Initialized)
	assert.True(t, hasInitCondition(cr, rs.Name))
	assert.ElementsMatch(t, []string{"clusterAdmin", "clusterMonitor", "backup", "databaseAdmin"}, createdUsers(users))
}

// TestRoleCredentialsReturnsUnexpectedErrors checks that only a missing
// username or password is handled as missing credentials. Any other error,
// such as a role without secret keys, is returned also on an initialized
// replset, where missing credentials are only logged.
func TestRoleCredentialsReturnsUnexpectedErrors(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	r, cr, _ := setupReplsetInitTest(t, &initMongoClientProvider{}, &replsetInitExecRecorder{})
	removeSecretKeys(t, r, cr, psmdbv1.InternalUserSecretName(cr), roleKeys(psmdbv1.RoleBackup)...)

	users, err := r.roleCredentials(t.Context(), cr, []psmdbv1.SystemUserRole{psmdbv1.RoleBackup, psmdbv1.RoleClusterAdmin}, false)
	require.NoError(t, err, "missing credentials are skipped on an initialized replset")
	require.Len(t, users, 1)

	_, err = r.roleCredentials(t.Context(), cr, []psmdbv1.SystemUserRole{psmdbv1.SystemUserRole("unknown")}, false)
	require.Error(t, err)
	assert.NotErrorIs(t, err, errCredentialsNotFound)
	assert.Contains(t, err.Error(), "invalid role unknown")
}

// TestReconcileClusterRetryAfterFailedBootstrapStaysUninitialized covers a
// bootstrap that failed on a missing system user. When a later reconcile can
// log in as clusterAdmin, however clusterAdmin came to exist, it must still
// fail instead of marking the replset initialized without that user, also
// while a restore of the cluster is running. A failed check writes no users
// and no roles.
func TestReconcileClusterRetryAfterFailedBootstrapStaysUninitialized(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	tests := map[string]struct {
		restore *psmdbv1.PerconaServerMongoDBRestoreStatus
	}{
		"no restore":  {},
		"new restore": {restore: &psmdbv1.PerconaServerMongoDBRestoreStatus{}},
		"restore waiting for cluster sync": {restore: &psmdbv1.PerconaServerMongoDBRestoreStatus{
			State:         psmdbv1.RestoreStateWaiting,
			WaitingReason: psmdbv1.RestoreWaitingReasonClusterSync,
		}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			users := newUserStoreClient()
			exec := &replsetInitExecRecorder{authCheckErr: errors.New("Authentication failed")}
			provider := &initMongoClientProvider{clusterAdminErr: errors.New("dial: no reachable servers"), userAdminClient: users}
			r, cr, rs := setupReplsetInitTest(t, provider, exec)
			removeSecretKeys(t, r, cr, psmdbv1.InternalUserSecretName(cr), roleKeys(psmdbv1.RoleBackup)...)

			_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
			require.ErrorIs(t, err, errCredentialsNotFound)
			require.Empty(t, createdUsers(users))

			provider.clusterAdminErr = nil
			if tt.restore != nil {
				rst := &psmdbv1.PerconaServerMongoDBRestore{
					Name: "restore", Namespace: cr.Namespace,
					Spec:   psmdbv1.PerconaServerMongoDBRestoreSpec{ClusterName: cr.Name},
					Status: *tt.restore,
				}
				require.NoError(t, r.client.Create(t.Context(), rst))
				running, err := r.isRestoreRunning(t.Context(), cr)
				require.NoError(t, err)
				require.True(t, running, "the restore must count as running")
			}

			_, _, err = r.reconcileCluster(t.Context(), cr, rs, nil)
			require.ErrorIs(t, err, errCredentialsNotFound)
			assert.Contains(t, err.Error(), string(psmdbv1.RoleBackup))
			assert.False(t, cr.Status.Replsets[rs.Name].Initialized, "initialized must stay false")
			assert.False(t, hasInitCondition(cr, rs.Name))
			assert.Empty(t, createdUsers(users))
			assert.Empty(t, users.roles)
		})
	}
}

// TestReconcileClusterBootstrapDuringRestoreWritesNothing checks that a
// replset that is not marked initialized only checks the system user
// credentials while a restore is running, and an initialized one skips the
// system user step. A logical restore swaps users and roles in admin, so the
// operator must not connect as userAdmin then.
func TestReconcileClusterBootstrapDuringRestoreWritesNothing(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	tests := map[string]struct {
		initialized     bool
		removeInternal  []string
		wantErrIs       error
		wantInitialized bool
	}{
		"complete credentials mark the replset initialized": {
			wantInitialized: true,
		},
		"missing credentials keep the replset uninitialized": {
			removeInternal: roleKeys(psmdbv1.RoleBackup),
			wantErrIs:      errCredentialsNotFound,
		},
		"initialized replset skips the system user step": {
			initialized:     true,
			removeInternal:  roleKeys(psmdbv1.RoleBackup),
			wantInitialized: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			userAdminErr := errors.New("userAdmin client requested")
			provider := &initMongoClientProvider{userAdminErr: userAdminErr}
			r, cr, rs := setupReplsetInitTest(t, provider, &replsetInitExecRecorder{})
			if tt.initialized {
				cr.Status.Replsets[rs.Name] = psmdbv1.ReplsetStatus{Initialized: true}
			}
			removeSecretKeys(t, r, cr, psmdbv1.InternalUserSecretName(cr), tt.removeInternal...)
			require.NoError(t, r.client.Create(t.Context(), &psmdbv1.PerconaServerMongoDBRestore{
				Name: "restore", Namespace: cr.Namespace,
				Spec:   psmdbv1.PerconaServerMongoDBRestoreSpec{ClusterName: cr.Name},
				Status: psmdbv1.PerconaServerMongoDBRestoreStatus{State: psmdbv1.RestoreStateRunning},
			}))

			_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
			require.NotErrorIs(t, err, userAdminErr, "no userAdmin connection during a restore")
			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantInitialized, cr.Status.Replsets[rs.Name].Initialized)
			if !tt.initialized {
				assert.Equal(t, tt.wantInitialized, hasInitCondition(cr, rs.Name))
			}
		})
	}
}

// TestReconcileClusterInitCreatesPendingUserAfterSync follows a role whose
// keys are only in the users secret through bootstrap, the internal secret
// sync in reconcileUsers, and the next reconcile, which creates the user.
// reconcileUsers syncs only a ready cluster, so the test sets the state to
// ready; it does not check what makes the cluster ready.
func TestReconcileClusterInitCreatesPendingUserAfterSync(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	for _, role := range []psmdbv1.SystemUserRole{psmdbv1.RoleDatabaseAdmin, psmdbv1.RoleSearch} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()

			users := newUserStoreClient()
			exec := &replsetInitExecRecorder{authCheckErr: errors.New("Authentication failed")}
			provider := &initMongoClientProvider{clusterAdminErr: errors.New("dial: no reachable servers"), userAdminClient: users}
			r, cr, rs := setupReplsetInitTest(t, provider, exec)
			// The connection string secret that reconcileUsers writes then needs no TLS secret.
			cr.Spec.TLS = &psmdbv1.TLSSpec{Mode: psmdbv1.TLSModeDisabled}
			cr.Spec.Unsafe.TLS = true
			if role == psmdbv1.RoleSearch {
				cr.Spec.Search = &psmdbv1.SearchSpec{Enabled: true}
			}
			createUsersSecret(t, r, cr)
			removeSecretKeys(t, r, cr, psmdbv1.InternalUserSecretName(cr), roleKeys(role)...)

			_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
			require.NoError(t, err)
			require.True(t, cr.Status.Replsets[rs.Name].Initialized)
			assert.NotContains(t, createdUsers(users), string(role))

			provider.clusterAdminErr = nil
			cr.Status.State = psmdbv1.AppStateReady
			require.NoError(t, r.reconcileUsers(t.Context(), cr, []*psmdbv1.ReplsetSpec{rs}))
			_, err = getCredentials(getTestSecret(t, r, cr, psmdbv1.InternalUserSecretName(cr)), role)
			require.NoError(t, err, "reconcileUsers copies the keys to the internal secret")

			_, _, err = r.reconcileCluster(t.Context(), cr, rs, nil)
			require.NoError(t, err)
			assert.Contains(t, createdUsers(users), string(role))
		})
	}
}

// TestReconcileClusterRunningSkipsMissingCredentials checks that an
// initialized replset keeps reconciling when a system user has no usable
// credentials, for example an empty password that reconcileUsersSecret does
// not refill. The other users are still created.
func TestReconcileClusterRunningSkipsMissingCredentials(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	users := newUserStoreClient()
	r, cr, rs := setupReplsetInitTest(t, &initMongoClientProvider{userAdminClient: users}, &replsetInitExecRecorder{})
	cr.Status.Replsets[rs.Name] = psmdbv1.ReplsetStatus{Initialized: true}

	createUsersSecret(t, r, cr)
	empty := map[string][]byte{psmdbv1.EnvMongoDBBackupPassword: {}}
	setSecretKeys(t, r, cr, cr.Spec.Secrets.Users, empty)
	setSecretKeys(t, r, cr, psmdbv1.InternalUserSecretName(cr), empty)
	require.NoError(t, r.reconcileUsersSecret(t.Context(), cr))
	_, err := getCredentials(getTestSecret(t, r, cr, cr.Spec.Secrets.Users), psmdbv1.RoleBackup)
	require.ErrorIs(t, err, errCredentialsNotFound, "reconcileUsersSecret does not refill an empty password")

	_, _, err = r.reconcileCluster(t.Context(), cr, rs, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"clusterAdmin", "clusterMonitor", "databaseAdmin"}, createdUsers(users))
}

func TestCreateOrUpdateSystemUsersCredentials(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	allCoreUsers := []string{"clusterAdmin", "clusterMonitor", "backup", "databaseAdmin"}

	tests := map[string]struct {
		// running calls createOrUpdateSystemUsers for an initialized replset.
		running   bool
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
		// wantUsers is empty on an error: credentials are read before any write.
		wantUsers []string
	}{
		"missing clusterAdmin credentials return an error": {
			removeInternal: roleKeys(psmdbv1.RoleClusterAdmin),
			wantErrIs:      errCredentialsNotFound,
		},
		"clusterAdmin only in the users secret returns an error": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleClusterAdmin),
			wantErrIs:      errCredentialsNotFound,
		},
		"clusterMonitor only in the users secret returns an error": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleClusterMonitor),
			wantErrIs:      errCredentialsNotFound,
		},
		"backup only in the users secret returns an error": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleBackup),
			wantErrIs:      errCredentialsNotFound,
		},
		"databaseAdmin missing from both secrets returns an error": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleDatabaseAdmin),
			removeUsers:    roleKeys(psmdbv1.RoleDatabaseAdmin),
			wantErrIs:      errCredentialsNotFound,
		},
		"databaseAdmin is managed at crVersion 1.13.0": {
			crVersion:      "1.13.0",
			removeInternal: roleKeys(psmdbv1.RoleDatabaseAdmin),
			wantErrIs:      errCredentialsNotFound,
		},
		"databaseAdmin is not managed before crVersion 1.13.0": {
			crVersion:      "1.12.0",
			removeInternal: roleKeys(psmdbv1.RoleDatabaseAdmin),
			wantUsers:      []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"backup username without password returns an error": {
			removeInternal: []string{psmdbv1.EnvMongoDBBackupPassword},
			wantErrIs:      errCredentialsNotFound,
		},
		"backup password without username returns an error": {
			removeInternal: []string{psmdbv1.EnvMongoDBBackupUser},
			wantErrIs:      errCredentialsNotFound,
		},
		"databaseAdmin username without password in the internal secret returns an error": {
			usersSecret:    true,
			removeInternal: []string{psmdbv1.EnvMongoDBDatabaseAdminPassword},
			wantErrIs:      errCredentialsNotFound,
		},
		"databaseAdmin password without username in the internal secret is pending sync": {
			usersSecret:    true,
			removeInternal: []string{psmdbv1.EnvMongoDBDatabaseAdminUser},
			wantUsers:      []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"databaseAdmin pending sync is skipped": {
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleDatabaseAdmin),
			wantUsers:      []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"search pending sync is skipped": {
			search:      true,
			usersSecret: true,
			wantUsers:   allCoreUsers,
		},
		"search missing from both secrets returns an error": {
			search:    true,
			wantErrIs: errCredentialsNotFound,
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
		},
		"running: missing clusterAdmin credentials are skipped": {
			running:        true,
			removeInternal: roleKeys(psmdbv1.RoleClusterAdmin),
			wantUsers:      []string{"clusterMonitor", "backup", "databaseAdmin"},
		},
		"running: clusterMonitor missing from both secrets is skipped": {
			running:        true,
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleClusterMonitor),
			removeUsers:    roleKeys(psmdbv1.RoleClusterMonitor),
			wantUsers:      []string{"clusterAdmin", "backup", "databaseAdmin"},
		},
		"running: databaseAdmin pending sync is skipped": {
			running:        true,
			usersSecret:    true,
			removeInternal: roleKeys(psmdbv1.RoleDatabaseAdmin),
			wantUsers:      []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"running: missing internal secret returns an error": {
			running:              true,
			deleteInternalSecret: true,
			wantNotFound:         true,
		},
		"running: users secret read error returns an error": {
			running:           true,
			usersSecret:       true,
			removeInternal:    roleKeys(psmdbv1.RoleClusterMonitor),
			usersSecretGetErr: errors.New("etcd timeout"),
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
				removeSecretKeys(t, r, cr, cr.Spec.Secrets.Users, tt.removeUsers...)
			}
			if tt.syncSearch {
				setSecretKeys(t, r, cr, internalName, searchCredentials())
			}
			removeSecretKeys(t, r, cr, internalName, tt.removeInternal...)
			if tt.deleteInternalSecret {
				require.NoError(t, r.client.Delete(t.Context(), getTestSecret(t, r, cr, internalName)))
			}
			if tt.usersSecretGetErr != nil {
				r.client = failGetOf(r.client, cr.Spec.Secrets.Users, tt.usersSecretGetErr)
			}

			err := r.createOrUpdateSystemUsers(t.Context(), cr, rs, !tt.running)
			switch {
			case tt.wantErrIs != nil:
				require.ErrorIs(t, err, tt.wantErrIs)
			case tt.wantNotFound:
				require.True(t, k8serrors.IsNotFound(err), "want a NotFound error, got %v", err)
			case tt.usersSecretGetErr != nil:
				require.ErrorIs(t, err, tt.usersSecretGetErr)
			default:
				require.NoError(t, err)
			}
			assert.ElementsMatch(t, tt.wantUsers, createdUsers(users))
			if err != nil {
				assert.Empty(t, users.roles, "no roles are written when a credential is missing")
			} else {
				assert.NotEmpty(t, users.roles)
			}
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

func removeSecretKeys(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB, name string, keys ...string) {
	t.Helper()
	if len(keys) == 0 {
		return
	}
	secret := getTestSecret(t, r, cr, name)
	for _, k := range keys {
		delete(secret.Data, k)
	}
	require.NoError(t, r.client.Update(t.Context(), secret))
}

func setSecretKeys(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB, name string, kv map[string][]byte) {
	t.Helper()
	secret := getTestSecret(t, r, cr, name)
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

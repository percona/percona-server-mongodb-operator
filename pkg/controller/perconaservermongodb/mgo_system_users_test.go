package perconaservermongodb

import (
	"context"
	"io"
	"sync"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	mongoFake "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo/fake"
)

// TestReconcileClusterInitFailsOnMissingSystemUserCredentials checks that a
// system user whose credentials are missing from the internal secret makes
// bootstrap fail instead of marking the replset initialized without that user.
func TestReconcileClusterInitFailsOnMissingSystemUserCredentials(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	exec := &replsetInitExecRecorder{authCheckErr: errors.New("Authentication failed")}
	provider := &initMongoClientProvider{clusterAdminErr: errors.New("dial: no reachable servers")}
	r, cr, rs := setupReplsetInitTest(t, provider, exec)

	removeRoleCredentials(t, r, cr, psmdbv1.RoleClusterAdmin)

	_, _, err := r.reconcileCluster(t.Context(), cr, rs, nil)
	require.Error(t, err)
	require.ErrorIs(t, err, errCredentialsNotFound)
	assert.Contains(t, err.Error(), "create system users")
	assert.Contains(t, err.Error(), string(psmdbv1.RoleClusterAdmin))

	assert.False(t, cr.Status.Replsets[rs.Name].Initialized, "in-memory initialized must stay false")
	assert.False(t, readInitializedFromAPI(t, r, cr, rs.Name), "persisted initialized must stay false")
	assert.False(t, hasInitCondition(cr, rs.Name))
}

func TestCreateOrUpdateSystemUsersCredentials(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	searchCreds := map[string][]byte{
		psmdbv1.EnvMongoDBSearchUser:     []byte(psmdbv1.RoleSearch),
		psmdbv1.EnvMongoDBSearchPassword: []byte("search123"),
	}

	tests := map[string]struct {
		crVersion string
		search    bool
		mutate    func(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB)
		// wantErrIs and wantErr are checked when set; otherwise no error is expected.
		wantErrIs error
		wantErr   string
		wantUsers []string
	}{
		"missing clusterAdmin credentials return an error": {
			mutate: func(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB) {
				removeRoleCredentials(t, r, cr, psmdbv1.RoleClusterAdmin)
			},
			wantErrIs: errCredentialsNotFound,
			wantErr:   string(psmdbv1.RoleClusterAdmin),
		},
		"missing clusterMonitor credentials return an error": {
			mutate: func(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB) {
				removeRoleCredentials(t, r, cr, psmdbv1.RoleClusterMonitor)
			},
			wantErrIs: errCredentialsNotFound,
			wantErr:   string(psmdbv1.RoleClusterMonitor),
			wantUsers: []string{"clusterAdmin"},
		},
		"missing backup credentials return an error": {
			mutate: func(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB) {
				removeRoleCredentials(t, r, cr, psmdbv1.RoleBackup)
			},
			wantErrIs: errCredentialsNotFound,
			wantErr:   string(psmdbv1.RoleBackup),
			wantUsers: []string{"clusterAdmin", "clusterMonitor"},
		},
		"missing databaseAdmin credentials return an error after earlier users are created": {
			mutate: func(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB) {
				removeRoleCredentials(t, r, cr, psmdbv1.RoleDatabaseAdmin)
			},
			wantErrIs: errCredentialsNotFound,
			wantErr:   string(psmdbv1.RoleDatabaseAdmin),
			wantUsers: []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"databaseAdmin is not managed before crVersion 1.13.0": {
			crVersion: "1.12.0",
			mutate: func(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB) {
				removeRoleCredentials(t, r, cr, psmdbv1.RoleDatabaseAdmin)
			},
			wantUsers: []string{"clusterAdmin", "clusterMonitor", "backup"},
		},
		"missing internal secret returns an error even for the search role": {
			search: true,
			mutate: func(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB) {
				secret := &corev1.Secret{}
				require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Name: psmdbv1.InternalUserSecretName(cr), Namespace: cr.Namespace}, secret))
				require.NoError(t, r.client.Delete(t.Context(), secret))
			},
			wantErr: "get user secrets",
		},
		"search credentials not synced yet are skipped": {
			search:    true,
			wantUsers: []string{"clusterAdmin", "clusterMonitor", "backup", "databaseAdmin"},
		},
		"search user is created once its credentials are synced": {
			search: true,
			mutate: func(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB) {
				updateInternalSecret(t, r, cr, func(data map[string][]byte) {
					for k, v := range searchCreds {
						data[k] = v
					}
				})
			},
			wantUsers: []string{"clusterAdmin", "clusterMonitor", "backup", "databaseAdmin", string(psmdbv1.RoleSearch)},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			users := &userRecordingClient{Client: mongoFake.NewClient()}
			r, cr, rs := setupReplsetInitTest(t, &initMongoClientProvider{userAdminClient: users}, &replsetInitExecRecorder{})
			if tt.crVersion != "" {
				cr.Spec.CRVersion = tt.crVersion
			}
			if tt.search {
				cr.Spec.Search = &psmdbv1.SearchSpec{Enabled: true}
			}
			if tt.mutate != nil {
				tt.mutate(t, r, cr)
			}

			err := r.createOrUpdateSystemUsers(t.Context(), cr, rs)
			if tt.wantErrIs == nil && tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				if tt.wantErrIs != nil {
					require.ErrorIs(t, err, tt.wantErrIs)
				}
				assert.Contains(t, err.Error(), tt.wantErr)
			}
			assert.ElementsMatch(t, tt.wantUsers, users.created())
		})
	}
}

// userRecordingClient reports every user as absent and records the users
// createOrUpdateSystemUsers creates.
type userRecordingClient struct {
	mongo.Client

	mu    sync.Mutex
	users []string
}

func (c *userRecordingClient) GetUserInfo(context.Context, string, string) (*mongo.User, error) {
	return nil, nil
}

func (c *userRecordingClient) CreateUser(_ context.Context, _, user, _ string, _ ...mongo.Role) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.users = append(c.users, user)
	return nil
}

func (c *userRecordingClient) created() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.users...)
}

func removeRoleCredentials(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB, role psmdbv1.SystemUserRole) {
	t.Helper()
	updateInternalSecret(t, r, cr, func(data map[string][]byte) {
		delete(data, role.EnvKeyUsername())
		delete(data, role.EnvKeyPassword())
	})
}

func updateInternalSecret(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB, mutate func(map[string][]byte)) {
	t.Helper()
	secret := &corev1.Secret{}
	require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Name: psmdbv1.InternalUserSecretName(cr), Namespace: cr.Namespace}, secret))
	mutate(secret.Data)
	require.NoError(t, r.client.Update(t.Context(), secret))
}

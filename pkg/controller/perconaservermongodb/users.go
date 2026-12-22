package perconaservermongodb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/pmm"
)

func getInternalSecretData(cr *api.PerconaServerMongoDB, secret *corev1.Secret) map[string][]byte {
	m := secret.DeepCopy().Data
	if cr.CompareVersion("1.19.0") >= 0 {
		for k, v := range secret.Data {
			m[k+"_ESCAPED"] = []byte(url.QueryEscape(string(v)))
		}
	}
	return m
}

func (r *ReconcilePerconaServerMongoDB) reconcileUsers(ctx context.Context, cr *api.PerconaServerMongoDB, repls []*api.ReplsetSpec) error {
	sysUsersSecretObj := corev1.Secret{}
	err := r.client.Get(
		ctx,
		types.NamespacedName{
			Namespace: cr.Namespace,
			Name:      cr.Spec.Secrets.Users,
		},
		&sysUsersSecretObj,
	)
	if err != nil && k8serrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return errors.Wrapf(err, "get sys users secret '%s'", cr.Spec.Secrets.Users)
	}

	secretName := api.InternalUserSecretName(cr)
	internalSysSecretObj := corev1.Secret{}

	err = r.client.Get(
		ctx,
		types.NamespacedName{
			Namespace: cr.Namespace,
			Name:      secretName,
		},
		&internalSysSecretObj,
	)
	if err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "get internal sys users secret")
	}

	if k8serrors.IsNotFound(err) {
		internalSysUsersSecret := sysUsersSecretObj.DeepCopy()
		internalSysUsersSecret.ObjectMeta = metav1.ObjectMeta{
			Name:      secretName,
			Namespace: cr.Namespace,
			Labels:    naming.ClusterLabels(cr),
		}
		if cr.CompareVersion("1.17.0") < 0 {
			internalSysUsersSecret.Labels = nil
		}
		if cr.CompareVersion("1.19.0") >= 0 {
			internalSysUsersSecret.Data = getInternalSecretData(cr, &sysUsersSecretObj)
		}
		err = r.client.Create(ctx, internalSysUsersSecret)
		if err != nil {
			return errors.Wrap(err, "create internal sys users secret")
		}
		return nil
	}

	// we do this check after work with secret objects because in case of upgrade cluster we need to be sure that internal secret exist
	if cr.Status.State != api.AppStateReady {
		return nil
	}

	cred, err := getCredentials(&sysUsersSecretObj, api.RoleDatabaseAdmin)
	if err != nil {
		return errors.Wrap(err, "get database admin credentials")
	}
	if err := ensureConnectionStringSecret(
		ctx,
		r.client,
		cr,
		naming.SecretDatabaseAdminConnStrName(cr),
		string(api.RoleDatabaseAdmin),
		cred,
		true,
	); err != nil {
		return errors.Wrap(err, "ensure connection string secret")
	}

	dataChanged, err := sysUsersSecretDataChanged(cr, &sysUsersSecretObj, &internalSysSecretObj)
	if err != nil {
		return errors.Wrap(err, "check sys users data changes")
	}

	if !dataChanged || cr.Spec.Unmanaged {
		return nil
	}

	logf.FromContext(ctx).Info("Secret data changed. Updating users...")

	containerNames, err := r.updateSysUsers(ctx, cr, &sysUsersSecretObj, &internalSysSecretObj, repls)
	if err != nil {
		return errors.Wrap(err, "manage sys users")
	}

	if len(containerNames) > 0 {
		rsPodList, err := r.getMongodPods(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "failed to get mongos pods")
		}

		pods := rsPodList.Items

		if cr.Spec.Sharding.Enabled {
			mongosList, err := r.getMongosPods(ctx, cr)
			if err != nil {
				return errors.Wrap(err, "failed to get mongos pods")
			}

			pods = append(pods, mongosList.Items...)

			cfgPodlist, err := psmdb.GetRSPods(ctx, r.client, cr, api.ConfigReplSetName)
			if err != nil {
				return errors.Wrap(err, "failed to get mongos pods")
			}

			pods = append(pods, cfgPodlist.Items...)
		}

		for _, name := range containerNames {
			err = r.killContainer(ctx, pods, name)
			if err != nil {
				return errors.Wrapf(err, "failed to kill %s container", name)
			}
		}
	}

	internalSysSecretObj.Data = sysUsersSecretObj.Data
	if cr.CompareVersion("1.19.0") >= 0 {
		internalSysSecretObj.Data = getInternalSecretData(cr, &sysUsersSecretObj)
	}
	err = r.client.Update(ctx, &internalSysSecretObj)
	if err != nil {
		return errors.Wrap(err, "update internal sys users secret")
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) killContainer(ctx context.Context, pods []corev1.Pod, containerName string) error {
	for _, pod := range pods {
		for _, c := range pod.Spec.Containers {
			if c.Name == containerName {
				logf.FromContext(ctx).Info("Restarting container", "pod", pod.Name, "container", c.Name)

				err := retry.OnError(retry.DefaultBackoff, func(_ error) bool { return true }, func() error {
					stderrBuf := &bytes.Buffer{}

					err := r.clientcmd.Exec(ctx, &pod, containerName, []string{"/bin/sh", "-c", "kill 1"}, nil, nil, stderrBuf, false)
					if err != nil {
						return errors.Wrap(err, "exec command in pod")
					}

					if stderrBuf.Len() != 0 {
						return errors.Errorf("exec command return error: %s", stderrBuf.String())
					}

					return nil
				})
				if err != nil {
					return errors.Wrap(err, "failed to restart container")
				}
			}
		}
	}
	return nil
}

type systemUser struct {
	currName []byte
	name     []byte
	pass     []byte
}

type systemUsers struct {
	currData map[string][]byte // data stored in internal secret
	newData  map[string][]byte // data stored in users secret
	users    []systemUser
}

// add appends user to su.users by given keys if user should be changed
func (su *systemUsers) add(nameKey, passKey string) (changed bool, err error) {
	if len(su.newData[nameKey]) == 0 {
		return false, errors.Errorf("can't find %s in users secret", nameKey)
	}
	if len(su.newData[passKey]) == 0 {
		return false, errors.Errorf("can't find %s in users secret", passKey)
	}

	// no changes, nothing to do with that user
	if bytes.Equal(su.newData[nameKey], su.currData[nameKey]) &&
		bytes.Equal(su.newData[passKey], su.currData[passKey]) {
		return false, nil
	}
	if passKey == api.EnvPMMServerToken {
		return true, nil
	}
	su.users = append(su.users, systemUser{
		currName: su.currData[nameKey],
		name:     su.newData[nameKey],
		pass:     su.newData[passKey],
	})

	return true, nil
}

func (su *systemUsers) len() int {
	return len(su.users)
}

func (r *ReconcilePerconaServerMongoDB) updateSysUsers(ctx context.Context, cr *api.PerconaServerMongoDB, newUsersSec, currUsersSec *corev1.Secret,
	repls []*api.ReplsetSpec,
) ([]string, error) {
	su := systemUsers{
		currData: currUsersSec.Data,
		newData:  newUsersSec.Data,
	}

	containers := []string{}

	type user struct {
		nameKey, passKey string
	}
	users := []user{
		{
			nameKey: api.EnvMongoDBClusterAdminUser,
			passKey: api.EnvMongoDBClusterAdminPassword,
		},

		{
			nameKey: api.EnvMongoDBClusterMonitorUser,
			passKey: api.EnvMongoDBClusterMonitorPassword,
		},

		{
			nameKey: api.EnvMongoDBBackupUser,
			passKey: api.EnvMongoDBBackupPassword,
		},

		// !!! UserAdmin always must be the last to update since we're using it for the mongo connection
		{
			nameKey: api.EnvMongoDBUserAdminUser,
			passKey: api.EnvMongoDBUserAdminPassword,
		},
	}
	// databaseAdmin and search are queued only when the internal secret has
	// their username key. credentialsPendingSync relies on this to skip them
	// at bootstrap until this function copies their keys; keep both in sync.
	if _, ok := currUsersSec.Data[api.EnvMongoDBDatabaseAdminUser]; cr.CompareVersion("1.13.0") >= 0 && ok {
		users = append([]user{
			{
				nameKey: api.EnvMongoDBDatabaseAdminUser,
				passKey: api.EnvMongoDBDatabaseAdminPassword,
			},
		}, users...)
	}
	// Only enqueue the search user for password rotation if it already
	// exists in the internal secret. On first enable the user is
	// provisioned by createOrUpdateSystemUsers; queueing it here would
	// try UpdateUser against a non-existent account.
	if _, ok := currUsersSec.Data[api.EnvMongoDBSearchUser]; ok && cr.IsSearchEnabled() {
		users = append(users, user{
			nameKey: api.EnvMongoDBSearchUser,
			passKey: api.EnvMongoDBSearchPassword,
		})
	}
	if cr.Spec.PMM.Enabled {
		if pmm.SecretHasToken(newUsersSec) {
			users = append([]user{
				{
					nameKey: api.PMMServerToken,
					passKey: api.PMMServerToken,
				},
			}, users...)
		}
	}

	for _, u := range users {
		changed, err := su.add(u.nameKey, u.passKey)
		if err != nil {
			return nil, err
		}

		if changed {
			switch u.nameKey {
			case api.EnvMongoDBBackupUser:
				containers = append(containers, naming.ContainerBackupAgent)
			case api.EnvPMMServerToken:
				containers = append(containers, "pmm-client")
			}
		}
	}

	if su.len() == 0 {
		return containers, nil
	}

	err := r.updateUsers(ctx, cr, su.users, repls)

	return containers, errors.Wrap(err, "mongo: update system users")
}

func (r *ReconcilePerconaServerMongoDB) updateUsers(ctx context.Context, cr *api.PerconaServerMongoDB, users []systemUser, repls []*api.ReplsetSpec) error {
	grp, gCtx := errgroup.WithContext(ctx)

	for i := range repls {
		replset := repls[i]
		grp.Go(func() error {
			client, err := r.mongoClientWithRole(gCtx, cr, replset, api.RoleUserAdmin)
			if err != nil {
				return errors.Wrap(err, "dial:")
			}

			defer func() {
				if err := client.Disconnect(gCtx); err != nil {
					logf.FromContext(ctx).Error(err, "failed to close connection")
				}
			}()

			for _, user := range users {
				if err := user.updateMongo(gCtx, client); err != nil {
					return errors.Wrapf(err, "update users in mongo for replset %s", replset.Name)
				}
			}
			return nil
		})
	}

	return grp.Wait()
}

func (u *systemUser) updateMongo(ctx context.Context, c mongo.Client) error {
	if bytes.Equal(u.currName, u.name) {
		err := c.UpdateUserPass(ctx, "admin", string(u.name), string(u.pass))
		return errors.Wrapf(err, "change password for user %s", u.name)
	}

	err := renameUser(ctx, c, string(u.currName), string(u.name), string(u.pass))
	return errors.Wrapf(err, "update user %s -> %s", u.currName, u.name)
}

// renameUser recreates currName as newName with the same roles. It is safe to retry after a
// partial failure: newName may already exist and currName may already be dropped.
func renameUser(ctx context.Context, c mongo.Client, currName, newName, pass string) error {
	newUser, err := c.GetUserInfo(ctx, newName, "admin")
	if err != nil {
		return errors.Wrap(err, "get new user")
	}
	currUser, err := c.GetUserInfo(ctx, currName, "admin")
	if err != nil {
		return errors.Wrap(err, "get current user")
	}

	switch {
	case newUser != nil:
		if currUser != nil && !compareRoles(currUser.Roles, newUser.Roles) {
			return errors.Errorf("cannot rename %s to existing user %s with different roles", currName, newName)
		}
		if err := c.UpdateUserPass(ctx, "admin", newName, pass); err != nil {
			return errors.Wrap(err, "change password")
		}
	case currUser != nil:
		if err := c.CreateUser(ctx, "admin", newName, pass, currUser.Roles...); err != nil {
			return errors.Wrap(err, "create user")
		}
	default:
		return errors.Errorf("neither %s nor %s exists", currName, newName)
	}

	if currUser == nil {
		return nil
	}
	return errors.Wrap(c.DropUser(ctx, "admin", currName), "drop user")
}

func sysUsersSecretDataChanged(cr *api.PerconaServerMongoDB, usersSecret, internalSecret *corev1.Secret) (bool, error) {
	newData := getInternalSecretData(cr, usersSecret)
	newDataJSON, err := json.Marshal(newData)
	if err != nil {
		return false, err
	}
	newHash := sha256Hash(newDataJSON)

	oldDataJSON, err := json.Marshal(internalSecret.Data)
	if err != nil {
		return false, err
	}
	oldHash := sha256Hash(oldDataJSON)

	return oldHash != newHash, nil
}

func sha256Hash(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

package perconaservermongodb

import (
	"context"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/secret"
	pkgSecret "github.com/percona/percona-server-mongodb-operator/pkg/secret"
)

func getUserSecret(ctx context.Context, cl client.Reader, cr *api.PerconaServerMongoDB, name string) (corev1.Secret, error) {
	secrets := corev1.Secret{}
	err := cl.Get(ctx, types.NamespacedName{Name: name, Namespace: cr.Namespace}, &secrets)
	return secrets, errors.Wrapf(err, "get secret %s", name)
}

// getUsersSecretIfExists returns the users secret from spec.secrets.users, or
// an empty secret if it does not exist.
func (r *ReconcilePerconaServerMongoDB) getUsersSecretIfExists(ctx context.Context, cr *api.PerconaServerMongoDB) (*corev1.Secret, error) {
	secret, err := getUserSecret(ctx, r.client, cr, cr.Spec.Secrets.Users)
	if k8serrors.IsNotFound(err) {
		return &corev1.Secret{}, nil
	}
	if err != nil {
		return nil, err
	}
	return &secret, nil
}

// credentialsPendingSync reports whether the credentials of role are only in
// usersSecret and reconcileUsers can copy them to internalSecret without
// changing MongoDB. That holds for databaseAdmin and search while the internal
// secret has no username key for them (see updateSysUsers). Once the keys are
// copied, the user is created on a later reconcile. reconcileUsers copies them
// only when the cluster is ready, so the user is created only after the
// cluster first reaches the ready state.
//
// The other roles are never pending: reconcileUsers renames them in MongoDB
// before it copies the secret, which fails while the user does not exist, and
// the mongod healthcheck logs in as clusterMonitor.
func credentialsPendingSync(role api.SystemUserRole, internalSecret, usersSecret *corev1.Secret) bool {
	if role != api.RoleDatabaseAdmin && role != api.RoleSearch {
		return false
	}
	if _, ok := internalSecret.Data[role.EnvKeyUsername()]; ok {
		return false
	}
	_, err := getCredentials(usersSecret, role)
	return err == nil
}

func getInternalCredentials(ctx context.Context, cl client.Reader, cr *api.PerconaServerMongoDB, role api.SystemUserRole) (psmdb.Credentials, error) {
	usersSecret, err := getUserSecret(ctx, cl, cr, api.UserSecretName(cr))
	if err != nil {
		return psmdb.Credentials{}, err
	}
	return getCredentials(&usersSecret, role)
}

// errCredentialsNotFound means the secret has no username or password for a role.
var errCredentialsNotFound = errors.New("credentials not found")

func getCredentials(secret *corev1.Secret, role api.SystemUserRole) (psmdb.Credentials, error) {
	creds := psmdb.Credentials{AuthSource: "admin"}
	envKeyUser, envKeyPass := role.EnvKeyUsername(), role.EnvKeyPassword()
	if envKeyUser == "" || envKeyPass == "" {
		return creds, errors.Errorf("invalid role %s", string(role))
	}
	creds.Username = string(secret.Data[envKeyUser])
	creds.Password = string(secret.Data[envKeyPass])

	if creds.Username == "" || creds.Password == "" {
		return creds, errors.Wrapf(errCredentialsNotFound, "role %s", role)
	}

	return creds, nil
}

func ensureConnectionStringSecret(
	ctx context.Context,
	cl client.Client,
	cr *api.PerconaServerMongoDB,
	secretName, keyPrefix string,
	cred psmdb.Credentials,
	includeReplsets bool,
) error {
	connStrSecret := &corev1.Secret{
		Name:      secretName,
		Namespace: cr.Namespace,
	}

	_, err := controllerutil.CreateOrUpdate(ctx, cl, connStrSecret, func() error {
		connStrSecret.Data = make(map[string][]byte)
		connStrSecret.Labels = naming.ClusterLabels(cr)
		if err := fillUserConnectionString(ctx, cl, connStrSecret.Data, cr, keyPrefix, cred, includeReplsets); err != nil {
			return errors.Wrap(err, "fill user connection string")
		}
		if err := controllerutil.SetOwnerReference(cr, connStrSecret, cl.Scheme()); err != nil {
			return errors.Wrap(err, "set owner reference")
		}
		return nil
	})
	return errors.Wrap(err, "create or update")
}

func ensureCustomUsersConnectionStringSecrets(
	ctx context.Context,
	cl client.Client,
	cr *api.PerconaServerMongoDB,
	users []api.User,
) error {
	m := map[string][]api.User{}
	for _, u := range users {
		secretName := u.SecretName(cr)
		if u.IsExternalDB() {
			continue
		}
		m[secretName] = append(m[secretName], u)
	}

	for secretName, users := range m {
		secret := &corev1.Secret{}
		err := cl.Get(ctx, types.NamespacedName{Name: secretName, Namespace: cr.Namespace}, secret)
		if err != nil {
			return err
		}

		connStrSecret := &corev1.Secret{
			Name:      naming.SecretCustomUserConnStrName(cr, &users[0]),
			Namespace: cr.Namespace,
		}

		if _, err := controllerutil.CreateOrUpdate(ctx, cl, connStrSecret, func() error {
			connStrSecret.Data = make(map[string][]byte)
			connStrSecret.Labels = naming.ClusterLabels(cr)
			for _, user := range users {
				userSecretPassKey := user.Name
				if user.PasswordSecretRef != nil {
					userSecretPassKey = user.PasswordSecretRef.Key
				}

				cred := psmdb.Credentials{
					Username:   user.Name,
					Password:   string(secret.Data[userSecretPassKey]),
					AuthSource: user.DB,
				}
				if err := fillUserConnectionString(ctx, cl, connStrSecret.Data, cr, user.Name, cred, !cr.Spec.Sharding.Enabled); err != nil {
					return errors.Wrap(err, "fill user connection string")
				}
			}
			if err := controllerutil.SetOwnerReference(secret, connStrSecret, cl.Scheme()); err != nil {
				return errors.Wrap(err, "set owner reference")
			}
			return nil
		}); err != nil {
			return err
		}
	}

	return nil
}

func fillUserConnectionString(ctx context.Context, cl client.Client, data map[string][]byte, cr *api.PerconaServerMongoDB, keyPrefix string, cred psmdb.Credentials, includeReplsets bool) error {
	keyPrefix = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' ||
			r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, keyPrefix)

	if includeReplsets {
		for _, rs := range cr.GetAllReplsets() {
			cfg, err := psmdb.MongoConfig(ctx, cl, cr, cr.Spec.ClusterServiceDNSMode, rs, cred, false)
			if err != nil {
				return errors.Wrap(err, "mongo config")
			}

			key := keyPrefix + "_" + rs.Name
			connStr := cfg.URI()
			if connStr != "" {
				data[key+"_connectionString"] = []byte(connStr)
				data[key+"_connectionStringSrv"] = []byte(cfg.SRVURI(strings.Join([]string{
					naming.ServiceName(cr, rs),
					cr.Namespace,
					cr.Spec.ClusterServiceDNSSuffix,
				}, ".")))
			}

			if rs.Expose.Enabled {
				cfg, err := psmdb.MongoConfig(ctx, cl, cr, api.DNSModeExternal, rs, cred, true)
				if err != nil {
					return errors.Wrap(err, "mongo config")
				}
				if exposedConnStr := cfg.URI(); exposedConnStr != "" && exposedConnStr != connStr {
					data[key+"_connectionStringExposed"] = []byte(exposedConnStr)
				}
			}
		}
	}

	if cr.Spec.Sharding.Enabled {
		servicePerPod := cr.Spec.Sharding.Mongos.Expose.ServicePerPod
		mongosCfg, err := psmdb.MongosConfig(ctx, cl, cr, cred, true, servicePerPod)
		if err != nil {
			return errors.Wrap(err, "mongos config")
		}
		connStr := mongosCfg.URI()
		if connStr != "" {
			data[keyPrefix+"_mongos_connectionString"] = []byte(mongosCfg.URI())
		}

		if servicePerPod {
			mongosCfg, err := psmdb.MongosConfig(ctx, cl, cr, cred, false, true)
			if err != nil {
				return errors.Wrap(err, "mongos config")
			}
			connStr := mongosCfg.URI()
			if connStr != "" {
				data[keyPrefix+"_mongos_connectionStringExposed"] = []byte(mongosCfg.URI())
			}
		}
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileUsersSecret(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	secretObj := corev1.Secret{}
	err := r.client.Get(
		ctx,
		types.NamespacedName{
			Namespace: cr.Namespace,
			Name:      cr.Spec.Secrets.Users,
		},
		&secretObj,
	)
	if err == nil {
		shouldUpdate, err := fillSecretData(ctx, cr, secretObj.Data, true, r.secretProviderHandler)
		if err != nil {
			return errors.Wrap(err, "failed to fill secret data")
		}
		if shouldUpdate {
			err = r.client.Update(ctx, &secretObj)
		}
		return errors.Wrap(err, "update users secret")
	} else if k8serrors.IsNotFound(err) && cr.Spec.Unmanaged {
		return errors.Errorf("users secret '%s' is required for unmanaged clusters", cr.Spec.Secrets.Users)
	} else if !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "get users secret")
	}

	data := make(map[string][]byte)
	_, err = fillSecretData(ctx, cr, data, false, r.secretProviderHandler)
	if err != nil {
		return errors.Wrap(err, "fill users secret")
	}
	secretObj = corev1.Secret{
		Name:      cr.Spec.Secrets.Users,
		Namespace: cr.Namespace,
		Labels:    naming.ClusterLabels(cr),
		Data:      data,
		Type:      corev1.SecretTypeOpaque,
	}
	if cr.CompareVersion("1.17.0") < 0 {
		secretObj.Labels = nil
	}
	err = r.client.Create(ctx, &secretObj)
	if err != nil {
		return fmt.Errorf("create Users secret: %v", err)
	}

	return nil
}

func fillSecretData(ctx context.Context, cr *api.PerconaServerMongoDB, data map[string][]byte, secretExists bool, ph *pkgSecret.ProviderHandler) (bool, error) {
	log := logf.FromContext(ctx)

	if data == nil {
		data = make(map[string][]byte)
	}

	var changes bool
	var err error

	if ph != nil {
		changes, err = ph.FillSecretData(ctx, cr, data, secretExists)
		if err != nil {
			if pkgSecret.IsCriticalErr(err) || !secretExists {
				return false, errors.Wrap(err, "failed to fill secret from secret provider")
			}
			log.Error(err, "failed to fill secret from secret provider")
		}
	}

	userMap := map[string]string{
		api.EnvMongoDBBackupUser:         string(api.RoleBackup),
		api.EnvMongoDBClusterAdminUser:   string(api.RoleClusterAdmin),
		api.EnvMongoDBClusterMonitorUser: string(api.RoleClusterMonitor),
		api.EnvMongoDBUserAdminUser:      string(api.RoleUserAdmin),
	}
	passKeys := []string{
		api.EnvMongoDBClusterAdminPassword,
		api.EnvMongoDBUserAdminPassword,
		api.EnvMongoDBBackupPassword,
		api.EnvMongoDBClusterMonitorPassword,
	}
	if cr.CompareVersion("1.13.0") >= 0 {
		userMap[api.EnvMongoDBDatabaseAdminUser] = string(api.RoleDatabaseAdmin)
		passKeys = append(passKeys, api.EnvMongoDBDatabaseAdminPassword)
	}

	if cr.IsSearchEnabled() {
		userMap[api.EnvMongoDBSearchUser] = string(api.RoleSearch)
		passKeys = append(passKeys, api.EnvMongoDBSearchPassword)
	}

	for user, role := range userMap {
		if _, ok := data[user]; !ok {
			data[user] = []byte(role)
			changes = true
		}
	}

	for _, k := range passKeys {
		if _, ok := data[k]; !ok {
			data[k], err = secret.GeneratePassword()
			if err != nil {
				return false, errors.Wrapf(err, "create %s password", k)
			}
			changes = true
		}
	}
	return changes, nil
}

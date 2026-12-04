package vault

import (
	"bytes"
	"context"
	"path"
	"strings"
	"time"

	vault "github.com/hashicorp/vault/api"
	auth "github.com/hashicorp/vault/api/auth/kubernetes"
	"github.com/pkg/errors"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/secret"
)

const (
	// serviceAccountTokenAudience is the audience of the tokens the operator
	// requests for Vault Kubernetes auth. The Vault role must accept this
	// audience.
	serviceAccountTokenAudience = "vault"
	// serviceAccountTokenExpirationSeconds is the shortest lifetime the
	// TokenRequest API accepts. The token is used only for the login request.
	serviceAccountTokenExpirationSeconds int64 = 600
)

type vaultClient struct {
	c kvClient

	mountPath string
	keyPath   string
}

func newClient(ctx context.Context, cl client.Client, cr *api.PerconaServerMongoDB) (*vaultClient, error) {
	spec := cr.Spec.VaultSpec
	if spec == nil || spec.EndpointURL == "" {
		return nil, nil
	}

	config := vault.DefaultConfig()
	config.Address = spec.EndpointURL

	if spec.TLSSecret != "" {
		sec := new(corev1.Secret)
		if err := cl.Get(ctx, types.NamespacedName{
			Name:      spec.TLSSecret,
			Namespace: cr.Namespace,
		}, sec); err != nil {
			werr := errors.Wrap(err, "get vault tls secret")
			if k8serrors.IsNotFound(err) {
				return nil, secret.NewCriticalErr(werr)
			}
			return nil, werr
		}

		ca, ok := sec.Data["ca.crt"]
		if !ok {
			return nil, secret.NewCriticalErr(errors.New("tls secret does not have ca.crt key"))
		}

		if err := config.ConfigureTLS(&vault.TLSConfig{
			CACertBytes: ca,
		}); err != nil {
			return nil, errors.Wrap(err, "configure TLS")
		}
	}

	client, err := vault.NewClient(config)
	if err != nil {
		return nil, errors.Wrap(err, "unable to initialize Vault client")
	}

	if spec.SyncUsersSpec.TokenSecret != "" {
		tokenSecret := new(corev1.Secret)
		if err := cl.Get(ctx, types.NamespacedName{Name: spec.SyncUsersSpec.TokenSecret, Namespace: cr.Namespace}, tokenSecret); err != nil {
			werr := errors.Wrap(err, "failed to get tokenSecret")
			if k8serrors.IsNotFound(err) {
				return nil, secret.NewCriticalErr(werr)
			}
			return nil, werr
		}
		if _, ok := tokenSecret.Data["token"]; !ok {
			return nil, secret.NewCriticalErr(errors.New("expected `token` key is not present in the .syncUsers.tokenSecret data"))
		}
		client.SetToken(string(tokenSecret.Data["token"]))
	} else {
		// Log in with a token of the service account set in the CR, not with
		// the operator's own.
		saToken, err := requestServiceAccountToken(ctx, cl, cr)
		if err != nil {
			return nil, err
		}
		k8sAuth, err := auth.NewKubernetesAuth(spec.SyncUsersSpec.Role, auth.WithServiceAccountToken(saToken))
		if err != nil {
			return nil, errors.Wrap(err, "unable to initialize Kubernetes auth method")
		}

		authSecret, err := client.Auth().Login(ctx, k8sAuth)
		if err != nil {
			return nil, errors.Wrap(err, "unable to log in with Kubernetes auth")
		}
		if authSecret == nil {
			return nil, errors.New("no auth secret was returned after login")
		}
	}

	mountPath := "secret"
	keyPath := path.Join("psmdb", spec.SyncUsersSpec.Role, cr.Namespace, cr.Name, "users")
	if spec.SyncUsersSpec.MountPath != "" {
		mountPath = spec.SyncUsersSpec.MountPath
	}
	if spec.SyncUsersSpec.KeyPath != "" {
		keyPath = spec.SyncUsersSpec.KeyPath
	}
	return &vaultClient{
		keyPath:   keyPath,
		mountPath: mountPath,
		c:         &rawClient{c: client},
	}, nil
}

// requestServiceAccountToken returns a short-lived token with the Vault
// audience for spec.vault.syncUsers.serviceAccountName in the CR namespace.
func requestServiceAccountToken(ctx context.Context, cl client.Client, cr *api.PerconaServerMongoDB) (string, error) {
	name := cr.Spec.VaultSpec.SyncUsersSpec.ServiceAccountName
	if name == "" {
		err := errors.New("spec.vault.syncUsers.serviceAccountName must be set when spec.vault.syncUsers.tokenSecret is empty")
		// Clusters created before 1.24.0 may still rely on the operator's own
		// token. Vault sync stops for them, but a critical error would also
		// stop the rest of the reconcile (finalizers, pause, scaling).
		if cr.CompareVersion("1.24.0") < 0 {
			return "", err
		}
		return "", secret.NewCriticalErr(err)
	}

	sa := &corev1.ServiceAccount{
		Name:      name,
		Namespace: cr.Namespace,
	}
	tr := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences:         []string{serviceAccountTokenAudience},
			ExpirationSeconds: new(serviceAccountTokenExpirationSeconds),
		},
	}
	if err := cl.SubResource("token").Create(ctx, sa, tr); err != nil {
		werr := errors.Wrapf(err, "request token for service account %s", name)
		if k8serrors.IsNotFound(err) {
			return "", secret.NewCriticalErr(werr)
		}
		return "", werr
	}
	if tr.Status.Token == "" {
		return "", errors.Errorf("empty token returned for service account %s", name)
	}
	return tr.Status.Token, nil
}

func (v *vaultClient) FillSecretData(ctx context.Context, cr *api.PerconaServerMongoDB, data map[string][]byte, secretExists bool) (bool, error) {
	if v == nil {
		return false, nil
	}

	if requestInterval, ok := vaultRequestInterval(cr); ok && secretExists {
		if cr.Status.VaultLastRequestedAt != nil && time.Since(cr.Status.VaultLastRequestedAt.Time) < requestInterval {
			return false, nil
		}
	}

	vaultData, err := v.getUsersSecret(ctx)
	if err != nil {
		return false, errors.Wrap(err, "get users secret")
	}

	if _, ok := vaultRequestInterval(cr); ok {
		for _, value := range vaultData {
			if _, ok := value.(string); !ok {
				return false, errors.Errorf("value type assertion failed: %T %#v", value, value)
			}
		}
		now := metav1.NewTime(time.Now())
		cr.Status.VaultLastRequestedAt = &now
	}

	if len(vaultData) == 0 {
		log := logf.FromContext(ctx)
		log.Info("no data found in Vault", "keyPath", v.keyPath, "mountPath", v.mountPath)
		return false, nil
	}

	shouldUpdate := false
	for k, v := range vaultData {
		value, ok := v.(string)
		if !ok {
			return false, errors.Errorf("value type assertion failed: %T %#v", v, v)
		}

		secretPass, ok := data[k]
		if !ok || !bytes.Equal(secretPass, []byte(value)) {
			shouldUpdate = true
			data[k] = []byte(value)
		}
	}
	return shouldUpdate, nil
}

func vaultRequestInterval(cr *api.PerconaServerMongoDB) (time.Duration, bool) {
	if cr == nil || cr.Spec.VaultSpec == nil || cr.Spec.VaultSpec.RequestInterval == nil {
		return 0, false
	}
	return cr.Spec.VaultSpec.RequestInterval.Duration, true
}

func (v *vaultClient) getUsersSecret(ctx context.Context) (map[string]any, error) {
	if v == nil {
		return nil, nil
	}
	log := logf.FromContext(ctx)

	sec, err := v.c.KVv2(v.mountPath).Get(ctx, v.keyPath)
	if errors.Is(err, vault.ErrSecretNotFound) {
		log.Info("secret is not found in the vault", "mountPath", v.mountPath, "keyPath", v.keyPath)
		return nil, nil
	} else if err != nil &&
		(strings.Contains(err.Error(), "configured Vault token contains non-printable characters and cannot be used") ||
			strings.Contains(err.Error(), "invalid token") ||
			strings.Contains(err.Error(), "permission denied")) {
		return nil, secret.NewCriticalErr(err)
	} else if err != nil {
		return nil, errors.Wrap(err, "unable to read secret")
	}
	return sec.Data, nil
}

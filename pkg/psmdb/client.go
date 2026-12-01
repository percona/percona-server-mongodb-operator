package psmdb

import (
	"context"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls"
)

// AppName identifies the operator's connections in mongod logs, currentOp and
// failCommand failpoints.
const AppName = "percona-server-mongodb-operator"

func withDefaults(opts []mongo.ConfigOption) []mongo.ConfigOption {
	return append([]mongo.ConfigOption{
		mongo.WithAppName(AppName),
		mongo.WithBackoff(mongo.DefaultBackoff()),
	}, opts...)
}

type Credentials struct {
	Username   string
	Password   string
	AuthSource string
}

func MongoClient(ctx context.Context, k8sClient client.Client, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, c Credentials, opts ...mongo.ConfigOption) (mongo.Client, error) {
	conf, err := MongoConfig(ctx, k8sClient, cr, cr.Spec.ClusterServiceDNSMode, rs, c, false)
	if err != nil {
		return nil, errors.Wrap(err, "mongo config")
	}

	return mongo.Dial(ctx, conf, withDefaults(opts)...)
}

func MongoConfig(ctx context.Context, cl client.Client, cr *api.PerconaServerMongoDB, dnsMode api.DNSMode, rs *api.ReplsetSpec, c Credentials, rsExposed bool) (*mongo.Config, error) {
	pods, err := GetRSPods(ctx, cl, cr, rs.Name)
	if err != nil {
		return nil, errors.Wrapf(err, "get pods list for replset %s", rs.Name)
	}

	// `GetRSPods` returns truncated list of pods.
	// If `rs.Size` is 0 or replicaset doesn't exist in the cr the list of pods will be empty.
	// If there is empty pod list we should use `GetOutdatedRSPods` which returns list of pods without truncating it.
	if len(pods.Items) == 0 {
		pods, err = GetOutdatedRSPods(ctx, cl, cr, rs.Name)
		if err != nil {
			return nil, errors.Wrapf(err, "get outdated pods list for replset %s", rs.Name)
		}
	}

	rsAddrs, err := GetReplsetAddrs(ctx, cl, cr, dnsMode, rs, rsExposed, pods.Items)
	if err != nil {
		return nil, errors.Wrap(err, "get replset addr")
	}

	rsName := rs.Name
	name, err := rs.CustomReplsetName()
	if err == nil {
		rsName = name
	}

	conf := &mongo.Config{
		ReplSetName: rsName,
		Hosts:       rsAddrs,
		Username:    c.Username,
		Password:    c.Password,
		AuthSource:  c.AuthSource,
	}

	if cr.TLSEnabled() {
		tlsCfg, err := tls.Config(ctx, cl, cr)
		if err != nil {
			return nil, errors.Wrap(err, "failed to get TLS config")
		}

		conf.TLSConf = &tlsCfg
	}

	return conf, nil
}

// ErrMongosCertOutdated means mongos runs a certificate without the hostnames MongosClient dials,
// e.g. per-pod services right after servicePerPod is enabled, until the operator reissues the
// certificate and mongos restarts with it.
var ErrMongosCertOutdated = errors.New("mongos certificate does not cover its hostnames yet")

func MongosClient(ctx context.Context, k8sclient client.Client, cr *api.PerconaServerMongoDB, c Credentials, opts ...mongo.ConfigOption) (mongo.Client, error) {
	certOK, err := mongosCertCoversHosts(ctx, k8sclient, cr)
	if err != nil {
		return nil, errors.Wrap(err, "check mongos certificate")
	}
	if !certOK {
		return nil, ErrMongosCertOutdated
	}

	conf, err := MongosConfig(ctx, k8sclient, cr, c, true, cr.Spec.Sharding.Mongos.Expose.ServicePerPod)
	if err != nil {
		return nil, errors.Wrap(err, "get mongos config")
	}
	return mongo.Dial(ctx, conf, withDefaults(opts)...)
}

// mongosCertCoversHosts reports whether every mongos pod runs a certificate valid for the hostnames
// MongosClient dials. Only per-pod services add hostnames a running mongos may lack.
func mongosCertCoversHosts(ctx context.Context, cl client.Client, cr *api.PerconaServerMongoDB) (bool, error) {
	if !cr.Spec.Sharding.Enabled || !cr.TLSEnabled() || cr.InvalidCertificatesAllowed() ||
		!cr.Spec.Sharding.Mongos.Expose.ServicePerPod ||
		cr.Spec.UpdateStrategy == appsv1.OnDeleteStatefulSetStrategyType {
		return true, nil
	}

	pods, err := GetMongosPods(ctx, cl, cr)
	if err != nil {
		return false, errors.Wrap(err, "get mongos pods")
	}
	if len(pods.Items) == 0 {
		return true, nil
	}

	secret := new(corev1.Secret)
	if err := cl.Get(ctx, types.NamespacedName{Name: api.SSLSecretName(cr), Namespace: cr.Namespace}, secret); err != nil {
		return false, errors.Wrapf(err, "get secret/%s", api.SSLSecretName(cr))
	}

	hash := tls.SecretHash(secret)
	for _, pod := range pods.Items {
		if pod.Annotations[naming.AnnotationSSLHash] != hash {
			return false, nil
		}
	}

	hosts, err := GetMongosAddrs(ctx, cl, cr, true, true)
	if err != nil {
		return false, errors.Wrap(err, "get mongos addrs")
	}

	covered, err := tls.CertCoversHosts(secret.Data["tls.crt"], hosts)
	if err != nil || covered {
		return covered, err
	}
	// the operator never reissues a user-provided certificate, so waiting would never end
	if cr.Spec.TLS.CertManagementPolicy == api.CertManagementUserProvidedOnly {
		return false, errors.Errorf("secret/%s does not cover mongos hosts %v", api.SSLSecretName(cr), hosts)
	}
	return false, nil
}

func MongosConfig(ctx context.Context, cl client.Client, cr *api.PerconaServerMongoDB, c Credentials, useInternalAddr, servicePerPod bool) (*mongo.Config, error) {
	hosts, err := GetMongosAddrs(ctx, cl, cr, useInternalAddr, servicePerPod)
	if err != nil {
		return nil, errors.Wrap(err, "get mongos addrs")
	}
	conf := mongo.Config{
		Hosts:      hosts,
		Username:   c.Username,
		Password:   c.Password,
		AuthSource: c.AuthSource,
	}

	if cr.TLSEnabled() {
		tlsCfg, err := tls.Config(ctx, cl, cr)
		if err != nil {
			return nil, errors.Wrap(err, "failed to get TLS config")
		}

		conf.TLSConf = &tlsCfg
	}
	return &conf, nil
}

func StandaloneClient(ctx context.Context, k8sclient client.Client, cr *api.PerconaServerMongoDB, c Credentials, host string, tlsEnabled bool, opts ...mongo.ConfigOption) (mongo.Client, error) {
	conf := mongo.Config{
		Hosts:      []string{host},
		Username:   c.Username,
		Password:   c.Password,
		AuthSource: c.AuthSource,
		Direct:     true,
	}

	if tlsEnabled {
		tlsCfg, err := tls.Config(ctx, k8sclient, cr)
		if err != nil {
			return nil, errors.Wrap(err, "failed to get TLS config")
		}

		conf.TLSConf = &tlsCfg
	}

	return mongo.Dial(ctx, &conf, withDefaults(opts)...)
}

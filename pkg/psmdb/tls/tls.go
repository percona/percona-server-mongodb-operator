package tls

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"slices"
	"time"

	cm "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

var validityNotAfter = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

func IsSecretCreatedByUser(ctx context.Context, c client.Client, cr *api.PerconaServerMongoDB, secret *corev1.Secret) (bool, error) {
	if metav1.IsControlledBy(secret, cr) {
		return false, nil
	}
	if secret.Labels[cm.PartOfCertManagerControllerLabelKey] == "true" {
		return isCertManagerSecretCreatedByUser(ctx, c, cr, secret)
	}
	return true, nil
}

func isCertManagerSecretCreatedByUser(ctx context.Context, c client.Client, cr *api.PerconaServerMongoDB, secret *corev1.Secret) (bool, error) {
	if metav1.IsControlledBy(secret, cr) {
		return false, nil
	}

	certificateName := secret.Annotations[cm.CertificateNameKey]
	certificateFound := false
	if certificateName != "" {
		certificate := new(cm.Certificate)
		if err := c.Get(ctx, types.NamespacedName{
			Name:      certificateName,
			Namespace: secret.Namespace,
		}, certificate); err != nil {
			if !k8serrors.IsNotFound(err) {
				return true, errors.Wrap(err, "failed to get certificate")
			}
		} else {
			certificateFound = true
			if metav1.IsControlledBy(certificate, cr) {
				return false, nil
			}
		}
	}

	issuerName := secret.Annotations[cm.IssuerNameAnnotationKey]
	if issuerName == "" {
		return true, nil
	}

	var issuer client.Object
	issuerNamespace := secret.Namespace
	kind := secret.Annotations[cm.IssuerKindAnnotationKey]
	switch kind {
	case cm.IssuerKind:
		issuer = new(cm.Issuer)
	case cm.ClusterIssuerKind:
		issuer = new(cm.ClusterIssuer)
		issuerNamespace = ""
	default:
		return true, nil
	}
	if err := c.Get(ctx, types.NamespacedName{
		Name:      issuerName,
		Namespace: issuerNamespace,
	}, issuer); err != nil {
		if k8serrors.IsNotFound(err) || (kind == cm.ClusterIssuerKind && k8serrors.IsForbidden(err)) {
			// The issuer is gone or unreadable (Forbidden in namespaced installs).
			// Only treat the secret as user-created if its Certificate CRD still exists
			// and is not operator-owned. If the Certificate is gone, the secret is
			// orphaned and the operator should recreate it.
			return certificateFound, nil
		}
		return true, errors.Wrap(err, "failed to get issuer")
	}
	if metav1.IsControlledBy(issuer, cr) {
		return false, nil
	}
	return true, nil
}

// IssueCA generates a new self-signed CA certificate and returns the CA cert and CA private key in PEM format.
func IssueCA() (caCertPEM []byte, caKeyPEM []byte, err error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, fmt.Errorf("generate CA key: %v", err)
	}
	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return nil, nil, errors.Wrap(err, "generate serial number for CA")
	}
	caTemplate := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{naming.CertificateOrganizationRootCA},
		},
		NotBefore:             time.Now(),
		NotAfter:              validityNotAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &caTemplate, &caTemplate, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, fmt.Errorf("generate CA certificate: %v", err)
	}

	certOut := &bytes.Buffer{}
	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: derBytes}); err != nil {
		return nil, nil, fmt.Errorf("encode CA certificate: %v", err)
	}

	keyOut := &bytes.Buffer{}
	if err := pem.Encode(keyOut, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)}); err != nil {
		return nil, nil, fmt.Errorf("encode CA private key: %v", err)
	}

	return certOut.Bytes(), keyOut.Bytes(), nil
}

// IssueWithCA generates a TLS certificate signed by the given CA and returns the TLS cert and TLS private key in PEM format.
func IssueWithCA(hosts []string, caCertPEM, caKeyPEM []byte) (tlsCert []byte, tlsKey []byte, err error) {
	return issueWithCA(hosts, caCertPEM, caKeyPEM, pkix.Name{Organization: []string{naming.CertificateOrganizationPSMDB}}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
}

// IssuePBMClientWithCA issues a client-only certificate with a distinct PBM subject.
func IssuePBMClientWithCA(caCertPEM, caKeyPEM []byte) ([]byte, []byte, error) {
	return issueWithCA(nil, caCertPEM, caKeyPEM, pkix.Name{Organization: []string{naming.CertificateOrganizationPBM}}, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
}

func issueWithCA(hosts []string, caCertPEM, caKeyPEM []byte, subject pkix.Name, usages []x509.ExtKeyUsage) (tlsCert []byte, tlsKey []byte, err error) {
	caBlock, _ := pem.Decode(caCertPEM)
	if caBlock == nil {
		return nil, nil, fmt.Errorf("failed to decode CA certificate PEM")
	}
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		return nil, nil, errors.Wrap(err, "parse CA certificate")
	}

	caKeyBlock, _ := pem.Decode(caKeyPEM)
	if caKeyBlock == nil {
		return nil, nil, fmt.Errorf("failed to decode CA private key PEM")
	}
	caKey, err := x509.ParsePKCS1PrivateKey(caKeyBlock.Bytes)
	if err != nil {
		return nil, nil, errors.Wrap(err, "parse CA private key")
	}

	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return nil, nil, errors.Wrap(err, "generate serial number for TLS cert")
	}

	tlsTemplate := x509.Certificate{
		SerialNumber: serialNumber,
		Subject:      subject,
		Issuer: pkix.Name{
			Organization: []string{naming.CertificateOrganizationRootCA},
		},
		NotBefore:             time.Now(),
		NotAfter:              validityNotAfter,
		DNSNames:              hosts,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           usages,
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, errors.Wrap(err, "generate TLS key")
	}

	tlsDerBytes, err := x509.CreateCertificate(rand.Reader, &tlsTemplate, caCert, &clientKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, errors.Wrap(err, "generate TLS certificate")
	}

	tlsCertOut := &bytes.Buffer{}
	if err := pem.Encode(tlsCertOut, &pem.Block{Type: "CERTIFICATE", Bytes: tlsDerBytes}); err != nil {
		return nil, nil, fmt.Errorf("encode TLS certificate: %v", err)
	}

	keyOut := &bytes.Buffer{}
	if err := pem.Encode(keyOut, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(clientKey)}); err != nil {
		return nil, nil, fmt.Errorf("encode TLS private key: %v", err)
	}

	return tlsCertOut.Bytes(), keyOut.Bytes(), nil
}

// Issue returns CA certificate, TLS certificate and TLS private key
func Issue(hosts []string) (caCert []byte, tlsCert []byte, tlsKey []byte, err error) {
	caCertPEM, caKeyPEM, err := IssueCA()
	if err != nil {
		return nil, nil, nil, errors.Wrap(err, "issue CA")
	}

	tlsCertPEM, tlsKeyPEM, err := IssueWithCA(hosts, caCertPEM, caKeyPEM)
	if err != nil {
		return nil, nil, nil, errors.Wrap(err, "issue TLS cert")
	}

	return caCertPEM, tlsCertPEM, tlsKeyPEM, nil
}

// GetDNSNamesFromCert extracts DNS names from the SANs of a PEM-encoded TLS certificate.
func GetDNSNamesFromCert(tlsCertPEM []byte) ([]string, error) {
	cert, err := parseCertPEM(tlsCertPEM)
	if err != nil {
		return nil, err
	}
	return cert.DNSNames, nil
}

// CertCoversHosts reports whether a PEM-encoded TLS certificate is valid for every host.
// Hosts may carry a port.
func CertCoversHosts(tlsCertPEM []byte, hosts []string) (bool, error) {
	cert, err := parseCertPEM(tlsCertPEM)
	if err != nil {
		return false, err
	}
	for _, host := range hosts {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if cert.VerifyHostname(host) != nil {
			return false, nil
		}
	}
	return true, nil
}

func parseCertPEM(tlsCertPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(tlsCertPEM)
	if block == nil {
		return nil, fmt.Errorf("failed to decode TLS certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.Wrap(err, "parse TLS certificate")
	}
	return cert, nil
}

// ManualCASecretName returns the name of the CA secret for manual TLS management.
func ManualCASecretName(cr *api.PerconaServerMongoDB) string {
	return cr.Name + "-ca-cert"
}

// Config returns tls.Config to be used in mongo.Config
func Config(ctx context.Context, k8sclient client.Client, cr *api.PerconaServerMongoDB) (tls.Config, error) {
	secretName := api.SSLSecretName(cr)
	certSecret := &corev1.Secret{}
	err := k8sclient.Get(ctx, types.NamespacedName{
		Name:      secretName,
		Namespace: cr.Namespace,
	}, certSecret)
	if err != nil {
		return tls.Config{}, errors.Wrap(err, "get ssl certSecret")
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certSecret.Data["ca.crt"])

	cert, err := tls.X509KeyPair(certSecret.Data["tls.crt"], certSecret.Data["tls.key"])
	if err != nil {
		return tls.Config{}, errors.Wrap(err, "load keypair")
	}

	return tls.Config{
		InsecureSkipVerify: cr.InvalidCertificatesAllowed(),
		RootCAs:            pool,
		Certificates:       []tls.Certificate{cert},
	}, nil
}

// searchSans returns the SAN entries for the mongot Service of the given replset/shard.
func searchSans(cr *api.PerconaServerMongoDB, replset *api.ReplsetSpec) []string {
	name := naming.SearchServiceName(cr, replset)
	return []string{
		name,
		name + "." + cr.Namespace,
		name + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix,
		"*." + name,
		"*." + name + "." + cr.Namespace,
		"*." + name + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix,
		name + "." + cr.Namespace + "." + cr.Spec.MultiCluster.DNSSuffix,
		"*." + name + "." + cr.Namespace + "." + cr.Spec.MultiCluster.DNSSuffix,
	}
}

func getShardingSans(cr *api.PerconaServerMongoDB) []string {
	sans := []string{
		cr.Name + "-mongos",
		cr.Name + "-mongos" + "." + cr.Namespace,
		cr.Name + "-mongos" + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix,
		"*." + cr.Name + "-mongos",
		"*." + cr.Name + "-mongos" + "." + cr.Namespace,
		"*." + cr.Name + "-mongos" + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix,
		cr.Name + "-" + api.ConfigReplSetName,
		cr.Name + "-" + api.ConfigReplSetName + "." + cr.Namespace,
		cr.Name + "-" + api.ConfigReplSetName + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix,
		"*." + cr.Name + "-" + api.ConfigReplSetName,
		"*." + cr.Name + "-" + api.ConfigReplSetName + "." + cr.Namespace,
		"*." + cr.Name + "-" + api.ConfigReplSetName + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix,
		cr.Name + "-mongos" + "." + cr.Namespace + "." + cr.Spec.MultiCluster.DNSSuffix,
		"*." + cr.Name + "-mongos" + "." + cr.Namespace + "." + cr.Spec.MultiCluster.DNSSuffix,
		cr.Name + "-" + api.ConfigReplSetName + "." + cr.Namespace + "." + cr.Spec.MultiCluster.DNSSuffix,
		"*." + cr.Name + "-" + api.ConfigReplSetName + "." + cr.Namespace + "." + cr.Spec.MultiCluster.DNSSuffix,
	}

	sans = append(sans, mongosPerPodSans(cr)...)

	return sans
}

// SansToIssue returns the SANs a certificate should be signed with and whether it has to be
// re-issued. A certificate already covering every required SAN is left untouched, so dropping
// SANs (on scale-down, for example) doesn't re-issue the cert and roll every pod.
func SansToIssue(current, desired []string) (sans []string, reissue bool) {
	for _, san := range desired {
		if !slices.Contains(current, san) {
			return desired, true
		}
	}

	return current, false
}

// mongosPerPodSans returns the SAN entries for the per-pod mongos services. These services are
// siblings of the headless mongos service, so the wildcard SANs don't cover their hostnames.
func mongosPerPodSans(cr *api.PerconaServerMongoDB) []string {
	mongos := cr.Spec.Sharding.Mongos
	if cr.CompareVersion("1.24.0") < 0 || mongos == nil || !mongos.Expose.ServicePerPod {
		return nil
	}

	if mongos.Size <= 0 {
		return nil
	}

	sans := make([]string, 0, int(mongos.Size)*4)
	for i := 0; i < int(mongos.Size); i++ {
		name := naming.MongosPerPodServiceName(cr, i)
		sans = append(sans,
			name,
			name+"."+cr.Namespace,
			name+"."+cr.Namespace+"."+cr.Spec.ClusterServiceDNSSuffix,
			name+"."+cr.Namespace+"."+cr.Spec.MultiCluster.DNSSuffix,
		)
	}

	return sans
}

func GetCertificateSans(cr *api.PerconaServerMongoDB) []string {
	sans := []string{"localhost"}
	for _, replset := range cr.Spec.Replsets {
		sans = append(sans, []string{
			cr.Name + "-" + replset.Name,
			cr.Name + "-" + replset.Name + "." + cr.Namespace,
			cr.Name + "-" + replset.Name + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix,
			"*." + cr.Name + "-" + replset.Name,
			"*." + cr.Name + "-" + replset.Name + "." + cr.Namespace,
			"*." + cr.Name + "-" + replset.Name + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix,
			cr.Name + "-" + replset.Name + "." + cr.Namespace + "." + cr.Spec.MultiCluster.DNSSuffix,
			"*." + cr.Name + "-" + replset.Name + "." + cr.Namespace + "." + cr.Spec.MultiCluster.DNSSuffix,
		}...)

		if cr.CompareVersion("1.24.0") >= 0 || (cr.CompareVersion("1.22.0") >= 0 && len(replset.Horizons) > 0) {
			horizonSans := make(map[string]struct{})
			for _, podMap := range replset.GetHorizons(false) {
				for _, domain := range podMap {
					horizonSans[domain] = struct{}{}
				}
			}
			var uniqueHorizonSans []string
			for domain := range horizonSans {
				uniqueHorizonSans = append(uniqueHorizonSans, domain)
			}
			slices.Sort(uniqueHorizonSans)
			sans = append(sans, uniqueHorizonSans...)
		}

		if cr.IsSearchEnabled() {
			sans = append(sans, searchSans(cr, replset)...)
		}
	}
	sans = append(sans, "*."+cr.Namespace+"."+cr.Spec.MultiCluster.DNSSuffix)
	sans = append(sans, getShardingSans(cr)...)

	return sans
}

// SecretHash is the hash the operator stamps on pods to roll them when the secret changes.
func SecretHash(secret *corev1.Secret) string {
	if secret == nil {
		return ""
	}
	secretString := fmt.Sprintln(secret.Data)
	return fmt.Sprintf("%x", md5.Sum([]byte(secretString)))
}

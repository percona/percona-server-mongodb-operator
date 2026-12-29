package perconaservermongodb

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	cm "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls"
	faketls "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls/fake"
	"github.com/percona/percona-server-mongodb-operator/pkg/util"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

type sslCertManagerController struct {
	tls.CertManagerController
	checks  int
	applies int
	err     error
}

func (c *sslCertManagerController) Check(context.Context, *rest.Config, string) error {
	c.checks++
	return c.err
}

func (c *sslCertManagerController) ApplyIssuer(context.Context, *api.PerconaServerMongoDB) (util.ApplyStatus, error) {
	c.applies++
	return "", c.err
}

func (c *sslCertManagerController) ApplyCAIssuer(context.Context, *api.PerconaServerMongoDB) (util.ApplyStatus, error) {
	c.applies++
	return "", c.err
}

func TestReconcileSSLCertManagerCheck(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name                            string
		external, internal, certManager bool
		// user secrets are not owned by the cluster
		user            bool
		checks, applies int
	}{
		{name: "existing manual secrets", external: true, internal: true},
		{name: "user cert-manager secrets", external: true, internal: true, certManager: true, user: true},
		{name: "existing cert-manager secrets", external: true, internal: true, certManager: true, applies: 1},
		{name: "missing external secret", internal: true, checks: 1},
		{name: "missing internal secret", external: true, checks: 1},
		{name: "missing both secrets", checks: 1},
		{name: "missing cert-manager internal secret", external: true, certManager: true, checks: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr, err := readDefaultCR("cluster", "namespace")
			require.NoError(t, err)
			cr.UID = "cluster-uid"
			cr.Spec.Secrets.SSL = cr.Name + "-ssl"
			cr.Spec.Secrets.SSLInternal = cr.Name + "-ssl-internal"
			controller := true
			var objects []client.Object
			for name, exists := range map[string]bool{
				api.SSLSecretName(cr):         tt.external,
				api.SSLInternalSecretName(cr): tt.internal,
			} {
				if !exists {
					continue
				}
				secret := &corev1.Secret{
					Name: name, Namespace: cr.Namespace,
					OwnerReferences: []metav1.OwnerReference{{UID: cr.UID, Controller: &controller}},
				}
				if tt.user {
					secret.OwnerReferences = nil
				}
				if tt.certManager {
					secret.Labels = map[string]string{cm.PartOfCertManagerControllerLabelKey: "true"}
				}
				objects = append(objects, secret)
			}
			if tt.user {
				objects = append(objects, &corev1.Secret{Name: tls.CertificatePBMClient(cr).SecretName(), Namespace: cr.Namespace})
			}
			r := buildFakeClient(objects...)
			stop := errors.New("stop cert-manager operation")
			c := &sslCertManagerController{err: stop}
			r.newCertManagerCtrlFunc = func(client.Client, *runtime.Scheme, bool) tls.CertManagerController {
				return c
			}
			err = r.reconcileSSL(t.Context(), cr)
			if tt.checks > 0 || tt.applies > 0 {
				require.ErrorIs(t, err, stop)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.checks, c.checks)
			require.Equal(t, tt.applies, c.applies)
		})
	}
}

func newTestCR() *api.PerconaServerMongoDB {
	return &api.PerconaServerMongoDB{
		Name:      "test-cluster",
		Namespace: "test-ns",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			Secrets: &api.SecretsSpec{
				SSL:         "test-cluster-ssl",
				SSLInternal: "test-cluster-ssl-internal",
			},
			Replsets: []*api.ReplsetSpec{
				{
					Name: "rs0",
					Size: new(int32(3)),
				},
			},
		},
	}
}

func TestReconcileSSLCustomTLSRequiresPBMSecret(t *testing.T) {
	tests := []struct {
		name                 string
		crVersion            string
		backupsEnabled       bool
		tlsMode              api.TLSMode
		pbmSecretExists      bool
		certManagementPolicy api.CertManagementPolicy
		expectError          bool
	}{
		{
			name:           "missing PBM secret returns an error",
			backupsEnabled: true,
			tlsMode:        api.TLSModeRequire,
			expectError:    true,
		},
		{
			name:            "existing PBM secret is preserved",
			backupsEnabled:  true,
			tlsMode:         api.TLSModeRequire,
			pbmSecretExists: true,
		},
		{
			name:                 "userProvidedOnly requires a PBM secret",
			backupsEnabled:       true,
			tlsMode:              api.TLSModeRequire,
			certManagementPolicy: api.CertManagementUserProvidedOnly,
			expectError:          true,
		},
		{
			name:                 "userProvidedOnly accepts an existing PBM secret",
			backupsEnabled:       true,
			tlsMode:              api.TLSModeRequire,
			pbmSecretExists:      true,
			certManagementPolicy: api.CertManagementUserProvidedOnly,
		},
		{
			name:           "CR versions before 1.24 do not require a PBM secret",
			crVersion:      "1.23.0",
			backupsEnabled: true,
			tlsMode:        api.TLSModeRequire,
		},
		{
			name:    "disabled backups do not require a PBM secret",
			tlsMode: api.TLSModeRequire,
		},
		{
			name:           "disabled TLS does not require a PBM secret",
			backupsEnabled: true,
			tlsMode:        api.TLSModeDisabled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.crVersion == "" {
				tt.crVersion = version.Version()
			}

			cr := newTestCR()
			cr.Spec.CRVersion = tt.crVersion
			cr.Spec.Backup.Enabled = tt.backupsEnabled
			cr.Spec.TLS = &api.TLSSpec{
				Mode:                 tt.tlsMode,
				CertManagementPolicy: tt.certManagementPolicy,
			}
			cr.Spec.Secrets.SSLPBM = "custom-pbm-tls"

			serverSecret := &corev1.Secret{
				Name:        api.SSLSecretName(cr),
				Namespace:   cr.Namespace,
				Labels:      map[string]string{cm.PartOfCertManagerControllerLabelKey: "true"},
				Annotations: map[string]string{cm.CertificateNameKey: "user-server-cert"},
			}
			r := buildFakeClient(cr, serverSecret)
			pbmSecret := &corev1.Secret{
				Name:      cr.Spec.Secrets.SSLPBM,
				Namespace: cr.Namespace,
				Data: map[string][]byte{
					"tls.crt": []byte("client-cert"),
					"tls.key": []byte("client-key"),
				},
			}
			if tt.pbmSecretExists {
				require.NoError(t, r.client.Create(t.Context(), pbmSecret))
			}

			err := r.reconcileSSL(t.Context(), cr)
			if tt.expectError {
				require.EqualError(t, err, "PBM client TLS secret custom-pbm-tls is required when custom SSL secret test-cluster-ssl is provided and backups are enabled")
			} else {
				require.NoError(t, err)
			}

			actualPBMSecret, err := r.getSecret(t.Context(), cr, tls.CertificatePBMClient(cr).SecretName())
			if tt.pbmSecretExists {
				require.NoError(t, err)
				require.Equal(t, pbmSecret, actualPBMSecret, "reconciliation must preserve the supplied PBM secret")
			} else {
				require.True(t, k8serrors.IsNotFound(err), "reconciliation must not create a PBM secret for custom TLS")
			}
		})
	}
}

func TestCurrentSSLAnnotation(t *testing.T) {
	t.Parallel()

	sts := &appsv1.StatefulSet{
		Name:      "test-cluster-rs0",
		Namespace: "test-ns",
		Labels: map[string]string{
			naming.LabelKubernetesInstance: "test-cluster",
		},
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						naming.AnnotationSSLHash:         "abc123",
						naming.AnnotationSSLInternalHash: "def456",
					},
				},
			},
		},
	}

	tests := []struct {
		name             string
		objects          []client.Object
		wantSSLHash      string
		wantInternalHash string
	}{
		{
			name:             "with existing statefulset",
			objects:          []client.Object{sts},
			wantSSLHash:      "abc123",
			wantInternalHash: "def456",
		},
		{
			name:             "no statefulset",
			objects:          nil,
			wantSSLHash:      "",
			wantInternalHash: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newTestCR()
			objs := append([]client.Object{cr}, tt.objects...)
			r := buildFakeClient(objs...)
			result, err := r.currentSSLAnnotation(t.Context(), cr)
			require.NoError(t, err)

			assert.Equal(t, tt.wantSSLHash, result[naming.AnnotationSSLHash])
			assert.Equal(t, tt.wantInternalHash, result[naming.AnnotationSSLInternalHash])
		})
	}
}

func TestSSLAnnotation(t *testing.T) {
	t.Parallel()

	sts := &appsv1.StatefulSet{
		Name:      "test-cluster-rs0",
		Namespace: "test-ns",
		Labels: map[string]string{
			naming.LabelKubernetesInstance: "test-cluster",
		},
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						naming.AnnotationSSLHash:         "existing-hash",
						naming.AnnotationSSLInternalHash: "existing-internal-hash",
						naming.AnnotationPBMTLSHash:      "existing-pbm-hash",
					},
				},
			},
		},
	}

	sslSecret := &corev1.Secret{
		Name:      "test-cluster-ssl",
		Namespace: "test-ns",
		Data: map[string][]byte{
			"tls.crt": []byte("cert-data"),
			"tls.key": []byte("key-data"),
		},
	}
	sslInternalSecret := &corev1.Secret{
		Name:      "test-cluster-ssl-internal",
		Namespace: "test-ns",
		Data: map[string][]byte{
			"tls.crt": []byte("internal-cert-data"),
			"tls.key": []byte("internal-key-data"),
		},
	}

	pbmSecret := &corev1.Secret{
		Name:      "custom-pbm-tls",
		Namespace: "test-ns",
		Data:      map[string][]byte{"tls.crt": []byte("pbm-cert")},
	}

	tests := []struct {
		name                 string
		objects              []client.Object
		checkAnnotation      func(t *testing.T, ann map[string]string)
		wantSecretsReadyCond bool
		backupsEnabled       bool
		tlsDisabled          bool
		policy               api.CertManagementPolicy
		wantTLSNotReady      bool
		wantMissingSecret    string
	}{
		{
			name:    "secrets missing — preserves existing sts annotations",
			objects: []client.Object{sts},
			checkAnnotation: func(t *testing.T, ann map[string]string) {
				assert.Equal(t, "existing-hash", ann[naming.AnnotationSSLHash])
				assert.Equal(t, "existing-internal-hash", ann[naming.AnnotationSSLInternalHash])
				assert.Equal(t, "existing-pbm-hash", ann[naming.AnnotationPBMTLSHash])
			},
			wantSecretsReadyCond: false,
		},
		{
			name:    "secrets present — computes fresh hashes",
			objects: []client.Object{sslSecret, sslInternalSecret},
			checkAnnotation: func(t *testing.T, ann map[string]string) {
				assert.NotEmpty(t, ann[naming.AnnotationSSLHash])
				assert.NotEmpty(t, ann[naming.AnnotationSSLInternalHash])
			},
			wantSecretsReadyCond: true,
		},
		{
			name:              "missing PBM secret preserves existing annotations",
			objects:           []client.Object{sts, sslSecret, sslInternalSecret},
			backupsEnabled:    true,
			wantMissingSecret: pbmSecret.Name,
			checkAnnotation: func(t *testing.T, ann map[string]string) {
				assert.Equal(t, sts.Spec.Template.Annotations, ann)
			},
		},
		{
			name:                 "existing PBM secret computes fresh hashes",
			objects:              []client.Object{sslSecret, sslInternalSecret, pbmSecret},
			backupsEnabled:       true,
			wantSecretsReadyCond: true,
			checkAnnotation: func(t *testing.T, ann map[string]string) {
				assert.NotEmpty(t, ann[naming.AnnotationSSLHash])
				assert.NotEmpty(t, ann[naming.AnnotationSSLInternalHash])
				assert.NotEmpty(t, ann[naming.AnnotationPBMTLSHash])
				assert.NotEqual(t, "existing-pbm-hash", ann[naming.AnnotationPBMTLSHash])
			},
		},
		{
			name:                 "disabled TLS does not require PBM secret",
			objects:              []client.Object{sslSecret, sslInternalSecret},
			backupsEnabled:       true,
			tlsDisabled:          true,
			wantSecretsReadyCond: true,
			checkAnnotation: func(t *testing.T, ann map[string]string) {
				assert.NotContains(t, ann, naming.AnnotationPBMTLSHash)
			},
		},
		{
			name:            "auto waits for missing PBM secret",
			objects:         []client.Object{sslSecret, sslInternalSecret},
			backupsEnabled:  true,
			policy:          api.CertManagementAuto,
			wantTLSNotReady: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newTestCR()
			cr.Spec.Backup.Enabled = tt.backupsEnabled
			cr.Spec.Secrets.SSLPBM = pbmSecret.Name
			cr.Spec.TLS = &api.TLSSpec{
				Mode:                 api.TLSModeRequire,
				CertManagementPolicy: api.CertManagementUserProvidedOnly,
			}

			if tt.policy != "" {
				cr.Spec.TLS.CertManagementPolicy = tt.policy
			}
			if tt.tlsDisabled {
				cr.Spec.TLS.Mode = api.TLSModeDisabled
				cr.Spec.Unsafe.TLS = true
			}

			objs := append([]client.Object{cr}, tt.objects...)
			r := buildFakeClient(objs...)
			annotation, err := r.sslAnnotation(t.Context(), cr)
			if tt.wantTLSNotReady {
				require.ErrorIs(t, err, errTLSNotReady)
				return
			}
			require.NoError(t, err)

			if tt.wantMissingSecret != "" {
				require.Len(t, cr.Status.Conditions, 1)
				condition := cr.Status.Conditions[0]
				assert.Equal(t, api.ConditionTypeTLSSecretsReady, condition.Type)
				assert.Equal(t, api.ConditionFalse, condition.Status)
				assert.Equal(t, "TLSSecretNotFound", condition.Reason)
				assert.Contains(t, condition.Message, tt.wantMissingSecret)
			}
			tt.checkAnnotation(t, annotation)
			assert.Equal(t, tt.wantSecretsReadyCond, cr.Status.IsStatusConditionTrue(api.ConditionTypeTLSSecretsReady))
		})
	}
}

func TestSSLAnnotation_UserProvidedOnly_ConditionRemovedAfterRestore(t *testing.T) {
	t.Parallel()

	cr := newTestCR()
	cr.Spec.TLS = &api.TLSSpec{
		CertManagementPolicy: api.CertManagementUserProvidedOnly,
	}

	// First call without secrets - TLSSecretsReady should be false
	r := buildFakeClient(cr)
	_, err := r.sslAnnotation(t.Context(), cr)
	require.NoError(t, err)
	assert.False(t, cr.Status.IsStatusConditionTrue(api.ConditionTypeTLSSecretsReady))

	// Now create secrets and call again - TLSSecretsReady should be true
	sslSecret := &corev1.Secret{
		Name:      "test-cluster-ssl",
		Namespace: "test-ns",
		Data: map[string][]byte{
			"tls.crt": []byte("cert-data"),
			"tls.key": []byte("key-data"),
		},
	}
	sslInternalSecret := &corev1.Secret{
		Name:      "test-cluster-ssl-internal",
		Namespace: "test-ns",
		Data: map[string][]byte{
			"tls.crt": []byte("internal-cert-data"),
			"tls.key": []byte("internal-key-data"),
		},
	}

	r2 := buildFakeClient(cr, sslSecret, sslInternalSecret)
	_, err = r2.sslAnnotation(t.Context(), cr)
	require.NoError(t, err)
	assert.True(t, cr.Status.IsStatusConditionTrue(api.ConditionTypeTLSSecretsReady))
}

func TestReconcileSSL_UserProvidedOnly_SkipsCertCreation(t *testing.T) {
	t.Parallel()

	cr := newTestCR()
	cr.Spec.TLS = &api.TLSSpec{
		CertManagementPolicy: api.CertManagementUserProvidedOnly,
	}

	r := buildFakeClient(cr)
	err := r.reconcileSSL(t.Context(), cr)

	// With certManagementPolicy userProvidedOnly and no TLS secret yet, the operator
	// must not create certificates and should wait for the user to provide them.
	assert.ErrorIs(t, err, errTLSNotReady)
}

func TestApplyCertManagerCertificatesExternalIssuer(t *testing.T) {
	t.Parallel()

	newExternalIssuerCR := func() *api.PerconaServerMongoDB {
		cr := newTestCR()
		cr.Spec.TLS = &api.TLSSpec{
			IssuerConf: cmmeta.IssuerReference{
				Name:  "external-issuer",
				Kind:  "AWSPCAIssuer",
				Group: "awspca.cert-manager.io",
			},
		}
		return cr
	}

	t.Run("uses existing external issuer", func(t *testing.T) {
		cr := newExternalIssuerCR()
		cm := faketls.NewCertManagerController(nil, nil, false).(*faketls.CertManagerController)
		r := &ReconcilePerconaServerMongoDB{}

		status, err := r.applyCertManagerCertificates(t.Context(), cr, cm)
		require.NoError(t, err)
		assert.Equal(t, util.ApplyStatusUnchanged, status)

		assert.Zero(t, cm.ApplyCAIssuerCalls)
		assert.Zero(t, cm.ApplyIssuerCalls)
		assert.Equal(t, 2, cm.ApplyCertificateCalls)
		assert.Equal(t, 1, cm.WaitForCertsCalls)
		assert.Equal(t, []string{"test-cluster-ssl", "test-cluster-ssl-internal"}, cm.CertNames)
		assert.Equal(t, []string{"external-issuer", "external-issuer"}, cm.IssuerRefNames)
		assert.Equal(t, []string{"AWSPCAIssuer", "AWSPCAIssuer"}, cm.IssuerRefKinds)
		assert.Equal(t, []string{"awspca.cert-manager.io", "awspca.cert-manager.io"}, cm.IssuerRefGroups)
		assert.Equal(t, [][]string{{"test-cluster-ssl", "test-cluster-ssl-internal"}}, cm.WaitForCertNames)
	})

	t.Run("requires name", func(t *testing.T) {
		cr := newExternalIssuerCR()
		cr.Spec.TLS.IssuerConf.Name = ""
		cm := faketls.NewCertManagerController(nil, nil, false).(*faketls.CertManagerController)
		r := &ReconcilePerconaServerMongoDB{}

		_, err := r.applyCertManagerCertificates(t.Context(), cr, cm)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "external issuer requires tls.issuerConf.name")

		assert.Zero(t, cm.ApplyCAIssuerCalls)
		assert.Zero(t, cm.ApplyIssuerCalls)
		assert.Zero(t, cm.ApplyCertificateCalls)
		assert.Zero(t, cm.WaitForCertsCalls)
	})
}

func TestApplyCertManagerCertificatesClusterIssuer(t *testing.T) {
	t.Parallel()

	newClusterIssuerCR := func(crVersion string) *api.PerconaServerMongoDB {
		cr := newTestCR()
		cr.Spec.CRVersion = crVersion
		cr.Spec.TLS = &api.TLSSpec{
			IssuerConf: cmmeta.IssuerReference{
				Name: "user-cluster-issuer",
				Kind: cm.ClusterIssuerKind,
			},
		}
		return cr
	}

	clusterIssuer := func(labels map[string]string) *cm.ClusterIssuer {
		return &cm.ClusterIssuer{
			Name:   "user-cluster-issuer",
			Labels: labels,
		}
	}

	t.Run("user created cluster issuer is used as is", func(t *testing.T) {
		cr := newClusterIssuerCR(version.Version())
		r := buildFakeClient(cr, clusterIssuer(nil))
		cmCtrl := faketls.NewCertManagerController(nil, nil, false).(*faketls.CertManagerController)

		_, err := r.applyCertManagerCertificates(t.Context(), cr, cmCtrl)
		require.NoError(t, err)

		assert.Zero(t, cmCtrl.ApplyCAIssuerCalls)
		assert.Zero(t, cmCtrl.ApplyIssuerCalls)
		assert.Equal(t, []string{"user-cluster-issuer", "user-cluster-issuer"}, cmCtrl.IssuerRefNames)
		assert.Equal(t, []string{cm.ClusterIssuerKind, cm.ClusterIssuerKind}, cmCtrl.IssuerRefKinds)
	})

	t.Run("operator owned cluster issuer is reconciled", func(t *testing.T) {
		cr := newClusterIssuerCR(version.Version())
		r := buildFakeClient(cr, clusterIssuer(naming.Labels()))
		cmCtrl := faketls.NewCertManagerController(nil, nil, false).(*faketls.CertManagerController)

		_, err := r.applyCertManagerCertificates(t.Context(), cr, cmCtrl)
		require.NoError(t, err)

		assert.Equal(t, 1, cmCtrl.ApplyCAIssuerCalls)
		assert.Equal(t, 1, cmCtrl.ApplyIssuerCalls)
	})

	t.Run("missing cluster issuer is created by the operator", func(t *testing.T) {
		cr := newClusterIssuerCR(version.Version())
		r := buildFakeClient(cr)
		cmCtrl := faketls.NewCertManagerController(nil, nil, false).(*faketls.CertManagerController)

		_, err := r.applyCertManagerCertificates(t.Context(), cr, cmCtrl)
		require.NoError(t, err)

		assert.Equal(t, 1, cmCtrl.ApplyCAIssuerCalls)
		assert.Equal(t, 1, cmCtrl.ApplyIssuerCalls)
	})

	t.Run("old cr version keeps ClusterIssuer in issuerRef", func(t *testing.T) {
		cr := newClusterIssuerCR("1.22.0")
		r := buildFakeClient(cr, clusterIssuer(nil))
		cmCtrl := faketls.NewCertManagerController(nil, nil, false).(*faketls.CertManagerController)

		_, err := r.applyCertManagerCertificates(t.Context(), cr, cmCtrl)
		require.NoError(t, err)

		assert.Zero(t, cmCtrl.ApplyIssuerCalls)
		assert.Equal(t, []string{cm.ClusterIssuerKind, cm.ClusterIssuerKind}, cmCtrl.IssuerRefKinds)
	})

	t.Run("old cr version does not fall back to namespaced issuers", func(t *testing.T) {
		cr := newClusterIssuerCR("1.22.0")
		r := buildFakeClient(cr)
		cmCtrl := faketls.NewCertManagerController(nil, nil, false).(*faketls.CertManagerController)

		_, err := r.applyCertManagerCertificates(t.Context(), cr, cmCtrl)
		require.NoError(t, err)

		assert.Zero(t, cmCtrl.ApplyCAIssuerCalls)
		assert.Zero(t, cmCtrl.ApplyIssuerCalls)
		assert.Equal(t, []string{cm.ClusterIssuerKind, cm.ClusterIssuerKind}, cmCtrl.IssuerRefKinds)
	})
}

type noWaitCertManager struct {
	tls.CertManagerController
}

func (noWaitCertManager) WaitForCerts(context.Context, *api.PerconaServerMongoDB, ...tls.Certificate) error {
	return nil
}

func TestApplyCertManagerCertificatesObjects(t *testing.T) {
	t.Parallel()

	const ns = "cm-objects"
	userAnnotations := map[string]string{"some-random-annotation": "true"}
	caIssuerSpec := cm.IssuerSpec{SelfSigned: new(cm.SelfSignedIssuer)}
	issuerSpec := cm.IssuerSpec{CA: &cm.CAIssuer{SecretName: "some-name-ca-cert"}}
	caCertSpec := func(kind string) cm.CertificateSpec {
		return cm.CertificateSpec{
			IsCA:       true,
			CommonName: "some-name-ca",
			SecretName: "some-name-ca-cert",
			IssuerRef:  cmmeta.IssuerReference{Name: "some-name-psmdb-ca-issuer", Kind: kind},
		}
	}

	tests := map[string]struct {
		issuerConf cmmeta.IssuerReference
		backup     bool
		// user objects the operator must leave as they are
		user []client.Object

		caIssuer, issuer client.Object
		caCert           types.NamespacedName
		caCommonName     string
		caIssuerRef      cmmeta.IssuerReference
		caSecret         string
		issuerRef        cmmeta.IssuerReference
	}{
		"operator issuer": {
			caIssuer:     &cm.Issuer{Name: "some-name-psmdb-ca-issuer", Namespace: ns},
			issuer:       &cm.Issuer{Name: "some-name-psmdb-issuer", Namespace: ns},
			caCert:       types.NamespacedName{Name: "some-name-ca-cert", Namespace: ns},
			caCommonName: "some-name-ca",
			caIssuerRef:  cmmeta.IssuerReference{Name: "some-name-psmdb-ca-issuer", Kind: cm.IssuerKind, Group: "cert-manager.io"},
			caSecret:     "some-name-ca-cert",
			issuerRef:    cmmeta.IssuerReference{Name: "some-name-psmdb-issuer", Kind: cm.IssuerKind, Group: "cert-manager.io"},
		},
		"operator issuer with backup": {
			backup:       true,
			caIssuer:     &cm.Issuer{Name: "some-name-psmdb-ca-issuer", Namespace: ns},
			issuer:       &cm.Issuer{Name: "some-name-psmdb-issuer", Namespace: ns},
			caCert:       types.NamespacedName{Name: "some-name-ca-cert", Namespace: ns},
			caCommonName: "some-name-ca",
			caIssuerRef:  cmmeta.IssuerReference{Name: "some-name-psmdb-ca-issuer", Kind: cm.IssuerKind, Group: "cert-manager.io"},
			caSecret:     "some-name-ca-cert",
			issuerRef:    cmmeta.IssuerReference{Name: "some-name-psmdb-issuer", Kind: cm.IssuerKind, Group: "cert-manager.io"},
		},
		"operator cluster issuer": {
			issuerConf:   cmmeta.IssuerReference{Name: "some-name-psmdb-issuer", Kind: cm.ClusterIssuerKind},
			caIssuer:     &cm.ClusterIssuer{Name: "some-name-psmdb-issuer-psmdb-ca-issuer"},
			issuer:       &cm.ClusterIssuer{Name: "some-name-psmdb-issuer"},
			caCert:       types.NamespacedName{Name: "some-name-psmdb-issuer-ca-cert", Namespace: "cert-manager"},
			caCommonName: "some-name-psmdb-issuer-ca",
			caIssuerRef:  cmmeta.IssuerReference{Name: "some-name-psmdb-issuer-psmdb-ca-issuer", Kind: cm.ClusterIssuerKind, Group: "cert-manager.io"},
			caSecret:     "some-name-psmdb-issuer-ca-cert",
			issuerRef:    cmmeta.IssuerReference{Name: "some-name-psmdb-issuer", Kind: cm.ClusterIssuerKind, Group: "cert-manager.io"},
		},
		"user issuer": {
			issuerConf: cmmeta.IssuerReference{Name: "some-name-psmdb-issuer", Kind: cm.IssuerKind},
			user: []client.Object{
				&cm.Issuer{Name: "some-name-psmdb-ca-issuer", Namespace: ns, Annotations: userAnnotations, Spec: caIssuerSpec},
				&cm.Issuer{Name: "some-name-psmdb-issuer", Namespace: ns, Annotations: userAnnotations, Spec: issuerSpec},
				&cm.Certificate{Name: "some-name-ca-cert", Namespace: ns, Annotations: userAnnotations, Spec: caCertSpec(cm.IssuerKind)},
			},
			issuerRef: cmmeta.IssuerReference{Name: "some-name-psmdb-issuer", Kind: cm.IssuerKind, Group: "cert-manager.io"},
		},
		"user cluster issuer": {
			issuerConf: cmmeta.IssuerReference{Name: "some-name-psmdb-issuer", Kind: cm.ClusterIssuerKind},
			user: []client.Object{
				&cm.ClusterIssuer{Name: "some-name-psmdb-ca-issuer", Annotations: userAnnotations, Spec: caIssuerSpec},
				&cm.ClusterIssuer{Name: "some-name-psmdb-issuer", Annotations: userAnnotations, Spec: issuerSpec},
				&cm.Certificate{Name: "some-name-ca-cert", Namespace: "cert-manager", Annotations: userAnnotations, Spec: caCertSpec(cm.ClusterIssuerKind)},
			},
			issuerRef: cmmeta.IssuerReference{Name: "some-name-psmdb-issuer", Kind: cm.ClusterIssuerKind, Group: "cert-manager.io"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			cr, err := readDefaultCR("some-name", ns)
			require.NoError(t, err)
			cr.UID = "some-name-uid"
			cr.Spec.Backup.Enabled = tt.backup
			cr.Spec.TLS = &api.TLSSpec{IssuerConf: tt.issuerConf}
			require.NoError(t, cr.CheckNSetDefaults(ctx, ""))

			objs := []client.Object{cr}
			for _, obj := range tt.user {
				objs = append(objs, obj.DeepCopyObject().(client.Object))
			}
			r := buildFakeClient(objs...)
			cmCtrl := noWaitCertManager{tls.NewCertManagerController(r.client, r.scheme, false)}
			_, err = r.applyCertManagerCertificates(ctx, cr, cmCtrl)
			require.NoError(t, err)

			for _, want := range tt.user {
				got := want.DeepCopyObject().(client.Object)
				require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(want), got))
				assert.Equal(t, userAnnotations, got.GetAnnotations(), got.GetName())
				assert.Empty(t, got.GetLabels(), got.GetName())
				assert.Empty(t, got.GetOwnerReferences(), got.GetName())
			}

			assertOwner := func(t *testing.T, obj client.Object) {
				t.Helper()
				assert.True(t, naming.IsManagedByOperator(obj.GetLabels()), obj.GetName())
				if obj.GetNamespace() == cr.Namespace {
					assert.True(t, metav1.IsControlledBy(obj, cr), obj.GetName())
				} else {
					assert.Empty(t, obj.GetOwnerReferences(), obj.GetName())
				}
			}

			if tt.caIssuer != nil {
				caIssuer := tt.caIssuer.(cm.GenericIssuer)
				require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(caIssuer), caIssuer))
				assert.NotNil(t, caIssuer.GetSpec().SelfSigned)
				assertOwner(t, caIssuer)

				issuer := tt.issuer.(cm.GenericIssuer)
				require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(issuer), issuer))
				require.NotNil(t, issuer.GetSpec().CA)
				assert.Equal(t, tt.caSecret, issuer.GetSpec().CA.SecretName)
				assertOwner(t, issuer)

				ca := new(cm.Certificate)
				require.NoError(t, r.client.Get(ctx, tt.caCert, ca))
				assert.True(t, ca.Spec.IsCA)
				assert.Equal(t, tt.caCommonName, ca.Spec.CommonName)
				assert.Equal(t, tt.caSecret, ca.Spec.SecretName)
				assert.Equal(t, tt.caIssuerRef, ca.Spec.IssuerRef)
				assert.Equal(t, 365*24*time.Hour, ca.Spec.Duration.Duration)
				assert.Equal(t, 730*time.Hour, ca.Spec.RenewBefore.Duration)
				assertOwner(t, ca)
			}

			for _, name := range []string{"some-name-ssl", "some-name-ssl-internal"} {
				cert := new(cm.Certificate)
				require.NoError(t, r.client.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, cert))
				assert.Equal(t, name, cert.Spec.SecretName)
				assert.Equal(t, "some-name", cert.Spec.CommonName)
				assert.Equal(t, []string{naming.CertificateOrganizationPSMDB}, cert.Spec.Subject.Organizations)
				assert.Equal(t, 90*24*time.Hour, cert.Spec.Duration.Duration)
				assert.Equal(t, tt.issuerRef, cert.Spec.IssuerRef)
				assert.Subset(t, cert.Spec.DNSNames, []string{"some-name-rs0", "*.some-name-cfg", "*.some-name-mongos"})
				assertOwner(t, cert)
			}

			pbm := new(cm.Certificate)
			err = r.client.Get(ctx, types.NamespacedName{Name: "some-name-pbm", Namespace: ns}, pbm)
			if !tt.backup {
				assert.True(t, k8serrors.IsNotFound(err), "PBM client certificate without backups")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.issuerRef, pbm.Spec.IssuerRef)
			assertOwner(t, pbm)
		})
	}
}

func TestIsExternalIssuer(t *testing.T) {
	t.Parallel()

	clusterIssuer := func(labels map[string]string) *cm.ClusterIssuer {
		return &cm.ClusterIssuer{
			Name:   "user-cluster-issuer",
			Labels: labels,
		}
	}

	issuer := func(labels map[string]string) *cm.Issuer {
		return &cm.Issuer{
			Name:      "user-issuer",
			Namespace: "test-ns",
			Labels:    labels,
		}
	}

	tests := []struct {
		name      string
		crVersion string
		tls       *api.TLSSpec
		objects   []client.Object
		want      bool
		wantErr   string
	}{
		{
			name: "no tls spec",
			tls:  nil,
		},
		{
			name: "namespaced issuer",
			tls:  &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "issuer", Kind: cm.IssuerKind}},
		},
		{
			name: "unknown issuer kind",
			tls:  &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "external-issuer", Kind: "AWSPCAIssuer"}},
			want: true,
		},
		{
			name:    "unknown issuer kind without name",
			tls:     &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Kind: "AWSPCAIssuer"}},
			wantErr: "external issuer requires tls.issuerConf.name",
		},
		{
			name:    "user created namespaced issuer",
			tls:     &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "user-issuer", Kind: cm.IssuerKind}},
			objects: []client.Object{issuer(nil)},
			want:    true,
		},
		{
			name:    "operator owned namespaced issuer",
			tls:     &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "user-issuer", Kind: cm.IssuerKind}},
			objects: []client.Object{issuer(naming.Labels())},
		},
		{
			name:      "user created namespaced issuer on old cr version",
			crVersion: "1.22.0",
			tls:       &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "user-issuer", Kind: cm.IssuerKind}},
			objects:   []client.Object{issuer(nil)},
			want:      true,
		},
		{
			name:    "user created cluster issuer",
			tls:     &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "user-cluster-issuer", Kind: cm.ClusterIssuerKind}},
			objects: []client.Object{clusterIssuer(nil)},
			want:    true,
		},
		{
			name:    "operator owned cluster issuer",
			tls:     &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "user-cluster-issuer", Kind: cm.ClusterIssuerKind}},
			objects: []client.Object{clusterIssuer(naming.Labels())},
		},
		{
			name: "missing cluster issuer",
			tls:  &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "user-cluster-issuer", Kind: cm.ClusterIssuerKind}},
		},
		{
			name:      "missing cluster issuer on old cr version",
			crVersion: "1.22.0",
			tls:       &api.TLSSpec{IssuerConf: cmmeta.IssuerReference{Name: "user-cluster-issuer", Kind: cm.ClusterIssuerKind}},
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newTestCR()
			if tt.crVersion != "" {
				cr.Spec.CRVersion = tt.crVersion
			}
			cr.Spec.TLS = tt.tls
			r := buildFakeClient(append([]client.Object{cr}, tt.objects...)...)

			external, err := r.isExternalIssuer(t.Context(), cr)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, external)
		})
	}
}

func TestNeedsManualSSLUpdateVersionGate(t *testing.T) {
	t.Parallel()

	sslSecret := func(t *testing.T, cr *api.PerconaServerMongoDB, sans []string) *corev1.Secret {
		t.Helper()

		caCert, caKey, err := tls.IssueCA()
		require.NoError(t, err)

		tlsCert, _, err := tls.IssueWithCA(sans, caCert, caKey)
		require.NoError(t, err)

		return &corev1.Secret{
			Name: api.SSLSecretName(cr), Namespace: cr.Namespace,
			Data: map[string][]byte{"tls.crt": tlsCert},
		}
	}

	tests := map[string]struct {
		crVersion string
		extraSan  string
		dropSan   string
		expected  bool
	}{
		"1.23.0 reissues on extra san":      {crVersion: "1.23.0", extraSan: "stale.example.com", expected: true},
		"1.24.0 keeps cert with extra san":  {crVersion: "1.24.0", extraSan: "stale.example.com"},
		"1.23.0 reissues on missing san":    {crVersion: "1.23.0", dropSan: "test-cluster-rs0", expected: true},
		"1.24.0 reissues on missing san":    {crVersion: "1.24.0", dropSan: "test-cluster-rs0", expected: true},
		"1.23.0 keeps cert with exact sans": {crVersion: "1.23.0"},
		"1.24.0 keeps cert with exact sans": {crVersion: "1.24.0"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newTestCR()
			cr.Spec.CRVersion = tt.crVersion

			sans := tls.GetCertificateSans(cr)
			if tt.extraSan != "" {
				sans = append(sans, tt.extraSan)
			}
			if tt.dropSan != "" {
				sans = slices.DeleteFunc(sans, func(san string) bool { return san == tt.dropSan })
			}

			r := &ReconcilePerconaServerMongoDB{}

			assert.Equal(t, tt.expected, r.needsManualSSLUpdate(t.Context(), cr, sslSecret(t, cr, sans)))
		})
	}
}

func manualTLSSecret(t *testing.T, cr *api.PerconaServerMongoDB, name string, sans []string, caCrt, caKey []byte, owned bool) *corev1.Secret {
	t.Helper()

	tlsCrt, tlsKey, err := tls.IssueWithCA(sans, caCrt, caKey)
	require.NoError(t, err)

	secret := &corev1.Secret{
		Name:      name,
		Namespace: cr.Namespace,
		Data: map[string][]byte{
			"ca.crt":  caCrt,
			"tls.crt": tlsCrt,
			"tls.key": tlsKey,
		},
		Type: corev1.SecretTypeTLS,
	}
	if owned {
		secret.OwnerReferences = []metav1.OwnerReference{
			*metav1.NewControllerRef(cr, api.SchemeGroupVersion.WithKind("PerconaServerMongoDB")),
		}
	}
	return secret
}

func manualCASecret(t *testing.T, cr *api.PerconaServerMongoDB) (*corev1.Secret, []byte, []byte) {
	t.Helper()

	caCrt, caKey, err := tls.IssueCA()
	require.NoError(t, err)

	return &corev1.Secret{
		Name:      tls.ManualCASecretName(cr),
		Namespace: cr.Namespace,
		Data: map[string][]byte{
			"ca.crt": caCrt,
			"ca.key": caKey,
		},
	}, caCrt, caKey
}

func getTestSecret(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *api.PerconaServerMongoDB, name string) *corev1.Secret {
	t.Helper()

	secret := new(corev1.Secret)
	require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Name: name, Namespace: cr.Namespace}, secret))
	return secret
}

func certSANs(t *testing.T, secret *corev1.Secret) []string {
	t.Helper()

	sans, err := tls.GetDNSNamesFromCert(secret.Data["tls.crt"])
	require.NoError(t, err)
	slices.Sort(sans)
	return sans
}

func withHorizons(cr *api.PerconaServerMongoDB) *api.PerconaServerMongoDB {
	cr = cr.DeepCopy()
	cr.Spec.Replsets[0].Horizons = api.HorizonsSpec{
		"test-cluster-rs0-0": {"external": "rs0-0.example.com"},
		"test-cluster-rs0-1": {"external": "rs0-1.example.com"},
	}
	return cr
}

func TestReconcileSSL_Manual(t *testing.T) {
	cr := newTestCR()
	cr.UID = "cr-uid"

	expectedSANs := func(cr *api.PerconaServerMongoDB) []string {
		sans := tls.GetCertificateSans(cr)
		slices.Sort(sans)
		return sans
	}

	t.Run("creates CA and secrets", func(t *testing.T) {
		r := buildFakeClient(cr)
		require.NoError(t, r.reconcileSSL(t.Context(), cr))

		ca := getTestSecret(t, r, cr, tls.ManualCASecretName(cr))
		assert.NotEmpty(t, ca.Data["ca.crt"])
		assert.NotEmpty(t, ca.Data["ca.key"])

		for _, name := range []string{api.SSLSecretName(cr), api.SSLInternalSecretName(cr)} {
			secret := getTestSecret(t, r, cr, name)
			assert.Equal(t, ca.Data["ca.crt"], secret.Data["ca.crt"])
			assert.Equal(t, expectedSANs(cr), certSANs(t, secret))
		}
	})

	t.Run("re-signs both secrets when horizons are added", func(t *testing.T) {
		caSecret, caCrt, caKey := manualCASecret(t, cr)
		r := buildFakeClient(cr, caSecret,
			manualTLSSecret(t, cr, api.SSLSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, true),
			manualTLSSecret(t, cr, api.SSLInternalSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, true),
		)

		updated := withHorizons(cr)
		require.NoError(t, r.reconcileSSL(t.Context(), updated))

		assert.Equal(t, caCrt, getTestSecret(t, r, cr, tls.ManualCASecretName(cr)).Data["ca.crt"])
		for _, name := range []string{api.SSLSecretName(cr), api.SSLInternalSecretName(cr)} {
			secret := getTestSecret(t, r, cr, name)
			assert.Equal(t, caCrt, secret.Data["ca.crt"])
			assert.Equal(t, expectedSANs(updated), certSANs(t, secret))
			assert.Contains(t, certSANs(t, secret), "rs0-0.example.com")
		}
	})

	t.Run("creates missing internal secret and re-signs existing one", func(t *testing.T) {
		caSecret, caCrt, caKey := manualCASecret(t, cr)
		r := buildFakeClient(cr, caSecret,
			manualTLSSecret(t, cr, api.SSLSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, true),
		)

		updated := withHorizons(cr)
		require.NoError(t, r.reconcileSSL(t.Context(), updated))

		for _, name := range []string{api.SSLSecretName(cr), api.SSLInternalSecretName(cr)} {
			secret := getTestSecret(t, r, cr, name)
			assert.Equal(t, caCrt, secret.Data["ca.crt"])
			assert.Equal(t, expectedSANs(updated), certSANs(t, secret))
		}
	})

	t.Run("creates missing secret and re-signs existing internal one", func(t *testing.T) {
		caSecret, caCrt, caKey := manualCASecret(t, cr)
		r := buildFakeClient(cr, caSecret,
			manualTLSSecret(t, cr, api.SSLInternalSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, true),
		)

		updated := withHorizons(cr)
		require.NoError(t, r.reconcileSSL(t.Context(), updated))

		for _, name := range []string{api.SSLSecretName(cr), api.SSLInternalSecretName(cr)} {
			secret := getTestSecret(t, r, cr, name)
			assert.Equal(t, caCrt, secret.Data["ca.crt"])
			assert.Equal(t, expectedSANs(updated), certSANs(t, secret))
		}
	})

	t.Run("skips re-signing without CA key", func(t *testing.T) {
		_, caCrt, caKey := manualCASecret(t, cr)
		ssl := manualTLSSecret(t, cr, api.SSLSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, true)
		internal := manualTLSSecret(t, cr, api.SSLInternalSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, true)
		r := buildFakeClient(cr, ssl, internal)

		require.NoError(t, r.reconcileSSL(t.Context(), withHorizons(cr)))

		assert.Equal(t, ssl.Data, getTestSecret(t, r, cr, api.SSLSecretName(cr)).Data)
		assert.Equal(t, internal.Data, getTestSecret(t, r, cr, api.SSLInternalSecretName(cr)).Data)
	})

	t.Run("leaves user-provided secret untouched", func(t *testing.T) {
		caSecret, caCrt, caKey := manualCASecret(t, cr)
		ssl := manualTLSSecret(t, cr, api.SSLSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, false)
		internal := manualTLSSecret(t, cr, api.SSLInternalSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, false)
		r := buildFakeClient(cr, caSecret, ssl, internal)

		require.NoError(t, r.reconcileSSL(t.Context(), withHorizons(cr)))

		assert.Equal(t, ssl.Data, getTestSecret(t, r, cr, api.SSLSecretName(cr)).Data)
		assert.Equal(t, internal.Data, getTestSecret(t, r, cr, api.SSLInternalSecretName(cr)).Data)
	})

	// Secrets created before 1.23 have their own CA each and no CA secret. The CA secret
	// created later (e.g. for the PBM certificate) must be trusted before anything is signed with it.
	legacySecrets := func(t *testing.T) (ssl, internal *corev1.Secret) {
		_, sslCA, sslCAKey := manualCASecret(t, cr)
		_, internalCA, internalCAKey := manualCASecret(t, cr)
		return manualTLSSecret(t, cr, api.SSLSecretName(cr), tls.GetCertificateSans(cr), sslCA, sslCAKey, true),
			manualTLSSecret(t, cr, api.SSLInternalSecretName(cr), tls.GetCertificateSans(cr), internalCA, internalCAKey, true)
	}

	t.Run("adds CA to legacy secrets before re-signing", func(t *testing.T) {
		caSecret, caCrt, _ := manualCASecret(t, cr)
		ssl, internal := legacySecrets(t)
		r := buildFakeClient(cr, caSecret, ssl, internal)

		require.NoError(t, r.reconcileSSL(t.Context(), withHorizons(cr)))

		for _, old := range []*corev1.Secret{ssl, internal} {
			secret := getTestSecret(t, r, cr, old.Name)
			assert.Equal(t, old.Data["tls.crt"], secret.Data["tls.crt"], old.Name)
			assert.Equal(t, old.Data["tls.key"], secret.Data["tls.key"], old.Name)
			assert.True(t, verifiesWith(t, old.Data["tls.crt"], secret.Data["ca.crt"]), old.Name)
			assert.True(t, bundleContains(secret.Data["ca.crt"], caCrt), old.Name)
		}
	})

	t.Run("re-signs legacy secrets once the CA is rolled out", func(t *testing.T) {
		caSecret, caCrt, _ := manualCASecret(t, cr)
		ssl, internal := legacySecrets(t)
		r := buildFakeClient(cr, caSecret, ssl, internal)

		updated := withHorizons(cr)
		require.NoError(t, r.reconcileSSL(t.Context(), updated))
		require.NoError(t, r.reconcileSSL(t.Context(), updated))

		for _, old := range []*corev1.Secret{ssl, internal} {
			secret := getTestSecret(t, r, cr, old.Name)
			assert.Equal(t, expectedSANs(updated), certSANs(t, secret), old.Name)
			assert.True(t, verifiesWith(t, secret.Data["tls.crt"], caCrt), old.Name)
			assert.True(t, verifiesWith(t, secret.Data["tls.crt"], secret.Data["ca.crt"]), old.Name)
			assert.True(t, bundleContains(secret.Data["ca.crt"], old.Data["ca.crt"]), old.Name)
		}
	})

	t.Run("doesn't add CA to legacy secrets before 1.24.0", func(t *testing.T) {
		caSecret, _, _ := manualCASecret(t, cr)
		ssl, internal := legacySecrets(t)
		old := cr.DeepCopy()
		old.Spec.CRVersion = "1.23.0"
		r := buildFakeClient(old, caSecret, ssl, internal)

		require.NoError(t, r.reconcileSSL(t.Context(), old))

		for _, legacy := range []*corev1.Secret{ssl, internal} {
			assert.Equal(t, legacy.Data, getTestSecret(t, r, cr, legacy.Name).Data, legacy.Name)
		}
	})

	t.Run("doesn't re-sign legacy secrets while the CA is rolling out", func(t *testing.T) {
		caSecret, _, _ := manualCASecret(t, cr)
		ssl, internal := legacySecrets(t)
		sts := &appsv1.StatefulSet{
			Name:      cr.Name + "-rs0",
			Namespace: cr.Namespace,
			Labels:    map[string]string{naming.LabelKubernetesInstance: cr.Name},
		}
		r := buildFakeClient(cr, caSecret, ssl, internal, sts)

		updated := withHorizons(cr)
		require.NoError(t, r.reconcileSSL(t.Context(), updated))
		require.NoError(t, r.reconcileSSL(t.Context(), updated))

		for _, old := range []*corev1.Secret{ssl, internal} {
			assert.Equal(t, old.Data["tls.crt"], getTestSecret(t, r, cr, old.Name).Data["tls.crt"], old.Name)
		}
	})
}

func verifiesWith(t *testing.T, certPEM, caBundle []byte) bool {
	t.Helper()

	block, _ := pem.Decode(certPEM)
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)

	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caBundle))

	_, err = cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	return err == nil
}

func bundleContains(bundle, ca []byte) bool {
	merged, err := tls.MergePEM(bundle, ca)
	return err == nil && tls.EqualPEM(merged, bundle)
}

func TestUpdateCertManagerCerts_OldSecretAlreadyExists(t *testing.T) {
	cr := newTestCR()
	cr.Spec.TLS = &api.TLSSpec{}
	_, caCrt, caKey := manualCASecret(t, cr)
	ssl := manualTLSSecret(t, cr, api.SSLSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, true)
	internal := manualTLSSecret(t, cr, api.SSLInternalSecretName(cr), tls.GetCertificateSans(cr), caCrt, caKey, true)
	leftover := &corev1.Secret{
		Name:      api.SSLSecretName(cr) + "-old",
		Namespace: cr.Namespace,
		Data:      ssl.Data,
	}
	r := buildFakeClient(cr, ssl, internal, leftover)

	require.NoError(t, r.updateCertManagerCerts(t.Context(), cr))

	for _, name := range []string{api.SSLSecretName(cr), api.SSLInternalSecretName(cr)} {
		err := r.client.Get(t.Context(), types.NamespacedName{Name: name + "-old", Namespace: cr.Namespace}, new(corev1.Secret))
		assert.True(t, k8serrors.IsNotFound(err), "%s-old should be cleaned up", name)
	}
}

func TestUpdateMongosFirstIfTLSOutdated(t *testing.T) {
	newCR := func(allowInvalidCerts bool, mongosSize int32) *api.PerconaServerMongoDB {
		cr := newTestCR()
		cr.Spec.UpdateStrategy = api.SmartUpdateStatefulSetStrategyType
		cr.Spec.TLS = &api.TLSSpec{
			Mode:                     api.TLSModeRequire,
			AllowInvalidCertificates: new(allowInvalidCerts),
		}
		cr.Spec.Sharding = api.Sharding{
			Enabled: true,
			Mongos:  &api.MongosSpec{Size: mongosSize},
		}
		return cr
	}
	current := map[string]string{
		naming.AnnotationSSLHash:         "current-hash",
		naming.AnnotationSSLInternalHash: "current-internal-hash",
	}

	tests := []struct {
		name              string
		allowInvalidCerts bool
		mongosSize        int32
		podHashes         []string
		wantMongosFirst   bool
	}{
		{
			name:            "mongos runs an outdated certificate",
			mongosSize:      2,
			podHashes:       []string{"current", "outdated"},
			wantMongosFirst: true,
		},
		{
			name:            "mongos runs an outdated internal certificate",
			mongosSize:      2,
			podHashes:       []string{"current", "outdated-internal"},
			wantMongosFirst: true,
		},
		{
			name:            "mongos runs the current certificate",
			mongosSize:      2,
			podHashes:       []string{"current", "current"},
			wantMongosFirst: false,
		},
		{
			name:            "no mongos pods",
			mongosSize:      2,
			wantMongosFirst: false,
		},
		{
			name:            "mongos is scaled to zero",
			podHashes:       []string{"outdated", "outdated"},
			wantMongosFirst: false,
		},
		{
			name:              "hostname verification is disabled",
			allowInvalidCerts: true,
			mongosSize:        2,
			podHashes:         []string{"outdated", "outdated"},
			wantMongosFirst:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newCR(tt.allowInvalidCerts, tt.mongosSize)
			objs := []client.Object{cr}

			for i, hash := range tt.podHashes {
				ann := maps.Clone(current)
				switch hash {
				case "outdated":
					ann[naming.AnnotationSSLHash] = "outdated-hash"
				case "outdated-internal":
					ann[naming.AnnotationSSLInternalHash] = "outdated-internal-hash"
				}
				objs = append(objs, &corev1.Pod{
					Name:        fmt.Sprintf("test-cluster-mongos-%d", i),
					Namespace:   "test-ns",
					Labels:      naming.MongosLabels(cr),
					Annotations: ann,
				})
			}

			r := buildFakeClient(objs...)

			cfg := &appsv1.StatefulSet{}
			cfg.Spec.Template.Annotations = maps.Clone(current)

			require.NoError(t, r.updateMongosFirstIfTLSOutdated(t.Context(), cr, cfg))

			mongosFirst, err := r.shouldUpdateMongosFirst(t.Context(), cr)
			require.NoError(t, err)
			assert.Equal(t, tt.wantMongosFirst, mongosFirst)

			stored := new(api.PerconaServerMongoDB)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), stored))
			_, ok := stored.Annotations[api.AnnotationUpdateMongosFirst]
			assert.Equal(t, tt.wantMongosFirst, ok, "annotation must be stored in the API server")
		})
	}
}

func TestMongosCertCoversHosts(t *testing.T) {
	newCR := func(tlsMode api.TLSMode, allowInvalidCerts bool) *api.PerconaServerMongoDB {
		cr := newTestCR()
		cr.Spec.ClusterServiceDNSSuffix = "svc.cluster.local"
		cr.Spec.TLS = &api.TLSSpec{
			Mode:                     tlsMode,
			AllowInvalidCertificates: new(allowInvalidCerts),
		}
		cr.Spec.Sharding.Enabled = true
		cr.Spec.Sharding.Mongos = &api.MongosSpec{
			Size:   2,
			Expose: api.MongosExpose{ServicePerPod: true},
		}
		return cr
	}

	caCert, caKey, err := tls.IssueCA()
	require.NoError(t, err)
	wildcardSAN := "*.test-cluster-mongos.test-ns.svc.cluster.local"
	withoutPerPod, _, err := tls.IssueWithCA([]string{wildcardSAN}, caCert, caKey)
	require.NoError(t, err)
	withPerPod, _, err := tls.IssueWithCA([]string{
		wildcardSAN,
		"test-cluster-mongos-0.test-ns.svc.cluster.local",
		"test-cluster-mongos-1.test-ns.svc.cluster.local",
	}, caCert, caKey)
	require.NoError(t, err)

	tests := []struct {
		name              string
		tlsMode           api.TLSMode
		allowInvalidCerts bool
		cert              []byte
		outdatedPod       bool
		want              bool
		wantErr           bool
	}{
		{
			name:    "mongos runs a certificate with its per-pod hostnames",
			tlsMode: api.TLSModeRequire,
			cert:    withPerPod,
			want:    true,
		},
		{
			name:    "mongos runs a certificate without its per-pod hostnames",
			tlsMode: api.TLSModeRequire,
			cert:    withoutPerPod,
			want:    false,
		},
		{
			name:        "a mongos runs a certificate older than the secret",
			tlsMode:     api.TLSModeRequire,
			cert:        withPerPod,
			outdatedPod: true,
			want:        false,
		},
		{
			name:              "hostname verification is disabled",
			tlsMode:           api.TLSModeRequire,
			allowInvalidCerts: true,
			cert:              withoutPerPod,
			outdatedPod:       true,
			want:              true,
		},
		{
			name:        "TLS is disabled",
			tlsMode:     api.TLSModeDisabled,
			outdatedPod: true,
			want:        true,
		},
		{
			name:    "TLS secret is missing",
			tlsMode: api.TLSModeRequire,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newCR(tt.tlsMode, tt.allowInvalidCerts)
			objs := []client.Object{cr}

			hash := ""
			if tt.cert != nil {
				secret := &corev1.Secret{
					Name:      api.SSLSecretName(cr),
					Namespace: cr.Namespace,
					Data:      map[string][]byte{"tls.crt": tt.cert},
				}
				hash = secretHash(secret)
				objs = append(objs, secret)
			}

			for i := range cr.Spec.Sharding.Mongos.Size {
				pod := corev1.Pod{
					Name:        fmt.Sprintf("test-cluster-mongos-%d", i),
					Namespace:   cr.Namespace,
					Labels:      naming.MongosLabels(cr),
					Annotations: map[string]string{naming.AnnotationSSLHash: hash},
				}
				if tt.outdatedPod && i == 0 {
					pod.Annotations[naming.AnnotationSSLHash] = "outdated-hash"
				}
				objs = append(objs, &pod, &corev1.Service{
					Name:      pod.Name,
					Namespace: cr.Namespace,
					Spec: corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Name: "mongos", Port: 27017}},
					},
				})
			}
			r := buildFakeClient(objs...)

			got, err := r.mongosCertCoversHosts(t.Context(), cr)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// mergeNewCA deletes the "-old" secret once the merged CA is already in the
// live one. The client cache can be behind the API server there, so a secret
// that is already gone is the state the cleanup wants, not a failure.
func TestMergeNewCADeletesAnAlreadyDeletedOldSecret(t *testing.T) {
	pemBlock := func(body string) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte(body)})
	}
	oldCA := pemBlock("old-ca")
	newCA := pemBlock("new-ca")
	mergedCA := append(append([]byte{}, oldCA...), newCA...)

	secretsFor := func(cr *api.PerconaServerMongoDB) []client.Object {
		objs := []client.Object{cr}
		for _, name := range []string{api.SSLInternalSecretName(cr), api.SSLSecretName(cr)} {
			objs = append(objs,
				&corev1.Secret{
					Name: name, Namespace: cr.Namespace,
					Data: map[string][]byte{"ca.crt": mergedCA},
				},
				&corev1.Secret{
					Name: name + "-old", Namespace: cr.Namespace,
					Data: map[string][]byte{"ca.crt": oldCA},
				},
			)
		}
		return objs
	}

	t.Run("delete returns NotFound", func(t *testing.T) {
		cr := newTestCR()
		r := buildFakeClient(secretsFor(cr)...)
		r.client = interceptorClient(t, r.client, func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			return k8serrors.NewNotFound(corev1.Resource("secrets"), obj.GetName())
		})

		require.NoError(t, r.mergeNewCA(t.Context(), cr))
	})

	t.Run("delete fails for another reason", func(t *testing.T) {
		cr := newTestCR()
		r := buildFakeClient(secretsFor(cr)...)
		r.client = interceptorClient(t, r.client, func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
			return errors.New("boom")
		})

		require.Error(t, r.mergeNewCA(t.Context(), cr))
	})
}

func interceptorClient(t *testing.T, c client.Client, del func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error) client.Client {
	t.Helper()

	watcher, ok := c.(client.WithWatch)
	require.True(t, ok, "interceptor.NewClient needs a client.WithWatch, got %T", c)

	return interceptor.NewClient(watcher, interceptor.Funcs{Delete: del})
}

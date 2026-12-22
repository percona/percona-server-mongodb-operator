package perconaservermongodb

import (
	"context"
	"errors"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestEnsureSecurityKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                    string
		crVersion               string
		vaultSecret             string
		wantEncryptionKeySecret bool
	}{
		{
			name:                    "creates security keys without vault",
			crVersion:               "1.23.0",
			wantEncryptionKeySecret: true,
		},
		{
			name:                    "creates security keys with vault before 1.23.0",
			crVersion:               "1.22.0",
			vaultSecret:             "vault-secret",
			wantEncryptionKeySecret: true,
		},
		{
			name:        "skips encryption key with vault since 1.23.0",
			crVersion:   "1.23.0",
			vaultSecret: "vault-secret",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := &psmdbv1.PerconaServerMongoDB{
				Name:      "some-cluster",
				Namespace: "some-ns",
				Spec: psmdbv1.PerconaServerMongoDBSpec{
					CRVersion: tt.crVersion,
					Secrets: &psmdbv1.SecretsSpec{
						EncryptionKey: "cluster1-mongodb-encryption-key",
						Vault:         tt.vaultSecret,
					},
				},
			}
			s := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(s))
			require.NoError(t, psmdbv1.SchemeBuilder.AddToScheme(s))
			cl := fake.NewClientBuilder().WithScheme(s).Build()
			r := &ReconcilePerconaServerMongoDB{
				client: cl,
				scheme: s,
			}

			require.NoError(t, r.ensureSecurityKeys(t.Context(), cr))

			err := cl.Get(t.Context(), types.NamespacedName{Name: cr.Spec.Secrets.GetInternalKey(cr), Namespace: cr.Namespace}, &corev1.Secret{})
			assert.NoError(t, err)

			err = cl.Get(t.Context(), types.NamespacedName{Name: cr.Spec.Secrets.EncryptionKey, Namespace: cr.Namespace}, &corev1.Secret{})
			if tt.wantEncryptionKeySecret {
				assert.NoError(t, err)
				return
			}
			assert.True(t, k8serrors.IsNotFound(err), "expected %s to be absent, got %v", cr.Spec.Secrets.EncryptionKey, err)
		})
	}
}

var _ = Describe("PerconaServerMongoDB", Ordered, func() {
	ctx := context.Background()
	const ns = "psmdb"
	namespace := &corev1.Namespace{
		Name:      ns,
		Namespace: ns,
	}
	crName := ns + "-reconciler"
	crNamespacedName := types.NamespacedName{Name: crName, Namespace: ns}

	BeforeAll(func() {
		By("Creating the Namespace to perform the tests")
		err := k8sClient.Create(ctx, namespace)
		Expect(err).To(Not(HaveOccurred()))
	})

	AfterAll(func() {
		By("Deleting the Namespace to perform the tests")
		_ = k8sClient.Delete(ctx, namespace)
	})

	Context("Create PerconaServerMongoDB", func() {
		cr, err := readDefaultCR(crName, ns)
		It("should read defautl cr.yaml", func() {
			Expect(err).NotTo(HaveOccurred())
		})

		It("Should create PerconaServerMongoDB", func() {
			Expect(k8sClient.Create(ctx, cr)).Should(Succeed())
		})
	})

	It("Should reconcile PerconaServerMongoDB", func() {
		_, err := reconciler().Reconcile(ctx, reconcile.Request{
			NamespacedName: crNamespacedName,
		})
		Expect(err).To(Succeed())
	})
})

var _ = Describe("PerconaServerMongoDB CRD Validation", Ordered, func() {
	ctx := context.Background()
	const ns = "psmdb-validation"
	namespace := &corev1.Namespace{
		Name:      ns,
		Namespace: ns,
	}

	BeforeAll(func() {
		By("Creating the Namespace to perform the tests")
		err := k8sClient.Create(ctx, namespace)
		Expect(err).To(Not(HaveOccurred()))
	})

	AfterAll(func() {
		By("Deleting the Namespace to perform the tests")
		_ = k8sClient.Delete(ctx, namespace)
	})

	Context("StorageScaling validation", func() {
		It("should reject autoscaling enabled when enableVolumeScaling is disabled", func() {
			cr, err := readDefaultCR("psmdb-invalid-autoscaling", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.StorageScaling = &psmdbv1.StorageScalingSpec{
				EnableVolumeScaling: false,
				Autoscaling: &psmdbv1.AutoscalingSpec{
					Enabled: true,
				},
			}

			err = k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("autoscaling cannot be enabled when enableVolumeScaling is disabled"))
		})

		It("should allow autoscaling enabled when enableVolumeScaling is enabled", func() {
			cr, err := readDefaultCR("psmdb-valid-autoscaling", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.StorageScaling = &psmdbv1.StorageScalingSpec{
				EnableVolumeScaling: true,
				Autoscaling: &psmdbv1.AutoscalingSpec{
					Enabled: true,
				},
			}

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should reject autoscaling enabled when enableExternalAutoscaling is enabled", func() {
			cr, err := readDefaultCR("psmdb-invalid-external-autoscaling", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.StorageScaling = &psmdbv1.StorageScalingSpec{
				EnableVolumeScaling:       true,
				EnableExternalAutoscaling: true,
				Autoscaling: &psmdbv1.AutoscalingSpec{
					Enabled: true,
				},
			}

			err = k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("autoscaling cannot be enabled when enableExternalAutoscaling is enabled"))
		})

		It("should allow autoscaling enabled when enableExternalAutoscaling is disabled", func() {
			cr, err := readDefaultCR("psmdb-valid-external-autoscaling", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.StorageScaling = &psmdbv1.StorageScalingSpec{
				EnableVolumeScaling:       true,
				EnableExternalAutoscaling: false,
				Autoscaling: &psmdbv1.AutoscalingSpec{
					Enabled: true,
				},
			}

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Replset volumeSpec validation", func() {
		It("should reject a replset without volumeSpec", func() {
			cr, err := readDefaultCR("psmdb-no-volumespec-rs0", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.Replsets[0].VolumeSpec = nil

			err = k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("volumeSpec: Required value"))
		})

		It("should reject an additional replset without volumeSpec", func() {
			cr, err := readDefaultCR("psmdb-no-volumespec-rs1", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.Replsets = append(cr.Spec.Replsets, &psmdbv1.ReplsetSpec{
				Name: "rs1",
				Size: 3,
			})

			err = k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("volumeSpec: Required value"))
		})

		It("should allow an additional replset that specifies volumeSpec", func() {
			cr, err := readDefaultCR("psmdb-rs1-with-volumespec", ns)
			Expect(err).NotTo(HaveOccurred())

			rs1 := cr.Spec.Replsets[0].DeepCopy()
			rs1.Name = "rs1"
			cr.Spec.Replsets = append(cr.Spec.Replsets, rs1)

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("PMM querySource validation", func() {
		It("should reject mongolog query source when logcollector is disabled", func() {
			cr, err := readDefaultCR("psmdb-mongolog-lc-disabled", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.PMM.Enabled = true
			cr.Spec.PMM.QuerySource = "mongolog"
			cr.Spec.LogCollector = &psmdbv1.LogCollectorSpec{Enabled: false}

			err = k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("pmm.querySource 'mongolog' requires logcollector to be enabled"))
		})

		It("should reject mongolog query source when logcollector is not set", func() {
			cr, err := readDefaultCR("psmdb-mongolog-no-lc", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.PMM.Enabled = true
			cr.Spec.PMM.QuerySource = "mongolog"
			cr.Spec.LogCollector = nil

			err = k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("pmm.querySource 'mongolog' requires logcollector to be enabled"))
		})

		It("should allow mongolog query source when logcollector is enabled", func() {
			cr, err := readDefaultCR("psmdb-mongolog-lc-enabled", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.PMM.Enabled = true
			cr.Spec.PMM.QuerySource = "mongolog"
			cr.Spec.LogCollector = &psmdbv1.LogCollectorSpec{Enabled: true}

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow profiler query source when logcollector is disabled", func() {
			cr, err := readDefaultCR("psmdb-profiler-lc-disabled", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.PMM.Enabled = true
			cr.Spec.PMM.QuerySource = "profiler"
			cr.Spec.LogCollector = &psmdbv1.LogCollectorSpec{Enabled: false}

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow mongolog query source when pmm is disabled", func() {
			cr, err := readDefaultCR("psmdb-mongolog-pmm-disabled", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.PMM.Enabled = false
			cr.Spec.PMM.QuerySource = "mongolog"
			cr.Spec.LogCollector = &psmdbv1.LogCollectorSpec{Enabled: false}

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Backup storage validation", func() {
		It("should reject s3 storage with GCS endpoint", func() {
			cr, err := readDefaultCR("psmdb-s3-gcs-endpoint", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
				"gcp-cs": {
					Type: psmdbv1.BackupStorageS3,
					S3: psmdbv1.BackupStorageS3Spec{
						Bucket:      "some-bucket",
						EndpointURL: "https://storage.googleapis.com",
					},
				},
			}

			err = k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("S3 compatibility for Google Cloud Storage is not supported, use type 'gcs' instead"))
		})

		It("should allow s3 storage with non-GCS endpoint", func() {
			cr, err := readDefaultCR("psmdb-s3-minio-endpoint", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
				"minio": {
					Type: psmdbv1.BackupStorageS3,
					S3: psmdbv1.BackupStorageS3Spec{
						Bucket:      "some-bucket",
						EndpointURL: "http://minio-service:9000",
					},
				},
			}

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow gcs storage", func() {
			cr, err := readDefaultCR("psmdb-gcs-native", ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
				"gcp-cs": {
					Type: psmdbv1.BackupStorageGCS,
					GCS: psmdbv1.BackupStorageGCSSpec{
						Bucket: "some-bucket",
					},
				},
			}

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("OCI storage credentials validation", func() {
		crWithOCIStorage := func(name string, creds psmdbv1.OCICredentialsSpec) *psmdbv1.PerconaServerMongoDB {
			cr, err := readDefaultCR(name, ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
				"oci-storage": {
					Type: psmdbv1.BackupStorageOCI,
					OCI: psmdbv1.BackupStorageOCISpec{
						Region:      "us-ashburn-1",
						Namespace:   "some-namespace",
						Bucket:      "operator-testing",
						Credentials: creds,
					},
				},
			}

			return cr
		}

		It("should reject userPrincipal credentials without secretName", func() {
			cr := crWithOCIStorage("psmdb-oci-no-secret-name", psmdbv1.OCICredentialsSpec{
				Type: psmdbv1.AuthTypeUserPrincipal,
			})

			err := k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("secretName must be set when credentials type is userPrincipal"))
		})

		It("should allow userPrincipal credentials with secretName", func() {
			cr := crWithOCIStorage("psmdb-oci-with-secret-name", psmdbv1.OCICredentialsSpec{
				Type:       psmdbv1.AuthTypeUserPrincipal,
				SecretName: "oci-secret",
			})

			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow instancePrincipal credentials without secretName", func() {
			cr := crWithOCIStorage("psmdb-oci-instance-principal", psmdbv1.OCICredentialsSpec{
				Type: psmdbv1.AuthTypeInstancePrincipal,
			})

			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should not trigger for non-OCI storages", func() {
			cr, err := readDefaultCR("psmdb-s3-storage", ns)
			Expect(err).NotTo(HaveOccurred())

			// OCI is a value field in BackupStorageSpec, so an S3 storage still
			// serializes an empty oci.credentials object the CEL rule runs against.
			cr.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
				"s3-storage": {
					Type: psmdbv1.BackupStorageS3,
					S3: psmdbv1.BackupStorageS3Spec{
						Region:            "us-east-1",
						Bucket:            "operator-testing",
						CredentialsSecret: "s3-secret",
					},
				},
			}

			err = k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("VPA resource bounds validation", func() {
		crWithVPA := func(name string, vpa *psmdbv1.VPASpec, replsetVPA *psmdbv1.ComponentVPASpec) *psmdbv1.PerconaServerMongoDB {
			cr, err := readDefaultCR(name, ns)
			Expect(err).NotTo(HaveOccurred())

			cr.Spec.VPA = vpa
			cr.Spec.Replsets[0].VPA = replsetVPA

			return cr
		}

		It("should allow a cr without a vpa section", func() {
			err := k8sClient.Create(ctx, crWithVPA("psmdb-vpa-absent", nil, nil))
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow vpa enabled without bounds", func() {
			cr := crWithVPA("psmdb-vpa-no-bounds", &psmdbv1.VPASpec{Enabled: true}, nil)

			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow minAllowed without maxAllowed", func() {
			cr := crWithVPA("psmdb-vpa-min-only", &psmdbv1.VPASpec{
				Enabled:    true,
				MinAllowed: rl("4", "4Gi"),
			}, nil)

			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow maxAllowed without minAllowed", func() {
			cr := crWithVPA("psmdb-vpa-max-only", &psmdbv1.VPASpec{
				Enabled:    true,
				MaxAllowed: rl("2", "2Gi"),
			}, nil)

			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow ordered cpu and memory bounds", func() {
			cr := crWithVPA("psmdb-vpa-ordered-bounds", &psmdbv1.VPASpec{
				Enabled:    true,
				MinAllowed: rl("100m", "256Mi"),
				MaxAllowed: rl("8", "16Gi"),
			}, nil)

			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow bounds that are exactly equal", func() {
			cr := crWithVPA("psmdb-vpa-equal-bounds", &psmdbv1.VPASpec{
				Enabled:    true,
				MinAllowed: rl("2", "2Gi"),
				MaxAllowed: rl("2", "2Gi"),
			}, nil)

			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should reject cpu minAllowed above cpu maxAllowed", func() {
			cr := crWithVPA("psmdb-vpa-cpu-inverted", &psmdbv1.VPASpec{
				Enabled:    true,
				MinAllowed: rl("4", ""),
				MaxAllowed: rl("2", ""),
			}, nil)

			err := k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("minAllowed must not exceed maxAllowed"))
		})

		It("should reject memory minAllowed above memory maxAllowed", func() {
			cr := crWithVPA("psmdb-vpa-memory-inverted", &psmdbv1.VPASpec{
				Enabled:    true,
				MinAllowed: rl("", "16Gi"),
				MaxAllowed: rl("", "2Gi"),
			}, nil)

			err := k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("minAllowed must not exceed maxAllowed"))
		})

		It("should reject inverted memory bounds when cpu bounds are ordered", func() {
			cr := crWithVPA("psmdb-vpa-memory-inverted-only", &psmdbv1.VPASpec{
				Enabled:    true,
				MinAllowed: rl("100m", "16Gi"),
				MaxAllowed: rl("8", "2Gi"),
			}, nil)

			err := k8sClient.Create(ctx, cr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("minAllowed must not exceed maxAllowed"))
		})
	})
})

func TestDeleteConfigMapIfExistsIgnoresNotFoundOnDelete(t *testing.T) {
	const cmName = "test-cluster-cfg"

	build := func() (*psmdbv1.PerconaServerMongoDB, *ReconcilePerconaServerMongoDB) {
		cr := newTestCR()
		cr.UID = "test-uid"
		isController := true
		cm := &corev1.ConfigMap{
			Name:      cmName,
			Namespace: cr.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "psmdb.percona.com/v1",
				Kind:       "PerconaServerMongoDB",
				Name:       cr.Name,
				UID:        cr.UID,
				Controller: &isController,
			}},
		}
		return cr, buildFakeClient(cr, cm)
	}

	t.Run("delete returns NotFound", func(t *testing.T) {
		cr, r := build()
		cl := interceptorClient(t, r.client, func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			return k8serrors.NewNotFound(corev1.Resource("configmaps"), obj.GetName())
		})

		require.NoError(t, deleteConfigMapIfExists(t.Context(), cl, cr, cmName))
	})

	t.Run("delete fails for another reason", func(t *testing.T) {
		cr, r := build()
		cl := interceptorClient(t, r.client, func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
			return errors.New("boom")
		})

		require.Error(t, deleteConfigMapIfExists(t.Context(), cl, cr, cmName))
	})
}

func TestHandleShardingToggleConditionNotInCache(t *testing.T) {
	ctx := context.Background()

	const ns = "sharding-toggle-not-in-cache"

	cr, err := readDefaultCR(ns+"-cr", ns)
	require.NoError(t, err)
	require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))
	cr.Status.AddCondition(psmdbv1.ClusterCondition{
		Type:   psmdbv1.AppStateSharding,
		Status: psmdbv1.ConditionFalse,
	})
	staleConditions := slices.Clone(cr.Status.Conditions)

	// staleCache returns the cluster with the old conditions for the first `misses` reads after the status write
	staleCache := func(misses int) *ReconcilePerconaServerMongoDB {
		r := buildFakeClient(cr.DeepCopy())
		r.serverVersion = &version.ServerVersion{Platform: version.PlatformKubernetes}
		written := false
		r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if cluster, ok := obj.(*psmdbv1.PerconaServerMongoDB); ok && written && misses > 0 {
					misses--
					cluster.Status.Conditions = slices.Clone(staleConditions)
				}
				return nil
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				written = true
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		})
		return r
	}

	t.Run("condition appears in cache", func(t *testing.T) {
		r := staleCache(2)
		c := new(psmdbv1.PerconaServerMongoDB)
		require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), c))
		require.NoError(t, r.handleShardingToggle(ctx, c))
		assert.False(t, c.Spec.Pause)
		assert.True(t, c.Spec.Sharding.Enabled)

		got := new(psmdbv1.PerconaServerMongoDB)
		require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), got))
		assert.Equal(t, psmdbv1.ConditionTrue, got.Status.FindCondition(psmdbv1.AppStateSharding).Status)
	})

	t.Run("condition never appears in cache", func(t *testing.T) {
		r := staleCache(100)
		c := new(psmdbv1.PerconaServerMongoDB)
		require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), c))
		err := r.handleShardingToggle(ctx, c)
		require.ErrorIs(t, err, errShardingConditionNotInCache)
	})

	// withoutBackups reads the cluster like the reconcile does, so status writes carry its resourceVersion.
	withoutBackups := func(t *testing.T, r *ReconcilePerconaServerMongoDB) *psmdbv1.PerconaServerMongoDB {
		t.Helper()
		c := new(psmdbv1.PerconaServerMongoDB)
		require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), c))
		c.Spec.Backup.Enabled = false
		return c
	}

	t.Run("backups disabled, condition appears in cache", func(t *testing.T) {
		r := staleCache(2)
		c := withoutBackups(t, r)
		require.NoError(t, r.handleShardingToggle(ctx, c))
		assert.False(t, c.Spec.Pause)

		got := new(psmdbv1.PerconaServerMongoDB)
		require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), got))
		assert.Equal(t, psmdbv1.ConditionTrue, got.Status.FindCondition(psmdbv1.AppStateSharding).Status)
	})

	t.Run("backups disabled, condition never appears in cache", func(t *testing.T) {
		r := staleCache(100)
		err := r.handleShardingToggle(ctx, withoutBackups(t, r))
		require.ErrorIs(t, err, errShardingConditionNotInCache)
	})
}

// The documented way to toggle sharding without a pause: disable backups, toggle sharding, enable backups.
func TestHandleShardingToggleWithBackupsDisabled(t *testing.T) {
	ctx := context.Background()

	const ns = "sharding-toggle-backups-disabled"

	cr, err := readDefaultCR(ns+"-cr", ns)
	require.NoError(t, err)
	require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))
	cr.Status.AddCondition(psmdbv1.ClusterCondition{
		Type:   psmdbv1.AppStateSharding,
		Status: psmdbv1.ConditionTrue,
	})
	cr.Status.BackupConfigHash = "some-hash"

	// While mongod pods are running, a detected toggle keeps the cluster paused.
	pod := &corev1.Pod{
		Name:      ns + "-cr-rs0-0",
		Namespace: ns,
		Labels:    naming.MongodLabels(cr, cr.Spec.Replsets[0]),
	}
	r := buildFakeClient(cr.DeepCopy(), pod)
	r.serverVersion = &version.ServerVersion{Platform: version.PlatformKubernetes}
	// Read the cluster like the reconcile does, so status writes carry its resourceVersion.
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), cr))

	step := func(backupEnabled, shardingEnabled bool) {
		t.Helper()
		cr.Spec.Backup.Enabled = backupEnabled
		cr.Spec.Sharding.Enabled = shardingEnabled
		require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))
		require.NoError(t, r.handleShardingToggle(ctx, cr))
		assert.False(t, cr.Spec.Pause)
		assert.Equal(t, shardingEnabled, cr.Spec.Sharding.Enabled)
	}

	step(false, true)
	step(false, false)
	assert.Equal(t, psmdbv1.ConditionFalse, cr.Status.FindCondition(psmdbv1.AppStateSharding).Status)
	// Toggling sharding removes the PBM collections, so PBM must be reconfigured once backups are back.
	assert.Empty(t, cr.Status.BackupConfigHash)

	// Both are written before the reconcile goes on to change the topology.
	got := new(psmdbv1.PerconaServerMongoDB)
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), got))
	assert.Equal(t, psmdbv1.ConditionFalse, got.Status.FindCondition(psmdbv1.AppStateSharding).Status)
	assert.Empty(t, got.Status.BackupConfigHash)

	step(true, false)
}

// Disabling sharding with several replsets running is rejected, so the condition must keep the current topology.
func TestHandleShardingToggleWithBackupsDisabledRejected(t *testing.T) {
	ctx := context.Background()

	const ns = "sharding-toggle-rejected"

	cr, err := readDefaultCR(ns+"-cr", ns)
	require.NoError(t, err)
	cr.Spec.Backup.Enabled = false
	cr.Spec.Sharding.Enabled = false
	require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))
	cr.Status.AddCondition(psmdbv1.ClusterCondition{
		Type:   psmdbv1.AppStateSharding,
		Status: psmdbv1.ConditionTrue,
	})
	cr.Status.BackupConfigHash = "some-hash"

	newSts := func(name string, labels map[string]string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			Name:      cr.Name + "-" + name,
			Namespace: ns,
			Labels:    labels,
		}
	}
	r := buildFakeClient(cr.DeepCopy(),
		newSts(psmdbv1.ConfigReplSetName, nil),
		newSts("rs0", naming.MongodLabels(cr, &psmdbv1.ReplsetSpec{Name: "rs0"})),
		newSts("rs1", naming.MongodLabels(cr, &psmdbv1.ReplsetSpec{Name: "rs1"})),
	)
	r.serverVersion = &version.ServerVersion{Platform: version.PlatformKubernetes}

	require.ErrorContains(t, r.handleShardingToggle(ctx, cr), "failed to disable sharding")
	assert.Equal(t, psmdbv1.ConditionTrue, cr.Status.FindCondition(psmdbv1.AppStateSharding).Status)
	assert.Equal(t, "some-hash", cr.Status.BackupConfigHash)
}

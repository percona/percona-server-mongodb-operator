package perconaservermongodb

import (
	"context"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/autoconfig"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/logcollector"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/logcollector/logrotate"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestReconcileStatefulSet(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const (
		ns     = "reconcile-statefulset"
		crName = ns + "-cr"
	)

	defaultCR, err := readDefaultCR(crName, ns)
	if err != nil {
		t.Fatal(err)
	}

	defaultCR.Spec.Replsets[0].NonVoting.Enabled = true
	defaultCR.Spec.Replsets[0].Hidden.Enabled = true
	defaultCR.Spec.LogCollector.Configuration = "config"
	for _, rs := range []*api.ReplsetSpec{defaultCR.Spec.Replsets[0], defaultCR.Spec.Sharding.ConfigsvrReplSet} {
		rs.LogStorage = logStorageSpec("2Gi")
		rs.NonVoting.LogStorage = logStorageSpec("2Gi")
		rs.Hidden.LogStorage = logStorageSpec("2Gi")
	}
	if err := defaultCR.CheckNSetDefaults(ctx, version.PlatformKubernetes); err != nil {
		t.Fatal(err)
	}

	caCert, tlsCert, tlsKey, err := tls.Issue(tls.GetCertificateSans(defaultCR))
	if err != nil {
		t.Fatal(err)
	}

	defaultCR.Spec.Replsets[0].Env = []corev1.EnvVar{
		{Name: "TEST_ENV1", Value: "test-value1"},
		{Name: "TEST_ENV2", Value: "test-value2"},
	}
	defaultCR.Spec.Replsets[0].EnvFrom = []corev1.EnvFromSource{
		{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				Name:     "test-configmap",
				Optional: new(true),
			},
		},
	}
	defaultCR.Spec.Sharding.ConfigsvrReplSet.Env = []corev1.EnvVar{
		{Name: "CFG_TEST_ENV1", Value: "cfg-test-value1"},
		{Name: "CFG_TEST_ENV2", Value: "cfg-test-value2"},
	}
	defaultCR.Spec.Sharding.ConfigsvrReplSet.EnvFrom = []corev1.EnvFromSource{
		{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				Name:     "test-configmap-cfg",
				Optional: new(true),
			},
		},
	}

	tests := []struct {
		name           string
		cr             *api.PerconaServerMongoDB
		rsName         string
		component      string
		ls             map[string]string
		crUpdate       func(cr *api.PerconaServerMongoDB)
		additionalObjs []client.Object

		compareFile string
	}{
		{
			name:        "rs0-mongod",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			component:   naming.ComponentMongod,
			compareFile: "reconcile-statefulset/rs0-mongod.yaml",
		},
		{
			name:        "rs0-arbiter",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			component:   naming.ComponentArbiter,
			compareFile: "reconcile-statefulset/rs0-arbiter.yaml",
		},
		{
			name:        "rs0-non-voting",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			component:   naming.ComponentNonVoting,
			compareFile: "reconcile-statefulset/rs0-nv.yaml",
		},
		{
			name:        "rs0-hidden",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			component:   naming.ComponentHidden,
			compareFile: "reconcile-statefulset/rs0-hidden.yaml",
		},
		{
			name:        "cfg-mongod",
			cr:          defaultCR.DeepCopy(),
			rsName:      "cfg",
			component:   naming.ComponentMongod,
			compareFile: "reconcile-statefulset/cfg-mongod.yaml",
		},
		{
			name:        "cfg-arbiter",
			cr:          defaultCR.DeepCopy(),
			rsName:      "cfg",
			component:   naming.ComponentArbiter,
			compareFile: "reconcile-statefulset/cfg-arbiter.yaml",
		},
		{
			name:        "cfg-non-voting",
			cr:          defaultCR.DeepCopy(),
			rsName:      "cfg",
			component:   naming.ComponentNonVoting,
			compareFile: "reconcile-statefulset/cfg-nv.yaml",
		},
		{
			name:        "cfg-hidden",
			cr:          defaultCR.DeepCopy(),
			rsName:      "cfg",
			component:   naming.ComponentHidden,
			compareFile: "reconcile-statefulset/cfg-hidden.yaml",
		},
		{
			name:        "rs0-no-log-storage",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			component:   naming.ComponentMongod,
			compareFile: "reconcile-statefulset/rs0-no-log-storage.yaml",
			crUpdate: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].LogStorage = nil
			},
		},
		{
			name:        "rs0-journal",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			component:   naming.ComponentMongod,
			compareFile: "reconcile-statefulset/rs0-journal.yaml",
			crUpdate: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].JournalStorage = &api.StorageSpec{
					PersistentVolumeClaim: &api.PVCSpec{
						PersistentVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: resource.MustParse("5Gi"),
								},
							},
						},
					},
				}
			},
		},
		{
			name:        "rs0-logrotate",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			component:   naming.ComponentMongod,
			compareFile: "reconcile-statefulset/rs0-logrotate.yaml",
			crUpdate: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.LogCollector.LogRotate = &api.LogRotateSpec{
					Configuration: "test-config",
					ExtraConfig: corev1.LocalObjectReference{
						Name: "extra-config",
					},
					Schedule: "0 0 */2 * *",
				}
			},
			additionalObjs: []client.Object{
				&corev1.ConfigMap{
					Name:      logrotate.ConfigMapName(crName),
					Namespace: ns,
					Data: map[string]string{
						logrotate.MongodbConfig: "custom-config",
					},
				},
				&corev1.ConfigMap{
					Name:      "extra-config",
					Namespace: ns,
					Data: map[string]string{
						"custom.conf": "custom-config",
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			mockObjs := append([]client.Object{tt.cr}, tlsSecrets(tt.cr, map[string][]byte{
				"ca.crt":  caCert,
				"tls.crt": tlsCert,
				"tls.key": tlsKey,
			})...)
			mockObjs = append(mockObjs,
				&corev1.ConfigMap{
					Name:      logcollector.ConfigMapName(tt.cr.Name),
					Namespace: tt.cr.Namespace,
					Data: map[string]string{
						"fluentbit_custom.conf": "config",
					},
				},
			)

			mockObjs = append(mockObjs, tt.additionalObjs...)
			r := buildFakeClient(mockObjs...)

			if tt.crUpdate != nil {
				tt.crUpdate(tt.cr)
			}

			rs := tt.cr.Spec.Replset(tt.rsName)

			var ls map[string]string
			switch tt.component {
			case naming.ComponentMongod:
				ls = naming.MongodLabels(tt.cr, rs)
			case naming.ComponentArbiter:
				ls = naming.ArbiterLabels(tt.cr, rs)
			case naming.ComponentNonVoting:
				ls = naming.NonVotingLabels(tt.cr, rs)
			case naming.ComponentHidden:
				ls = naming.HiddenLabels(tt.cr, rs)
			default:
				t.Fatalf("unexpected component: %s", tt.component)
			}

			sts, err := r.reconcileStatefulSet(ctx, tt.cr, rs, ls)
			if err != nil {
				t.Fatalf("reconcileStatefulSet() error = %v", err)
			}

			// Since version v0.22.0 of the runtime controller, it does not return the GVK for a type.
			// Github issue: https://github.com/kubernetes-sigs/controller-runtime/issues/3302
			gvk, err := apiutil.GVKForObject(sts, scheme.Scheme)
			require.NoError(t, err)
			require.False(t, gvk.Empty())

			sts.Kind = gvk.Kind
			sts.APIVersion = gvk.GroupVersion().String()

			if os.Getenv("UPDATE_COMPARE_FILES") == "1" {
				updateSts(t, tt.compareFile, sts)
			}

			compareSts(t, sts, expectedSts(t, tt.compareFile))
		})
	}
}

func updateSts(t *testing.T, filename string, sts *appsv1.StatefulSet) {
	t.Helper()

	sts = sts.DeepCopy()
	delete(sts.Annotations, "percona.com/last-config-hash")
	delete(sts.Spec.Template.Annotations, naming.AnnotationSSLHash)
	delete(sts.Spec.Template.Annotations, naming.AnnotationSSLInternalHash)
	delete(sts.Spec.Template.Annotations, naming.AnnotationPBMTLSHash)

	data, err := yaml.Marshal(sts)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile("testdata/"+filename, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func expectedSts(t *testing.T, filename string) *appsv1.StatefulSet {
	t.Helper()

	data, err := os.ReadFile("testdata/" + filename)
	if err != nil {
		t.Fatal(err)
	}
	sts := new(appsv1.StatefulSet)

	if err := yaml.Unmarshal(data, sts); err != nil {
		t.Fatal(err)
	}

	return sts
}

func compareSts(t *testing.T, got, want *appsv1.StatefulSet) {
	t.Helper()

	if !reflect.DeepEqual(got.TypeMeta, want.TypeMeta) {
		t.Fatal(cmp.Diff(want.TypeMeta, got.TypeMeta))
	}
	compareObjectMeta := func(got, want metav1.ObjectMeta) {
		delete(got.Annotations, "percona.com/last-config-hash")
		gotBytes, err := yaml.Marshal(got)
		if err != nil {
			t.Fatalf("error marshaling got: %v", err)
		}
		wantBytes, err := yaml.Marshal(want)
		if err != nil {
			t.Fatalf("error marshaling want: %v", err)
		}
		if string(gotBytes) != string(wantBytes) {
			t.Fatal(cmp.Diff(string(wantBytes), string(gotBytes)))
		}
	}
	compareObjectMeta(got.ObjectMeta, want.ObjectMeta)

	compareSpec := func(got, want appsv1.StatefulSetSpec) {
		delete(got.Template.Annotations, naming.AnnotationSSLHash)
		delete(got.Template.Annotations, naming.AnnotationSSLInternalHash)
		delete(got.Template.Annotations, naming.AnnotationPBMTLSHash)
		gotBytes, err := yaml.Marshal(got)
		if err != nil {
			t.Fatalf("error marshaling got: %v", err)
		}
		wantBytes, err := yaml.Marshal(want)
		if err != nil {
			t.Fatalf("error marshaling want: %v", err)
		}
		if string(gotBytes) != string(wantBytes) {
			t.Fatal(cmp.Diff(string(wantBytes), string(gotBytes)))
		}
	}
	compareSpec(got.Spec, want.Spec)

	if !reflect.DeepEqual(got.Status, want.Status) {
		t.Fatal(cmp.Diff(want.Status, got.Status))
	}
}

func tlsSecrets(cr *api.PerconaServerMongoDB, sslData map[string][]byte) []client.Object {
	return []client.Object{
		&corev1.Secret{
			Name:      api.SSLSecretName(cr),
			Namespace: cr.Namespace,
			Data:      sslData,
		},
		&corev1.Secret{
			Name:      api.SSLInternalSecretName(cr),
			Namespace: cr.Namespace,
		},
		&corev1.Secret{
			Name:      tls.CertificatePBMClient(cr).SecretName(),
			Namespace: cr.Namespace,
		},
	}
}

func TestGetStatefulsetFromReplsetConfigNotInCache(t *testing.T) {
	ctx := context.Background()

	const (
		ns     = "sts-config-not-in-cache"
		crName = ns + "-cr"
	)

	cr, err := readDefaultCR(crName, ns)
	require.NoError(t, err)
	cr.Spec.Replsets[0].Configuration = "operationProfiling:\n  mode: slowOp\n"
	require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))

	rs := cr.Spec.Replset("rs0")
	configMapName := naming.MongodCustomConfigName(cr, rs)
	objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)
	objs = append(objs, &corev1.ConfigMap{
		Name:      configMapName,
		Namespace: ns,
		Data: map[string]string{
			"mongod.conf": string(rs.Configuration),
		},
	})

	want, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, rs, naming.MongodLabels(cr, rs))
	require.NoError(t, err)

	// staleCache hides the config map from the first `misses` reads
	staleCache := func(misses int) *ReconcilePerconaServerMongoDB {
		r := buildFakeClient(objs...)
		r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == configMapName && misses > 0 {
					misses--
					return k8serrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		return r
	}

	t.Run("config map appears in cache", func(t *testing.T) {
		got, err := staleCache(2).getStatefulsetFromReplset(ctx, cr, rs, naming.MongodLabels(cr, rs))
		require.NoError(t, err)
		require.NotEmpty(t, got.Spec.Template.Annotations[naming.AnnotationConfigHash])
		require.Equal(t, want.Spec, got.Spec)
	})

	t.Run("config map never appears in cache", func(t *testing.T) {
		_, err := staleCache(100).getStatefulsetFromReplset(ctx, cr, rs, naming.MongodLabels(cr, rs))
		require.ErrorIs(t, err, errConfigNotInCache)
	})
}

func TestGetStatefulsetFromReplsetAutoConfig(t *testing.T) {
	ctx := t.Context()

	const (
		ns     = "sts-autoconfig"
		crName = ns + "-cr"
	)

	newCR := func(t *testing.T, connections int) (*api.PerconaServerMongoDB, *api.ReplsetSpec) {
		cr, err := readDefaultCR(crName, ns)
		require.NoError(t, err)
		cr.Spec.Replsets[0].AutoConfig = &api.AutoConfigSpec{
			Enabled: true, LoadType: api.AutoConfigLoadSomeWrites, Connections: connections,
		}
		require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))
		return cr, cr.Spec.Replset("rs0")
	}

	t.Run("failed calculation with no user configuration does not wait for a config map", func(t *testing.T) {
		// the config map step writes nothing, so there is nothing to wait for
		cr, rs := newCR(t, 50)
		rs.AutoConfig.Connections = 0
		_, _, err := autoconfig.InjectMongodConfig("", cr, rs)
		require.ErrorIs(t, err, autoconfig.ErrConnectionsRequired)

		objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)
		sts, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, rs, naming.MongodLabels(cr, rs))
		require.NoError(t, err)
		assert.Empty(t, sts.Spec.Template.Annotations[naming.AnnotationConfigHash])
	})

	for name, connections := range map[string]int{
		"fitting autoConfig waits for its config map":    50,
		"overloaded autoConfig waits for its config map": 500, // too many for deploy/cr.yaml's 600m / 1Gi
	} {
		t.Run(name, func(t *testing.T) {
			cr, rs := newCR(t, connections)
			conf, res, err := autoconfig.InjectMongodConfig("", cr, rs)
			require.NoError(t, err)
			require.NotEmpty(t, conf)
			require.Equal(t, connections == 500, res.Overloaded, "deploy/cr.yaml resources changed; pick other connection counts")

			configMapName := naming.MongodCustomConfigName(cr, rs)
			objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)
			objs = append(objs, &corev1.ConfigMap{
				Name:      configMapName,
				Namespace: ns,
				Data:      map[string]string{"mongod.conf": conf},
			})
			misses := 2
			r := buildFakeClient(objs...)
			r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == configMapName && misses > 0 {
						misses--
						return k8serrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			sts, err := r.getStatefulsetFromReplset(ctx, cr, rs, naming.MongodLabels(cr, rs))
			require.NoError(t, err)
			assert.NotEmpty(t, sts.Spec.Template.Annotations[naming.AnnotationConfigHash])
		})
	}
}

// Hidden and non-voting members keep their own configuration, so their
// StatefulSet does not wait for a config map autoConfig never writes; the
// arbiter mounts the replset config map and waits for it.
func TestGetStatefulsetFromReplsetAutoConfigMembers(t *testing.T) {
	ctx := t.Context()
	const (
		ns     = "sts-autoconfig-members"
		crName = ns + "-cr"
	)

	newCR := func(t *testing.T) (*api.PerconaServerMongoDB, *api.ReplsetSpec) {
		cr, err := readDefaultCR(crName, ns)
		require.NoError(t, err)
		rs := cr.Spec.Replsets[0]
		rs.AutoConfig = &api.AutoConfigSpec{Enabled: true, Connections: 50}
		rs.Hidden = api.HiddenSpec{Enabled: true, Size: 1}
		rs.NonVoting.Enabled = true
		rs.NonVoting.Size = 1
		rs.Arbiter.Enabled = true
		rs.Arbiter.Size = 1
		rs.Size = 4
		require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))
		return cr, cr.Spec.Replset("rs0")
	}

	for name, labels := range map[string]func(*api.PerconaServerMongoDB, *api.ReplsetSpec) map[string]string{
		"hidden":     naming.HiddenLabels,
		"non-voting": naming.NonVotingLabels,
	} {
		t.Run(name+" does not wait for an autoConfig config map", func(t *testing.T) {
			cr, rs := newCR(t)
			objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)
			sts, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, rs, labels(cr, rs))
			require.NoError(t, err)
			assert.Empty(t, sts.Spec.Template.Annotations[naming.AnnotationConfigHash])
		})
	}

	t.Run("arbiter waits for the replset config map", func(t *testing.T) {
		cr, rs := newCR(t)
		conf, _, err := autoconfig.InjectMongodConfig("", cr, rs)
		require.NoError(t, err)
		configMapName := naming.MongodCustomConfigName(cr, rs)
		objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)
		objs = append(objs, &corev1.ConfigMap{
			Name: configMapName, Namespace: ns,
			Data: map[string]string{"mongod.conf": conf},
		})
		misses := 2
		r := buildFakeClient(objs...)
		r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == configMapName && misses > 0 {
					misses--
					return k8serrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		sts, err := r.getStatefulsetFromReplset(ctx, cr, rs, naming.ArbiterLabels(cr, rs))
		require.NoError(t, err)
		assert.NotEmpty(t, sts.Spec.Template.Annotations[naming.AnnotationConfigHash])
	})
}

func TestReconcileStatefulSetFinishedResize(t *testing.T) {
	ctx := t.Context()

	const (
		ns     = "sts-finished-resize"
		crName = ns + "-cr"
	)

	cr, err := readDefaultCR(crName, ns)
	require.NoError(t, err)
	require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))

	rs := cr.Spec.Replset("rs0")
	ls := naming.MongodLabels(cr, rs)
	objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)

	sts, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, rs, ls)
	require.NoError(t, err)
	sts.Annotations = map[string]string{
		api.AnnotationPVCResizeInProgress: time.Now().Format(time.RFC3339),
		api.AnnotationPVCResizeClaim:      config.MongodDataVolClaimName,
	}

	pod := newPod(ns, sts.Name+"-0", ls)
	size := rs.VolumeSpec.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
	pvc := newPVC(ns, config.MongodDataVolClaimName+"-"+pod.Name, ls, size, size)

	r := buildFakeClient(append(objs, sts, pod, pvc)...)

	_, err = r.reconcileStatefulSet(ctx, cr, rs, ls)
	require.NoError(t, err)

	err = r.client.Get(ctx, client.ObjectKeyFromObject(sts), new(appsv1.StatefulSet))
	require.True(t, k8serrors.IsNotFound(err), "statefulset must be rebuilt on the next reconcile, got %v", err)
}

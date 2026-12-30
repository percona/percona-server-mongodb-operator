package perconaservermongodb

import (
	"context"
	"os"
	"reflect"
	"slices"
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
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/logcollector"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/logcollector/logrotate"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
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
	// The arbiter StatefulSet is only built for a group the resolver produces,
	// and resolveLegacy only produces one when the role is enabled. Enabling it
	// needs the size check relaxed: deploy/cr.yaml has size 3, and an arbiter
	// requires an even size >= 4. unsafeFlags.replsetSize is read only by
	// unsafePSA in mgo.go, never in the StatefulSet build path, so this does not
	// affect the generated objects.
	defaultCR.Spec.Replsets[0].Arbiter.Enabled = true
	// The same for the config server, which supports non-voting and hidden
	// members. Not an arbiter: CheckNSetDefaults forces
	// sharding.configsvrReplSet.arbiter.enabled to false, so no such workload
	// is ever built.
	// deploy/cr.yaml carries sizes for rs0's roles but not the config
	// server's, so set them here or the workloads generate with zero replicas.
	defaultCR.Spec.Sharding.ConfigsvrReplSet.NonVoting.Enabled = true
	defaultCR.Spec.Sharding.ConfigsvrReplSet.NonVoting.Size = 3
	defaultCR.Spec.Sharding.ConfigsvrReplSet.Hidden.Enabled = true
	defaultCR.Spec.Sharding.ConfigsvrReplSet.Hidden.Size = 2
	defaultCR.Spec.Unsafe.ReplsetSize = true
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
		group          string
		crUpdate       func(cr *api.PerconaServerMongoDB)
		additionalObjs []client.Object

		compareFile string
	}{
		{
			name:        "rs0-mongod",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			group:       naming.GroupMongod,
			compareFile: "reconcile-statefulset/rs0-mongod.yaml",
		},
		{
			name:        "rs0-arbiter",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			group:       naming.GroupArbiter,
			compareFile: "reconcile-statefulset/rs0-arbiter.yaml",
		},
		{
			name:        "rs0-non-voting",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			group:       naming.GroupNonVoting,
			compareFile: "reconcile-statefulset/rs0-nv.yaml",
		},
		{
			name:        "rs0-hidden",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			group:       naming.GroupHidden,
			compareFile: "reconcile-statefulset/rs0-hidden.yaml",
		},
		{
			name:        "cfg-mongod",
			cr:          defaultCR.DeepCopy(),
			rsName:      "cfg",
			group:       naming.GroupMongod,
			compareFile: "reconcile-statefulset/cfg-mongod.yaml",
		},
		{
			name:        "cfg-non-voting",
			cr:          defaultCR.DeepCopy(),
			rsName:      "cfg",
			group:       naming.GroupNonVoting,
			compareFile: "reconcile-statefulset/cfg-nv.yaml",
		},
		{
			name:        "cfg-hidden",
			cr:          defaultCR.DeepCopy(),
			rsName:      "cfg",
			group:       naming.GroupHidden,
			compareFile: "reconcile-statefulset/cfg-hidden.yaml",
		},
		{
			name:        "rs0-no-log-storage",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			group:       naming.GroupMongod,
			compareFile: "reconcile-statefulset/rs0-no-log-storage.yaml",
			crUpdate: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Replsets[0].LogStorage = nil
			},
		},
		{
			name:        "rs0-journal",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			group:       naming.GroupMongod,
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
			name:        "rs0-instance-hot",
			cr:          instanceModeCR(t, defaultCR),
			rsName:      "rs0",
			group:       "hot",
			compareFile: "reconcile-statefulset/rs0-instance-hot.yaml",
		},
		{
			name:        "rs0-instance-arbiter",
			cr:          instanceModeCR(t, defaultCR),
			rsName:      "rs0",
			group:       "arb",
			compareFile: "reconcile-statefulset/rs0-instance-arbiter.yaml",
		},
		{
			name:        "rs0-logrotate",
			cr:          defaultCR.DeepCopy(),
			rsName:      "rs0",
			group:       naming.GroupMongod,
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

			set, err := membergroup.Resolve(tt.cr, rs)
			if err != nil {
				t.Fatalf("resolve member groups: %v", err)
			}

			group, ok := set.GetByName(tt.group)
			if !ok {
				t.Fatalf("no member group %q in replset %s (have %v)", tt.group, rs.Name, set.GetNames())
			}

			sts, err := r.reconcileStatefulSet(ctx, tt.cr, rs, group)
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

// instanceModeCR rewrites the default fixture's rs0 as instances[], keeping
// everything else identical so the generated workloads are comparable.
func instanceModeCR(t *testing.T, base *api.PerconaServerMongoDB) *api.PerconaServerMongoDB {
	t.Helper()

	cr := base.DeepCopy()
	rs := cr.Spec.Replsets[0]

	rs.Size = new(int32(0))
	rs.VolumeSpec = nil
	rs.Arbiter = api.Arbiter{}
	rs.NonVoting = api.NonVotingSpec{}
	rs.Hidden = api.HiddenSpec{}
	rs.Instances = []api.InstanceSpec{
		{
			Name: "hot", Replicas: 2,
			RSConfig:   &api.MemberConfigSpec{Priority: new(int32(10)), Votes: new(int32(1))},
			VolumeSpec: instanceVolumeSpec("fast-nvme", "42Gi"),
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("4G"),
				},
			},
		},
		{
			Name: "arb", Replicas: 1,
			RSConfig: &api.MemberConfigSpec{
				ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))},
		},
	}
	cr.Spec.Unsafe.ReplsetSize = true

	require.NoError(t, cr.CheckNSetDefaults(context.Background(), version.PlatformKubernetes))

	return cr
}

func instanceVolumeSpec(storageClass, size string) *api.VolumeSpec {
	return &api.VolumeSpec{PersistentVolumeClaim: api.PVCSpec{
		PersistentVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
			StorageClassName: &storageClass,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
			},
		}}}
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

func TestInstanceModeEquivalence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const (
		ns     = "reconcile-statefulset"
		crName = ns + "-cr"
	)

	build := func(t *testing.T, mutate func(*api.PerconaServerMongoDB)) *appsv1.StatefulSet {
		t.Helper()

		cr, err := readDefaultCR(crName, ns)
		require.NoError(t, err)
		cr.Spec.Sharding.Enabled = false
		mutate(cr)
		require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))

		r := buildFakeClient(cr,
			&corev1.Secret{
				Name: crName + "-ssl", Namespace: ns},
			&corev1.Secret{
				Name: crName + "-ssl-internal", Namespace: ns},
			&corev1.Secret{
				Name: tls.CertificatePBMClient(cr).SecretName(), Namespace: ns},
		)

		rs := cr.Spec.Replsets[0]
		set, err := membergroup.Resolve(cr, rs)
		require.NoError(t, err)

		group, ok := set.GetByName(naming.GroupMongod)
		require.Truef(t, ok, "no mongod group (have %v)", set.GetNames())

		sts, err := r.reconcileStatefulSet(ctx, cr, rs, group)
		require.NoError(t, err)

		return sts
	}

	legacy := build(t, func(cr *api.PerconaServerMongoDB) {
		cr.Spec.Replsets[0].Size = new(int32(3))
	})

	rewritten := build(t, func(cr *api.PerconaServerMongoDB) {
		rs := cr.Spec.Replsets[0]
		// Everything the legacy replica set declared, moved onto the group.
		// volumeSpec has to come along: in instance mode the replica set owns
		// no storage.
		vol := rs.VolumeSpec
		rs.Size = new(int32(0))
		rs.VolumeSpec = nil
		rs.Instances = []api.InstanceSpec{
			{Name: naming.GroupMongod, Replicas: 3, VolumeSpec: vol},
		}
	})

	assert.Equal(t, legacy.Name, rewritten.Name, "the workload keeps its name")
	assert.Equal(t, legacy.Labels, rewritten.Labels)

	// The SSL hash annotations are computed from secrets, not from the
	// topology, and the config hash covers the same ConfigMap either way.
	stripVolatile := func(sts *appsv1.StatefulSet) appsv1.StatefulSetSpec {
		spec := *sts.Spec.DeepCopy()
		delete(spec.Template.Annotations, naming.AnnotationSSLHash)
		delete(spec.Template.Annotations, naming.AnnotationSSLInternalHash)
		return spec
	}

	if diff := cmp.Diff(stripVolatile(legacy), stripVolatile(rewritten)); diff != "" {
		t.Fatalf("a legacy replica set and its instances[] rewrite must build the same workload:\n%s", diff)
	}
}

// TestInstanceModeEquivalenceForEveryRole rewrites a legacy replica set that
// uses every role as reserved names. The replica set carries settings only its
// mongod group ever used, so inheriting one of them would restart the others.
func TestInstanceModeEquivalenceForEveryRole(t *testing.T) {
	t.Parallel()

	legacySpec := func(cr *api.PerconaServerMongoDB) {
		cr.Spec.Unsafe.ReplsetSize = true
		rs := cr.Spec.Replsets[0]
		rs.Size = new(int32(2))
		rs.Arbiter.Enabled = true
		rs.NonVoting.Enabled = true
		rs.Hidden.Enabled = true

		rs.Resources = corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("7G")}}
		rs.Arbiter.Resources = corev1.ResourceRequirements{}
		rs.NonVoting.Resources = corev1.ResourceRequirements{}
		rs.Hidden.Resources = corev1.ResourceRequirements{}
		rs.ServiceAccountName = "rs-sa"
		rs.PriorityClassName = "rs-priority"
		rs.NodeSelector = map[string]string{"rs": "yes"}
		rs.Tolerations = []corev1.Toleration{{Key: "rs", Operator: corev1.TolerationOpExists}}
		rs.Annotations = map[string]string{"rs": "yes"}
		rs.Labels = map[string]string{"rs": "yes"}
		rs.TerminationGracePeriodSeconds = new(int64(120))
		rs.Sidecars = []corev1.Container{{Name: "rs-sidecar", Image: "busybox"}}
		rs.VPA = &api.ComponentVPASpec{MaxAllowed: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")}}
		rs.LogStorage = &api.StorageSpec{PersistentVolumeClaim: &instanceVolumeSpec("standard", "2Gi").PersistentVolumeClaim}
		rs.JournalStorage = &api.StorageSpec{PersistentVolumeClaim: &instanceVolumeSpec("standard", "1Gi").PersistentVolumeClaim}
	}

	rewrite := func(cr *api.PerconaServerMongoDB) {
		legacySpec(cr)
		rs := cr.Spec.Replsets[0]
		nv, hidden, arbiter := rs.NonVoting, rs.Hidden, rs.Arbiter
		rs.Instances = []api.InstanceSpec{
			{Name: api.ReservedGroupMongod, Replicas: *rs.Size, VolumeSpec: rs.VolumeSpec},
			{Name: api.ReservedGroupArbiter, Replicas: arbiter.Size, MultiAZ: arbiter.MultiAZ},
			{Name: api.ReservedGroupNonVoting, Replicas: nv.Size, MultiAZ: nv.MultiAZ, VolumeSpec: nv.VolumeSpec,
				Configuration: nv.Configuration, PodSecurityContext: nv.PodSecurityContext, ContainerSecurityContext: nv.ContainerSecurityContext},
			{Name: api.ReservedGroupHidden, Replicas: hidden.Size, MultiAZ: hidden.MultiAZ, VolumeSpec: hidden.VolumeSpec,
				Configuration: hidden.Configuration, PodSecurityContext: hidden.PodSecurityContext, ContainerSecurityContext: hidden.ContainerSecurityContext},
		}
		rs.Size, rs.VolumeSpec = nil, nil
		rs.Arbiter, rs.NonVoting, rs.Hidden = api.Arbiter{}, api.NonVotingSpec{}, api.HiddenSpec{}
	}

	resolve := func(t *testing.T, mutate func(*api.PerconaServerMongoDB)) (*api.PerconaServerMongoDB, *membergroup.Set) {
		t.Helper()
		cr := legacyCR(t, "every-role", "every-role", mutate)
		set, err := membergroup.Resolve(cr, cr.Spec.Replsets[0])
		require.NoError(t, err)
		return cr, set
	}
	legacyCr, legacySet := resolve(t, legacySpec)
	rewrittenCr, rewrittenSet := resolve(t, rewrite)

	require.Equal(t, 4, legacySet.Len())
	require.Equal(t, 4, rewrittenSet.Len())
	assert.Equal(t, legacySet.GetPolicy(), rewrittenSet.GetPolicy(), "votes must keep being assigned the same way")

	for _, group := range legacySet.GetAll() {
		t.Run(group.Name, func(t *testing.T) {
			rewritten, ok := rewrittenSet.GetByName(group.Name)
			require.True(t, ok)
			assert.Equal(t, group.Member, rewritten.Member)
			assert.Equal(t, group.VPA, rewritten.VPA)

			want, err := buildFakeClient(append(tlsSecrets(legacyCr, nil), legacyCr)...).
				reconcileStatefulSet(t.Context(), legacyCr, legacyCr.Spec.Replsets[0], group)
			require.NoError(t, err)
			got, err := buildFakeClient(append(tlsSecrets(rewrittenCr, nil), rewrittenCr)...).
				reconcileStatefulSet(t.Context(), rewrittenCr, rewrittenCr.Spec.Replsets[0], rewritten)
			require.NoError(t, err)

			assert.Equal(t, want.Name, got.Name)
			assert.Equal(t, want.Labels, got.Labels)
			// Only one of the two ways to default a probe sets this. The API
			// server turns 0 into 1, so it can't restart a pod.
			for _, sts := range []*appsv1.StatefulSet{want, got} {
				probe := sts.Spec.Template.Spec.Containers[0].ReadinessProbe
				probe.SuccessThreshold = max(probe.SuccessThreshold, 1)
			}
			assert.Empty(t, cmp.Diff(want.Spec, got.Spec))
		})
	}
}

func TestStatefulSetRejectsADataBearingGroupWithoutStorage(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const (
		ns     = "reconcile-statefulset"
		crName = ns + "-cr"
	)

	cr, err := readDefaultCR(crName, ns)
	require.NoError(t, err)
	cr.Spec.Sharding.Enabled = false
	require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))

	rs := cr.Spec.Replsets[0]
	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)

	group, ok := set.GetByName(naming.GroupMongod)
	require.True(t, ok)
	require.True(t, group.DataBearing)
	group.VolumeSpec = nil

	r := buildFakeClient(cr)

	_, err = r.reconcileStatefulSet(ctx, cr, rs, group)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no resolved volumeSpec")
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
	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)
	group, ok := set.GetByName(naming.GroupMongod)
	require.True(t, ok)
	configMapName := group.ConfigName
	objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)
	objs = append(objs, &corev1.ConfigMap{
		Name:      configMapName,
		Namespace: ns,
		Data: map[string]string{
			"mongod.conf": string(rs.Configuration),
		},
	})

	want, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, rs, group)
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
		got, err := staleCache(2).getStatefulsetFromReplset(ctx, cr, rs, group)
		require.NoError(t, err)
		require.NotEmpty(t, got.Spec.Template.Annotations[naming.AnnotationConfigHash])
		require.Equal(t, want.Spec, got.Spec)
	})

	t.Run("config map never appears in cache", func(t *testing.T) {
		_, err := staleCache(100).getStatefulsetFromReplset(ctx, cr, rs, group)
		require.ErrorIs(t, err, errConfigNotInCache)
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
	group := resolveGroup(t, cr, rs, naming.GroupMongod)
	ls := group.Labels
	objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)

	sts, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, rs, group)
	require.NoError(t, err)
	sts.Annotations = map[string]string{
		api.AnnotationPVCResizeInProgress: time.Now().Format(time.RFC3339),
		api.AnnotationPVCResizeClaim:      config.MongodDataVolClaimName,
	}

	pod := newPod(ns, sts.Name+"-0", ls)
	size := rs.VolumeSpec.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
	pvc := newPVC(ns, config.MongodDataVolClaimName+"-"+pod.Name, ls, size, size)

	r := buildFakeClient(append(objs, sts, pod, pvc)...)

	_, err = r.reconcileStatefulSet(ctx, cr, rs, group)
	require.NoError(t, err)

	err = r.client.Get(ctx, client.ObjectKeyFromObject(sts), new(appsv1.StatefulSet))
	require.True(t, k8serrors.IsNotFound(err), "statefulset must be rebuilt on the next reconcile, got %v", err)
}

func TestReconcileStatefulSetMongodConfigSource(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		configMap  bool
		secret     bool
		wantSecret bool
	}{
		"configmap":            {configMap: true},
		"secret":               {secret: true, wantSecret: true},
		"secret and configmap": {configMap: true, secret: true, wantSecret: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR("config-source", "config-source")
			require.NoError(t, err)
			cr.Spec.Backup.Enabled = false
			require.NoError(t, cr.CheckNSetDefaults(t.Context(), version.PlatformKubernetes))
			rs := cr.Spec.Replsets[0]
			configName := naming.MongodCustomConfigName(cr, rs)

			objs := []client.Object{
				cr,
				&corev1.Secret{Name: api.SSLSecretName(cr), Namespace: cr.Namespace},
				&corev1.Secret{Name: api.SSLInternalSecretName(cr), Namespace: cr.Namespace},
			}
			if tt.configMap {
				objs = append(objs, &corev1.ConfigMap{Name: configName, Namespace: cr.Namespace, Data: map[string]string{"mongod.conf": "{}"}})
			}
			if tt.secret {
				objs = append(objs, &corev1.Secret{Name: configName, Namespace: cr.Namespace, Data: map[string][]byte{"mongod.conf": []byte("{}")}})
			}
			r := buildFakeClient(objs...)

			sts, err := r.reconcileStatefulSet(t.Context(), cr, rs, resolveGroup(t, cr, rs, naming.GroupMongod))
			require.NoError(t, err)

			i := slices.IndexFunc(sts.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == "config" })
			require.NotEqual(t, -1, i)
			vol := sts.Spec.Template.Spec.Volumes[i]
			if tt.wantSecret {
				require.NotNil(t, vol.Secret)
				assert.Equal(t, configName, vol.Secret.SecretName)
				assert.Nil(t, vol.ConfigMap)
			} else {
				require.NotNil(t, vol.ConfigMap)
				assert.Equal(t, configName, vol.ConfigMap.Name)
				assert.Nil(t, vol.Secret)
			}
			assert.Contains(t, sts.Spec.Template.Spec.Containers[0].Args, "--config=/etc/mongodb-config/mongod.conf")
		})
	}
}

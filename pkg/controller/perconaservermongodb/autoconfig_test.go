package perconaservermongodb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

const autoConfigCRVersion = "1.24.0"

func autoConfigLimits(cpu, mem string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse(cpu),
		corev1.ResourceMemory: resource.MustParse(mem),
	}}
}

func autoConfigReplsetCR(res corev1.ResourceRequirements, ac *psmdbv1.AutoConfigSpec) *psmdbv1.PerconaServerMongoDB {
	return &psmdbv1.PerconaServerMongoDB{
		Name: "poc", Namespace: "ns",
		Spec: psmdbv1.PerconaServerMongoDBSpec{
			CRVersion: autoConfigCRVersion,
			Replsets: []*psmdbv1.ReplsetSpec{{
				Name:          "rs0",
				Resources:     res,
				Configuration: "operationProfiling:\n  mode: slowOp\n",
				AutoConfig:    ac,
			}},
		},
	}
}

func autoConfigShardedCR(mongosRes corev1.ResourceRequirements, mongosConns int) *psmdbv1.PerconaServerMongoDB {
	return &psmdbv1.PerconaServerMongoDB{
		Name: "poc", Namespace: "ns",
		Spec: psmdbv1.PerconaServerMongoDBSpec{
			CRVersion: autoConfigCRVersion,
			Replsets: []*psmdbv1.ReplsetSpec{{
				Name:        "rs0",
				ClusterRole: psmdbv1.ClusterRoleShardSvr,
				Resources:   autoConfigLimits("2", "8Gi"),
				AutoConfig: &psmdbv1.AutoConfigSpec{
					Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 500, MaxMongos: 3,
				},
				Hidden: psmdbv1.HiddenSpec{Enabled: true, Size: 1},
			}},
			Sharding: psmdbv1.Sharding{
				Enabled: true,
				ConfigsvrReplSet: &psmdbv1.ReplsetSpec{
					Name:        psmdbv1.ConfigReplSetName,
					ClusterRole: psmdbv1.ClusterRoleConfigSvr,
					Resources:   autoConfigLimits("1", "2Gi"),
					AutoConfig: &psmdbv1.AutoConfigSpec{
						Enabled: true, LoadType: psmdbv1.AutoConfigLoadMostlyReads, MaxMongos: 3,
					},
				},
				Mongos: &psmdbv1.MongosSpec{
					Size:      3,
					Resources: mongosRes,
					AutoConfig: &psmdbv1.AutoConfigSpec{
						Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: mongosConns,
					},
				},
			},
		},
	}
}

func configMapData(t *testing.T, c client.Client, name, key string) (string, bool) {
	t.Helper()
	cm := new(corev1.ConfigMap)
	err := c.Get(t.Context(), types.NamespacedName{Name: name, Namespace: "ns"}, cm)
	if k8serrors.IsNotFound(err) {
		return "", false
	}
	require.NoError(t, err)
	return cm.Data[key], true
}

// applyMongodAutoConfig does what the config map step does for a replset's
// voting members: it works out their configuration and reports the autoConfig
// outcome. It returns the configuration.
func applyMongodAutoConfig(t *testing.T, r *ReconcilePerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	t.Helper()
	m, err := mongodConfigFor(cr, rs, naming.ComponentMongod)
	require.NoError(t, err)
	r.reportMongodAutoConfig(t.Context(), cr, rs, m)
	return m.conf
}

// assertEvents checks that exactly the wanted events were emitted, in order.
func assertEvents(t *testing.T, rec *events.FakeRecorder, want ...string) {
	t.Helper()
	require.Len(t, rec.Events, len(want))
	for _, reason := range want {
		assert.Contains(t, <-rec.Events, " "+reason+" ")
	}
}

func TestAutoConfigMongod(t *testing.T) {
	t.Parallel()

	someWrites := func(conns int) *psmdbv1.AutoConfigSpec {
		return &psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: conns}
	}
	overloaded := &psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadHeavyWrites, Connections: 3000}

	tests := map[string]struct {
		cr         *psmdbv1.PerconaServerMongoDB
		want       string
		wantEvents []string
	}{
		"fits": {
			cr:   autoConfigReplsetCR(autoConfigLimits("2", "8Gi"), someWrites(500)),
			want: "operationProfiling:\n  mode: slowOp\nnet:\n  maxIncomingConnections: 675\n",
		},
		"close to the limit sets the value and warns": {
			cr:         autoConfigReplsetCR(autoConfigLimits("1", "4Gi"), someWrites(800)),
			want:       "operationProfiling:\n  mode: slowOp\nnet:\n  maxIncomingConnections: 1020\n",
			wantEvents: []string{"AutoConfigCloseToLimit"},
		},
		"overloaded still applies the limit and warns": {
			cr:         autoConfigReplsetCR(autoConfigLimits("2", "8Gi"), overloaded),
			want:       "operationProfiling:\n  mode: slowOp\nnet:\n  maxIncomingConnections: 3550\n", // ceil(3000 * 1.15) + 100
			wantEvents: []string{"AutoConfigOverloaded"},
		},
		"other failures are reported as failed": {
			cr:         autoConfigReplsetCR(corev1.ResourceRequirements{}, someWrites(500)),
			want:       "operationProfiling:\n  mode: slowOp\n",
			wantEvents: []string{"AutoConfigFailed"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := buildFakeClient()
			rec := events.NewFakeRecorder(10)
			r.recorder = rec

			got := applyMongodAutoConfig(t, r, tt.cr, tt.cr.Spec.Replsets[0])
			assert.Equal(t, tt.want, got)
			assertEvents(t, rec, tt.wantEvents...)
		})
	}
}

func TestAutoConfigMongos(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		cr         *psmdbv1.PerconaServerMongoDB
		want       string
		wantEvents []string
	}{
		"fits": {
			cr:   autoConfigShardedCR(autoConfigLimits("500m", "576Mi"), 100),
			want: "net:\n  maxIncomingConnections: 215\n",
		},
		"undersized warns and still sets the limit": {
			cr:         autoConfigShardedCR(autoConfigLimits("250m", "256Mi"), 100),
			want:       "net:\n  maxIncomingConnections: 215\n",
			wantEvents: []string{"AutoConfigMongosUndersized"},
		},
		"failure keeps the user configuration and warns": {
			cr:         autoConfigShardedCR(autoConfigLimits("500m", "576Mi"), 0),
			want:       "",
			wantEvents: []string{"AutoConfigFailed"},
		},
		"overloaded still applies the limit and warns": {
			cr:         autoConfigShardedCR(autoConfigLimits("500m", "576Mi"), 1000000),
			want:       "net:\n  maxIncomingConnections: 1150100\n", // ceil(1000000 * 1.15) + 100
			wantEvents: []string{"AutoConfigOverloaded"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := buildFakeClient()
			rec := events.NewFakeRecorder(10)
			r.recorder = rec

			got := r.autoConfigMongos(t.Context(), tt.cr, "")
			assert.Equal(t, tt.want, got)
			assertEvents(t, rec, tt.wantEvents...)
		})
	}
}

// The reconcile steps write the calculated values into the ConfigMaps the
// pods mount.
func TestReconcileConfigMapsWithAutoConfig(t *testing.T) {
	t.Parallel()

	cr := autoConfigShardedCR(autoConfigLimits("500m", "576Mi"), 100)
	r := buildFakeClient()
	r.recorder = events.NewFakeRecorder(10)
	repls := append([]*psmdbv1.ReplsetSpec{cr.Spec.Sharding.ConfigsvrReplSet}, cr.Spec.Replsets...)

	require.NoError(t, r.reconcileMongodConfigMaps(t.Context(), cr, repls))
	require.NoError(t, r.reconcileMongosConfigMaps(t.Context(), cr))

	got, ok := configMapData(t, r.client, naming.MongodCustomConfigName(cr, cr.Spec.Replsets[0]), "mongod.conf")
	require.True(t, ok, "shard config map")
	assert.Equal(t, "net:\n  maxIncomingConnections: 705\n", got) // ceil(500 * 1.15) + 3 * 10 + 100

	got, ok = configMapData(t, r.client, naming.MongodCustomConfigName(cr, cr.Spec.Sharding.ConfigsvrReplSet), "mongod.conf")
	require.True(t, ok, "config server config map")
	assert.Equal(t, "net:\n  maxIncomingConnections: 169\n", got) // ceil(3 * 20 * 1.15) + 100

	got, ok = configMapData(t, r.client, naming.MongosCustomConfigName(cr), "mongos.conf")
	require.True(t, ok, "mongos config map")
	assert.Equal(t, "net:\n  maxIncomingConnections: 215\n", got) // ceil(100 * 1.15) + 100

	// hidden and non-voting members keep their own configuration
	_, ok = configMapData(t, r.client, naming.HiddenConfigMapName(cr, cr.Spec.Replsets[0]), "mongod.conf")
	assert.False(t, ok, "hidden members get no autoConfig config map")
}

// autoConfig wins over the limit already in the config map, also when the
// resources are overloaded.
func TestReconcileConfigMapsAppliesLimitOnOverload(t *testing.T) {
	t.Parallel()

	cr := autoConfigReplsetCR(autoConfigLimits("2", "8Gi"), &psmdbv1.AutoConfigSpec{
		Enabled: true, LoadType: psmdbv1.AutoConfigLoadHeavyWrites, Connections: 3000,
	})
	name := naming.MongodCustomConfigName(cr, cr.Spec.Replsets[0])
	r := buildFakeClient(&corev1.ConfigMap{
		Name: name, Namespace: "ns",
		Data: map[string]string{"mongod.conf": "operationProfiling:\n  mode: slowOp\nnet:\n  maxIncomingConnections: 675\n"},
	})
	r.recorder = events.NewFakeRecorder(10)

	require.NoError(t, r.reconcileMongodConfigMaps(t.Context(), cr, cr.Spec.Replsets))

	got, ok := configMapData(t, r.client, name, "mongod.conf")
	require.True(t, ok)
	assert.Equal(t, "operationProfiling:\n  mode: slowOp\nnet:\n  maxIncomingConnections: 3550\n", got)
}

// A problem that persists across reconciles is reported once, and again only
// after it went away, changed, autoConfig was turned off, or the cluster was
// deleted.
func TestAutoConfigReportsOnce(t *testing.T) {
	t.Parallel()

	overloaded := func(conns int) *psmdbv1.AutoConfigSpec {
		return &psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadHeavyWrites, Connections: conns}
	}
	fits := &psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 500}
	closeToLimit := &psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 800}

	newCluster := func(name string) (*psmdbv1.PerconaServerMongoDB, *psmdbv1.ReplsetSpec) {
		cr := autoConfigReplsetCR(autoConfigLimits("2", "8Gi"), nil)
		cr.Name = name
		return cr, cr.Spec.Replsets[0]
	}
	r := buildFakeClient()
	rec := events.NewFakeRecorder(20)
	r.recorder = rec
	cr, rs := newCluster("poc")
	reconcileWith := func(ac *psmdbv1.AutoConfigSpec, res corev1.ResourceRequirements) {
		t.Helper()
		rs.AutoConfig, rs.Resources = ac, res
		applyMongodAutoConfig(t, r, cr, rs)
	}
	big, small := autoConfigLimits("2", "8Gi"), autoConfigLimits("1", "4Gi")

	t.Log("a persistent overload is reported once")
	reconcileWith(overloaded(3000), big)
	reconcileWith(overloaded(3000), big)
	reconcileWith(overloaded(3000), big)
	assertEvents(t, rec, "AutoConfigOverloaded")

	t.Log("a changed overload is reported again")
	reconcileWith(overloaded(4000), big)
	assertEvents(t, rec, "AutoConfigOverloaded")

	t.Log("it is reported again after it went away")
	reconcileWith(fits, big)
	assertEvents(t, rec)
	reconcileWith(overloaded(3000), big)
	assertEvents(t, rec, "AutoConfigOverloaded")

	t.Log("it is reported again after autoConfig was turned off and on")
	reconcileWith(nil, big)
	assertEvents(t, rec)
	reconcileWith(overloaded(3000), big)
	assertEvents(t, rec, "AutoConfigOverloaded")

	t.Log("another cluster with the same problem is reported too")
	other, otherRS := newCluster("other")
	otherRS.AutoConfig = overloaded(3000)
	applyMongodAutoConfig(t, r, other, otherRS)
	assertEvents(t, rec, "AutoConfigOverloaded")

	t.Log("it is reported again after the cluster was deleted and created again")
	r.forgetAutoConfigReports(types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name})
	reconcileWith(overloaded(3000), big)
	assertEvents(t, rec, "AutoConfigOverloaded")

	t.Log("a persistent failure is reported once")
	reconcileWith(fits, corev1.ResourceRequirements{})
	reconcileWith(fits, corev1.ResourceRequirements{})
	assertEvents(t, rec, "AutoConfigFailed")

	t.Log("close to the limit is reported once")
	reconcileWith(closeToLimit, small)
	reconcileWith(closeToLimit, small)
	assertEvents(t, rec, "AutoConfigCloseToLimit")
}

// CheckNSetDefaults rejects an invalid autoConfig and sets its defaults.
func TestCheckNSetDefaultsAutoConfig(t *testing.T) {
	t.Parallel()

	t.Run("missing connections is rejected", func(t *testing.T) {
		t.Parallel()
		cr, err := readDefaultCR("ac-defaults", "ns")
		require.NoError(t, err)
		cr.Spec.Replsets[0].AutoConfig = &psmdbv1.AutoConfigSpec{Enabled: true}
		err = cr.CheckNSetDefaults(t.Context(), version.PlatformKubernetes)
		require.ErrorContains(t, err, "autoConfig.connections is required")
	})
	t.Run("sharded defaults", func(t *testing.T) {
		t.Parallel()
		cr, err := readDefaultCR("ac-defaults", "ns")
		require.NoError(t, err)
		require.True(t, cr.Spec.Sharding.Enabled)
		cr.Spec.Replsets[0].AutoConfig = &psmdbv1.AutoConfigSpec{Enabled: true, Connections: 100}
		require.NoError(t, cr.CheckNSetDefaults(t.Context(), version.PlatformKubernetes))
		ac := cr.Spec.Replsets[0].AutoConfig
		assert.Equal(t, cr.Spec.Sharding.Mongos.Size, ac.MaxMongos)
		assert.Equal(t, psmdbv1.AutoConfigLoadSomeWrites, ac.LoadType)
	})
	t.Run("default maxMongos follows mongos.size, so scaling mongos changes the shard limit", func(t *testing.T) {
		t.Parallel()
		shardConfig := func(mongosSize int32) string {
			cr, err := readDefaultCR("ac-defaults", "ns")
			require.NoError(t, err)
			cr.Spec.Sharding.Mongos.Size = mongosSize
			cr.Spec.Replsets[0].AutoConfig = &psmdbv1.AutoConfigSpec{Enabled: true, Connections: 100}
			require.NoError(t, cr.CheckNSetDefaults(t.Context(), version.PlatformKubernetes))
			m, err := mongodConfigFor(cr, cr.Spec.Replsets[0], naming.ComponentMongod)
			require.NoError(t, err)
			return m.conf
		}
		assert.Equal(t, "net:\n  maxIncomingConnections: 245\n", shardConfig(3)) // ceil(100 * 1.15) + 3 * 10 + 100
		assert.Equal(t, "net:\n  maxIncomingConnections: 255\n", shardConfig(4))
	})
}

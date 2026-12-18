package autoconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

const crVersion = "1.24.0"

func resources(cpu, mem string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpu),
			corev1.ResourceMemory: resource.MustParse(mem),
		},
	}
}

func TestCalculate(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		req        request
		wantMax    int
		wantErr    error
		close      bool
		overloaded bool
	}{
		"2 cpu 8Gi 500 connections fits": {
			req:     request{cpuMilli: 2000, memoryBytes: 8 << 30, loadType: psmdbv1.AutoConfigLoadSomeWrites, connections: 500},
			wantMax: 675, // ceil(500 * 1.15) + 100
		},
		"load type defaults to someWrites": {
			req:     request{cpuMilli: 2000, memoryBytes: 8 << 30, connections: 500},
			wantMax: 675,
		},
		"idle connections are added": {
			req:     request{cpuMilli: 2000, memoryBytes: 8 << 30, connections: 500, idleConnections: 30},
			wantMax: 705,
		},
		"close to the limit still returns a configuration": {
			req:     request{cpuMilli: 1000, memoryBytes: 4 << 30, loadType: psmdbv1.AutoConfigLoadSomeWrites, connections: 800},
			wantMax: 1020,
			close:   true,
		},
		"overloaded still returns the limit": {
			req:        request{cpuMilli: 1000, memoryBytes: 4 << 30, loadType: psmdbv1.AutoConfigLoadHeavyWrites, connections: 2000},
			wantMax:    2400, // ceil(2000 * 1.15) + 100
			overloaded: true,
		},
		"overloaded adds idle connections": {
			req:        request{cpuMilli: 1000, memoryBytes: 4 << 30, loadType: psmdbv1.AutoConfigLoadHeavyWrites, connections: 2000, idleConnections: 30},
			wantMax:    2430,
			overloaded: true,
		},
		"cpu required": {
			req:     request{memoryBytes: 8 << 30, connections: 500},
			wantErr: errResourcesRequired,
		},
		"memory required": {
			req:     request{cpuMilli: 2000, connections: 500},
			wantErr: errResourcesRequired,
		},
		"connections required": {
			req:     request{cpuMilli: 2000, memoryBytes: 8 << 30},
			wantErr: ErrConnectionsRequired,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res, err := calculate(tt.req)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantMax, res.MaxIncomingConnections)
			assert.Equal(t, tt.close, res.CloseToLimit)
			assert.Equal(t, tt.overloaded, res.Overloaded)
			assert.NotEmpty(t, res.Message)
		})
	}
}

func TestSetMaxIncomingConnections(t *testing.T) {
	t.Parallel()

	got, err := setMaxIncomingConnections("operationProfiling:\n  mode: slowOp\n", 675)
	require.NoError(t, err)
	assert.Equal(t, "operationProfiling:\n  mode: slowOp\nnet:\n  maxIncomingConnections: 675\n", got)

	got, err = setMaxIncomingConnections("net:\n  maxIncomingConnections: 2000\n", 675)
	require.NoError(t, err)
	assert.Equal(t, "net:\n  maxIncomingConnections: 2000\n", got, "user value wins")
}

func TestInjectMongodConfig(t *testing.T) {
	t.Parallel()

	enabled := &psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 500}

	tests := map[string]struct {
		crVersion  string
		rs         psmdbv1.ReplsetSpec
		userConfig string
		want       string
		wantResult bool
		wantErr    error
	}{
		"disabled leaves the configuration alone": {
			rs:         psmdbv1.ReplsetSpec{Resources: resources("2", "8Gi")},
			userConfig: "operationProfiling:\n  mode: slowOp\n",
			want:       "operationProfiling:\n  mode: slowOp\n",
		},
		"older crVersion leaves the configuration alone": {
			crVersion:  "1.23.0",
			rs:         psmdbv1.ReplsetSpec{Resources: resources("2", "8Gi"), AutoConfig: enabled},
			userConfig: "operationProfiling:\n  mode: slowOp\n",
			want:       "operationProfiling:\n  mode: slowOp\n",
		},
		"enabled on an empty configuration": {
			rs:         psmdbv1.ReplsetSpec{Resources: resources("2", "8Gi"), AutoConfig: enabled},
			want:       "net:\n  maxIncomingConnections: 675\n",
			wantResult: true,
		},
		"merged into the user configuration": {
			rs:         psmdbv1.ReplsetSpec{Resources: resources("2", "8Gi"), AutoConfig: enabled},
			userConfig: "net:\n  compression:\n    compressors: zstd\noperationProfiling:\n  mode: slowOp\n",
			want: "net:\n  compression:\n    compressors: zstd\n  maxIncomingConnections: 675\n" +
				"operationProfiling:\n  mode: slowOp\n",
			wantResult: true,
		},
		"user value wins": {
			rs:         psmdbv1.ReplsetSpec{Resources: resources("2", "8Gi"), AutoConfig: enabled},
			userConfig: "net:\n  maxIncomingConnections: 2000\n",
			want:       "net:\n  maxIncomingConnections: 2000\n",
			wantResult: true,
		},
		"requests are used without limits": {
			rs: psmdbv1.ReplsetSpec{AutoConfig: enabled, Resources: corev1.ResourceRequirements{
				Requests: resources("2", "8Gi").Limits,
			}},
			want:       "net:\n  maxIncomingConnections: 675\n",
			wantResult: true,
		},
		"limits win over requests": {
			// sized from the 500m requests this would overload
			rs: psmdbv1.ReplsetSpec{AutoConfig: enabled, Resources: corev1.ResourceRequirements{
				Limits:   resources("2", "8Gi").Limits,
				Requests: resources("500m", "1Gi").Limits,
			}},
			want:       "net:\n  maxIncomingConnections: 675\n",
			wantResult: true,
		},
		"overloaded still applies the limit": {
			rs: psmdbv1.ReplsetSpec{Resources: resources("500m", "1Gi"), AutoConfig: &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadHeavyWrites, Connections: 5000,
			}},
			userConfig: "operationProfiling:\n  mode: slowOp\n",
			want:       "operationProfiling:\n  mode: slowOp\nnet:\n  maxIncomingConnections: 5850\n", // ceil(5000 * 1.15) + 100
			wantResult: true,
		},
		"user value wins over an overload": {
			rs: psmdbv1.ReplsetSpec{Resources: resources("500m", "1Gi"), AutoConfig: &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadHeavyWrites, Connections: 5000,
			}},
			userConfig: "net:\n  maxIncomingConnections: 200\n",
			want:       "net:\n  maxIncomingConnections: 200\n",
			wantResult: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := tt.crVersion
			if v == "" {
				v = crVersion
			}
			cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: v}}
			got, res, err := InjectMongodConfig(tt.userConfig, cr, &tt.rs)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantResult, res != nil)
		})
	}
}

func shardedCR(mongosSize int32) *psmdbv1.PerconaServerMongoDB {
	return &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{
		CRVersion: crVersion,
		Sharding: psmdbv1.Sharding{
			Enabled: true,
			Mongos:  &psmdbv1.MongosSpec{Size: mongosSize},
		},
	}}
}

func cfgReplset(cpu, mem string, ac *psmdbv1.AutoConfigSpec) psmdbv1.ReplsetSpec {
	return psmdbv1.ReplsetSpec{
		Name: psmdbv1.ConfigReplSetName, ClusterRole: psmdbv1.ClusterRoleConfigSvr,
		Resources: resources(cpu, mem), AutoConfig: ac,
	}
}

func TestInjectMongodConfigSharded(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		rs             psmdbv1.ReplsetSpec
		want           string
		wantOverloaded bool
		wantErr        error
	}{
		"shard adds the pools of maxMongos mongos": {
			rs: psmdbv1.ReplsetSpec{Name: "rs0", Resources: resources("2", "8Gi"), AutoConfig: &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 500, MaxMongos: 3,
			}},
			want: "net:\n  maxIncomingConnections: 705\n", // ceil(500 * 1.15) + 3 * 10 + 100
		},
		"config server derives connections from maxMongos": {
			rs: cfgReplset("1", "2Gi", &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadMostlyReads, MaxMongos: 3,
			}),
			want: "net:\n  maxIncomingConnections: 169\n", // ceil(3 * 20 * 1.15) + 100
		},
		"config server keeps explicit connections": {
			rs: cfgReplset("1", "2Gi", &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadMostlyReads, Connections: 100, MaxMongos: 3,
			}),
			want: "net:\n  maxIncomingConnections: 215\n",
		},
		"config server fits with mostlyReads": {
			rs: cfgReplset("500m", "2Gi", &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadMostlyReads, MaxMongos: 30,
			}),
			want: "net:\n  maxIncomingConnections: 790\n", // ceil(30 * 20 * 1.15) + 100
		},
		"config server overloaded with someWrites still gets the limit": {
			rs: cfgReplset("500m", "2Gi", &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, MaxMongos: 30,
			}),
			want:           "net:\n  maxIncomingConnections: 790\n",
			wantOverloaded: true,
		},
		"config server without connections or maxMongos": {
			rs:      cfgReplset("1", "2Gi", &psmdbv1.AutoConfigSpec{Enabled: true}),
			wantErr: ErrConnectionsRequired,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, res, err := InjectMongodConfig("", shardedCR(3), &tt.rs)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantOverloaded, res.Overloaded)
		})
	}
}

// With an explicit maxMongos, scaling mongos up to it changes neither the
// shard, the config server nor the mongos configuration, so no pod restarts.
// With maxMongos unset it follows mongos.size; see
// TestCheckNSetDefaultsAutoConfig in the controller package.
func TestExplicitMaxMongosKeepsTheConfigurationWhenMongosScales(t *testing.T) {
	t.Parallel()

	shard := psmdbv1.ReplsetSpec{Name: "rs0", Resources: resources("2", "8Gi"), AutoConfig: &psmdbv1.AutoConfigSpec{
		Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 500, MaxMongos: 10,
	}}
	cfg := cfgReplset("1", "2Gi", &psmdbv1.AutoConfigSpec{
		Enabled: true, LoadType: psmdbv1.AutoConfigLoadMostlyReads, MaxMongos: 10,
	})
	mongos := &psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 100}

	render := func(size int32) []string {
		cr := shardedCR(size)
		cr.Spec.Sharding.Mongos.Resources = resources("500m", "576Mi")
		cr.Spec.Sharding.Mongos.AutoConfig = mongos
		var out []string
		for _, rs := range []psmdbv1.ReplsetSpec{shard, cfg} {
			conf, _, err := InjectMongodConfig("", cr, &rs)
			require.NoError(t, err)
			out = append(out, conf)
		}
		conf, _, err := InjectMongosConfig("", cr)
		require.NoError(t, err)
		return append(out, conf)
	}
	assert.Equal(t, render(3), render(4))
}

func TestInjectMongosConfig(t *testing.T) {
	t.Parallel()

	mongosCR := func(res corev1.ResourceRequirements, ac *psmdbv1.AutoConfigSpec) *psmdbv1.PerconaServerMongoDB {
		cr := shardedCR(3)
		cr.Spec.Sharding.Mongos.Resources = res
		cr.Spec.Sharding.Mongos.AutoConfig = ac
		return cr
	}
	enabled := &psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 100}

	tests := map[string]struct {
		cr             *psmdbv1.PerconaServerMongoDB
		userConfig     string
		want           string
		wantUndersize  bool
		wantOverloaded bool
		wantErr        error
	}{
		"disabled": {
			cr:         mongosCR(resources("500m", "576Mi"), nil),
			userConfig: "setParameter:\n  cursorTimeoutMillis: 60000\n",
			want:       "setParameter:\n  cursorTimeoutMillis: 60000\n",
		},
		"connections are per mongos": {
			cr:   mongosCR(resources("500m", "576Mi"), enabled),
			want: "net:\n  maxIncomingConnections: 215\n", // ceil(100 * 1.15) + 100
		},
		"undersized mongos still gets the limit": {
			cr:            mongosCR(resources("250m", "256Mi"), enabled),
			want:          "net:\n  maxIncomingConnections: 215\n",
			wantUndersize: true,
		},
		"only cpu short warns": {
			cr:            mongosCR(resources("250m", "1Gi"), enabled),
			want:          "net:\n  maxIncomingConnections: 215\n",
			wantUndersize: true,
		},
		"only memory short warns": {
			cr:            mongosCR(resources("1", "256Mi"), enabled),
			want:          "net:\n  maxIncomingConnections: 215\n",
			wantUndersize: true,
		},
		"limits at the recommendation do not warn": {
			cr: mongosCR(corev1.ResourceRequirements{
				Limits:   resources("500m", "576Mi").Limits,
				Requests: resources("250m", "256Mi").Limits,
			}, enabled),
			want: "net:\n  maxIncomingConnections: 215\n",
		},
		"overloaded mongos still gets the limit": {
			cr: mongosCR(resources("500m", "576Mi"), &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadHeavyWrites, Connections: 1000000,
			}),
			want:           "net:\n  maxIncomingConnections: 1150100\n", // ceil(1000000 * 1.15) + 100
			wantOverloaded: true,
		},
		"no connections": {
			cr:      mongosCR(resources("500m", "576Mi"), &psmdbv1.AutoConfigSpec{Enabled: true}),
			wantErr: ErrConnectionsRequired,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, res, err := InjectMongosConfig(tt.userConfig, tt.cr)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			if tt.cr.Spec.Sharding.Mongos.AutoConfig.IsEnabled() {
				require.NotNil(t, res)
				assert.Equal(t, tt.wantUndersize, res.Undersized != "", res.Undersized)
				assert.Equal(t, tt.wantOverloaded, res.Overloaded)
			}
		})
	}
}

func TestCalculateMongosIgnoresTheShard(t *testing.T) {
	t.Parallel()

	// 3000 connections fit one mongos; the calculator's shard check must not
	// report an overload.
	res, err := calculateMongos(3000, psmdbv1.AutoConfigLoadHeavyWrites)
	require.NoError(t, err)
	assert.Equal(t, 3550, res.MaxIncomingConnections) // ceil(3000 * 1.15) + 100
}

// A configuration autoConfig cannot merge into is returned unchanged with an
// error, so the config map keeps the user's configuration.
func TestInjectMongodConfigKeepsUnmergeableConfig(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"net is not a map": "net: 27017\n",
		"invalid YAML":     "net:\n  - port\n   bad: [\n",
	}
	for name, userConfig := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: crVersion}}
			rs := &psmdbv1.ReplsetSpec{Resources: resources("2", "8Gi"), AutoConfig: &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 500,
			}}
			got, res, err := InjectMongodConfig(userConfig, cr, rs)
			require.Error(t, err)
			assert.Nil(t, res)
			assert.Equal(t, userConfig, got)
		})
	}
}

func TestInjectMongosConfigKeepsUnmergeableConfig(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"net is not a map": "net: 27017\n",
		"invalid YAML":     "net:\n  - port\n   bad: [\n",
	}
	for name, userConfig := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cr := shardedCR(3)
			cr.Spec.Sharding.Mongos.Resources = resources("500m", "576Mi")
			cr.Spec.Sharding.Mongos.AutoConfig = &psmdbv1.AutoConfigSpec{
				Enabled: true, LoadType: psmdbv1.AutoConfigLoadSomeWrites, Connections: 100,
			}
			got, res, err := InjectMongosConfig(userConfig, cr)
			require.Error(t, err)
			assert.Nil(t, res)
			assert.Equal(t, userConfig, got)
		})
	}
}

// limitFor copies the calculator's limit formula for the overload path, where
// the calculator returns no configuration. It must give what the calculator
// returns when the resources fit.
func TestLimitForMatchesTheCalculator(t *testing.T) {
	t.Parallel()

	for _, conns := range []int{1, 50, 333, 500, 1999, 10000} {
		res, err := calculate(request{cpuMilli: 512000, memoryBytes: 1 << 40, connections: conns})
		require.NoError(t, err)
		require.False(t, res.Overloaded, "connections %d", conns)
		assert.Equal(t, res.MaxIncomingConnections, limitFor(conns), "connections %d", conns)

		mongos, err := calculateMongos(conns, psmdbv1.AutoConfigLoadSomeWrites)
		require.NoError(t, err)
		require.False(t, mongos.Overloaded, "connections %d", conns)
		assert.Equal(t, mongos.MaxIncomingConnections, limitFor(conns), "mongos connections %d", conns)
	}
}

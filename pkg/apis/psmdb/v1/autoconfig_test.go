package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func autoConfigResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("4Gi"),
	}}
}

func autoConfigCR(crVersion string) *PerconaServerMongoDB {
	return &PerconaServerMongoDB{Spec: PerconaServerMongoDBSpec{
		CRVersion: crVersion,
		Replsets: []*ReplsetSpec{{
			Name:       "rs0",
			Resources:  autoConfigResources(),
			AutoConfig: &AutoConfigSpec{Enabled: true, Connections: 300},
		}},
	}}
}

func shardedAutoConfigCR() *PerconaServerMongoDB {
	cr := autoConfigCR("1.24.0")
	cr.Spec.Sharding = Sharding{
		Enabled: true,
		ConfigsvrReplSet: &ReplsetSpec{
			Name: ConfigReplSetName, ClusterRole: ClusterRoleConfigSvr,
			Resources:  autoConfigResources(),
			AutoConfig: &AutoConfigSpec{Enabled: true},
		},
		Mongos: &MongosSpec{
			Size:       3,
			Resources:  autoConfigResources(),
			AutoConfig: &AutoConfigSpec{Enabled: true, Connections: 100},
		},
	}
	return cr
}

func TestAutoConfigEnabled(t *testing.T) {
	t.Parallel()

	spec := &AutoConfigSpec{Enabled: true}
	assert.True(t, autoConfigCR("1.24.0").AutoConfigEnabled(spec))
	assert.False(t, autoConfigCR("1.23.0").AutoConfigEnabled(spec), "gated by crVersion")
	assert.False(t, autoConfigCR("1.24.0").AutoConfigEnabled(nil))
	assert.False(t, autoConfigCR("1.24.0").AutoConfigEnabled(&AutoConfigSpec{}))
}

func TestValidateAutoConfig(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		cr      func() *PerconaServerMongoDB
		wantErr string
		check   func(t *testing.T, cr *PerconaServerMongoDB)
	}{
		"replset defaults the load type": {
			cr: func() *PerconaServerMongoDB { return autoConfigCR("1.24.0") },
			check: func(t *testing.T, cr *PerconaServerMongoDB) {
				assert.Equal(t, AutoConfigLoadSomeWrites, cr.Spec.Replsets[0].AutoConfig.LoadType)
			},
		},
		"older crVersion is not validated": {
			cr: func() *PerconaServerMongoDB {
				cr := autoConfigCR("1.23.0")
				cr.Spec.Replsets[0].AutoConfig.Connections = 0
				return cr
			},
		},
		"replset needs connections": {
			cr: func() *PerconaServerMongoDB {
				cr := autoConfigCR("1.24.0")
				cr.Spec.Replsets[0].AutoConfig.Connections = 0
				return cr
			},
			wantErr: "replset rs0: autoConfig.connections is required",
		},
		"replset needs cpu": {
			cr: func() *PerconaServerMongoDB {
				cr := autoConfigCR("1.24.0")
				delete(cr.Spec.Replsets[0].Resources.Limits, corev1.ResourceCPU)
				return cr
			},
			wantErr: "replset rs0: autoConfig needs CPU and memory limits or requests",
		},
		"replset needs memory": {
			cr: func() *PerconaServerMongoDB {
				cr := autoConfigCR("1.24.0")
				delete(cr.Spec.Replsets[0].Resources.Limits, corev1.ResourceMemory)
				return cr
			},
			wantErr: "replset rs0: autoConfig needs CPU and memory limits or requests",
		},
		"requests are enough": {
			cr: func() *PerconaServerMongoDB {
				cr := autoConfigCR("1.24.0")
				res := cr.Spec.Replsets[0].Resources
				cr.Spec.Replsets[0].Resources = corev1.ResourceRequirements{Requests: res.Limits}
				return cr
			},
		},
		"sharded defaults maxMongos and the config server load type": {
			cr: shardedAutoConfigCR,
			check: func(t *testing.T, cr *PerconaServerMongoDB) {
				assert.Equal(t, int32(3), cr.Spec.Replsets[0].AutoConfig.MaxMongos)
				cfg := cr.Spec.Sharding.ConfigsvrReplSet.AutoConfig
				assert.Equal(t, int32(3), cfg.MaxMongos)
				assert.Equal(t, AutoConfigLoadMostlyReads, cfg.LoadType)
				assert.Equal(t, AutoConfigLoadSomeWrites, cr.Spec.Sharding.Mongos.AutoConfig.LoadType)
			},
		},
		"explicit maxMongos is kept": {
			cr: func() *PerconaServerMongoDB {
				cr := shardedAutoConfigCR()
				cr.Spec.Replsets[0].AutoConfig.MaxMongos = 10
				return cr
			},
			check: func(t *testing.T, cr *PerconaServerMongoDB) {
				assert.Equal(t, int32(10), cr.Spec.Replsets[0].AutoConfig.MaxMongos)
			},
		},
		"config server without connections or mongos": {
			cr: func() *PerconaServerMongoDB {
				cr := shardedAutoConfigCR()
				cr.Spec.Sharding.Mongos.Size = 0
				cr.Spec.Sharding.Mongos.AutoConfig = nil
				return cr
			},
			wantErr: "replset cfg: autoConfig.connections or autoConfig.maxMongos is required",
		},
		"mongos needs resources": {
			cr: func() *PerconaServerMongoDB {
				cr := shardedAutoConfigCR()
				cr.Spec.Sharding.Mongos.Resources = corev1.ResourceRequirements{}
				return cr
			},
			wantErr: "mongos: autoConfig needs CPU and memory limits or requests",
		},
		"VPA in Auto mode is rejected": {
			cr: func() *PerconaServerMongoDB {
				cr := autoConfigCR("1.24.0")
				cr.Spec.VPA = &VPASpec{Enabled: true, UpdateMode: VPAUpdateModeAuto}
				return cr
			},
			wantErr: "autoConfig cannot be used with spec.vpa.updateMode Auto",
		},
		"VPA in Auto mode is rejected when only mongos has autoConfig": {
			cr: func() *PerconaServerMongoDB {
				cr := shardedAutoConfigCR()
				cr.Spec.Replsets[0].AutoConfig = nil
				cr.Spec.Sharding.ConfigsvrReplSet.AutoConfig = nil
				cr.Spec.VPA = &VPASpec{Enabled: true, UpdateMode: VPAUpdateModeAuto}
				return cr
			},
			wantErr: "autoConfig cannot be used with spec.vpa.updateMode Auto",
		},
		"VPA in Off mode is allowed": {
			cr: func() *PerconaServerMongoDB {
				cr := autoConfigCR("1.24.0")
				cr.Spec.VPA = &VPASpec{Enabled: true, UpdateMode: VPAUpdateModeOff}
				return cr
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cr := tt.cr()
			err := cr.validateAutoConfig()
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.check != nil {
				tt.check(t, cr)
			}
		})
	}
}

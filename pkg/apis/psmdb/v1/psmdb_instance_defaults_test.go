package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// testCR is the cluster an instance is defaulted against. crVersion and the
// TLS mode are parameters because the probe defaulting InstanceSpec.SetDefaults
// delegates to reads both.
func testCR(crVersion string, tlsMode TLSMode) *PerconaServerMongoDB {
	return &PerconaServerMongoDB{
		Name: "cluster1", Namespace: "psmdb",
		Spec: PerconaServerMongoDBSpec{
			CRVersion: crVersion,
			TLS:       &TLSSpec{Mode: tlsMode},
		},
	}
}

const currentCRVersion = "1.24.0"

// defaultedReplset is a replica set carrying a distinctive, non-default value
// for every field an instance can inherit, so an inherited value is
// distinguishable from a freshly defaulted one.
//
// The probes are written out rather than produced by the defaulting helpers:
// what these tests need is a value defaulting would never choose, so that
// inheritance is provable.
func defaultedReplset(t *testing.T) *ReplsetSpec {
	t.Helper()

	rs := &ReplsetSpec{
		Name:               "rs0",
		ServiceAccountName: "rs-sa",
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
		},
		PodDisruptionBudget: &PodDisruptionBudgetSpec{
			MinAvailable: new(intstr.FromInt(2)),
		},
		TerminationGracePeriodSeconds: new(int64(120)),
		Annotations:                   map[string]string{"rs": "yes"},
		Env:                           []corev1.EnvVar{{Name: "FROM_RS", Value: "1"}},
		EnvFrom:                       []corev1.EnvFromSource{{Prefix: "rs_"}},
		PodSecurityContext:            &corev1.PodSecurityContext{RunAsUser: new(int64(1001))},
		ContainerSecurityContext:      &corev1.SecurityContext{RunAsNonRoot: new(true)},
	}

	// 99 and 98 are values no defaulting path produces, so seeing one on an
	// instance proves inheritance rather than a coincidental default.
	rs.LivenessProbe = &LivenessProbeExtended{
		PeriodSeconds:       99,
		Exec:                &corev1.ExecAction{Command: []string{"/rs/liveness"}},
		StartupDelaySeconds: 7200,
	}
	rs.ReadinessProbe = &corev1.Probe{
		PeriodSeconds: 98,
		Exec:          &corev1.ExecAction{Command: []string{"/rs/readiness"}},
	}

	return rs
}

func TestInstanceSetDefaultsInherits(t *testing.T) {
	cr := testCR(currentCRVersion, TLSModeDisabled)
	rs := defaultedReplset(t)

	inst := &InstanceSpec{Name: "hot", Replicas: 3, VolumeSpec: testVol("1Gi")}
	require.NoError(t, inst.SetDefaults(cr, rs))

	assert.Equal(t, "rs-sa", inst.ServiceAccountName)
	assert.Equal(t, rs.Env, inst.Env)
	assert.Equal(t, rs.EnvFrom, inst.EnvFrom)
	assert.Equal(t, rs.PodSecurityContext, inst.PodSecurityContext)
	assert.Equal(t, rs.ContainerSecurityContext, inst.ContainerSecurityContext)
	assert.Equal(t, int32(99), inst.LivenessProbe.PeriodSeconds,
		"the replica set's probe is inherited whole, not re-defaulted")
	assert.Equal(t, int32(98), inst.ReadinessProbe.PeriodSeconds)

	t.Run("inherited values are copies", func(t *testing.T) {
		// The instance is reconciled into its own StatefulSet. Sharing backing
		// memory with the replica set would let one group's rollout mutate
		// another's desired spec.
		inst.LivenessProbe.PeriodSeconds = 1
		inst.ReadinessProbe.PeriodSeconds = 2
		inst.PodSecurityContext.RunAsUser = new(int64(2002))
		inst.Env[0].Value = "mutated"

		assert.Equal(t, int32(99), rs.LivenessProbe.PeriodSeconds)
		assert.Equal(t, int32(98), rs.ReadinessProbe.PeriodSeconds)
		assert.Equal(t, int64(1001), *rs.PodSecurityContext.RunAsUser)
		assert.Equal(t, "1", rs.Env[0].Value)
	})
}

func TestInstanceSetDefaultsKeepsDeclaredValues(t *testing.T) {
	cr := testCR(currentCRVersion, TLSModeDisabled)
	rs := defaultedReplset(t)

	inst := &InstanceSpec{
		Name: "hot", Replicas: 3, VolumeSpec: testVol("1Gi"),
		ServiceAccountName: "hot-sa",
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
		},
		TerminationGracePeriodSeconds: new(int64(90)),
		Env:                           []corev1.EnvVar{{Name: "FROM_INSTANCE", Value: "1"}},
		EnvFrom:                       []corev1.EnvFromSource{{Prefix: "inst_"}},
		PodSecurityContext:            &corev1.PodSecurityContext{RunAsUser: new(int64(2002))},
		ContainerSecurityContext:      &corev1.SecurityContext{RunAsNonRoot: new(false)},
		LivenessProbe:                 &LivenessProbeExtended{TimeoutSeconds: 42},
		ReadinessProbe:                &corev1.Probe{TimeoutSeconds: 41},
	}
	require.NoError(t, inst.SetDefaults(cr, rs))

	assert.Equal(t, "hot-sa", inst.ServiceAccountName)
	assert.Equal(t, "4", inst.Resources.Requests.Cpu().String())
	assert.Equal(t, int64(90), *inst.TerminationGracePeriodSeconds)
	assert.Equal(t, "FROM_INSTANCE", inst.Env[0].Name)
	assert.Len(t, inst.Env, 1, "the replica set's env is not appended")
	assert.Equal(t, "inst_", inst.EnvFrom[0].Prefix)
	assert.Equal(t, int64(2002), *inst.PodSecurityContext.RunAsUser)
	assert.False(t, *inst.ContainerSecurityContext.RunAsNonRoot)

	// A declared probe goes through the defaulting helper rather than being
	// inherited, so the user's value survives and the rest is filled in.
	assert.Equal(t, int32(42), inst.LivenessProbe.TimeoutSeconds)
	assert.Equal(t, int32(60), inst.LivenessProbe.InitialDelaySeconds,
		"the untouched fields of a declared probe are defaulted, not left at zero")
	require.NotNil(t, inst.LivenessProbe.Exec)

	assert.Equal(t, int32(41), inst.ReadinessProbe.TimeoutSeconds)
	assert.Equal(t, int32(10), inst.ReadinessProbe.InitialDelaySeconds)
	require.NotNil(t, inst.ReadinessProbe.Exec)
}
func TestInstanceSetDefaultsNormalizesVolumeSpec(t *testing.T) {
	cr := testCR(currentCRVersion, TLSModeDisabled)
	rs := defaultedReplset(t)

	t.Run("access modes are filled in", func(t *testing.T) {
		inst := &InstanceSpec{Name: "hot", Replicas: 1, VolumeSpec: testVol("1Gi")}
		require.NoError(t, inst.SetDefaults(cr, rs))

		assert.Equal(t,
			[]corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			inst.VolumeSpec.PersistentVolumeClaim.AccessModes)
	})

	t.Run("an arbiter needs no volume", func(t *testing.T) {
		inst := &InstanceSpec{
			Name: "arb", Replicas: 1,
			RSConfig: &MemberConfigSpec{ArbiterOnly: new(true), Votes: new(int32(1))},
		}
		require.NoError(t, inst.SetDefaults(cr, rs))
		assert.Nil(t, inst.VolumeSpec)
	})

	t.Run("a volume without a storage request is rejected", func(t *testing.T) {
		inst := &InstanceSpec{
			Name: "hot", Replicas: 1,
			VolumeSpec: &VolumeSpec{PersistentVolumeClaim: PVCSpec{
				PersistentVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{},
			}},
		}
		err := inst.SetDefaults(cr, rs)
		require.EqualError(t, err, "spec.replsets[rs0].instances[hot].volumeSpec: volume.resources.storage can't be empty")
	})
}

func TestInstanceSetDefaultsValidatesName(t *testing.T) {
	cr := testCR(currentCRVersion, TLSModeDisabled)
	rs := defaultedReplset(t)

	tests := map[string]struct {
		name    string
		wantErr string
	}{
		"a lowercase label is fine":   {name: "hot"},
		"digits and dashes are fine":  {name: "hot-2"},
		"uppercase is rejected":       {name: "Hot", wantErr: "spec.replsets[rs0].instances[Hot].name: a lowercase RFC 1123 label must consist of"},
		"a trailing dash is rejected": {name: "hot-", wantErr: "spec.replsets[rs0].instances[hot-].name: a lowercase RFC 1123 label must consist of"},
		"underscores are rejected":    {name: "hot_1", wantErr: "spec.replsets[rs0].instances[hot_1].name: a lowercase RFC 1123 label must consist of"},
		"an empty name is rejected":   {name: "", wantErr: "spec.replsets[rs0].instances[].name: a lowercase RFC 1123 label must consist of"},
		"nonVoting is exempt": {
			name: ReservedGroupNonVoting,
		},
		"mongod is exempt":  {name: ReservedGroupMongod},
		"hidden is exempt":  {name: ReservedGroupHidden},
		"arbiter is exempt": {name: ReservedGroupArbiter},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			inst := &InstanceSpec{Name: tt.name, Replicas: 1, VolumeSpec: testVol("1Gi")}
			err := inst.SetDefaults(cr, rs)

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestInstanceSetDefaultsRejectsShortGracePeriod(t *testing.T) {
	cr := testCR(currentCRVersion, TLSModeDisabled)
	rs := defaultedReplset(t)

	inst := &InstanceSpec{
		Name: "hot", Replicas: 1, VolumeSpec: testVol("1Gi"),
		TerminationGracePeriodSeconds: new(int64(5)),
	}

	err := inst.SetDefaults(cr, rs)
	require.EqualError(t, err, "spec.replsets[rs0].instances[hot]: reconcile multiAZ options: "+
		"terminationGracePeriodSeconds must be at least 30 seconds for safe configuration. "+
		"Set spec.unsafeFlags.terminationGracePeriod to true to disable this check")

	t.Run("unsafeFlags waives it", func(t *testing.T) {
		cr := testCR(currentCRVersion, TLSModeDisabled)
		cr.Spec.Unsafe.TerminationGracePeriod = true

		inst := &InstanceSpec{
			Name: "hot", Replicas: 1, VolumeSpec: testVol("1Gi"),
			TerminationGracePeriodSeconds: new(int64(5)),
		}
		require.NoError(t, inst.SetDefaults(cr, rs))
		assert.Equal(t, int64(5), *inst.TerminationGracePeriodSeconds)
	})
}

func testVol(size string) *VolumeSpec {
	return &VolumeSpec{PersistentVolumeClaim: PVCSpec{
		PersistentVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
			},
		},
	}}
}

func TestInstanceSetDefaultsInheritsVPA(t *testing.T) {
	cr := testCR(currentCRVersion, TLSModeDisabled)
	rs := defaultedReplset(t)
	rs.VPA = &ComponentVPASpec{MaxAllowed: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")}}

	t.Run("data-bearing instance inherits a copy", func(t *testing.T) {
		inst := &InstanceSpec{Name: "hot", Replicas: 3, VolumeSpec: testVol("1Gi")}
		require.NoError(t, inst.SetDefaults(cr, rs))

		require.NotNil(t, inst.VPA)
		assert.Equal(t, "8Gi", inst.VPA.MaxAllowed.Memory().String())

		inst.VPA.MaxAllowed[corev1.ResourceMemory] = resource.MustParse("1Gi")
		assert.Equal(t, "8Gi", rs.VPA.MaxAllowed.Memory().String(), "the replica set's vpa must not be shared")
	})

	t.Run("declared vpa wins whole", func(t *testing.T) {
		inst := &InstanceSpec{Name: "hot", Replicas: 3, VolumeSpec: testVol("1Gi"),
			VPA: &ComponentVPASpec{ObjectName: "hot-vpa"}}
		require.NoError(t, inst.SetDefaults(cr, rs))

		assert.Equal(t, "hot-vpa", inst.VPA.ObjectName)
		assert.Empty(t, inst.VPA.MaxAllowed, "fields are not merged from the replica set")
	})

	t.Run("arbiters inherit nothing", func(t *testing.T) {
		explicit := &InstanceSpec{Name: "arb", Replicas: 1, RSConfig: &MemberConfigSpec{ArbiterOnly: new(true)}}
		require.NoError(t, explicit.SetDefaults(cr, rs))
		assert.Nil(t, explicit.VPA)

		reserved := &InstanceSpec{Name: ReservedGroupArbiter, Replicas: 1}
		require.NoError(t, reserved.SetDefaults(cr, rs))
		assert.Nil(t, reserved.VPA, "a reserved arbiter without rsConfig is an arbiter")
	})
}

func TestInstanceSetDefaultsStartupProbe(t *testing.T) {
	cr := testCR(currentCRVersion, TLSModeDisabled)
	rs := defaultedReplset(t)
	rs.StartupProbe = &corev1.Probe{PeriodSeconds: 97, FailureThreshold: 30}

	t.Run("inherits a copy of the replica set's probe", func(t *testing.T) {
		inst := &InstanceSpec{Name: "hot", Replicas: 3, VolumeSpec: testVol("1Gi")}
		require.NoError(t, inst.SetDefaults(cr, rs))

		require.NotNil(t, inst.StartupProbe)
		assert.Equal(t, int32(97), inst.StartupProbe.PeriodSeconds)

		inst.StartupProbe.PeriodSeconds = 1
		assert.Equal(t, int32(97), rs.StartupProbe.PeriodSeconds, "the replica set's probe must not be shared")
	})

	t.Run("a declared probe wins whole and is defaulted, not merged", func(t *testing.T) {
		inst := &InstanceSpec{Name: "hot", Replicas: 3, VolumeSpec: testVol("1Gi"),
			StartupProbe: &corev1.Probe{FailureThreshold: 5}}
		require.NoError(t, inst.SetDefaults(cr, rs))

		assert.Equal(t, int32(5), inst.StartupProbe.FailureThreshold)
		assert.Equal(t, defaultStartupProbe(cr).PeriodSeconds, inst.StartupProbe.PeriodSeconds,
			"unset fields come from the operator defaults, as with liveness and readiness")
		require.NotNil(t, inst.StartupProbe.Exec)
	})

	t.Run("arbiters keep the probe", func(t *testing.T) {
		arb := &InstanceSpec{Name: "arb", Replicas: 1, RSConfig: &MemberConfigSpec{ArbiterOnly: new(true)}}
		require.NoError(t, arb.SetDefaults(cr, rs))
		require.NotNil(t, arb.StartupProbe)
		assert.Equal(t, int32(97), arb.StartupProbe.PeriodSeconds)
	})

	t.Run("not set before 1.24.0", func(t *testing.T) {
		inst := &InstanceSpec{Name: "hot", Replicas: 3, VolumeSpec: testVol("1Gi")}
		require.NoError(t, inst.SetDefaults(testCR("1.23.0", TLSModeDisabled), rs))
		assert.Nil(t, inst.StartupProbe)
	})
}

func testStorage(size string) *StorageSpec {
	return &StorageSpec{PersistentVolumeClaim: &testVol(size).PersistentVolumeClaim}
}

func storageSize(s *StorageSpec) string {
	q := s.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
	return q.String()
}

func TestInstanceSetDefaultsInheritsLogAndJournalStorage(t *testing.T) {
	cr := testCR(currentCRVersion, TLSModeDisabled)
	cr.Spec.LogCollector = &LogCollectorSpec{Enabled: true}
	rs := defaultedReplset(t)
	rs.LogStorage = testStorage("2Gi")
	rs.JournalStorage = testStorage("1Gi")

	t.Run("a data-bearing instance inherits copies", func(t *testing.T) {
		inst := &InstanceSpec{Name: "hot", Replicas: 3, VolumeSpec: testVol("10Gi")}
		require.NoError(t, inst.SetDefaults(cr, rs))

		require.NotNil(t, inst.LogStorage)
		require.NotNil(t, inst.JournalStorage)
		assert.Equal(t, "2Gi", storageSize(inst.LogStorage))
		assert.Equal(t, "1Gi", storageSize(inst.JournalStorage))
		assert.NotSame(t, rs.LogStorage, inst.LogStorage)
		assert.Equal(t, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			inst.LogStorage.PersistentVolumeClaim.AccessModes, "access modes are defaulted")
	})

	t.Run("a declared value wins whole", func(t *testing.T) {
		inst := &InstanceSpec{Name: "hot", Replicas: 3, VolumeSpec: testVol("10Gi"), LogStorage: testStorage("5Gi")}
		require.NoError(t, inst.SetDefaults(cr, rs))
		assert.Equal(t, "5Gi", storageSize(inst.LogStorage))
		assert.Equal(t, "1Gi", storageSize(inst.JournalStorage), "the other field is still inherited")
	})

	t.Run("arbiters inherit nothing", func(t *testing.T) {
		explicit := &InstanceSpec{Name: "arb", Replicas: 1, RSConfig: &MemberConfigSpec{ArbiterOnly: new(true)}}
		require.NoError(t, explicit.SetDefaults(cr, rs))
		assert.Nil(t, explicit.LogStorage)
		assert.Nil(t, explicit.JournalStorage)

		reserved := &InstanceSpec{Name: ReservedGroupArbiter, Replicas: 1}
		require.NoError(t, reserved.SetDefaults(cr, rs))
		assert.Nil(t, reserved.LogStorage)
		assert.Nil(t, reserved.JournalStorage)
	})
}

func TestValidateInstanceStorage(t *testing.T) {
	emptyDir := &VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}}

	tests := map[string]struct {
		mutate  func(cr *PerconaServerMongoDB, rs *ReplsetSpec)
		wantErr string
	}{
		"inherited log and journal storage": {
			mutate: func(_ *PerconaServerMongoDB, rs *ReplsetSpec) {
				rs.LogStorage = testStorage("2Gi")
				rs.JournalStorage = testStorage("1Gi")
			},
		},
		"journal on an instance without a data PVC": {
			mutate: func(_ *PerconaServerMongoDB, rs *ReplsetSpec) {
				rs.JournalStorage = testStorage("1Gi")
				rs.Instances[1].VolumeSpec = emptyDir
			},
			wantErr: "instances[cold].journalStorage: " + errJournalNoDataPVC.Error(),
		},
		"replset log storage without the log collector": {
			mutate: func(cr *PerconaServerMongoDB, rs *ReplsetSpec) {
				cr.Spec.LogCollector.Enabled = false
				rs.LogStorage = testStorage("2Gi")
			},
			wantErr: "logStorage: " + errLogNoCollector.Error(),
		},
		"storage declared on an arbiter": {
			mutate: func(_ *PerconaServerMongoDB, rs *ReplsetSpec) {
				rs.Instances[2].LogStorage = testStorage("2Gi")
			},
			wantErr: "instances[arb].journalStorage/logStorage: arbiter groups hold no data",
		},
		"nonvoting storage is not used in instance mode": {
			mutate: func(_ *PerconaServerMongoDB, rs *ReplsetSpec) {
				rs.NonVoting.LogStorage = testStorage("2Gi")
			},
			wantErr: "nonvoting and hidden journalStorage/logStorage are not used with instances[]: declare them on the instance",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := testCR(currentCRVersion, TLSModeDisabled)
			cr.Spec.LogCollector = &LogCollectorSpec{Enabled: true}
			rs := defaultedReplset(t)
			rs.Instances = []InstanceSpec{
				{Name: "hot", Replicas: 3, VolumeSpec: testVol("10Gi")},
				{Name: "cold", Replicas: 1, VolumeSpec: testVol("10Gi")},
				{Name: "arb", Replicas: 1, RSConfig: &MemberConfigSpec{ArbiterOnly: new(true)}},
			}
			tt.mutate(cr, rs)
			for i := range rs.Instances {
				require.NoError(t, rs.Instances[i].SetDefaults(cr, rs))
			}

			err := cr.validateStorage(rs)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

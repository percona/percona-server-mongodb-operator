package v1

import (
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
)

// AutoConfigLoadType is the workload profile the calculator sizes for.
type AutoConfigLoadType string

const (
	// AutoConfigLoadMostlyReads is a read-dominated workload (~95% reads).
	AutoConfigLoadMostlyReads AutoConfigLoadType = "mostlyReads"
	// AutoConfigLoadSomeWrites is a mixed workload with moderate writes (~80% reads).
	AutoConfigLoadSomeWrites AutoConfigLoadType = "someWrites"
	// AutoConfigLoadEqualReadsWrites is a balanced workload (~50% reads).
	AutoConfigLoadEqualReadsWrites AutoConfigLoadType = "equalReadsWrites"
	// AutoConfigLoadHeavyWrites is a write-dominated workload.
	AutoConfigLoadHeavyWrites AutoConfigLoadType = "heavyWrites"
)

// AutoConfigSpec configures calculator-based tuning with the MongoDB operator
// calculator. net.maxIncomingConnections is worked out from the expected
// connections. The container's CPU and memory (limits, or requests when no
// limit is set) decide whether the calculator warns that they cannot serve
// those connections; they do not change the limit.
type AutoConfigSpec struct {
	// Enabled turns on calculator-based tuning for the component.
	Enabled bool `json:"enabled,omitempty"`
	// LoadType is the workload profile. Defaults to someWrites, or to
	// mostlyReads for the config server replset.
	// +kubebuilder:validation:Enum=mostlyReads;someWrites;equalReadsWrites;heavyWrites
	LoadType AutoConfigLoadType `json:"loadType,omitempty"`
	// Connections is the peak number of open client connections, including
	// idle driver-pool and monitoring sockets: per member for a replset, the
	// total across all mongos for a shard, and per mongos for mongos. The
	// config server replset derives it from MaxMongos when it is not set.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000000
	Connections int `json:"connections,omitempty"`
	// MaxMongos is the most mongos the cluster is expected to run. Shards and
	// the config server reserve connections for the pools of that many mongos.
	// Defaults to sharding.mongos.size; set it to scale mongos up to that
	// number without changing the limit and restarting the replset pods.
	// +kubebuilder:validation:Minimum=1
	MaxMongos int32 `json:"maxMongos,omitempty"`
}

// IsEnabled reports whether autoconfig is turned on.
func (s *AutoConfigSpec) IsEnabled() bool {
	return s != nil && s.Enabled
}

// AutoConfigEnabled reports whether autoconfig applies to a component of the
// cluster. It changes the pod template, so it is gated by crVersion.
func (cr *PerconaServerMongoDB) AutoConfigEnabled(s *AutoConfigSpec) bool {
	return cr.CompareVersion("1.24.0") >= 0 && s.IsEnabled()
}

// CPUAndMemory returns a container's CPU in millicores and memory in bytes,
// taking each from the limits, or from the requests when no limit is set.
// autoConfig sizes for these values.
func CPUAndMemory(r corev1.ResourceRequirements) (cpuMilli, memoryBytes int64) {
	for _, l := range []corev1.ResourceList{r.Requests, r.Limits} {
		if q, ok := l[corev1.ResourceCPU]; ok && !q.IsZero() {
			cpuMilli = q.MilliValue()
		}
		if q, ok := l[corev1.ResourceMemory]; ok && !q.IsZero() {
			memoryBytes = q.Value()
		}
	}
	return cpuMilli, memoryBytes
}

func hasCPUAndMemory(r corev1.ResourceRequirements) bool {
	cpu, mem := CPUAndMemory(r)
	return cpu > 0 && mem > 0
}

// validateAutoConfig checks the autoConfig of every component and sets its
// defaults.
func (cr *PerconaServerMongoDB) validateAutoConfig() error {
	sharded := cr.Spec.Sharding.Enabled
	var mongosSize int32
	if sharded && cr.Spec.Sharding.Mongos != nil {
		mongosSize = cr.Spec.Sharding.Mongos.Size
	}

	repls := cr.Spec.Replsets
	if sharded && cr.Spec.Sharding.ConfigsvrReplSet != nil {
		repls = append([]*ReplsetSpec{cr.Spec.Sharding.ConfigsvrReplSet}, repls...)
	}

	enabled := false
	for _, rs := range repls {
		ac := rs.AutoConfig
		if !cr.AutoConfigEnabled(ac) {
			continue
		}
		enabled = true
		if !hasCPUAndMemory(rs.Resources) {
			return errors.Errorf("replset %s: autoConfig needs CPU and memory limits or requests", rs.Name)
		}
		if sharded && ac.MaxMongos == 0 {
			ac.MaxMongos = mongosSize
		}
		if sharded && rs.ClusterRole == ClusterRoleConfigSvr {
			if ac.Connections == 0 && ac.MaxMongos == 0 {
				return errors.Errorf("replset %s: autoConfig.connections or autoConfig.maxMongos is required", rs.Name)
			}
			if ac.LoadType == "" {
				ac.LoadType = AutoConfigLoadMostlyReads
			}
			continue
		}
		if ac.Connections == 0 {
			return errors.Errorf("replset %s: autoConfig.connections is required", rs.Name)
		}
		if ac.LoadType == "" {
			ac.LoadType = AutoConfigLoadSomeWrites
		}
	}

	// a CEL rule on MongosSpec.AutoConfig requires connections
	if ms := cr.Spec.Sharding.Mongos; sharded && ms != nil && cr.AutoConfigEnabled(ms.AutoConfig) {
		enabled = true
		if !hasCPUAndMemory(ms.Resources) {
			return errors.New("mongos: autoConfig needs CPU and memory limits or requests")
		}
		if ms.AutoConfig.LoadType == "" {
			ms.AutoConfig.LoadType = AutoConfigLoadSomeWrites
		}
	}

	// VPA in Auto mode replaces the resources the calculator checks the
	// connections against, so its overload and undersized warnings would
	// describe resources the pods do not have. The limit itself does not
	// depend on resources; whether to allow the combination is an open
	// question in the proposal.
	if enabled && cr.Spec.VPA != nil && cr.Spec.VPA.Enabled && cr.Spec.VPA.UpdateMode == VPAUpdateModeAuto {
		return errors.New("autoConfig cannot be used with spec.vpa.updateMode Auto")
	}
	return nil
}

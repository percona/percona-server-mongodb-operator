package v1

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

// These instance names are reserved for producing the equivalent legacy Kubernetes objects (i.e, without the use of instances[]).
const (
	ReservedGroupMongod    = "mongod"
	ReservedGroupNonVoting = "nonVoting"
	ReservedGroupArbiter   = "arbiter"
	ReservedGroupHidden    = "hidden"
)

const (
	maxReplsetMembers        = 50
	maxVotingMembers         = 7
	minSafeDataBearingVoters = 3

	defaultInstancePriority = 2
	defaultVotes            = 1
)

func IsReservedGroupName(name string) bool {
	switch name {
	case ReservedGroupMongod, ReservedGroupNonVoting, ReservedGroupArbiter, ReservedGroupHidden:
		return true
	}
	return false
}

// InstanceSpec describes one named group of members inside a replica set.
// +kubebuilder:validation:XValidation:rule="self.?rsConfig.?arbiterOnly.orValue(self.name == 'arbiter' && !has(self.rsConfig)) || has(self.volumeSpec)",message="volumeSpec is required for a data-bearing instance"
// +kubebuilder:validation:XValidation:rule="!self.?rsConfig.?arbiterOnly.orValue(self.name == 'arbiter' && !has(self.rsConfig)) || !has(self.volumeSpec)",message="arbiterOnly instance must not declare volumeSpec: arbiters use an emptyDir for the mongod data path"
// +kubebuilder:validation:XValidation:rule="!self.?rsConfig.?arbiterOnly.orValue(self.name == 'arbiter' && !has(self.rsConfig)) || !has(self.vpa)",message="arbiterOnly instance must not declare vpa: arbiters are not sized from VPA recommendations"
// +kubebuilder:validation:XValidation:rule="!(self.name in ['nv','nonvoting','cfg','mongos','search'])",message="instance name is reserved by the operator: nv, nonvoting, cfg, mongos and search collide with generated object names or component labels (did you mean nonVoting?)"
type InstanceSpec struct {
	MultiAZ `json:",inline"`

	// Name of this member group. Must be unique within the group, and a valid DNS-1123 label.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=54
	Name string `json:"name"`

	// Replicas is the number of members in this group.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	Replicas int32 `json:"replicas"`

	// RSConfig carries the member document fields this group controls.
	// Omitting it entirely selects the group's default member behavior, which
	// for a reserved name is the behavior of the equivalent legacy role.
	RSConfig *MemberConfigSpec `json:"rsConfig,omitempty"`

	// VolumeSpec specifies the replica set's storage for this group.
	VolumeSpec *VolumeSpec `json:"volumeSpec,omitempty"`

	// Specifying the following fields will override the corresponding replicaset-level settings.

	// Configuration is the mongod configuration file for this group's members.
	// All replicaset wide settings are read from the rs.Configuration, not the per-instance configuration.
	Configuration            MongoConfiguration         `json:"configuration,omitempty"`
	ReadinessProbe           *corev1.Probe              `json:"readinessProbe,omitempty"`
	LivenessProbe            *LivenessProbeExtended     `json:"livenessProbe,omitempty"`
	StartupProbe             *corev1.Probe              `json:"startupProbe,omitempty"`
	PodSecurityContext       *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext    `json:"containerSecurityContext,omitempty"`
	Env                      []corev1.EnvVar            `json:"env,omitempty"`
	EnvFrom                  []corev1.EnvFromSource     `json:"envFrom,omitempty"`

	// JournalStorage moves the group's WiredTiger journal to its own PVC. When
	// omitted the group inherits the replica set's journalStorage. Not allowed
	// on arbiter groups, which hold no data.
	JournalStorage *StorageSpec `json:"journalStorage,omitempty"`

	// LogStorage moves the group's mongod logs to their own PVC. When omitted
	// the group inherits the replica set's logStorage. Not allowed on arbiter
	// groups, which hold no data.
	LogStorage *StorageSpec `json:"logStorage,omitempty"`

	// VPA configures how this group is sized from VerticalPodAutoscaler
	// recommendations. When omitted the group inherits the replica set's vpa.
	// The default VPA object name is "<statefulset>-vpa".
	VPA *ComponentVPASpec `json:"vpa,omitempty"`
}

// MemberConfigSpec exposes the subset of MongoDB replica set member document fields a group controls.
// +kubebuilder:validation:XValidation:rule="!self.?arbiterOnly.orValue(false) || !self.?hidden.orValue(false)",message="arbiterOnly instance must not be hidden"
// +kubebuilder:validation:XValidation:rule="!self.?arbiterOnly.orValue(false) || self.?votes.orValue(1) == 1",message="arbiterOnly instance must have votes=1"
// +kubebuilder:validation:XValidation:rule="!self.?arbiterOnly.orValue(false) || self.?priority.orValue(0) == 0",message="arbiterOnly instance must have priority=0"
// +kubebuilder:validation:XValidation:rule="!self.?arbiterOnly.orValue(false) || !has(self.tags)",message="arbiterOnly instance must not have tags"
// +kubebuilder:validation:XValidation:rule="self.?votes.orValue(1) != 0 || self.?priority.orValue(0) == 0",message="votes=0 requires priority=0"
// +kubebuilder:validation:XValidation:rule="!self.?hidden.orValue(false) || self.?priority.orValue(0) == 0",message="hidden=true requires priority=0"
type MemberConfigSpec struct {
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	Priority *int32 `json:"priority,omitempty"`

	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	Votes *int32 `json:"votes,omitempty"`

	// Hidden keeps the member out of the hello command output. Hidden members
	// require a direct connection: they are not reachable through normal
	// tag-based secondary routing or through mongos.
	Hidden *bool `json:"hidden,omitempty"`

	ArbiterOnly *bool `json:"arbiterOnly,omitempty"`

	// +kubebuilder:validation:MaxProperties=32
	Tags map[string]string `json:"tags,omitempty"`
}

// InstanceMode returns true if the replia set declares topology through instances[].
func (r *ReplsetSpec) InstanceMode() bool {
	return len(r.Instances) > 0
}

// Instance returns a pointer into r.Instances, or nil.
// The pointer aliases the slice element so defaulting can mutate it in place.
func (r *ReplsetSpec) Instance(name string) *InstanceSpec {
	if name == "" {
		return nil
	}
	for i := range r.Instances {
		if r.Instances[i].Name == name {
			return &r.Instances[i]
		}
	}
	return nil
}

// HasMemberConfig reports whether the group supplied an rsConfig object at all,
// including an empty one. This is what selects the replica-set compatibility
// policy: a reserved group with no rsConfig keeps legacy vote behavior.
func (i InstanceSpec) HasMemberConfig() bool {
	return i.RSConfig != nil
}

// UsesReservedDefaults reports whether the group keeps the member settings of
// the legacy role it is named after: a reserved name with no rsConfig. This is
// decided per group, whatever the other groups of the replica set declare.
func (i InstanceSpec) UsesReservedDefaults() bool {
	return IsReservedGroupName(i.Name) && !i.HasMemberConfig()
}

func (i InstanceSpec) GetPriority() int32 {
	if i.RSConfig == nil || i.RSConfig.Priority == nil {
		return defaultInstancePriority
	}
	return *i.RSConfig.Priority
}

func (i InstanceSpec) GetVotes() int32 {
	if i.RSConfig == nil || i.RSConfig.Votes == nil {
		return defaultVotes
	}
	return *i.RSConfig.Votes
}

func (i InstanceSpec) IsHidden() bool {
	return i.RSConfig != nil && i.RSConfig.Hidden != nil && *i.RSConfig.Hidden
}

func (i InstanceSpec) IsArbiterOnly() bool {
	return i.RSConfig != nil && i.RSConfig.ArbiterOnly != nil && *i.RSConfig.ArbiterOnly
}

func (i InstanceSpec) GetTags() map[string]string {
	if i.RSConfig == nil {
		return nil
	}
	return i.RSConfig.Tags
}

func (i *InstanceSpec) SetDefaults(cr *PerconaServerMongoDB, rs *ReplsetSpec) error {
	path := fmt.Sprintf("spec.replsets[%s].instances[%s]", rs.Name, i.Name)

	if !IsReservedGroupName(i.Name) {
		if errs := validation.IsDNS1123Label(i.Name); len(errs) > 0 {
			return errors.Errorf("%s.name: %s", path, strings.Join(errs, "; "))
		}
	}

	if i.VolumeSpec != nil {
		if err := i.VolumeSpec.reconcileOpts(); err != nil {
			return errors.Wrapf(err, "%s.volumeSpec", path)
		}
	}

	if i.LivenessProbe == nil {
		i.LivenessProbe = rs.LivenessProbe.DeepCopy()
	} else {
		i.LivenessProbe = defaultLivenessProbe(cr, i.LivenessProbe)
	}

	if i.ReadinessProbe == nil {
		i.ReadinessProbe = rs.ReadinessProbe.DeepCopy()
	} else {
		i.ReadinessProbe = defaultReadinessProbe(cr, i.ReadinessProbe, rs.Name, int(rs.GetPort()))
	}

	// Like liveness and readiness: the replica set's probe unless the group
	// declares its own, which then replaces it whole. The arbiter keeps it,
	// as the legacy arbiter does.
	if cr.CompareVersion("1.24.0") >= 0 {
		if i.StartupProbe == nil {
			i.StartupProbe = rs.StartupProbe.DeepCopy()
		} else {
			i.StartupProbe = startupProbeWithDefaults(i.StartupProbe, defaultStartupProbe(cr))
		}
	}

	i.Configuration = i.resolveConfiguration(rs)
	if err := i.Configuration.SetDefaults(); err != nil {
		return errors.Wrapf(err, "%s.configuration", path)
	}

	if i.Env == nil {
		i.Env = slices.Clone(rs.Env)
	}

	if i.EnvFrom == nil {
		i.EnvFrom = slices.Clone(rs.EnvFrom)
	}

	if i.PodSecurityContext == nil {
		i.PodSecurityContext = rs.PodSecurityContext.DeepCopy()
	}
	if i.ContainerSecurityContext == nil {
		i.ContainerSecurityContext = rs.ContainerSecurityContext.DeepCopy()
	}

	isArbiter := i.resolvesToArbiter()
	if i.namesLegacySideRole() {
		// The legacy nonvoting and hidden sections default it themselves, the
		// legacy arbiter leaves it empty.
		if i.ServiceAccountName == "" && i.Name != ReservedGroupArbiter {
			i.ServiceAccountName = WorkloadSA
		}
	} else {
		i.inheritMultiAZ(rs)

		// objectName is never inherited: CEL rejects it on a replica set with
		// instances[], since one VPA object targets one StatefulSet.
		if i.VPA == nil && rs.VPA != nil && !isArbiter {
			i.VPA = rs.VPA.DeepCopy()
		}

		// Log and journal storage are inherited like the pod-level fields. A
		// declared value wins whole. Arbiters hold no data, so they inherit
		// nothing, and validateStorage rejects a declared value on them.
		if i.JournalStorage == nil && rs.JournalStorage != nil && !isArbiter {
			i.JournalStorage = rs.JournalStorage.DeepCopy()
		}
		if i.LogStorage == nil && rs.LogStorage != nil && !isArbiter {
			i.LogStorage = rs.LogStorage.DeepCopy()
		}
	}
	if !isArbiter {
		setDefaultAccessModes(JournalPVC(cr, i.JournalStorage))
		setDefaultAccessModes(LogPVC(cr, i.LogStorage))
	}

	//nolint:staticcheck
	if err := i.MultiAZ.reconcileOpts(cr); err != nil {
		return errors.Wrapf(err, "%s: reconcile multiAZ options", path)
	}

	return nil
}

// resolveConfiguration returns the mongod configuration this group's members
// run. A reserved group name exists to reproduce the legacy object
// exactly: same ConfigMap name, same content so that rewriting a
// legacy replica set as instances[] rolls nothing:
// * nonVoting and hidden take only what they declare
// * arbiter shares the mongod group's ConfigMap whenever there is one
// * every other group falls back to the replica set's configuration
func (i InstanceSpec) resolveConfiguration(rs *ReplsetSpec) MongoConfiguration {
	switch i.Name {
	case ReservedGroupNonVoting, ReservedGroupHidden:
		return i.Configuration

	case ReservedGroupArbiter:
		// preserve compatibility with legacy behavior
		if mongod := rs.Instance(ReservedGroupMongod); mongod != nil {
			if mongod.Configuration != "" {
				return mongod.Configuration
			}
			return rs.Configuration
		}
	}

	if i.Configuration != "" {
		return i.Configuration
	}

	return rs.Configuration
}

// namesLegacySideRole reports whether the group is named after a legacy role
// with a section of its own. Those sections never took the replica set's
// scheduling, resources, sidecars, VPA or log and journal storage, so neither
// do these names: rewriting a legacy replica set as instances[] must not
// restart their pods. Like resolveConfiguration, this goes by name alone.
func (i InstanceSpec) namesLegacySideRole() bool {
	return IsReservedGroupName(i.Name) && i.Name != ReservedGroupMongod
}

func (i *InstanceSpec) inheritMultiAZ(rs *ReplsetSpec) {
	if i.Affinity == nil && rs.Affinity != nil {
		i.Affinity = rs.Affinity.DeepCopy()
	}
	if i.TopologySpreadConstraints == nil && rs.TopologySpreadConstraints != nil {
		i.TopologySpreadConstraints = slices.Clone(rs.TopologySpreadConstraints)
	}
	if i.NodeSelector == nil && rs.NodeSelector != nil {
		i.NodeSelector = maps.Clone(rs.NodeSelector)
	}
	if i.Tolerations == nil && rs.Tolerations != nil {
		i.Tolerations = slices.Clone(rs.Tolerations)
	}
	if i.PriorityClassName == "" && rs.PriorityClassName != "" {
		i.PriorityClassName = rs.PriorityClassName
	}
	if i.ServiceAccountName == "" && rs.ServiceAccountName != "" {
		i.ServiceAccountName = rs.ServiceAccountName
	}
	if i.Annotations == nil && rs.Annotations != nil {
		i.Annotations = maps.Clone(rs.Annotations)
	}
	if i.Labels == nil && rs.Labels != nil {
		i.Labels = maps.Clone(rs.Labels)
	}
	if i.TerminationGracePeriodSeconds == nil && rs.TerminationGracePeriodSeconds != nil {
		i.TerminationGracePeriodSeconds = new(int64(*rs.TerminationGracePeriodSeconds))
	}
	if i.RuntimeClassName == nil && rs.RuntimeClassName != nil {
		i.RuntimeClassName = new(*rs.RuntimeClassName)
	}
	if i.HookScript.IsEmpty() && !rs.HookScript.IsEmpty() {
		i.HookScript = rs.HookScript
	}
	if !resourcesDeclared(i.Resources) && resourcesDeclared(rs.Resources) {
		i.Resources = *rs.Resources.DeepCopy()
	}
	if i.Sidecars == nil && rs.Sidecars != nil {
		i.Sidecars = slices.Clone(rs.Sidecars)
	}
	if i.SidecarVolumes == nil && rs.SidecarVolumes != nil {
		i.SidecarVolumes = slices.Clone(rs.SidecarVolumes)
	}
	if i.SidecarPVCs == nil && rs.SidecarPVCs != nil {
		i.SidecarPVCs = slices.Clone(rs.SidecarPVCs)
	}
}

func resourcesDeclared(r corev1.ResourceRequirements) bool {
	return len(r.Limits) > 0 || len(r.Requests) > 0 || len(r.Claims) > 0
}

// ResolvedPriority returns the effective priority of the instance, taking into account arbiter, hidden, and voting status.
func (i InstanceSpec) ResolvedPriority() int32 {
	if i.IsArbiterOnly() || i.IsHidden() || i.GetVotes() == 0 {
		return 0
	}
	return i.GetPriority()
}

// IsPrimaryEligible returns true if the instance is eligible to become the primary in the replica set.
func (i InstanceSpec) IsPrimaryEligible() bool {
	return i.Replicas > 0 && i.GetVotes() > 0 && i.ResolvedPriority() > 0
}

// IsDataBearing returns true if the instance holds data, i.e., it is not an arbiter.
func (i InstanceSpec) IsDataBearing() bool { return !i.IsArbiterOnly() }

// resolvesToArbiter reports whether the group runs arbiters: either it says so
// in rsConfig, or it is the reserved arbiter name with no rsConfig at all,
// which keeps the legacy arbiter role.
func (i InstanceSpec) resolvesToArbiter() bool {
	return i.IsArbiterOnly() || (i.Name == ReservedGroupArbiter && i.UsesReservedDefaults())
}

// UseImplicitVotePolicy reports whether this replica set keeps the historical vote
// algorithm (mongo.ConfigMembers.UpdateVotes). True for a legacy topology, and for
// an instances[] topology whose groups are all reserved names with no rsConfig
// at all: such input carries no explicit member intent, so the reserved names
// still mean what they always meant. Any custom group, or any rsConfig on any
// group, makes the whole replica set explicit.
func (r *ReplsetSpec) UseImplicitVotePolicy() bool {
	if !r.InstanceMode() {
		return true
	}
	for i := range r.Instances {
		if !r.Instances[i].UsesReservedDefaults() {
			return false
		}
	}
	return true
}

// resolvedMember returns the (votes, priority, dataBearing) for the instance.
func (i InstanceSpec) resolvedMember() (votes, priority int32, dataBearing bool) {
	if i.UsesReservedDefaults() {
		switch i.Name {
		case ReservedGroupArbiter:
			return 1, 0, false
		case ReservedGroupNonVoting:
			return 0, 0, true
		case ReservedGroupHidden:
			return 1, 0, true
		default: // ReservedGroupMongod
			return 1, defaultInstancePriority, true
		}
	}
	return i.GetVotes(), i.ResolvedPriority(), i.IsDataBearing()
}

func (r *ReplsetSpec) instanceCounts() (members, voters, dataBearingVoters, primaryEligible int32) {
	for j := range r.Instances {
		i := &r.Instances[j]
		votes, priority, dataBearing := i.resolvedMember()

		members += i.Replicas
		if votes > 0 {
			voters += i.Replicas
			if dataBearing {
				dataBearingVoters += i.Replicas
			}
		}
		if i.Replicas > 0 && votes > 0 && priority > 0 {
			primaryEligible += i.Replicas
		}
	}

	extMembers, extVoters, extDataBearingVoters := r.externalInstanceCounts()
	members += extMembers
	voters += extVoters
	dataBearingVoters += extDataBearingVoters

	return members, voters, dataBearingVoters, primaryEligible
}

func (r *ReplsetSpec) externalInstanceCounts() (members, voters, dataBearingVoters int32) {
	for _, ext := range r.ExternalNodes {
		if ext == nil {
			continue
		}
		members++
		if ext.Votes > 0 {
			voters++
			if !ext.ArbiterOnly {
				dataBearingVoters++
			}
		}
	}
	return members, voters, dataBearingVoters
}

func (r *ReplsetSpec) countVotingPods() int32 {
	if r.InstanceMode() {
		_, voters, _, _ := r.instanceCounts()
		_, extVoters, _ := r.externalInstanceCounts() // exclude external nodes, they're not pods here
		return voters - extVoters
	}
	return r.GetMongodSize() + r.Arbiter.GetSize() + r.Hidden.GetSize()
}

// countArbiterPods counts the pods that vote but hold no data.
func (r *ReplsetSpec) countArbiterPods() int32 {
	if r.InstanceMode() {
		_, voters, dataBearingVoters, _ := r.instanceCounts()
		_, extVoters, extDataBearingVoters := r.externalInstanceCounts()
		return (voters - extVoters) - (dataBearingVoters - extDataBearingVoters)
	}
	return r.Arbiter.GetSize()
}

// defaultPodDisruptionBudget is the replset's PDB when the user sets none: as
// many members as can go without losing the write majority or the last member
// that can become primary.
//
// That is 0 for a replset that cannot lose any member, such as a single
// mongod, and a budget of 0 blocks every node drain. Those topologies need
// unsafeFlags.replsetSize, by which the user accepts having no fault
// tolerance, so with the flag set the budget is 1 instead, as it always was.
func (r *ReplsetSpec) defaultPodDisruptionBudget(unsafe UnsafeFlags) *PodDisruptionBudgetSpec {
	maxUnavailable := r.maxUnavailablePods()
	if maxUnavailable == 0 && unsafe.ReplsetSize {
		maxUnavailable = 1
	}
	return &PodDisruptionBudgetSpec{MaxUnavailable: new(intstr.FromInt32(maxUnavailable))}
}

func (r *ReplsetSpec) maxUnavailablePods() int32 {
	voters := min(r.countVotingPods(), maxVotingMembers)
	// An arbiter raises the majority but can't acknowledge a w:majority write,
	// and a budget can't tell which pods go: assume they all hold data. The
	// votes above the ceiling are taken from data-bearing members only.
	byWriteMajority := voters - r.countArbiterPods() - (voters/2 + 1)
	byElectability := r.countElectablePods() - 1 // leave one electable pod at least
	return max(min(byWriteMajority, byElectability), 0)
}

func (r *ReplsetSpec) countElectablePods() int32 {
	if r.InstanceMode() {
		_, _, _, electable := r.instanceCounts()
		return electable
	}
	return r.GetMongodSize()
}

func DerivedStatefulSetName(clusterName, rsName, groupName string) string {
	base := clusterName + "-" + rsName
	switch groupName {
	case ReservedGroupMongod:
		return base
	case ReservedGroupNonVoting:
		return base + "-nv"
	default:
		return base + "-" + groupName
	}
}

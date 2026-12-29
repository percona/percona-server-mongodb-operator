package membergroup

import (
	corev1 "k8s.io/api/core/v1"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/util"
)

// Group is a resolved, self-contained description of one group of members.
type Group struct {
	Name          string
	Replset       string
	Component     string
	STSName       string
	ContainerName string
	ConfigName    string

	// Labels are the workload's selector labels. For an existing StatefulSet
	// these go into an immutable selector, so they must never change.
	Labels map[string]string

	// Replicas is the user-requested member count. It is not the temporary
	// count a reconciliation may use during downscale, shutdown or restore —
	// callers track that separately.
	Replicas int32

	// Pod configuration
	MultiAZ                  api.MultiAZ
	VolumeSpec               *api.VolumeSpec
	Configuration            api.MongoConfiguration
	LivenessProbe            *api.LivenessProbeExtended
	ReadinessProbe           *corev1.Probe
	StartupProbe             *corev1.Probe
	PodSecurityContext       *corev1.PodSecurityContext
	ContainerSecurityContext *corev1.SecurityContext
	Env                      []corev1.EnvVar
	EnvFrom                  []corev1.EnvFromSource

	// VPA is the group's VerticalPodAutoscaler configuration. Always nil for
	// groups that hold no data.
	VPA *api.ComponentVPASpec

	// LogStorage and JournalStorage are the group's dedicated log and journal
	// PVCs, or nil when they stay on the data volume. Always nil for groups
	// that hold no data.
	LogStorage     *api.PVCSpec
	JournalStorage *api.PVCSpec

	// MongoDB configuration
	Member api.MemberSettings
}

// DesiredPodNames returns the pod names for ordinals [0, Replicas).
func (g *Group) DesiredPodNames(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) []string {
	names := make([]string, 0, g.Replicas)
	for i := 0; i < int(g.Replicas); i++ {
		names = append(names, naming.GroupPodName(cr, rs, g.Name, i))
	}
	return names
}

// DataBearing reports whether the group's members hold data. Arbiters use an
// emptyDir for the mongod data path and get no PBM, PMM or log-collector containers.
func (g *Group) DataBearing() bool {
	return !g.Member.ArbiterOnly
}

// PrimaryEligible reports whether the group's configuration permits its
// members to become primary. Per-pod overrides can still change a member's
// eligibility, so use it only as a filter.
func (g *Group) PrimaryEligible() bool {
	return g.Member.Electable()
}

// DesiredPods keeps the pods whose ordinal is inside [0, Replicas).
//
// We can't use sts.Spec.Replicas because it can differ from the desired count
// during a resize. Including a pod that is about to be deleted would insert it
// into the replSetReconfig call in updateConfigMembers.
func (g *Group) DesiredPods(pods []corev1.Pod) []corev1.Pod {
	kept := make([]corev1.Pod, 0, len(pods))
	for i := range pods {
		if ordinal, ok := util.PodOrdinal(pods[i].Name); ok && ordinal < int(g.Replicas) {
			kept = append(kept, pods[i])
		}
	}
	return kept
}

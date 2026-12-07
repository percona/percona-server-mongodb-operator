package naming

import (
	"crypto/md5"
	"fmt"
	"strings"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	perconaPrefix  = "percona.com/"
	internalPrefix = "internal." + perconaPrefix
)

const (
	FinalizerDeleteBackup           = perconaPrefix + "delete-backup"
	FinalizerDeletePITR             = perconaPrefix + "delete-pitr-chunks"
	FinalizerDeletePVC              = perconaPrefix + "delete-psmdb-pvc"
	FinalizerDeletePSMDBPodsInOrder = perconaPrefix + "delete-psmdb-pods-in-order"
	FinalizerReleaseLock            = internalPrefix + "release-lock"
)

const (
	ComponentMongod         = "mongod"
	ComponentMongos         = "mongos"
	ComponentNonVoting      = psmdbv1.ComponentNonVoting
	ComponentNonVotingShort = "nv"
	ComponentHidden         = psmdbv1.ComponentHidden
	ComponentArbiter        = psmdbv1.ComponentArbiter
	ComponentSearch         = "search"
	ComponentConfigSrv      = "cfg"
)

const (
	ContainerBackupAgent = "backup-agent"
	ContainerMongod      = ComponentMongod
	ContainerMongos      = ComponentMongos
	ContainerNonVoting   = ContainerMongod + "-" + ComponentNonVotingShort
	ContainerArbiter     = ContainerMongod + "-" + ComponentArbiter
	ContainerHidden      = ContainerMongod + "-" + ComponentHidden
	ContainerMongot      = "mongot"
)

// MongodContainerName returns the name of the mongod container for the given
// replset component.
func MongodContainerName(component string) string {
	switch component {
	case ComponentNonVoting:
		return ContainerNonVoting
	case ComponentHidden:
		return ContainerHidden
	case ComponentArbiter:
		return ContainerArbiter
	default:
		return ContainerMongod
	}
}

func MongodStatefulSetName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return GroupStatefulSetName(cr, rs, GroupMongod)
}

func MongodCustomConfigName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return GroupConfigMapName(cr, rs, GroupMongod)
}

func MongosStatefulSetName(cr *psmdbv1.PerconaServerMongoDB) string {
	return fmt.Sprintf("%s-%s", cr.Name, ComponentMongos)
}

func SearchStatefulSetName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return fmt.Sprintf("%s-%s-%s", cr.Name, rs.Name, ComponentSearch)
}

func SearchConfigMapName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return SearchStatefulSetName(cr, rs) + "-config"
}

func MongosCustomConfigName(cr *psmdbv1.PerconaServerMongoDB) string {
	return fmt.Sprintf("%s-%s", cr.Name, ComponentMongos)
}

func NonVotingStatefulSetName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return GroupStatefulSetName(cr, rs, GroupNonVoting)
}

func NonVotingPodName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec, idx int) string {
	return GroupPodName(cr, rs, GroupNonVoting, idx)
}

func NonVotingConfigMapName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return GroupConfigMapName(cr, rs, GroupNonVoting)
}

func HiddenStatefulSetName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return GroupStatefulSetName(cr, rs, GroupHidden)
}

func HiddenConfigMapName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return GroupConfigMapName(cr, rs, GroupHidden)
}

func HiddenPodName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec, idx int) string {
	return GroupPodName(cr, rs, GroupHidden, idx)
}

// ReplsetMemberStatefulSetNames returns the names of the statefulsets that run data-bearing members of rs.
func ReplsetMemberStatefulSetNames(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) []string {
	if rs.InstanceMode() {
		names := make([]string, 0, len(rs.Instances))
		for i := range rs.Instances {
			if rs.Instances[i].IsArbiterOnly() {
				continue
			}
			names = append(names, GroupStatefulSetName(cr, rs, rs.Instances[i].Name))
		}
		return names
	}

	return []string{
		MongodStatefulSetName(cr, rs),
		NonVotingStatefulSetName(cr, rs),
		HiddenStatefulSetName(cr, rs),
	}
}

func ArbiterStatefulSetName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) string {
	return GroupStatefulSetName(cr, rs, GroupArbiter)
}

func HookScriptConfigMapName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec, component string) string {
	if rs == nil {
		return strings.ToLower(fmt.Sprintf("%s-%s-hookscript", cr.Name, component))
	}
	return strings.ToLower(fmt.Sprintf("%s-%s-%s-hookscript", cr.Name, rs.Name, component))
}

func MongosHookScriptConfigMapName(cr *psmdbv1.PerconaServerMongoDB) string {
	return fmt.Sprintf("%s-%s-hookscript", cr.Name, ComponentMongos)
}

func PBMHookScriptConfigMapName(cr *psmdbv1.PerconaServerMongoDB) string {
	return fmt.Sprintf("%s-pbm-hookscript", cr.Name)
}

func VolumeSnapshotName(bcp *psmdbv1.PerconaServerMongoDBBackup, rsName string) string {
	hash := fmt.Sprintf("%x", md5.Sum([]byte(bcp.Spec.ClusterName+bcp.Name+rsName)))
	return fmt.Sprintf("%s-%s-%s", bcp.Name, strings.ToLower(rsName), hash[:5])
}

func JournalVolumeSnapshotName(bcp *psmdbv1.PerconaServerMongoDBBackup, rsName string) string {
	return VolumeSnapshotName(bcp, rsName) + "-journal"
}

func MongosNamespacedName(cr *psmdbv1.PerconaServerMongoDB) types.NamespacedName {
	return types.NamespacedName{Name: cr.Name + "-" + "mongos", Namespace: cr.Namespace}
}

func VPAName(cr *psmdbv1.PerconaServerMongoDB, component string, spec *psmdbv1.ComponentVPASpec) string {
	if spec != nil && spec.ObjectName != "" {
		return spec.ObjectName
	}
	return cr.Name + "-" + component + "-vpa"
}

// VPAStatusKey returns the key a component's VPA recommendation is recorded under
// in status.vpaStatus. The VPA reconciler writes that key and the StatefulSet
// builder reads it back, so both derive it here and stay in step.
//
// rsName is the owning replset, empty for mongos, which belongs to none. Components
// VPA does not manage return "", so a caller cannot key an arbiter on the replset
// name and silently overwrite that replset's own recommendation.
func VPAStatusKey(rsName, component string) string {
	switch component {
	case ComponentMongod, ComponentConfigSrv:
		return rsName
	case ComponentNonVoting:
		return rsName + "-" + ComponentNonVotingShort
	case ComponentHidden:
		return rsName + "-" + ComponentHidden
	case ComponentMongos:
		return ComponentMongos
	}
	return ""
}

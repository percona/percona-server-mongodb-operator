package naming

import (
	"strconv"
	"strings"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

func GroupComponent(rs *psmdbv1.ReplsetSpec, group string) string {
	if group == psmdbv1.ReservedGroupMongod && rs.ClusterRole == psmdbv1.ClusterRoleConfigSvr {
		return ComponentConfigSrv
	}
	return group
}

func GroupStatefulSetName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec, group string) string {
	base := cr.Name + "-" + rs.Name
	switch group {
	case psmdbv1.ReservedGroupMongod:
		return base
	case psmdbv1.ReservedGroupNonVoting:
		return base + "-" + ComponentNonVotingShort
	default:
		return base + "-" + group
	}
}

func GroupContainerName(group string, arbiterOnly bool) string {
	switch group {
	case psmdbv1.ReservedGroupMongod:
		return ContainerMongod
	case psmdbv1.ReservedGroupNonVoting:
		return ContainerNonVoting
	case psmdbv1.ReservedGroupHidden:
		return ContainerHidden
	case psmdbv1.ReservedGroupArbiter:
		return ContainerArbiter
	}
	if arbiterOnly {
		return ContainerArbiter
	}
	return ContainerMongod
}

func GroupConfigMapName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec, group string) string {
	suffix := group
	switch group {
	case psmdbv1.ReservedGroupMongod:
		suffix = ComponentMongod
	case psmdbv1.ReservedGroupNonVoting:
		suffix = ComponentNonVotingShort
	case psmdbv1.ReservedGroupArbiter:
		// The legacy arbiter shares the mongod ConfigMap; an instances[]
		// arbiter does so only next to a mongod group.
		if !rs.InstanceMode() || rs.Instance(psmdbv1.ReservedGroupMongod) != nil {
			suffix = ComponentMongod
		}
	}
	return cr.Name + "-" + rs.Name + "-" + suffix
}

func GroupPodName(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec, group string, idx int) string {
	return GroupStatefulSetName(cr, rs, group) + "-" + strconv.Itoa(idx)
}

func GroupLabels(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec, group string) map[string]string {
	ls := RSLabels(cr, rs)
	ls[LabelKubernetesComponent] = GroupComponent(rs, group)
	return ls
}

// GroupVPAStatusKey returns the status.vpaStatus key of a group's StatefulSet.
func GroupVPAStatusKey(cr *psmdbv1.PerconaServerMongoDB, stsName string) string {
	return strings.TrimPrefix(stsName, cr.Name+"-")
}

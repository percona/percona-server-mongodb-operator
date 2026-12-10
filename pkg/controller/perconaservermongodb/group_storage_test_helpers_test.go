package perconaservermongodb

import (
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
)

// stsGroup returns the member group that runs sts, found by its replset and
// component labels, the way reconcileReplset pairs groups with statefulsets.
func stsGroup(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) (membergroup.Group, bool) {
	rs := cr.Spec.Replset(sts.Labels[naming.LabelKubernetesReplset])
	if rs == nil {
		return membergroup.Group{}, false
	}
	set, err := membergroup.Resolve(cr, rs)
	if err != nil {
		return membergroup.Group{}, false
	}
	return set.GetByLabels(sts.Labels)
}

// journalStorage returns the journal claim spec of the group running sts.
func journalStorage(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) *api.PVCSpec {
	g, ok := stsGroup(cr, sts)
	if !ok {
		return nil
	}
	return g.JournalStorage
}

// logStorage returns the log claim spec of the group running sts.
func logStorage(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) *api.PVCSpec {
	g, ok := stsGroup(cr, sts)
	if !ok {
		return nil
	}
	return g.LogStorage
}

// mustStsGroup is stsGroup for statefulsets a test knows belong to a group.
func mustStsGroup(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) membergroup.Group {
	g, ok := stsGroup(cr, sts)
	if !ok {
		panic("no member group runs statefulset " + sts.Name)
	}
	return g
}

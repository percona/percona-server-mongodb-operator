package perconaservermongodb

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

// restoreBootstrapReplicas returns the replicas of the statefulset of the given
// component while rs is in its restore bootstrap (see backup.RestoreBootstrapSize).
// annotations are the cluster's. current is the statefulset in the cluster, nil if
// there is none: it is never scaled down, since a bootstrap annotation set again
// after the bootstrap finished must not stop running members.
func restoreBootstrapReplicas(cr *api.PerconaServerMongoDB, annotations map[string]string, rs *api.ReplsetSpec, component string, current *appsv1.StatefulSet) (int32, bool) {
	if !backup.InRestoreBootstrap(cr, annotations, rs) {
		return 0, false
	}

	var replicas int32
	switch component {
	case naming.ComponentArbiter, naming.ComponentHidden:
		// voting members that would make more than a majority run
	case naming.ComponentNonVoting, naming.ComponentSearch:
		return 0, false
	default:
		replicas, _ = backup.RestoreBootstrapSize(rs)
	}

	if current != nil && current.Spec.Replicas != nil && *current.Spec.Replicas > replicas {
		return 0, false
	}
	return replicas, true
}

// restoreBootstrapStatefulSetReplicas is restoreBootstrapReplicas for a statefulset
// being reconciled. The restore controller annotates the cluster before it deletes the
// statefulsets, but a reconcile may have read the cluster from the cache before the
// annotation and see the deletion afterwards. A statefulset that is about to be created
// is therefore decided on the annotations read from the API server.
func (r *ReconcilePerconaServerMongoDB) restoreBootstrapStatefulSetReplicas(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, component string, current *appsv1.StatefulSet) (int32, bool, error) {
	annotations := cr.Annotations
	if current == nil && backup.RestoreBootstrapEnabled(cr) {
		fresh := new(api.PerconaServerMongoDB)
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(cr), fresh); err != nil {
			return 0, false, errors.Wrap(err, "get cluster")
		}
		annotations = fresh.Annotations
	}

	replicas, ok := restoreBootstrapReplicas(cr, annotations, rs, component, current)
	return replicas, ok, nil
}

// restoreBootstrapInProgress returns true while rs runs only the members it started
// with after a restore. Once their first write is majority-committed, it removes rs
// from the bootstrap and the next reconcile starts the others.
func (r *ReconcilePerconaServerMongoDB) restoreBootstrapInProgress(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) (bool, error) {
	pending := backup.RestoreBootstrapReplsets(cr.Annotations)
	if len(pending) == 0 {
		cr.Status.RemoveCondition(api.ConditionTypeRestoreBootstrap)
		return false, nil
	}
	if !slices.Contains(pending, rs.Name) {
		return false, nil
	}

	if !backup.InRestoreBootstrap(cr, cr.Annotations, rs) {
		return false, r.finishRestoreBootstrap(ctx, cr, rs.Name)
	}

	log := logf.FromContext(ctx)

	cr.Status.AddCondition(api.ClusterCondition{
		Status:  api.ConditionTrue,
		Type:    api.ConditionTypeRestoreBootstrap,
		Reason:  "WaitingForMajorityCommit",
		Message: "replsets " + strings.Join(pending, ", ") + " run a majority of their voting members until their first write is majority-committed",
	})

	pods, err := psmdb.GetRSPods(ctx, r.client, cr, rs.Name)
	if err != nil {
		return true, errors.Wrap(err, "get replset pods")
	}
	if pod := crashLoopBackOffPod(pods.Items); pod != "" {
		return true, errors.Errorf("pod %s is in CrashLoopBackOff state", pod)
	}

	cli, err := r.mongoClientWithRole(ctx, cr, rs, api.RoleClusterAdmin, mongo.WithoutRetry())
	if err != nil {
		log.Info("Waiting for the restored replset to elect a primary", "replset", rs.Name, "error", err.Error())
		return true, nil
	}
	defer func() {
		if err := cli.Disconnect(ctx); err != nil {
			log.Error(err, "close connection")
		}
	}()

	status, err := cli.RSStatus(ctx)
	if err != nil {
		log.Info("Waiting for the restored replset to elect a primary", "replset", rs.Name, "error", err.Error())
		return true, nil
	}

	if !backup.RestoreBootstrapDone(&status) {
		log.Info("Waiting for the first majority-committed write of the restored replset", "replset", rs.Name)
		return true, nil
	}

	log.Info("Restored replset has a majority-committed write, starting the remaining members", "replset", rs.Name)

	return true, r.finishRestoreBootstrap(ctx, cr, rs.Name)
}

// finishRestoreBootstrap removes rsName, and the replsets that are no longer in a
// bootstrap, from the restore bootstrap annotation.
func (r *ReconcilePerconaServerMongoDB) finishRestoreBootstrap(ctx context.Context, cr *api.PerconaServerMongoDB, rsName string) error {
	var pending []string
	for _, rs := range cr.GetAllReplsets() {
		if rs.Name != rsName && backup.InRestoreBootstrap(cr, cr.Annotations, rs) {
			pending = append(pending, rs.Name)
		}
	}

	orig := cr.DeepCopy()
	cr.Annotations = backup.SetRestoreBootstrapReplsets(maps.Clone(cr.Annotations), pending)

	if err := r.patchCR(ctx, cr, orig); err != nil {
		cr.Annotations = orig.Annotations
		return errors.Wrap(err, "patch restore bootstrap annotation")
	}

	if len(pending) == 0 {
		cr.Status.RemoveCondition(api.ConditionTypeRestoreBootstrap)
	}
	return nil
}

// crashLoopBackOffPod returns the name of a pod with a container in CrashLoopBackOff,
// or an empty string.
func crashLoopBackOffPod(pods []corev1.Pod) string {
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
				return pod.Name
			}
		}
	}
	return ""
}

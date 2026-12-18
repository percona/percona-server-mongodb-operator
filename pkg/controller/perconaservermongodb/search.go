package perconaservermongodb

import (
	"context"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	k8sutils "github.com/percona/percona-server-mongodb-operator/pkg/k8s"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	psmdbconfig "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/vectorsearch"
)

// reconcileSearch reconciles the mongot ConfigMap, Service, and
// StatefulSet for a single replset (or shard). If the cluster has
// search disabled the function deletes any previously created objects
// and returns.
func (r *ReconcilePerconaServerMongoDB) reconcileSearch(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) error {
	if rs.ClusterRole == api.ClusterRoleConfigSvr {
		return nil
	}

	if !cr.IsSearchEnabled() {
		return r.deleteSearch(ctx, cr, rs)
	}

	cm, err := vectorsearch.ConfigMap(cr, rs)
	if err != nil {
		return errors.Wrapf(err, "build mongot ConfigMap for %s", rs.Name)
	}
	if err := r.createOrUpdateConfigMap(ctx, cr, cm); err != nil {
		return errors.Wrapf(err, "reconcile mongot ConfigMap %s", cm.Name)
	}

	svc := vectorsearch.Service(cr, rs)
	if err := setControllerReference(cr, svc, r.scheme); err != nil {
		return errors.Wrapf(err, "set owner ref for Service %s", svc.Name)
	}
	if err := r.createOrUpdateSvc(ctx, cr, svc, false); err != nil {
		return errors.Wrapf(err, "reconcile mongot Service %s", svc.Name)
	}

	return errors.Wrap(r.reconcileSearchStatefulSet(ctx, cr, rs), "reconcile mongot StatefulSet")
}

// reconcileSearchStatefulSet applies the mongot StatefulSet of rs. mongot is
// not a replica set member, so none of the member steps (claim templates for
// logs and journal, PDB, smart update, shrink) apply to it.
func (r *ReconcilePerconaServerMongoDB) reconcileSearchStatefulSet(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) error {
	log := logf.FromContext(ctx)

	sts, err := r.getSearchStatefulSet(ctx, cr, rs)
	if err != nil {
		return errors.Wrapf(err, "get mongot StatefulSet for replset %s", rs.Name)
	}

	if _, ok := sts.Annotations[api.AnnotationRestoreInProgress]; ok {
		log.V(1).Info("Restore in progress, skipping reconciliation of statefulset", "name", sts.Name)
		return nil
	}

	if err := r.reconcileSearchPVCs(ctx, cr, sts, rs); err != nil {
		return errors.Wrapf(err, "reconcile PVCs for %s", sts.Name)
	}

	// reconcilePVCs may have set the resize annotation, which the local object doesn't have
	current := new(appsv1.StatefulSet)
	err = r.client.Get(ctx, types.NamespacedName{Name: sts.Name, Namespace: sts.Namespace}, current)
	switch {
	case err == nil:
		if _, ok := current.Annotations[api.AnnotationPVCResizeInProgress]; ok {
			log.V(1).Info("PVC resize in progress, skipping reconciliation of statefulset", "name", sts.Name)
			return nil
		}
	case k8serrors.IsNotFound(err) && sts.ResourceVersion != "":
		log.V(1).Info("statefulset deleted for PVC resize, recreating it on the next reconcile", "name", sts.Name)
		return nil
	}

	delete(sts.Annotations, api.AnnotationPVCResizeInProgress)

	return errors.Wrapf(r.createOrUpdate(ctx, sts), "update StatefulSet %s", sts.Name)
}

// reconcileSearchPVCs keeps the mongot data PVCs of rs in line with the search storage spec.
func (r *ReconcilePerconaServerMongoDB) reconcileSearchPVCs(ctx context.Context, cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet, rs *api.ReplsetSpec) error {
	storage := rs.SearchStorage(cr)
	if storage == nil || storage.PersistentVolumeClaim.PersistentVolumeClaimSpec == nil {
		return nil
	}

	// A copy: autoscaling mirrors the new size into the spec it is handed, and
	// the cluster-wide search storage is shared by every replset.
	pvcSpec := storage.PersistentVolumeClaim.DeepCopy()
	ls := naming.SearchLabels(cr, rs)
	claimName := vectorsearch.DataVolumeName

	if err := r.fixVolumeLabels(ctx, sts, ls, claimName, *pvcSpec); err != nil {
		return errors.Wrap(err, "fix volume labels")
	}

	if err := r.reconcileStorageAutoscaling(ctx, cr, sts, claimName, pvcSpec, ls,
		r.searchStorageWriter(cr, rs.Name)); err != nil {
		logf.FromContext(ctx).Error(err, "failed to reconcile storage autoscaling", "statefulset", sts.Name)
	}

	volumeClaimTemplates, err := r.resizeVolumesIfNeeded(ctx, cr, sts, ls, claimName, *pvcSpec)
	if err != nil {
		return errors.Wrap(err, "resize volumes if needed")
	}
	sts.Spec.VolumeClaimTemplates = volumeClaimTemplates

	return nil
}

func (r *ReconcilePerconaServerMongoDB) getSearchStatefulSet(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) (*appsv1.StatefulSet, error) {
	cm, err := vectorsearch.ConfigMap(cr, rs)
	if err != nil {
		return nil, errors.Wrapf(err, "build mongot ConfigMap for %s", rs.Name)
	}
	configHash, err := psmdbconfig.HashConfigMap(cm)
	if err != nil {
		return nil, errors.Wrapf(err, "hash mongot ConfigMap %s", cm.Name)
	}
	sslAnnotations, err := r.sslAnnotation(ctx, cr.DeepCopy() /* sslAnnotation mutates status conditions */)
	if err != nil {
		return nil, errors.Wrap(err, "get ssl annotations")
	}

	sts := vectorsearch.StatefulSet(cr, rs, r.initImage, configHash, sslAnnotations)
	current := new(appsv1.StatefulSet)
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(sts), current); err == nil {
		sts.Annotations = current.Annotations
		if value, ok := current.Spec.Template.Annotations[naming.AnnotationKubectlRestartedAt]; ok {
			sts.Spec.Template.Annotations[naming.AnnotationKubectlRestartedAt] = value
		}
	} else if !k8serrors.IsNotFound(err) {
		return nil, errors.Wrap(err, "get mongot StatefulSet")
	}
	if _, ok := current.Spec.Template.Annotations[naming.AnnotationKubectlRestartedAt]; !ok {
		if value, ok := cr.Annotations[api.AnnotationPreservedRestartedAt(sts.Name)]; ok {
			sts.Spec.Template.Annotations[naming.AnnotationKubectlRestartedAt] = value
		}
	}
	if err := setControllerReference(cr, sts, r.scheme); err != nil {
		return nil, errors.Wrapf(err, "set owner ref for StatefulSet %s", sts.Name)
	}
	return sts, nil
}

// deleteSearch removes any mongot StatefulSet, Service, and ConfigMap
// previously created for this replset/shard. Order: StatefulSet first
// (so the pod stops referencing the Service and ConfigMap), then
// Service, then ConfigMap. NotFound is treated as success — the
// caller is reconciling toward "absent".
func (r *ReconcilePerconaServerMongoDB) deleteSearch(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) error {
	ns := cr.Namespace
	sts := &appsv1.StatefulSet{Name: naming.SearchStatefulSetName(cr, rs), Namespace: ns}
	svc := &corev1.Service{Name: naming.SearchServiceName(cr, rs), Namespace: ns}
	cm := &corev1.ConfigMap{Name: naming.SearchConfigMapName(cr, rs), Namespace: ns}

	if err := k8sutils.DeleteIfExists(ctx, r.client, sts); err != nil {
		return errors.Wrapf(err, "delete StatefulSet %s", sts.Name)
	}
	if err := k8sutils.DeleteIfExists(ctx, r.client, svc); err != nil {
		return errors.Wrapf(err, "delete Service %s", svc.Name)
	}
	if err := k8sutils.DeleteIfExists(ctx, r.client, cm); err != nil {
		return errors.Wrapf(err, "delete ConfigMap %s", cm.Name)
	}

	return nil
}

// searchStatus returns the SearchStatus for one replset/shard's mongot
// group. It reads the <cluster>-<rs>-search StatefulSet and the pods
// behind it; the state machine mirrors rsStatus: AppStateInit while
// not all replicas are ready, AppStateReady once every replica's
// containers are ready, AppStateStopping / AppStatePaused when the
// cluster is paused. NotFound on the StatefulSet (creation in flight)
// also returns AppStateInit.
func (r *ReconcilePerconaServerMongoDB) searchStatus(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) (api.SearchStatus, error) {
	sts := &appsv1.StatefulSet{}
	name := naming.SearchStatefulSetName(cr, rs)
	if err := r.client.Get(ctx, types.NamespacedName{Name: name, Namespace: cr.Namespace}, sts); err != nil {
		if k8serrors.IsNotFound(err) {
			return api.SearchStatus{Status: api.AppStateInit}, nil
		}
		return api.SearchStatus{}, errors.Wrapf(err, "get statefulset %s", name)
	}

	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, &client.ListOptions{
		Namespace:     cr.Namespace,
		LabelSelector: labels.SelectorFromSet(naming.SearchLabels(cr, rs)),
	}); err != nil {
		return api.SearchStatus{}, errors.Wrapf(err, "list pods for %s", name)
	}

	status := api.SearchStatus{
		Size:   *sts.Spec.Replicas,
		Status: api.AppStateInit,
	}

	for _, pod := range pods.Items {
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			continue
		}

		for _, cntr := range pod.Status.ContainerStatuses {
			if cntr.State.Waiting != nil && cntr.State.Waiting.Message != "" {
				status.Message += cntr.Name + ": " + cntr.State.Waiting.Message + "; "
			}
		}

		for _, cond := range pod.Status.Conditions {
			switch cond.Type {
			case corev1.ContainersReady:
				if cond.Status == corev1.ConditionTrue {
					status.Ready++
				}
			case corev1.PodScheduled:
				if cond.Reason == corev1.PodReasonUnschedulable &&
					cond.LastTransitionTime.Time.Before(time.Now().Add(-1*time.Minute)) {
					status.Status = api.AppStateError
					status.Message = cond.Message
				}
			}
		}
	}

	if status.Ready > status.Size {
		status.Ready = status.Size
	}

	switch {
	case cr.Spec.Pause && status.Ready > 0:
		status.Status = api.AppStateStopping
	case cr.Spec.Pause:
		status.Status = api.AppStatePaused
	case status.Ready > 0 && status.Size == status.Ready:
		status.Status = api.AppStateReady
	}

	return status, nil
}

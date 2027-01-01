package perconaservermongodb

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/k8s"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/vectorsearch"
	"github.com/percona/percona-server-mongodb-operator/pkg/util"
)

func (r *ReconcilePerconaServerMongoDB) reconcilePVCs(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	sts *appsv1.StatefulSet,
	group membergroup.Group,
) error {
	if !group.DataBearing || group.VolumeSpec == nil ||
		group.VolumeSpec.PersistentVolumeClaim.PersistentVolumeClaimSpec == nil {
		return nil
	}

	ls := group.Labels
	claimName := config.MongodDataVolClaimName
	pvcSpec := &group.VolumeSpec.PersistentVolumeClaim

	if err := r.fixVolumeLabels(ctx, sts, ls, claimName, *pvcSpec); err != nil {
		return errors.Wrap(err, "fix volume labels")
	}

	// autoscaling grows the request in the spec, which the resize below applies
	if err := r.reconcileStorageAutoscaling(ctx, cr, sts, claimName, pvcSpec, ls,
		r.groupStorageWriter(cr, group, claimName)); err != nil {
		logf.FromContext(ctx).Error(err, "failed to reconcile storage autoscaling", "statefulset", sts.Name)
	}

	volumeClaimTemplates, err := r.resizeVolumesIfNeeded(ctx, cr, sts, ls, claimName, *pvcSpec)
	if err != nil {
		return errors.Wrap(err, "resize volumes if needed")
	}
	sts.Spec.VolumeClaimTemplates = volumeClaimTemplates

	if err := r.reconcileExtraPVCs(ctx, cr, sts, group, config.MongodLogVolClaimName, group.LogStorage); err != nil {
		return errors.Wrap(err, "reconcile log PVCs")
	}

	if err := r.reconcileExtraPVCs(ctx, cr, sts, group, config.MongodJournalVolClaimName, group.JournalStorage); err != nil {
		return errors.Wrap(err, "reconcile journal PVCs")
	}

	return nil
}

func dataClaimName(component string) string {
	if component == naming.ComponentSearch {
		return vectorsearch.DataVolumeName
	}
	return config.MongodDataVolClaimName
}

var (
	errExtraPVCShrink     = errors.New("shrinking is not supported")
	errMissingStorageSpec = errors.New("missing storage spec")
)

// reconcileExtraPVCs keeps the PVCs of a non-data claim in sync with the CR.
// Shrinking is not supported.
func (r *ReconcilePerconaServerMongoDB) reconcileExtraPVCs(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	sts *appsv1.StatefulSet,
	group membergroup.Group,
	claimName string,
	pvcSpec *psmdbv1.PVCSpec,
) error {
	if pvcSpec == nil || pvcSpec.PersistentVolumeClaimSpec == nil {
		return nil
	}

	if !group.DataBearing {
		return nil
	}

	ls := group.Labels

	if _, ok := cr.GetPVCShrinkState(sts.Name); ok {
		return nil
	}

	if _, ok := sts.Annotations[psmdbv1.AnnotationPVCResizeInProgress]; ok && resizingClaim(sts) != claimName {
		return nil
	}

	if err := r.fixVolumeLabels(ctx, sts, ls, claimName, *pvcSpec); err != nil {
		return errors.Wrapf(err, "fix %s volume labels", claimName)
	}

	if err := r.reconcileStorageAutoscaling(ctx, cr, sts, claimName, pvcSpec, ls,
		r.groupStorageWriter(cr, group, claimName)); err != nil {
		logf.FromContext(ctx).Error(err, "failed to reconcile storage autoscaling", "statefulset", sts.Name, "claim", claimName)
	}

	if cr.Spec.IsExternalVolumeAutoscalingEnabled() {
		return nil
	}

	pvcList := &corev1.PersistentVolumeClaimList{}
	if err := r.client.List(ctx, pvcList, &client.ListOptions{
		Namespace:     sts.Namespace,
		LabelSelector: labels.SelectorFromSet(ls),
	}); err != nil {
		return errors.Wrap(err, "list PVCs")
	}

	requested := pvcSpec.Resources.Requests[corev1.ResourceStorage]
	actual := maxPVCCapacity(pvcList.Items, claimName, sts)

	if !actual.IsZero() && requested.Cmp(actual) < 0 {
		if err := r.revertVolumeTemplate(ctx, cr, sts, claimName, actual); err != nil {
			return errors.Wrapf(err, "revert %s volume template for sts/%s", claimName, sts.Name)
		}
		return errors.Wrapf(errExtraPVCShrink, "%s: requested storage (%s) is less than actual storage (%s)", claimName, requested.String(), actual.String())
	}

	volumeClaimTemplates, err := r.resizeVolumesIfNeeded(ctx, cr, sts, ls, claimName, *pvcSpec)
	if err != nil {
		return err
	}
	sts.Spec.VolumeClaimTemplates = volumeClaimTemplates

	return nil
}

// resizingClaim returns the claim whose resize is tracked on sts. Resizes started
// before the claim was recorded belong to the data claim.
func resizingClaim(sts *appsv1.StatefulSet) string {
	if claim := sts.Annotations[psmdbv1.AnnotationPVCResizeClaim]; claim != "" {
		return claim
	}
	return dataClaimName(sts.Labels[naming.LabelKubernetesComponent])
}

// pvcPodName returns the pod owning a StatefulSet-created claim of the given
// template, and reports whether the claim belongs to that StatefulSet at all.
func pvcPodName(claimName, pvcName string, sts *appsv1.StatefulSet) (string, bool) {
	ordinal, ok := strings.CutPrefix(pvcName, claimName+"-"+sts.Name+"-")
	if !ok {
		return "", false
	}
	if _, err := strconv.Atoi(ordinal); err != nil {
		return "", false
	}

	return sts.Name + "-" + ordinal, true
}

func validatePVCName(claimName string, pvc corev1.PersistentVolumeClaim, sts *appsv1.StatefulSet) bool {
	_, ok := pvcPodName(claimName, pvc.Name, sts)

	return ok
}

func maxPVCCapacity(pvcs []corev1.PersistentVolumeClaim, claimName string, sts *appsv1.StatefulSet) resource.Quantity {
	var max resource.Quantity
	for _, pvc := range pvcs {
		if !validatePVCName(claimName, pvc, sts) {
			continue
		}
		if pvc.Status.Capacity != nil && pvc.Status.Capacity.Storage() != nil {
			if max.IsZero() || pvc.Status.Capacity.Storage().Cmp(max) > 0 {
				max = *pvc.Status.Capacity.Storage()
			}
		}
	}
	return max
}

func isPVCExpansionInProgress(pvcs []corev1.PersistentVolumeClaim, claimName string, sts *appsv1.StatefulSet) (string, bool) {
	for _, pvc := range pvcs {
		if !validatePVCName(claimName, pvc, sts) {
			continue
		}
		for _, cond := range pvc.Status.Conditions {
			if cond.Status != corev1.ConditionTrue {
				continue
			}
			if cond.Type == corev1.PersistentVolumeClaimResizing ||
				cond.Type == corev1.PersistentVolumeClaimFileSystemResizePending {
				return pvc.Name, true
			}
		}
		if pvc.Spec.Resources.Requests != nil && pvc.Status.Capacity != nil {
			specSize := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
			statusSize := pvc.Status.Capacity[corev1.ResourceStorage]
			if specSize.Cmp(statusSize) > 0 {
				return pvc.Name, true
			}
		}
	}
	return "", false
}

// resizeVolumesIfNeeded returns the desired claim templates after resize handling,
// including any storage size reverted on failure.
func (r *ReconcilePerconaServerMongoDB) resizeVolumesIfNeeded(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	sts *appsv1.StatefulSet,
	ls map[string]string,
	claimName string,
	pvcSpec psmdbv1.PVCSpec,
) ([]corev1.PersistentVolumeClaim, error) {
	origSts := sts
	desiredVolumeClaimTemplates := func() []corev1.PersistentVolumeClaim {
		if ls[naming.LabelKubernetesComponent] == naming.ComponentSearch {
			return vectorsearch.VolumeClaimTemplates(cr, cr.Spec.Replset(ls[naming.LabelKubernetesReplset]))
		}
		return origSts.Spec.VolumeClaimTemplates
	}

	if cr.Spec.IsExternalVolumeAutoscalingEnabled() {
		return desiredVolumeClaimTemplates(), nil
	}

	// Check if a shrink operation is already in progress for this STS.
	if state, ok := cr.GetPVCShrinkState(sts.Name); ok {
		if err := r.shrinkVolumesIfNeeded(ctx, cr, sts, ls, claimName, pvcSpec, state); err != nil {
			return nil, err
		}
		return desiredVolumeClaimTemplates(), nil
	}

	log := logf.FromContext(ctx).WithName("PVCResize").WithValues("sts", sts.Name)

	pvcList := &corev1.PersistentVolumeClaimList{}
	err := r.client.List(ctx, pvcList, &client.ListOptions{
		Namespace:     sts.Namespace,
		LabelSelector: labels.SelectorFromSet(ls),
	})
	if err != nil {
		return nil, errors.Wrap(err, "list PVCs")
	}

	if len(pvcList.Items) == 0 {
		return desiredVolumeClaimTemplates(), nil
	}

	podList := corev1.PodList{}
	if err := r.client.List(ctx, &podList, client.InNamespace(cr.Namespace), client.MatchingLabels(ls)); err != nil {
		return nil, errors.Wrap(err, "list pods")
	}

	podNames := make([]string, 0, len(podList.Items))
	for _, pod := range podList.Items {
		podNames = append(podNames, pod.Name)
	}

	pvcsToUpdate := make([]string, 0, len(pvcList.Items))
	for _, pvc := range pvcList.Items {
		if !validatePVCName(claimName, pvc, sts) {
			continue
		}

		podName := pvc.Name[len(claimName)+1:]
		if !slices.Contains(podNames, podName) {
			continue
		}

		pvcsToUpdate = append(pvcsToUpdate, pvc.Name)
	}

	var actual resource.Quantity
	for _, pvc := range pvcList.Items {
		// only the PVCs we would resize count: a PVC kept from a member that was
		// scaled away has no pod to resize it, so it never grows, and including
		// it would hold actual below requested forever
		if !slices.Contains(pvcsToUpdate, pvc.Name) {
			continue
		}

		if pvc.Status.Capacity == nil || pvc.Status.Capacity.Storage() == nil {
			continue
		}

		// we need to find the smallest size among them
		// since it indicates a resize operation is failed
		if actual.IsZero() || pvc.Status.Capacity.Storage().Cmp(actual) < 0 {
			actual = *pvc.Status.Capacity.Storage()
		}
	}

	if actual.IsZero() {
		return desiredVolumeClaimTemplates(), nil
	}

	sts = sts.DeepCopy()
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
		if k8serrors.IsNotFound(err) {
			return desiredVolumeClaimTemplates(), nil
		}
		return nil, errors.Wrapf(err, "get statefulset %s", client.ObjectKeyFromObject(sts))
	}

	var volumeTemplate corev1.PersistentVolumeClaim
	for _, vct := range sts.Spec.VolumeClaimTemplates {
		if vct.Name == claimName {
			volumeTemplate = vct
		}
	}

	requested := pvcSpec.Resources.Requests[corev1.ResourceStorage]
	configured := volumeTemplate.Spec.Resources.Requests[corev1.ResourceStorage]

	if sts.Annotations[psmdbv1.AnnotationPVCResizeInProgress] != "" {
		// The annotation is per statefulset, so a resize of another claim must not
		// be adopted here: it would delete the statefulset mid-resize.
		if resizingClaim(sts) != claimName {
			return desiredVolumeClaimTemplates(), nil
		}

		resizeStartedAt, err := time.Parse(time.RFC3339, sts.Annotations[psmdbv1.AnnotationPVCResizeInProgress])
		if err != nil {
			return nil, errors.Wrap(err, "parse annotation")
		}

		updatedPVCs := 0
		for _, pvc := range pvcList.Items {
			if !slices.Contains(pvcsToUpdate, pvc.Name) {
				continue
			}

			if pvc.Status.Capacity.Storage().Cmp(requested) >= 0 {
				updatedPVCs++
				log.Info("PVC resize finished", "name", pvc.Name, "size", pvc.Status.Capacity.Storage())
				continue
			}

			for _, condition := range pvc.Status.Conditions {
				if condition.Status != corev1.ConditionTrue {
					continue
				}

				switch condition.Type {
				case corev1.PersistentVolumeClaimResizing, corev1.PersistentVolumeClaimFileSystemResizePending:
					log.V(1).Info(condition.Message, "pvc", pvc.Name, "type", condition.Type, "lastTransitionTime", condition.LastTransitionTime)
					log.Info("PVC resize in progress", "pvc", pvc.Name, "lastTransitionTime", condition.LastTransitionTime)
				}
			}

			events := &eventsv1.EventList{}
			if err := r.client.List(ctx, events, &client.ListOptions{
				Namespace:     sts.Namespace,
				FieldSelector: fields.SelectorFromSet(map[string]string{"regarding.name": pvc.Name}),
			}); err != nil {
				return nil, errors.Wrapf(err, "list events for pvc/%s", pvc.Name)
			}

			for _, event := range events.Items {
				eventTime := event.EventTime.Time
				if event.EventTime.IsZero() {
					eventTime = event.DeprecatedFirstTimestamp.Time
				}

				if eventTime.Before(resizeStartedAt) {
					continue
				}

				switch event.Reason {
				case "Resizing", "ExternalExpanding", "FileSystemResizeRequired":
					log.Info("PVC resize in progress", "pvc", pvc.Name, "reason", event.Reason, "message", event.Note)
				case "FileSystemResizeSuccessful":
					log.Info("PVC resize completed", "pvc", pvc.Name, "reason", event.Reason, "message", event.Note)
				case "VolumeResizeFailed":
					// the external resizer retries transient CSI errors, so the resize can still succeed
					if strings.Contains(event.Note, "DeadlineExceeded") || strings.Contains(event.Note, "Unavailable") {
						log.Info("PVC resize failed with a retriable error, waiting for retry", "pvc", pvc.Name, "message", event.Note)
						continue
					}

					log.Error(nil, "PVC resize failed", "pvc", pvc.Name, "reason", event.Reason, "message", event.Note)

					if err := r.handlePVCResizeFailure(ctx, cr, sts, claimName, configured); err != nil {
						return nil, err
					}

					return nil, errors.Errorf("volume resize failed: %s", event.Note)
				}
			}
		}

		if updatedPVCs == len(pvcsToUpdate) {
			log.Info("Deleting statefulset")

			if err := r.deleteStatefulSetForResize(ctx, cr, sts); err != nil {
				return nil, err
			}

			log.Info("PVC resize completed")

			return desiredVolumeClaimTemplates(), nil
		}
	}

	if requested.Cmp(actual) < 0 {
		if cr.Spec.IsVolumeShrinkEnabled() {
			if ls[naming.LabelKubernetesComponent] == naming.ComponentSearch {
				if err := r.revertVolumeTemplate(ctx, cr, sts, claimName, configured); err != nil {
					return nil, errors.Wrapf(err, "revert volume template for sts/%s", sts.Name)
				}
				return nil, errors.New("volume shrinking is not supported for search")
			}
			err := r.shrinkVolumesIfNeeded(ctx, cr, sts, ls, claimName, pvcSpec, psmdbv1.PVCShrinkState{})
			// Always align the original STS VolumeClaimTemplate with the actual
			// PVC size so that createOrUpdate (which runs after reconcilePVCs)
			// does not attempt to change the immutable VCT field.
			for i := range origSts.Spec.VolumeClaimTemplates {
				if origSts.Spec.VolumeClaimTemplates[i].Name == claimName {
					origSts.Spec.VolumeClaimTemplates[i].Spec.Resources.Requests[corev1.ResourceStorage] = actual
					break
				}
			}
			if err != nil {
				return nil, err
			}
			return desiredVolumeClaimTemplates(), nil
		}
		if configured.Cmp(requested) == 0 {
			return desiredVolumeClaimTemplates(), nil
		}
		if configured.Cmp(requested) < 0 {
			log.Info("Deleting statefulset with stale volume claim template")

			if err := r.deleteStatefulSetForResize(ctx, cr, sts); err != nil {
				return nil, err
			}
			return desiredVolumeClaimTemplates(), nil
		}
		if err := r.revertVolumeTemplate(ctx, cr, sts, claimName, configured); err != nil {
			return nil, errors.Wrapf(err, "revert volume template for sts/%s", sts.Name)
		}
		if cr.Spec.IsVolumeExpansionEnabled() {
			return nil, errors.Errorf("requested storage (%s) is less than actual storage (%s)", requested.String(), actual.String())
		}
	}
	if requested.Cmp(actual) == 0 {
		if configured.Cmp(requested) != 0 {
			log.Info("Deleting statefulset with stale volume claim template")

			if err := r.deleteStatefulSetForResize(ctx, cr, sts); err != nil {
				return nil, err
			}
		}
		return desiredVolumeClaimTemplates(), nil
	}

	if cr.CompareVersion("1.18.0") >= 0 && !cr.Spec.IsVolumeExpansionEnabled() {
		// If expansion is disabled we should keep the old value
		pvcSpec.Resources.Requests[corev1.ResourceStorage] = configured
		return desiredVolumeClaimTemplates(), nil
	}

	err = k8s.AnnotateObject(ctx, r.client, sts, map[string]string{
		psmdbv1.AnnotationPVCResizeInProgress: metav1.Now().Format(time.RFC3339),
		psmdbv1.AnnotationPVCResizeClaim:      claimName,
	})
	if err != nil {
		return nil, errors.Wrap(err, "annotate psmdb")
	}

	log.Info("Resizing PVCs", "requested", requested, "actual", actual, "pvcList", strings.Join(pvcsToUpdate, ","))

	for _, pvc := range pvcList.Items {
		if !slices.Contains(pvcsToUpdate, pvc.Name) {
			continue
		}

		// Re-read the PVC to get the latest resourceVersion before updating,
		// as it may have been modified since the initial list (e.g. by fixVolumeLabels
		// or by the Kubernetes PVC controller).
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(&pvc), &pvc); err != nil {
			return nil, errors.Wrapf(err, "get persistentvolumeclaim/%s", pvc.Name)
		}

		if pvc.Status.Capacity.Storage().Cmp(requested) == 0 {
			log.V(1).Info("PVC already resized", "name", pvc.Name, "actual", pvc.Status.Capacity.Storage(), "requested", requested)
			continue
		}

		current := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		alreadyRequested := current.Cmp(requested) == 0

		if alreadyRequested {
			log.V(1).Info("PVC resize already requested", "name", pvc.Name, "requested", requested)
		} else {
			log.Info("Resizing PVC", "name", pvc.Name, "actual", pvc.Status.Capacity.Storage(), "requested", requested)
		}

		pvc.Spec.Resources.Requests[corev1.ResourceStorage] = requested

		if err := r.client.Update(ctx, &pvc); err != nil {
			switch {
			case strings.Contains(err.Error(), "exceeded quota"):
				log.Error(err, "PVC resize failed", "reason", "ExceededQuota", "message", err.Error())

				if err := r.handlePVCResizeFailure(ctx, cr, sts, claimName, configured); err != nil {
					return nil, err
				}

				return desiredVolumeClaimTemplates(), nil
			case strings.Contains(err.Error(), "the storageclass that provisions the pvc must support resize"):
				log.Error(err, "PVC resize failed", "reason", "StorageClassNotSupportResize", "message", err.Error())

				if err := r.handlePVCResizeFailure(ctx, cr, sts, claimName, configured); err != nil {
					return nil, err
				}

				return desiredVolumeClaimTemplates(), nil
			default:
				return nil, errors.Wrapf(err, "update persistentvolumeclaim/%s", pvc.Name)
			}
		}

		if !alreadyRequested {
			log.Info("PVC resize started", "pvc", pvc.Name, "requested", requested)
		}
	}

	return desiredVolumeClaimTemplates(), nil
}

func (r *ReconcilePerconaServerMongoDB) deleteStatefulSetForResize(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	sts *appsv1.StatefulSet,
	opts ...client.DeleteOption,
) error {
	if restartedAtValue, exists := sts.Spec.Template.Annotations[naming.AnnotationKubectlRestartedAt]; exists {
		orig := cr.DeepCopy()
		if cr.Annotations == nil {
			cr.Annotations = make(map[string]string)
		}
		cr.Annotations[psmdbv1.AnnotationPreservedRestartedAt(sts.Name)] = restartedAtValue
		if err := r.patchCR(ctx, cr, orig); err != nil {
			cr.Annotations = orig.Annotations
			return errors.Wrap(err, "preserve restartedAt annotation")
		}
	}

	// a conflict means a precondition in opts failed: sts was already replaced
	err := k8s.OrphanDeleteStatefulSet(ctx, r.client, sts, opts...)
	if k8serrors.IsNotFound(err) || k8serrors.IsConflict(err) {
		return nil
	}
	return err
}

func (r *ReconcilePerconaServerMongoDB) handlePVCResizeFailure(ctx context.Context, cr *psmdbv1.PerconaServerMongoDB, sts *appsv1.StatefulSet, claimName string, originalSize resource.Quantity) error {
	if err := r.revertVolumeTemplate(ctx, cr, sts, claimName, originalSize); err != nil {
		return errors.Wrapf(err, "revert volume template for sts/%s", sts.Name)
	}

	if err := k8s.DeannotateObject(ctx, r.client, sts, psmdbv1.AnnotationPVCResizeInProgress); err != nil {
		return errors.Wrapf(err, "deannotate psmdb/%s", cr.Name)
	}

	if err := k8s.DeannotateObject(ctx, r.client, sts, psmdbv1.AnnotationPVCResizeClaim); err != nil {
		return errors.Wrapf(err, "deannotate psmdb/%s", cr.Name)
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) revertVolumeTemplate(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	sts *appsv1.StatefulSet,
	claimName string,
	originalSize resource.Quantity,
) error {
	log := logf.FromContext(ctx)

	component, ok := sts.Labels[naming.LabelKubernetesComponent]
	if !ok {
		return errors.New("missing component label")
	}

	switch component {
	case naming.ComponentMongos:
		log.Info("Reverting volume template for mongos", "originalSize", originalSize)
		return r.writeMongosLogStorageRequest(ctx, cr, originalSize)
	}

	rsName, ok := sts.Labels[naming.LabelKubernetesReplset]
	if !ok {
		return errors.New("missing replset label")
	}

	if component == naming.ComponentSearch {
		log.Info("Reverting volume template for search", "replset", rsName, "originalSize", originalSize)
		return r.writeSearchStorageRequest(ctx, cr, rsName, originalSize)
	}

	rs := cr.Spec.Replset(rsName)
	if rs == nil {
		return errors.Errorf("replset %s not found in cr", rsName)
	}

	set, err := membergroup.Resolve(cr, rs)
	if err != nil {
		return errors.Wrapf(err, "resolve member groups for replset %s", rsName)
	}
	group, ok := set.GetByComponent(component)
	if !ok {
		return errors.Errorf("no member group for component %s in replset %s", component, rsName)
	}
	if !group.DataBearing {
		return errors.Errorf("group %s of replset %s has no data volume", group.Name, rsName)
	}

	log.Info("Reverting volume template",
		"replset", rsName, "group", group.Name, "claim", claimName, "originalSize", originalSize)

	// Rollback obeys the same ownership rule as expansion: it writes the
	// owning group's storage.
	return r.writeGroupStorageRequest(ctx, cr, group.Source, claimName, originalSize, storageRevert)
}

type shrinkContext struct {
	cr        *psmdbv1.PerconaServerMongoDB
	sts       *appsv1.StatefulSet
	ls        map[string]string
	claimName string
	pvcSpec   psmdbv1.PVCSpec
	component string
	replset   *psmdbv1.ReplsetSpec
	// set and group are the member groups of the replset and the one the
	// StatefulSet belongs to; nil for mongos.
	set           *membergroup.Set
	group         *membergroup.Group
	isRSComponent bool
	// needsStepdown is true for groups that may hold the primary. Whether
	// one of this group's pods actually does is decided in the preflight.
	needsStepdown bool
	// waitingFor is the reason recorded before this reconcile; a Warning is emitted only when it changes.
	waitingFor string
}

const shrinkStepDownSeconds = 60

// newShrinkContext gathers what the shrink phases need to know about the
// StatefulSet being shrunk.
func newShrinkContext(
	cr *psmdbv1.PerconaServerMongoDB,
	sts *appsv1.StatefulSet,
	ls map[string]string,
	claimName string,
	pvcSpec psmdbv1.PVCSpec,
) (shrinkContext, error) {
	component, ok := sts.Labels[naming.LabelKubernetesComponent]
	if !ok {
		return shrinkContext{}, errors.New("missing component label")
	}

	replsetName, _ := sts.Labels[naming.LabelKubernetesReplset]
	var replset *psmdbv1.ReplsetSpec
	if replsetName != "" {
		replset = cr.Spec.Replset(replsetName)
	}

	sc := shrinkContext{
		cr:            cr,
		sts:           sts,
		ls:            ls,
		claimName:     claimName,
		pvcSpec:       pvcSpec,
		component:     component,
		replset:       replset,
		isRSComponent: component != naming.ComponentMongos,
	}

	// A custom instances[] group's component label is its own name, so whether
	// it can hold the primary comes from its resolved member configuration.
	if sc.isRSComponent && replset != nil {
		set, err := membergroup.Resolve(cr, replset)
		if err != nil {
			return shrinkContext{}, errors.Wrapf(err, "resolve member groups for %s", replset.Name)
		}
		group, ok := set.GetByLabels(sts.Labels)
		if !ok {
			return shrinkContext{}, errors.Errorf("no member group of %s matches statefulset %s", replset.Name, sts.Name)
		}
		sc.set = set
		sc.group = &group
		sc.needsStepdown = group.PrimaryEligible
	}

	return sc, nil
}

func (r *ReconcilePerconaServerMongoDB) shrinkVolumesIfNeeded(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	sts *appsv1.StatefulSet,
	ls map[string]string,
	claimName string,
	pvcSpec psmdbv1.PVCSpec,
	state psmdbv1.PVCShrinkState,
) error {
	sc, err := newShrinkContext(cr, sts, ls, claimName, pvcSpec)
	sc.waitingFor = state.WaitingFor
	if err != nil {
		return err
	}

	// Route to the correct phase
	switch state.Phase {
	case "":
		pvcList := corev1.PersistentVolumeClaimList{}
		if err := r.client.List(ctx, &pvcList, client.InNamespace(cr.Namespace), client.MatchingLabels(ls)); err != nil {
			return errors.Wrap(err, "list pvcs for shrink")
		}
		if pvcName, expanding := isPVCExpansionInProgress(pvcList.Items, claimName, sts); expanding {
			logf.FromContext(ctx).WithName("PVCShrink").Info("PVC expansion still in progress, deferring shrink", "sts", sts.Name, "pvc", pvcName)
			return nil
		}
		actual := maxPVCCapacity(pvcList.Items, claimName, sts)
		requested := pvcSpec.Resources.Requests[corev1.ResourceStorage]
		return r.shrinkPreflight(ctx, sc, requested, actual)
	case "secondaries":
		return r.shrinkProcessPods(ctx, sc, state, false)
	case "stepdown":
		return r.shrinkStepdown(ctx, sc, state)
	case "primary":
		return r.shrinkProcessPods(ctx, sc, state, true)
	default:
		return errors.Errorf("unknown shrink phase: %s", state.Phase)
	}
}

func (r *ReconcilePerconaServerMongoDB) shrinkPreflight(
	ctx context.Context,
	sc shrinkContext,
	requested resource.Quantity,
	actual resource.Quantity,
) error {
	log := logf.FromContext(ctx).WithName("PVCShrink").WithValues("sts", sc.sts.Name)

	// revertVCT sets the VolumeClaimTemplate size back to the actual PVC size
	// in the in-memory STS object. This prevents createOrUpdate from attempting
	// to change the immutable VolumeClaimTemplate when the shrink is deferred.
	revertVCT := func() {
		for i := range sc.sts.Spec.VolumeClaimTemplates {
			if sc.sts.Spec.VolumeClaimTemplates[i].Name == sc.claimName {
				sc.sts.Spec.VolumeClaimTemplates[i].Spec.Resources.Requests[corev1.ResourceStorage] = actual
				break
			}
		}
	}

	clusterReady := sc.cr.Status.State == psmdbv1.AppStateReady ||
		(sc.cr.Status.State == psmdbv1.AppStateInit && sc.cr.IsPVCShrinkInProgress())
	if !clusterReady {
		log.Info("PVC shrink waiting for cluster to be ready", "state", string(sc.cr.Status.State))
		revertVCT()
		return nil
	}

	// The preflight compares the spec with the live replset, so the previous
	// reconcile must have applied the current spec first.
	if sc.cr.Status.ObservedGeneration != sc.cr.Generation {
		log.Info("PVC shrink waiting for the current spec to be applied")
		revertVCT()
		return nil
	}

	// Health checks of two statefulsets can see the same heartbeats and replace a member of each at once.
	other, err := shrinkingReplsetStatefulSet(sc)
	if err != nil {
		revertVCT()
		return err
	}
	if other != "" {
		log.Info("PVC shrink waiting for shrink of another statefulset in the replset", "other", other)
		revertVCT()
		return nil
	}

	isBackup, err := r.isBackupRunning(ctx, sc.cr)
	if err != nil {
		return errors.Wrap(err, "check active backups")
	}
	if isBackup {
		log.Info("PVC shrink waiting for backup to complete")
		revertVCT()
		return nil
	}

	isRestore, err := r.isRestoreRunning(ctx, sc.cr)
	if err != nil {
		return errors.Wrap(err, "check active restores")
	}
	if isRestore {
		log.Info("PVC shrink waiting for restore to complete")
		revertVCT()
		return nil
	}

	if r.newPBM != nil {
		hasActiveJobs, err := backup.HasActiveJobs(ctx, r.newPBM, r.client, sc.cr, backup.Job{}, backup.NotPITRLock)
		if err != nil {
			return errors.Wrap(err, "check active backup jobs")
		}
		if hasActiveJobs {
			log.Info("PVC shrink waiting for active backup jobs to complete")
			revertVCT()
			return nil
		}
	}

	// Reject a replica set with a single data-bearing member: it has no sync
	// source for the initial sync. Sibling groups count, since any data-bearing
	// member of the replica set can be the sync source.
	set, err := sc.memberSet()
	if err != nil {
		return errors.Wrapf(err, "resolve member groups for %s", sc.replset.Name)
	}
	if set != nil && set.GetDataBearingMemberCount() == 1 {
		return r.rejectShrink(ctx, sc, actual, "single-member replica set has no sync source")
	}

	podList := corev1.PodList{}
	if err := r.client.List(ctx, &podList, client.InNamespace(sc.cr.Namespace), client.MatchingLabels(sc.ls)); err != nil {
		return errors.Wrap(err, "list pods for disk check")
	}

	containerName := naming.MongodContainerName(sc.component)
	if sc.group != nil {
		containerName = sc.group.ContainerName
	}
	mountPath := ""
	if sc.component == naming.ComponentMongos {
		containerName = naming.ContainerMongos
		mountPath = config.MongodContainerDataLogsDir
	}

	for i := range podList.Items {
		pod := &podList.Items[i]
		usage, err := r.getPVCUsageFromMetrics(ctx, pod, sc.claimName+"-"+pod.Name, containerName, mountPath)
		if err != nil {
			log.Info("Failed to get PVC usage, deferring shrink", "pod", pod.Name, "error", err)
			revertVCT()
			return nil
		}

		maxUsageRatio := sc.cr.Spec.ShrinkMaxDiskUsagePercent()
		maxUsed := float64(requested.Value()) * maxUsageRatio
		if float64(usage.UsedBytes) > maxUsed {
			log.Info("PVC shrink rejected: disk usage exceeds threshold of target size",
				"pod", pod.Name, "usedBytes", usage.UsedBytes, "targetSize", requested.String(), "maxAllowed", int64(maxUsed), "thresholdPercent", int(maxUsageRatio*100))
			if err := r.revertVolumeTemplate(ctx, sc.cr, sc.sts, sc.claimName, actual); err != nil {
				return errors.Wrapf(err, "revert volume template for sts/%s", sc.sts.Name)
			}
			msg := fmt.Sprintf("PVC shrink rejected: pod %s disk usage exceeds %d%% of target size %s", pod.Name, int(maxUsageRatio*100), requested.String())
			r.recorder.Eventf(sc.cr, nil, corev1.EventTypeWarning, "PVCShrinkRejected", "Preflight", "%s", msg)
			return errors.New(msg)
		}
	}

	rsStatus, healthy := r.shrinkRSStatus(ctx, sc, nil, nil)
	if !healthy {
		revertVCT()
		return nil
	}

	// Identify primary pod
	var primaryPod string
	if sc.isRSComponent && sc.replset != nil {
		for i := range podList.Items {
			isPrimary, err := r.isPodPrimary(ctx, sc.cr, podList.Items[i], sc.replset)
			if err != nil {
				// A pod of a group that can hold the primary may be it: starting
				// without knowing would replace the primary as a secondary.
				if sc.needsStepdown {
					log.Info("PVC shrink waiting: failed to check if pod is primary", "pod", podList.Items[i].Name, "error", err)
					revertVCT()
					return nil
				}
				log.Info("Failed to check if pod is primary", "pod", podList.Items[i].Name, "error", err)
				continue
			}
			if isPrimary {
				primaryPod = podList.Items[i].Name
				break
			}
		}
	}

	// The primary may live in a sibling group or on an external node, in which
	// case this group has nothing to step down. Wait only while the replica
	// set has no primary at all.
	rsHasPrimary := rsStatus != nil && rsStatus.Primary() != nil
	if sc.isRSComponent && (sc.needsStepdown || primaryPod != "") && !rsHasPrimary {
		log.Info("PVC shrink waiting: could not identify primary pod")
		revertVCT()
		return nil
	}

	// During another shrink the cluster stays in Init, and the live config can
	// be older than the spec: members may still have to join, or to get or lose
	// their votes, and the primary may still move here. Only a ready cluster
	// shows who can take over.
	if (sc.needsStepdown || primaryPod != "") && sc.cr.Status.State != psmdbv1.AppStateReady {
		log.Info("PVC shrink waiting for cluster to be ready before replacing members that can be primary", "state", string(sc.cr.Status.State))
		revertVCT()
		return nil
	}

	if primaryPod != "" {
		// The only member that can become primary can't be stepped down, so the
		// shrink would never finish. The CR doesn't show this: UpdateVotes can set
		// the priority of a member to 0.
		canStepDown, err := r.otherMemberElectable(ctx, sc, rsStatus.Primary().Name)
		if err != nil {
			log.Info("PVC shrink waiting: failed to read replset config", "error", err)
			revertVCT()
			return nil
		}
		if !canStepDown {
			return r.rejectShrink(ctx, sc, actual, "no other member can become primary")
		}
	}

	// Disable balancer for sharded clusters when shrinking a group of a shard
	// or the config server that can hold the primary
	if sc.cr.Spec.Sharding.Enabled && sc.needsStepdown {
		if err := r.disableBalancer(ctx, sc.cr); err != nil {
			return errors.Wrap(err, "disable balancer for PVC shrink")
		}
	}

	// Save the shrink state before deleting the statefulset. A reconcile that
	// loses it after the delete no longer knows that a shrink is running.
	sc.cr.SetPVCShrinkState(sc.sts.Name, psmdbv1.PVCShrinkState{
		TargetSize:    requested.String(),
		StartedAt:     time.Now().Format(time.RFC3339),
		Phase:         "secondaries",
		ProcessedPods: []string{},
		PrimaryPod:    primaryPod,
	})
	if err := r.writeStatus(ctx, sc.cr); err != nil {
		sc.cr.ClearPVCShrinkState(sc.sts.Name)
		revertVCT()
		return errors.Wrap(err, "save PVC shrink state")
	}

	// Delete STS with cascade=orphan. If it fails, the next reconcile finds
	// the old claim template and deletes the statefulset again.
	if err := r.deleteStatefulSetForResize(ctx, sc.cr, sc.sts); err != nil {
		return errors.Wrap(err, "delete statefulset for shrink")
	}

	log.Info("PVC shrink preflight passed, starting shrink operation",
		"targetSize", requested.String(), "primaryPod", primaryPod)
	r.recorder.Eventf(sc.cr, nil, corev1.EventTypeNormal, "PVCShrinkStarted", "Preflight", "Shrinking volumes of %s from %s to %s", sc.sts.Name, actual.String(), requested.String())

	return nil
}

// rejectShrink reverts the requested size and reports why the shrink can't run.
func (r *ReconcilePerconaServerMongoDB) rejectShrink(ctx context.Context, sc shrinkContext, actual resource.Quantity, reason string) error {
	if err := r.revertVolumeTemplate(ctx, sc.cr, sc.sts, sc.claimName, actual); err != nil {
		return errors.Wrapf(err, "revert volume template for sts/%s", sc.sts.Name)
	}
	msg := fmt.Sprintf("PVC shrink rejected for %s: %s", sc.sts.Name, reason)
	r.recorder.Eventf(sc.cr, nil, corev1.EventTypeWarning, "PVCShrinkRejected", "Preflight", "%s", msg)
	return errors.New(msg)
}

// otherMemberElectable reports whether the live replset config has a member other than primaryHost that can become primary.
func (r *ReconcilePerconaServerMongoDB) otherMemberElectable(ctx context.Context, sc shrinkContext, primaryHost string) (bool, error) {
	cli, err := r.mongoClientWithRole(ctx, sc.cr, sc.replset, psmdbv1.RoleClusterAdmin, mongo.WithoutRetry())
	if err != nil {
		return false, errors.Wrap(err, "create mongo client")
	}
	defer func() {
		if err := cli.Disconnect(ctx); err != nil {
			logf.FromContext(ctx).Error(err, "failed to disconnect mongo client")
		}
	}()

	cfg, err := cli.ReadConfig(ctx)
	if err != nil {
		return false, errors.Wrap(err, "read replset config")
	}
	return cfg.Members.HasOtherElectable(primaryHost), nil
}

func (r *ReconcilePerconaServerMongoDB) shrinkProcessPods(
	ctx context.Context,
	sc shrinkContext,
	state psmdbv1.PVCShrinkState,
	isPrimaryPhase bool,
) error {
	log := logf.FromContext(ctx).WithName("PVCShrink").WithValues("sts", sc.sts.Name, "phase", state.Phase)

	// Block on active backups/restores
	isBackup, err := r.isBackupRunning(ctx, sc.cr)
	if err != nil {
		return errors.Wrap(err, "check active backups")
	}
	if isBackup {
		log.Info("PVC shrink waiting for backup to complete")
		return nil
	}

	isRestore, err := r.isRestoreRunning(ctx, sc.cr)
	if err != nil {
		return errors.Wrap(err, "check active restores")
	}
	if isRestore {
		log.Info("PVC shrink waiting for restore to complete")
		return nil
	}

	targetSize, err := resource.ParseQuantity(state.TargetSize)
	if err != nil {
		return errors.Wrap(err, "parse shrink target size")
	}

	// List pods
	podList := corev1.PodList{}
	if err := r.client.List(ctx, &podList, client.InNamespace(sc.cr.Namespace), client.MatchingLabels(sc.ls)); err != nil {
		return errors.Wrap(err, "list pods")
	}

	// Sort descending by ordinal (highest first)
	util.SortPodsByOrdinalDesc(podList.Items)

	// List PVCs
	pvcList := corev1.PersistentVolumeClaimList{}
	if err := r.client.List(ctx, &pvcList, client.InNamespace(sc.cr.Namespace), client.MatchingLabels(sc.ls)); err != nil {
		return errors.Wrap(err, "list pvcs")
	}

	// Build PVC lookup map
	pvcByPod := make(map[string]*corev1.PersistentVolumeClaim)
	for i := range pvcList.Items {
		pvc := &pvcList.Items[i]
		if !validatePVCName(sc.claimName, *pvc, sc.sts) {
			continue
		}
		podName := pvc.Name[len(sc.claimName)+1:]
		pvcByPod[podName] = pvc
	}

	// Make sure no expected pod is missing (deleted, not yet recreated by the
	// STS controller). Otherwise we could take down a second member.
	var replicas int
	switch {
	case sc.sts.Spec.Replicas != nil:
		replicas = int(*sc.sts.Spec.Replicas)
	case sc.isRSComponent && sc.replset != nil:
		set, err := sc.memberSet()
		if err != nil {
			return errors.Wrapf(err, "resolve member groups for %s", sc.replset.Name)
		}
		group, ok := set.GetByLabels(sc.ls)
		if !ok {
			return errors.Errorf("no member group of %s matches statefulset %s", sc.replset.Name, sc.sts.Name)
		}
		replicas = int(group.Replicas)
	default:
		log.Info("Waiting for statefulset replicas to be known")
		return nil
	}
	for i := 0; i < replicas; i++ {
		expectedName := fmt.Sprintf("%s-%d", sc.sts.Name, i)
		if !isPrimaryPhase && expectedName == state.PrimaryPod {
			continue
		}
		if isPrimaryPhase && expectedName != state.PrimaryPod {
			continue
		}
		if slices.Contains(state.ProcessedPods, expectedName) {
			continue
		}
		found := slices.ContainsFunc(podList.Items, func(p corev1.Pod) bool { return p.Name == expectedName })
		if !found {
			log.Info("Waiting for missing pod to be recreated", "pod", expectedName)
			return nil
		}
	}

	for _, pod := range podList.Items {
		// In secondaries phase, skip the primary
		if !isPrimaryPhase && pod.Name == state.PrimaryPod {
			continue
		}
		// In primary phase, only process the primary
		if isPrimaryPhase && pod.Name != state.PrimaryPod {
			continue
		}

		// Skip already processed pods
		if slices.Contains(state.ProcessedPods, pod.Name) {
			continue
		}

		pvc := pvcByPod[pod.Name]

		// If PVC is missing (deleted but pod not yet recreated), wait
		if pvc == nil {
			log.Info("Waiting for PVC to be recreated", "pod", pod.Name)
			return nil
		}

		// PVC deletion waits for its pod to go away, make sure the pod is being deleted.
		if pvc.DeletionTimestamp != nil {
			log.Info("Waiting for PVC to be deleted", "pvc", pvc.Name, "pod", pod.Name)
			if pod.DeletionTimestamp == nil && isPodReady(pod) {
				if !r.shrinkRSHealthy(ctx, sc, &state, &pod) {
					return nil
				}
				// The pod may have been elected after its PVC was deleted. Its data is going away
				// anyway, so step it down in place instead of tracking it as the primary.
				if sc.needsStepdown && sc.replset != nil {
					isPrimary, err := r.isPodPrimary(ctx, sc.cr, pod, sc.replset)
					if err != nil {
						r.shrinkPrimaryCheckFailed(ctx, sc, &state, pod, err)
						return nil
					}
					if isPrimary {
						log.Info("Stepping down primary before deleting its pod", "pod", pod.Name)
						return r.shrinkStepDownPod(ctx, sc, pod)
					}
				}
			}
			if err := r.client.Delete(ctx, &pod); err != nil && !k8serrors.IsNotFound(err) {
				return errors.Wrapf(err, "delete pod %s", pod.Name)
			}
			return nil
		}

		// If PVC was provisioned with the old (larger) request, delete it and the pod.
		// Use Spec.Requests, not Status.Capacity, because storage classes may round capacity up.
		pvcRequested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		if pvcRequested.Cmp(targetSize) > 0 {
			if ok, err := r.shrinkClaimTemplateReady(ctx, sc.cr, sc.sts, sc.claimName, targetSize); err != nil || !ok {
				return err
			}
			if !r.shrinkRSHealthy(ctx, sc, &state, nil) {
				return nil
			}
			// Never replace a primary. Hidden and non-voting members can't become one.
			if sc.needsStepdown && sc.replset != nil {
				isPrimary, err := r.shrinkCheckPrimary(ctx, sc, &state, pod, isPrimaryPhase)
				if err != nil {
					r.shrinkPrimaryCheckFailed(ctx, sc, &state, pod, err)
					return nil
				}
				if isPrimary {
					if isPrimaryPhase {
						log.Info("Pod is primary again, stepping it down before replacing it", "pod", pod.Name)
						state.Phase = "stepdown"
						sc.cr.SetPVCShrinkState(sc.sts.Name, state)
					}
					return nil
				}
			}
			log.Info("Deleting PVC for shrink", "pvc", pvc.Name, "pod", pod.Name)
			r.recorder.Eventf(sc.cr, &pod, corev1.EventTypeNormal, "PVCShrinkReplacingMember", "DeletePVC", "Deleting PVC %s and pod %s to recreate them with %s", pvc.Name, pod.Name, state.TargetSize)
			if err := r.client.Delete(ctx, pvc); err != nil && !k8serrors.IsNotFound(err) {
				return errors.Wrapf(err, "delete PVC %s", pvc.Name)
			}
			log.Info("Deleting pod for shrink", "pod", pod.Name)
			if err := r.client.Delete(ctx, &pod); err != nil && !k8serrors.IsNotFound(err) {
				return errors.Wrapf(err, "delete pod %s", pod.Name)
			}
			return nil
		}

		// The readiness probe can report a member in initial sync as Ready, so wait
		// for every member, including this one, to be healthy.
		if !r.shrinkRSHealthy(ctx, sc, &state, &pod) {
			return nil
		}

		if !isPodReady(pod) {
			log.Info("Waiting for pod to become ready", "pod", pod.Name)
			return nil
		}

		// PVC has new size and pod is Ready
		if sc.isRSComponent && sc.replset != nil {
			isPrimary, err := r.shrinkCheckPrimary(ctx, sc, &state, pod, isPrimaryPhase)
			if err != nil {
				r.shrinkPrimaryCheckFailed(ctx, sc, &state, pod, err)
				return nil
			}
			if isPrimary {
				if isPrimaryPhase {
					log.Info("Waiting for pod to rejoin as SECONDARY", "pod", pod.Name)
				}
				return nil
			}
		}

		log.Info("Pod shrink complete", "pod", pod.Name)
		state.ProcessedPods = append(state.ProcessedPods, pod.Name)
		sc.cr.SetPVCShrinkState(sc.sts.Name, state)
	}

	// All pods in this phase are done
	if !isPrimaryPhase {
		state.Phase = "stepdown"
	} else {
		sc.cr.ClearPVCShrinkState(sc.sts.Name)
		log.Info("PVC shrink completed successfully")
		r.recorder.Eventf(sc.cr, nil, corev1.EventTypeNormal, "PVCShrinkCompleted", "Shrink", "Volumes of %s shrunk to %s", sc.sts.Name, state.TargetSize)
		return nil
	}

	sc.cr.SetPVCShrinkState(sc.sts.Name, state)

	return nil
}

// shrinkClaimTemplateReady reports whether the live statefulset recreates PVCs with the target size.
// If it still has the old claim template, it is orphan-deleted to be recreated with the new one.
func (r *ReconcilePerconaServerMongoDB) shrinkClaimTemplateReady(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	sts *appsv1.StatefulSet,
	claimName string,
	target resource.Quantity,
) (bool, error) {
	live := new(appsv1.StatefulSet)
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(sts), live); err != nil {
		// a missing statefulset is recreated from the new template
		if k8serrors.IsNotFound(err) {
			return true, nil
		}
		return false, errors.Wrapf(err, "get statefulset %s", sts.Name)
	}
	if live.DeletionTimestamp != nil {
		return false, nil
	}

	for _, vct := range live.Spec.VolumeClaimTemplates {
		if vct.Name != claimName {
			continue
		}
		size := vct.Spec.Resources.Requests[corev1.ResourceStorage]
		if size.Cmp(target) == 0 {
			return true, nil
		}
		logf.FromContext(ctx).WithName("PVCShrink").Info("Statefulset still has the old claim template, recreating it",
			"sts", live.Name, "size", size.String(), "targetSize", target.String())
		// live may come from a stale cache and be already replaced by a statefulset with the target size
		if err := r.deleteStatefulSetForResize(ctx, cr, live, client.Preconditions{UID: &live.UID}); err != nil {
			return false, errors.Wrap(err, "delete statefulset for shrink")
		}
		return false, nil
	}

	return true, nil
}

// pinShrinkTarget sets the claim template's storage request to the shrink target.
// A size changed during the shrink is applied after it.
func pinShrinkTarget(sts *appsv1.StatefulSet, claimName string, target resource.Quantity) {
	for i := range sts.Spec.VolumeClaimTemplates {
		if sts.Spec.VolumeClaimTemplates[i].Name == claimName {
			requests := sts.Spec.VolumeClaimTemplates[i].Spec.Resources.Requests.DeepCopy()
			requests[corev1.ResourceStorage] = target
			sts.Spec.VolumeClaimTemplates[i].Spec.Resources.Requests = requests
		}
	}
}

// shrinkCheckPrimary reports whether pod is the replset primary. In the secondaries phase a newly elected
// primary becomes the tracked one, so it's skipped now and replaced last, after a stepdown.
func (r *ReconcilePerconaServerMongoDB) shrinkCheckPrimary(ctx context.Context, sc shrinkContext, state *psmdbv1.PVCShrinkState, pod corev1.Pod, isPrimaryPhase bool) (bool, error) {
	isPrimary, err := r.isPodPrimary(ctx, sc.cr, pod, sc.replset)
	if err != nil || !isPrimary || isPrimaryPhase {
		return isPrimary, err
	}
	logf.FromContext(ctx).WithName("PVCShrink").Info("Pod became primary during shrink, updating tracked primary",
		"sts", sc.sts.Name, "pod", pod.Name, "previousPrimary", state.PrimaryPod)
	state.PrimaryPod = pod.Name
	sc.cr.SetPVCShrinkState(sc.sts.Name, *state)
	return true, nil
}

// shrinkRSHealthy checks every replset member, including hidden, non-voting and arbiter members from other statefulsets.
// If state is given, an unhealthy member is recorded in it and reported with a single event until it changes.
// No event is emitted when the unhealthy member is the replacing pod, since it's expected to be syncing.
func (r *ReconcilePerconaServerMongoDB) shrinkRSHealthy(ctx context.Context, sc shrinkContext, state *psmdbv1.PVCShrinkState, replacing *corev1.Pod) bool {
	_, healthy := r.shrinkRSStatus(ctx, sc, state, replacing)
	return healthy
}

// shrinkRSStatus is shrinkRSHealthy that also returns the replset status it
// checked. The status is nil for mongos, which has no replset.
func (r *ReconcilePerconaServerMongoDB) shrinkRSStatus(ctx context.Context, sc shrinkContext, state *psmdbv1.PVCShrinkState, replacing *corev1.Pod) (*mongo.Status, bool) {
	if !sc.isRSComponent || sc.replset == nil {
		return nil, true
	}

	log := logf.FromContext(ctx).WithName("PVCShrink").WithValues("sts", sc.sts.Name)

	// The statefulset is orphan-deleted to change its volume template. Until it's recreated, the replset
	// client can't find its pods and would spend the reconcile retrying localhost.
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(sc.sts), &appsv1.StatefulSet{}); err != nil {
		log.Info("PVC shrink waiting: statefulset is not recreated yet", "error", err)
		r.setShrinkWaiting(sc, state, "statefulset is being recreated", false)
		return nil, false
	}

	// Don't block the reconcile on retries, e.g. during an election. The next reconcile checks again.
	rsClient, err := r.mongoClientWithRole(ctx, sc.cr, sc.replset, psmdbv1.RoleClusterAdmin, mongo.WithoutRetry())
	if err != nil {
		log.Info("PVC shrink waiting: failed to create mongo client for RS health check", "error", err)
		r.setShrinkWaiting(sc, state, "failed to connect to replset", true)
		return nil, false
	}
	defer func() {
		if err := rsClient.Disconnect(ctx); err != nil {
			log.Error(err, "failed to disconnect mongo client")
		}
	}()

	rsStatus, err := rsClient.RSStatus(ctx)
	if err != nil {
		log.Info("PVC shrink waiting: failed to get RS status", "error", err)
		r.setShrinkWaiting(sc, state, "failed to get replset status", true)
		return nil, false
	}

	replacingHost := r.shrinkReplacingHost(ctx, sc, replacing)
	member := unhealthyRSMember(rsStatus, replacingHost)
	if member == nil {
		r.setShrinkWaiting(sc, state, "", false)
		return &rsStatus, true
	}

	memberState := mongo.MemberStateStrings[member.State]
	log.Info("PVC shrink waiting: member not in healthy state", "member", member.Name, "state", memberState)

	waitingFor := fmt.Sprintf("member %s is %s", member.Name, memberState)
	r.setShrinkWaiting(sc, state, waitingFor, replacingHost == "" || member.Name != replacingHost)
	return &rsStatus, false
}

// setShrinkWaiting records why the shrink is waiting. The reason is kept short and stable,
// so a Warning is emitted only when it changes.
func (r *ReconcilePerconaServerMongoDB) setShrinkWaiting(sc shrinkContext, state *psmdbv1.PVCShrinkState, reason string, warn bool) {
	if state == nil || state.WaitingFor == reason {
		return
	}
	state.WaitingFor = reason
	sc.cr.SetPVCShrinkState(sc.sts.Name, *state)
	if warn && reason != sc.waitingFor {
		r.recorder.Eventf(sc.cr, nil, corev1.EventTypeWarning, "PVCShrinkWaiting", "Wait", "Shrink of %s is waiting: %s", sc.sts.Name, reason)
	}
}

func (r *ReconcilePerconaServerMongoDB) shrinkPrimaryCheckFailed(ctx context.Context, sc shrinkContext, state *psmdbv1.PVCShrinkState, pod corev1.Pod, err error) {
	log := logf.FromContext(ctx).WithName("PVCShrink").WithValues("sts", sc.sts.Name, "phase", state.Phase)
	log.Info("Failed to check if pod is primary, waiting", "pod", pod.Name, "error", err)
	r.setShrinkWaiting(sc, state, "failed to check whether "+pod.Name+" is primary", true)
}

func (r *ReconcilePerconaServerMongoDB) shrinkStepDownPod(ctx context.Context, sc shrinkContext, pod corev1.Pod) error {
	r.recorder.Eventf(sc.cr, &pod, corev1.EventTypeNormal, "PVCShrinkStepDown", "StepDown", "Stepping down primary %s", pod.Name)
	if err := r.stepDownPod(ctx, sc.cr, sc.replset, pod, shrinkStepDownSeconds); err != nil {
		return errors.Wrapf(err, "step down primary %s for PVC shrink", pod.Name)
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) shrinkReplacingHost(ctx context.Context, sc shrinkContext, replacing *corev1.Pod) string {
	if replacing == nil {
		return ""
	}
	host, err := psmdb.MongoHost(ctx, r.client, sc.cr, sc.cr.Spec.ClusterServiceDNSMode, sc.replset, sc.replset.Expose.Enabled, *replacing)
	if err != nil {
		logf.FromContext(ctx).Error(err, "get mongo host", "pod", replacing.Name)
		return ""
	}
	return host
}

// unhealthyRSMember returns an unhealthy member, preferring others over the one being replaced.
func unhealthyRSMember(status mongo.Status, replacingHost string) *mongo.Member {
	var replacing *mongo.Member
	for _, member := range status.Members {
		switch member.State {
		case mongo.MemberStatePrimary, mongo.MemberStateSecondary, mongo.MemberStateArbiter:
		default:
			if replacingHost != "" && member.Name == replacingHost {
				replacing = member
				continue
			}
			return member
		}
	}
	return replacing
}

// clearStalePVCShrinkStates drops the shrink state of statefulsets the spec no longer has,
// e.g. a member group removed or mongos log storage disabled during the shrink. Nothing else
// clears it, and a shrink in progress blocks smart updates, backups and other shrinks.
func clearStalePVCShrinkStates(ctx context.Context, cr *psmdbv1.PerconaServerMongoDB, repls []*psmdbv1.ReplsetSpec) {
	if !cr.IsPVCShrinkInProgress() || cr.Spec.Pause {
		return
	}

	log := logf.FromContext(ctx).WithName("PVCShrink")

	wanted := make(map[string]bool)
	for _, rs := range repls {
		set, err := membergroup.Resolve(cr, rs)
		if err != nil {
			// Without the groups a live statefulset could look removed:
			// clearing its state mid-shrink would abandon the shrink.
			log.Error(err, "resolve member groups, keeping every shrink state", "replset", rs.Name)
			return
		}
		for _, name := range set.GetDataBearingStatefulSetNames() {
			wanted[name] = true
		}
	}
	if mongosLogStorageResizable(cr) {
		wanted[naming.MongosStatefulSetName(cr)] = true
	}

	for name := range cr.Status.PVCShrink {
		if !wanted[name] {
			log.Info("Clearing shrink state of a removed statefulset", "sts", name)
			cr.ClearPVCShrinkState(name)
		}
	}
}

// memberSet returns the member groups of the replset being shrunk, nil for mongos.
func (sc shrinkContext) memberSet() (*membergroup.Set, error) {
	if sc.set != nil || !sc.isRSComponent || sc.replset == nil {
		return sc.set, nil
	}
	return membergroup.Resolve(sc.cr, sc.replset)
}

// shrinkingReplsetStatefulSet returns another statefulset of the same replset with a shrink in progress.
func shrinkingReplsetStatefulSet(sc shrinkContext) (string, error) {
	set, err := sc.memberSet()
	if err != nil {
		return "", errors.Wrapf(err, "resolve member groups for %s", sc.replset.Name)
	}
	if set == nil {
		return "", nil
	}
	for _, name := range set.GetDataBearingStatefulSetNames() {
		if name == sc.sts.Name {
			continue
		}
		if _, ok := sc.cr.GetPVCShrinkState(name); ok {
			return name, nil
		}
	}
	return "", nil
}

// replsetPVCShrinkInProgress reports whether any statefulset of the replset
// that holds data-bearing members is being shrunk.
func replsetPVCShrinkInProgress(cr *psmdbv1.PerconaServerMongoDB, set *membergroup.Set) bool {
	for _, name := range set.GetDataBearingStatefulSetNames() {
		if _, ok := cr.GetPVCShrinkState(name); ok {
			return true
		}
	}
	return false
}

func (r *ReconcilePerconaServerMongoDB) shrinkStepdown(
	ctx context.Context,
	sc shrinkContext,
	state psmdbv1.PVCShrinkState,
) error {
	log := logf.FromContext(ctx).WithName("PVCShrink").WithValues("sts", sc.sts.Name, "phase", "stepdown")

	// NonVoting, Hidden, Mongos: skip stepdown (never primary)
	if !sc.needsStepdown || state.PrimaryPod == "" {
		log.Info("Skipping stepdown (component has no primary to step down)", "component", sc.component)
		state.Phase = "primary"
		sc.cr.SetPVCShrinkState(sc.sts.Name, state)
		return nil
	}

	// Find the primary pod
	pod := corev1.Pod{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: state.PrimaryPod, Namespace: sc.cr.Namespace}, &pod); err != nil {
		if k8serrors.IsNotFound(err) {
			log.Info("Primary pod not found, skipping stepdown")
			r.setShrinkWaiting(sc, &state, "", false)
			state.Phase = "primary"
		} else {
			return errors.Wrapf(err, "get primary pod %s", state.PrimaryPod)
		}
	} else {
		isPrimary, err := r.isPodPrimary(ctx, sc.cr, pod, sc.replset)
		if err != nil {
			r.shrinkPrimaryCheckFailed(ctx, sc, &state, pod, err)
			return nil
		}
		r.setShrinkWaiting(sc, &state, "", false)
		if !isPrimary {
			log.Info("Primary already stepped down, advancing to primary phase", "pod", state.PrimaryPod)
		} else {
			if !r.shrinkRSHealthy(ctx, sc, &state, nil) {
				return nil
			}
			log.Info("Stepping down primary", "pod", state.PrimaryPod)
			if err := r.shrinkStepDownPod(ctx, sc, pod); err != nil {
				return err
			}
		}
		state.Phase = "primary"
	}

	sc.cr.SetPVCShrinkState(sc.sts.Name, state)

	return nil
}

// fixVolumeLabels updates matching PVC metadata. PVCs inherit labels from volumeClaimTemplates,
// not from the StatefulSet selector, so identify claims by name before applying mutable metadata.
func (r *ReconcilePerconaServerMongoDB) fixVolumeLabels(ctx context.Context, sts *appsv1.StatefulSet, ls map[string]string, claimName string, pvcSpec psmdbv1.PVCSpec) error {
	pvcList := &corev1.PersistentVolumeClaimList{}
	err := r.client.List(ctx, pvcList, &client.ListOptions{
		Namespace: sts.Namespace,
	})
	if err != nil {
		return errors.Wrap(err, "list PVCs")
	}

	for _, pvc := range pvcList.Items {
		if !validatePVCName(claimName, pvc, sts) {
			continue
		}

		orig := pvc.DeepCopy()

		if pvc.Labels == nil {
			pvc.Labels = make(map[string]string)
		}
		maps.Copy(pvc.Labels, pvcSpec.Labels)
		maps.Copy(pvc.Labels, sts.Labels)

		if pvc.Annotations == nil {
			pvc.Annotations = make(map[string]string)
		}
		maps.Copy(pvc.Annotations, pvcSpec.Annotations)

		if util.MapEqual(orig.Labels, pvc.Labels) && util.MapEqual(orig.Annotations, pvc.Annotations) {
			continue
		}
		patch := client.MergeFrom(orig)

		if err := r.client.Patch(ctx, &pvc, patch); err != nil {
			return errors.Wrapf(err, "patch PVC %s", pvc.Name)
		}
	}

	return nil
}

func setStorageRequest(pvc *psmdbv1.PVCSpec, size resource.Quantity) bool {
	if pvc == nil || pvc.PersistentVolumeClaimSpec == nil {
		return false
	}
	if pvc.Resources.Requests == nil {
		pvc.Resources.Requests = corev1.ResourceList{}
	}

	pvc.Resources.Requests[corev1.ResourceStorage] = size
	return true
}

// writeStorageRequest sets the requested storage size on whichever claim spec
// locate picks out of the CR.
//
// It edits the stored CR, not the defaulted working copy: patching from the
// working copy would write every default, including the fields instance groups
// inherit from the replica set, into the spec and stop them following it.
// That is why it does not go through patchCR, which docs/guidelines asks for:
// a merge patch resends the whole replsets list. It keeps patchCR's contract
// instead: it fails with a conflict if cr is stale, and copies the new
// resourceVersion back to cr so that later status writes in this reconcile
// don't conflict.
func (r *ReconcilePerconaServerMongoDB) writeStorageRequest(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	what string,
	size resource.Quantity,
	locate func(*psmdbv1.PerconaServerMongoDB) (*psmdbv1.PVCSpec, error),
) error {
	log := logf.FromContext(ctx).WithName("storage")

	setRequest := func(obj *psmdbv1.PerconaServerMongoDB) error {
		target, err := locate(obj)
		if err != nil {
			return err
		}
		if !setStorageRequest(target, size) {
			return errors.Errorf("%s does not use a PVC", what)
		}
		return nil
	}

	var resourceVersion string
	// The retries only wait for the cache to catch up with this reconcile's own
	// writes. A stale cr keeps conflicting.
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh := new(psmdbv1.PerconaServerMongoDB)
		if err := r.client.Get(ctx, types.NamespacedName{
			Name: cr.Name, Namespace: cr.Namespace,
		}, fresh); err != nil {
			return err
		}
		if fresh.ResourceVersion != cr.ResourceVersion {
			return k8serrors.NewConflict(
				psmdbv1.SchemeGroupVersion.WithResource("perconaservermongodbs").GroupResource(),
				cr.Name, errors.New("object was modified"))
		}

		if err := setRequest(fresh); err != nil {
			return err
		}

		log.Info("setting requested storage", "target", what, "size", size.String())

		if err := r.client.Update(ctx, fresh); err != nil {
			return err
		}
		resourceVersion = fresh.ResourceVersion
		return nil
	})
	if err != nil {
		return err
	}

	// Later writes in this reconcile (status, patchCR) lock on the working
	// copy's resourceVersion, which this update just moved.
	cr.ResourceVersion = resourceVersion

	// update the working copy so everything after this sees the updated size
	if err := setRequest(cr); err != nil {
		log.V(1).Info("could not mirror the storage request onto the working copy",
			"target", what, "error", err.Error())
	}

	return nil
}

// storageWrite says where a size goes when an instance group only inherits
// its log or journal storage from the replica set.
type storageWrite int

const (
	// storageGrow is the operator growing the group's own volume (storage
	// autoscaling). The new size is written onto the instance, which then
	// owns the value: the other groups of the replica set must not grow.
	storageGrow storageWrite = iota
	// storageRevert puts back the size the volume really has after a rejected
	// change. It goes to the field the value lives in, the replica set's for
	// an inherited value, so the field the user edited is the one reverted.
	storageRevert
)

// writeGroupStorageRequest sets the requested size of claimName for the group
// identified by source.
func (r *ReconcilePerconaServerMongoDB) writeGroupStorageRequest(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	source membergroup.SourceRef,
	claimName string,
	size resource.Quantity,
	write storageWrite,
) error {
	what := fmt.Sprintf("%s of group %s of replset %s", claimName, groupLabelFor(source), source.ReplsetName)

	return r.writeStorageRequest(ctx, cr, what, size,
		func(obj *psmdbv1.PerconaServerMongoDB) (*psmdbv1.PVCSpec, error) {
			rs := obj.Spec.Replset(source.ReplsetName)
			if rs == nil {
				return nil, errors.Errorf("replset %s not found in cr", source.ReplsetName)
			}

			return groupClaimTarget(rs, source, claimName, write)
		})
}

// writeMongosLogStorageRequest sets the requested size of the mongos log
// volume. mongos is not a member group, so it has no SourceRef to resolve.
func (r *ReconcilePerconaServerMongoDB) writeMongosLogStorageRequest(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	size resource.Quantity,
) error {
	return r.writeStorageRequest(ctx, cr, "mongos log storage", size,
		func(obj *psmdbv1.PerconaServerMongoDB) (*psmdbv1.PVCSpec, error) {
			pvcSpec := obj.Spec.Sharding.Mongos.LogStorage()
			if pvcSpec == nil {
				return nil, errors.New("missing log storage spec for mongos")
			}

			return pvcSpec, nil
		})
}

// writeSearchStorageRequest sets the requested size of the search (mongot)
// storage of one replset. A replset using the cluster-wide search storage gets
// its own copy first, so resizing one replset leaves the others alone.
func (r *ReconcilePerconaServerMongoDB) writeSearchStorageRequest(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	rsName string,
	size resource.Quantity,
) error {
	return r.writeStorageRequest(ctx, cr, "search storage of replset "+rsName, size,
		func(obj *psmdbv1.PerconaServerMongoDB) (*psmdbv1.PVCSpec, error) {
			rs := obj.Spec.Replset(rsName)
			if rs == nil {
				return nil, errors.Errorf("replset %s not found in cr", rsName)
			}

			if rs.Search == nil || rs.Search.Storage == nil {
				storage := rs.SearchStorage(obj)
				if storage == nil {
					return nil, errors.Errorf("missing search storage spec for %s", rsName)
				}
				if rs.Search == nil {
					rs.Search = &psmdbv1.SearchReplsetOverride{}
				}
				rs.Search.Storage = storage.DeepCopy()
			}

			return &rs.Search.Storage.PersistentVolumeClaim, nil
		})
}

// groupClaimTarget returns the claim spec of claimName the group owns.
func groupClaimTarget(rs *psmdbv1.ReplsetSpec, source membergroup.SourceRef, claimName string, write storageWrite) (*psmdbv1.PVCSpec, error) {
	switch claimName {
	case config.MongodLogVolClaimName, config.MongodJournalVolClaimName:
		storage, err := groupExtraStorage(rs, source, claimName, write)
		if err != nil {
			return nil, err
		}
		if storage == nil || storage.PersistentVolumeClaim == nil {
			return nil, errors.Wrapf(errMissingStorageSpec, "%s of group %s of replset %s",
				claimName, groupLabelFor(source), rs.Name)
		}
		return storage.PersistentVolumeClaim, nil
	}

	volumeSpec, err := groupStorageTarget(rs, source)
	if err != nil {
		return nil, err
	}
	return &volumeSpec.PersistentVolumeClaim, nil
}

// groupExtraStorage returns the log or journal storage the group owns. An
// instance group that inherits it from the replica set gets its own copy on
// storageGrow; on storageRevert the replica set's value is returned.
func groupExtraStorage(rs *psmdbv1.ReplsetSpec, source membergroup.SourceRef, claimName string, write storageWrite) (*psmdbv1.StorageSpec, error) {
	pick := func(journal, logs *psmdbv1.StorageSpec) *psmdbv1.StorageSpec {
		if claimName == config.MongodJournalVolClaimName {
			return journal
		}
		return logs
	}

	if source.InstanceName != "" {
		inst := rs.Instance(source.InstanceName)
		if inst == nil {
			return nil, errors.Errorf("instance %s not found in replset %s", source.InstanceName, rs.Name)
		}

		own := &inst.LogStorage
		if claimName == config.MongodJournalVolClaimName {
			own = &inst.JournalStorage
		}
		if *own != nil {
			return *own, nil
		}

		inherited := pick(rs.JournalStorage, rs.LogStorage)
		if inherited == nil || write == storageRevert {
			return inherited, nil
		}
		*own = inherited.DeepCopy()
		return *own, nil
	}

	switch source.LegacyRole {
	case "nonvoting":
		return pick(rs.NonVoting.JournalStorage, rs.NonVoting.LogStorage), nil
	case "hidden":
		return pick(rs.Hidden.JournalStorage, rs.Hidden.LogStorage), nil
	case "arbiter":
		return nil, errors.Errorf("replset %s arbiter has no %s", rs.Name, claimName)
	default:
		return pick(rs.JournalStorage, rs.LogStorage), nil
	}
}

// groupStorageTarget returns the VolumeSpec the group owns.
//
// A legacy nonvoting or hidden group that sets no volumeSpec of its own runs on
// the replica set's. Resizing it must not resize the mongod members too, so it
// gets its own copy first: nil in the stored CR, and an alias of rs.VolumeSpec
// in the defaulted working copy.
func groupStorageTarget(rs *psmdbv1.ReplsetSpec, source membergroup.SourceRef) (*psmdbv1.VolumeSpec, error) {
	if source.InstanceName != "" {
		inst := rs.Instance(source.InstanceName)
		if inst == nil {
			return nil, errors.Errorf("instance %s not found in replset %s",
				source.InstanceName, rs.Name)
		}
		if inst.VolumeSpec == nil {
			// Only reachable for an arbiter-only group, which has no data
			// volume. SetDefaults requires a volumeSpec on every other group.
			return nil, errors.Errorf("instance %s of replset %s has no data volume to resize",
				source.InstanceName, rs.Name)
		}
		return inst.VolumeSpec, nil
	}

	ownCopy := func(vs **psmdbv1.VolumeSpec, role string) (*psmdbv1.VolumeSpec, error) {
		if *vs == nil || *vs == rs.VolumeSpec {
			if rs.VolumeSpec == nil {
				return nil, errors.Errorf("replset %s %s has no volume spec", rs.Name, role)
			}
			*vs = rs.VolumeSpec.DeepCopy()
		}
		return *vs, nil
	}

	switch source.LegacyRole {
	case "nonvoting":
		return ownCopy(&rs.NonVoting.VolumeSpec, "nonvoting")
	case "hidden":
		return ownCopy(&rs.Hidden.VolumeSpec, "hidden")
	case "arbiter":
		return nil, errors.Errorf("replset %s arbiter has no data volume", rs.Name)
	default:
		if rs.VolumeSpec == nil {
			return nil, errors.Errorf("replset %s has no volume spec", rs.Name)
		}
		return rs.VolumeSpec, nil
	}
}

func groupLabelFor(source membergroup.SourceRef) string {
	if source.InstanceName != "" {
		return source.InstanceName
	}
	if source.LegacyRole != "" {
		return source.LegacyRole
	}
	return naming.GroupMongod
}

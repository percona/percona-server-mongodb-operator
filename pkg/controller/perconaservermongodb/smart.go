package perconaservermongodb

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/k8s"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

func (r *ReconcilePerconaServerMongoDB) smartUpdate(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	sfs *appsv1.StatefulSet,
	replset *api.ReplsetSpec,
) error {
	log := logf.FromContext(ctx).
		WithName("SmartUpdate").
		WithValues("statefulset", sfs.Name, "replset", replset.Name)

	// Every pod is about to be deleted, so no point rolling
	if cr.Spec.Pause {
		log.V(1).Info("cluster is paused, skipping smart update")
		return nil
	}

	if replset.Size == 0 {
		return nil
	}

	if cr.Spec.UpdateStrategy != api.SmartUpdateStatefulSetStrategyType {
		return nil
	}

	matchLabels := naming.RSLabels(cr, replset)

	label, ok := sfs.Labels[naming.LabelKubernetesComponent]
	if ok {
		matchLabels[naming.LabelKubernetesComponent] = label
	}

	list := corev1.PodList{}
	if err := r.client.List(ctx,
		&list,
		&client.ListOptions{
			Namespace:     cr.Namespace,
			LabelSelector: labels.SelectorFromSet(matchLabels),
		},
	); err != nil {
		return fmt.Errorf("get pod list: %v", err)
	}

	if !k8s.HasStatefulSetChanged(sfs, &list) {
		return nil
	}

	if k8s.IsStatefulSetStatusStale(sfs) {
		log.Info("waiting for statefulset to be observed",
			"generation", sfs.Generation, "observedGeneration", sfs.Status.ObservedGeneration)
		return nil
	}

	if cr.CompareVersion("1.4.0") < 0 {
		return nil
	}

	if err := r.updateMongosFirstIfTLSOutdated(ctx, cr, sfs); err != nil {
		return errors.Wrap(err, "update mongos first if TLS is outdated")
	}

	mongosFirst, err := r.shouldUpdateMongosFirst(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "should update mongos first")
	}
	if mongosFirst {
		return nil
	}

	if cr.Spec.Sharding.Enabled && sfs.Name != cr.Name+"-"+api.ConfigReplSetName {
		cfgSfs := appsv1.StatefulSet{}
		err := r.client.Get(ctx, types.NamespacedName{Name: cr.Name + "-" + api.ConfigReplSetName, Namespace: cr.Namespace}, &cfgSfs)
		if err != nil {
			return errors.Wrapf(err, "get config statefulset %s/%s", cr.Namespace, cr.Name+"-"+api.ConfigReplSetName)
		}
		cfgList, err := psmdb.GetRSPods(ctx, r.client, cr, api.ConfigReplSetName)
		if err != nil {
			return errors.Wrap(err, "get cfg pod list")
		}
		if k8s.HasStatefulSetChanged(&cfgSfs, &cfgList) {
			log.Info("waiting for config RS update")
			return nil
		}
	}

	log.Info("StatefulSet is changed, starting smart update")

	if sfs.Status.ReadyReplicas < sfs.Status.Replicas {
		log.Info("can't start/continue 'SmartUpdate': waiting for all replicas are ready")
		return nil
	}

	waitLimit := int(replset.LivenessProbe.InitialDelaySeconds)

	updatePod := func(pod *corev1.Pod) error {
		updateRevision := sfs.Status.UpdateRevision
		if pod.Labels[naming.LabelKubernetesComponent] == "arbiter" {
			arbiterSfs, err := r.getArbiterStatefulset(ctx, cr, replset)
			if err != nil {
				return errors.Wrap(err, "failed to get arbiter statefulset")
			}

			updateRevision = arbiterSfs.Status.UpdateRevision
		}

		if err := r.applyNWait(ctx, cr, replset, updateRevision, pod, waitLimit); err != nil {
			return errors.Wrap(err, "failed to apply changes")
		}
		return nil
	}

	if rsStatus, ok := cr.Status.Replsets[replset.Name]; !ok || !rsStatus.Initialized {
		log.Info("replset wasn't initialized. Continuing smart update")

		for _, pod := range list.Items {
			log.Info("apply changes to pod", "pod", pod.Name)

			if err := updatePod(&pod); err != nil {
				return err
			}
		}

		log.Info("smart update finished for statefulset")

		return nil
	}

	if pod, ok := podBlockingClaimRollout(sfs, list.Items); ok {
		if blocked, err := r.smartUpdateBlocked(ctx, cr, sfs); err != nil || blocked {
			return err
		}

		isPrimary, err := r.isPodPrimary(ctx, cr, pod, replset)
		if err != nil {
			return errors.Wrap(err, "is pod primary")
		}
		if isPrimary {
			if err := r.stepDownPrimary(ctx, cr, replset, sfs, pod); err != nil {
				return err
			}
		}

		log.Info("statefulset can't create missing pods until this pod has its volume claims, recreating it", "pod", pod.Name)

		return r.recreateNWait(ctx, cr, sfs.Status.UpdateRevision, &pod, waitLimit)
	}

	if rsStatus, ok := cr.Status.Replsets[replset.Name]; ok {
		// Members are reported only after the replset is reconciled (e.g. added
		// as a shard). Until then, pods outside the replset have no users and
		// can't be checked for primary.
		if len(rsStatus.Members) == 0 {
			log.Info("can't start/continue 'SmartUpdate': waiting for replset members")
			return nil
		}

		for _, pod := range list.Items {
			if _, ok := rsStatus.Members[pod.Name]; !ok {
				log.Info("pod is not a member of replset, updating it", "pod", pod.Name, "members", rsStatus.Members)

				if err := updatePod(&pod); err != nil {
					return err
				}

				return nil
			}
		}
	}

	if blocked, err := r.smartUpdateBlocked(ctx, cr, sfs); err != nil || blocked {
		return err
	}

	if sfs.Name == cr.Name+"-"+api.ConfigReplSetName {
		err = r.disableBalancer(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "failed to stop balancer")
		}
	}

	component := sfs.Labels[naming.LabelKubernetesComponent]
	canStepDown := component != naming.ComponentNonVoting && component != naming.ComponentHidden

	missingClaims := podsMissingClaimVolumes(sfs, list.Items)
	if missingClaims {
		log.Info("pods are missing a volume claim, updating them from the lowest ordinal")
		sortPodsByOrdinal(list.Items, func(i, j int) bool { return i < j })
	} else {
		sortPodsByOrdinal(list.Items, func(i, j int) bool { return i > j })
	}

	var primaryPod corev1.Pod
	for _, pod := range list.Items {
		isPrimary, err := r.isPodPrimary(ctx, cr, pod, replset)
		if err != nil {
			return errors.Wrap(err, "is pod primary")
		}
		if isPrimary && missingClaims && podsMissingClaimVolumes(sfs, []corev1.Pod{pod}) {
			if err := r.stepDownPrimary(ctx, cr, replset, sfs, pod); err != nil {
				return err
			}
		} else if isPrimary {
			primaryPod = pod
			log.Info("primary pod detected", "pod", pod.Name)
			continue
		}

		log.Info("apply changes to secondary pod", "pod", pod.Name)

		if err := updatePod(&pod); err != nil {
			return err
		}
	}

	// If the primary is external, we can't match it with a running pod and it'll have an empty name
	if canStepDown && len(primaryPod.Name) > 0 {
		updateRevision := sfs.Status.UpdateRevision

		resized := primaryPod.Labels["controller-revision-hash"] == updateRevision
		if !resized {
			resized, err = r.tryInPlaceResize(ctx, cr, replset, updateRevision, &primaryPod)
			if err != nil {
				return errors.Wrap(err, "in-place resize primary")
			}
		}

		if resized {
			log.Info("primary pod is up to date, no step down needed", "pod", primaryPod.Name)
			if err := r.waitPodRestart(ctx, cr, updateRevision, &primaryPod, waitLimit); err != nil {
				return errors.Wrap(err, "wait primary pod ready")
			}
		} else {
			if err := r.stepDownPrimary(ctx, cr, replset, sfs, primaryPod); err != nil {
				return err
			}

			log.Info("apply changes to primary pod", "pod", primaryPod.Name)
			if err := r.recreateNWait(ctx, cr, updateRevision, &primaryPod, waitLimit); err != nil {
				return errors.Wrap(err, "failed to apply changes")
			}
		}
	}

	log.Info("smart update finished for statefulset")

	return nil
}

const (
	maxStepDownLag          = 10 * time.Second
	replicationStallTimeout = 30 * time.Second
	secondaryCatchUpTimeout = 2 * time.Minute
)

func (r *ReconcilePerconaServerMongoDB) stepDownPrimary(ctx context.Context, cr *api.PerconaServerMongoDB, replset *api.ReplsetSpec, sfs *appsv1.StatefulSet, primaryPod corev1.Pod) error {
	log := logf.FromContext(ctx)

	forceStepDown := replset.Size == 1
	sslChanged := isSSLChanged(sfs, &primaryPod)

	client, err := r.mongoClientWithRole(ctx, cr, replset, api.RoleClusterAdmin)
	if err != nil {
		return errors.Wrap(err, "get mongo client")
	}

	defer func() {
		err := client.Disconnect(ctx)
		if err != nil {
			log.Error(err, "failed to close connection")
		}
	}()

	if !forceStepDown {
		err := client.WaitSecondaryCatchUp(ctx, maxStepDownLag, replicationStallTimeout, secondaryCatchUpTimeout)
		// a cert change may break replication until the primary is restarted too
		if sslChanged && errors.Is(err, mongo.ErrReplicationStalled) {
			// a member may be broken, don't kill the primary if nobody can replace it
			if err := r.checkElectableSecondary(ctx, cr, client); err != nil {
				r.recorder.Eventf(cr, &primaryPod, corev1.EventTypeWarning, "SecondaryNotCaughtUp", "StepDown",
					"Replset %s: forced step down postponed, primary %s is not stepped down: %v", replset.Name, primaryPod.Name, err)
				return errors.Wrap(err, "check electable secondary before forced step down")
			}
			log.Info("replication stalled after SSL change, doing forced step down", "reason", err.Error())
			r.recorder.Eventf(cr, &primaryPod, corev1.EventTypeWarning, "ForcedStepDown", "StepDown",
				"Replset %s: replication stalled after SSL change, forcing step down of %s: %v", replset.Name, primaryPod.Name, err)
			forceStepDown = true
		} else if err != nil {
			r.recorder.Eventf(cr, &primaryPod, corev1.EventTypeWarning, "SecondaryNotCaughtUp", "StepDown",
				"Replset %s: smart update postponed, primary %s is not stepped down: %v", replset.Name, primaryPod.Name, err)
			return errors.Wrap(err, "wait secondary catch up")
		}
	}

	log.Info("doing step down...", "force", forceStepDown, "sslChanged", sslChanged)
	if err := client.StepDown(ctx, 60, forceStepDown); err != nil {
		return errors.Wrap(err, "failed to do step down")
	}

	return nil
}

// checkElectableSecondary returns an error unless some electable member other than the primary
// sees itself as SECONDARY, so a forced step down can't leave the replset without a primary.
func (r *ReconcilePerconaServerMongoDB) checkElectableSecondary(ctx context.Context, cr *api.PerconaServerMongoDB, client mongo.Client) error {
	log := logf.FromContext(ctx)

	cfg, err := client.ReadConfig(ctx)
	if err != nil {
		return errors.Wrap(err, "read replset config")
	}
	status, err := client.RSStatus(ctx)
	if err != nil {
		return errors.Wrap(err, "get replset status")
	}
	primary := status.Primary()
	if primary == nil {
		return errors.New("primary not found in replset status")
	}

	hosts := mongo.ElectableHosts(cfg, primary.Name)
	if len(hosts) == 0 {
		return errors.New("no electable member besides the primary")
	}

	reasons := make([]string, 0, len(hosts))
	for _, host := range hosts {
		state, err := r.memberSelfState(ctx, cr, host)
		if err != nil {
			// driver errors are too long for an event, unready pods also have no DNS record
			log.Info("can't get member state", "host", host, "error", err.Error())
			reasons = append(reasons, host+": state unknown")
			continue
		}
		if state == mongo.MemberStateSecondary {
			return nil
		}
		reasons = append(reasons, fmt.Sprintf("%s: %s", host, mongo.MemberStateStrings[state]))
	}

	return errors.Errorf("no electable member is a working secondary: %s", strings.Join(reasons, "; "))
}

// memberSelfState connects to the member directly and returns the state it reports for itself.
func (r *ReconcilePerconaServerMongoDB) memberSelfState(ctx context.Context, cr *api.PerconaServerMongoDB, host string) (mongo.MemberState, error) {
	log := logf.FromContext(ctx)

	client, err := r.getMongoClientProvider().Standalone(ctx, cr, api.RoleClusterAdmin, host, cr.TLSEnabled(), mongo.WithoutRetry())
	if err != nil {
		return 0, errors.Wrap(err, "connect")
	}
	defer func() {
		if err := client.Disconnect(ctx); err != nil {
			log.Error(err, "failed to close connection")
		}
	}()

	status, err := client.RSStatus(ctx)
	if errors.Is(err, mongo.ErrInvalidReplsetConfig) {
		return mongo.MemberStateRemoved, nil
	}
	if err != nil {
		return 0, errors.Wrap(err, "get replset status")
	}

	self := status.GetSelf()
	if self == nil {
		return 0, errors.New("member is not in its own replset status")
	}

	return self.State, nil
}

func isSSLChanged(sfs *appsv1.StatefulSet, pod *corev1.Pod) bool {
	for _, key := range []string{naming.AnnotationSSLHash, naming.AnnotationSSLInternalHash} {
		if sfs.Spec.Template.Annotations[key] != pod.Annotations[key] {
			return true
		}
	}
	return false
}

// smartUpdateBlocked reports whether a PVC shrink, backup or PBM job forbids restarting pods.
func (r *ReconcilePerconaServerMongoDB) smartUpdateBlocked(ctx context.Context, cr *api.PerconaServerMongoDB, sfs *appsv1.StatefulSet) (bool, error) {
	log := logf.FromContext(ctx).WithName("SmartUpdate").WithValues("statefulset", sfs.Name)

	if cr.IsPVCShrinkInProgress() {
		log.Info("can't start 'SmartUpdate': PVC shrink in progress")
		return true, nil
	}

	isBackupRunning, err := r.isBackupRunning(ctx, cr)
	if err != nil {
		return false, errors.Wrap(err, "failed to check active backups")
	}
	if isBackupRunning {
		log.Info("can't start 'SmartUpdate': waiting for running backups to be finished")
		return true, nil
	}

	hasActiveJobs, err := backup.HasActiveJobs(ctx, r.newPBM, r.client, cr, backup.Job{}, backup.NotPITRLock)
	if err != nil {
		if cr.Status.State == api.AppStateError {
			log.Info("Failed to check active jobs. Proceeding with Smart Update because the cluster is in an error state", "error", err.Error())
		} else {
			return false, errors.Wrap(err, "failed to check active jobs")
		}
	}

	_, ok := sfs.Annotations[api.AnnotationRestoreInProgress]
	if !ok && hasActiveJobs {
		log.Info("can't start 'SmartUpdate': waiting for active jobs to be finished")
		return true, nil
	}

	return false, nil
}

// podsMissingClaimVolumes reports whether a pod lacks a volume for one of the claim templates.
func podsMissingClaimVolumes(sfs *appsv1.StatefulSet, pods []corev1.Pod) bool {
	for _, pod := range pods {
		for _, vct := range sfs.Spec.VolumeClaimTemplates {
			if !slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == vct.Name }) {
				return true
			}
		}
	}

	return false
}

func podBlockingClaimRollout(sfs *appsv1.StatefulSet, pods []corev1.Pod) (corev1.Pod, bool) {
	if sfs.Spec.Replicas == nil || len(pods) >= int(*sfs.Spec.Replicas) {
		return corev1.Pod{}, false
	}

	pods = slices.Clone(pods)
	sortPodsByOrdinal(pods, func(i, j int) bool { return i < j })

	for _, pod := range pods {
		if podsMissingClaimVolumes(sfs, []corev1.Pod{pod}) {
			return pod, true
		}
	}

	return corev1.Pod{}, false
}

func (r *ReconcilePerconaServerMongoDB) shouldUpdateMongosFirst(ctx context.Context, cr *api.PerconaServerMongoDB) (bool, error) {
	if !cr.Spec.Sharding.Enabled {
		return false, nil
	}

	_, ok := cr.Annotations[api.AnnotationUpdateMongosFirst]
	return ok, nil
}

func (r *ReconcilePerconaServerMongoDB) setUpdateMongosFirst(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if !cr.Spec.Sharding.Enabled {
		return nil
	}
	if _, ok := cr.Annotations[api.AnnotationUpdateMongosFirst]; ok {
		return nil
	}

	orig := cr.DeepCopy()
	if cr.Annotations == nil {
		cr.Annotations = make(map[string]string)
	}
	cr.Annotations[api.AnnotationUpdateMongosFirst] = "true"

	if err := r.patchCR(ctx, cr, orig); err != nil {
		cr.Annotations = orig.Annotations
		return err
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) unsetUpdateMongosFirst(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if !cr.Spec.Sharding.Enabled {
		return nil
	}
	if _, ok := cr.Annotations[api.AnnotationUpdateMongosFirst]; !ok {
		return nil
	}

	orig := cr.DeepCopy()
	delete(cr.Annotations, api.AnnotationUpdateMongosFirst)

	if err := r.patchCR(ctx, cr, orig); err != nil {
		cr.Annotations = orig.Annotations
		return err
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) setPrimary(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, expectedPrimary corev1.Pod) error {
	primary, err := r.isPodPrimary(ctx, cr, expectedPrimary, rs)
	if err != nil {
		return errors.Wrap(err, "is pod primary")
	}
	if primary {
		return nil
	}

	sts, err := r.getRsStatefulset(ctx, cr, rs.Name)
	if err != nil {
		return errors.Wrap(err, "get rs statefulset")
	}
	pods := &corev1.PodList{}
	err = r.client.List(ctx,
		pods,
		&client.ListOptions{
			Namespace:     cr.Namespace,
			LabelSelector: labels.SelectorFromSet(sts.Spec.Template.Labels),
		},
	)
	if err != nil {
		return errors.Wrap(err, "get rs statefulset")
	}

	sleepSeconds := int(*rs.TerminationGracePeriodSeconds) * len(pods.Items)

	var primaryPod corev1.Pod
	for _, pod := range pods.Items {
		if expectedPrimary.Name == pod.Name {
			continue
		}
		primary, err := r.isPodPrimary(ctx, cr, pod, rs)
		if err != nil {
			return errors.Wrap(err, "is pod primary")
		}
		// If we found a primary, we need to call `replSetStepDown` on it after calling `replSetFreeze` on all other pods
		if primary {
			primaryPod = pod
			continue
		}
		err = r.freezePod(ctx, cr, rs, pod, sleepSeconds)
		if err != nil {
			return errors.Wrapf(err, "failed to freeze %s pod", pod.Name)
		}
	}

	if primaryPod.Name == "" {
		return nil
	}

	if err := r.stepDownPod(ctx, cr, rs, primaryPod, sleepSeconds); err != nil {
		return errors.Wrap(err, "failed to step down primary pod")
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) stepDownPod(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, pod corev1.Pod, seconds int) error {
	log := logf.FromContext(ctx)

	mgoClient, err := r.standaloneClientWithRole(ctx, cr, rs, api.RoleClusterAdmin, pod)
	if err != nil {
		return errors.Wrap(err, "failed to create standalone client")
	}
	defer func() {
		err := mgoClient.Disconnect(ctx)
		if err != nil {
			log.Error(err, "failed to close connection")
		}
	}()
	if err := mgoClient.StepDown(ctx, seconds, false); err != nil {
		return errors.Wrap(err, "failed to step down")
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) freezePod(ctx context.Context, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, pod corev1.Pod, seconds int) error {
	log := logf.FromContext(ctx)

	mgoClient, err := r.standaloneClientWithRole(ctx, cr, rs, api.RoleClusterAdmin, pod)
	if err != nil {
		return errors.Wrap(err, "failed to create standalone client")
	}
	defer func() {
		err := mgoClient.Disconnect(ctx)
		if err != nil {
			log.Error(err, "failed to close connection")
		}
	}()
	if err := mgoClient.Freeze(ctx, seconds); err != nil {
		return errors.Wrap(err, "failed to freeze")
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) isPodPrimary(ctx context.Context, cr *api.PerconaServerMongoDB, pod corev1.Pod, rs *api.ReplsetSpec) (bool, error) {
	log := logf.FromContext(ctx)

	mgoClient, err := r.standaloneClientWithRole(ctx, cr, rs, api.RoleClusterAdmin, pod)
	if err != nil {
		return false, errors.Wrap(err, "failed to create standalone client")
	}
	defer func() {
		err := mgoClient.Disconnect(ctx)
		if err != nil {
			log.Error(err, "failed to close connection")
		}
	}()

	isMaster, err := mgoClient.IsMaster(ctx)
	if err != nil {
		return false, errors.Wrap(err, "is master")
	}

	return isMaster.IsMaster, nil
}

func (r *ReconcilePerconaServerMongoDB) smartMongosUpdate(ctx context.Context, cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) error {
	log := logf.FromContext(ctx)

	if cr.Spec.Sharding.Mongos.Size == 0 || cr.Spec.UpdateStrategy != api.SmartUpdateStatefulSetStrategyType {
		// there is no mongos smart update to wait for
		if err := r.unsetUpdateMongosFirst(ctx, cr); err != nil {
			return errors.Wrap(err, "unset update mongos first")
		}
		return nil
	}

	list, err := r.getMongosPods(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get mongos pods")
	}

	if !k8s.HasStatefulSetChanged(sts, &list) {
		// Nothing to update first, mongod must not wait for mongos.
		if err := r.unsetUpdateMongosFirst(ctx, cr); err != nil {
			return errors.Wrap(err, "unset update mongos first")
		}
		return nil
	}

	if k8s.IsStatefulSetStatusStale(sts) {
		log.Info("waiting for statefulset to be observed", "name", sts.Name,
			"generation", sts.Generation, "observedGeneration", sts.Status.ObservedGeneration)
		return nil
	}

	log.Info("StatefulSet is changed, starting smart update", "name", sts.Name)

	if sts.Status.ReadyReplicas < sts.Status.Replicas {
		log.Info("can't start/continue 'SmartUpdate': waiting for all replicas are ready")
		return nil
	}

	isBackupRunning, err := r.isBackupRunning(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "failed to check active backups")
	}
	if isBackupRunning {
		log.Info("can't start 'SmartUpdate': waiting for running backups to be finished")
		return nil
	}

	hasActiveJobs, err := backup.HasActiveJobs(ctx, r.newPBM, r.client, cr, backup.Job{}, backup.NotPITRLock)
	if err != nil {
		return errors.Wrap(err, "failed to check active jobs")
	}

	if hasActiveJobs {
		log.Info("can't start 'SmartUpdate': waiting for active jobs to be finished")
		return nil
	}

	waitLimit := int(cr.Spec.Sharding.Mongos.LivenessProbe.InitialDelaySeconds)

	// Roll out pods in ascending ordinal order (pod-0 -> pod-N).
	//
	// The order doesn't matter for mongos itself, but it does matter right after the
	// mongos StatefulSet is re-created with orphaned pods: reconcileMongosStatefulset
	// deletes and re-creates it whenever the log volumeClaimTemplate is added or removed,
	// because volumeClaimTemplates are immutable.
	//
	// The adopted pods still run the old spec, so on every sync the StatefulSet controller
	// walks them in ascending order and tries to patch the first pod whose volumes don't
	// match the new template. That patch is always rejected, since a running pod's volumes
	// can't be changed, and the sync aborts there without touching any higher ordinal.
	//
	// Descending order would deadlock: pod-N is deleted, but the controller keeps failing
	// on pod-0 and never re-creates pod-N. Ascending order keeps the pod we delete the same
	// pod the controller is stuck on, so every deletion lets it advance one ordinal.
	sortPodsByOrdinal(list.Items, func(i, j int) bool { return i < j })

	for _, pod := range list.Items {
		if err := r.applyNWait(ctx, cr, nil, sts.Status.UpdateRevision, &pod, waitLimit); err != nil {
			return errors.Wrap(err, "failed to apply changes")
		}
	}
	if err := r.unsetUpdateMongosFirst(ctx, cr); err != nil {
		return errors.Wrap(err, "unset update mongos first")
	}
	log.Info("smart update finished for mongos statefulset")

	return nil
}

func sortPodsByOrdinal(pods []corev1.Pod, less func(i, j int) bool) {
	sort.Slice(pods, func(i, j int) bool {
		oi, oj := podOrdinal(&pods[i]), podOrdinal(&pods[j])
		return less(oi, oj)
	})
}

func podOrdinal(pod *corev1.Pod) int {
	val, ok := pod.GetLabels()[appsv1.PodIndexLabel]
	if !ok {
		return -1
	}
	ordinal, err := strconv.Atoi(val)
	if err != nil || ordinal < 0 {
		return -1
	}
	return ordinal
}

func (r *ReconcilePerconaServerMongoDB) isStsListUpToDate(ctx context.Context, cr *api.PerconaServerMongoDB, stsList *appsv1.StatefulSetList) (bool, error) {
	for _, s := range stsList.Items {
		podList := new(corev1.PodList)
		if err := r.client.List(ctx, podList,
			&client.ListOptions{
				Namespace:     cr.Namespace,
				LabelSelector: labels.SelectorFromSet(s.Labels),
			}); err != nil {
			return false, errors.Errorf("failed to get statefulset %s pods: %v", s.Name, err)
		}
		if s.Status.UpdatedReplicas < s.Status.Replicas || k8s.HasStatefulSetChanged(&s, podList) {
			logf.FromContext(ctx).Info("StatefulSet is not up to date", "sts", s.Name)
			return false, nil
		}
	}
	return true, nil
}

func (r *ReconcilePerconaServerMongoDB) isAllSfsUpToDate(ctx context.Context, cr *api.PerconaServerMongoDB) (bool, error) {
	sfsList := appsv1.StatefulSetList{}
	if err := r.client.List(ctx, &sfsList,
		&client.ListOptions{
			Namespace: cr.Namespace,
			LabelSelector: labels.SelectorFromSet(map[string]string{
				naming.LabelKubernetesInstance: cr.Name,
			}),
		},
	); err != nil {
		return false, errors.Wrap(err, "failed to get statefulset list")
	}

	return r.isStsListUpToDate(ctx, cr, &sfsList)
}

func (r *ReconcilePerconaServerMongoDB) applyNWait(ctx context.Context, cr *api.PerconaServerMongoDB, replset *api.ReplsetSpec, updateRevision string, pod *corev1.Pod, waitLimit int) error {
	if pod.Labels["controller-revision-hash"] != updateRevision {
		resized, err := r.tryInPlaceResize(ctx, cr, replset, updateRevision, pod)
		if err != nil {
			return errors.Wrap(err, "in-place resize")
		}
		if resized {
			return errors.Wrap(r.waitPodRestart(ctx, cr, updateRevision, pod, waitLimit), "wait pod ready")
		}
	}

	return r.recreateNWait(ctx, cr, updateRevision, pod, waitLimit)
}

func (r *ReconcilePerconaServerMongoDB) recreateNWait(ctx context.Context, cr *api.PerconaServerMongoDB, updateRevision string, pod *corev1.Pod, waitLimit int) error {
	if pod.ObjectMeta.Labels["controller-revision-hash"] == updateRevision {
		logf.FromContext(ctx).Info("Pod already updated", "pod", pod.Name)
	} else {
		if err := r.client.Delete(ctx, pod); err != nil {
			return errors.Wrap(err, "delete pod")
		}
	}

	if err := r.waitPodRestart(ctx, cr, updateRevision, pod, waitLimit); err != nil {
		return errors.Wrap(err, "wait pod restart")
	}

	return nil
}

const defaultPodRestartPoll = time.Second

func (r *ReconcilePerconaServerMongoDB) waitPodRestart(ctx context.Context, cr *api.PerconaServerMongoDB, updateRevision string, pod *corev1.Pod, waitLimit int) error {
	poll := r.podRestartPoll
	if poll <= 0 {
		poll = defaultPodRestartPoll
	}

	statusConflict := false
	for range waitLimit {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}

		err := r.client.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, pod)
		if err != nil && !k8sErrors.IsNotFound(err) {
			return errors.Wrap(err, "get pod")
		}

		// We update status in every loop to not wait until the end of smart update.
		// A conflict means the CR changed since this reconcile read it, so every
		// later CR write in this reconcile conflicts too. The restart goes on
		// without status updates and the next reconcile starts from the new CR.
		if !statusConflict {
			if err := r.updateStatus(ctx, cr, nil, api.AppStateInit); err != nil {
				if !k8sErrors.IsConflict(err) {
					return errors.Wrap(err, "update status")
				}
				statusConflict = true
				logf.FromContext(ctx).V(1).Info("CR changed during pod restart, skipping status updates", "pod", pod.Name)
			}
		}

		ready := false
		for _, container := range pod.Status.ContainerStatuses {
			switch container.Name {
			case naming.ContainerMongod, naming.ContainerMongos, naming.ContainerNonVoting, naming.ContainerArbiter, naming.ContainerHidden:
				ready = container.Ready
			}
		}

		if pod.Status.Phase == corev1.PodRunning && pod.ObjectMeta.Labels["controller-revision-hash"] == updateRevision && ready {
			logf.FromContext(ctx).Info("Pod started", "pod", pod.Name)
			return nil
		}
	}

	return errors.New("reach pod wait limit")
}

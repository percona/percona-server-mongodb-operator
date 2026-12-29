package perconaservermongodb

import (
	"context"
	"fmt"
	"slices"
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
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	"github.com/percona/percona-server-mongodb-operator/pkg/util"
)

func (r *ReconcilePerconaServerMongoDB) smartUpdate(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	sfs *appsv1.StatefulSet,
	replset *api.ReplsetSpec,
	group membergroup.Group,
) error {
	log := logf.FromContext(ctx).
		WithName("SmartUpdate").
		WithValues("statefulset", sfs.Name, "replset", replset.Name, "group", group.Name)

	// Every pod is about to be deleted, so no point rolling
	if cr.Spec.Pause {
		log.V(1).Info("cluster is paused, skipping smart update")
		return nil
	}

	if group.Replicas == 0 {
		return nil
	}

	if cr.Spec.UpdateStrategy != api.SmartUpdateStatefulSetStrategyType {
		return nil
	}

	list := corev1.PodList{}
	if err := r.client.List(ctx,
		&list,
		&client.ListOptions{
			Namespace:     cr.Namespace,
			LabelSelector: labels.SelectorFromSet(group.Labels),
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

	// Disruption safety is a replica-set-level property. Separate PDBs and
	// StatefulSets give no combined MongoDB quorum guarantee, and a group-local
	// readiness check cannot see an unavailable voter in a sibling group.
	set, err := membergroup.Resolve(cr, replset)
	if err != nil {
		return errors.Wrapf(err, "resolve member groups for %s", replset.Name)
	}
	voters, err := r.replsetVoters(ctx, cr, replset, set)
	if err != nil {
		return errors.Wrap(err, "check replset voter availability")
	}
	if !canRestartMember(group, voters) {
		log := log.WithValues("unavailable", unavailableVoterNames(voters))

		// A missing pod of this StatefulSet can also be the cause: once a volume
		// claim is added, the StatefulSet controller can't recreate a missing pod
		// until the lowest pod without the claim is recreated. Restarting another
		// voter while one is already down risks quorum, so the operator waits and
		// leaves that decision to a human.
		if pod, blocked := podBlockingClaimRollout(sfs, list.Items); blocked {
			log.Info("can't start/continue 'SmartUpdate': a voting member of this replica set is unavailable, "+
				"and the statefulset can't recreate its missing pods until this pod gets its volume claims. "+
				"Delete the pod manually to continue if losing one more voter is acceptable",
				"pod", pod.Name)
			return nil
		}

		log.Info("can't start/continue 'SmartUpdate': waiting for unavailable voting members of this replica set")
		return nil
	}

	waitLimit := int(group.LivenessProbe.InitialDelaySeconds)

	updatePod := func(pod *corev1.Pod) error {
		if err := r.applyNWait(ctx, cr, replset, sfs.Status.UpdateRevision, pod, waitLimit); err != nil {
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

		if group.DataBearing {
			isPrimary, err := r.isPodPrimary(ctx, cr, pod, replset)
			if err != nil {
				return errors.Wrap(err, "is pod primary")
			}
			if isPrimary {
				if err := r.stepDownPrimary(ctx, cr, replset, set); err != nil {
					return err
				}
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

	missingClaims := podsMissingClaimVolumes(sfs, list.Items)
	if missingClaims {
		log.Info("pods are missing a volume claim, updating them from the lowest ordinal")
		util.SortPodsByOrdinalAsc(list.Items)
	} else {
		util.SortPodsByOrdinalDesc(list.Items)
	}

	var primaryPod corev1.Pod
	for _, pod := range list.Items {
		// Only ask a group that can hold data. An arbiter is never the primary,
		// and replicates no admin database for the probe to authenticate
		// against, so asking fails rather than answers.
		if group.DataBearing {
			isPrimary, err := r.isPodPrimary(ctx, cr, pod, replset)
			if err != nil {
				return errors.Wrap(err, "is pod primary")
			}
			if isPrimary && missingClaims && podsMissingClaimVolumes(sfs, []corev1.Pod{pod}) {
				// The primary must be recreated to get its volume claims,
				// and it goes first: hand the primary over beforehand.
				if err := r.stepDownPrimary(ctx, cr, replset, set); err != nil {
					return err
				}
			} else if isPrimary {
				primaryPod = pod
				log.Info("primary pod detected", "pod", pod.Name)
				continue
			}
		}

		log.Info("apply changes to pod", "pod", pod.Name)

		if err := updatePod(&pod); err != nil {
			return err
		}
	}

	// Step down only when this group actually holds the live primary.
	// If the primary is external, we can't match it with a running pod and it'll have an empty name.
	if len(primaryPod.Name) > 0 {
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
			if err := r.stepDownPrimary(ctx, cr, replset, set); err != nil {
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

// voter is a replica set member that has a vote.
type voter struct {
	// name is the pod name, or the host of a member that has no pod.
	name string
	// group is empty for a member that belongs to no declared member group.
	group       string
	dataBearing bool
	available   bool
	external    bool
}

// replsetVoters lists the voting members of the replica set.
//
// Votes come from the live config, since the CR can be ahead of it: a member
// whose votes were just set to 0 still counts towards the majority until the
// replica set is reconfigured. The CR is used only when there is no config yet
// or no member can report it.
func (r *ReconcilePerconaServerMongoDB) replsetVoters(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	set *membergroup.Set,
) ([]voter, error) {
	pods, err := psmdb.GetOutdatedRSPods(ctx, r.client, cr, rs.Name)
	if err != nil {
		return nil, errors.Wrapf(err, "get pods of replset %s", rs.Name)
	}

	if !cr.Status.Replsets[rs.Name].Initialized {
		return declaredVoters(cr, rs, set, pods.Items), nil
	}

	var readable []corev1.Pod
	for _, pod := range pods.Items {
		if group, ok := set.GetByLabels(pod.Labels); ok && IsReadyDataBearingPod(group, &pod) {
			readable = append(readable, pod)
		}
	}

	cnf, status, ok := r.readLiveReplset(ctx, cr, rs, readable)
	if !ok {
		logf.FromContext(ctx).Info("no member could report the replica set config, using the votes declared in the CR", "replset", rs.Name)
		return declaredVoters(cr, rs, set, pods.Items), nil
	}

	return r.liveVoters(ctx, cr, rs, set, pods.Items, cnf, status), nil
}

// declaredVoters lists the voting members the CR asks for. A declared pod that
// doesn't exist is unavailable.
func declaredVoters(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, set *membergroup.Set, pods []corev1.Pod) []voter {
	var voters []voter
	for _, group := range set.GetAll() {
		if group.Member.Votes == 0 {
			continue
		}
		for _, name := range group.DesiredPodNames(cr, rs) {
			voters = append(voters, voter{
				name:        name,
				group:       group.Name,
				dataBearing: group.DataBearing,
				available: slices.ContainsFunc(pods, func(pod corev1.Pod) bool {
					return pod.Name == name && k8s.IsPodReady(pod)
				}),
			})
		}
	}
	return voters
}

// liveVoters lists the voting members in the live config. Members run by this
// cluster are available if their pod is ready. External ones have no pod here,
// so the replica set status decides.
func (r *ReconcilePerconaServerMongoDB) liveVoters(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	set *membergroup.Set,
	pods []corev1.Pod,
	cnf mongo.RSConfig,
	status mongo.Status,
) []voter {
	log := logf.FromContext(ctx)

	// Arbiters have no tags, so they can be matched only by host.
	podByHost := make(map[string]string, len(pods))
	podByName := make(map[string]corev1.Pod, len(pods))
	for _, pod := range pods {
		podByName[pod.Name] = pod

		host, err := psmdb.MongoHost(ctx, r.client, cr, cr.Spec.ClusterServiceDNSMode, rs, rs.Expose.Enabled, pod)
		if err != nil {
			log.V(1).Info("could not get the host of a pod", "pod", pod.Name, "error", err.Error())
			continue
		}
		podByHost[host] = pod.Name
	}

	groupByPodName := make(map[string]string)
	for _, group := range set.GetAll() {
		for _, name := range group.DesiredPodNames(cr, rs) {
			groupByPodName[name] = group.Name
		}
	}

	up := make(map[int]bool, len(status.Members))
	for _, member := range status.Members {
		switch member.State {
		case mongo.MemberStatePrimary, mongo.MemberStateSecondary, mongo.MemberStateArbiter:
			up[member.Id] = true
		}
	}

	var voters []voter
	for _, member := range cnf.Members {
		if member.Votes == 0 {
			continue
		}

		v := voter{name: member.Host, dataBearing: !member.ArbiterOnly}

		if _, ok := member.Tags["external"]; ok || (member.ArbiterOnly && isExternalArbiter(member, rs)) {
			v.external = true
			v.available = up[member.ID]
			voters = append(voters, v)
			continue
		}

		podName, ok := member.Tags["podName"]
		if !ok {
			podName, ok = podByHost[member.Host]
		}
		if ok {
			v.name = podName
			v.group = groupByPodName[podName]
			pod, exists := podByName[podName]
			v.available = exists && k8s.IsPodReady(pod)
		}
		voters = append(voters, v)
	}
	return voters
}

// canRestartMember reports whether SmartUpdate may take down one member of the
// group.
//
// A voting group waits for its own members. For other members of this cluster
// it waits only if the restart would leave too few data-bearing voters for a
// majority write: 4 mongods can be updated with the arbiter down (3 of 5 stay),
// 2 mongods can't (1 of 3). An external voter that is down counts against the
// majority, but isn't waited for on its own: this cluster can't bring it back.
// PodDisruptionBudgets don't cover any of this, since the operator deletes the
// pods itself.
func canRestartMember(group membergroup.Group, voters []voter) bool {
	votes, waiting := false, false
	for _, v := range voters {
		if v.group == group.Name {
			if !v.available {
				return false
			}
			votes = true
		}
		if !v.available && !v.external {
			waiting = true
		}
	}
	if !votes || !waiting {
		return true
	}

	// The CR can declare more voters than MongoDB allows.
	total := min(len(voters), mongo.MaxVotingMembers)

	left := total
	for _, v := range voters {
		if !v.dataBearing || !v.available {
			left--
		}
	}
	if group.DataBearing {
		left--
	}

	majority := total/2 + 1
	return left >= majority
}

func unavailableVoterNames(voters []voter) []string {
	var names []string
	for _, v := range voters {
		if !v.available {
			names = append(names, v.name)
		}
	}
	return names
}

func (r *ReconcilePerconaServerMongoDB) stepDownPrimary(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	set *membergroup.Set,
) error {
	log := logf.FromContext(ctx)

	// With no other member to take over, an unforced step-down can only fail.
	forceStepDown := set.GetPrimaryEligibleMemberCount() == 1
	log.Info("doing step down...", "force", forceStepDown)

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

	err = client.StepDown(ctx, 60, forceStepDown)
	if err != nil {
		if strings.Contains(err.Error(), "No electable secondaries caught up") {
			err = client.StepDown(ctx, 60, true)
			if err != nil {
				return errors.Wrap(err, "failed to do forced step down")
			}
		} else {
			return errors.Wrap(err, "failed to do step down")
		}
	}

	return nil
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
	util.SortPodsByOrdinalAsc(pods)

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

func (r *ReconcilePerconaServerMongoDB) setPrimary(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	set *membergroup.Set,
	expectedPrimary corev1.Pod,
) error {
	primary, err := r.isPodPrimary(ctx, cr, expectedPrimary, rs)
	if err != nil {
		return errors.Wrap(err, "is pod primary")
	}
	if primary {
		return nil
	}

	// The replacement must be selected from the whole replica set: the observed
	// primary can live in any group, and so can the healthy, caught-up member
	// we want to hand the primary to.
	pods, err := psmdb.GetOutdatedRSPods(ctx, r.client, cr, rs.Name)
	if err != nil {
		return errors.Wrap(err, "get replset pods")
	}

	sleepSeconds := int(*rs.TerminationGracePeriodSeconds) * len(pods.Items)

	candidates := make([]corev1.Pod, 0, len(pods.Items)) // these pods will be fronzen
	var primaryPod corev1.Pod                            // this holds the current primary pod

	for i := range pods.Items {
		pod := pods.Items[i]
		if expectedPrimary.Name == pod.Name {
			continue
		}

		// Arbiters cannot be frozen or stepped down, and cannot even be
		// connected to as clusterAdmin.
		if isArbiterPod(&pod, set) {
			continue
		}

		isPrimary, err := r.isPodPrimary(ctx, cr, pod, rs)
		if err != nil {
			return errors.Wrap(err, "is pod primary")
		}
		if isPrimary {
			primaryPod = pod
			continue
		}

		candidates = append(candidates, pod)
	}

	if primaryPod.Name == "" {
		logf.FromContext(ctx).Info(
			"no primary to step down, leaving members electable",
			"replset", rs.Name, "expectedPrimary", expectedPrimary.Name)
		return nil
	}

	// Freeze every other candidate first, so the step down below can only be
	// won by expectedPrimary.
	for i := range candidates {
		if err := r.freezePod(ctx, cr, rs, candidates[i], sleepSeconds); err != nil {
			return errors.Wrapf(err, "failed to freeze %s pod", candidates[i].Name)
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
	util.SortPodsByOrdinalAsc(list.Items)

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
			if isMemberContainer(container.Name) {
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

// isArbiterPod returns true if the pod contains an arbiter container
func isArbiterPod(pod *corev1.Pod, set *membergroup.Set) bool {
	if group, ok := set.GetByLabels(pod.Labels); ok {
		return !group.DataBearing
	}

	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == naming.ContainerArbiter {
			return true
		}
	}

	return false
}

func isMemberContainer(name string) bool {
	switch name {
	case naming.ContainerMongod, naming.ContainerMongos,
		naming.ContainerNonVoting, naming.ContainerArbiter, naming.ContainerHidden:
		return true
	}
	return false
}

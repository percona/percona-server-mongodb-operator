package perconaservermongodb

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
)

func (r *ReconcilePerconaServerMongoDB) updateStatus(ctx context.Context, cr *api.PerconaServerMongoDB, reconcileErr error, clusterState api.AppState) error {
	if clusterState == api.AppStateNone {
		clusterState = api.AppStateInit
	}

	log := logf.FromContext(ctx)

	clusterCondition := api.ClusterCondition{
		Status:             api.ConditionTrue,
		Type:               api.AppStateInit,
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
	if reconcileErr != nil {
		if cr.Status.State != api.AppStateError {
			clusterCondition = api.ClusterCondition{
				Status:             api.ConditionTrue,
				Type:               api.AppStateError,
				Message:            reconcileErr.Error(),
				Reason:             "ErrorReconcile",
				LastTransitionTime: metav1.NewTime(time.Now()),
			}
			cr.Status.AddCondition(clusterCondition)
		}

		cr.Status.Message = "Error: " + reconcileErr.Error()
		cr.Status.State = api.AppStateError

		if err := r.updateImageUpgradeCondition(ctx, cr); err != nil {
			log.Error(err, "update image upgrade condition")
		}

		return r.writeStatus(ctx, cr)
	}

	cr.Status.Message = ""

	replsetsReady := 0
	replsetsStopping := 0
	replsetsPaused := 0
	inProgress := false

	repls := cr.Spec.Replsets
	if cr.Spec.Sharding.Enabled && cr.Spec.Sharding.ConfigsvrReplSet != nil {
		repls = append(repls, cr.Spec.Sharding.ConfigsvrReplSet)
	} else {
		delete(cr.Status.Replsets, api.ConfigReplSetName)
		for i := range cr.Status.Replsets {
			rs := cr.Status.Replsets[i]
			rs.AddedAsShard = nil
			cr.Status.Replsets[i] = rs
		}
	}

	leftRsStatuses := make(map[string]api.ReplsetStatus)
	for _, repl := range repls {
		if v, ok := cr.Status.Replsets[repl.Name]; ok {
			leftRsStatuses[repl.Name] = v
		}
	}

	cr.Status.Replsets = leftRsStatuses

	// Prune stale entries from status.search. When search is disabled
	// cluster-wide, clear the map entirely so the field disappears
	// from the serialized status (omitempty + nil map).
	if !cr.IsSearchEnabled() {
		cr.Status.Search = nil
	} else {
		leftSearch := make(map[string]api.SearchStatus, len(cr.Status.Search))
		for _, repl := range repls {
			if repl.ClusterRole == api.ClusterRoleConfigSvr {
				continue
			}
			if v, ok := cr.Status.Search[repl.Name]; ok {
				leftSearch[repl.Name] = v
			}
		}
		cr.Status.Search = leftSearch
	}
	cr.Status.Size = 0
	cr.Status.Ready = 0
	for _, rs := range repls {
		status, err := r.rsStatus(ctx, cr, rs)
		if err != nil {
			return errors.Wrapf(err, "get replset %v status", rs.Name)
		}

		currentRSstatus, ok := cr.Status.Replsets[rs.Name]
		if !ok {
			currentRSstatus = api.ReplsetStatus{}
		}

		status.Members = currentRSstatus.Members
		status.Initialized = currentRSstatus.Initialized
		status.AddedAsShard = currentRSstatus.AddedAsShard

		switch status.Status {
		case api.AppStateReady:
			replsetsReady++
		case api.AppStateStopping:
			replsetsStopping++
		case api.AppStatePaused:
			replsetsPaused++
		}

		if status.Status != currentRSstatus.Status {
			rsCondition := api.ClusterCondition{
				Type:               status.Status,
				Status:             api.ConditionTrue,
				LastTransitionTime: metav1.NewTime(time.Now()),
			}

			switch status.Status {
			case api.AppStateReady:
				rsCondition.Reason = "RSReady"
				rsCondition.Message = rs.Name + ": ready"
			case api.AppStateStopping:
				rsCondition.Reason = "RSStopping"
				rsCondition.Message = rs.Name + ": stopping"
			case api.AppStatePaused:
				rsCondition.Reason = "RSPaused"
				rsCondition.Message = rs.Name + ": paused"
			}

			cr.Status.AddCondition(rsCondition)
		}

		// Ready count can be greater than total size in case of downscale
		if status.Ready > status.Size {
			status.Ready = status.Size
		}

		cr.Status.Replsets[rs.Name] = status
		cr.Status.Size += status.Size
		cr.Status.Ready += status.Ready

		if !inProgress {
			inProgress, err = r.upgradeInProgress(ctx, cr, rs.Name)
			if err != nil {
				return errors.Wrapf(err, "set upgradeInProgres")
			}
		}

		if cr.IsSearchEnabled() && rs.ClusterRole != api.ClusterRoleConfigSvr {
			searchStatus, err := r.searchStatus(ctx, cr, rs)
			if err != nil {
				return errors.Wrapf(err, "get search %s status", rs.Name)
			}
			cr.Status.Search[rs.Name] = searchStatus
		}
	}

	if cr.Spec.Sharding.Enabled {
		mongosStatus, err := r.mongosStatus(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "get mongos status")
		}

		if cr.Status.Mongos == nil {
			cr.Status.Mongos = &api.MongosStatus{}
		}

		if mongosStatus.Status != cr.Status.Mongos.Status {
			mongosCondition := api.ClusterCondition{
				Type:               mongosStatus.Status,
				Status:             api.ConditionTrue,
				LastTransitionTime: metav1.NewTime(time.Now()),
			}

			switch mongosStatus.Status {
			case api.AppStateReady:
				mongosCondition.Reason = "MongosReady"
			case api.AppStateStopping:
				mongosCondition.Reason = "MongosStopping"
			case api.AppStatePaused:
				mongosCondition.Reason = "MongosPaused"
			}

			cr.Status.AddCondition(mongosCondition)
		}

		// Ready count can be greater than total size in case of downscale
		if mongosStatus.Ready > mongosStatus.Size {
			mongosStatus.Ready = mongosStatus.Size
		}

		cr.Status.Mongos = &mongosStatus
		cr.Status.Size += int32(mongosStatus.Size)
		cr.Status.Ready += int32(mongosStatus.Ready)

		if cr.CompareVersion("1.12.0") >= 0 && !inProgress {
			inProgress, err = r.upgradeInProgress(ctx, cr, "mongos")
			if err != nil {
				return errors.Wrapf(err, "set upgradeInProgres")
			}
		}
	} else {
		cr.Status.Mongos = nil
	}

	host, err := r.connectionEndpoint(ctx, cr)
	if err != nil {
		log.Error(err, "get psmdb connection endpoint")
	}
	cr.Status.Host = host

	pbmStatus, err := r.pbmStatus(ctx, cr)
	if err != nil {
		log.V(1).Info("failed to get PBM status", "error", err.Error())
		pbmStatus = api.AppStateError
	}

	state := api.AppStateInit

	switch {
	case replsetsStopping > 0 ||
		(cr.Spec.Sharding.Enabled && cr.Status.Mongos.Status == api.AppStateStopping) ||
		cr.DeletionTimestamp != nil:

		state = api.AppStateStopping
	case replsetsPaused == len(repls):
		state = api.AppStatePaused
		if cr.Spec.Sharding.Enabled && cr.Status.Mongos.Status != api.AppStatePaused {
			state = api.AppStateStopping
		}
	case clusterState == api.AppStateReady &&
		replsetsReady == len(repls) &&
		pbmStatus == api.AppStateReady &&
		!inProgress &&
		cr.Status.Host != "":

		state = api.AppStateReady

		if cr.Spec.Sharding.Enabled && cr.Status.Mongos.Status != api.AppStateReady {
			state = cr.Status.Mongos.Status
		}

		if cr.IsSearchEnabled() {
			for rs, status := range cr.Status.Search {
				if status.Status != api.AppStateReady {
					state = status.Status
					log.V(1).Info("Mongot is not ready", "replset", rs, "state", state)
					break
				}
			}
		}
	}

	if state != api.AppStateReady {
		log.V(1).Info(
			"Cluster is not ready",
			"pbmStatus", pbmStatus,
			"upgradeInProgress", inProgress,
			"replsetsReady", replsetsReady,
			"clusterState", clusterState,
		)
	}

	if cr.Status.State != state {
		log.Info("Cluster state changed", "previous", cr.Status.State, "current", state)
	}

	cr.Status.State = state
	clusterCondition.Type = cr.Status.State
	cr.Status.AddCondition(clusterCondition)

	cr.Status.RemoveCondition(api.ConditionTypePendingSmartUpdate)
	if awaiting, err := r.isAwaitingSmartUpdate(ctx, cr); err != nil {
		return errors.Wrap(err, "cannot check if awaiting smart update")
	} else if cr.Status.Ready == cr.Status.Size && awaiting {
		cr.Status.AddCondition(api.ClusterCondition{
			Type:    api.ConditionTypePendingSmartUpdate,
			Status:  api.ConditionTrue,
			Message: "Smart update is pending but has not yet started",
		})
	}

	if err := r.updateImageUpgradeCondition(ctx, cr); err != nil {
		return errors.Wrap(err, "update image upgrade condition")
	}

	cr.Status.ObservedGeneration = cr.ObjectMeta.Generation

	return r.writeStatus(ctx, cr)
}

// isAwaitingSmartUpdate returns true if the cluster smart update is pending but has not yet started.
func (r *ReconcilePerconaServerMongoDB) isAwaitingSmartUpdate(ctx context.Context, cr *api.PerconaServerMongoDB) (bool, error) {
	if cr.Spec.UpdateStrategy != api.SmartUpdateStatefulSetStrategyType {
		return false, nil
	}

	replsets := make([]*api.ReplsetSpec, 0, len(cr.Spec.Replsets)+1)
	replsets = append(replsets, cr.Spec.Replsets...)
	if cr.Spec.Sharding.Enabled && cr.Spec.Sharding.ConfigsvrReplSet != nil {
		replsets = append(replsets, cr.Spec.Sharding.ConfigsvrReplSet)
	}

	var statefulSets []string
	for _, rs := range replsets {
		set, err := membergroup.Resolve(cr, rs)
		if err != nil {
			return false, errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
		}
		statefulSets = append(statefulSets, set.GetStatefulSetNames()...)
	}

	if cr.Spec.Sharding.Enabled {
		statefulSets = append(statefulSets, naming.MongosStatefulSetName(cr))
	}

	// count the number of updated pods from statefulsets that have changed
	var updated int32
	stsChanged := false // true if any statefulset has changed
	for _, name := range statefulSets {
		sts := &appsv1.StatefulSet{}
		if err := r.client.Get(ctx, types.NamespacedName{Name: name, Namespace: cr.Namespace}, sts); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return false, errors.Wrapf(err, "get statefulset %s", name)
		}

		pods := corev1.PodList{}
		if err := r.client.List(ctx, &pods, &client.ListOptions{
			Namespace:     cr.Namespace,
			LabelSelector: labels.SelectorFromSet(sts.Spec.Selector.MatchLabels),
		}); err != nil {
			return false, errors.Wrap(err, "get pod list")
		}
		if k8s.HasStatefulSetChanged(sts, &pods) {
			updated += sts.Status.UpdatedReplicas
			stsChanged = true
		}
	}
	return stsChanged && updated == 0, nil
}

func (r *ReconcilePerconaServerMongoDB) upgradeInProgress(ctx context.Context, cr *api.PerconaServerMongoDB, rsName string) (bool, error) {
	sfsObj := &appsv1.StatefulSet{}
	err := r.client.Get(ctx, types.NamespacedName{Name: cr.Name + "-" + rsName, Namespace: cr.Namespace}, sfsObj)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}

	return sfsObj.Status.Replicas > sfsObj.Status.UpdatedReplicas, nil
}

// writeStatus writes cr.Status with the resourceVersion cr was read at. If the
// CR changed since then, the write fails with a conflict: cr may come from a
// stale cache and miss status written by the previous reconcile. A recreated
// CR has a new resourceVersion and conflicts too.
// It writes a copy so that the response does not replace the defaults set on cr.Spec.
func (r *ReconcilePerconaServerMongoDB) writeStatus(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	c := cr.DeepCopy()

	err := r.client.Status().Update(ctx, c)
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return errors.Wrap(err, "write status")
	}

	cr.ResourceVersion = c.ResourceVersion

	return nil
}

// patchCR patches the CR from orig, failing on a conflict like writeStatus,
// and keeps cr.ResourceVersion current so later writes in this reconcile
// don't conflict with this one. cr itself is not overwritten with the
// response, which would drop the defaults set in memory.
func (r *ReconcilePerconaServerMongoDB) patchCR(ctx context.Context, cr, orig *api.PerconaServerMongoDB) error {
	// Without changes the patch would only carry the resourceVersion and fail on a stale cr for nothing.
	data, err := client.MergeFrom(orig).Data(cr)
	if err != nil {
		return errors.Wrap(err, "build patch")
	}
	if string(data) == "{}" {
		return nil
	}

	patched := cr.DeepCopy()
	if err := r.client.Patch(ctx, patched, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}

	cr.ResourceVersion = patched.ResourceVersion

	return nil
}

func (r *ReconcilePerconaServerMongoDB) rsStatus(ctx context.Context, cr *api.PerconaServerMongoDB, rsSpec *api.ReplsetSpec) (api.ReplsetStatus, error) {
	// A PVC shrink in any group holds the replica set in Init. It is checked by
	// name: the shrinking statefulset is orphan-deleted while its claim template
	// changes, so it may not be listed.
	set, err := membergroup.Resolve(cr, rsSpec)
	if err != nil {
		return api.ReplsetStatus{}, errors.Wrapf(err, "resolve member groups for replset %s", rsSpec.Name)
	}
	if replsetPVCShrinkInProgress(cr, set) {
		return api.ReplsetStatus{Status: api.AppStateInit}, nil
	}

	// A PVC resize in any group holds the replica set in Init. There may be no
	// base StatefulSet to read the annotation from.
	stsList, err := r.getMemberStatefulsets(ctx, cr, rsSpec)
	if err != nil {
		return api.ReplsetStatus{}, err
	}

	// No workloads yet, so there is nothing to report
	if len(stsList.Items) == 0 {
		return api.ReplsetStatus{}, nil
	}
	for i := range stsList.Items {
		if stsList.Items[i].Annotations[api.AnnotationPVCResizeInProgress] != "" {
			return api.ReplsetStatus{Status: api.AppStateInit}, nil
		}
	}

	list, err := psmdb.GetRSPods(ctx, r.client, cr, rsSpec.Name)
	if err != nil {
		return api.ReplsetStatus{}, fmt.Errorf("get list: %v", err)
	}

	status := api.ReplsetStatus{
		Size:   rsSpec.GetSize(),
		Status: api.AppStateInit,
	}

	for _, pod := range list.Items {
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

func (r *ReconcilePerconaServerMongoDB) mongosStatus(ctx context.Context, cr *api.PerconaServerMongoDB) (api.MongosStatus, error) {
	status := api.MongosStatus{
		Status: api.AppStateInit,
	}

	sts := psmdb.MongosStatefulset(cr)
	err := r.client.Get(ctx, types.NamespacedName{Name: sts.Name, Namespace: sts.Namespace}, sts)
	if err != nil && k8serrors.IsNotFound(err) {
		return status, nil
	}
	if err != nil && !k8serrors.IsNotFound(err) {
		return api.MongosStatus{}, errors.Wrapf(err, "get statefulset %s", sts.Name)
	}

	list, err := r.getMongosPods(ctx, cr)
	if err != nil {
		return api.MongosStatus{}, fmt.Errorf("get list: %v", err)
	}

	status.Size = len(list.Items)

	for _, pod := range list.Items {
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
					status.Message = cond.Message
				}
			}
		}
	}

	switch {
	case cr.Spec.Pause && status.Ready > 0:
		status.Status = api.AppStateStopping
	case cr.Spec.Pause:
		status.Status = api.AppStatePaused
	case status.Ready > 0 && status.Size == status.Ready && status.Size == int(cr.Spec.Sharding.Mongos.Size):
		status.Status = api.AppStateReady
	}

	return status, nil
}

func replsetOverridesUsed(cr *api.PerconaServerMongoDB) bool {
	replsets := cr.GetReplsets()
	for _, rs := range replsets {
		if len(rs.ReplsetOverrides) > 0 {
			return true
		}
	}
	return false
}

func pbmAgentHosts(ctx context.Context, cl client.Client, cr *api.PerconaServerMongoDB) ([]string, error) {
	hosts := make([]string, 0)

	for _, rs := range cr.GetReplsets() {
		set, err := membergroup.Resolve(cr, rs)
		if err != nil {
			return nil, errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
		}

		// only data bearing instances are considered
		for _, group := range set.GetDataBearing() {
			if backup.EligibleForBackup(group, cr) != nil {
				continue
			}

			pods, err := psmdb.GetGroupPods(ctx, cl, cr, rs, group)
			if err != nil {
				return nil, errors.Wrapf(err, "get pods of group %s", group.Name)
			}

			for i := range pods.Items {
				host, err := psmdb.MongoHost(ctx, cl, cr,
					cr.Spec.ClusterServiceDNSMode, rs, rs.Expose.Enabled, pods.Items[i])
				if err != nil {
					return hosts, errors.Wrapf(err, "get host for %s", pods.Items[i].Name)
				}
				hosts = append(hosts, host)
			}
		}
	}

	return hosts, nil
}

func (r *ReconcilePerconaServerMongoDB) pbmStatus(ctx context.Context, cr *api.PerconaServerMongoDB) (api.AppState, error) {
	if !cr.Spec.Backup.Enabled {
		return api.AppStateReady, nil
	}

	if cr.Spec.Pause {
		return api.AppStatePaused, nil
	}

	if cr.Status.BackupVersion == "" {
		return api.AppStateInit, nil
	}

	if len(cr.Spec.Backup.Storages) < 1 {
		return api.AppStateReady, nil
	}

	if cr.Status.BackupConfigHash == "" {
		return api.AppStateInit, nil
	}

	log := logf.FromContext(ctx).WithName("PBM")

	isRestoring, err := r.isRestoreRunning(ctx, cr)
	if err != nil {
		return api.AppStateError, errors.Wrap(err, "check if restore is running")
	}
	if isRestoring {
		return api.AppStateInit, nil
	}

	pbm, err := r.newPBM(ctx, r.client, cr)
	if err != nil {
		return api.AppStateError, errors.Wrap(err, "new pbm connection")
	}
	defer pbm.Close(ctx) // nolint:errcheck

	var hosts []string
	if replsetOverridesUsed(cr) {
		hosts, err = pbmAgentHosts(ctx, r.client, cr)
		if err != nil {
			return api.AppStateError, errors.Wrap(err, "get pbm agent hosts")
		}
	}

	agents, err := pbm.AgentStatuses(ctx, hosts)
	if err != nil {
		return api.AppStateError, errors.Wrap(err, "get agent statuses")
	}

	for _, agent := range agents {
		var agentErr string
		switch {
		case !agent.PBMStatus.OK:
			agentErr = agent.PBMStatus.Err
		case !agent.StorageStatus.OK:
			agentErr = agent.StorageStatus.Err
		case !agent.NodeStatus.OK:
			agentErr = agent.NodeStatus.Err
		case agent.Err != "":
			agentErr = agent.Err
		}

		if agentErr != "" {
			log.Info("Agent is not OK", "node", agent.Node, "rs", agent.RS, "err", agentErr)
			return api.AppStateInit, nil
		}
	}

	return api.AppStateReady, nil
}

func (r *ReconcilePerconaServerMongoDB) connectionEndpoint(ctx context.Context, cr *api.PerconaServerMongoDB) (string, error) {
	if cr.Spec.Sharding.Enabled {
		addrs, err := psmdb.GetMongosAddrs(ctx, r.client, cr, false, cr.Spec.Sharding.Mongos.Expose.ServicePerPod)
		if err != nil {
			return "", errors.Wrap(err, "get mongos addresses")
		}
		sort.Strings(addrs)
		return strings.Join(addrs, ","), nil
	}

	if rs := cr.Spec.Replsets[0]; rs.Expose.Enabled && (rs.Expose.ExposeType == corev1.ServiceTypeLoadBalancer || rs.Expose.ExposeType == corev1.ServiceTypeClusterIP) {
		list := corev1.PodList{}
		err := r.client.List(
			ctx,
			&list,
			&client.ListOptions{
				Namespace:     cr.Namespace,
				LabelSelector: labels.SelectorFromSet(naming.RSLabels(cr, rs)),
			},
		)
		if err != nil {
			return "", errors.Wrap(err, "list psmdb pods")
		}
		dnsMode := api.DNSModeInternal
		if rs.Expose.ExposeType == corev1.ServiceTypeLoadBalancer {
			dnsMode = api.DNSModeExternal
		}
		addrs, err := psmdb.GetReplsetAddrs(ctx, r.client, cr, dnsMode, rs, rs.Expose.Enabled, list.Items)
		if err != nil {
			switch errors.Cause(err) {
			case psmdb.ErrNoIngressPoints, psmdb.ErrServiceNotExists:
				return "", nil
			}
			return "", errors.Wrap(err, "get replset addresses")
		}
		sort.Strings(addrs)
		return strings.Join(addrs, ","), nil
	}

	return cr.Name + "-" + cr.Spec.Replsets[0].Name + "." + cr.Namespace + "." + cr.Spec.ClusterServiceDNSSuffix, nil
}

func (r *ReconcilePerconaServerMongoDB) updateImageUpgradeCondition(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	containers, err := r.imageUpgradeInProgress(ctx, cr)
	if err != nil {
		return err
	}

	switch {
	case len(containers) > 0:
		cr.Status.AddCondition(api.ClusterCondition{
			Type:    api.ConditionTypeImageUpgradeInProgress,
			Status:  api.ConditionTrue,
			Reason:  "ImageUpgrade",
			Message: imageUpgradeMessage(containers),
		})
	case cr.Status.IsStatusConditionTrue(api.ConditionTypeImageUpgradeInProgress) && cr.Status.State != api.AppStateReady:
		// keep the condition until the cluster is ready
		cr.Status.AddCondition(api.ClusterCondition{
			Type:    api.ConditionTypeImageUpgradeInProgress,
			Status:  api.ConditionTrue,
			Reason:  "ImageUpgrade",
			Message: "Image upgrade is waiting for the cluster to be ready",
		})
	default:
		cr.Status.RemoveCondition(api.ConditionTypeImageUpgradeInProgress)
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) imageUpgradeInProgress(ctx context.Context, cr *api.PerconaServerMongoDB) ([]string, error) {
	stsList := &appsv1.StatefulSetList{}
	if err := r.client.List(ctx, stsList, &client.ListOptions{
		Namespace: cr.Namespace,
		LabelSelector: labels.SelectorFromSet(map[string]string{
			naming.LabelKubernetesInstance: cr.Name,
		}),
	}); err != nil {
		return nil, errors.Wrap(err, "list statefulsets")
	}

	pending := map[string]struct{}{}
	for i := range stsList.Items {
		sts := &stsList.Items[i]
		if sts.Spec.Selector == nil {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
		if err != nil {
			return nil, errors.Wrapf(err, "parse selector for statefulset %s", sts.Name)
		}
		if selector.Empty() {
			continue
		}

		podList := &corev1.PodList{}
		if err := r.client.List(ctx, podList, &client.ListOptions{
			Namespace:     cr.Namespace,
			LabelSelector: selector,
		}); err != nil {
			return nil, errors.Wrapf(err, "list pods for statefulset %s", sts.Name)
		}

		desired := containerImages(sts.Spec.Template.Spec)
		for j := range podList.Items {
			for _, name := range outdatedContainerNames(&podList.Items[j], desired) {
				pending[name] = struct{}{}
			}
		}
	}

	return slices.Sorted(maps.Keys(pending)), nil
}

func imageUpgradeMessage(containers []string) string {
	return "Image upgrade is in progress for container(s) " + strings.Join(containers, ", ")
}

func outdatedContainerNames(pod *corev1.Pod, desired map[string]string) []string {
	seen := map[string]struct{}{}

	check := func(containers []corev1.Container) {
		for _, container := range containers {
			if container.Image == "" {
				continue
			}
			want, ok := desired[container.Name]
			if ok && container.Image != want {
				seen[container.Name] = struct{}{}
			}
		}
	}
	check(pod.Spec.InitContainers)
	check(pod.Spec.Containers)

	present := map[string]struct{}{}
	for _, container := range pod.Spec.InitContainers {
		present[container.Name] = struct{}{}
	}
	for _, container := range pod.Spec.Containers {
		present[container.Name] = struct{}{}
	}
	for name := range desired {
		if _, ok := present[name]; !ok {
			seen[name] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func containerImages(spec corev1.PodSpec) map[string]string {
	images := make(map[string]string, len(spec.InitContainers)+len(spec.Containers))
	for _, container := range spec.InitContainers {
		if container.Image != "" {
			images[container.Name] = container.Image
		}
	}
	for _, container := range spec.Containers {
		if container.Image != "" {
			images[container.Name] = container.Image
		}
	}
	return images
}

package perconaservermongodb

import (
	"container/heap"
	"context"
	"time"

	"github.com/pkg/errors"
	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-backup-mongodb/pbm/defs"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
)

type BackupScheduleJob struct {
	api.BackupTaskSpec
	JobID       cron.EntryID
	ClusterName string
}

func (r *ReconcilePerconaServerMongoDB) reconcileBackups(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if err := r.reconcileBackupHookScript(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile backup hookscript")
	}

	if !cr.Spec.Backup.Enabled {
		return nil
	}

	if err := r.reconcileBackupTasks(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile backup tasks")
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileBackupHookScript(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	name := naming.PBMHookScriptConfigMapName(cr)
	if b := cr.Spec.Backup; b.HookScript.ConfigMapRef.Name != "" || b.HookScript.Script == "" || !b.Enabled {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, name); err != nil {
			return errors.Wrapf(err, "failed to delete backup config map %s", name)
		}
		return nil
	}

	cm := &corev1.ConfigMap{
		Name:      name,
		Namespace: cr.Namespace,
		Labels:    naming.ClusterLabels(cr),
		Data: map[string]string{
			"hook.sh": cr.Spec.Backup.HookScript.Script,
		},
	}
	if err := r.createOrUpdateConfigMap(ctx, cr, cm); err != nil {
		return errors.Wrap(err, "create or update config map")
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileBackupTasks(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if cr.IsPVCShrinkInProgress() {
		return nil
	}

	ctasks := make(map[string]api.BackupTaskSpec)

	for _, task := range cr.Spec.Backup.Tasks {
		if !task.Enabled {
			continue
		}
		_, ok := cr.Spec.Backup.Storages[task.StorageName]
		if task.Type != defs.ExternalBackup && !ok {
			return errors.Errorf("there is no storage %s in cluster %s for %s task", task.StorageName, cr.Name, task.Name)
		}

		if task.Type == defs.ExternalBackup && ptr.Deref(task.VolumeSnapshotClass, "") == "" {
			return errors.Errorf("spec volumeSnapshotClass field is empty for %s task", task.Name)
		}

		ctasks[task.Name] = task

		if err := r.createOrUpdateBackupTask(ctx, cr, task); err != nil {
			return err
		}
	}

	// Remove old/unused tasks
	if err := r.deleteOldBackupTasks(ctx, cr, ctasks); err != nil {
		return err
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) createOrUpdateBackupTask(ctx context.Context, cr *api.PerconaServerMongoDB, task api.BackupTaskSpec) error {
	return r.createOrUpdateBackupTaskAt(ctx, cr, task, time.Now())
}

func (r *ReconcilePerconaServerMongoDB) createOrUpdateBackupTaskAt(ctx context.Context, cr *api.PerconaServerMongoDB, task api.BackupTaskSpec, now time.Time) error {
	t := BackupScheduleJob{}
	bj, ok := r.crons.backupJobs.Load(task.JobName(cr))
	if ok {
		t = bj.(BackupScheduleJob)

		if t.Schedule == task.Schedule && t.StorageName == task.StorageName {
			return nil
		}
	}

	logf.FromContext(ctx).Info("Creating or updating backup job", "name", task.Name, "namespace", cr.Namespace, "schedule", task.Schedule)

	r.deleteBackupTask(cr, t.BackupTaskSpec)
	jobID, err := r.crons.crons.AddFunc(task.Schedule, r.createBackupTask(ctx, cr, task))
	if err != nil {
		return errors.Wrapf(err, "can't parse cronjob schedule for backup %s with schedule %s", task.Name, task.Schedule)
	}

	if !ok && t.Type == defs.IncrementalBackup {
		logf.FromContext(ctx).Info(".keep option does not work with incremental backups", "name", task.Name, "namespace", cr.Namespace)
	}

	if err := r.catchUpMissedScheduledBackup(ctx, cr, task, now); err != nil {
		r.crons.crons.Remove(jobID)
		return err
	}

	r.crons.backupJobs.Store(task.JobName(cr), BackupScheduleJob{
		BackupTaskSpec: task,
		JobID:          jobID,
		ClusterName:    cr.NamespacedName().String(),
	})
	return nil
}

func (r *ReconcilePerconaServerMongoDB) deleteOldBackupTasks(ctx context.Context, cr *api.PerconaServerMongoDB, ctasks map[string]api.BackupTaskSpec) error {
	log := logf.FromContext(ctx)

	r.crons.backupJobs.Range(func(k, v any) bool {
		item := v.(BackupScheduleJob)

		if item.ClusterName != "" && item.ClusterName != cr.NamespacedName().String() {
			return true
		}

		if spec, ok := ctasks[item.Name]; ok {
			// TODO: make .keep to work with incremental backups
			if spec.Type == defs.IncrementalBackup {
				return true
			}

			ret := spec.GetRetention(cr)
			if ret.Type != api.BackupTaskSpecRetentionTypeCount {
				log.Error(nil, "unsupported retention type", "type", ret.Type)
				return true
			}

			if ret.Count <= 0 {
				return true
			}

			oldjobs, err := r.oldScheduledBackups(ctx, cr, item.Name, ret.Count)
			if err != nil {
				log.Error(err, "failed to list old backups", "job", item.Name)
				return true
			}

			for _, todel := range oldjobs {
				log.Info("deleting backup exceeding retention", "job", item.Name, "backup", todel.Name)
				err = r.client.Delete(ctx, &todel)
				if err != nil {
					log.Error(err, "failed to delete backup object", "backup", todel.Name)
					return true
				}
			}

		} else {
			log.Info("deleting outdated backup job", "job", item.Name)
			r.deleteBackupTask(cr, item.BackupTaskSpec)
		}

		return true
	})
	return nil
}

func (r *ReconcilePerconaServerMongoDB) createBackupTask(ctx context.Context, cr *api.PerconaServerMongoDB, task api.BackupTaskSpec) func() {
	log := logf.FromContext(ctx)

	return func() {
		if err := r.createBackup(ctx, cr, task); err != nil {
			log.Error(err, "failed to create backup")
		}
	}
}

func (r *ReconcilePerconaServerMongoDB) createBackup(ctx context.Context, cr *api.PerconaServerMongoDB, task api.BackupTaskSpec) error {
	localCr := &api.PerconaServerMongoDB{}
	err := r.client.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, localCr)
	if k8sErrors.IsNotFound(err) {
		logf.FromContext(ctx).Info("cluster is not found, deleting the job", "job", task.Name)
		r.deleteBackupTask(cr, task)
		return nil
	}
	if err != nil {
		return errors.Wrap(err, "get cluster")
	}

	bcp, err := backup.BackupFromTask(cr, &task)
	if err != nil {
		return errors.Wrap(err, "build backup")
	}
	bcp.Namespace = cr.Namespace
	if err := r.client.Create(ctx, bcp); err != nil {
		return errors.Wrap(err, "create backup")
	}
	return nil
}

// cronTickTolerance absorbs a creationTimestamp set slightly before the tick
// the backup was created for: it comes from the API server, whose clock may be
// behind the operator's. It must stay below one minute, the cron resolution, so
// that it can't hide the tick following a backup created on time.
const cronTickTolerance = 30 * time.Second

// missedCronTick reports whether schedule should have fired after last and
// before now. A zero last time returns false so a cluster with no prior
// backups does not immediately create one on operator start.
func missedCronTick(schedule string, last, now time.Time) (bool, error) {
	if last.IsZero() {
		return false, nil
	}
	sched, err := cron.ParseStandard(schedule)
	if err != nil {
		return false, errors.Wrap(err, "parse cron schedule")
	}
	next := sched.Next(last.Add(cronTickTolerance))
	return !next.IsZero() && next.Before(now), nil
}

func backupInProgress(state api.BackupState) bool {
	switch state {
	case api.BackupStateNew, api.BackupStateWaiting, api.BackupStateRequested, api.BackupStateRunning:
		return true
	default:
		return false
	}
}

func (r *ReconcilePerconaServerMongoDB) latestScheduledBackup(ctx context.Context, cr *api.PerconaServerMongoDB, ancestor string) (*api.PerconaServerMongoDBBackup, error) {
	bcpList := api.PerconaServerMongoDBBackupList{}
	err := r.client.List(ctx,
		&bcpList,
		&client.ListOptions{
			Namespace: cr.Namespace,
			LabelSelector: labels.SelectorFromSet(map[string]string{
				naming.LabelCluster:        cr.Name,
				naming.LabelBackupAncestor: ancestor,
			}),
		},
	)
	if err != nil {
		return nil, err
	}

	var latest *api.PerconaServerMongoDBBackup
	for i := range bcpList.Items {
		b := &bcpList.Items[i]
		if latest == nil || latest.CreationTimestamp.Before(&b.CreationTimestamp) {
			latest = b
		}
	}
	return latest, nil
}

// catchUpMissedScheduledBackup creates one backup when the in-memory cron
// missed a tick (operator restart or eviction). Schedules are not Kubernetes
// CronJobs, so robfig/cron does not catch up on its own.
func (r *ReconcilePerconaServerMongoDB) catchUpMissedScheduledBackup(ctx context.Context, cr *api.PerconaServerMongoDB, task api.BackupTaskSpec, now time.Time) error {
	log := logf.FromContext(ctx)

	latest, err := r.latestScheduledBackup(ctx, cr, task.Name)
	if err != nil {
		return errors.Wrap(err, "list scheduled backups")
	}
	if latest == nil {
		return nil
	}
	if backupInProgress(latest.Status.State) {
		return nil
	}

	missed, err := missedCronTick(task.Schedule, latest.CreationTimestamp.Time, now)
	if err != nil {
		return err
	}
	if !missed {
		return nil
	}

	running, err := r.isBackupRunning(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "check if backup is running")
	}
	if running {
		return nil
	}

	log.Info("catching up missed scheduled backup", "job", task.Name, "lastBackup", latest.Name, "schedule", task.Schedule)
	if err := r.createBackup(ctx, cr, task); err != nil {
		return errors.Wrap(err, "create catch-up backup")
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) deleteBackupTask(cr *api.PerconaServerMongoDB, task api.BackupTaskSpec) {
	job, ok := r.crons.backupJobs.LoadAndDelete(task.JobName(cr))
	if !ok {
		return
	}
	r.crons.crons.Remove(job.(BackupScheduleJob).JobID)
}

// oldScheduledBackups returns backups that exceed the retention count, pruning canceled backups first.
func (r *ReconcilePerconaServerMongoDB) oldScheduledBackups(ctx context.Context, cr *api.PerconaServerMongoDB,
	ancestor string, keep int,
) ([]api.PerconaServerMongoDBBackup, error) {
	bcpList := api.PerconaServerMongoDBBackupList{}
	err := r.client.List(ctx,
		&bcpList,
		&client.ListOptions{
			Namespace: cr.Namespace,
			LabelSelector: labels.SelectorFromSet(map[string]string{
				naming.LabelCluster:        cr.Name,
				naming.LabelBackupAncestor: ancestor,
			}),
		},
	)
	if err != nil {
		return []api.PerconaServerMongoDBBackup{}, err
	}

	if len(bcpList.Items) <= keep {
		return []api.PerconaServerMongoDBBackup{}, nil
	}

	h := &minHeap{}
	heap.Init(h)
	for _, bcp := range bcpList.Items {
		if bcp.Status.State == api.BackupStateReady || bcp.Status.State == api.BackupStateCanceled {
			heap.Push(h, bcp)
		}
	}

	if h.Len() <= keep {
		return []api.PerconaServerMongoDBBackup{}, nil
	}

	ret := make([]api.PerconaServerMongoDBBackup, 0, h.Len()-keep)
	for i := h.Len() - keep; i > 0; i-- {
		o := heap.Pop(h).(api.PerconaServerMongoDBBackup)
		ret = append(ret, o)
	}

	return ret, nil
}

type minHeap []api.PerconaServerMongoDBBackup

func (h minHeap) Len() int { return len(h) }

func (h minHeap) Less(i, j int) bool {
	if h[i].Status.State != h[j].Status.State {
		return h[i].Status.State == api.BackupStateCanceled
	}
	return h[i].CreationTimestamp.Before(&h[j].CreationTimestamp)
}

func (h minHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *minHeap) Push(x any) {
	*h = append(*h, x.(api.PerconaServerMongoDBBackup))
}

func (h *minHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[0 : n-1]
	return x
}

func (r *ReconcilePerconaServerMongoDB) isRestoreRunning(ctx context.Context, cr *api.PerconaServerMongoDB) (bool, error) {
	restores := api.PerconaServerMongoDBRestoreList{}
	if err := r.client.List(ctx, &restores, &client.ListOptions{Namespace: cr.Namespace}); err != nil {
		if k8sErrors.IsNotFound(err) {
			return false, nil
		}

		return false, errors.Wrap(err, "get restore list")
	}

	for _, rst := range restores.Items {
		if rst.Spec.ClusterName != cr.Name {
			continue
		}

		if rst.Status.State == api.RestoreStateReady || rst.Status.State == api.RestoreStateError {
			continue
		}

		if rst.Status.State == api.RestoreStateWaiting && rst.Status.WaitingReason == api.RestoreWaitingReasonBackupLease {
			continue
		}

		return true, nil
	}

	return false, nil
}

func (r *ReconcilePerconaServerMongoDB) isBackupRunning(ctx context.Context, cr *api.PerconaServerMongoDB) (bool, error) {
	bcps := api.PerconaServerMongoDBBackupList{}
	if err := r.client.List(ctx, &bcps, &client.ListOptions{Namespace: cr.Namespace}); err != nil {
		if k8sErrors.IsNotFound(err) {
			return false, nil
		}
		return false, errors.Wrap(err, "get backup list")
	}

	for _, bcp := range bcps.Items {
		if bcp.Spec.GetClusterName() != cr.Name {
			continue
		}
		switch bcp.Status.State {
		case api.BackupStateReady, api.BackupStateError, api.BackupStateCanceled, api.BackupStateWaiting:
			continue
		default:
			return true, nil
		}
	}

	return false, nil
}

func (r *ReconcilePerconaServerMongoDB) hasFullBackup(ctx context.Context, cr *api.PerconaServerMongoDB, stgName string) (bool, error) {
	backups := api.PerconaServerMongoDBBackupList{}
	if err := r.client.List(ctx, &backups, &client.ListOptions{Namespace: cr.Namespace}); err != nil {
		if k8sErrors.IsNotFound(err) {
			return false, nil
		}
		return false, errors.Wrap(err, "get backup list")
	}

	for _, b := range backups.Items {
		if b.Status.State == api.BackupStateReady && b.Spec.GetClusterName() == cr.Name && b.Spec.StorageName == stgName {
			return true, nil
		}
	}

	return false, nil
}

func getLatestBackup(ctx context.Context, cl client.Client, cr *api.PerconaServerMongoDB) (*api.PerconaServerMongoDBBackup, error) {
	backups := api.PerconaServerMongoDBBackupList{}
	if err := cl.List(ctx, &backups, &client.ListOptions{Namespace: cr.Namespace}); err != nil {
		if k8sErrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, errors.Wrap(err, "get backup list")
	}

	var latest *api.PerconaServerMongoDBBackup
	for _, b := range backups.Items {

		if b.Status.State != api.BackupStateReady || b.Spec.GetClusterName() != cr.Name {
			continue
		}

		if latest == nil || latest.CreationTimestamp.Before(&b.ObjectMeta.CreationTimestamp) {
			latest = &b
		}
	}

	return latest, nil
}

func updateLatestRestorableTime(ctx context.Context, cl client.Client, pbm backup.PBM, cr *api.PerconaServerMongoDB) error {
	if cr.CompareVersion("1.16.0") < 0 {
		return nil
	}

	log := logf.FromContext(ctx)

	tl, err := pbm.GetLatestTimelinePITR(ctx, nil)
	if err != nil {
		if errors.Is(err, backup.ErrNoOplogsForPITR) {
			return nil
		}
		return errors.Wrap(err, "get latest PITR timeline")
	}

	bcp, err := getLatestBackup(ctx, cl, cr)
	if err != nil {
		return errors.Wrap(err, "get latest backup")
	}
	if bcp == nil {
		return nil
	}

	latestRestorableTime := metav1.Time{
		Time: time.Unix(int64(tl.End), 0),
	}

	if !bcp.Status.LatestRestorableTime.Equal(&latestRestorableTime) {
		log.Info("updating latest restorable time", "backup", bcp.Name, "latestRestorableTime", latestRestorableTime)
	}

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		b := new(api.PerconaServerMongoDBBackup)
		if err := cl.Get(ctx, types.NamespacedName{Name: bcp.Name, Namespace: bcp.Namespace}, b); err != nil {
			return errors.Wrap(err, "get backup")
		}
		b.Status.LatestRestorableTime = &latestRestorableTime
		return cl.Status().Update(ctx, b)
	}); err != nil {
		return errors.Wrap(err, "update status")
	}

	return nil
}

func secretExists(ctx context.Context, cl client.Client, nn types.NamespacedName) (bool, error) {
	var secret corev1.Secret
	err := cl.Get(ctx, nn, &secret)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func isPodUpToDate(pod *corev1.Pod, stsRevision, image string) bool {
	if pod == nil {
		return false
	}

	if pod.Labels["controller-revision-hash"] != stsRevision {
		return false
	}

	for _, ct := range pod.Spec.Containers {
		if ct.Name == naming.ContainerBackupAgent {
			if ct.Image != image {
				return false
			}
		}
	}

	return true
}

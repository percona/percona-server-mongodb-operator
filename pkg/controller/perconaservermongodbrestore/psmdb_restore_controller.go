package perconaservermongodbrestore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/percona/percona-backup-mongodb/pbm/defs"
	pbmErrors "github.com/percona/percona-backup-mongodb/pbm/errors"

	"github.com/percona/percona-server-mongodb-operator/clientcmd"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/k8s"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/util"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func shouldUpdateStatus(current, desired psmdbv1.PerconaServerMongoDBRestoreStatus) bool {
	return current.State != desired.State ||
		current.Error != desired.Error ||
		current.WaitingReason != desired.WaitingReason ||
		!current.ConditionsEqual(&desired)
}

// Add creates a new PerconaServerMongoDBRestore Controller and adds it to the Manager. The Manager will set fields on the Controller
// and Start it when the Manager is Started.
func Add(ctx context.Context, mgr manager.Manager) error {
	r, err := newReconciler(mgr)
	if err != nil {
		return err
	}

	return add(mgr, r)
}

// newReconciler returns a new reconcile.Reconciler
func newReconciler(mgr manager.Manager) (reconcile.Reconciler, error) {
	cli, err := clientcmd.NewClient(mgr.GetConfig())
	if err != nil {
		return nil, errors.Wrap(err, "create clientcmd")
	}

	return &ReconcilePerconaServerMongoDBRestore{
		client:      mgr.GetClient(),
		scheme:      mgr.GetScheme(),
		clientcmd:   cli,
		newPBMFunc:  backup.NewPBM,
		recorder:    mgr.GetEventRecorderFor("psmdbrestore-controller"),
		reconcileIn: util.ReconcileInterval(logf.Log.WithName("psmdbrestore-controller"), "RESTORE_RECONCILE_INTERVAL"),
	}, nil
}

// add adds a new Controller to mgr with r as the reconcile.Reconciler
func add(mgr manager.Manager, r reconcile.Reconciler) error {
	return builder.ControllerManagedBy(mgr).
		Named("psmdbrestore-controller").
		For(&psmdbv1.PerconaServerMongoDBRestore{}).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestForOwner(
				mgr.GetScheme(), mgr.GetRESTMapper(),
				&psmdbv1.PerconaServerMongoDBRestore{},
				handler.OnlyControllerOwner(),
			),
		).
		Complete(r)
}

var _ reconcile.Reconciler = &ReconcilePerconaServerMongoDBRestore{}

// ReconcilePerconaServerMongoDBRestore reconciles a PerconaServerMongoDBRestore object
type ReconcilePerconaServerMongoDBRestore struct {
	// This client, initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	client    client.Client
	scheme    *runtime.Scheme
	clientcmd clientcmd.Client
	recorder  record.EventRecorder

	newPBMFunc  backup.NewPBMFunc
	reconcileIn time.Duration
}

// Reconcile reads that state of the cluster for a PerconaServerMongoDBRestore object and makes changes based on the state read
// and what is in the PerconaServerMongoDBRestore.Spec
// Note:
// The Controller will requeue the Request to be processed again if the returned error is non-nil or
// Result.Requeue is true, otherwise upon completion it will remove the work from the queue.
func (r *ReconcilePerconaServerMongoDBRestore) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	log := logf.FromContext(ctx)

	rr := reconcile.Result{
		RequeueAfter: r.reconcileIn,
	}

	// Fetch the PerconaSMDBBackupRestore instance
	cr := &psmdbv1.PerconaServerMongoDBRestore{}
	err := r.client.Get(ctx, request.NamespacedName, cr)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return rr, nil
		}
		// Error reading the object - requeue the request.
		return rr, err
	}

	status := cr.Status
	status.WaitingReason = ""
	clusterSyncChecked := false
	clusterSyncActive := false

	defer func() {
		if err != nil {
			status.State = psmdbv1.RestoreStateError
			status.Error = err.Error()
			log.Error(err, "failed to make restore", "restore", cr.Name, "backup", cr.Spec.BackupName)
		}
		if status.State != psmdbv1.RestoreStateWaiting {
			status.WaitingReason = ""
		}
		if clusterSyncChecked {
			conditionStatus := metav1.ConditionFalse
			reason := "LeaseReleased"
			message := "ClusterSync is not blocking this restore."
			if clusterSyncActive {
				conditionStatus = metav1.ConditionTrue
				reason = "LeaseActive"
				message = "ClusterSync is blocking this restore."
			}
			meta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type:    psmdbv1.ConditionClusterSyncActive,
				Status:  conditionStatus,
				Reason:  reason,
				Message: message,
			})
		}
		if shouldUpdateStatus(cr.Status, status) {
			log.Info("Restore state changed", "previous", cr.Status.State, "current", status.State)
			cr.Status = status
			uerr := r.updateStatus(ctx, cr)
			if uerr != nil {
				log.Error(uerr, "failed to updated restore status", "restore", cr.Name, "backup", cr.Spec.BackupName)
			}
		}
	}()

	bcp, err := r.getBackup(ctx, cr)
	if err != nil {
		return rr, errors.Wrap(err, "get backup")
	}

	err = cr.CheckFields(bcp.PBMBackupType())
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "fields check")
	}

	err = cr.SetDefaults()
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "set defaults")
	}

	switch cr.Status.State {
	case psmdbv1.RestoreStateReady, psmdbv1.RestoreStateError:
		return reconcile.Result{}, nil
	}

	cluster := new(psmdbv1.PerconaServerMongoDB)
	err = r.client.Get(ctx, types.NamespacedName{Name: cr.Spec.ClusterName, Namespace: cr.Namespace}, cluster)
	if err != nil {
		if k8serrors.IsNotFound(err) && cr.Status.State == psmdbv1.RestoreStateNew {
			err = nil
			log.Info("cluster not found, will retry", "cluster", cr.Spec.ClusterName)
			return rr, nil
		}
		return rr, errors.Wrapf(err, "get cluster %s/%s", cr.Namespace, cr.Spec.ClusterName)
	}

	if err = cluster.CanRestore(ctx, cr); err != nil {
		return reconcile.Result{}, errors.Wrap(err, "can cluster restore")
	}

	if cluster.PBMResyncNeeded() || cluster.PBMResyncInProgress() {
		log.V(1).Info("waiting for resync operation to finish")
		if status.State == psmdbv1.RestoreStateWaiting {
			status.WaitingReason = psmdbv1.RestoreWaitingReasonPBMResync
		}

		return rr, nil
	}

	var svr *version.ServerVersion
	svr, err = version.Server(ctx, r.clientcmd)
	if err != nil {
		return rr, errors.Wrapf(err, "fetch server version")
	}

	if err = cluster.CheckNSetDefaults(ctx, svr.Platform); err != nil {
		return rr, errors.Wrapf(err, "set defaults for %s/%s", cluster.Namespace, cluster.Name)
	}

	switch bcp.Status.State {
	case psmdbv1.BackupStateError, psmdbv1.BackupStateCanceled:
		err = errors.Errorf("backup is in %s state", bcp.Status.State)
		return rr, nil
	case psmdbv1.BackupStateReady:
	default:
		return reconcile.Result{}, errors.New("backup is not ready")
	}

	if cr.Status.State == psmdbv1.RestoreStateNew || cr.Status.State == psmdbv1.RestoreStateWaiting {
		// Check the clustersync lease before any cluster-mutating step.
		blocked, leaseErr := r.checkClusterSyncLease(ctx, cr, cluster)
		if leaseErr != nil {
			return rr, errors.Wrap(leaseErr, "check clustersync lease")
		}
		clusterSyncChecked = true
		clusterSyncActive = blocked
		if blocked {
			status.State = psmdbv1.RestoreStateWaiting
			status.WaitingReason = psmdbv1.RestoreWaitingReasonClusterSync
			return rr, nil
		}

		// Check the restore locks before any cluster-mutating step.
		if waitingReason, err := r.checkRestoreLocks(ctx, cluster); err != nil {
			return rr, errors.Wrap(err, "check restore locks")
		} else if waitingReason != "" {
			status.State = psmdbv1.RestoreStateWaiting
			status.WaitingReason = waitingReason
			return rr, nil
		}

		err = r.validate(ctx, cr, cluster)
		if err != nil {
			if errors.Is(err, errWaitingPBM) {
				err = nil
				log.Info("waiting for pbm-agent")
				if status.State == psmdbv1.RestoreStateWaiting {
					status.WaitingReason = psmdbv1.RestoreWaitingReasonPBMAgent
				}
				return rr, nil
			}

			if errors.Is(err, errWaitingPBMVersion) {
				err = nil
				log.Info("waiting for pbm-agent version in cluster status", "cluster", cluster.Name)
				return rr, nil
			}

			if errors.Is(err, pbmErrors.ErrNotFound) {
				log.Info("backup not found in PBM metadata. we need to resync...",
					"backup", bcp.Name,
					"pbmName", bcp.Status.PBMname,
					"storage", bcp.Status.StorageName)

				if rerr := r.resyncStorage(ctx, cluster, cr); rerr != nil {
					if errors.Is(rerr, backup.ErrResyncNotStarted) &&
						bcp.PBMBackupType() == defs.LogicalBackup &&
						!isPBMConfigured(cluster) {
						err = nil
						log.Info("resync is not started and PBM is not configured for the cluster yet, will retry", "cluster", cluster.Name)
						return rr, nil
					}
					return reconcile.Result{}, errors.Wrap(rerr, "resync storage")
				}
				if status.State == psmdbv1.RestoreStateWaiting {
					status.WaitingReason = psmdbv1.RestoreWaitingReasonPBMResync
				}

				backoff := wait.Backoff{
					Steps:    5,
					Duration: 5 * time.Second,
					Factor:   2.0,
				}
				// We should validate again to prevent the restore from entering an Error state if the problem is resolved after resync
				err = retry.OnError(backoff, func(err error) bool { return errors.Is(err, pbmErrors.ErrNotFound) }, func() error {
					return r.validate(ctx, cr, cluster)
				})

				return rr, nil
			}

			return reconcile.Result{}, errors.Wrap(err, "failed to validate restore")
		}

		if cluster.Spec.Sharding.Enabled {
			_, err := psmdb.GetMongosSts(ctx, r.client, cluster)
			if client.IgnoreNotFound(err) != nil {
				return rr, errors.Wrap(err, "get mongos statefulset")
			}

			if err == nil {
				log.Info("Terminating mongos pods")
				err = r.client.Delete(ctx, psmdb.MongosStatefulset(cluster))
				if err != nil && !k8serrors.IsNotFound(err) {
					return rr, errors.Wrap(err, "failed to delete mongos statefulset")
				}

				if status.State == psmdbv1.RestoreStateWaiting {
					status.WaitingReason = psmdbv1.RestoreWaitingReasonMongosPods
				}
				return rr, nil
			}

			mongosPods, err := psmdb.GetMongosPods(ctx, r.client, cluster)
			if err != nil {
				return rr, errors.Wrap(err, "get mongos pods")
			}

			if len(mongosPods.Items) > 0 {
				log.Info("Waiting for mongos pods to terminate")
				if status.State == psmdbv1.RestoreStateWaiting {
					status.WaitingReason = psmdbv1.RestoreWaitingReasonMongosPods
				}
				return rr, nil
			}
		}
	}

	switch bcp.PBMBackupType() {
	case "", defs.LogicalBackup:
		status, err = r.reconcileLogicalRestore(ctx, cr, bcp, cluster)
		if err != nil {
			return rr, errors.Wrap(err, "reconcile logical restore")
		}
	case defs.PhysicalBackup, defs.IncrementalBackup:
		status, err = r.reconcilePhysicalRestore(ctx, cr, bcp, cluster)
		if err != nil {
			return rr, errors.Wrap(err, "reconcile physical restore")
		}

	case defs.ExternalBackup:
		status, err = r.reconcileExternalSnapshotRestore(ctx, cr, bcp, cluster)
		if err != nil {
			return rr, errors.Wrap(err, "reconcile external snapshot restore")
		}
	}

	return rr, nil
}

// checkClusterSyncLease returns true if a ClusterSync CR owns the
// target cluster and the new restore should wait.
func (r *ReconcilePerconaServerMongoDBRestore) checkClusterSyncLease(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBRestore, cluster *psmdbv1.PerconaServerMongoDB) (bool, error) {
	log := logf.FromContext(ctx)

	csLeaseName := naming.ClusterSyncLeaseName(cluster.Name)
	csActive, err := k8s.IsLeaseActive(ctx, r.client, csLeaseName, cluster.Namespace)
	if err != nil {
		return false, errors.Wrap(err, "check clustersync lease")
	}
	if !csActive {
		return false, nil
	}
	log.Info("Waiting for ClusterSync to release the cluster before starting restore.", "lease", csLeaseName)
	if !meta.IsStatusConditionTrue(cr.Status.Conditions, psmdbv1.ConditionClusterSyncActive) {
		r.recorder.Eventf(cr, corev1.EventTypeNormal, "ClusterSyncActive",
			"Restore is waiting: ClusterSync is replicating to cluster %q (lease %s). Finalize or delete the ClusterSync CR to allow restores.",
			cluster.Name, csLeaseName)
	}
	return true, nil
}

// checkRestoreLocks returns true if a backup or another restore is
// holding the cluster and the new restore should wait.
func (r *ReconcilePerconaServerMongoDBRestore) checkRestoreLocks(ctx context.Context, cluster *psmdbv1.PerconaServerMongoDB) (psmdbv1.RestoreWaitingReason, error) {
	log := logf.FromContext(ctx)

	leaseName := naming.BackupLeaseName(cluster.Name)
	leaseActive, err := k8s.IsLeaseActive(ctx, r.client, leaseName, cluster.Namespace)
	if err != nil {
		return "", errors.Wrap(err, "check backup lease")
	}

	if leaseActive {
		log.Info("Waiting for active backup to complete before starting restore.", "lease", leaseName)
		return psmdbv1.RestoreWaitingReasonBackupLease, nil
	}

	pbmc, err := r.newPBMFunc(ctx, r.client, cluster)
	if err != nil {
		log.Info("Waiting for pbm-agent.")
		return psmdbv1.RestoreWaitingReasonPBMAgent, nil
	}

	hasBackupOrRestoreLock, err := pbmc.HasLocks(ctx, backup.IsBackupOrRestoreLock)
	if closeErr := pbmc.Close(ctx); closeErr != nil {
		log.Error(closeErr, "failed to close PBM connection")
	}

	if err != nil {
		return "", errors.Wrap(err, "checking pbm locks")
	}

	if hasBackupOrRestoreLock {
		log.Info("Waiting for active backup or restore to complete.")
		return psmdbv1.RestoreWaitingReasonRestoreLock, nil
	}

	return "", nil
}

func (r *ReconcilePerconaServerMongoDBRestore) getStorage(
	cr *psmdbv1.PerconaServerMongoDBRestore,
	cluster *psmdbv1.PerconaServerMongoDB,
	storageName string,
) (psmdbv1.BackupStorageSpec, error) {
	if len(storageName) > 0 {
		storage, ok := cluster.Spec.Backup.Storages[storageName]
		if !ok {
			return psmdbv1.BackupStorageSpec{}, errors.Errorf("unable to get storage '%s'", storageName)
		}
		return storage, nil
	}
	var azure psmdbv1.BackupStorageAzureSpec
	var s3 psmdbv1.BackupStorageS3Spec
	var minio psmdbv1.BackupStorageMinioSpec
	var gcs psmdbv1.BackupStorageGCSSpec
	var fs psmdbv1.BackupStorageFilesystemSpec
	var oss psmdbv1.BackupStorageOSSSpec
	var oci psmdbv1.BackupStorageOCISpec
	var storageType psmdbv1.BackupStorageType

	switch {
	case cr.Spec.BackupSource.Azure != nil:
		azure = *cr.Spec.BackupSource.Azure
		storageType = psmdbv1.BackupStorageAzure
	case cr.Spec.BackupSource.S3 != nil:
		s3 = *cr.Spec.BackupSource.S3
		storageType = psmdbv1.BackupStorageS3
	case cr.Spec.BackupSource.Minio != nil:
		minio = *cr.Spec.BackupSource.Minio
		storageType = psmdbv1.BackupStorageMinio
	case cr.Spec.BackupSource.GCS != nil:
		gcs = *cr.Spec.BackupSource.GCS
		storageType = psmdbv1.BackupStorageGCS
	case cr.Spec.BackupSource.Filesystem != nil:
		fs = *cr.Spec.BackupSource.Filesystem
		storageType = psmdbv1.BackupStorageFilesystem
	case cr.Spec.BackupSource.OSS != nil:
		oss = *cr.Spec.BackupSource.OSS
		storageType = psmdbv1.BackupStorageOSS
	case cr.Spec.BackupSource.OCI != nil:
		oci = *cr.Spec.BackupSource.OCI
		storageType = psmdbv1.BackupStorageOCI
	}

	return psmdbv1.BackupStorageSpec{
		Type:       storageType,
		S3:         s3,
		Minio:      minio,
		GCS:        gcs,
		Azure:      azure,
		Filesystem: fs,
		OSS:        oss,
		OCI:        oci,
	}, nil
}

func (r *ReconcilePerconaServerMongoDBRestore) getBackup(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBRestore) (*psmdbv1.PerconaServerMongoDBBackup, error) {
	if len(cr.Spec.BackupName) == 0 && cr.Spec.BackupSource != nil {
		s := strings.Split(cr.Spec.BackupSource.Destination, "/")
		backupName := s[len(s)-1]

		return &psmdbv1.PerconaServerMongoDBBackup{
			Name:      cr.Name,
			Namespace: cr.Namespace,
			Spec: psmdbv1.PerconaServerMongoDBBackupSpec{
				Type:        cr.Spec.BackupSource.Type,
				ClusterName: cr.Spec.ClusterName,
				StorageName: cr.Spec.StorageName,
			},
			Status: psmdbv1.PerconaServerMongoDBBackupStatus{
				Type:        cr.Spec.BackupSource.Type,
				State:       psmdbv1.BackupStateReady,
				Destination: cr.Spec.BackupSource.Destination,
				StorageName: cr.Spec.StorageName,
				S3:          cr.Spec.BackupSource.S3,
				Minio:       cr.Spec.BackupSource.Minio,
				GCS:         cr.Spec.BackupSource.GCS,
				Azure:       cr.Spec.BackupSource.Azure,
				OSS:         cr.Spec.BackupSource.OSS,
				Filesystem:  cr.Spec.BackupSource.Filesystem,
				OCI:         cr.Spec.BackupSource.OCI,
				Snapshots:   cr.Spec.BackupSource.Snapshots,
				PBMname:     backupName,
			},
		}, nil
	}

	backup := &psmdbv1.PerconaServerMongoDBBackup{}
	err := r.client.Get(ctx, types.NamespacedName{
		Name:      cr.Spec.BackupName,
		Namespace: cr.Namespace,
	}, backup)

	return backup, err
}

func (r *ReconcilePerconaServerMongoDBRestore) updateStatus(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBRestore) error {
	backoff := wait.Backoff{
		Steps:    5,
		Duration: 500 * time.Millisecond,
		Factor:   5.0,
		Jitter:   0.1,
	}

	err := retry.OnError(backoff, func(error) bool { return true }, func() error {
		c := &psmdbv1.PerconaServerMongoDBRestore{}

		err := r.client.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, c)
		if err != nil {
			return err
		}

		c.Status = cr.Status

		err = r.client.Status().Update(ctx, c)
		if err != nil {
			return err
		}

		// ensure status is updated
		c = &psmdbv1.PerconaServerMongoDBRestore{}
		err = r.client.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, c)
		if err != nil {
			return err
		}

		if c.Status.State != cr.Status.State {
			return errors.New("status not updated")
		}

		return nil
	})

	if k8serrors.IsNotFound(err) {
		return nil
	}

	return errors.Wrap(err, "write status")
}

func (r *ReconcilePerconaServerMongoDBRestore) createOrUpdate(ctx context.Context, obj client.Object) error {
	_, err := util.Apply(ctx, r.client, obj)
	return err
}

func (r *ReconcilePerconaServerMongoDBRestore) resyncStorage(
	ctx context.Context,
	cluster *psmdbv1.PerconaServerMongoDB,
	cr *psmdbv1.PerconaServerMongoDBRestore,
) error {
	log := logf.FromContext(ctx)

	pbmC, err := r.newPBMFunc(ctx, r.client, cluster)
	if err != nil {
		return errors.Wrap(err, "new PBM connection")
	}
	defer func() {
		if err := pbmC.Close(ctx); err != nil {
			log.Error(err, "failed to close PBM connection")
		}
	}()

	// restore: backupSource
	if len(cr.Spec.BackupName) == 0 {
		stg, err := r.getStorage(cr, cluster, "")
		if err != nil {
			return errors.Wrap(err, "get storage")
		}

		profileName := naming.BackupSourceProfileName(cr)

		_, err = pbmC.GetConfig(ctx)
		if err != nil && !backup.IsErrNoDocuments(err) {
			return errors.Wrap(err, "get config")
		}

		// PBM (v2.10.0) does not resync the oplog metadata when using `ResyncProfileAndWait`.
		// See `percona-backup-mongodb/pbm/resync/rsync.go`:
		// - `Resync` is called when syncing the main storage (using the operator's `ResyncMainStorageAndWait` method). It syncs the "oplog, backup, and restore meta".
		// - `SyncBackupList` is called when syncing the profile storage (using the operator's `ResyncProfileAndWait` method). It only syncs backup metadata.
		//
		// When we want to perform a restore using PITR, we must configure the profile as the main storage.
		if cr.Spec.PITR != nil || backup.IsErrNoDocuments(err) {
			log.Info(fmt.Sprintf("PBM config not found, configuring %s as main storage", profileName))

			cfg, err := backup.GetPBMConfig(ctx, r.client, cluster, stg)
			if err != nil {
				return errors.Wrap(err, "get PBM config")
			}

			if err := pbmC.SetConfig(ctx, &cfg); err != nil {
				return errors.Wrap(err, "set PBM config")
			}

			if err := pbmC.ResyncMainStorageAndWait(ctx); err != nil {
				return errors.Wrap(err, "start resync")
			}
			return nil
		}

		if err := pbmC.AddProfile(ctx, r.client, cluster, profileName, stg); err != nil {
			return errors.Wrap(err, "add backup source as profile")
		}

		if err := pbmC.ResyncProfileAndWait(ctx, profileName); err != nil {
			return errors.Wrap(err, "start profile resync")
		}

		return nil
	}

	bcp, err := r.getBackup(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get backup")
	}

	if cluster.CompareVersion("1.20.0") < 0 {
		if err := pbmC.ResyncMainStorageAndWait(ctx); err != nil {
			return errors.Wrap(err, "start config resync")
		}

		return nil
	}

	mainStgName, _, err := cluster.Spec.Backup.MainStorage()
	if err != nil {
		return errors.Wrap(err, "get main storage")
	}

	if bcp.PBMBackupType() == defs.LogicalBackup {
		if _, err := pbmC.GetConfig(ctx); backup.IsErrNoDocuments(err) {
			log.Info("PBM config not found, configuring storages from the cluster spec", "mainStorage", mainStgName)

			if err := pbmC.GetNSetConfig(ctx, r.client, cluster); err != nil {
				return errors.Wrap(err, "set PBM config")
			}
		}
	}

	if bcp.Status.StorageName == mainStgName {
		if err := pbmC.ResyncMainStorageAndWait(ctx); err != nil {
			return errors.Wrap(err, "start config resync")
		}
	} else {
		if err := pbmC.ResyncProfileAndWait(ctx, bcp.Status.StorageName); err != nil {
			return errors.Wrap(err, "start profile resync")
		}
	}

	return nil
}

// isPBMConfigured returns false if the cluster controller has not configured PBM for the cluster yet.
// It sets status.backupConfigHash only when no restore is pending,
// so the hash stays empty on a cluster created together with a restore.
// Clusters before 1.20.0 and clusters without backup storages are reported as configured.
func isPBMConfigured(cluster *psmdbv1.PerconaServerMongoDB) bool {
	if cluster.CompareVersion("1.20.0") < 0 || len(cluster.Spec.Backup.Storages) == 0 {
		return true
	}

	return cluster.Status.BackupConfigHash != ""
}

// restoreGroups returns the member groups that participate in physical restore.
func (r *ReconcilePerconaServerMongoDBRestore) restoreGroups(
	ctx context.Context,
	cluster *psmdbv1.PerconaServerMongoDB,
	rs *psmdbv1.ReplsetSpec,
) ([]membergroup.Group, error) {
	set, err := membergroup.Resolve(cluster, rs)
	if err != nil {
		return nil, errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
	}

	return set.GetDataBearing(), nil
}

var errNoRunningDataBearingPod = errors.New("no running data-bearing pod")

// restorePod returns a pod to exec PBM commands in, along with the group it belongs to.
// It prefers a ready pod, but a running container is enough: PBM stops mongod
// during a restore, so custom readiness probes and sidecars can fail meanwhile.
func (r *ReconcilePerconaServerMongoDBRestore) restorePod(
	ctx context.Context,
	cluster *psmdbv1.PerconaServerMongoDB,
	rs *psmdbv1.ReplsetSpec,
) (*corev1.Pod, *membergroup.Group, error) {
	set, err := membergroup.Resolve(cluster, rs)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
	}

	var (
		runningPod   *corev1.Pod
		runningGroup *membergroup.Group
	)

	groups := set.GetDataBearing()
	for groupIdx := range groups {
		group := groups[groupIdx]
		pods, err := psmdb.GetGroupPods(ctx, r.client, cluster, rs, group)
		if err != nil {
			return nil, nil, errors.Wrapf(err, "get pods of group %s", group.Name)
		}

		for podIdx := range pods.Items {
			pod := &pods.Items[podIdx]
			if k8s.IsPodReady(*pod) {
				return pod, &groups[groupIdx], nil
			}
			container, _ := getPBMBinaryAndContainerForExec(pod, group.ContainerName)
			if runningPod == nil && pod.DeletionTimestamp == nil &&
				k8s.IsContainerAndPodRunning(*pod, container) {
				runningPod, runningGroup = pod, &groups[groupIdx]
			}
		}
	}

	if runningPod != nil {
		return runningPod, runningGroup, nil
	}

	return nil, nil, errors.Wrapf(errNoRunningDataBearingPod, "replset %s", rs.Name)
}

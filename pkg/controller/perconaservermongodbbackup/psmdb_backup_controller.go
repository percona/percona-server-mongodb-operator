package perconaservermongodbbackup

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"
	"time"

	volumesnapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/pkg/errors"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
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

	pbmBackup "github.com/percona/percona-backup-mongodb/pbm/backup"
	"github.com/percona/percona-backup-mongodb/pbm/defs"
	pbmErrors "github.com/percona/percona-backup-mongodb/pbm/errors"
	"github.com/percona/percona-backup-mongodb/pbm/storage"
	"github.com/percona/percona-backup-mongodb/pbm/storage/azure"
	"github.com/percona/percona-backup-mongodb/pbm/storage/gcs"
	"github.com/percona/percona-backup-mongodb/pbm/storage/mio"
	"github.com/percona/percona-backup-mongodb/pbm/storage/oss"
	"github.com/percona/percona-backup-mongodb/pbm/storage/s3"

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

// Add creates a new PerconaServerMongoDBBackup Controller and adds it to the Manager. The Manager will set fields on the Controller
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

	return &ReconcilePerconaServerMongoDBBackup{
		client:      mgr.GetClient(),
		apiReader:   mgr.GetAPIReader(),
		scheme:      mgr.GetScheme(),
		newPBMFunc:  backup.NewPBM,
		clientcmd:   cli,
		recorder:    mgr.GetEventRecorderFor("psmdbbackup-controller"),
		reconcileIn: util.ReconcileInterval(logf.Log.WithName("psmdbbackup-controller"), "BACKUP_RECONCILE_INTERVAL"),
	}, nil
}

// add adds a new Controller to mgr with r as the reconcile.Reconciler

func add(mgr manager.Manager, r reconcile.Reconciler) error {
	return builder.ControllerManagedBy(mgr).
		Named("psmdbbackup-controller").
		For(&psmdbv1.PerconaServerMongoDBBackup{}).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestForOwner(
				mgr.GetScheme(), mgr.GetRESTMapper(),
				&psmdbv1.PerconaServerMongoDBBackup{},
				handler.OnlyControllerOwner(),
			),
		).
		Complete(r)
}

var _ reconcile.Reconciler = &ReconcilePerconaServerMongoDBBackup{}

// ReconcilePerconaServerMongoDBBackup reconciles a PerconaServerMongoDBBackup object
type ReconcilePerconaServerMongoDBBackup struct {
	// This client, initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	client    client.Client
	apiReader client.Reader
	scheme    *runtime.Scheme
	clientcmd clientcmd.Client
	recorder  record.EventRecorder

	newPBMFunc  backup.NewPBMFunc
	reconcileIn time.Duration
}

// Reconcile reads that state of the cluster for a PerconaServerMongoDBBackup object and makes changes based on the state read
// and what is in the PerconaServerMongoDBBackup.Spec
// Note:
// The Controller will requeue the Request to be processed again if the returned error is non-nil or
// Result.Requeue is true, otherwise upon completion it will remove the work from the queue.
func (r *ReconcilePerconaServerMongoDBBackup) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	log := logf.FromContext(ctx)

	log.V(1).Info("Reconciling")
	defer log.V(1).Info("Reconcile finished")

	rr := reconcile.Result{
		RequeueAfter: r.reconcileIn,
	}
	// Fetch the PerconaServerMongoDBBackup instance
	cr := &psmdbv1.PerconaServerMongoDBBackup{}

	// Here we use k8s APIReader to read the k8s object by making the
	// direct call to k8s apiserver instead of using k8sClient.
	// The reason is that k8sClient uses a cache and sometimes k8sClient can
	// return stale copy of object.
	// It is okay to make direct call to k8s apiserver because we are only
	// making single read call for complete reconciler loop.
	err := r.apiReader.Get(ctx, request.NamespacedName, cr)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return rr, err
	}

	log.V(1).Info("Got object from API server", "state", cr.Status.State)

	// Finish cancellation before running deletion finalizers
	if !backupStateTerminal(cr.Status.State) && cancellationRequested(cr) {
		return r.reconcileCancellation(ctx, cr)
	}
	if backupStateTerminal(cr.Status.State) && cr.DeletionTimestamp == nil {
		if err := r.runReleaseLockFinalizer(ctx, cr); err != nil {
			return rr, err
		}
		return reconcile.Result{}, nil
	}
	if cr.DeletionTimestamp != nil {
		return r.reconcileDelete(ctx, cr)
	}

	status := cr.Status

	defer func() {
		if err != nil {
			if status.State != psmdbv1.BackupStateCanceling {
				status.State = psmdbv1.BackupStateError
			}
			status.Error = err.Error()
			log.Error(err, "failed to make backup", "backup", cr.Name)
		}
		if cr.Status.State != status.State || cr.Status.Error != status.Error || cr.Status.WaitingReason != status.WaitingReason ||
			!slices.Equal(cr.Status.Snapshots, status.Snapshots) {
			log.Info("Backup state changed", "previous", cr.Status.State, "current", status.State)
			cr.Status = status
			uerr := r.updateStatus(ctx, cr)
			if uerr != nil {
				log.Error(uerr, "failed to update backup status", "backup", cr.Name)
				return
			}

			switch cr.Status.State {
			case psmdbv1.BackupStateReady, psmdbv1.BackupStateError, psmdbv1.BackupStateCanceled:
				log.Info("Releasing backup lock", "lease", naming.BackupLeaseName(cr.Spec.ClusterName))

				err := k8s.ReleaseLease(ctx, r.client, naming.BackupLeaseName(cr.Spec.ClusterName), cr.Namespace, naming.BackupHolderId(cr))
				if err != nil {
					log.Error(err, "failed to release the lock")
				}
			}
		}
	}()

	err = cr.CheckFields()
	if err != nil {
		return rr, errors.Wrap(err, "fields check")
	}

	cluster := new(psmdbv1.PerconaServerMongoDB)
	err = r.client.Get(ctx, types.NamespacedName{Name: cr.Spec.GetClusterName(), Namespace: cr.Namespace}, cluster)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return rr, errors.Wrapf(err, "get cluster %s/%s", cr.Namespace, cr.Spec.GetClusterName())
		}
		cluster = nil
	}

	if err = checkStartingDeadline(ctx, cluster, cr); err != nil {
		return reconcile.Result{}, err
	}

	if cluster != nil {
		var svr *version.ServerVersion
		svr, err = version.Server(ctx, r.clientcmd)
		if err != nil {
			return rr, errors.Wrapf(err, "fetch server version")
		}

		err = cluster.CheckNSetDefaults(ctx, svr.Platform)
		if err != nil {
			return reconcile.Result{}, errors.Wrapf(err, "invalid cr oprions used for %s/%s", cluster.Namespace, cluster.Name)
		}
	}

	var bcp backupExecutor
	if err = retry.OnError(defaultBackoff, func(err error) bool { return err != nil }, func() error {
		var err error
		bcp, err = r.newBackupExecutor(ctx, cluster, cr)
		return err
	}); err != nil {
		return rr, err
	}

	if pbm := bcp.PBM(); pbm != nil {
		defer func() {
			if err := pbm.Close(ctx); err != nil {
				log.Error(err, "failed to close pbm")
			}
		}()
	}

	status, err = r.reconcile(ctx, cluster, cr, bcp)
	if err != nil {
		return rr, errors.Wrap(err, "reconcile backup")
	}

	return rr, nil
}

func (r *ReconcilePerconaServerMongoDBBackup) reconcileDelete(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBBackup) (reconcile.Result, error) {
	log := logf.FromContext(ctx)
	rr := reconcile.Result{RequeueAfter: time.Second * 5}

	cluster := new(psmdbv1.PerconaServerMongoDB)
	err := r.client.Get(ctx, types.NamespacedName{Name: cr.Spec.GetClusterName(), Namespace: cr.Namespace}, cluster)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return rr, errors.Wrapf(err, "get cluster %s/%s", cr.Namespace, cr.Spec.GetClusterName())
		}
		cluster = nil
	}

	if cluster != nil && r.clientcmd != nil {
		svr, err := version.Server(ctx, r.clientcmd)
		if err != nil {
			log.Error(err, "failed to fetch server version; continuing with finalizers")
		} else if err := cluster.CheckNSetDefaults(ctx, svr.Platform); err != nil {
			log.Error(err, "failed to set cluster defaults; continuing with finalizers")
		}
	}

	bcp, err := r.newBackupExecutor(ctx, cluster, cr)
	if err != nil {
		log.Error(err, "failed to create backup object; continuing with finalizers")
		bcp = &managedBackups{}
	} else if pbm := bcp.PBM(); pbm != nil {
		defer func() {
			if err := pbm.Close(ctx); err != nil {
				log.Error(err, "failed to close pbm")
			}
		}()
	}

	if err := r.checkFinalizers(ctx, cr, cluster, bcp); err != nil {
		return rr, errors.Wrap(err, "failed to run finalizer")
	}

	return rr, nil
}

func (r *ReconcilePerconaServerMongoDBBackup) newBackupExecutor(ctx context.Context, cluster *psmdbv1.PerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDBBackup) (backupExecutor, error) {
	switch {
	case cr.Spec.Type == defs.ExternalBackup &&
		cr.Spec.VolumeSnapshotClass != nil && *cr.Spec.VolumeSnapshotClass != "":
		bcp, err := r.newSnapshotBackups(ctx, cluster)
		if err != nil {
			return nil, errors.Wrap(err, "create snapshot backup object")
		}
		return bcp, nil
	default:
		bcp, err := r.newManagedBackups(ctx, cluster)
		if err != nil {
			return nil, errors.Wrap(err, "create backup object")
		}
		return bcp, nil
	}
}

// reconcile backup. firstly we check if there are concurrent jobs running
func (r *ReconcilePerconaServerMongoDBBackup) reconcile(
	ctx context.Context,
	cluster *psmdbv1.PerconaServerMongoDB,
	cr *psmdbv1.PerconaServerMongoDBBackup,
	bcp backupExecutor,
) (psmdbv1.PerconaServerMongoDBBackupStatus, error) {
	log := logf.FromContext(ctx)

	status := cr.Status
	if cluster == nil {
		return status, errors.New("cluster not found")
	}

	if err := cluster.CanBackup(ctx); err != nil {
		log.Error(err, "Cluster is not ready for backup")
		return status, nil
	}

	cjobs, err := backup.HasActiveJobs(ctx, r.newPBMFunc, r.client, cluster, backup.NewBackupJob(cr.Name), backup.NotPITRLock)
	if err != nil {
		return status, errors.Wrap(err, "check for concurrent jobs")
	}

	if cjobs {
		log.Info("Waiting to finish another backup/restore.")
		status.State = psmdbv1.BackupStateWaiting
		status.WaitingReason = psmdbv1.BackupWaitingReasonConcurrentJob
		return status, nil
	}

	if blocked, err := r.checkClusterSyncLease(ctx, cr, cluster); err != nil {
		return status, err
	} else if blocked {
		status.State = psmdbv1.BackupStateWaiting
		status.WaitingReason = psmdbv1.BackupWaitingReasonClusterSync
		return status, nil
	}
	status.WaitingReason = ""

	acquired, err := r.tryAcquireLease(ctx, cr, cluster)
	if err != nil {
		return status, err
	}
	if !acquired {
		status.State = psmdbv1.BackupStateWaiting
		status.WaitingReason = psmdbv1.BackupWaitingReasonBackupLease
		return status, nil
	}

	if err := r.ensureReleaseLockFinalizer(ctx, cr); err != nil {
		return status, errors.Wrapf(err, "ensure %s finalizer", naming.FinalizerReleaseLock)
	}

	switch status.State {
	case psmdbv1.BackupStateNew, psmdbv1.BackupStateWaiting:
		return bcp.Start(ctx, r.client, cluster, cr)
	}

	err = retry.OnError(defaultBackoff, func(err error) bool { return err != nil }, func() error {
		updatedStatus, err := bcp.Status(ctx, r.client, cluster, cr)
		status = updatedStatus
		return err
	})

	return status, err
}

// checkClusterSyncLease blocks a fresh backup from starting while a
// ClusterSync CR owns the target cluster. PCSM continuously applies
// source writes, which pins the WiredTiger history (open backup
// cursor) and grows disk usage unboundedly. Only gates New/Waiting;
// in-flight backups (Running/Ready/Error) keep going.
func (r *ReconcilePerconaServerMongoDBBackup) checkClusterSyncLease(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBBackup, cluster *psmdbv1.PerconaServerMongoDB) (bool, error) {
	if cr.Status.State != psmdbv1.BackupStateNew && cr.Status.State != psmdbv1.BackupStateWaiting {
		return false, nil
	}
	csLeaseName := naming.ClusterSyncLeaseName(cluster.Name)
	active, err := k8s.IsLeaseActive(ctx, r.client, csLeaseName, cr.Namespace)
	if err != nil {
		return false, errors.Wrap(err, "check clustersync lease")
	}
	if !active {
		return false, nil
	}
	logf.FromContext(ctx).Info("Waiting for ClusterSync to release the cluster.", "lease", csLeaseName)
	if cr.Status.WaitingReason != psmdbv1.BackupWaitingReasonClusterSync {
		r.recorder.Eventf(cr, corev1.EventTypeNormal, "ClusterSyncActive",
			"Backup is waiting: ClusterSync is replicating to cluster %q (lease %s). Finalize or delete the ClusterSync CR to allow backups.",
			cluster.Name, csLeaseName)
	}
	return true, nil
}

func (r *ReconcilePerconaServerMongoDBBackup) tryAcquireLease(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBBackup, cluster *psmdbv1.PerconaServerMongoDB) (bool, error) {
	// The lease is acquired before the backup command is sent, so a backup past
	// New/Waiting already holds it. Re-acquiring it against a stale cache could
	// move the backup back to Waiting and send a second backup command.
	if cr.Status.State != psmdbv1.BackupStateNew && cr.Status.State != psmdbv1.BackupStateWaiting {
		return true, nil
	}

	log := logf.FromContext(ctx)
	leaseName := naming.BackupLeaseName(cluster.Name)
	holderID := naming.BackupHolderId(cr)

	checkStale := func(ctx context.Context, lease *coordv1.Lease) (bool, error) {
		if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity == "" {
			return true, nil
		}

		holder := *lease.Spec.HolderIdentity
		backups := &psmdbv1.PerconaServerMongoDBBackupList{}
		if err := r.client.List(ctx, backups, client.InNamespace(cr.Namespace)); err != nil {
			return false, errors.Wrap(err, "list backups")
		}

		for i := range backups.Items {
			backup := &backups.Items[i]
			if naming.BackupHolderId(backup) != holder {
				continue
			}
			return backupStateTerminal(backup.Status.State), nil
		}

		log.Info("Backup lease holder was not found, acquiring stale lease", "lease", leaseName, "holder", holder)
		return true, nil
	}

	log.Info("Acquiring the backup lock", "lease", leaseName)
	lease, err := k8s.AcquireLease(ctx, r.client, leaseName, cr.Namespace, holderID, checkStale)
	if err != nil {
		if stderrors.Is(err, k8s.ErrLeaseAlreadyHeld) ||
			k8serrors.IsAlreadyExists(errors.Cause(err)) ||
			k8serrors.IsConflict(errors.Cause(err)) {
			log.Info("Another backup is holding the lock", "lease", leaseName)
			return false, nil
		}
		return false, errors.Wrap(err, "acquire backup lock")
	}

	if lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != holderID {
		log.Info("Another backup is holding the lock", "lease", leaseName, "holder", *lease.Spec.HolderIdentity)
		return false, nil
	}

	return true, nil
}

func backupStateTerminal(state psmdbv1.BackupState) bool {
	return state == psmdbv1.BackupStateReady || state == psmdbv1.BackupStateError || state == psmdbv1.BackupStateCanceled
}

func (r *ReconcilePerconaServerMongoDBBackup) ensureReleaseLockFinalizer(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDBBackup,
) error {
	if slices.Contains(cr.GetFinalizers(), naming.FinalizerReleaseLock) {
		return nil
	}

	orig := cr.DeepCopy()
	cr.SetFinalizers(append(cr.GetFinalizers(), naming.FinalizerReleaseLock))
	if err := r.client.Patch(ctx, cr.DeepCopy(), client.MergeFrom(orig)); err != nil {
		return errors.Wrap(err, "patch finalizers")
	}

	logf.FromContext(ctx).V(1).Info("Added finalizer", "finalizer", naming.FinalizerReleaseLock)

	return nil
}

func (r *ReconcilePerconaServerMongoDBBackup) getPBMStorage(ctx context.Context, cluster *psmdbv1.PerconaServerMongoDB, cr *psmdbv1.PerconaServerMongoDBBackup) (storage.Storage, error) {
	switch {
	case cr.Status.Azure != nil:
		if cr.Status.Azure.CredentialsSecret == "" {
			return nil, errors.New("no azure credentials specified for the secret name")
		}
		azureSecret, err := secret(ctx, r.client, cr.Namespace, cr.Status.Azure.CredentialsSecret)
		if err != nil {
			return nil, errors.Wrap(err, "get azure credentials secret")
		}
		account := string(azureSecret.Data[backup.AzureStorageAccountNameSecretKey])
		key := string(azureSecret.Data[backup.AzureStorageAccountKeySecretKey])

		if connStr := string(azureSecret.Data[backup.AzureStorageConnectionStringSecretKey]); connStr != "" {
			account, key, err = backup.ParseAzureConnectionString(connStr)
			if err != nil {
				return nil, errors.Wrap(err, "parse azure connection string")
			}
		}
		azureConf := &azure.Config{
			Account:     account,
			Container:   cr.Status.Azure.Container,
			EndpointURL: cr.Status.Azure.EndpointURL,
			Prefix:      cr.Status.Azure.Prefix,
			Credentials: azure.Credentials{
				Key: storage.MaskedString([]byte(key)),
			},
		}
		return azure.New(azureConf, "", nil)
	case cr.Status.GCS != nil:
		gcsConf := &gcs.Config{
			Bucket:    cr.Status.GCS.Bucket,
			Prefix:    cr.Status.GCS.Prefix,
			ChunkSize: cr.Status.GCS.ChunkSize,
		}

		if cr.Status.GCS.CredentialsSecret != "" {
			gcsSecret, err := secret(ctx, r.client, cr.Namespace, cr.Status.GCS.CredentialsSecret)
			if err != nil {
				return nil, errors.Wrap(err, "get gcs credentials secret")
			}
			gcsConf.Credentials = gcs.Credentials{
				ClientEmail: storage.MaskedString(gcsSecret.Data[backup.GCSClientEmailSecretKey]),
				PrivateKey:  storage.MaskedString(gcsSecret.Data[backup.GCSPrivateKeySecretKey]),
			}
		}

		return gcs.New(gcsConf, "", nil)

	case cr.Status.S3 != nil:
		s3Conf := &s3.Config{
			Region:                cr.Status.S3.Region,
			EndpointURL:           cr.Status.S3.EndpointURL,
			Bucket:                cr.Status.S3.Bucket,
			Prefix:                cr.Status.S3.Prefix,
			UploadPartSize:        cr.Status.S3.UploadPartSize,
			MaxUploadParts:        cr.Status.S3.MaxUploadParts,
			StorageClass:          cr.Status.S3.StorageClass,
			InsecureSkipTLSVerify: cr.Status.S3.InsecureSkipTLSVerify,
		}

		if cr.Status.S3.CredentialsSecret != "" {
			s3secret, err := secret(ctx, r.client, cr.Namespace, cr.Status.S3.CredentialsSecret)
			if err != nil {
				return nil, errors.Wrap(err, "get s3 credentials secret")
			}
			s3Conf.Credentials = s3.Credentials{
				AccessKeyID:     storage.MaskedString(s3secret.Data[backup.AWSAccessKeySecretKey]),
				SecretAccessKey: storage.MaskedString(s3secret.Data[backup.AWSSecretAccessKeySecretKey]),
			}
		}

		if len(cr.Status.S3.ServerSideEncryption.SSECustomerAlgorithm) != 0 {
			switch {
			case len(cr.Status.S3.ServerSideEncryption.SSECustomerKey) != 0:
				s3Conf.ServerSideEncryption = &s3.AWSsse{
					SseCustomerAlgorithm: cr.Status.S3.ServerSideEncryption.SSECustomerAlgorithm,
					SseCustomerKey:       storage.MaskedString(cr.Status.S3.ServerSideEncryption.SSECustomerKey),
				}
			case len(cluster.Spec.Secrets.SSE) != 0:
				sseSecret, err := secret(ctx, r.client, cr.Namespace, cluster.Spec.Secrets.SSE)
				if err != nil {
					return nil, errors.Wrap(err, "get sse credentials secret")
				}
				s3Conf.ServerSideEncryption = &s3.AWSsse{
					SseCustomerAlgorithm: cr.Status.S3.ServerSideEncryption.SSECustomerAlgorithm,
					SseCustomerKey:       storage.MaskedString(sseSecret.Data[backup.SSECustomerKey]),
				}
			default:
				return nil, errors.New("no SseCustomerKey specified")
			}
		}

		if len(cr.Status.S3.ServerSideEncryption.SSEAlgorithm) != 0 {
			switch {
			case len(cr.Status.S3.ServerSideEncryption.KMSKeyID) != 0:
				s3Conf.ServerSideEncryption = &s3.AWSsse{
					SseAlgorithm: cr.Status.S3.ServerSideEncryption.SSEAlgorithm,
					KmsKeyID:     cr.Status.S3.ServerSideEncryption.KMSKeyID,
				}

			case len(cluster.Spec.Secrets.SSE) != 0:
				sseSecret, err := secret(ctx, r.client, cr.Namespace, cluster.Spec.Secrets.SSE)
				if err != nil {
					return nil, errors.Wrap(err, "get sse credentials secret")
				}
				s3Conf.ServerSideEncryption = &s3.AWSsse{
					SseAlgorithm: cr.Status.S3.ServerSideEncryption.SSEAlgorithm,
					KmsKeyID:     string(sseSecret.Data[backup.KMSKeyID]),
				}
			default:
				return nil, errors.New("no KmsKeyID specified")
			}
		}

		return s3.New(s3Conf, "", nil)
	case cr.Status.Minio != nil:
		minioConf := &mio.Config{
			Region:                cr.Status.Minio.Region,
			Endpoint:              cr.Status.Minio.EndpointURL,
			Bucket:                cr.Status.Minio.Bucket,
			Prefix:                cr.Status.Minio.Prefix,
			InsecureSkipTLSVerify: cr.Status.Minio.InsecureSkipTLSVerify,
			DebugTrace:            cr.Status.Minio.DebugTrace,
			PartSize:              cr.Status.Minio.PartSize,
			Secure:                cr.Status.Minio.Secure,
			ForcePathStyle:        cr.Status.Minio.ForcePathStyle,
		}
		if cr.Status.Minio.Retryer != nil {
			minioConf.Retryer = &mio.Retryer{
				NumMaxRetries: cr.Status.Minio.Retryer.NumMaxRetries,
			}
		}
		// The operator pod does not have custom CA bundles mounted, so it cannot verify
		// TLS when connecting to MinIO directly. Use InsecureSkipTLSVerify when caBundle
		// is configured. The actual TLS verification is handled by pbm-agent, which has
		// the CA bundle mounted via SSL_CERT_FILE.
		if cluster != nil {
			if stg, ok := cluster.Spec.Backup.Storages[cr.Status.StorageName]; ok &&
				stg.Type == psmdbv1.BackupStorageMinio && stg.Minio.CABundle != nil {
				minioConf.InsecureSkipTLSVerify = true
			}
		}
		if cr.Status.Minio.CredentialsSecret != "" {
			minioSecret, err := secret(ctx, r.client, cr.GetNamespace(), cr.Status.Minio.CredentialsSecret)
			if err != nil {
				return nil, errors.Wrap(err, "get minio credentials secret")
			}
			minioConf.Credentials = mio.Credentials{
				AccessKeyID:     storage.MaskedString(minioSecret.Data[backup.AWSAccessKeySecretKey]),
				SecretAccessKey: storage.MaskedString(minioSecret.Data[backup.AWSSecretAccessKeySecretKey]),
			}
		}
		return mio.New(minioConf, "", nil)
	case cr.Status.OSS != nil:
		if cr.Status.OSS.CredentialsSecret == "" {
			return nil, errors.New("no oss credentials specified for the secret name")
		}
		ossSecret, err := secret(ctx, r.client, cr.GetNamespace(), cr.Status.OSS.CredentialsSecret)
		if err != nil {
			return nil, errors.Wrap(err, "get oss credentials secret")
		}
		ossConf := &oss.Config{
			Region:         cr.Status.OSS.Region,
			EndpointURL:    cr.Status.OSS.EndpointURL,
			Bucket:         cr.Status.OSS.Bucket,
			Prefix:         cr.Status.OSS.Prefix,
			UploadPartSize: cr.Status.OSS.UploadPartSize,
			MaxUploadParts: cr.Status.OSS.MaxUploadParts,
			ConnectTimeout: cr.Status.OSS.ConnectTimeout.Duration,
			Credentials: oss.Credentials{
				AccessKeyID:     storage.MaskedString(ossSecret.Data[backup.OSSAccessKeySecretKey]),
				AccessKeySecret: storage.MaskedString(ossSecret.Data[backup.OSSSecretAccessKeySecretKey]),
			},
		}
		if cr.Status.OSS.Retryer != nil {
			ossConf.Retryer = &oss.Retryer{
				MaxAttempts: cr.Status.OSS.Retryer.MaxAttempts,
				MaxBackoff:  cr.Status.OSS.Retryer.MaxBackoff.Duration,
				BaseDelay:   cr.Status.OSS.Retryer.BaseDelay.Duration,
			}
		}
		if sse := cr.Status.OSS.ServerSideEncryption; len(sse.EncryptionAlgorithm) != 0 {
			switch {
			case len(sse.EncryptionKeyID) != 0:
				ossConf.ServerSideEncryption = &oss.SSE{
					EncryptionMethod:    sse.EncryptionMethod,
					EncryptionAlgorithm: sse.EncryptionAlgorithm,
					EncryptionKeyID:     storage.MaskedString(sse.EncryptionKeyID),
				}
			case len(sse.SecretName) != 0:
				sseSecret, err := secret(ctx, r.client, cluster.Namespace, sse.SecretName)
				if err != nil {
					return nil, errors.Wrap(err, "get sse credentials secret")
				}
				ossConf.ServerSideEncryption = &oss.SSE{
					EncryptionMethod:    sse.EncryptionMethod,
					EncryptionAlgorithm: sse.EncryptionAlgorithm,
					EncryptionKeyID:     storage.MaskedString(sseSecret.Data[backup.SSECustomerKey]),
				}
			default:
				return nil, errors.New("no encryptionKeyId or SSE secret specified")
			}
		}
		return oss.New(ossConf, "", nil)
	default:
		return nil, errors.New("no storage info in backup status")
	}
}

func secret(ctx context.Context, cl client.Client, namespace, secretName string) (*corev1.Secret, error) {
	secret := &corev1.Secret{
		Name:      secretName,
		Namespace: namespace,
	}
	err := cl.Get(ctx, types.NamespacedName{Name: secretName, Namespace: namespace}, secret)
	return secret, err
}

func getPBMBackupMeta(cr *psmdbv1.PerconaServerMongoDBBackup) *pbmBackup.BackupMeta {
	meta := &pbmBackup.BackupMeta{
		Name:        cr.Status.PBMname,
		Compression: cr.Spec.Compression,
	}
	for _, rs := range cr.Status.ReplsetNames {
		meta.Replsets = append(meta.Replsets, pbmBackup.BackupReplset{
			Name:      rs,
			OplogName: fmt.Sprintf("%s_%s.oplog.gz", meta.Name, rs),
			DumpName:  fmt.Sprintf("%s_%s.dump.gz", meta.Name, rs),
		})
	}
	return meta
}

func (r *ReconcilePerconaServerMongoDBBackup) checkFinalizers(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBBackup, cluster *psmdbv1.PerconaServerMongoDB, b backupExecutor) error {
	log := logf.FromContext(ctx)

	var err error
	if cr.ObjectMeta.DeletionTimestamp == nil {
		return nil
	}

	finalizers := []string{}

	for _, f := range cr.GetFinalizers() {
		switch f {
		case "delete-backup":
			log.Info("delete-backup finalizer is deprecated and will be deleted in 1.20.0. Use percona.com/delete-backup instead")
			fallthrough
		case naming.FinalizerDeleteBackup:
			if cr.Status.State == psmdbv1.BackupStateReady || cr.Status.State == psmdbv1.BackupStateCanceled {
				if err := r.deleteBackupFinalizer(ctx, cr, cluster, b); err != nil {
					log.Error(err, "failed to run finalizer", "finalizer", f)
					finalizers = append(finalizers, f)
				}
			}
		case naming.FinalizerReleaseLock:
			err = r.runReleaseLockFinalizer(ctx, cr)
			if err != nil {
				log.Error(err, "failed to release backup lock")
				finalizers = append(finalizers, f)
			}
		default:
			// Keep finalizers the operator does not own, so their owner still
			// gets to run its cleanup before the object is garbage collected.
			finalizers = append(finalizers, f)
		}
	}

	cr.SetFinalizers(finalizers)
	err = r.client.Update(ctx, cr)

	return err
}

func (r *ReconcilePerconaServerMongoDBBackup) runReleaseLockFinalizer(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBBackup) error {
	leaseName := naming.BackupLeaseName(cr.Spec.ClusterName)
	holderId := naming.BackupHolderId(cr)
	log := logf.FromContext(ctx).WithValues("lease", leaseName, "holder", holderId)

	log.Info("releasing backup lock")
	err := k8s.ReleaseLease(ctx, r.client, leaseName, cr.Namespace, holderId)
	if k8serrors.IsNotFound(err) || errors.Is(err, k8s.ErrNotTheHolder) {
		log.V(1).Info("failed to release backup lock", "error", err)
		return nil
	}
	return errors.Wrap(err, "release backup lock")
}

func (r *ReconcilePerconaServerMongoDBBackup) deleteBackupFinalizer(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBBackup, cluster *psmdbv1.PerconaServerMongoDB, b backupExecutor) error {
	if len(cr.Status.PBMname) == 0 {
		return nil
	}

	log := logf.FromContext(ctx).WithName("deleteBackup").WithValues(
		"backup", cr.Name,
		"namespace", cr.Namespace,
		"pbmName", cr.Status.PBMname,
		"storage", cr.Status.StorageName,
	)

	if cr.Spec.Type == defs.IncrementalBackup {
		log.Info("Skipping " + naming.FinalizerDeleteBackup + " finalizer. It's not supported for incremental backups")
		return nil
	}

	var meta *backup.BackupMeta
	var err error

	if b.PBM() != nil {
		meta, err = b.PBM().GetBackupMeta(ctx, cr.Status.PBMname)
		if err != nil {
			if !errors.Is(err, pbmErrors.ErrNotFound) {
				return errors.Wrap(err, "get backup meta")
			}
			meta = nil
		}
		if cr.Status.State == psmdbv1.BackupStateCanceled {
			var opID string
			if meta != nil {
				opID = meta.OPID
			}
			active, err := b.PBM().HasBackupLock(ctx, opID)
			if err != nil {
				return errors.Wrap(err, "check PBM backup locks before cleanup")
			}
			if active {
				return errors.New("waiting for PBM backup locks to release before cleanup")
			}
		}
	} else if cr.Status.State == psmdbv1.BackupStateCanceled && cluster != nil &&
		(!cluster.Spec.Pause || cluster.Status.State != psmdbv1.AppStatePaused) {
		return errors.New("PBM connection unavailable to check backup locks before cleanup")
	}

	snapshotBackup := len(cr.Status.Snapshots) > 0 || (cr.Status.State == psmdbv1.BackupStateCanceled && cr.Spec.Type == defs.ExternalBackup)
	if b.PBM() == nil || meta == nil {
		if snapshotBackup {
			return r.deleteVolumeSnapshots(ctx, cr)
		}

		stg, err := r.getPBMStorage(ctx, cluster, cr)
		if err != nil {
			return errors.Wrap(err, "get storage")
		}
		if err := pbmBackup.DeleteBackupFiles(stg, getPBMBackupMeta(cr).Name); err != nil {
			return errors.Wrap(err, "failed to delete backup files with dummy PBM")
		}
		return nil
	}

	if cluster == nil {
		return errors.Errorf("PerconaServerMongoDB %s is not found", cr.Spec.GetClusterName())
	}

	var storage psmdbv1.BackupStorageSpec
	switch {
	case cr.Status.S3 != nil:
		storage.Type = psmdbv1.BackupStorageS3
		storage.S3 = *cr.Status.S3
	case cr.Status.Minio != nil:
		storage.Type = psmdbv1.BackupStorageMinio
		storage.Minio = *cr.Status.Minio
	case cr.Status.Azure != nil:
		storage.Type = psmdbv1.BackupStorageAzure
		storage.Azure = *cr.Status.Azure
	case cr.Status.OSS != nil:
		storage.Type = psmdbv1.BackupStorageOSS
		storage.OSS = *cr.Status.OSS
	case cr.Status.Filesystem != nil:
		err := r.deleteFilesystemBackup(ctx, cluster, cr)
		if err != nil {
			return errors.Wrap(err, "delete filesystem backup")
		}
		return nil
	case snapshotBackup:
		if err := r.deleteVolumeSnapshots(ctx, cr); err != nil {
			return errors.Wrap(err, "delete volume snapshots")
		}
		if err := b.PBM().DeleteBackupMeta(ctx, cr.Status.PBMname); err != nil {
			return errors.Wrap(err, "delete backup meta")
		}
		return nil
	}

	if cr.Status.State == psmdbv1.BackupStateCanceled {
		if err := b.PBM().DeleteBackup(ctx, cr.Status.PBMname); err != nil {
			return errors.Wrap(err, "failed to delete canceled backup")
		}
		return nil
	}

	if cluster.CompareVersion("1.20.0") < 0 {
		err = b.PBM().DeletePITRChunks(ctx, meta.LastWriteTS)
		if err != nil {
			return errors.Wrap(err, "failed to delete PITR")
		}
		log.Info("PiTR chunks deleted", "until", meta.LastWriteTS)

		err = b.PBM().DeleteBackup(ctx, cr.Status.PBMname)
		if err != nil {
			return errors.Wrap(err, "failed to delete backup")
		}

		log.Info("Backup deleted")

		return nil
	}

	mainStgName, _, err := cluster.Spec.Backup.MainStorage()
	if err != nil {
		return errors.Wrap(err, "get main storage")
	}

	if mainStgName == cr.Status.StorageName {
		// We should delete PITR oplog chunks until `LastWriteTS` of the backup,
		// as it's not possible to delete backup if it is a base for the PITR timeline
		err = b.PBM().DeletePITRChunks(ctx, meta.LastWriteTS)
		if err != nil {
			return errors.Wrap(err, "failed to delete PITR")
		}
		log.Info("PiTR chunks deleted", "until", meta.LastWriteTS)
	}

	err = b.PBM().DeleteBackup(ctx, cr.Status.PBMname)
	if err != nil {
		return errors.Wrap(err, "failed to delete backup")
	}

	log.Info("Backup deleted")

	return nil
}

func (r *ReconcilePerconaServerMongoDBBackup) deleteVolumeSnapshots(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBBackup) error {
	log := logf.FromContext(ctx).WithName("deleteVolumeSnapshots").WithValues("backup", cr.Name, "namespace", cr.Namespace, "pbmName", cr.Status.PBMname)

	for _, info := range cr.Status.Snapshots {
		for _, name := range info.Names() {
			snapshot := &volumesnapshotv1.VolumeSnapshot{
				Name:      name,
				Namespace: cr.Namespace,
			}
			err := r.client.Delete(ctx, snapshot)
			if client.IgnoreNotFound(err) != nil {
				return errors.Wrap(err, "delete volume snapshot")
			}
			log.Info("Deleted volume snapshot", "snapshot", snapshot.Name)
		}
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDBBackup) deleteFilesystemBackup(ctx context.Context, cluster *psmdbv1.PerconaServerMongoDB, bcp *psmdbv1.PerconaServerMongoDBBackup) error {
	log := logf.FromContext(ctx).WithName("deleteBackup").WithValues("backup", bcp.Name, "namespace", bcp.Namespace, "pbmName", bcp.Status.PBMname)

	rsName := bcp.Status.ReplsetNames[0]
	rs := cluster.Spec.Replset(rsName)
	if rs == nil {
		return errors.Errorf("replset %s is not declared in the cluster spec", rsName)
	}

	pod, err := backupAgentPod(ctx, r.client, cluster, rs)
	if err != nil {
		return err
	}

	cmd := []string{
		"pbm",
		"delete-backup",
		bcp.Status.PBMname,
		"--yes",
	}

	log.V(1).Info("Deleting filesystem backup", "pod", pod.Name, "cmd", strings.Join(cmd, " "))

	outB := bytes.Buffer{}
	errB := bytes.Buffer{}
	err = r.clientcmd.Exec(ctx, pod, naming.ContainerBackupAgent, cmd, nil, &outB, &errB, false)
	if err != nil {
		return errors.Wrapf(err, "exec delete-backup: stdout=%s, stderr=%s", outB.String(), errB.String())
	}

	log.Info("Backup deleted")

	return nil
}

// backupAgentPod returns a pod of rs that runs a PBM agent.
func backupAgentPod(
	ctx context.Context,
	cl client.Client,
	cluster *psmdbv1.PerconaServerMongoDB,
	rs *psmdbv1.ReplsetSpec,
) (*corev1.Pod, error) {
	set, err := membergroup.Resolve(cluster, rs)
	if err != nil {
		return nil, errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
	}

	for _, group := range set.GetDataBearing() {
		if backup.EligibleForBackup(group, cluster) != nil {
			continue
		}

		pods, err := psmdb.GetGroupPods(ctx, cl, cluster, rs, group)
		if err != nil {
			return nil, errors.Wrapf(err, "get pods of group %s", group.Name)
		}

		if len(pods.Items) > 0 {
			return &pods.Items[0], nil
		}
	}

	return nil, errors.Errorf("no pod running a backup agent in replset %s", rs.Name)
}

// updateStatusBackoff gives the informer cache time to catch up with our own
// previous writes, otherwise consecutive status writes keep conflicting.
var updateStatusBackoff = wait.Backoff{
	Steps:    6,
	Duration: 50 * time.Millisecond,
	Factor:   2.0,
	Jitter:   0.1,
}

func (r *ReconcilePerconaServerMongoDBBackup) updateStatus(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBBackup) error {
	err := retry.RetryOnConflict(updateStatusBackoff, func() error {
		c := &psmdbv1.PerconaServerMongoDBBackup{}

		err := r.client.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, c)
		if err != nil {
			return err
		}

		c.Status = cr.Status

		return r.client.Status().Update(ctx, c)
	})

	if k8serrors.IsNotFound(err) {
		return nil
	}

	return errors.Wrap(err, "write status")
}

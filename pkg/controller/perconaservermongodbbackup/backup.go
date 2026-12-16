package perconaservermongodbbackup

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	pbmBackup "github.com/percona/percona-backup-mongodb/pbm/backup"
	"github.com/percona/percona-backup-mongodb/pbm/ctrl"
	"github.com/percona/percona-backup-mongodb/pbm/defs"
	pbmErrors "github.com/percona/percona-backup-mongodb/pbm/errors"
	"github.com/percona/percona-backup-mongodb/pbm/storage"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
)

const (
	// defaultPBMStartingDeadline is timeout after which continuous starting state is considered as error
	defaultPBMStartingDeadline int64 = 120
	pbmStartingDeadlineErrMsg        = "backup did not progress from 'starting' state within the allowed timeout"
)

var defaultBackoff = wait.Backoff{
	Duration: 10 * time.Second,
	Factor:   2.0,
	Cap:      time.Minute * 5,
	Steps:    6,
}

type backupExecutor interface {
	Start(context.Context, client.Client, *api.PerconaServerMongoDB, *api.PerconaServerMongoDBBackup) (api.PerconaServerMongoDBBackupStatus, error)
	Status(context.Context, client.Client, *api.PerconaServerMongoDB, *api.PerconaServerMongoDBBackup) (api.PerconaServerMongoDBBackupStatus, error)
	Close(context.Context) error
	PBM() backup.PBM
}

type managedBackups struct {
	pbm  backup.PBM
	spec api.BackupSpec
}

func (r *ReconcilePerconaServerMongoDBBackup) newManagedBackups(ctx context.Context, cluster *api.PerconaServerMongoDB) (*managedBackups, error) {
	if cluster == nil {
		return new(managedBackups), nil
	}
	cn, err := r.newPBMFunc(ctx, r.client, cluster)
	if err != nil {
		return nil, errors.Wrap(err, "create pbm object")
	}

	return &managedBackups{pbm: cn, spec: cluster.Spec.Backup}, nil
}

func (b *managedBackups) PBM() backup.PBM {
	return b.pbm
}

func (b *managedBackups) Close(ctx context.Context) error {
	if b.pbm == nil {
		return nil
	}
	return b.pbm.Close(ctx)
}

// Start requests backup on PBM
func (b *managedBackups) Start(
	ctx context.Context,
	k8sclient client.Client,
	cluster *api.PerconaServerMongoDB,
	cr *api.PerconaServerMongoDBBackup,
) (api.PerconaServerMongoDBBackupStatus, error) {
	log := logf.FromContext(ctx).WithValues("backup", cr.Name, "storage", cr.Spec.StorageName)

	log.Info("Starting backup")

	var status api.PerconaServerMongoDBBackupStatus

	stg, ok := b.spec.Storages[cr.Spec.StorageName]
	if !ok {
		return status, errors.Errorf("unable to get storage '%s'", cr.Spec.StorageName)
	}

	if cluster.CompareVersion("1.20.0") < 0 {
		err := b.pbm.GetNSetConfigLegacy(ctx, k8sclient, cluster, stg)
		if err != nil {
			return status, errors.Wrapf(err, "set backup config with storage %s", cr.Spec.StorageName)
		}
	}

	name := time.Now().UTC().Format(time.RFC3339)

	var compLevel *int
	if cr.Spec.CompressionLevel != nil {
		l := int(*cr.Spec.CompressionLevel)
		compLevel = &l
	}

	compression := cr.Spec.Compression
	if compression == "" {
		compression = cluster.DefaultBackupCompression(compLevel)
	}

	cmd := ctrl.Cmd{
		Cmd: ctrl.CmdBackup,
		Backup: &ctrl.BackupCmd{
			Name:             name,
			Type:             cr.PBMBackupType(),
			IncrBase:         cr.IsBackupTypeIncrementalBase(),
			Compression:      compression,
			CompressionLevel: compLevel,
		},
	}

	if cluster.CompareVersion("1.20.0") >= 0 {
		mainStgName, _, err := b.spec.MainStorage()
		if err != nil {
			return status, errors.Wrap(err, "get main storage")
		}

		if cr.Spec.StorageName != mainStgName {
			cmd.Backup.Profile = cr.Spec.StorageName
		}
	}

	log.Info("Sending backup command", "backupCmd", cmd, "profile", cmd.Backup.Profile)

	if err := b.pbm.SendCmd(ctx, cmd); err != nil {
		return status, err
	}
	status.State = api.BackupStateRequested

	status = api.PerconaServerMongoDBBackupStatus{
		StorageName: cr.Spec.StorageName,
		PBMname:     name,
		LastTransition: &metav1.Time{
			Time: time.Unix(time.Now().Unix(), 0),
		},
		State: api.BackupStateRequested,
	}
	if cluster.Spec.Sharding.Enabled && cluster.Spec.Sharding.ConfigsvrReplSet != nil {
		status.ReplsetNames = append(status.ReplsetNames, cluster.Spec.Sharding.ConfigsvrReplSet.Name)
	}
	for _, rs := range cluster.Spec.Replsets {
		status.ReplsetNames = append(status.ReplsetNames, rs.Name)
	}

	switch stg.Type {
	case api.BackupStorageS3:
		status.S3 = &stg.S3

		status.Destination = stg.S3.Bucket

		if stg.S3.Prefix != "" {
			status.Destination = stg.S3.Bucket + "/" + stg.S3.Prefix
		}
		if !strings.HasPrefix(stg.S3.Bucket, "s3://") {
			status.Destination = "s3://" + status.Destination
		}
	case api.BackupStorageMinio:
		status.Minio = &stg.Minio

		status.Destination = stg.Minio.Bucket

		if stg.Minio.Prefix != "" {
			status.Destination = stg.Minio.Bucket + "/" + stg.Minio.Prefix
		}
		if !strings.HasPrefix(stg.Minio.Bucket, "s3://") {
			status.Destination = "s3://" + status.Destination
		}
	case api.BackupStorageGCS:
		status.GCS = &stg.GCS

		status.Destination = stg.GCS.Bucket

		if stg.GCS.Prefix != "" {
			status.Destination = stg.GCS.Bucket + "/" + stg.GCS.Prefix
		}
		if !strings.HasPrefix(stg.GCS.Bucket, "gs://") {
			status.Destination = "gs://" + status.Destination
		}
	case api.BackupStorageAzure:
		status.Azure = &stg.Azure

		status.Destination = stg.Azure.Container

		if stg.Azure.Prefix != "" {
			status.Destination = stg.Azure.Container + "/" + stg.Azure.Prefix
		}
		if !strings.HasPrefix(stg.Azure.Container, "azure://") {
			if stg.Azure.EndpointURL != "" {
				status.Destination = stg.Azure.EndpointURL + "/" + status.Destination
			} else {
				status.Destination = "azure://" + status.Destination
			}
		}
	case api.BackupStorageOSS:
		status.OSS = &stg.OSS

		status.Destination = stg.OSS.Bucket

		if stg.OSS.Prefix != "" {
			status.Destination = stg.OSS.Bucket + "/" + stg.OSS.Prefix
		}
		if !strings.HasPrefix(stg.OSS.Bucket, "oss://") {
			status.Destination = "oss://" + status.Destination
		}
	case api.BackupStorageFilesystem:
		status.Filesystem = &stg.Filesystem
		status.Destination = strings.TrimSuffix(stg.Filesystem.Path, "/")
	case api.BackupStorageOCI:
		status.OCI = &stg.OCI

		status.Destination = stg.OCI.Bucket

		if stg.OCI.Prefix != "" {
			status.Destination = stg.OCI.Bucket + "/" + stg.OCI.Prefix
		}
		if !strings.HasPrefix(stg.OCI.Bucket, "oci://") {
			status.Destination = "oci://" + status.Destination
		}
	}
	status.Destination += "/" + status.PBMname

	return status, nil
}

// Status return backup status
func (b *managedBackups) Status(
	ctx context.Context,
	_ client.Client,
	cluster *api.PerconaServerMongoDB,
	cr *api.PerconaServerMongoDBBackup,
) (api.PerconaServerMongoDBBackupStatus, error) {
	meta, err := b.pbm.GetBackupMeta(ctx, cr.Status.PBMname)
	if err != nil && !errors.Is(err, pbmErrors.ErrNotFound) {
		return cr.Status, errors.Wrap(err, "get pbm backup meta")
	}
	if errors.Is(err, pbmErrors.ErrNotFound) {
		meta = nil
	}
	return b.statusFromMeta(ctx, cluster, cr, meta)
}

func (b *managedBackups) statusFromMeta(ctx context.Context, cluster *api.PerconaServerMongoDB, cr *api.PerconaServerMongoDBBackup, meta *backup.BackupMeta) (api.PerconaServerMongoDBBackupStatus, error) {
	status := cr.Status

	log := logf.FromContext(ctx).WithName("backupStatus").WithValues("backup", cr.Name, "pbmName", status.PBMname)

	if meta == nil || meta.Name == "" {
		logf.FromContext(ctx).Info("Waiting for backup metadata", "pbmName", cr.Status.PBMname, "backup", cr.Name)
		return status, nil
	}

	if meta.StartTS > 0 {
		status.StartAt = &metav1.Time{
			Time: time.Unix(meta.StartTS, 0),
		}
	}

	log.V(1).Info("Got backup meta", "meta", meta)

	switch meta.Status {
	case defs.StatusCancelled:
		status.State = api.BackupStateCanceled
		status.Error = ""
	case defs.StatusError:
		status.State = api.BackupStateError
		status.Error = fmt.Sprintf("%v", meta.Error())

		if cr.Spec.Type == defs.IncrementalBackup && meta.Error().Error() == "define source backup: not found" {
			status.Error = "incremental base backup not found"
		}
	case defs.StatusDone:
		status.Size = storage.PrettySize(meta.Size)
		status.State = api.BackupStateReady
		status.CompletedAt = &metav1.Time{
			Time: time.Unix(meta.LastTransitionTS, 0),
		}
		status.LastWriteAt = &metav1.Time{
			Time: time.Unix(int64(meta.LastWriteTS.T), 0),
		}
	case defs.StatusStarting:
		passed := time.Now().UTC().Sub(time.Unix(meta.StartTS, 0))

		timeoutSeconds := defaultPBMStartingDeadline
		if s := cluster.Spec.Backup.StartingDeadlineSeconds; s != nil && *s > 0 {
			timeoutSeconds = *s
		}
		if passed >= time.Duration(timeoutSeconds)*time.Second {
			if cr.Status.State == api.BackupStateCanceling {
				hasLock, err := b.pbm.HasBackupLock(ctx, meta.OPID)
				if err != nil {
					return status, errors.Wrap(err, "check starting backup locks")
				}
				if hasLock {
					break
				}
			}
			status.State = api.BackupStateError
			status.Error = pbmStartingDeadlineErrMsg
			break
		}
		if cr.Status.State == api.BackupStateCanceling {
			break
		}

		status.State = api.BackupStateRequested
	default:
		if cr.Status.State != api.BackupStateCanceling {
			status.State = api.BackupStateRunning
		}
	}

	if status.State != api.BackupStateCanceling {
		status.LastTransition = &metav1.Time{Time: time.Unix(meta.LastTransitionTS, 0)}
	}
	status.Type = cr.Spec.Type

	node, err := b.pbm.Node(ctx)
	if err != nil {
		return status, nil
	}
	status.PBMPod = node

	meta, err = b.pbm.GetBackupMeta(ctx, cr.Status.PBMname)
	if err != nil || meta == nil || meta.Replsets == nil {
		return status, nil
	}

	status.PBMPods = backupPods(meta.Replsets)

	return status, nil
}

func backupPods(replsets []pbmBackup.BackupReplset) map[string]string {
	pods := make(map[string]string)
	for _, rs := range replsets {
		pods[rs.Name] = rs.Node
	}
	return pods
}

package perconaservermongodbrestore

import (
	"context"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"

	volumesnapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/percona/percona-backup-mongodb/pbm/defs"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/k8s"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
)

var (
	errWaitingPBM        = errors.New("waiting for pbm-agent")
	errWaitingPBMVersion = errors.New("waiting for pbm-agent version")
)

func (r *ReconcilePerconaServerMongoDBRestore) validate(ctx context.Context, cr *psmdbv1.PerconaServerMongoDBRestore, cluster *psmdbv1.PerconaServerMongoDB) error {
	if cluster.Spec.Unmanaged {
		return errors.New("cluster is unmanaged")
	}

	bcp, err := r.getBackup(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get backup")
	}

	if bcp.Spec.Type == defs.ExternalBackup {
		if err := r.validateExternalBackup(ctx, cluster, bcp); err != nil {
			return errors.Wrap(err, "validate external backup")
		}
		return nil
	}

	if bcp.Status.Type != defs.LogicalBackup && cr.Spec.Selective != nil {
		return errors.New("`.spec.selective` field is supported only for logical backups")
	}

	storage, err := r.getStorage(cr, cluster, bcp.Spec.StorageName)
	if err != nil {
		return errors.Wrap(err, "get storage")
	}

	if bcp.PBMBackupType() == defs.LogicalBackup && cluster.Spec.Backup.Enabled && cluster.Status.BackupVersion == "" {
		return errWaitingPBMVersion
	}

	pbmc, err := r.newPBMFunc(ctx, r.client, cluster)
	if err != nil {
		return errWaitingPBM
	}
	defer pbmc.Close(ctx)

	cfg, err := backup.GetPBMConfig(ctx, r.client, cluster, storage)
	if err != nil {
		return errors.Wrap(err, "get pbm config")
	}

	// The operator pod does not have the custom CA mounted, so it cannot verify
	// TLS when connecting to MinIO directly. Use InsecureSkipTLSVerify for this
	// validation step only. The actual TLS verification is handled by pbm-agent,
	// which has the CA bundle mounted via SSL_CERT_FILE.
	if storage.Type == psmdbv1.BackupStorageMinio && storage.Minio.CABundle != nil && cfg.Storage.Minio != nil {
		cfg.Storage.Minio.InsecureSkipTLSVerify = true
	}

	if err := pbmc.ValidateBackup(ctx, &cfg, bcp); err != nil {
		return errors.Wrap(err, "failed to validate backup")
	}

	pitr := cr.Spec.PITR
	if pitr == nil {
		return nil
	}

	switch {
	case pitr.Type == psmdbv1.PITRestoreTypeDate && pitr.Date != nil:
		if bcp.Status.LastWriteAt != nil {
			if pitr.Date.Equal(bcp.Status.LastWriteAt) {
				return errors.New("backup's last write is equal to target time")
			}
			if pitr.Date.Before(bcp.Status.LastWriteAt) {
				return errors.New("backup's last write is later than target time")
			}
		}

		ts := pitr.Date.Unix()
		if _, err := pbmc.GetPITRChunkContains(ctx, ts, cr.Spec.RSMap); err != nil {
			return err
		}
	case pitr.Type == psmdbv1.PITRestoreTypeLatest:
		_, err := pbmc.GetLatestTimelinePITR(ctx, cr.Spec.RSMap)
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDBRestore) validateExternalBackup(
	ctx context.Context,
	cluster *psmdbv1.PerconaServerMongoDB,
	bcp *psmdbv1.PerconaServerMongoDBBackup,
) error {
	if bcp.Spec.Type != defs.ExternalBackup {
		return nil
	}

	// Snapshot restores scale down, swap PVCs and scale up only the legacy
	// mongod/nonVoting/hidden/arbiter statefulsets. Instance groups would be
	// silently left out, so reject them until snapshots.go is group-aware.
	for _, rs := range cluster.GetAllReplsets() {
		if rs.InstanceMode() {
			return errors.Errorf("restoring from volume snapshots is not supported for replset %s: it uses instances", rs.Name)
		}
	}

	if len(bcp.Status.Snapshots) > 0 {
		for _, rs := range cluster.GetAllReplsets() {
			if bcp.Status.Snapshots.GetSnapshotInfo(rs.MongoReplsetName()) == nil {
				return errors.Errorf("no snapshot info found for replset %s", rs.Name)
			}
		}
		if err := r.validateSnapshotExistence(ctx, bcp); err != nil {
			return errors.Wrap(err, "validate snapshot existence")
		}
		if err := r.validateJournalStorage(ctx, cluster, bcp); err != nil {
			return errors.Wrap(err, "validate journal storage")
		}
	}

	return nil
}

// validateJournalStorage rejects a journal snapshot that the target has no journal volume for.
// Failing later would be past the point where PBM has already wiped the data directories.
func (r *ReconcilePerconaServerMongoDBRestore) validateJournalStorage(
	ctx context.Context,
	cluster *psmdbv1.PerconaServerMongoDB,
	bcp *psmdbv1.PerconaServerMongoDBBackup,
) error {
	for _, rs := range cluster.GetAllReplsets() {
		info := bcp.Status.Snapshots.GetSnapshotInfo(rs.MongoReplsetName())
		if info == nil || info.JournalSnapshotName == "" {
			continue
		}
		statefulsets := []string{naming.MongodStatefulSetName(cluster, rs)}
		if rs.NonVoting.Enabled {
			statefulsets = append(statefulsets, naming.NonVotingStatefulSetName(cluster, rs))
		}
		if rs.Hidden.Enabled {
			statefulsets = append(statefulsets, naming.HiddenStatefulSetName(cluster, rs))
		}
		for _, name := range statefulsets {
			sfs := &appsv1.StatefulSet{}
			if err := r.client.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, sfs); err != nil {
				return errors.Wrapf(err, "get statefulset %s", name)
			}
			if !k8s.HasVolumeClaimTemplate(sfs, config.MongodJournalVolClaimName) {
				return errors.Errorf("backup has a journal snapshot for replset %s but statefulset %s has no journalStorage", rs.Name, name)
			}
		}
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDBRestore) validateSnapshotExistence(
	ctx context.Context,
	bcp *psmdbv1.PerconaServerMongoDBBackup,
) error {
	for _, info := range bcp.Status.Snapshots {
		for _, name := range info.Names() {
			volumeSnapshot := &volumesnapshotv1.VolumeSnapshot{}
			if err := r.client.Get(ctx, types.NamespacedName{
				Namespace: bcp.Namespace,
				Name:      name,
			}, volumeSnapshot); err != nil {
				return errors.Wrapf(err, "get volume snapshot %s", name)
			}
		}
	}
	return nil
}

package perconaservermongodbrestore

import (
	"context"
	"sync"
	"testing"
	"time"

	volumesnapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/percona/percona-backup-mongodb/pbm/defs"
	pbmVersion "github.com/percona/percona-backup-mongodb/pbm/version"

	fakeClientcmd "github.com/percona/percona-server-mongodb-operator/clientcmd/fake"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	fakeBackup "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup/fake"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
)

func TestValidate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	ns := "validate"
	clusterName := ns + "-cr"
	restoreName := ns + "-restore"
	backupName := ns + "-backup"
	secretName := ns + "-secret"
	secret := corev1.Secret{
		Name:      secretName,
		Namespace: ns,
		Data:      map[string][]byte{},
	}

	storageName := ns + "-stg"

	cluster := readDefaultCluster(t, clusterName, ns)
	cluster.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
		storageName: {
			Type: psmdbv1.BackupStorageS3,
			S3: psmdbv1.BackupStorageS3Spec{
				Bucket:            "some-bucket",
				Prefix:            "some-prefix",
				Region:            "some-region",
				EndpointURL:       "some-endpoint",
				CredentialsSecret: secretName,
			},
		},
	}
	cluster.Status.BackupVersion = pbmVersion.Current().Version
	bcp := readDefaultBackup(t, backupName, ns)
	bcp.Status.State = psmdbv1.BackupStateReady
	bcp.Spec.ClusterName = clusterName
	bcp.Spec.StorageName = storageName
	cr := readDefaultRestore(t, restoreName, ns)
	cr.Spec.BackupName = backupName

	tests := []struct {
		name    string
		cr      *psmdbv1.PerconaServerMongoDBRestore
		cluster *psmdbv1.PerconaServerMongoDB
		obj     []client.Object

		expectedErr string
	}{
		{
			"s3 success",
			cr.DeepCopy(),
			cluster.DeepCopy(),
			[]client.Object{bcp.DeepCopy(), secret.DeepCopy()},
			"",
		},
		{
			"azure success",
			cr.DeepCopy(),
			updateObj(t, cluster.DeepCopy(), func(cluster *psmdbv1.PerconaServerMongoDB) {
				cluster.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
					storageName: {
						Type: psmdbv1.BackupStorageAzure,
						Azure: psmdbv1.BackupStorageAzureSpec{
							Container:         "some-container",
							Prefix:            "some-prefix",
							CredentialsSecret: secretName,
							EndpointURL:       "some-endpoint",
						},
					},
				}
			}),
			[]client.Object{bcp.DeepCopy(), secret.DeepCopy()},
			"",
		},
		{
			"unmanaged cluster",
			cr.DeepCopy(),
			updateObj(t, cluster.DeepCopy(), func(cluster *psmdbv1.PerconaServerMongoDB) {
				cluster.Spec.Unmanaged = true
			}),
			[]client.Object{bcp.DeepCopy(), secret.DeepCopy()},
			"cluster is unmanaged",
		},
		{
			"s3 no secret",
			cr.DeepCopy(),
			cluster.DeepCopy(),
			[]client.Object{bcp.DeepCopy()},
			"get pbm config: get storage config: get s3 config: get s3 credentials secret: secrets \"validate-secret\" not found",
		},
		{
			"azure no secret",
			cr.DeepCopy(),
			updateObj(t, cluster.DeepCopy(), func(cluster *psmdbv1.PerconaServerMongoDB) {
				cluster.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
					storageName: {
						Type: psmdbv1.BackupStorageAzure,
						Azure: psmdbv1.BackupStorageAzureSpec{
							Container:         "some-container",
							Prefix:            "some-prefix",
							CredentialsSecret: secretName,
							EndpointURL:       "some-endpoint",
						},
					},
				}
			}),
			[]client.Object{bcp.DeepCopy()},
			"get pbm config: get storage config: get azure config: get azure credentials secret: secrets \"validate-secret\" not found",
		},
		{
			"no backup",
			cr.DeepCopy(),
			cluster.DeepCopy(),
			[]client.Object{secret.DeepCopy()},
			"get backup: perconaservermongodbbackups.psmdb.percona.com \"validate-backup\" not found",
		},
		{
			"no storage",
			cr.DeepCopy(),
			updateObj(t, cluster.DeepCopy(), func(cluster *psmdbv1.PerconaServerMongoDB) {
				cluster.Spec.Backup.Storages = nil
			}),
			[]client.Object{bcp.DeepCopy(), secret.DeepCopy()},
			"get storage: unable to get storage 'validate-stg'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := []client.Object{tt.cr, tt.cluster}
			obj = append(obj, tt.obj...)
			r := fakeReconciler(obj...)
			err := r.validate(ctx, tt.cr, tt.cluster)
			if err != nil && err.Error() != tt.expectedErr || err == nil && tt.expectedErr != "" {
				t.Fatal("Unexpected err: ", err, "; expected: ", tt.expectedErr)
			}
		})
	}
}

func TestGetStorageFromBackupSource(t *testing.T) {
	t.Parallel()

	ns := "get-storage"
	clusterName := ns + "-cr"
	restoreName := ns + "-restore"

	cluster := readDefaultCluster(t, clusterName, ns)
	r := fakeReconciler()

	tests := []struct {
		name         string
		backupSource *psmdbv1.PerconaServerMongoDBBackupStatus
		expectedType psmdbv1.BackupStorageType
		assert       func(t *testing.T, stg psmdbv1.BackupStorageSpec)
	}{
		{
			name: "oci",
			backupSource: &psmdbv1.PerconaServerMongoDBBackupStatus{
				OCI: &psmdbv1.BackupStorageOCISpec{
					Region: "some-region",
					Bucket: "some-bucket",
					Prefix: "some-prefix",
				},
			},
			expectedType: psmdbv1.BackupStorageOCI,
			assert: func(t *testing.T, stg psmdbv1.BackupStorageSpec) {
				assert.Equal(t, "some-region", stg.OCI.Region)
				assert.Equal(t, "some-bucket", stg.OCI.Bucket)
				assert.Equal(t, "some-prefix", stg.OCI.Prefix)
			},
		},
		{
			name: "s3",
			backupSource: &psmdbv1.PerconaServerMongoDBBackupStatus{
				S3: &psmdbv1.BackupStorageS3Spec{Bucket: "some-bucket"},
			},
			expectedType: psmdbv1.BackupStorageS3,
			assert: func(t *testing.T, stg psmdbv1.BackupStorageSpec) {
				assert.Equal(t, "some-bucket", stg.S3.Bucket)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := &psmdbv1.PerconaServerMongoDBRestore{
				Name: restoreName, Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBRestoreSpec{
					ClusterName:  clusterName,
					BackupSource: tt.backupSource,
				},
			}

			stg, err := r.getStorage(cr, cluster, "")
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedType, stg.Type)
			tt.assert(t, stg)
		})
	}
}

func TestValidatePiTR(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	ns := "validate-pitr"
	clusterName := ns + "-cr"
	restoreName := ns + "-restore"
	backupName := ns + "-backup"
	secretName := ns + "-secret"
	secret := corev1.Secret{
		Name:      secretName,
		Namespace: ns,
		Data:      map[string][]byte{},
	}

	storageName := ns + "-stg"

	cluster := readDefaultCluster(t, clusterName, ns)
	cluster.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{
		storageName: {
			Type: psmdbv1.BackupStorageS3,
			S3: psmdbv1.BackupStorageS3Spec{
				Bucket:            "some-bucket",
				Prefix:            "some-prefix",
				Region:            "some-region",
				EndpointURL:       "some-endpoint",
				CredentialsSecret: secretName,
			},
		},
	}
	cluster.Status.BackupVersion = pbmVersion.Current().Version

	tests := []struct {
		name        string
		backup      *psmdbv1.PerconaServerMongoDBBackup
		restore     *psmdbv1.PerconaServerMongoDBRestore
		expectedErr string
	}{
		{
			"logical: pitr target time is equal to backup's last write",
			&psmdbv1.PerconaServerMongoDBBackup{
				Name:      backupName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBBackupSpec{
					Type:        defs.LogicalBackup,
					ClusterName: clusterName,
					StorageName: storageName,
				},
				Status: psmdbv1.PerconaServerMongoDBBackupStatus{
					State: psmdbv1.BackupStateReady,
					Type:  defs.LogicalBackup,
					LastWriteAt: &metav1.Time{
						Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:57Z"),
					},
				},
			},
			&psmdbv1.PerconaServerMongoDBRestore{
				Name:      restoreName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBRestoreSpec{
					BackupName:  backupName,
					ClusterName: clusterName,
					PITR: &psmdbv1.PITRestoreSpec{
						Type: psmdbv1.PITRestoreTypeDate,
						Date: &psmdbv1.PITRestoreDate{
							Time: metav1.Time{
								Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:57Z"),
							},
						},
					},
				},
			},
			"backup's last write is equal to target time",
		},
		{
			"physical: pitr target time is equal to backup's last write",
			&psmdbv1.PerconaServerMongoDBBackup{
				Name:      backupName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBBackupSpec{
					Type:        defs.PhysicalBackup,
					ClusterName: clusterName,
					StorageName: storageName,
				},
				Status: psmdbv1.PerconaServerMongoDBBackupStatus{
					State: psmdbv1.BackupStateReady,
					Type:  defs.PhysicalBackup,
					LastWriteAt: &metav1.Time{
						Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:57Z"),
					},
				},
			},
			&psmdbv1.PerconaServerMongoDBRestore{
				Name:      restoreName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBRestoreSpec{
					BackupName:  backupName,
					ClusterName: clusterName,
					PITR: &psmdbv1.PITRestoreSpec{
						Type: psmdbv1.PITRestoreTypeDate,
						Date: &psmdbv1.PITRestoreDate{
							Time: metav1.Time{
								Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:57Z"),
							},
						},
					},
				},
			},
			"backup's last write is equal to target time",
		},
		{
			"logical: pitr target time is later than backup's last write",
			&psmdbv1.PerconaServerMongoDBBackup{
				Name:      backupName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBBackupSpec{
					Type:        defs.LogicalBackup,
					ClusterName: clusterName,
					StorageName: storageName,
				},
				Status: psmdbv1.PerconaServerMongoDBBackupStatus{
					State: psmdbv1.BackupStateReady,
					Type:  defs.LogicalBackup,
					LastWriteAt: &metav1.Time{
						Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:58Z"),
					},
				},
			},
			&psmdbv1.PerconaServerMongoDBRestore{
				Name:      restoreName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBRestoreSpec{
					BackupName:  backupName,
					ClusterName: clusterName,
					PITR: &psmdbv1.PITRestoreSpec{
						Type: psmdbv1.PITRestoreTypeDate,
						Date: &psmdbv1.PITRestoreDate{
							Time: metav1.Time{
								Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:57Z"),
							},
						},
					},
				},
			},
			"backup's last write is later than target time",
		},
		{
			"physical: pitr target time is later than backup's last write",
			&psmdbv1.PerconaServerMongoDBBackup{
				Name:      backupName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBBackupSpec{
					Type:        defs.PhysicalBackup,
					ClusterName: clusterName,
					StorageName: storageName,
				},
				Status: psmdbv1.PerconaServerMongoDBBackupStatus{
					State: psmdbv1.BackupStateReady,
					Type:  defs.PhysicalBackup,
					LastWriteAt: &metav1.Time{
						Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:58Z"),
					},
				},
			},
			&psmdbv1.PerconaServerMongoDBRestore{
				Name:      restoreName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBRestoreSpec{
					BackupName:  backupName,
					ClusterName: clusterName,
					PITR: &psmdbv1.PITRestoreSpec{
						Type: psmdbv1.PITRestoreTypeDate,
						Date: &psmdbv1.PITRestoreDate{
							Time: metav1.Time{
								Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:57Z"),
							},
						},
					},
				},
			},
			"backup's last write is later than target time",
		},
		{
			"logical: pitr target time is valid",
			&psmdbv1.PerconaServerMongoDBBackup{
				Name:      backupName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBBackupSpec{
					Type:        defs.LogicalBackup,
					ClusterName: clusterName,
					StorageName: storageName,
				},
				Status: psmdbv1.PerconaServerMongoDBBackupStatus{
					State: psmdbv1.BackupStateReady,
					Type:  defs.LogicalBackup,
					LastWriteAt: &metav1.Time{
						Time: mustParseTime(time.RFC3339, "2010-02-04T21:00:57Z"),
					},
				},
			},
			&psmdbv1.PerconaServerMongoDBRestore{
				Name:      restoreName,
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBRestoreSpec{
					BackupName:  backupName,
					ClusterName: clusterName,
					PITR: &psmdbv1.PITRestoreSpec{
						Type: psmdbv1.PITRestoreTypeDate,
						Date: &psmdbv1.PITRestoreDate{
							Time: metav1.Time{
								Time: mustParseTime(time.RFC3339, "2010-02-05T12:10:58Z"),
							},
						},
					},
				},
			},
			"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runtimeObjs := []client.Object{&secret, tt.restore, cluster, tt.backup}
			r := fakeReconciler(runtimeObjs...)
			err := r.validate(ctx, tt.restore, cluster)
			if tt.expectedErr != "" {
				assert.EqualError(t, err, tt.expectedErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func mustParseTime(layout string, value string) time.Time {
	time, err := time.Parse(layout, value)
	if err != nil {
		panic(err)
	}
	return time
}

var testScheme = sync.OnceValue(func() *runtime.Scheme {
	s := runtime.NewScheme()

	if err := scheme.AddToScheme(s); err != nil {
		panic(err)
	}

	s.AddKnownTypes(psmdbv1.SchemeGroupVersion,
		new(psmdbv1.PerconaServerMongoDB),
		new(psmdbv1.PerconaServerMongoDBBackup),
		new(psmdbv1.PerconaServerMongoDBBackupList),
		new(psmdbv1.PerconaServerMongoDBRestore),
		new(psmdbv1.PerconaServerMongoDBRestoreList),
	)

	metav1.AddToGroupVersion(s, psmdbv1.SchemeGroupVersion)

	return s
})

func fakeReconciler(objs ...client.Object) *ReconcilePerconaServerMongoDBRestore {
	s := testScheme()

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(objs...).Build()

	return &ReconcilePerconaServerMongoDBRestore{
		client:     cl,
		scheme:     s,
		newPBMFunc: fakeBackup.NewPBM,
		clientcmd:  fakeClientcmd.New(),
	}
}

func TestValidateExternalBackupRejectsInstances(t *testing.T) {
	t.Parallel()

	r := &ReconcilePerconaServerMongoDBRestore{}
	bcp := &psmdbv1.PerconaServerMongoDBBackup{
		Spec: psmdbv1.PerconaServerMongoDBBackupSpec{Type: defs.ExternalBackup},
	}

	t.Run("instances", func(t *testing.T) {
		t.Parallel()

		cluster := &psmdbv1.PerconaServerMongoDB{
			Spec: psmdbv1.PerconaServerMongoDBSpec{
				Replsets: []*psmdbv1.ReplsetSpec{{
					Name:      "rs0",
					Instances: []psmdbv1.InstanceSpec{{Name: psmdbv1.ReservedGroupMongod, Replicas: 3}},
				}},
			},
		}

		err := r.validateExternalBackup(t.Context(), cluster, bcp)
		assert.EqualError(t, err, "restoring from volume snapshots is not supported for replset rs0: it uses instances")
	})

	t.Run("legacy", func(t *testing.T) {
		t.Parallel()

		cluster := &psmdbv1.PerconaServerMongoDB{
			Spec: psmdbv1.PerconaServerMongoDBSpec{
				Replsets: []*psmdbv1.ReplsetSpec{{Name: "rs0"}},
			},
		}

		assert.NoError(t, r.validateExternalBackup(t.Context(), cluster, bcp))
	})
}

func TestValidateJournalStorage(t *testing.T) {
	t.Parallel()

	const ns = "default"
	cluster := &psmdbv1.PerconaServerMongoDB{
		Name:      "my-cluster",
		Namespace: ns,
		Spec: psmdbv1.PerconaServerMongoDBSpec{
			Replsets: []*psmdbv1.ReplsetSpec{{
				Name:   "rs0",
				Size:   new(int32(1)),
				Hidden: psmdbv1.HiddenSpec{Enabled: true, Size: 1},
			}},
		},
	}
	rs := cluster.Spec.Replsets[0]

	sts := func(name string, journal bool) *appsv1.StatefulSet {
		sfs := &appsv1.StatefulSet{Name: name, Namespace: ns}
		sfs.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{Name: config.MongodDataVolClaimName}}
		if journal {
			sfs.Spec.VolumeClaimTemplates = append(sfs.Spec.VolumeClaimTemplates, corev1.PersistentVolumeClaim{Name: config.MongodJournalVolClaimName})
		}
		return sfs
	}
	mongod := naming.MongodStatefulSetName(cluster, rs)
	hidden := naming.HiddenStatefulSetName(cluster, rs)

	tests := map[string]struct {
		journalSnapshot string
		mongodJournal   bool
		hiddenJournal   bool
		wantErr         string
	}{
		"journal snapshot with journal storage everywhere": {
			journalSnapshot: "journal-rs0",
			mongodJournal:   true,
			hiddenJournal:   true,
		},
		"journal snapshot without journal storage": {
			journalSnapshot: "journal-rs0",
			wantErr:         "backup has a journal snapshot for replset rs0 but statefulset " + mongod + " has no journalStorage",
		},
		"journal snapshot with hidden lacking journal storage": {
			journalSnapshot: "journal-rs0",
			mongodJournal:   true,
			wantErr:         "backup has a journal snapshot for replset rs0 but statefulset " + hidden + " has no journalStorage",
		},
		"no journal snapshot needs no journal storage": {},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			bcp := &psmdbv1.PerconaServerMongoDBBackup{
				Name:      "my-backup",
				Namespace: ns,
				Status: psmdbv1.PerconaServerMongoDBBackupStatus{
					Snapshots: psmdbv1.SnapshotInfos{
						{ReplsetName: "rs0", SnapshotName: "snapshot-rs0", JournalSnapshotName: tt.journalSnapshot},
					},
				},
			}
			r := fakeReconciler(cluster, bcp, sts(mongod, tt.mongodJournal), sts(hidden, tt.hiddenJournal))

			err := r.validateJournalStorage(t.Context(), cluster, bcp)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateSnapshotExistence(t *testing.T) {
	t.Parallel()

	const ns = "default"
	s := runtime.NewScheme()
	require.NoError(t, volumesnapshotv1.AddToScheme(s))
	snapshot := func(name string) client.Object {
		return &volumesnapshotv1.VolumeSnapshot{Name: name, Namespace: ns}
	}

	tests := map[string]struct {
		info     psmdbv1.SnapshotInfo
		existing []client.Object
		wantErr  string
	}{
		"data snapshot only": {
			info:     psmdbv1.SnapshotInfo{ReplsetName: "rs0", SnapshotName: "data-rs0"},
			existing: []client.Object{snapshot("data-rs0")},
		},
		"data and journal snapshots": {
			info:     psmdbv1.SnapshotInfo{ReplsetName: "rs0", SnapshotName: "data-rs0", JournalSnapshotName: "journal-rs0"},
			existing: []client.Object{snapshot("data-rs0"), snapshot("journal-rs0")},
		},
		"missing journal snapshot": {
			info:     psmdbv1.SnapshotInfo{ReplsetName: "rs0", SnapshotName: "data-rs0", JournalSnapshotName: "journal-rs0"},
			existing: []client.Object{snapshot("data-rs0")},
			wantErr:  "get volume snapshot journal-rs0",
		},
		"missing data snapshot": {
			info:     psmdbv1.SnapshotInfo{ReplsetName: "rs0", SnapshotName: "data-rs0", JournalSnapshotName: "journal-rs0"},
			existing: []client.Object{snapshot("journal-rs0")},
			wantErr:  "get volume snapshot data-rs0",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := &ReconcilePerconaServerMongoDBRestore{
				client: fake.NewClientBuilder().WithScheme(s).WithObjects(tt.existing...).Build(),
			}
			bcp := &psmdbv1.PerconaServerMongoDBBackup{
				Name:      "my-backup",
				Namespace: ns,
				Status:    psmdbv1.PerconaServerMongoDBBackupStatus{Snapshots: psmdbv1.SnapshotInfos{tt.info}},
			}

			err := r.validateSnapshotExistence(t.Context(), bcp)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

package perconaservermongodb

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/percona/percona-backup-mongodb/pbm/config"
	"github.com/percona/percona-backup-mongodb/pbm/storage"
	"github.com/percona/percona-backup-mongodb/pbm/storage/azure"
	"github.com/percona/percona-backup-mongodb/pbm/storage/fs"
	"github.com/percona/percona-backup-mongodb/pbm/storage/gcs"
	"github.com/percona/percona-backup-mongodb/pbm/storage/mio"
	"github.com/percona/percona-backup-mongodb/pbm/storage/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestIsResyncNeeded(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		currentCfg *config.Config
		newCfg     *config.Config
		expected   bool
		skip       bool
	}{
		{
			name: "storage type changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Azure,
					Azure: &azure.Config{
						Account:     "operator-account",
						Container:   "operator-testing",
						EndpointURL: "https://accountName.blob.core.windows.net",
					},
				},
			},
			expected: true,
		},
		{
			name: "s3: bucket changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket: "operator-testing-1",
						Region: "us-east-1",
					},
				},
			},
			expected: true,
		},
		{
			name: "s3: region changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-2",
					},
				},
			},
			expected: true,
		},
		{
			name: "s3: endpointUrl changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket:      "operator-testing",
						Region:      "us-east-1",
						EndpointURL: "https://s3.us-east-1.amazonaws.com",
					},
				},
			},
			expected: true,
			skip:     true, // TODO: remove this when we have PBM 2.13.0
		},
		{
			name: "s3: prefix changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket:      "operator-testing",
						Region:      "us-east-1",
						EndpointURL: "https://s3.amazonaws.com",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket:      "operator-testing",
						Region:      "us-east-1",
						EndpointURL: "https://s3.amazonaws.com",
						Prefix:      "prefix",
					},
				},
			},
			expected: true,
		},
		{
			name: "s3: maxUploadParts changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket:      "operator-testing",
						Region:      "us-east-1",
						EndpointURL: "https://s3.amazonaws.com",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.S3,
					S3: &s3.Config{
						Bucket:         "operator-testing",
						Region:         "us-east-1",
						EndpointURL:    "https://s3.amazonaws.com",
						MaxUploadParts: 2000,
					},
				},
			},
			expected: false,
		},
		{
			name: "gcs: bucket changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.GCS,
					GCS: &gcs.Config{
						Bucket: "operator-testing-1",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.GCS,
					GCS: &gcs.Config{
						Bucket: "operator-testing-2",
					},
				},
			},
			expected: true,
		},
		{
			name: "gcs: prefix changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.GCS,
					GCS: &gcs.Config{
						Bucket: "operator-testing",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.GCS,
					GCS: &gcs.Config{
						Bucket: "operator-testing",
						Prefix: "prefix",
					},
				},
			},
			expected: true,
		},
		{
			name: "azure: endpointUrl changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Azure,
					Azure: &azure.Config{
						Account:     "operator-account",
						Container:   "operator-testing",
						EndpointURL: "https://accountName.blob.core.windows.net",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Azure,
					Azure: &azure.Config{
						Account:     "operator-account",
						Container:   "operator-testing",
						EndpointURL: "https://accountName-1.blob.core.windows.net",
					},
				},
			},
			expected: true,
			skip:     true, // TODO: remove this when we have PBM 2.13.0
		},
		{
			name: "azure: container changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Azure,
					Azure: &azure.Config{
						Account:     "operator-account",
						Container:   "operator-testing",
						EndpointURL: "https://accountName.blob.core.windows.net",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Azure,
					Azure: &azure.Config{
						Account:     "operator-account",
						Container:   "operator-testing-1",
						EndpointURL: "https://accountName.blob.core.windows.net",
					},
				},
			},
			expected: true,
		},
		{
			name: "azure: account changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Azure,
					Azure: &azure.Config{
						Account:     "operator-account",
						Container:   "operator-testing",
						EndpointURL: "https://accountName.blob.core.windows.net",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Azure,
					Azure: &azure.Config{
						Account:     "operator-account-1",
						Container:   "operator-testing",
						EndpointURL: "https://accountName.blob.core.windows.net",
					},
				},
			},
			expected: true,
		},
		{
			name: "fs: path changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Filesystem,
					Filesystem: &fs.Config{
						Path: "/mnt/backups",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Filesystem,
					Filesystem: &fs.Config{
						Path: "/mnt/backups-1",
					},
				},
			},
			expected: true,
		},
		{
			name: "minio: bucket changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Endpoint: "operator-testing.com",
						Bucket:   "operator-testing",
						Region:   "us-east-1",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Endpoint: "operator-testing.com",
						Bucket:   "operator-testing-1",
						Region:   "us-east-1",
					},
				},
			},
			expected: true,
		},
		{
			name: "minio: region changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Bucket: "operator-testing",
						Region: "us-east-2",
					},
				},
			},
			expected: true,
		},
		{
			name: "minio: endpoint changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Bucket:   "operator-testing",
						Region:   "us-east-1",
						Endpoint: "operator-testing.com",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Bucket:   "operator-testing",
						Region:   "us-east-1",
						Endpoint: "operator-testing-1.com",
					},
				},
			},
			expected: true,
		},
		{
			name: "minio: prefix changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Bucket:   "operator-testing",
						Region:   "us-east-1",
						Endpoint: "operator-testing.com",
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Bucket:   "operator-testing",
						Region:   "us-east-1",
						Endpoint: "operator-testing.com",
						Prefix:   "prefix",
					},
				},
			},
			expected: true,
		},
		{
			name: "minio: nothing changed",
			currentCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Bucket:                "operator-testing",
						Region:                "us-east-1",
						Endpoint:              "operator-testing.com",
						Secure:                true,
						InsecureSkipTLSVerify: false,
					},
				},
			},
			newCfg: &config.Config{
				Storage: config.StorageConf{
					Type: storage.Minio,
					Minio: &mio.Config{
						Bucket:                "operator-testing",
						Region:                "us-east-1",
						Endpoint:              "operator-testing.com",
						Secure:                true,
						InsecureSkipTLSVerify: false,
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skip {
				t.Skipf("skipping test %s", tt.name)
			}
			if got := isResyncNeeded(tt.currentCfg, tt.newCfg); got != tt.expected {
				t.Errorf("%s: got %v, want %v", tt.name, got, tt.expected)
			}
		})
	}
}

func TestHashPBMConfiguration(t *testing.T) {
	t.Parallel()

	t.Run("updating credentials changes hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: version.Version()}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket:      "operator-testing",
						Region:      "us-east-1",
						EndpointURL: "https://s3.amazonaws.com",
						Prefix:      "prefix",
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[0].Storage.S3.Credentials = s3.Credentials{
			AccessKeyID:     "some-access-key",
			SecretAccessKey: "some-secret-key",
		}
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.NotEqual(t, hash1, hash2)
	})
	t.Run("rotating non-empty credentials changes hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: version.Version()}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket:      "operator-testing",
						Region:      "us-east-1",
						EndpointURL: "https://s3.amazonaws.com",
						Prefix:      "prefix",
						Credentials: s3.Credentials{
							AccessKeyID:     "OLD_KEY",
							SecretAccessKey: "OLD_SECRET",
						},
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[0].Storage.S3.Credentials = s3.Credentials{
			AccessKeyID:     "NEW_KEY",
			SecretAccessKey: "NEW_SECRET",
		}
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.NotEqual(t, hash1, hash2)
	})
	t.Run("rotating profile credentials changes hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: version.Version()}}
		cfg := []config.Config{
			{
				Name: "main",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket: "main-bucket",
						Credentials: s3.Credentials{
							AccessKeyID:     "MAIN_KEY",
							SecretAccessKey: "MAIN_SECRET",
						},
					},
				},
			},
			{
				Name:      "profile-a",
				IsProfile: true,
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket: "profile-bucket",
						Credentials: s3.Credentials{
							AccessKeyID:     "OLD_PROFILE_KEY",
							SecretAccessKey: "OLD_PROFILE_SECRET",
						},
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[1].Storage.S3.Credentials = s3.Credentials{
			AccessKeyID:     "NEW_PROFILE_KEY",
			SecretAccessKey: "NEW_PROFILE_SECRET",
		}
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.NotEqual(t, hash1, hash2)
	})
	t.Run("identical config produces identical hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: version.Version()}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket:      "operator-testing",
						Region:      "us-east-1",
						EndpointURL: "https://s3.amazonaws.com",
						Credentials: s3.Credentials{
							AccessKeyID:     "KEY",
							SecretAccessKey: "SECRET",
						},
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.Equal(t, hash1, hash2)
	})
	t.Run("non-credential change changes hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: version.Version()}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[0].Storage.S3.Bucket = "operator-testing-2"
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.NotEqual(t, hash1, hash2)
	})
	t.Run("yaml path (1.22.0): credential rotation does not change hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: "1.22.0"}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
						Credentials: s3.Credentials{
							AccessKeyID:     "OLD_KEY",
							SecretAccessKey: "OLD_SECRET",
						},
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[0].Storage.S3.Credentials = s3.Credentials{
			AccessKeyID:     "NEW_KEY",
			SecretAccessKey: "NEW_SECRET",
		}
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.Equal(t, hash1, hash2)
	})
	t.Run("yaml path (1.22.0): non-credential change changes hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: "1.22.0"}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[0].Storage.S3.Bucket = "operator-testing-2"
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.NotEqual(t, hash1, hash2)
	})
	t.Run("json path (1.21.0): credential rotation does not change hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: "1.21.0"}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
						Credentials: s3.Credentials{
							AccessKeyID:     "OLD_KEY",
							SecretAccessKey: "OLD_SECRET",
						},
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[0].Storage.S3.Credentials = s3.Credentials{
			AccessKeyID:     "NEW_KEY",
			SecretAccessKey: "NEW_SECRET",
		}
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.Equal(t, hash1, hash2)
	})
	t.Run("json path (1.21.0): non-credential change changes hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: "1.21.0"}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[0].Storage.S3.Bucket = "operator-testing-2"
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.NotEqual(t, hash1, hash2)
	})
	t.Run("map fields produce a deterministic hash across repeated calls", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: version.Version()}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{
						Bucket: "operator-testing",
						Region: "us-east-1",
						EndpointURLMap: map[string]string{
							"rs0-0": "https://endpoint-0.example.com",
							"rs0-1": "https://endpoint-1.example.com",
							"rs0-2": "https://endpoint-2.example.com",
							"rs0-3": "https://endpoint-3.example.com",
							"rs0-4": "https://endpoint-4.example.com",
						},
						Credentials: s3.Credentials{
							AccessKeyID:     "KEY",
							SecretAccessKey: "SECRET",
						},
					},
				},
				Backup: &config.BackupConf{
					Priority: config.Priority{
						"host-a": 1.0,
						"host-b": 2.0,
						"host-c": 3.0,
						"host-d": 4.0,
						"host-e": 5.0,
					},
				},
				Restore: &config.RestoreConf{
					MongodLocationMap: map[string]string{
						"rs0-0": "/usr/bin/mongod-0",
						"rs0-1": "/usr/bin/mongod-1",
						"rs0-2": "/usr/bin/mongod-2",
						"rs0-3": "/usr/bin/mongod-3",
						"rs0-4": "/usr/bin/mongod-4",
					},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		for i := range 200 {
			h, err := hashPBMConfiguration(cfg, cr)
			require.NoError(t, err)
			require.Equal(t, hash1, h, "hash flapped on iteration %d", i)
		}
	})
	t.Run("changing map contents changes hash", func(t *testing.T) {
		cr := &psmdbv1.PerconaServerMongoDB{Spec: psmdbv1.PerconaServerMongoDBSpec{CRVersion: version.Version()}}
		cfg := []config.Config{
			{
				Name: "test",
				Storage: config.StorageConf{
					S3: &s3.Config{Bucket: "operator-testing"},
				},
				Restore: &config.RestoreConf{
					MongodLocationMap: map[string]string{"rs0-0": "/usr/bin/mongod"},
				},
			},
		}
		hash1, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)

		cfg[0].Restore.MongodLocationMap["rs0-1"] = "/usr/bin/mongod-alt"
		hash2, err := hashPBMConfiguration(cfg, cr)
		require.NoError(t, err)
		require.NotEqual(t, hash1, hash2)
	})
}

// recordingLogSink records every log call so that tests can assert on the level.
type recordingLogSink struct {
	infos  []recordedLog
	errors []recordedLog
}

type recordedLog struct {
	level int
	msg   string
}

func (s *recordingLogSink) Init(logr.RuntimeInfo) {}

func (s *recordingLogSink) Enabled(int) bool { return true }

func (s *recordingLogSink) Info(level int, msg string, _ ...any) {
	s.infos = append(s.infos, recordedLog{level: level, msg: msg})
}

func (s *recordingLogSink) Error(_ error, msg string, _ ...any) {
	s.errors = append(s.errors, recordedLog{msg: msg})
}

func (s *recordingLogSink) WithValues(...any) logr.LogSink { return s }

func (s *recordingLogSink) WithName(string) logr.LogSink { return s }

func TestReconcileBackupVersionNoReadyPods(t *testing.T) {
	const (
		ns     = "test-ns"
		crName = "some-name"
		rsName = "rs0"
	)

	newCR := func() *psmdbv1.PerconaServerMongoDB {
		return &psmdbv1.PerconaServerMongoDB{
			Name: crName, Namespace: ns,
			Spec: psmdbv1.PerconaServerMongoDBSpec{
				Backup: psmdbv1.BackupSpec{
					Enabled: true,
					Image:   "percona/percona-backup-mongodb:latest",
				},
				Replsets: []*psmdbv1.ReplsetSpec{{Name: rsName, Size: new(int32(3))}},
			},
			Status: psmdbv1.PerconaServerMongoDBStatus{Ready: 1},
		}
	}

	tests := map[string]struct {
		pods func(cr *psmdbv1.PerconaServerMongoDB) []client.Object
	}{
		"no pods": {
			pods: func(*psmdbv1.PerconaServerMongoDB) []client.Object { return nil },
		},
		"pod is not ready": {
			pods: func(cr *psmdbv1.PerconaServerMongoDB) []client.Object {
				return []client.Object{&corev1.Pod{
					Name:      crName + "-" + rsName + "-0",
					Namespace: ns,
					Labels:    naming.RSLabels(cr, cr.Spec.Replsets[0]),
					Status:    corev1.PodStatus{Phase: corev1.PodPending},
				}}
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newCR()
			sts := psmdb.NewStatefulSet(naming.MongodStatefulSetName(cr, cr.Spec.Replsets[0]), ns)

			r := buildFakeClient(append(tt.pods(cr), cr, sts)...)

			sink := new(recordingLogSink)
			ctx := logf.IntoContext(t.Context(), logr.New(sink))

			require.NoError(t, r.reconcileBackupVersion(ctx, cr))

			assert.Empty(t, sink.errors, "a missing backup agent is not an error")
			assert.Equal(t, []recordedLog{{level: 1, msg: "no pod available to read the pbm-agent version"}}, sink.infos)
			assert.Empty(t, cr.Status.BackupVersion)
		})
	}
}

func TestResyncPBMIfNeededStaleCR(t *testing.T) {
	t.Parallel()

	existing := &psmdbv1.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	existing.Annotations = map[string]string{psmdbv1.AnnotationResyncPBM: "true"}
	existing.Spec.Backup.Enabled = true
	existing.Spec.Replsets = []*psmdbv1.ReplsetSpec{{Name: "rs0", Size: new(int32(3))}}
	r := fakeReconciler(t, existing)
	ctx := t.Context()

	stale := &psmdbv1.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stale))
	stale.Status.State = psmdbv1.AppStateReady
	current := stale.DeepCopy()
	current.Spec.Image = "new-image"
	require.NoError(t, r.client.Update(ctx, current))

	err := r.resyncPBMIfNeeded(ctx, stale)
	require.True(t, k8serrors.IsConflict(err), "want conflict, got %v", err)
	assert.Equal(t, map[string]string{psmdbv1.AnnotationResyncPBM: "true"}, stale.Annotations)

	stored := &psmdbv1.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(existing), stored))
	assert.Equal(t, map[string]string{psmdbv1.AnnotationResyncPBM: "true"}, stored.Annotations)

	l := r.lockers.LoadOrCreate(stale.NamespacedName().String())
	require.True(t, l.resyncMutex.TryLock(), "resync lock must be released after a failed patch")
	l.resyncMutex.Unlock()
}

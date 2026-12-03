package perconaservermongodb

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-backup-mongodb/pbm/config"
	"github.com/percona/percona-backup-mongodb/pbm/storage"
	"github.com/percona/percona-backup-mongodb/pbm/storage/azure"
	"github.com/percona/percona-backup-mongodb/pbm/storage/fs"
	"github.com/percona/percona-backup-mongodb/pbm/storage/gcs"
	"github.com/percona/percona-backup-mongodb/pbm/storage/mio"
	"github.com/percona/percona-backup-mongodb/pbm/storage/s3"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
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
				Replsets: []*psmdbv1.ReplsetSpec{{Name: rsName, Size: 3}},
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
			assert.Equal(t, []recordedLog{{level: 1, msg: "no ready pods to get pbm-agent version"}}, sink.infos)
			assert.Empty(t, cr.Status.BackupVersion)
		})
	}
}

func TestResyncPBMIfNeededStaleCR(t *testing.T) {
	t.Parallel()

	existing := &psmdbv1.PerconaServerMongoDB{Name: "sh", Namespace: "ns"}
	existing.Annotations = map[string]string{psmdbv1.AnnotationResyncPBM: "true"}
	existing.Spec.Backup.Enabled = true
	existing.Spec.Replsets = []*psmdbv1.ReplsetSpec{{Name: "rs0", Size: 3}}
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

type resyncStubPBM struct {
	backup.PBM
	mainErr      error
	profileErr   error
	duringMain   func(context.Context)
	profileCalls atomic.Int32
}

func (p *resyncStubPBM) ResyncMainStorageAndWait(ctx context.Context) error {
	if p.duringMain != nil {
		p.duringMain(ctx)
	}
	return p.mainErr
}

func (p *resyncStubPBM) ResyncProfileAndWait(context.Context, string) error {
	p.profileCalls.Add(1)
	return p.profileErr
}

func (p *resyncStubPBM) Close(context.Context) error { return nil }

type countingReader struct {
	client.Reader
	gets atomic.Int32
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets.Add(1)
	return c.Reader.Get(ctx, key, obj, opts...)
}

func resyncTestCR(annotations map[string]string, storages int) *psmdbv1.PerconaServerMongoDB {
	cr := &psmdbv1.PerconaServerMongoDB{Name: "cluster", Namespace: "ns"}
	cr.Annotations = maps.Clone(annotations)
	cr.Spec.Backup.Enabled = true
	cr.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{}
	for i := range max(storages, 1) {
		cr.Spec.Backup.Storages[fmt.Sprintf("s3-%d", i)] = psmdbv1.BackupStorageSpec{Type: psmdbv1.BackupStorageS3}
	}
	cr.Spec.Replsets = []*psmdbv1.ReplsetSpec{{Name: "rs0", Size: 3}}
	return cr
}

func resyncOnce(t *testing.T, r *ReconcilePerconaServerMongoDB, key client.ObjectKey) (*psmdbv1.PerconaServerMongoDB, error) {
	t.Helper()

	current := &psmdbv1.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(t.Context(), key, current))
	current.Status.State = psmdbv1.AppStateReady

	err := r.resyncPBMIfNeeded(t.Context(), current)

	l := r.lockers.LoadOrCreate(key.String())
	require.Eventually(t, func() bool {
		if !l.resyncMutex.TryLock() {
			return false
		}
		l.resyncMutex.Unlock()
		return true
	}, 5*time.Second, 10*time.Millisecond, "resync goroutine did not finish")

	return current, err
}

func TestResyncPBMIfNeeded(t *testing.T) {
	t.Parallel()

	inProgress := map[string]string{psmdbv1.AnnotationResyncInProgress: "true"}
	needed := map[string]string{psmdbv1.AnnotationResyncPBM: "true"}

	tests := map[string]struct {
		annotations       map[string]string
		storages          int
		apiAnnotations    map[string]string
		apiReaderFails    bool
		mainErr           error
		profileErr        error
		pbmErr            error
		userAnnotates     bool
		wantErr           func(error) bool
		wantPBMCalls      int32
		wantProfileResync bool
		wantAPIReads      int32
		wantAnnotations   map[string]string
	}{
		"no resync requested": {},
		"resync succeeds": {
			annotations:  needed,
			wantPBMCalls: 1,
		},
		"single storage does not resync profiles": {
			annotations:  needed,
			profileErr:   errors.New("profile resync must not run"),
			wantPBMCalls: 1,
		},
		"resync of main storage and profiles succeeds": {
			annotations:       needed,
			storages:          2,
			wantPBMCalls:      1,
			wantProfileResync: true,
		},
		"CR changes while the resync runs": {
			annotations:     needed,
			userAnnotates:   true,
			wantPBMCalls:    1,
			wantAnnotations: map[string]string{"user": "x"},
		},
		"PBM is unreachable": {
			annotations:     needed,
			pbmErr:          backup.ErrNoReplsetAddrs,
			wantPBMCalls:    1,
			wantAnnotations: needed,
		},
		"main storage resync fails": {
			annotations:     needed,
			mainErr:         errors.New("resync is not started until deadline"),
			wantPBMCalls:    1,
			wantAnnotations: needed,
		},
		"profile resync fails": {
			annotations:       needed,
			storages:          2,
			profileErr:        errors.New("resync is not finished until deadline"),
			wantPBMCalls:      1,
			wantProfileResync: true,
			wantAnnotations:   needed,
		},
		"resync interrupted by an operator restart is restarted": {
			annotations:  inProgress,
			wantPBMCalls: 1,
			wantAPIReads: 1,
		},
		"cache still shows a resync that already finished": {
			annotations:     inProgress,
			apiAnnotations:  map[string]string{},
			wantAPIReads:    1,
			wantAnnotations: inProgress,
		},
		"API server read fails": {
			annotations:     inProgress,
			apiReaderFails:  true,
			wantErr:         k8serrors.IsNotFound,
			wantAPIReads:    1,
			wantAnnotations: inProgress,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			cr := resyncTestCR(tt.annotations, tt.storages)
			r := fakeReconciler(t, cr)

			reader := &countingReader{Reader: r.client}
			switch {
			case tt.apiReaderFails:
				reader.Reader = fakeReconciler(t).client
			case tt.apiAnnotations != nil:
				fresh := cr.DeepCopy()
				fresh.Annotations = tt.apiAnnotations
				reader.Reader = fakeReconciler(t, fresh).client
			}
			r.apiReader = reader

			stub := &resyncStubPBM{mainErr: tt.mainErr, profileErr: tt.profileErr}
			if tt.userAnnotates {
				stub.duringMain = func(ctx context.Context) {
					c := &psmdbv1.PerconaServerMongoDB{}
					if !assert.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), c)) {
						return
					}
					c.Annotations["user"] = "x"
					assert.NoError(t, r.client.Update(ctx, c))
				}
			}

			var pbmCalls atomic.Int32
			var pbmCR *psmdbv1.PerconaServerMongoDB
			r.newPBM = func(_ context.Context, _ client.Client, c *psmdbv1.PerconaServerMongoDB) (backup.PBM, error) {
				pbmCalls.Add(1)
				pbmCR = c
				if tt.pbmErr != nil {
					return nil, tt.pbmErr
				}
				return stub, nil
			}

			current, err := resyncOnce(t, r, client.ObjectKeyFromObject(cr))
			if tt.wantErr != nil {
				require.Error(t, err)
				assert.True(t, tt.wantErr(err), "unexpected error: %v", err)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantPBMCalls, pbmCalls.Load())
			assert.Equal(t, tt.wantAPIReads, reader.gets.Load())
			assert.Equal(t, tt.wantProfileResync, stub.profileCalls.Load() > 0)
			if tt.wantPBMCalls > 0 {
				assert.NotSame(t, current, pbmCR, "the resync goroutine must not share the reconcile's CR")
				assert.NotSame(t, current.Spec.Replsets[0], pbmCR.Spec.Replsets[0], "the resync goroutine must get a deep copy")
			}

			stored := &psmdbv1.PerconaServerMongoDB{}
			require.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cr), stored))
			if tt.wantAnnotations == nil {
				assert.Empty(t, stored.Annotations)
			} else {
				assert.Equal(t, tt.wantAnnotations, stored.Annotations)
			}
		})
	}
}

func TestResyncPBMIfNeededRunning(t *testing.T) {
	t.Parallel()

	cr := resyncTestCR(map[string]string{psmdbv1.AnnotationResyncInProgress: "true"}, 1)
	r := fakeReconciler(t, cr)

	var pbmCalls atomic.Int32
	r.newPBM = func(context.Context, client.Client, *psmdbv1.PerconaServerMongoDB) (backup.PBM, error) {
		pbmCalls.Add(1)
		return &resyncStubPBM{}, nil
	}

	l := r.lockers.LoadOrCreate(cr.NamespacedName().String())
	l.resyncMutex.Lock()
	t.Cleanup(l.resyncMutex.Unlock)

	current := cr.DeepCopy()
	current.Status.State = psmdbv1.AppStateReady
	require.NoError(t, r.resyncPBMIfNeeded(t.Context(), current))

	assert.Never(t, func() bool { return pbmCalls.Load() > 0 }, 100*time.Millisecond, 10*time.Millisecond,
		"a resync must not start while this operator runs one")
	assert.False(t, l.resyncMutex.TryLock(), "the running resync must keep its lock")
}

func TestResyncPBMIfNeededRetryDelay(t *testing.T) {
	t.Parallel()

	cr := resyncTestCR(map[string]string{psmdbv1.AnnotationResyncPBM: "true"}, 1)
	r := fakeReconciler(t, cr)
	recorder := events.NewFakeRecorder(10)
	r.recorder = recorder

	var pbmCalls atomic.Int32
	r.newPBM = func(context.Context, client.Client, *psmdbv1.PerconaServerMongoDB) (backup.PBM, error) {
		pbmCalls.Add(1)
		return nil, backup.ErrNoReplsetAddrs
	}
	key := client.ObjectKeyFromObject(cr)

	_, err := resyncOnce(t, r, key)
	require.NoError(t, err)
	require.Equal(t, int32(1), pbmCalls.Load())
	require.Len(t, recorder.Events, 1)
	assert.Equal(t, "Warning PBMResyncFailed open PBM connection: no replset addresses", <-recorder.Events)

	_, err = resyncOnce(t, r, key)
	require.NoError(t, err)
	assert.Equal(t, int32(1), pbmCalls.Load(), "a failed resync must not be retried before the delay")

	l := r.lockers.LoadOrCreate(key.String())
	l.resyncMutex.Lock()
	*l.resyncFailedAt = time.Now().Add(-resyncRetryDelay)
	l.resyncMutex.Unlock()

	_, err = resyncOnce(t, r, key)
	require.NoError(t, err)
	assert.Equal(t, int32(2), pbmCalls.Load(), "a failed resync must be retried after the delay")
}

func TestResyncPBMFailureReporting(t *testing.T) {
	t.Parallel()

	needed := map[string]string{psmdbv1.AnnotationResyncPBM: "true"}

	t.Run("a long error is capped in the event", func(t *testing.T) {
		t.Parallel()

		cr := resyncTestCR(needed, 1)
		r := fakeReconciler(t, cr)
		recorder := events.NewFakeRecorder(1)
		r.recorder = recorder
		r.newPBM = func(context.Context, client.Client, *psmdbv1.PerconaServerMongoDB) (backup.PBM, error) {
			return nil, errors.New(strings.Repeat("x", 2*maxEventNoteLength))
		}

		_, err := resyncOnce(t, r, client.ObjectKeyFromObject(cr))
		require.NoError(t, err)

		require.Len(t, recorder.Events, 1)
		note := strings.TrimPrefix(<-recorder.Events, "Warning PBMResyncFailed ")
		assert.Len(t, note, maxEventNoteLength)
		assert.True(t, strings.HasSuffix(note, "..."), "a capped note must show it was cut")
	})

	t.Run("an operator shutdown is not a failed resync", func(t *testing.T) {
		t.Parallel()

		cr := resyncTestCR(needed, 1)
		r := fakeReconciler(t, cr)
		recorder := events.NewFakeRecorder(1)
		r.recorder = recorder

		ctx, cancel := context.WithCancel(t.Context())
		r.newPBM = func(ctx context.Context, _ client.Client, _ *psmdbv1.PerconaServerMongoDB) (backup.PBM, error) {
			cancel()
			return nil, ctx.Err()
		}

		current := &psmdbv1.PerconaServerMongoDB{}
		require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), current))
		current.Status.State = psmdbv1.AppStateReady
		require.NoError(t, r.resyncPBMIfNeeded(ctx, current))

		l := r.lockers.LoadOrCreate(cr.NamespacedName().String())
		require.Eventually(t, func() bool {
			if !l.resyncMutex.TryLock() {
				return false
			}
			defer l.resyncMutex.Unlock()
			assert.True(t, l.resyncFailedAt.IsZero(), "a shutdown must not delay the next resync")
			return true
		}, 5*time.Second, 10*time.Millisecond, "resync goroutine did not finish")

		assert.Empty(t, recorder.Events)
		stored := &psmdbv1.PerconaServerMongoDB{}
		require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), stored))
		assert.Equal(t, map[string]string{psmdbv1.AnnotationResyncInProgress: "true"}, stored.Annotations,
			"the next operator process must find the resync in progress and restart it")
	})
}

type laggingClient struct {
	client.Client
	lag      atomic.Bool
	snapshot *psmdbv1.PerconaServerMongoDB
}

func (c *laggingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if cr, ok := obj.(*psmdbv1.PerconaServerMongoDB); ok && c.lag.Load() {
		c.snapshot.DeepCopyInto(cr)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestResyncPBMIfNeededCacheLag(t *testing.T) {
	t.Parallel()

	needed := map[string]string{psmdbv1.AnnotationResyncPBM: "true"}

	tests := map[string]struct {
		mainErr error
		want    map[string]string
	}{
		"resync succeeds": {},
		"resync fails": {
			mainErr: errors.New("resync is not started until deadline"),
			want:    needed,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := resyncTestCR(needed, 1)
			r := fakeReconciler(t, cr)
			lagging := &laggingClient{Client: r.client, snapshot: cr.DeepCopy()}
			r.client = lagging

			stub := &resyncStubPBM{
				mainErr:    tt.mainErr,
				duringMain: func(context.Context) { lagging.lag.Store(true) },
			}
			r.newPBM = func(context.Context, client.Client, *psmdbv1.PerconaServerMongoDB) (backup.PBM, error) {
				return stub, nil
			}

			_, err := resyncOnce(t, r, client.ObjectKeyFromObject(cr))
			require.NoError(t, err)

			lagging.lag.Store(false)
			stored := &psmdbv1.PerconaServerMongoDB{}
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), stored))
			if tt.want == nil {
				assert.Empty(t, stored.Annotations)
			} else {
				assert.Equal(t, tt.want, stored.Annotations)
			}
		})
	}
}

func TestResyncPBMIfNeededWaitsForStatusWrite(t *testing.T) {
	t.Parallel()

	cr := resyncTestCR(map[string]string{psmdbv1.AnnotationResyncPBM: "true"}, 1)
	r := fakeReconciler(t, cr)
	key := client.ObjectKeyFromObject(cr)

	called := make(chan struct{})
	r.newPBM = func(context.Context, client.Client, *psmdbv1.PerconaServerMongoDB) (backup.PBM, error) {
		close(called)
		return nil, backup.ErrNoReplsetAddrs
	}

	l := r.lockers.LoadOrCreate(key.String())
	l.statusMutex.Lock()

	current := &psmdbv1.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(t.Context(), key, current))
	current.Status.State = psmdbv1.AppStateReady
	require.NoError(t, r.resyncPBMIfNeeded(t.Context(), current))

	select {
	case <-called:
	case <-time.After(5 * time.Second):
		l.statusMutex.Unlock()
		t.Fatal("resync did not start")
	}

	annotations := func() map[string]string {
		stored := &psmdbv1.PerconaServerMongoDB{}
		require.NoError(t, r.client.Get(t.Context(), key, stored))
		return stored.Annotations
	}
	assert.Never(t, func() bool { return annotations()[psmdbv1.AnnotationResyncInProgress] == "" },
		100*time.Millisecond, 10*time.Millisecond, "the resync must not patch the CR while the reconcile holds the status lock")

	l.statusMutex.Unlock()
	require.Eventually(t, func() bool {
		if !l.resyncMutex.TryLock() {
			return false
		}
		l.resyncMutex.Unlock()
		return true
	}, 5*time.Second, 10*time.Millisecond, "resync goroutine did not finish")
	assert.Equal(t, map[string]string{psmdbv1.AnnotationResyncPBM: "true"}, annotations())
}

func TestResyncPBMIfNeededFailedPatch(t *testing.T) {
	t.Parallel()

	cr := resyncTestCR(map[string]string{psmdbv1.AnnotationResyncPBM: "true"}, 1)
	r := fakeReconciler(t, cr)
	key := client.ObjectKeyFromObject(cr)

	var patches atomic.Int32
	r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patches.Add(1) == 2 {
				return errors.New("etcdserver: request timed out")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	var pbmCalls atomic.Int32
	r.newPBM = func(context.Context, client.Client, *psmdbv1.PerconaServerMongoDB) (backup.PBM, error) {
		if pbmCalls.Add(1) == 1 {
			return nil, backup.ErrNoReplsetAddrs
		}
		return &resyncStubPBM{}, nil
	}

	_, err := resyncOnce(t, r, key)
	require.NoError(t, err)

	stored := &psmdbv1.PerconaServerMongoDB{}
	require.NoError(t, r.client.Get(t.Context(), key, stored))
	assert.Equal(t, map[string]string{psmdbv1.AnnotationResyncInProgress: "true"}, stored.Annotations)

	l := r.lockers.LoadOrCreate(key.String())
	l.resyncMutex.Lock()
	*l.resyncFailedAt = time.Now().Add(-resyncRetryDelay)
	l.resyncMutex.Unlock()

	_, err = resyncOnce(t, r, key)
	require.NoError(t, err)

	assert.Equal(t, int32(2), pbmCalls.Load(), "the resync must restart after its result failed to persist")
	require.NoError(t, r.client.Get(t.Context(), key, stored))
	assert.Empty(t, stored.Annotations)
}

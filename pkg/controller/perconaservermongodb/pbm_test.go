package perconaservermongodb

import (
	"context"
	"fmt"
	"io"
	"maps"
	"testing"

	"github.com/go-logr/logr"
	"github.com/percona/percona-backup-mongodb/pbm/config"
	"github.com/percona/percona-backup-mongodb/pbm/storage"
	"github.com/percona/percona-backup-mongodb/pbm/storage/azure"
	"github.com/percona/percona-backup-mongodb/pbm/storage/fs"
	"github.com/percona/percona-backup-mongodb/pbm/storage/gcs"
	"github.com/percona/percona-backup-mongodb/pbm/storage/mio"
	"github.com/percona/percona-backup-mongodb/pbm/storage/s3"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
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

func TestReconcileBackupVersion(t *testing.T) {
	t.Parallel()

	const (
		ns       = "test-ns"
		newImage = "percona/percona-backup-mongodb:new"
		oldImage = "percona/percona-backup-mongodb:old"
	)

	// podState is one member pod: its ordinal, the StatefulSet revision and
	// backup image it runs, and whether it is ready or terminating.
	type podState struct {
		ordinal     int
		revision    string
		image       string
		notReady    bool
		terminating bool
	}
	upToDate := func(ordinal int) podState { return podState{ordinal: ordinal, revision: "new", image: newImage} }
	stale := func(ordinal int) podState { return podState{ordinal: ordinal, revision: "old", image: oldImage} }

	errListPods := errors.New("etcd unavailable")

	tests := map[string]struct {
		instances []psmdbv1.InstanceSpec
		pods      map[string][]podState // group name -> pods
		listErr   bool
		// wantPod is the pod the version must be read from; empty means
		// none qualifies and nothing is read.
		wantPod string
		wantErr error
	}{
		"no pods": {},
		"a pod that is not ready": {
			pods: map[string][]podState{psmdbv1.ReservedGroupMongod: {{ordinal: 0, revision: "new", image: newImage, notReady: true}}},
		},
		"a rollout reads the first updated pod, not the first pod": {
			pods:    map[string][]podState{psmdbv1.ReservedGroupMongod: {stale(0), stale(1), upToDate(2)}},
			wantPod: "some-name-rs0-2",
		},
		"no pod updated yet": {
			pods: map[string][]podState{psmdbv1.ReservedGroupMongod: {stale(0), stale(1), stale(2)}},
		},
		"a terminating pod is skipped": {
			pods: map[string][]podState{psmdbv1.ReservedGroupMongod: {
				{ordinal: 0, revision: "new", image: newImage, terminating: true}, upToDate(1),
			}},
			wantPod: "some-name-rs0-1",
		},
		"an instance group": {
			instances: []psmdbv1.InstanceSpec{voting("hot", 1), voting("cold", 1)},
			pods: map[string][]podState{
				"cold": {stale(0)},
				"hot":  {upToDate(0)},
			},
			wantPod: "some-name-rs0-hot-0",
		},
		"an error listing pods is returned": {
			pods:    map[string][]podState{psmdbv1.ReservedGroupMongod: {upToDate(0)}},
			listErr: true,
			wantErr: errListPods,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			withBackup := func(cr *psmdbv1.PerconaServerMongoDB) {
				cr.Spec.Backup.Enabled = true
				cr.Spec.Backup.Image = newImage
			}
			var cr *psmdbv1.PerconaServerMongoDB
			if tt.instances != nil {
				cr = instanceCR(t, "some-name", ns, tt.instances, unsafeSize, withBackup)
			} else {
				cr = legacyCR(t, "some-name", ns, withBackup)
			}
			cr.Status.Ready = 1
			rs := cr.Spec.Replsets[0]

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)

			objs := []client.Object{cr}
			for _, g := range set.DataBearing() {
				sts := groupSTS(cr, rs, g, g.Replicas, g.Replicas)
				sts.Status.UpdateRevision = "new"
				objs = append(objs, sts)

				for _, p := range tt.pods[g.Name] {
					pod := &corev1.Pod{
						Name:      fmt.Sprintf("%s-%d", g.STSName, p.ordinal),
						Namespace: ns,
						Labels:    maps.Clone(g.Labels),
						Spec: corev1.PodSpec{Containers: []corev1.Container{
							{Name: g.ContainerName},
							{Name: naming.ContainerBackupAgent, Image: p.image},
						}},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							ContainerStatuses: []corev1.ContainerStatus{
								{Name: g.ContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
								{Name: naming.ContainerBackupAgent, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
							},
							Conditions: []corev1.PodCondition{
								{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
								{Type: corev1.PodReady, Status: corev1.ConditionTrue},
							},
						},
					}
					pod.Labels["controller-revision-hash"] = p.revision
					if p.notReady {
						pod.Status.Phase = corev1.PodPending
					}
					if p.terminating {
						pod.DeletionTimestamp = new(metav1.Now())
						pod.Finalizers = []string{"test/keep"}
					}
					objs = append(objs, pod)
				}
			}

			r := buildFakeClient(objs...)
			if tt.listErr {
				r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*corev1.PodList); ok {
							return errListPods
						}
						return c.List(ctx, list, opts...)
					},
				})
			}
			var execPod string
			r.clientcmd = &mockClientCmd{execFunc: func(_ context.Context, pod *corev1.Pod, container string, _ []string, _ io.Reader, _, stderr io.Writer, _ bool) error {
				execPod = pod.Name
				assert.Equal(t, naming.ContainerBackupAgent, container)
				_, _ = stderr.Write([]byte("2.15.0\n"))
				return nil
			}}

			sink := new(recordingLogSink)
			ctx := logf.IntoContext(t.Context(), logr.New(sink))

			err = r.reconcileBackupVersion(ctx, cr)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.ErrorContains(t, err, "find a pod to read the pbm-agent version")
				return
			}
			require.NoError(t, err)
			assert.Empty(t, sink.errors, "a missing backup agent is not an error")

			if tt.wantPod == "" {
				assert.Empty(t, execPod, "no pod qualifies, nothing is read")
				assert.Contains(t, sink.infos, recordedLog{level: 1, msg: "no pod available to read the pbm-agent version"})
				assert.Empty(t, cr.Status.BackupVersion)
				return
			}
			assert.Equal(t, tt.wantPod, execPod)
			assert.Equal(t, "2.15.0", cr.Status.BackupVersion)
			assert.Equal(t, newImage, cr.Status.BackupImage)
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

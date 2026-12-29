package psmdb

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestCollectStorageCABundles(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cr       *api.PerconaServerMongoDB
		expected []api.SecretKeySelector
	}{
		{
			name: "no storages",
			cr: &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: version.Version(),
					Backup:    api.BackupSpec{},
				},
			},
			expected: nil,
		},
		{
			name: "storage without CA bundle",
			cr: &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: version.Version(),
					Backup: api.BackupSpec{
						Storages: map[string]api.BackupStorageSpec{
							"minio": {
								Type: api.BackupStorageMinio,
								Minio: api.BackupStorageMinioSpec{
									Bucket: "backups",
								},
							},
						},
					},
				},
			},
			expected: nil,
		},
		{
			name: "single CA bundle",
			cr: &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: version.Version(),
					Backup: api.BackupSpec{
						Storages: map[string]api.BackupStorageSpec{
							"minio": {
								Type: api.BackupStorageMinio,
								Minio: api.BackupStorageMinioSpec{
									CABundle: &corev1.SecretKeySelector{
										Name: "minio-ca",
										Key:  "ca.crt",
									},
								},
							},
						},
					},
				},
			},
			expected: []api.SecretKeySelector{
				{
					Name: "minio-ca",
					Key:  "ca.crt",
				},
			},
		},
		{
			name: "default key to ca.crt",
			cr: &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: version.Version(),
					Backup: api.BackupSpec{
						Storages: map[string]api.BackupStorageSpec{
							"minio": {
								Type: api.BackupStorageMinio,
								Minio: api.BackupStorageMinioSpec{
									CABundle: &corev1.SecretKeySelector{
										Name: "minio-ca",
										// Key not specified
									},
								},
							},
						},
					},
				},
			},
			expected: []api.SecretKeySelector{
				{
					Name: "minio-ca",
					Key:  "ca.crt", // defaulted
				},
			},
		},
		{
			name: "deduplicate same CA",
			cr: &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: version.Version(),
					Backup: api.BackupSpec{
						Storages: map[string]api.BackupStorageSpec{
							"minio1": {
								Type: api.BackupStorageMinio,
								Minio: api.BackupStorageMinioSpec{
									CABundle: &corev1.SecretKeySelector{
										Name: "shared-ca",
										Key:  "ca.crt",
									},
								},
							},
							"minio2": {
								Type: api.BackupStorageMinio,
								Minio: api.BackupStorageMinioSpec{
									CABundle: &corev1.SecretKeySelector{
										Name: "shared-ca",
										Key:  "ca.crt",
									},
								},
							},
						},
					},
				},
			},
			expected: []api.SecretKeySelector{
				{
					Name: "shared-ca",
					Key:  "ca.crt",
				},
			},
		},
		{
			name: "different keys from same secret",
			cr: &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: version.Version(),
					Backup: api.BackupSpec{
						Storages: map[string]api.BackupStorageSpec{
							"minio1": {
								Type: api.BackupStorageMinio,
								Minio: api.BackupStorageMinioSpec{
									CABundle: &corev1.SecretKeySelector{
										Name: "multi-ca",
										Key:  "ca1.crt",
									},
								},
							},
							"minio2": {
								Type: api.BackupStorageMinio,
								Minio: api.BackupStorageMinioSpec{
									CABundle: &corev1.SecretKeySelector{
										Name: "multi-ca",
										Key:  "ca2.crt",
									},
								},
							},
						},
					},
				},
			},
			expected: []api.SecretKeySelector{
				{
					Name: "multi-ca",
					Key:  "ca1.crt",
				},
				{
					Name: "multi-ca",
					Key:  "ca2.crt",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CollectStorageCABundles(tt.cr)

			if tt.expected == nil {
				assert.Nil(t, result)
				return
			}

			require.Len(t, result, len(tt.expected))

			for i, expected := range tt.expected {
				assert.Equal(t, expected.Name, result[i].Name)
				assert.Equal(t, expected.Key, result[i].Key)
			}
		})
	}
}

func TestPersistentVolumeClaimDoesNotSetMutableMetadata(t *testing.T) {
	spec := &api.VolumeSpec{
		PersistentVolumeClaim: api.PVCSpec{
			Labels: map[string]string{
				"example.com/storage": "fast",
			},
			Annotations: map[string]string{
				"example.com/retention": "retain",
			},
		},
	}

	pvc := PersistentVolumeClaim("mongod-data-cluster-rs0-0", "mongodb", spec)

	assert.Empty(t, pvc.Labels)
	assert.Empty(t, pvc.Annotations)
}

func TestGetCAVolumeMounts(t *testing.T) {
	t.Parallel()

	mounts := GetCAVolumeMounts()

	tests := []struct {
		name     string
		index    int
		wantName string
		wantPath string
		wantRO   bool
	}{
		{
			name:     "input mount",
			index:    0,
			wantName: naming.BackupStorageCAInputVolumeName,
			wantPath: "/etc/s3/certs-in",
			wantRO:   true,
		},
		{
			name:     "output mount",
			index:    1,
			wantName: naming.BackupStorageCAFileVolumeName,
			wantPath: "/etc/s3/certs",
			wantRO:   false,
		},
	}

	require.Len(t, mounts, len(tests))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mount := mounts[tt.index]
			assert.Equal(t, tt.wantName, mount.Name)
			assert.Equal(t, tt.wantPath, mount.MountPath)
			assert.Equal(t, tt.wantRO, mount.ReadOnly)
		})
	}
}

func TestGetCAVolumes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cas  []api.SecretKeySelector
	}{
		{
			name: "single CA",
			cas: []api.SecretKeySelector{
				{
					Name: "minio-ca",
					Key:  "ca.crt",
				},
			},
		},
		{
			name: "multiple CAs",
			cas: []api.SecretKeySelector{
				{Name: "minio-ca", Key: "ca.crt"},
				{Name: "s3-ca", Key: "root.crt"},
				{Name: "custom-ca", Key: "my-ca.crt"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			volumes := getCAVolumes(tt.cas)

			require.Len(t, volumes, 2)

			inputVol := volumes[0]
			assert.Equal(t, naming.BackupStorageCAInputVolumeName, inputVol.Name)
			require.NotNil(t, inputVol.Projected)
			require.Len(t, inputVol.Projected.Sources, len(tt.cas))

			for i, ca := range tt.cas {
				secretProj := inputVol.Projected.Sources[i].Secret
				require.NotNil(t, secretProj, "source %d", i)
				assert.Equal(t, ca.Name, secretProj.Name, "source %d name", i)
				require.Len(t, secretProj.Items, 1, "source %d items", i)
				assert.Equal(t, ca.Key, secretProj.Items[0].Key, "source %d key", i)
				assert.Equal(t, fmt.Sprintf("ca-%d.crt", i), secretProj.Items[0].Path, "source %d path", i)
			}

			outputVol := volumes[1]
			assert.Equal(t, naming.BackupStorageCAFileVolumeName, outputVol.Name)
			assert.NotNil(t, outputVol.EmptyDir)
		})
	}
}

func TestShouldSetAWSSDKChecksumEnvVars(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cr   *api.PerconaServerMongoDB
		want bool
	}{
		{
			name: "s3-compatible oss with pbm 2.11",
			cr: backupChecksumTestCR("2.11.0", api.BackupStorageSpec{
				Type: api.BackupStorageS3,
				S3: api.BackupStorageS3Spec{
					EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
				},
			}),
			want: true,
		},
		{
			name: "s3-compatible oss with pbm 2.10",
			cr: backupChecksumTestCR("2.10.0", api.BackupStorageSpec{
				Type: api.BackupStorageS3,
				S3: api.BackupStorageS3Spec{
					EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
				},
			}),
			want: true,
		},
		{
			name: "s3-compatible oss with pbm 2.12",
			cr: backupChecksumTestCR("2.12.0", api.BackupStorageSpec{
				Type: api.BackupStorageS3,
				S3: api.BackupStorageS3Spec{
					EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
				},
			}),
			want: false,
		},
		{
			name: "native oss with pbm 2.11",
			cr: backupChecksumTestCR("2.11.0", api.BackupStorageSpec{
				Type: api.BackupStorageOSS,
				OSS: api.BackupStorageOSSSpec{
					EndpointURL: "https://oss-eu-central-1.aliyuncs.com",
				},
			}),
			want: false,
		},
		{
			name: "regular s3 with pbm 2.11",
			cr: backupChecksumTestCR("2.11.0", api.BackupStorageSpec{
				Type: api.BackupStorageS3,
				S3: api.BackupStorageS3Spec{
					EndpointURL: "https://s3.amazonaws.com",
				},
			}),
			want: false,
		},
		{
			name: "missing pbm version",
			cr: backupChecksumTestCR("", api.BackupStorageSpec{
				Type: api.BackupStorageS3,
				S3: api.BackupStorageS3Spec{
					EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
				},
			}),
			want: false,
		},
		{
			name: "multiple storages include s3-compatible oss",
			cr: backupChecksumTestCR("2.11.0",
				api.BackupStorageSpec{
					Type: api.BackupStorageS3,
					S3: api.BackupStorageS3Spec{
						EndpointURL: "https://s3.amazonaws.com",
					},
				},
				api.BackupStorageSpec{
					Type: api.BackupStorageS3,
					S3: api.BackupStorageS3Spec{
						EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
					},
				},
			),
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ShouldSetAWSSDKChecksumEnvVars(tt.cr))
		})
	}
}

func TestBackupAgentContainerAWSSDKChecksumEnvVars(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cr   *api.PerconaServerMongoDB
		want bool
	}{
		{
			name: "sets env vars for s3-compatible oss with pbm 2.11",
			cr: backupChecksumTestCR("2.11.0", api.BackupStorageSpec{
				Type: api.BackupStorageS3,
				S3: api.BackupStorageS3Spec{
					EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
				},
			}),
			want: true,
		},
		{
			name: "does not set env vars for pbm 2.12",
			cr: backupChecksumTestCR("2.12.0", api.BackupStorageSpec{
				Type: api.BackupStorageS3,
				S3: api.BackupStorageS3Spec{
					EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
				},
			}),
			want: false,
		},
		{
			name: "does not set env vars before operator 1.23",
			cr: func() *api.PerconaServerMongoDB {
				cr := backupChecksumTestCR("2.11.0", api.BackupStorageSpec{
					Type: api.BackupStorageS3,
					S3: api.BackupStorageS3Spec{
						EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
					},
				})
				cr.Spec.CRVersion = "1.22.0"
				return cr
			}(),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := backupAgentContainer(context.Background(), tt.cr, "rs0", 27017, false, &corev1.Secret{})

			hasRequestChecksumEnv := slices.ContainsFunc(c.Env, func(env corev1.EnvVar) bool {
				return env.Name == "AWS_REQUEST_CHECKSUM_CALCULATION" && env.Value == "when_required"
			})
			hasResponseChecksumEnv := slices.ContainsFunc(c.Env, func(env corev1.EnvVar) bool {
				return env.Name == "AWS_RESPONSE_CHECKSUM_VALIDATION" && env.Value == "when_required"
			})

			assert.Equal(t, tt.want, hasRequestChecksumEnv)
			assert.Equal(t, tt.want, hasResponseChecksumEnv)
		})
	}
}

func backupChecksumTestCR(pbmVersion string, storages ...api.BackupStorageSpec) *api.PerconaServerMongoDB {
	cr := &api.PerconaServerMongoDB{
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			Secrets:   &api.SecretsSpec{Users: "some-users"},
			Backup: api.BackupSpec{
				Enabled:  true,
				Image:    "backup-image",
				Storages: make(map[string]api.BackupStorageSpec, len(storages)),
			},
		},
		Status: api.PerconaServerMongoDBStatus{
			BackupVersion: pbmVersion,
		},
	}

	for i, storage := range storages {
		cr.Spec.Backup.Storages[fmt.Sprintf("storage-%d", i)] = storage
	}

	return cr
}

func TestBackupAgentContainerProbes(t *testing.T) {
	t.Parallel()

	liveness := &corev1.Probe{
		InitialDelaySeconds: 15,
		PeriodSeconds:       7,
		Exec:                &corev1.ExecAction{Command: []string{"/bin/true"}},
	}
	readiness := &corev1.Probe{
		InitialDelaySeconds: 5,
		PeriodSeconds:       3,
		TCPSocket:           &corev1.TCPSocketAction{Port: intstr.FromInt(27017)},
	}

	newCR := func() *api.PerconaServerMongoDB {
		return &api.PerconaServerMongoDB{
			Spec: api.PerconaServerMongoDBSpec{
				CRVersion: version.Version(),
				Secrets:   &api.SecretsSpec{Users: "some-users"},
				Backup: api.BackupSpec{
					Enabled: true,
					Image:   "backup-image",
				},
			},
		}
	}

	tests := []struct {
		name          string
		setup         func(cr *api.PerconaServerMongoDB)
		wantLiveness  *corev1.Probe
		wantReadiness *corev1.Probe
	}{
		{
			name:          "no probes by default",
			setup:         func(*api.PerconaServerMongoDB) {},
			wantLiveness:  nil,
			wantReadiness: nil,
		},
		{
			name: "custom probes honored",
			setup: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Backup.LivenessProbe = liveness
				cr.Spec.Backup.ReadinessProbe = readiness
			},
			wantLiveness:  liveness,
			wantReadiness: readiness,
		},
		{
			name: "custom probes ignored on <1.23.0",
			setup: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.CRVersion = "1.22.0"
				cr.Spec.Backup.LivenessProbe = liveness
				cr.Spec.Backup.ReadinessProbe = readiness
			},
			wantLiveness:  nil,
			wantReadiness: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newCR()
			tt.setup(cr)

			c := backupAgentContainer(context.Background(), cr, "rs0", 27017, false, &corev1.Secret{})

			assert.Equal(t, tt.wantLiveness, c.LivenessProbe)
			assert.Equal(t, tt.wantReadiness, c.ReadinessProbe)
		})
	}
}

func rorfsSecurityContext(enabled bool) *corev1.SecurityContext {
	return &corev1.SecurityContext{ReadOnlyRootFilesystem: &enabled}
}

func TestReadOnlyRootFilesystemEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		sc   *corev1.SecurityContext
		want bool
	}{
		{name: "nil context", sc: nil, want: false},
		{name: "nil flag", sc: &corev1.SecurityContext{}, want: false},
		{name: "explicitly false", sc: rorfsSecurityContext(false), want: false},
		{name: "explicitly true", sc: rorfsSecurityContext(true), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, readOnlyRootFilesystemEnabled(tt.sc))
		})
	}
}

func TestNeedsTmpVolume(t *testing.T) {
	t.Parallel()

	newCR := func(setup func(cr *api.PerconaServerMongoDB)) *api.PerconaServerMongoDB {
		cr := &api.PerconaServerMongoDB{
			Spec: api.PerconaServerMongoDBSpec{
				CRVersion: version.Version(),
			},
		}
		setup(cr)
		return cr
	}

	tests := []struct {
		name     string
		cr       *api.PerconaServerMongoDB
		mongodSC *corev1.SecurityContext
		want     bool
	}{
		{
			name:     "no readOnlyRootFilesystem anywhere",
			cr:       newCR(func(*api.PerconaServerMongoDB) {}),
			mongodSC: nil,
			want:     false,
		},
		{
			name:     "mongod readOnlyRootFilesystem",
			cr:       newCR(func(*api.PerconaServerMongoDB) {}),
			mongodSC: rorfsSecurityContext(true),
			want:     true,
		},
		{
			name: "backup agent readOnlyRootFilesystem with backup enabled",
			cr: newCR(func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Backup.Enabled = true
				cr.Spec.Backup.ContainerSecurityContext = rorfsSecurityContext(true)
			}),
			mongodSC: nil,
			want:     true,
		},
		{
			name: "backup agent readOnlyRootFilesystem but backup disabled",
			cr: newCR(func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Backup.Enabled = false
				cr.Spec.Backup.ContainerSecurityContext = rorfsSecurityContext(true)
			}),
			mongodSC: nil,
			want:     false,
		},
		{
			name: "mongod readOnlyRootFilesystem ignored on <1.23.0",
			cr: newCR(func(cr *api.PerconaServerMongoDB) {
				cr.Spec.CRVersion = "1.22.0"
			}),
			mongodSC: rorfsSecurityContext(true),
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, needsTmpVolume(tt.cr, tt.mongodSC))
		})
	}
}

func TestContainerReadOnlyRootFilesystemTmpMount(t *testing.T) {
	t.Parallel()

	allowInvalidCerts := true
	tmpMount := corev1.VolumeMount{Name: tmpVolumeName, MountPath: tmpMountPath}

	newCR := func(crVersion string) *api.PerconaServerMongoDB {
		return &api.PerconaServerMongoDB{
			Spec: api.PerconaServerMongoDBSpec{
				CRVersion: crVersion,
				Secrets:   &api.SecretsSpec{Users: "some-users"},
				TLS: &api.TLSSpec{
					Mode:                     api.TLSModePrefer,
					AllowInvalidCertificates: &allowInvalidCerts,
				},
			},
		}
	}

	newParams := func(sc *corev1.SecurityContext) containerFnParams {
		return containerFnParams{
			replset: &api.ReplsetSpec{
				Name:    "rs0",
				Storage: &api.MongodSpecStorage{},
			},
			name:                     naming.ContainerMongod,
			livenessProbe:            &api.LivenessProbeExtended{},
			containerSecurityContext: sc,
		}
	}

	tests := []struct {
		name      string
		crVersion string
		sc        *corev1.SecurityContext
		wantMount bool
	}{
		{name: "no security context", crVersion: version.Version(), sc: nil, wantMount: false},
		{name: "readOnlyRootFilesystem false", crVersion: version.Version(), sc: rorfsSecurityContext(false), wantMount: false},
		{name: "readOnlyRootFilesystem true", crVersion: version.Version(), sc: rorfsSecurityContext(true), wantMount: true},
		{name: "readOnlyRootFilesystem true ignored on <1.23.0", crVersion: "1.22.0", sc: rorfsSecurityContext(true), wantMount: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := container(context.Background(), newCR(tt.crVersion), newParams(tt.sc))
			require.NoError(t, err)

			if tt.wantMount {
				assert.Contains(t, c.VolumeMounts, tmpMount)
			} else {
				assert.NotContains(t, c.VolumeMounts, tmpMount)
			}
		})
	}
}

func TestContainerStartupProbe(t *testing.T) {
	t.Parallel()

	partialProbe := &corev1.Probe{
		FailureThreshold: 8640,
		PeriodSeconds:    10,
		TimeoutSeconds:   10,
	}

	allowInvalidCerts := true

	tests := []struct {
		name      string
		crVersion string
		want      *corev1.Probe
	}{
		{name: "set on current version", crVersion: version.Version(), want: partialProbe},
		{name: "ignored on <1.24.0", crVersion: "1.23.0", want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: tt.crVersion,
					Secrets:   &api.SecretsSpec{Users: "some-users"},
					TLS: &api.TLSSpec{
						Mode:                     api.TLSModePrefer,
						AllowInvalidCertificates: &allowInvalidCerts,
					},
				},
			}
			params := containerFnParams{
				replset: &api.ReplsetSpec{
					Name:    "rs0",
					Storage: &api.MongodSpecStorage{},
				},
				name:          naming.ContainerMongod,
				livenessProbe: &api.LivenessProbeExtended{},
				startupProbe:  partialProbe,
			}

			c, err := container(t.Context(), cr, params)
			require.NoError(t, err)

			assert.Equal(t, tt.want, c.StartupProbe)
		})
	}
}

func TestBackupAgentContainerReadOnlyRootFilesystemTmpMount(t *testing.T) {
	t.Parallel()

	tmpMount := corev1.VolumeMount{Name: tmpVolumeName, MountPath: tmpMountPath}

	newCR := func() *api.PerconaServerMongoDB {
		return &api.PerconaServerMongoDB{
			Spec: api.PerconaServerMongoDBSpec{
				CRVersion: version.Version(),
				Secrets:   &api.SecretsSpec{Users: "some-users"},
				Backup: api.BackupSpec{
					Enabled: true,
					Image:   "backup-image",
				},
			},
		}
	}

	tests := []struct {
		name      string
		setup     func(cr *api.PerconaServerMongoDB)
		wantMount bool
	}{
		{
			name:      "no security context",
			setup:     func(*api.PerconaServerMongoDB) {},
			wantMount: false,
		},
		{
			name: "readOnlyRootFilesystem false",
			setup: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Backup.ContainerSecurityContext = rorfsSecurityContext(false)
			},
			wantMount: false,
		},
		{
			name: "readOnlyRootFilesystem true",
			setup: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.Backup.ContainerSecurityContext = rorfsSecurityContext(true)
			},
			wantMount: true,
		},
		{
			name: "readOnlyRootFilesystem true ignored on <1.23.0",
			setup: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.CRVersion = "1.22.0"
				cr.Spec.Backup.ContainerSecurityContext = rorfsSecurityContext(true)
			},
			wantMount: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newCR()
			tt.setup(cr)

			c := backupAgentContainer(context.Background(), cr, "rs0", 27017, false, &corev1.Secret{})

			if tt.wantMount {
				assert.Contains(t, c.VolumeMounts, tmpMount)
			} else {
				assert.NotContains(t, c.VolumeMounts, tmpMount)
			}
		})
	}
}

func TestAddPMMTmpVolume(t *testing.T) {
	t.Parallel()

	tmpMount := corev1.VolumeMount{Name: tmpVolumeName, MountPath: tmpMountPath}
	tmpVolume := corev1.Volume{
		Name:     tmpVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	}

	newCR := func(crVersion string, sc *corev1.SecurityContext) *api.PerconaServerMongoDB {
		return &api.PerconaServerMongoDB{
			Spec: api.PerconaServerMongoDBSpec{
				CRVersion: crVersion,
				PMM: api.PMMSpec{
					Enabled:                  true,
					ContainerSecurityContext: sc,
				},
			},
		}
	}

	tests := []struct {
		name string
		cr   *api.PerconaServerMongoDB
		pmmC *corev1.Container
		want bool
	}{
		{
			name: "readOnlyRootFilesystem true injects tmp",
			cr:   newCR(version.Version(), rorfsSecurityContext(true)),
			pmmC: &corev1.Container{Name: "pmm-client"},
			want: true,
		},
		{
			name: "readOnlyRootFilesystem false does nothing",
			cr:   newCR(version.Version(), rorfsSecurityContext(false)),
			pmmC: &corev1.Container{Name: "pmm-client"},
			want: false,
		},
		{
			name: "no security context does nothing",
			cr:   newCR(version.Version(), nil),
			pmmC: &corev1.Container{Name: "pmm-client"},
			want: false,
		},
		{
			name: "ignored before 1.24.0",
			cr:   newCR("1.23.0", rorfsSecurityContext(true)),
			pmmC: &corev1.Container{Name: "pmm-client"},
			want: false,
		},
		{
			name: "nil pmm container does nothing",
			cr:   newCR(version.Version(), rorfsSecurityContext(true)),
			pmmC: nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			volumes := AddPMMTmpVolume(tt.cr, tt.pmmC, nil)
			if tt.want {
				require.NotNil(t, tt.pmmC)
				assert.Contains(t, tt.pmmC.VolumeMounts, tmpMount)
				assert.Contains(t, volumes, tmpVolume)
			} else {
				if tt.pmmC != nil {
					assert.NotContains(t, tt.pmmC.VolumeMounts, tmpMount)
				}
				assert.NotContains(t, volumes, tmpVolume)
			}
		})
	}

	t.Run("does not duplicate an existing tmp volume", func(t *testing.T) {
		cr := newCR(version.Version(), rorfsSecurityContext(true))
		pmmC := &corev1.Container{Name: "pmm-client"}
		volumes := AddPMMTmpVolume(cr, pmmC, []corev1.Volume{tmpVolume})
		assert.Equal(t, 1, len(volumes))
	})
}

func TestBuildMongoDBURI(t *testing.T) {
	const baseURI = "mongodb://$(PBM_AGENT_MONGODB_USERNAME):$(PBM_AGENT_MONGODB_PASSWORD)@localhost:$(PBM_MONGODB_PORT)"
	const tlsOpts = "/?tls=true&tlsCertificateKeyFile=/tmp/pbm-tls.pem&tlsCAFile=/etc/mongodb-ssl/ca.crt"

	tests := map[string]struct {
		crVersion    string
		tlsEnabled   bool
		allowInvalid bool
		expectedURI  string
	}{
		"tls disabled": {
			tlsEnabled:  false,
			expectedURI: baseURI,
		},
		"tls enabled": {
			tlsEnabled:   true,
			allowInvalid: false,
			expectedURI:  baseURI + tlsOpts,
		},
		"allow invalid certificates": {
			tlsEnabled:   true,
			allowInvalid: true,
			expectedURI:  baseURI + tlsOpts + "&tlsInsecure=true",
		},
		"crVersion before dedicated pbm certificate": {
			crVersion:   "1.23.0",
			tlsEnabled:  true,
			expectedURI: baseURI + "/?tls=true&tlsCertificateKeyFile=/tmp/tls.pem&tlsCAFile=/etc/mongodb-ssl/ca.crt&tlsInsecure=true",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			crVersion := tt.crVersion
			if crVersion == "" {
				crVersion = version.Version()
			}
			cr := &api.PerconaServerMongoDB{
				Name:      "cluster",
				Namespace: "ns",
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: crVersion,
					Replsets:  []*api.ReplsetSpec{{Name: "rs0"}},
					TLS:       &api.TLSSpec{AllowInvalidCertificates: &tt.allowInvalid},
				},
			}

			sslSecret := new(corev1.Secret)
			sans := tls.GetCertificateSans(cr)
			caCert, tlsCert, tlsKey, err := tls.Issue(sans)
			require.NoError(t, err)
			sslSecret.Data = map[string][]byte{
				"ca.crt":  caCert,
				"tls.crt": tlsCert,
				"tls.key": tlsKey,
			}

			assert.Equal(t, tt.expectedURI, BuildMongoDBURI(t.Context(), cr, tt.tlsEnabled, sslSecret))
		})
	}
}

func logStorageSpec(size string) *api.StorageSpec {
	return &api.StorageSpec{
		PersistentVolumeClaim: &api.PVCSpec{
			Labels:      map[string]string{"custom-label": "custom"},
			Annotations: map[string]string{"custom-annotation": "custom"},
			PersistentVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse(size),
					},
				},
			},
		},
	}
}

func TestLogStorageVersionGate(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		crVersion string
		storage   *api.StorageSpec
		disabled  bool
		want      bool
	}{
		"not configured":    {crVersion: version.Version(), storage: nil, want: false},
		"configured":        {crVersion: version.Version(), storage: logStorageSpec("2Gi"), want: true},
		"collector off":     {crVersion: version.Version(), storage: logStorageSpec("2Gi"), disabled: true, want: false},
		"ignored on 1.23.1": {crVersion: "1.23.1", storage: logStorageSpec("2Gi"), want: false},
		"ignored on 1.21.0": {crVersion: "1.21.0", storage: logStorageSpec("2Gi"), want: false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion: tt.crVersion,
					LogCollector: &api.LogCollectorSpec{
						Enabled: !tt.disabled,
					},
				},
			}

			assert.Equal(t, tt.want, api.LogPVC(cr, tt.storage) != nil)
		})
	}
}

func TestExtraPVC(t *testing.T) {
	t.Parallel()

	cr := &api.PerconaServerMongoDB{
		Name:      "test-cr",
		Namespace: "test-ns",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			LogCollector: &api.LogCollectorSpec{
				Enabled: true,
			},
		},
	}

	pvc := extraPVC(cr, config.MongodLogVolClaimName, api.LogPVC(cr, logStorageSpec("2Gi")))

	assert.Equal(t, config.MongodLogVolClaimName, pvc.Name)
	assert.Equal(t, "test-ns", pvc.Namespace)
	assert.Empty(t, pvc.Labels, "labels go to the PVCs through fixVolumeLabels, a template change would be rejected")
	assert.Empty(t, pvc.Annotations)
	assert.Equal(t, resource.MustParse("2Gi"), pvc.Spec.Resources.Requests[corev1.ResourceStorage])
}

func TestContainerLogVolumeMount(t *testing.T) {
	t.Parallel()

	logMount := corev1.VolumeMount{
		Name:      config.MongodLogVolClaimName,
		MountPath: config.MongodContainerDataLogsDir,
	}
	dataMount := corev1.VolumeMount{
		Name:      config.MongodDataVolClaimName,
		MountPath: config.MongodContainerDataDir,
	}

	pvcLogVol := config.MongodPVCLogVolume()

	tests := map[string]struct {
		logVolume *config.LogVolume
		wantMount bool
	}{
		"logs stay on the data volume": {
			logVolume: nil,
			wantMount: false,
		},
		"logs get a dedicated volume": {
			logVolume: &pvcLogVol,
			wantMount: true,
		},
	}

	allowInvalidCerts := true
	cr := &api.PerconaServerMongoDB{
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			Secrets:   &api.SecretsSpec{Users: "some-users"},
			TLS: &api.TLSSpec{
				Mode:                     api.TLSModePrefer,
				AllowInvalidCertificates: &allowInvalidCerts,
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, err := container(t.Context(), cr, containerFnParams{
				replset: &api.ReplsetSpec{
					Name:    "rs0",
					Storage: &api.MongodSpecStorage{},
				},
				name:          naming.ContainerMongod,
				livenessProbe: &api.LivenessProbeExtended{},
				logVolume:     tt.logVolume,
			})
			require.NoError(t, err)

			if tt.wantMount {
				assert.Contains(t, c.VolumeMounts, logMount)
			} else {
				assert.NotContains(t, c.VolumeMounts, logMount)
			}

			assert.Contains(t, c.VolumeMounts, dataMount)
		})
	}
}

func TestStatefulSpecLogStoragePerComponent(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		setStorage func(rs *api.ReplsetSpec)
		want       map[string]string
	}{
		"replset only": {
			setStorage: func(rs *api.ReplsetSpec) { rs.LogStorage = logStorageSpec("2Gi") },
			want:       map[string]string{naming.ComponentMongod: "2Gi"},
		},
		"hidden only": {
			setStorage: func(rs *api.ReplsetSpec) { rs.Hidden.LogStorage = logStorageSpec("1Gi") },
			want:       map[string]string{naming.ComponentHidden: "1Gi"},
		},
		"different size per component": {
			setStorage: func(rs *api.ReplsetSpec) {
				rs.LogStorage = logStorageSpec("2Gi")
				rs.NonVoting.LogStorage = logStorageSpec("3Gi")
				rs.Hidden.LogStorage = logStorageSpec("4Gi")
			},
			want: map[string]string{
				naming.ComponentMongod:    "2Gi",
				naming.ComponentNonVoting: "3Gi",
				naming.ComponentHidden:    "4Gi",
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR("test-cr", "test-ns")
			require.NoError(t, err)
			cr.Spec.LogCollector.Enabled = true
			cr.Spec.Unsafe.ReplsetSize = true
			cr.Spec.Backup.Enabled = false

			rs := cr.Spec.Replsets[0]
			rs.NonVoting.Enabled = true
			rs.Hidden.Enabled = true
			rs.Arbiter.Enabled = true
			rs.Arbiter.Size = 1
			tt.setStorage(rs)
			require.NoError(t, cr.CheckNSetDefaults(t.Context(), version.PlatformKubernetes))

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)
			require.Len(t, set.All(), 4, "mongod, arbiter, nonVoting and hidden")

			for _, group := range set.All() {
				component := group.Component
				spec, err := StatefulSpec(t.Context(), cr, rs, group, cr.Spec.InitImage, StatefulConfigParams{}, StatefulSpecSecretParams{})
				require.NoError(t, err, component)

				idx := slices.IndexFunc(spec.VolumeClaimTemplates, func(pvc corev1.PersistentVolumeClaim) bool {
					return pvc.Name == config.MongodLogVolClaimName
				})

				want, ok := tt.want[component]
				if !ok {
					assert.Equal(t, -1, idx, "%s must not get a log claim", component)
					continue
				}
				require.NotEqual(t, -1, idx, "%s must get a log claim", component)
				got := spec.VolumeClaimTemplates[idx].Spec.Resources.Requests[corev1.ResourceStorage]
				assert.Equal(t, want, got.String(), component)
			}
		})
	}
}

// TestStatefulSpecVPAResources covers what each group is sized from: a group
// that holds data takes the resources applied from its VPA recommendation, an
// arbiter keeps the declared ones even when status has an entry under its name.
func TestStatefulSpecVPAResources(t *testing.T) {
	t.Parallel()

	resources := func(cpu, memory string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpu),
			corev1.ResourceMemory: resource.MustParse(memory),
		}}
	}
	declared := resources("300m", "500M")
	applied := resources("2", "4Gi")

	tests := map[string]struct {
		topology func(rs *api.ReplsetSpec)
		// want maps the status key of every group to the resources it must get
		want map[string]corev1.ResourceRequirements
	}{
		"legacy": {
			topology: func(rs *api.ReplsetSpec) {
				rs.Size = new(int32(2))
				rs.Resources = declared
				rs.Arbiter.Enabled = true
				rs.Arbiter.Size = 1
				rs.Arbiter.Resources = declared
			},
			want: map[string]corev1.ResourceRequirements{
				"rs0":         applied,
				"rs0-arbiter": declared,
			},
		},
		"instances": {
			topology: func(rs *api.ReplsetSpec) {
				vol := rs.VolumeSpec
				rs.Size, rs.VolumeSpec = nil, nil
				rs.Instances = []api.InstanceSpec{
					{Name: "hot", Replicas: 2, VolumeSpec: vol, Resources: declared},
					{Name: "arb", Replicas: 1, Resources: declared,
						RSConfig: &api.MemberConfigSpec{ArbiterOnly: new(true)}},
				}
			},
			want: map[string]corev1.ResourceRequirements{
				"rs0-hot": applied,
				"rs0-arb": declared,
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr, err := readDefaultCR("test-cr", "test-ns")
			require.NoError(t, err)
			cr.Spec.Unsafe.ReplsetSize = true
			cr.Spec.Backup.Enabled = false
			cr.Spec.VPA = &api.VPASpec{Enabled: true, UpdateMode: api.VPAUpdateModeAuto}

			rs := cr.Spec.Replsets[0]
			tt.topology(rs)
			require.NoError(t, cr.CheckNSetDefaults(t.Context(), version.PlatformKubernetes))

			cr.Status.VPAStatus = map[string]api.VPAComponentStatus{}
			for key := range tt.want {
				cr.Status.VPAStatus[key] = api.VPAComponentStatus{Applied: applied.DeepCopy()}
			}

			set, err := membergroup.Resolve(cr, rs)
			require.NoError(t, err)
			require.Equal(t, len(tt.want), set.Len())

			for _, group := range set.All() {
				want, ok := tt.want[naming.GroupVPAStatusKey(cr, group.STSName)]
				require.True(t, ok, "no expectation for statefulset %s", group.STSName)

				spec, err := StatefulSpec(t.Context(), cr, rs, group, cr.Spec.InitImage, StatefulConfigParams{}, StatefulSpecSecretParams{})
				require.NoError(t, err)

				idx := slices.IndexFunc(spec.Template.Spec.Containers, func(c corev1.Container) bool { return c.Name == group.ContainerName })
				require.NotEqual(t, -1, idx, "no container %s", group.ContainerName)
				assert.Equal(t, want, spec.Template.Spec.Containers[idx].Resources, "statefulset %s", group.STSName)
			}
		})
	}
}

// TestStatefulSpecLegacyRoleFields covers the fields that a legacy non-voting
// or hidden role sets for itself. The arbiter has no such fields and takes the
// ones of the replset.
func TestStatefulSpecLegacyRoleFields(t *testing.T) {
	t.Parallel()

	probe := func(delay int32) *api.LivenessProbeExtended {
		return &api.LivenessProbeExtended{Probe: corev1.Probe{InitialDelaySeconds: delay}}
	}

	cr, err := readDefaultCR("test-cr", "test-ns")
	require.NoError(t, err)
	cr.Spec.Unsafe.ReplsetSize = true
	cr.Spec.Backup.Enabled = false

	rs := cr.Spec.Replsets[0]
	rs.Arbiter = api.Arbiter{Enabled: true, Size: 1}
	rs.NonVoting.Enabled, rs.NonVoting.Size = true, 1
	rs.Hidden.Enabled, rs.Hidden.Size = true, 1

	rs.LivenessProbe = probe(101)
	rs.NonVoting.LivenessProbe = probe(102)
	rs.Hidden.LivenessProbe = probe(103)
	rs.PodSecurityContext = &corev1.PodSecurityContext{RunAsUser: new(int64(201))}
	rs.NonVoting.PodSecurityContext = &corev1.PodSecurityContext{RunAsUser: new(int64(202))}
	rs.Hidden.PodSecurityContext = &corev1.PodSecurityContext{RunAsUser: new(int64(203))}
	rs.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: new(int64(301))}
	rs.NonVoting.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: new(int64(302))}
	rs.Hidden.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: new(int64(303))}
	require.NoError(t, cr.CheckNSetDefaults(t.Context(), version.PlatformKubernetes))

	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)

	for role, want := range map[string]struct {
		livenessDelay int32
		podUser       int64
		containerUser int64
	}{
		api.ReservedGroupMongod:    {101, 201, 301},
		api.ReservedGroupArbiter:   {101, 201, 301},
		api.ReservedGroupNonVoting: {102, 202, 302},
		api.ReservedGroupHidden:    {103, 203, 303},
	} {
		t.Run(role, func(t *testing.T) {
			group, ok := set.ByName(role)
			require.True(t, ok)

			spec, err := StatefulSpec(t.Context(), cr, rs, group, cr.Spec.InitImage, StatefulConfigParams{}, StatefulSpecSecretParams{})
			require.NoError(t, err)

			podSpec := spec.Template.Spec
			idx := slices.IndexFunc(podSpec.Containers, func(c corev1.Container) bool { return c.Name == group.ContainerName })
			require.NotEqual(t, -1, idx, "no container %s", group.ContainerName)

			assert.Equal(t, want.livenessDelay, podSpec.Containers[idx].LivenessProbe.InitialDelaySeconds)
			assert.Equal(t, want.podUser, *podSpec.SecurityContext.RunAsUser)
			assert.Equal(t, want.containerUser, *podSpec.Containers[idx].SecurityContext.RunAsUser)
		})
	}
}

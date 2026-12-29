package perconaservermongodbrestore

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestUpdateStatefulSetForPhysicalRestore(t *testing.T) {
	t.Parallel()

	nonRoot := true
	allowPrivEsc := false
	initSC := &corev1.SecurityContext{
		RunAsNonRoot:             &nonRoot,
		AllowPrivilegeEscalation: &allowPrivEsc,
	}

	const (
		uriBase = "mongodb://$(PBM_AGENT_MONGODB_USERNAME):$(PBM_AGENT_MONGODB_PASSWORD)@localhost:$(PBM_MONGODB_PORT)"
		uriTLS  = uriBase + "/?tls=true&tlsCertificateKeyFile=/tmp/pbm-tls.pem&tlsCAFile=/etc/mongodb-ssl/ca.crt"
	)

	tests := []struct {
		name                string
		crVersion           string
		backupVersion       string
		storages            map[string]psmdbv1.BackupStorageSpec
		tlsMode             psmdbv1.TLSMode
		tlsInsecure         bool
		clusterInitSC       *corev1.SecurityContext
		wantPbmInitSC       *corev1.SecurityContext
		wantAWSChecksumEnvs bool
		wantPBMTLS          bool
		wantCABundle        bool
		wantURI             string
	}{
		{
			name:                "latest_version_with_InitContainerSecurityContext",
			crVersion:           version.Version(),
			backupVersion:       "2.11.0",
			storages:            s3CompatibleOSSStorage(),
			clusterInitSC:       initSC,
			wantPbmInitSC:       initSC,
			wantAWSChecksumEnvs: true,
			wantPBMTLS:          true,
			wantURI:             uriTLS,
		},
		{
			name:                "latest_version_without_InitContainerSecurityContext",
			crVersion:           version.Version(),
			backupVersion:       "2.12.0",
			storages:            s3CompatibleOSSStorage(),
			clusterInitSC:       nil,
			wantPbmInitSC:       nil,
			wantAWSChecksumEnvs: false,
			wantPBMTLS:          true,
			wantURI:             uriTLS,
		},
		{
			name:                "latest_version_with_regular_s3",
			crVersion:           version.Version(),
			backupVersion:       "2.11.0",
			storages:            regularS3Storage(),
			clusterInitSC:       nil,
			wantPbmInitSC:       nil,
			wantAWSChecksumEnvs: false,
			wantPBMTLS:          true,
			wantURI:             uriTLS,
		},
		{
			name:          "latest_version_with_minio_ca_bundle",
			crVersion:     version.Version(),
			backupVersion: "2.12.0",
			storages:      minioCABundleStorage(),
			tlsInsecure:   true,
			wantPBMTLS:    true,
			wantCABundle:  true,
			wantURI:       uriTLS + "&tlsInsecure=true",
		},
		{
			name:          "latest_version_tls_disabled",
			crVersion:     version.Version(),
			backupVersion: "2.12.0",
			storages:      regularS3Storage(),
			tlsMode:       psmdbv1.TLSModeDisabled,
			wantURI:       uriBase,
		},
		{
			name:                "1_22_with_InitContainerSecurityContext_ignored",
			crVersion:           "1.22.0",
			backupVersion:       "2.11.0",
			storages:            s3CompatibleOSSStorage(),
			tlsInsecure:         true,
			clusterInitSC:       initSC,
			wantPbmInitSC:       nil,
			wantAWSChecksumEnvs: false,
			wantURI:             uriBase + "/?tls=true&tlsCertificateKeyFile=/tmp/tls.pem&tlsCAFile=/etc/mongodb-ssl/ca.crt&tlsInsecure=true",
		},
		{
			name:                "1_22_without_InitContainerSecurityContext",
			crVersion:           "1.22.0",
			backupVersion:       "2.11.0",
			storages:            s3CompatibleOSSStorage(),
			tlsInsecure:         true,
			clusterInitSC:       nil,
			wantPbmInitSC:       nil,
			wantAWSChecksumEnvs: false,
			wantURI:             uriBase + "/?tls=true&tlsCertificateKeyFile=/tmp/tls.pem&tlsCAFile=/etc/mongodb-ssl/ca.crt&tlsInsecure=true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			tlsMode := tt.tlsMode
			if tlsMode == "" {
				tlsMode = psmdbv1.TLSModePrefer
			}
			extraMount := corev1.VolumeMount{Name: "extra-volume", MountPath: "/extra"}
			cluster := &psmdbv1.PerconaServerMongoDB{
				Name:      "my-cluster",
				Namespace: "default",
				Spec: psmdbv1.PerconaServerMongoDBSpec{
					CRVersion: tt.crVersion,
					Backup: psmdbv1.BackupSpec{
						Image:        "percona/percona-backup-mongodb:latest",
						Storages:     tt.storages,
						VolumeMounts: []corev1.VolumeMount{extraMount},
					},
					TLS: &psmdbv1.TLSSpec{
						Mode:                     tlsMode,
						AllowInvalidCertificates: new(tt.tlsInsecure),
					},
					ImagePullPolicy: corev1.PullIfNotPresent,
					Secrets: &psmdbv1.SecretsSpec{
						Users: "users-secret",
						SSL:   "ssl-secret",
					},
					InitContainerSecurityContext: tt.clusterInitSC,
				},
				Status: psmdbv1.PerconaServerMongoDBStatus{
					BackupVersion: tt.backupVersion,
				},
			}

			sts := &appsv1.StatefulSet{
				Name:      "my-cluster-rs0",
				Namespace: "default",
				Spec: appsv1.StatefulSetSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "my-cluster"},
					},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{"app": "my-cluster"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "mongod",
									Image: "percona/percona-server-mongodb:latest",
									VolumeMounts: []corev1.VolumeMount{
										{Name: config.MongodDataVolClaimName, MountPath: config.MongodContainerDataDir},
										{Name: config.MongodJournalVolClaimName, MountPath: config.MongodContainerJournalDir},
										{Name: config.MongodLogVolClaimName, MountPath: config.MongodContainerDataLogsDir},
									},
								},
								{
									Name:  naming.ContainerBackupAgent,
									Image: "percona/percona-backup-agent:latest",
								},
							},
						},
					},
				},
			}

			caCert, tlsCert, tlsKey, err := tls.Issue(tls.GetCertificateSans(cluster))
			require.NoError(t, err)

			secretTLS := &corev1.Secret{
				Name:      cluster.Spec.Secrets.SSL,
				Namespace: cluster.Namespace,
				Data: map[string][]byte{
					"ca.crt":  caCert,
					"tls.crt": tlsCert,
					"tls.key": tlsKey,
				},
			}

			r := fakeReconciler(cluster, sts, secretTLS)
			namespacedName := types.NamespacedName{
				Name:      sts.Name,
				Namespace: sts.Namespace,
			}
			group := membergroup.Group{
				STSName:       sts.Name,
				ContainerName: naming.ContainerMongod,
			}

			err = r.updateStatefulSetForPhysicalRestore(ctx, cluster, namespacedName, group, 27018)
			assert.NoError(t, err)

			updatedSTS := &appsv1.StatefulSet{}
			err = r.client.Get(ctx, namespacedName, updatedSTS)
			assert.NoError(t, err)

			assert.Equal(t, "true", updatedSTS.Annotations[psmdbv1.AnnotationRestoreInProgress])
			assert.Equal(t, "true", updatedSTS.Spec.Template.Annotations[psmdbv1.AnnotationRestoreInProgress])

			for _, c := range updatedSTS.Spec.Template.Spec.Containers {
				assert.NotEqual(t, naming.ContainerBackupAgent, c.Name)
			}

			var pbmInit *corev1.Container
			for i := range updatedSTS.Spec.Template.Spec.InitContainers {
				if updatedSTS.Spec.Template.Spec.InitContainers[i].Name == "pbm-init" {
					pbmInit = &updatedSTS.Spec.Template.Spec.InitContainers[i]
					break
				}
			}
			assert.NotNil(t, pbmInit)
			assert.Equal(t, tt.wantPbmInitSC, pbmInit.SecurityContext)

			mongod := updatedSTS.Spec.Template.Spec.Containers[0]
			assert.Equal(t, "/opt/percona/physical-restore-ps-entry.sh", mongod.Command[0])

			assert.Contains(t, updatedSTS.Spec.Template.Spec.Volumes, corev1.Volume{
				Name:   "pbm-config",
				Secret: &corev1.SecretVolumeSource{SecretName: "my-cluster-pbm-config"},
			})
			assert.Contains(t, mongod.VolumeMounts, corev1.VolumeMount{Name: "pbm-config", MountPath: "/etc/pbm/", ReadOnly: true})
			assert.Contains(t, mongod.VolumeMounts, extraMount)
			assert.True(t,
				slices.ContainsFunc(mongod.VolumeMounts, func(c corev1.VolumeMount) bool {
					return c.Name == config.MongodDataVolClaimName
				}))
			assert.False(t,
				slices.ContainsFunc(mongod.VolumeMounts, func(c corev1.VolumeMount) bool {
					return c.Name == config.MongodJournalVolClaimName || c.Name == config.MongodLogVolClaimName
				}))

			pbmTLSMount := corev1.VolumeMount{Name: naming.PBMClientTLSVolumeName, MountPath: naming.PBMClientTLSDirectory, ReadOnly: true}
			pbmTLSDirEnv := corev1.EnvVar{Name: "PBM_AGENT_TLS_DIR", Value: naming.PBMClientTLSDirectory}
			hasPBMTLSVolume := slices.ContainsFunc(updatedSTS.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
				return v.Name == naming.PBMClientTLSVolumeName && v.Secret != nil && v.Secret.SecretName == "my-cluster-pbm"
			})
			assert.Equal(t, tt.wantPBMTLS, hasPBMTLSVolume)
			assertContains(t, tt.wantPBMTLS, mongod.VolumeMounts, pbmTLSMount)
			assert.Equal(t, tt.wantPBMTLS, slices.Contains(mongod.Env, pbmTLSDirEnv))

			assert.Equal(t, tt.wantAWSChecksumEnvs,
				slices.ContainsFunc(mongod.Env, func(e corev1.EnvVar) bool {
					return e.Name == "AWS_REQUEST_CHECKSUM_CALCULATION" && e.Value == "when_required"
				}))
			assert.Equal(t, tt.wantAWSChecksumEnvs,
				slices.ContainsFunc(mongod.Env, func(e corev1.EnvVar) bool {
					return e.Name == "AWS_RESPONSE_CHECKSUM_VALIDATION" && e.Value == "when_required"
				}))

			assert.Contains(t, mongod.Env, corev1.EnvVar{Name: "PBM_AGENT_TLS_ENABLED", Value: strconv.FormatBool(tlsMode != psmdbv1.TLSModeDisabled)})
			assert.Contains(t, mongod.Env, corev1.EnvVar{Name: "PBM_MONGODB_PORT", Value: "27018"})

			caMounts := []corev1.VolumeMount{
				{Name: naming.BackupStorageCAInputVolumeName, MountPath: "/etc/s3/certs-in", ReadOnly: true},
				{Name: naming.BackupStorageCAFileVolumeName, MountPath: "/etc/s3/certs"},
			}
			for _, m := range caMounts {
				assertContains(t, tt.wantCABundle, mongod.VolumeMounts, m)
			}

			// PBM_MONGODB_URI references other variables, so only SSL_CERT_FILE may follow it
			env := mongod.Env
			if tt.wantCABundle {
				assert.Equal(t, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: "/etc/s3/certs/ca-bundle.crt"}, env[len(env)-1])
				env = env[:len(env)-1]
			}
			assert.False(t, slices.ContainsFunc(env, func(e corev1.EnvVar) bool { return e.Name == "SSL_CERT_FILE" }))
			assert.Equal(t, corev1.EnvVar{Name: "PBM_MONGODB_URI", Value: tt.wantURI}, env[len(env)-1])
		})
	}
}

func assertContains(t *testing.T, want bool, list, elem any) {
	t.Helper()

	if want {
		assert.Contains(t, list, elem)
	} else {
		assert.NotContains(t, list, elem)
	}
}

func TestPrepareStatefulSetsForPhysicalRestore(t *testing.T) {
	t.Parallel()

	const ns = "default"

	tests := map[string]struct {
		sharded      bool
		wantPrepared []string
		wantShutdown []string
		wantSkipped  []string
	}{
		"replset with non-voting and arbiter": {
			wantPrepared: []string{"my-cluster-rs0", "my-cluster-rs0-nv"},
			wantShutdown: []string{"my-cluster-rs0-arbiter"},
		},
		"sharded": {
			sharded:      true,
			wantPrepared: []string{"my-cluster-cfg", "my-cluster-rs0", "my-cluster-rs0-nv"},
			wantShutdown: []string{"my-cluster-rs0-arbiter"},
			wantSkipped:  []string{"my-cluster-mongos"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cluster := &psmdbv1.PerconaServerMongoDB{
				Name:      "my-cluster",
				Namespace: ns,
				Spec: psmdbv1.PerconaServerMongoDBSpec{
					CRVersion: version.Version(),
					Backup:    psmdbv1.BackupSpec{Image: "percona/percona-backup-mongodb:latest"},
					TLS:       &psmdbv1.TLSSpec{Mode: psmdbv1.TLSModeDisabled},
					Secrets:   &psmdbv1.SecretsSpec{Users: "users-secret"},
					Replsets: []*psmdbv1.ReplsetSpec{{
						Name:      "rs0",
						Size:      new(int32(3)),
						NonVoting: psmdbv1.NonVotingSpec{Enabled: true, Size: 1},
						Arbiter:   psmdbv1.Arbiter{Enabled: true, Size: 1},
					}},
				},
			}
			if tt.sharded {
				cluster.Spec.Sharding = psmdbv1.Sharding{
					Enabled:          true,
					ConfigsvrReplSet: &psmdbv1.ReplsetSpec{Name: psmdbv1.ConfigReplSetName, Size: new(int32(3))},
				}
			}

			container := func(sts string) string {
				switch {
				case strings.HasSuffix(sts, "-nv"):
					return naming.ContainerNonVoting
				case strings.HasSuffix(sts, "-arbiter"):
					return naming.ContainerArbiter
				}
				return naming.ContainerMongod
			}

			objs := []client.Object{cluster}
			for _, name := range slices.Concat(tt.wantPrepared, tt.wantShutdown, tt.wantSkipped) {
				objs = append(objs, &appsv1.StatefulSet{
					Name:      name,
					Namespace: ns,
					Spec: appsv1.StatefulSetSpec{
						Replicas: new(int32(3)),
						Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"sts": name}},
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: container(name)},
									{Name: naming.ContainerBackupAgent},
								},
							},
						},
					},
				})
			}
			r := fakeReconciler(objs...)

			done, err := r.prepareStatefulSetsForPhysicalRestore(t.Context(), cluster)
			require.NoError(t, err)
			assert.True(t, done)

			get := func(name string) *appsv1.StatefulSet {
				sts := new(appsv1.StatefulSet)
				require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Name: name, Namespace: ns}, sts))
				return sts
			}
			containerNames := func(sts *appsv1.StatefulSet) []string {
				var names []string
				for _, c := range sts.Spec.Template.Spec.Containers {
					names = append(names, c.Name)
				}
				return names
			}

			for _, name := range tt.wantPrepared {
				sts := get(name)
				assert.Equal(t, "true", sts.Annotations[psmdbv1.AnnotationRestoreInProgress], name)
				assert.Equal(t, []string{container(name)}, containerNames(sts), name)
				assert.Equal(t, int32(3), *sts.Spec.Replicas, name)
			}
			for _, name := range tt.wantShutdown {
				sts := get(name)
				assert.Equal(t, "true", sts.Annotations[psmdbv1.AnnotationRestoreInProgress], name)
				assert.Equal(t, int32(0), *sts.Spec.Replicas, name)
			}
			for _, name := range tt.wantSkipped {
				sts := get(name)
				assert.NotContains(t, sts.Annotations, psmdbv1.AnnotationRestoreInProgress, name)
				assert.Equal(t, int32(3), *sts.Spec.Replicas, name)
				assert.Contains(t, containerNames(sts), naming.ContainerBackupAgent, name)
			}
		})
	}
}

func s3CompatibleOSSStorage() map[string]psmdbv1.BackupStorageSpec {
	return map[string]psmdbv1.BackupStorageSpec{
		"oss-s3": {
			Type: psmdbv1.BackupStorageS3,
			S3: psmdbv1.BackupStorageS3Spec{
				EndpointURL: "https://s3.oss-eu-central-1.aliyuncs.com",
			},
		},
	}
}

func minioCABundleStorage() map[string]psmdbv1.BackupStorageSpec {
	return map[string]psmdbv1.BackupStorageSpec{
		"minio": {
			Type: psmdbv1.BackupStorageMinio,
			Minio: psmdbv1.BackupStorageMinioSpec{
				CABundle: &corev1.SecretKeySelector{Name: "minio-ca"},
			},
		},
	}
}

func regularS3Storage() map[string]psmdbv1.BackupStorageSpec {
	return map[string]psmdbv1.BackupStorageSpec{
		"s3": {
			Type: psmdbv1.BackupStorageS3,
			S3: psmdbv1.BackupStorageS3Spec{
				EndpointURL: "https://s3.amazonaws.com",
			},
		},
	}
}

func TestUpdateKnownFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a    map[string]any
		b    map[string]any
		want map[string]any
	}{
		{
			name: "updates value of existing field",
			a:    map[string]any{"compression": "gzip"},
			b:    map[string]any{"compression": "s2"},
			want: map[string]any{"compression": "s2"},
		},
		{
			name: "ignores field that does not exist in a",
			a:    map[string]any{"compression": "gzip"},
			b:    map[string]any{"compression": "s2", "newField": "value"},
			want: map[string]any{"compression": "s2"},
		},
		{
			name: "keeps field of a that is absent from b",
			a:    map[string]any{"compression": "gzip", "level": 6},
			b:    map[string]any{"compression": "s2"},
			want: map[string]any{"compression": "s2", "level": 6},
		},
		{
			name: "recurses into nested maps and ignores unknown nested fields",
			a: map[string]any{
				"storage": map[string]any{
					"type": "s3",
					"s3": map[string]any{
						"bucket": "old-bucket",
						"region": "us-east-1",
					},
				},
			},
			b: map[string]any{
				"storage": map[string]any{
					"type": "s3",
					"s3": map[string]any{
						"bucket":         "new-bucket",
						"region":         "us-east-1",
						"maxUploadParts": 10000,
					},
				},
			},
			want: map[string]any{
				"storage": map[string]any{
					"type": "s3",
					"s3": map[string]any{
						"bucket": "new-bucket",
						"region": "us-east-1",
					},
				},
			},
		},
		{
			name: "overrides when a value is a map but b value is scalar",
			a:    map[string]any{"restore": map[string]any{"numInsertionWorkers": 1}},
			b:    map[string]any{"restore": "scalar"},
			want: map[string]any{"restore": "scalar"},
		},
		{
			name: "overrides when a value is scalar but b value is a map",
			a:    map[string]any{"restore": "scalar"},
			b:    map[string]any{"restore": map[string]any{"numInsertionWorkers": 1}},
			want: map[string]any{"restore": map[string]any{"numInsertionWorkers": 1}},
		},
		{
			name: "empty b returns copy of a",
			a:    map[string]any{"compression": "gzip"},
			b:    map[string]any{},
			want: map[string]any{"compression": "gzip"},
		},
		{
			name: "empty a ignores everything in b",
			a:    map[string]any{},
			b:    map[string]any{"compression": "s2"},
			want: map[string]any{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := updateKnownFields(tt.a, tt.b)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestUpdateKnownFieldsDoesNotMutateInputs(t *testing.T) {
	t.Parallel()

	a := map[string]any{
		"storage": map[string]any{
			"s3": map[string]any{"bucket": "old-bucket"},
		},
	}
	b := map[string]any{
		"storage": map[string]any{
			"s3": map[string]any{"bucket": "new-bucket", "region": "us-east-1"},
		},
	}

	_ = updateKnownFields(a, b)

	assert.Equal(t, "old-bucket", a["storage"].(map[string]any)["s3"].(map[string]any)["bucket"])
	assert.NotContains(t, a["storage"].(map[string]any)["s3"].(map[string]any), "region")
	assert.Equal(t, "new-bucket", b["storage"].(map[string]any)["s3"].(map[string]any)["bucket"])
}

func TestIsTransientNetworkError(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		err  error
		want bool
	}{
		"api server dial timeout": {
			err:  errors.New(`describe restore stderr:  stdout: : error sending request: Post "https://34.118.224.1:443/api/v1/namespaces/ns/pods/some-name-rs0-0/exec": dial tcp 34.118.224.1:443: connect: connection timed out`),
			want: true,
		},
		"connection reset": {
			err:  errors.New("read tcp 10.0.0.1:1234->10.0.0.2:443: read: connection reset by peer"),
			want: true,
		},
		"connection refused": {
			err:  errors.New("dial tcp 10.0.0.2:443: connect: connection refused"),
			want: true,
		},
		"i/o timeout": {
			err:  errors.New("dial tcp 10.0.0.2:443: i/o timeout"),
			want: true,
		},
		"tls handshake timeout": {
			err:  errors.New("net/http: TLS handshake timeout"),
			want: true,
		},
		"kubelet unreachable": {
			err:  errors.New("error dialing backend: dial tcp 10.0.0.3:10250: connect: no route to host"),
			want: true,
		},
		"exec upgrade failure": {
			err:  errors.New("unable to upgrade connection: container not found"),
			want: true,
		},
		"pbm error": {
			err:  errors.New("describe restore stderr: Error: get restore meta: not found stdout: "),
			want: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, isTransientNetworkError(tt.err))
		})
	}
}

func TestIsContainerUnavailableError(t *testing.T) {
	tests := map[string]struct {
		err  error
		want bool
	}{
		"container not created": {
			err:  errors.New("container is not created or running"),
			want: true,
		},
		"container not found": {
			err:  errors.New("container not found (\"mongod\")"),
			want: true,
		},
		"container stopped": {
			err:  errors.New(`describe restore stderr:  stdout: : Internal error occurred: error executing command in container: failed to exec in container: failed to start exec "5611bd31": OCI runtime exec failed: exec failed: cannot exec in a stopped container`),
			want: true,
		},
		"container killed during exec": {
			err:  errors.New("describe restore stderr:  stdout: : command terminated with exit code 137"),
			want: true,
		},
		"pbm error": {
			err:  errors.New("describe restore stderr: Error: get restore meta: not found stdout: "),
			want: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, isContainerUnavailableError(tt.err))
		})
	}
}

func TestCheckStatefulSetForPhysicalRestore(t *testing.T) {
	t.Parallel()

	const ns = "some-ns"

	cluster := &psmdbv1.PerconaServerMongoDB{
		Name:      "some-name",
		Namespace: ns,
	}
	rs := &psmdbv1.ReplsetSpec{Name: "rs0"}
	ls := naming.RSLabels(cluster, rs)
	ls[naming.LabelKubernetesComponent] = naming.ComponentMongod

	newSts := func() *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			Name:       naming.MongodStatefulSetName(cluster, rs),
			Namespace:  ns,
			Generation: 2,
			Annotations: map[string]string{
				psmdbv1.AnnotationRestoreInProgress: "true",
			},
			Spec: appsv1.StatefulSetSpec{
				Replicas: new(int32(3)),
				Selector: &metav1.LabelSelector{MatchLabels: ls},
			},
			Status: appsv1.StatefulSetStatus{
				ObservedGeneration: 2,
				Replicas:           3,
				ReadyReplicas:      3,
				UpdateRevision:     "rev-2",
			},
		}
	}
	newPod := func(i int) *corev1.Pod {
		labels := maps.Clone(ls)
		labels["controller-revision-hash"] = "rev-2"
		return &corev1.Pod{
			Name:      fmt.Sprintf("%s-%d", naming.MongodStatefulSetName(cluster, rs), i),
			Namespace: ns,
			Labels:    labels,
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: naming.ComponentMongod}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				},
			},
		}
	}

	tests := map[string]struct {
		modify    func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod
		wantReady bool
	}{
		"ready": {
			wantReady: true,
		},
		"restore annotation missing": {
			modify: func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod {
				sts.Annotations = nil
				return pods
			},
		},
		"not all replicas ready": {
			modify: func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod {
				sts.Status.ReadyReplicas = 2
				return pods
			},
		},
		"statefulset spec change not observed yet": {
			modify: func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod {
				sts.Status.ObservedGeneration = 1
				return pods
			},
		},
		"pod not created yet": {
			modify: func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod {
				return pods[:2]
			},
		},
		"pod has old revision": {
			modify: func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod {
				pods[1].Labels["controller-revision-hash"] = "rev-1"
				return pods
			},
		},
		"pod is not ready": {
			modify: func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod {
				pods[2].Status.Conditions = nil
				return pods
			},
		},
		"pod still has backup-agent container": {
			modify: func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod {
				pods[0].Spec.Containers = append(pods[0].Spec.Containers, corev1.Container{Name: naming.ContainerBackupAgent})
				return pods
			},
		},
		"pods of other statefulsets are ignored": {
			modify: func(sts *appsv1.StatefulSet, pods []*corev1.Pod) []*corev1.Pod {
				other := newPod(0)
				other.Name = naming.NonVotingStatefulSetName(cluster, rs) + "-0"
				other.Labels[naming.LabelKubernetesComponent] = naming.ComponentNonVoting
				other.Labels["controller-revision-hash"] = "other-rev"
				other.Status.Conditions = nil
				return append(pods, other)
			},
			wantReady: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			sts := newSts()
			pods := []*corev1.Pod{newPod(0), newPod(1), newPod(2)}
			if tt.modify != nil {
				pods = tt.modify(sts, pods)
			}

			objs := []client.Object{cluster, sts}
			for _, pod := range pods {
				objs = append(objs, pod)
			}
			r := fakeReconciler(objs...)

			ready, err := r.checkStatefulSetForPhysicalRestore(t.Context(), cluster, rs, membergroup.Group{STSName: naming.MongodStatefulSetName(cluster, rs), ContainerName: naming.ContainerMongod})
			require.NoError(t, err)
			assert.Equal(t, tt.wantReady, ready)
		})
	}
}

func TestTerminateStatefulSetPods(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		observedGeneration int64
		updateRevision     string
		wantTerminated     bool
	}{
		"status not observed waits": {
			observedGeneration: 1,
			updateRevision:     "old-revision",
		},
		"status observed deletes pods": {
			observedGeneration: 2,
			updateRevision:     "restore-revision",
			wantTerminated:     true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			labels := map[string]string{naming.LabelKubernetesReplset: "rs0"}
			sts := &appsv1.StatefulSet{
				Name: "my-cluster-rs0", Namespace: "default", Generation: 2,
				Spec: appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: tt.observedGeneration,
					UpdateRevision:     tt.updateRevision,
				},
			}
			podLabels := maps.Clone(labels)
			podLabels["controller-revision-hash"] = "old-revision"
			pod := &corev1.Pod{Name: "my-cluster-rs0-0", Namespace: "default", Labels: podLabels}

			r := fakeReconciler(sts, pod)

			terminated, err := r.terminateStatefulSetPods(t.Context(), client.ObjectKeyFromObject(sts), false)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTerminated, terminated)

			pods := &corev1.PodList{}
			require.NoError(t, r.client.List(t.Context(), pods))
			assert.Equal(t, tt.wantTerminated, len(pods.Items) == 0)
		})
	}
}

func TestStatefulSetsPreparedForRestore(t *testing.T) {
	t.Parallel()

	annotated := func(name string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			Name:        name,
			Namespace:   "default",
			Annotations: map[string]string{psmdbv1.AnnotationRestoreInProgress: "true"},
		}
	}
	plain := func(name string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{Name: name, Namespace: "default"}
	}

	legacy := &psmdbv1.PerconaServerMongoDB{
		Name:      "my-cluster",
		Namespace: "default",
		Spec: psmdbv1.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			Replsets:  []*psmdbv1.ReplsetSpec{{Name: "rs0", Size: new(int32(3))}},
		},
	}

	// No group is named mongod, so there is no my-cluster-rs0 statefulset at all.
	instances := &psmdbv1.PerconaServerMongoDB{
		Name:      "my-cluster",
		Namespace: "default",
		Spec: psmdbv1.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			Replsets: []*psmdbv1.ReplsetSpec{{
				Name: "rs0",
				Instances: []psmdbv1.InstanceSpec{
					{Name: "hot", Replicas: 3},
					{Name: "arb", Replicas: 1, RSConfig: &psmdbv1.MemberConfigSpec{ArbiterOnly: new(true)}},
				},
			}},
		},
	}
	rs := instances.Spec.Replsets[0]
	hot := naming.GroupStatefulSetName(instances, rs, "hot")
	arb := naming.GroupStatefulSetName(instances, rs, "arb")

	tests := map[string]struct {
		cluster *psmdbv1.PerconaServerMongoDB
		objs    []client.Object
		want    bool
	}{
		"legacy, not prepared": {
			cluster: legacy,
			objs:    []client.Object{plain("my-cluster-rs0")},
		},
		"legacy, prepared": {
			cluster: legacy,
			objs:    []client.Object{annotated("my-cluster-rs0")},
			want:    true,
		},
		"instances, no statefulset yet": {
			cluster: instances,
		},
		"instances, not prepared": {
			cluster: instances,
			objs:    []client.Object{plain(hot), plain(arb)},
		},
		"instances, data group prepared": {
			cluster: instances,
			objs:    []client.Object{annotated(hot), plain(arb)},
			want:    true,
		},
		"instances, only the arbiter shut down so far": {
			cluster: instances,
			objs:    []client.Object{plain(hot), annotated(arb)},
			want:    true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := fakeReconciler(tt.objs...)

			got, err := r.statefulSetsPreparedForRestore(t.Context(), tt.cluster)
			require.NoError(t, err, "a missing <cluster>-<rs> statefulset must not fail a Waiting restore")
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRestorePod(t *testing.T) {
	t.Parallel()

	cluster := &psmdbv1.PerconaServerMongoDB{
		Name:      "my-cluster",
		Namespace: "default",
		Spec: psmdbv1.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			Replsets: []*psmdbv1.ReplsetSpec{{
				Name:      "rs0",
				Size:      new(int32(2)),
				NonVoting: psmdbv1.NonVotingSpec{Enabled: true, Size: 1},
			}},
		},
	}
	rs := cluster.Spec.Replsets[0]

	groupPod := func(stsName, container string, ls map[string]string, ordinal string, running, ready bool) *corev1.Pod {
		p := &corev1.Pod{
			Name:      stsName + "-" + ordinal,
			Namespace: "default",
			Labels:    ls,
		}
		p.Labels[appsv1.PodIndexLabel] = ordinal
		p.Status.Phase = corev1.PodRunning
		state := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		if running {
			state = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: container, State: state, Ready: ready}}
		if ready {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}}
		}
		return p
	}
	pod := func(ordinal string, running, ready bool) *corev1.Pod {
		return groupPod("my-cluster-rs0", naming.ContainerMongod, naming.MongodLabels(cluster, rs), ordinal, running, ready)
	}
	nvPod := func(running, ready bool) *corev1.Pod {
		return groupPod("my-cluster-rs0-nv", naming.ContainerNonVoting, naming.NonVotingLabels(cluster, rs), "0", running, ready)
	}
	terminating := func(p *corev1.Pod) *corev1.Pod {
		p.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		p.Finalizers = []string{"test/keep"}
		return p
	}

	withBackupAgent := func(p *corev1.Pod, running bool) *corev1.Pod {
		p.Spec.Containers = []corev1.Container{{Name: naming.ContainerMongod}, {Name: naming.ContainerBackupAgent}}
		status := corev1.ContainerStatus{Name: naming.ContainerBackupAgent}
		if running {
			status.State.Running = &corev1.ContainerStateRunning{}
		}
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, status)
		return p
	}

	tests := map[string]struct {
		pods          []client.Object
		want          string
		wantContainer string // mongod if empty
	}{
		"first ready pod": {
			pods: []client.Object{pod("0", true, true), pod("1", true, true)},
			want: "my-cluster-rs0-0",
		},
		"a ready pod is preferred over a running one": {
			pods: []client.Object{pod("0", true, false), pod("1", true, true)},
			want: "my-cluster-rs0-1",
		},
		// PBM stops mongod during a restore, which fails a custom readiness probe
		"no pod is ready, first running container": {
			pods: []client.Object{pod("0", false, false), pod("1", true, false)},
			want: "my-cluster-rs0-1",
		},
		"no pod is ready, lowest ordinal of the running ones": {
			pods: []client.Object{pod("0", true, false), pod("1", true, false)},
			want: "my-cluster-rs0-0",
		},
		"a ready pod of a later group is preferred over a running one": {
			pods:          []client.Object{pod("0", true, false), nvPod(true, true)},
			want:          "my-cluster-rs0-nv-0",
			wantContainer: naming.ContainerNonVoting,
		},
		"only a later group has a running container": {
			pods:          []client.Object{pod("0", false, false), nvPod(true, false)},
			want:          "my-cluster-rs0-nv-0",
			wantContainer: naming.ContainerNonVoting,
		},
		// before the statefulsets are prepared, PBM commands run in the backup agent
		"no pod is ready, first running backup agent": {
			pods: []client.Object{
				withBackupAgent(pod("0", true, false), false),
				withBackupAgent(pod("1", true, false), true),
			},
			want: "my-cluster-rs0-1",
		},
		"terminating pod is not used": {
			pods: []client.Object{terminating(pod("0", true, false))},
		},
		"no running container": {
			pods: []client.Object{pod("0", false, false)},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, group, err := fakeReconciler(tt.pods...).restorePod(t.Context(), cluster, rs)
			if tt.want == "" {
				require.ErrorIs(t, err, errNoRunningDataBearingPod)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Name)
			assert.Equal(t, cmp.Or(tt.wantContainer, naming.ContainerMongod), group.ContainerName)
		})
	}
}

package logcollector

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/logcollector/logrotate"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestContainers(t *testing.T) {
	t.Parallel()

	testEnvVar := []corev1.EnvVar{
		{Name: "TEST_ENV1", Value: "test-value1"},
	}
	testEnvFrom := []corev1.EnvFromSource{
		{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				Name: "test-configmap",
			},
		},
	}
	testLogRotate := &api.LogRotateSpec{
		Configuration: "my-logrotate-config",
		ExtraConfig: corev1.LocalObjectReference{
			Name: "my-logrotate-extra-config",
		},
		Schedule: "0 0 * * *",
	}
	tests := map[string]struct {
		crVersion              string
		tls                    *api.TLSSpec
		logCollector           *api.LogCollectorSpec
		logRotate              *api.LogRotateSpec
		secrets                *corev1.Secret
		expectedContainerNames []string
		expectedContainers     []corev1.Container
		expectedErr            error
	}{
		"nil logcollector": {
			logCollector: nil,
		},
		"logcollector disabled": {
			logCollector: &api.LogCollectorSpec{
				Enabled: false,
			},
		},
		"logcollector enabled": {
			logCollector: &api.LogCollectorSpec{
				Enabled:         true,
				Image:           "log-test-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
			},
			expectedContainerNames: []string{"logs", "logrotate"},
			expectedContainers:     expectedContainers("", nil, nil, nil, new(true), false),
		},
		"logcollector enabled with invalid certificates allowed": {
			tls: &api.TLSSpec{Mode: api.TLSModeRequire, AllowInvalidCertificates: new(true)},
			logCollector: &api.LogCollectorSpec{
				Enabled:         true,
				Image:           "log-test-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
			},
			expectedContainerNames: []string{"logs", "logrotate"},
			expectedContainers:     expectedContainers("", nil, nil, nil, new(true), true),
		},
		"logcollector enabled with invalid certificates disallowed": {
			tls: &api.TLSSpec{Mode: api.TLSModeRequire, AllowInvalidCertificates: new(false)},
			logCollector: &api.LogCollectorSpec{
				Enabled:         true,
				Image:           "log-test-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
			},
			expectedContainerNames: []string{"logs", "logrotate"},
			expectedContainers:     expectedContainers("", nil, nil, nil, new(true), false),
		},
		"logcollector enabled with TLS disabled": {
			tls: &api.TLSSpec{Mode: api.TLSModeDisabled, AllowInvalidCertificates: new(true)},
			logCollector: &api.LogCollectorSpec{
				Enabled:         true,
				Image:           "log-test-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
			},
			expectedContainerNames: []string{"logs", "logrotate"},
			expectedContainers:     expectedContainers("", nil, nil, nil, new(false), false),
		},
		"logcollector enabled on 1.23.0": {
			crVersion: "1.23.0",
			tls:       &api.TLSSpec{Mode: api.TLSModeRequire, AllowInvalidCertificates: new(true)},
			logCollector: &api.LogCollectorSpec{
				Enabled:         true,
				Image:           "log-test-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
			},
			expectedContainerNames: []string{"logs", "logrotate"},
			expectedContainers:     expectedContainers("", nil, nil, nil, nil, false),
		},
		"logcollector enabled with configuration": {
			logCollector: &api.LogCollectorSpec{
				Enabled:         true,
				Image:           "log-test-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Configuration:   "my-config",
			},
			expectedContainerNames: []string{"logs", "logrotate"},
			expectedContainers:     expectedContainers("my-config", nil, nil, nil, new(true), false),
		},
		"logcollector enabled with env variable": {
			logCollector: &api.LogCollectorSpec{
				Enabled:         true,
				Image:           "log-test-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Configuration:   "my-config",
				Env:             testEnvVar,
				EnvFrom:         testEnvFrom,
			},
			expectedContainerNames: []string{"logs", "logrotate"},
			expectedContainers:     expectedContainers("my-config", testEnvVar, testEnvFrom, nil, new(true), false),
		},
		"logcollector enabled with logrotate": {
			logCollector: &api.LogCollectorSpec{
				Enabled:         true,
				Image:           "log-test-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
			},
			logRotate:              testLogRotate,
			expectedContainerNames: []string{"logs", "logrotate"},
			expectedContainers:     expectedContainers("", nil, nil, testLogRotate, new(true), false),
		},
	}

	for name, tt := range tests {
		logColl := tt.logCollector
		if tt.logRotate != nil {
			logColl.LogRotate = tt.logRotate
		}
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaServerMongoDB{
				Name:      "my-cluster",
				Namespace: "default",
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion:    version.Version(),
					LogCollector: logColl,
					TLS:          tt.tls,
					Secrets: &api.SecretsSpec{
						Users: "users-secret",
					},
				},
			}

			if tt.crVersion != "" {
				cr.Spec.CRVersion = tt.crVersion
			}

			containers, err := Containers(cr, 27017, config.MongodLogVolume())

			if tt.expectedContainers != nil {
				if cr.CompareVersion("1.26.0") >= 0 {
					logs := &tt.expectedContainers[0]
					logs.Env = slices.Insert(logs.Env, 3, corev1.EnvVar{Name: "FLB_DB_DIR", Value: "/data/db/logs/fluentbit"})
				}
				var gotNames []string
				for _, c := range containers {
					gotNames = append(gotNames, c.Name)
				}
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedContainerNames, gotNames)
				assert.Equal(t, tt.expectedContainers, containers)
				return
			}
			if tt.expectedErr != nil {
				assert.EqualError(t, err, tt.expectedErr.Error())
			}

		})
	}
}

func TestLogContainerFluentBitDBDir(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		crVersion string
		logVolume config.LogVolume
		expected  []corev1.EnvVar
	}{
		"1.25.0 keeps the database in the container": {
			crVersion: "1.25.0",
			logVolume: config.MongodLogVolume(),
		},
		"1.26.0 on the data volume": {
			crVersion: "1.26.0",
			logVolume: config.MongodLogVolume(),
			expected:  []corev1.EnvVar{{Name: "FLB_DB_DIR", Value: "/data/db/logs/fluentbit"}},
		},
		"1.26.0 on the mongos log volume": {
			crVersion: "1.26.0",
			logVolume: config.MongosLogVolume(),
			expected:  []corev1.EnvVar{{Name: "FLB_DB_DIR", Value: "/data/db/logs/fluentbit"}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaServerMongoDB{
				Spec: api.PerconaServerMongoDBSpec{
					CRVersion:    tt.crVersion,
					LogCollector: &api.LogCollectorSpec{Enabled: true},
				},
			}

			container, err := logContainer(cr, tt.logVolume)
			require.NoError(t, err)

			var actual []corev1.EnvVar
			for _, env := range container.Env {
				if env.Name == "FLB_DB_DIR" {
					actual = append(actual, env)
				}
			}
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestContainersProbes(t *testing.T) {
	t.Parallel()

	logsLiveness := &corev1.Probe{
		InitialDelaySeconds: 15,
		Exec:                &corev1.ExecAction{Command: []string{"/bin/true"}},
	}
	logsReadiness := &corev1.Probe{
		InitialDelaySeconds: 5,
		TCPSocket:           &corev1.TCPSocketAction{Port: intstr.FromInt(2020)},
	}
	rotateLiveness := &corev1.Probe{
		InitialDelaySeconds: 20,
		Exec:                &corev1.ExecAction{Command: []string{"/bin/true"}},
	}
	rotateReadiness := &corev1.Probe{
		InitialDelaySeconds: 3,
		Exec:                &corev1.ExecAction{Command: []string{"/bin/true"}},
	}

	newCR := func() *api.PerconaServerMongoDB {
		return &api.PerconaServerMongoDB{
			Name: "my-cluster", Namespace: "default",
			Spec: api.PerconaServerMongoDBSpec{
				CRVersion: version.Version(),
				Secrets:   &api.SecretsSpec{Users: "users-secret"},
				LogCollector: &api.LogCollectorSpec{
					Enabled:   true,
					Image:     "log-test-image",
					LogRotate: &api.LogRotateSpec{},
				},
			},
		}
	}

	getContainer := func(t *testing.T, containers []corev1.Container, name string) corev1.Container {
		t.Helper()
		for _, c := range containers {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("container %q not found", name)
		return corev1.Container{}
	}

	tests := []struct {
		name            string
		setup           func(cr *api.PerconaServerMongoDB)
		wantLogsLive    *corev1.Probe
		wantLogsReady   *corev1.Probe
		wantRotateLive  *corev1.Probe
		wantRotateReady *corev1.Probe
	}{
		{
			name:  "no probes by default",
			setup: func(*api.PerconaServerMongoDB) {},
		},
		{
			name: "custom probes honored per container",
			setup: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.LogCollector.LivenessProbe = logsLiveness
				cr.Spec.LogCollector.ReadinessProbe = logsReadiness
				cr.Spec.LogCollector.LogRotate.LivenessProbe = rotateLiveness
				cr.Spec.LogCollector.LogRotate.ReadinessProbe = rotateReadiness
			},
			wantLogsLive:    logsLiveness,
			wantLogsReady:   logsReadiness,
			wantRotateLive:  rotateLiveness,
			wantRotateReady: rotateReadiness,
		},
		{
			name: "custom probes ignored on <1.23.0",
			setup: func(cr *api.PerconaServerMongoDB) {
				cr.Spec.CRVersion = "1.22.0"
				cr.Spec.LogCollector.LivenessProbe = logsLiveness
				cr.Spec.LogCollector.ReadinessProbe = logsReadiness
				cr.Spec.LogCollector.LogRotate.LivenessProbe = rotateLiveness
				cr.Spec.LogCollector.LogRotate.ReadinessProbe = rotateReadiness
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newCR()
			tt.setup(cr)

			containers, err := Containers(cr, 27017, config.MongodLogVolume())
			assert.NoError(t, err)

			logs := getContainer(t, containers, "logs")
			assert.Equal(t, tt.wantLogsLive, logs.LivenessProbe)
			assert.Equal(t, tt.wantLogsReady, logs.ReadinessProbe)

			rotate := getContainer(t, containers, "logrotate")
			assert.Equal(t, tt.wantRotateLive, rotate.LivenessProbe)
			assert.Equal(t, tt.wantRotateReady, rotate.ReadinessProbe)
		})
	}
}

func expectedContainers(
	configuration string,
	envVars []corev1.EnvVar,
	envFrom []corev1.EnvFromSource,
	logrotateConfig *api.LogRotateSpec,
	tlsEnabled *bool,
	allowInvalidCertificates bool,
) []corev1.Container {
	envs := []corev1.EnvVar{
		{Name: "LOG_DATA_DIR", Value: config.MongodContainerDataLogsDir},
		{
			Name: "POD_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.namespace",
				},
			},
		},
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.name",
				},
			},
		},
	}
	envs = append(envs, envVars...)
	logsC := corev1.Container{
		Name:            "logs",
		Image:           "log-test-image",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             envs,
		EnvFrom:         envFrom,
		Args:            []string{"fluent-bit"},
		Command:         []string{"/opt/percona/logcollector/entrypoint.sh"},
		VolumeMounts: []corev1.VolumeMount{
			{Name: config.MongodDataVolClaimName, MountPath: config.MongodContainerDataDir},
			{Name: config.BinVolumeName, MountPath: config.BinMountPath},
		},
	}

	if configuration != "" {
		logsC.VolumeMounts = append(logsC.VolumeMounts, corev1.VolumeMount{
			Name:      VolumeName,
			MountPath: "/opt/percona/logcollector/fluentbit/custom",
		})
	}

	boolFalse := false

	logRotateC := corev1.Container{
		Name:            "logrotate",
		Image:           "log-test-image",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Args:            []string{"logrotate"},
		Command:         []string{"/opt/percona/logcollector/entrypoint.sh"},
		Env: []corev1.EnvVar{
			{Name: "MONGODB_HOST", Value: "localhost"},
			{Name: "MONGODB_PORT", Value: "27017"},
			{
				Name: "MONGODB_USER",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Name:     "internal-my-cluster-users",
						Key:      api.EnvMongoDBClusterAdminUser + "_ESCAPED",
						Optional: &boolFalse,
					},
				},
			},
			{
				Name: "MONGODB_PASSWORD",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Name:     "internal-my-cluster-users",
						Key:      api.EnvMongoDBClusterAdminPassword + "_ESCAPED",
						Optional: &boolFalse,
					},
				},
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: config.MongodDataVolClaimName, MountPath: config.MongodContainerDataDir},
			{Name: config.BinVolumeName, MountPath: config.BinMountPath},
		},
	}

	if tlsEnabled != nil {
		logRotateC.VolumeMounts = append(logRotateC.VolumeMounts, corev1.VolumeMount{
			Name: "users-secret-file", MountPath: "/etc/users-secret", ReadOnly: true,
		})
		tlsValue := "false"
		if *tlsEnabled {
			tlsValue = "true"
			logRotateC.VolumeMounts = append(logRotateC.VolumeMounts, corev1.VolumeMount{
				Name: "ssl", MountPath: config.SSLDir, ReadOnly: true,
			})
		}
		logRotateC.Env = append(logRotateC.Env, corev1.EnvVar{Name: "MONGODB_TLS_ENABLED", Value: tlsValue})
	}

	if allowInvalidCertificates {
		logRotateC.Env = append(logRotateC.Env, corev1.EnvVar{Name: "MONGODB_TLS_INSECURE", Value: "true"})
	}

	if logrotateConfig != nil {
		if logrotateConfig.Configuration != "" || logrotateConfig.ExtraConfig.Name != "" {
			logRotateC.VolumeMounts = append(logRotateC.VolumeMounts, corev1.VolumeMount{
				Name:      logrotate.VolumeName,
				MountPath: "/opt/percona/logcollector/logrotate/conf.d",
			})
		}
		if logrotateConfig.Schedule != "" {
			logRotateC.Env = append(logRotateC.Env, corev1.EnvVar{
				Name:  "LOGROTATE_SCHEDULE",
				Value: logrotateConfig.Schedule,
			})
		}
	}

	return []corev1.Container{logsC, logRotateC}
}

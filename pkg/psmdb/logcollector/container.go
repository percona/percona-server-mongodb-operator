package logcollector

import (
	"fmt"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/logcollector/logrotate"
)

const (
	ConfigMapNameSuffix = "log-collector-config"
	VolumeName          = "log-collector-volume"

	FluentBitCustomConfigurationFile = "fluentbit_custom.conf"
)

func ConfigMapName(prefix string) string {
	if prefix == "" {
		return ConfigMapNameSuffix
	}
	return fmt.Sprintf("%s-%s", prefix, ConfigMapNameSuffix)
}

func Containers(cr *api.PerconaServerMongoDB, mongoPort int32, logVol config.LogVolume) ([]corev1.Container, error) {
	if cr.Spec.LogCollector == nil || !cr.Spec.LogCollector.Enabled {
		return nil, nil
	}

	logCont, err := logContainer(cr, logVol)
	if err != nil {
		return nil, err
	}

	logRotationCont, err := logrotate.Container(cr, mongoPort, logVol)
	if err != nil {
		return nil, err
	}

	return []corev1.Container{*logCont, *logRotationCont}, nil
}

func logContainer(cr *api.PerconaServerMongoDB, logVol config.LogVolume) (*corev1.Container, error) {
	if cr.Spec.LogCollector == nil {
		return nil, errors.New("logcollector can't be nil")
	}

	envs := []corev1.EnvVar{
		{
			Name:  "LOG_DATA_DIR",
			Value: config.MongodContainerDataLogsDir,
		},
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

	if cr.CompareVersion("1.26.0") >= 0 {
		// On the log volume the fluent-bit read positions survive a restart.
		envs = append(envs, corev1.EnvVar{
			Name:  "FLB_DB_DIR",
			Value: config.MongodContainerDataLogsDir + "/fluentbit",
		})
	}

	container := corev1.Container{
		Name:            "logs",
		Image:           cr.Spec.LogCollector.Image,
		ImagePullPolicy: cr.Spec.LogCollector.ImagePullPolicy,
		Env:             envs,
		Args: []string{
			"fluent-bit",
		},
		Command:         []string{"/opt/percona/logcollector/entrypoint.sh"},
		SecurityContext: cr.Spec.LogCollector.ContainerSecurityContext,
		Resources:       cr.Spec.LogCollector.Resources,
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      logVol.Name,
				MountPath: logVol.MountPath,
			},
			{
				Name:      config.BinVolumeName,
				MountPath: config.BinMountPath,
			},
		},
	}

	if cr.Spec.LogCollector.Configuration != "" {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      VolumeName,
			MountPath: "/opt/percona/logcollector/fluentbit/custom",
		})
	}

	if cr.CompareVersion("1.22.0") >= 0 {
		container.Env = append(container.Env, cr.Spec.LogCollector.Env...)
		container.EnvFrom = append(container.EnvFrom, cr.Spec.LogCollector.EnvFrom...)
	}

	if cr.CompareVersion("1.23.0") >= 0 {
		if cr.Spec.LogCollector.LivenessProbe != nil {
			container.LivenessProbe = cr.Spec.LogCollector.LivenessProbe
		}
		if cr.Spec.LogCollector.ReadinessProbe != nil {
			container.ReadinessProbe = cr.Spec.LogCollector.ReadinessProbe
		}
	}

	return &container, nil
}

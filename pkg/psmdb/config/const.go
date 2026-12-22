package config

import (
	"crypto/md5"
	"encoding/json"
	"fmt"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	GigaByte                 int64   = 1 << 30
	MinWiredTigerCacheSizeGB float64 = 0.25

	// MongodDataVolClaimName is a PVC Claim name
	MongodDataVolClaimName    = "mongod-data"
	MongodLogVolClaimName     = "mongod-logs"
	MongodJournalVolClaimName = "mongod-journal"
	MongosLogVolClaimName     = "mongos-logs"
	// MongodContainerDataDir is a mongo data path in container
	MongodContainerDataDir     = "/data/db"
	MongodContainerDataLogsDir = "/data/db/logs"
	MongodContainerJournalDir  = "/data/db/journal"
	JournalMigrationDir        = "/mnt/journal"
	BinVolumeName              = "bin"
	BinMountPath               = "/opt/percona"

	// TmpVolumeName and TmpMountPath define the writable /tmp emptyDir the
	// operator adds to containers that run with readOnlyRootFilesystem.
	TmpVolumeName = "tmp"
	TmpMountPath  = "/tmp"

	MongoshHomeVolumeName = "mongosh"
	MongoshHomeMountPath  = "/.mongodb"

	LDAPConfVolClaimName = "ldap"
	LDAPConfDir          = "/etc/openldap"
	LDAPTLSVolClaimName  = "ldap-tls"
	LDAPTLSDir           = "/etc/openldap/certs"

	SSLDir           = "/etc/mongodb-ssl"
	SSLInternalDir   = "/etc/mongodb-ssl-internal"
	VaultDir         = "/etc/mongodb-vault"
	MongodConfigDir  = "/etc/mongodb-config"
	MongosConfigDir  = "/etc/mongos-config"
	MongodSecretsDir = "/etc/mongodb-secrets"
	MongodPortName   = "mongodb"
	MongosPortName   = "mongos"

	HookscriptVolClaimName = "hookscript"
	HookscriptMountPath    = "/opt/percona/hookscript"

	PBMHookscriptVolClaimName = "pbm-hookscript"
	PBMHookscriptMountPath    = "/opt/percona/pbm-hookscript"
)

type CustomConfig struct {
	Type    VolumeSourceType
	HashHex string
}

type VolumeSourceType int

const (
	VolumeSourceNone VolumeSourceType = iota
	VolumeSourceConfigMap
	VolumeSourceSecret
)

func (s VolumeSourceType) IsUsable() bool {
	return s != VolumeSourceNone
}

func (s VolumeSourceType) String() string {
	switch s {
	case VolumeSourceConfigMap:
		return "ConfigMap"
	case VolumeSourceSecret:
		return "Secret"
	default:
		return ""
	}
}

func (s VolumeSourceType) VolumeSource(name string) corev1.VolumeSource {
	t := true
	switch s {
	case VolumeSourceConfigMap:
		return corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				Name:     name,
				Optional: &t,
			},
		}
	case VolumeSourceSecret:
		return corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: name,
				Optional:   &t,
			},
		}
	default:
		return corev1.VolumeSource{}
	}
}

func (s VolumeSourceType) VolumeProjection(name string) corev1.VolumeProjection {
	localObj := corev1.LocalObjectReference{
		Name: name,
	}
	switch s {
	case VolumeSourceConfigMap:
		return corev1.VolumeProjection{
			ConfigMap: &corev1.ConfigMapProjection{
				LocalObjectReference: localObj,
				Optional:             new(true),
			},
		}
	case VolumeSourceSecret:
		return corev1.VolumeProjection{
			Secret: &corev1.SecretProjection{
				LocalObjectReference: localObj,
				Optional:             new(true),
			},
		}
	default:
		return corev1.VolumeProjection{}
	}
}

type HashableObject interface {
	GetRuntimeObject() client.Object
	GetHashHex() (string, error)
}

func VolumeSourceTypeToObj(s VolumeSourceType) HashableObject {
	switch s {
	case VolumeSourceConfigMap:
		return &hashableConfigMap{}
	case VolumeSourceSecret:
		return &hashableSecret{}
	default:
		return nil
	}
}

type hashableConfigMap struct {
	corev1.ConfigMap
}

func (cm *hashableConfigMap) GetRuntimeObject() client.Object {
	return &cm.ConfigMap
}

func (cm *hashableConfigMap) GetHashHex() (string, error) {
	return getCustomConfigHashHex(cm.Data, cm.BinaryData)
}

type hashableSecret struct {
	corev1.Secret
}

func (s *hashableSecret) GetRuntimeObject() client.Object {
	return &s.Secret
}

func (s *hashableSecret) GetHashHex() (string, error) {
	return getCustomConfigHashHex(s.StringData, s.Data)
}

// HashConfigMap returns a stable MD5 hex digest of the ConfigMap's data.
// Use it as a pod-template annotation so a content change rolls the pods.
func HashConfigMap(cm *corev1.ConfigMap) (string, error) {
	return getCustomConfigHashHex(cm.Data, cm.BinaryData)
}

func getCustomConfigHashHex(strData map[string]string, binData map[string][]byte) (string, error) {
	content := struct {
		StrData map[string]string `json:"str_data,omitempty"`
		BinData map[string][]byte `json:"bin_data,omitempty"`
	}{
		StrData: strData,
		BinData: binData,
	}

	allData, err := json.Marshal(content)
	if err != nil {
		return "", errors.Wrap(err, "failed to concat data for config hash")
	}

	hashHex := fmt.Sprintf("%x", md5.Sum(allData))

	return hashHex, nil
}

type LogVolume struct {
	Name      string
	MountPath string
}

func MongodLogVolume() LogVolume {
	return LogVolume{
		Name:      MongodDataVolClaimName,
		MountPath: MongodContainerDataDir,
	}
}

func MongodPVCLogVolume() LogVolume {
	return LogVolume{
		Name:      MongodLogVolClaimName,
		MountPath: MongodContainerDataLogsDir,
	}
}

func MongosLogVolume() LogVolume {
	return LogVolume{
		Name:      MongosLogVolClaimName,
		MountPath: MongodContainerDataLogsDir,
	}
}

// ReadOnlyRootFilesystem reports whether the container security context
// requests a read-only root filesystem.
func ReadOnlyRootFilesystem(sc *corev1.SecurityContext) bool {
	return sc != nil && sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem
}

// TmpVolumeMount returns the mount of the writable /tmp emptyDir.
func TmpVolumeMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: TmpVolumeName, MountPath: TmpMountPath}
}

// AddTmpVolume adds the writable /tmp emptyDir to volumes unless it is already
// there, so containers of one pod share a single volume.
func AddTmpVolume(volumes []corev1.Volume) []corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == TmpVolumeName {
			return volumes
		}
	}
	return append(volumes, corev1.Volume{
		Name:     TmpVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	})
}

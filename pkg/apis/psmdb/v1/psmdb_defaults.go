package v1

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	cm "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-backup-mongodb/pbm/compress"

	"github.com/percona/percona-server-mongodb-operator/pkg/mcs"
	"github.com/percona/percona-server-mongodb-operator/pkg/util"
	"github.com/percona/percona-server-mongodb-operator/pkg/util/numstr"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

// DefaultDNSSuffix is a default dns suffix for the cluster service
const DefaultDNSSuffix = "svc.cluster.local"

// MultiClusterDefaultDNSSuffix is a default dns suffix for multi-cluster service
const MultiClusterDefaultDNSSuffix = "svc.clusterset.local"

const (
	MongodRESTencryptDir = "/etc/mongodb-encryption"
	InternalKeyName      = "mongodb-key"
	EncryptionKeyName    = "encryption-key"
)

// ConfigReplSetName is the only possible name for config replica set
const (
	ConfigReplSetName = "cfg"
	WorkloadSA        = "default"
)

const DefaultS3Region = "us-east-1"

var (
	defaultUsersSecretName                = "percona-server-mongodb-users"
	defaultMongodSize               int32 = 3
	defaultReplsetName                    = "rs"
	defaultStorageEngine                  = StorageEngineWiredTiger
	defaultWiredTigerCacheSizeRatio       = numstr.MustParse("0.5")
	defaultInMemorySizeRatio              = numstr.MustParse("0.9")
	defaultImagePullPolicy                = corev1.PullAlways

	DefaultMongoPort int32 = 27017

	DefaultAllowInvalidCertificates = true
)

const (
	minSafeMongosSize                = 2
	minSafeReplicasetSizeWithArbiter = 4
	clusterNameMaxLen                = 50
)

const (
	startupDelaySecondsFlag = "--startupDelaySeconds"

	// LivenessProbe defaults
	livenessProbeTimeoutSecondsDefault      = int32(10)
	livenessProbeInitialDelaySecondsDefault = int32(60)
	livenessProbePeriodSecondsDefault       = int32(30)
	livenessProbeFailureThresholdDefault    = int32(4)
)

// CheckNSetDefaults sets default options, overwrites wrong settings
// and checks if other options' values valid
func (cr *PerconaServerMongoDB) CheckNSetDefaults(ctx context.Context, platform version.Platform) error {
	log := logf.FromContext(ctx)

	if cr.Spec.Replsets == nil {
		return errors.New("at least one replica set should be specified")
	}

	if cr.Spec.Image == "" {
		return errors.New("Required value for spec.image")
	}
	if cr.Spec.ImagePullPolicy == "" {
		cr.Spec.ImagePullPolicy = defaultImagePullPolicy
	}
	if cr.Spec.Secrets == nil {
		cr.Spec.Secrets = &SecretsSpec{}
	}
	if cr.Spec.Secrets.Users == "" {
		cr.Spec.Secrets.Users = defaultUsersSecretName
	}

	if cr.Spec.Secrets.EncryptionKey == "" {
		cr.Spec.Secrets.EncryptionKey = cr.Name + "-mongodb-encryption-key"
	}

	if cr.Spec.Secrets.SSL == "" {
		cr.Spec.Secrets.SSL = cr.Name + "-ssl"
	}

	if cr.Spec.Secrets.SSLInternal == "" {
		cr.Spec.Secrets.SSLInternal = cr.Name + "-ssl-internal"
	}
	if cr.Spec.Secrets.SSLPBM == "" {
		cr.Spec.Secrets.SSLPBM = cr.Name + "-pbm"
	}

	if cr.Spec.VaultSpec != nil && cr.Spec.VaultSpec.EndpointURL != "" {
		if cr.Spec.VaultSpec.SyncUsersSpec.Role == "" {
			cr.Spec.VaultSpec.SyncUsersSpec.Role = "operator"
		}

		if strings.HasPrefix(cr.Spec.VaultSpec.EndpointURL, "https://") {
			if cr.Spec.VaultSpec.TLSSecret == "" {
				return errors.New("spec.vault.tlsSecret must be set when spec.vault.endpointURL uses https")
			}
		}
	}
	if err := cr.validateStorageAutoscaling(); err != nil {
		return errors.Wrap(err, "validate storage autoscaling")
	}
	cr.setStorageAutoscalingDefaults()

	if cr.Spec.TLS == nil {
		cr.Spec.TLS = &TLSSpec{
			Mode:                     TLSModePrefer,
			AllowInvalidCertificates: new(DefaultAllowInvalidCertificates),
			CertValidityDuration:     metav1.Duration{Duration: time.Hour * 24 * 90},
		}
	}

	if cr.Spec.TLS.Mode == "" {
		cr.Spec.TLS.Mode = TLSModePrefer
	}

	if cr.Spec.TLS.CertValidityDuration.Duration == 0 {
		cr.Spec.TLS.CertValidityDuration = metav1.Duration{Duration: time.Hour * 24 * 90}
	}

	if cr.Spec.TLS.AllowInvalidCertificates == nil {
		cr.Spec.TLS.AllowInvalidCertificates = new(DefaultAllowInvalidCertificates)
	}

	if cr.Spec.TLS.IssuerConf.Kind == "" {
		cr.Spec.TLS.IssuerConf.Kind = cm.IssuerKind
	}
	if cr.Spec.TLS.IssuerConf.Group == "" {
		cr.Spec.TLS.IssuerConf.Group = "cert-manager.io"
	}

	if cr.Spec.UnsafeConf {
		cr.Spec.Unsafe = UnsafeFlags{
			TLS:                    true,
			ReplsetSize:            true,
			MongosSize:             true,
			BackupIfUnhealthy:      true,
			TerminationGracePeriod: true,
		}
		cr.Spec.TLS.Mode = TLSModeDisabled
	}

	if !cr.TLSEnabled() && !cr.Spec.Unsafe.TLS {
		return errors.New("TLS must be enabled. Set spec.unsafeFlags.tls to true to disable this check")
	}

	if len(cr.Spec.Replsets) == 0 {
		cr.Spec.Replsets = []*ReplsetSpec{
			{
				Name: defaultReplsetName + "0",
				Size: &defaultMongodSize,
			},
		}
	} else {
		for i := 0; i != len(cr.Spec.Replsets); i++ {
			if rs := cr.Spec.Replsets[i]; rs.Name == "" {
				rs.Name = defaultReplsetName + strconv.Itoa(i)
			}
		}
	}

	// TODO: we need to validate name collisions between every StatefulSet name the CR would produce.
	// For example: group "hot" in "rs0" and a base replica set named "rs0-hot" both will produce a StatefulSet named "rs0-hot".
	// This needs the cluster name and every replica set, so it cannot be a
	// field-scoped CEL rule; a root-scoped rule would be possible but costly.
	// for _, rs := range cr.Spec.Replsets {
	// }

	if !cr.Spec.Sharding.Enabled {
		for i := range cr.Spec.Replsets {
			cr.Spec.Replsets[i].ClusterRole = ""
		}
	}

	if cr.Spec.Sharding.Enabled {
		if cr.Spec.Sharding.ConfigsvrReplSet == nil {
			return errors.New("config replica set should be specified")
		}

		if cr.Spec.Sharding.Mongos == nil {
			return errors.New("mongos should be specified")
		}

		if cr.CompareVersion("1.16.0") < 0 {
			if !cr.Spec.Pause && cr.DeletionTimestamp == nil {
				if !cr.Spec.UnsafeConf && cr.Spec.Sharding.Mongos.Size < minSafeMongosSize {
					log.Info("Safe config set, updating mongos size",
						"oldSize", cr.Spec.Sharding.Mongos.Size, "newSize", minSafeMongosSize)
					cr.Spec.Sharding.Mongos.Size = minSafeMongosSize
				}
			}
		}

		if cr.CompareVersion("1.15.0") >= 0 {
			var fsgroup *int64
			if platform == version.PlatformKubernetes {
				var tp int64 = 1001
				fsgroup = &tp
			}

			if cr.Spec.Sharding.Mongos.ContainerSecurityContext == nil {
				tvar := true
				cr.Spec.Sharding.Mongos.ContainerSecurityContext = &corev1.SecurityContext{
					RunAsNonRoot: &tvar,
					RunAsUser:    fsgroup,
				}
			}

			if cr.Spec.Sharding.Mongos.PodSecurityContext == nil {
				cr.Spec.Sharding.Mongos.PodSecurityContext = &corev1.PodSecurityContext{
					FSGroup: fsgroup,
				}
			}
		}
		cr.Spec.Sharding.ConfigsvrReplSet.Name = ConfigReplSetName

		for i := range cr.Spec.Replsets {
			cr.Spec.Replsets[i].ClusterRole = ClusterRoleShardSvr
		}

		cr.Spec.Sharding.ConfigsvrReplSet.ClusterRole = ClusterRoleConfigSvr

		if cr.Spec.Sharding.Mongos.LivenessProbe == nil {
			cr.Spec.Sharding.Mongos.LivenessProbe = new(LivenessProbeExtended)
		}

		if cr.Spec.Sharding.Mongos.LivenessProbe.StartupDelaySeconds < 1 {
			cr.Spec.Sharding.Mongos.LivenessProbe.StartupDelaySeconds = 10
		}

		if cr.Spec.Sharding.Mongos.LivenessProbe.Exec == nil {
			cr.Spec.Sharding.Mongos.LivenessProbe.Exec = &corev1.ExecAction{
				Command: []string{
					"/data/db/mongodb-healthcheck",
					"k8s", "liveness",
					"--component", "mongos",
				},
			}

			if cr.TLSEnabled() {
				cr.Spec.Sharding.Mongos.LivenessProbe.Exec.Command = append(cr.Spec.Sharding.Mongos.LivenessProbe.Exec.Command,
					"--ssl", "--sslInsecure",
					"--sslCAFile", "/etc/mongodb-ssl/ca.crt",
					"--sslPEMKeyFile", "/tmp/tls.pem")
			}

			if cr.CompareVersion("1.11.0") >= 0 && !cr.Spec.Sharding.Mongos.LivenessProbe.CommandHas(startupDelaySecondsFlag) {
				cr.Spec.Sharding.Mongos.LivenessProbe.Exec.Command = append(
					cr.Spec.Sharding.Mongos.LivenessProbe.Exec.Command,
					startupDelaySecondsFlag, strconv.Itoa(cr.Spec.Sharding.Mongos.LivenessProbe.StartupDelaySeconds),
				)
			}

			if cr.CompareVersion("1.14.0") >= 0 {
				cr.Spec.Sharding.Mongos.LivenessProbe.Exec.Command[0] = "/opt/percona/mongodb-healthcheck"
			}
		}

		if cr.Spec.Sharding.Mongos.LivenessProbe.InitialDelaySeconds < 1 {
			cr.Spec.Sharding.Mongos.LivenessProbe.InitialDelaySeconds = livenessProbeInitialDelaySecondsDefault
		}
		if cr.Spec.Sharding.Mongos.LivenessProbe.TimeoutSeconds < 1 {
			cr.Spec.Sharding.Mongos.LivenessProbe.TimeoutSeconds = livenessProbeTimeoutSecondsDefault
		}
		if cr.Spec.Sharding.Mongos.LivenessProbe.PeriodSeconds < 1 {
			cr.Spec.Sharding.Mongos.LivenessProbe.PeriodSeconds = livenessProbePeriodSecondsDefault
		}
		if cr.Spec.Sharding.Mongos.LivenessProbe.FailureThreshold < 1 {
			cr.Spec.Sharding.Mongos.LivenessProbe.FailureThreshold = livenessProbeFailureThresholdDefault
		}

		if cr.Spec.Sharding.Mongos.ReadinessProbe == nil {
			cr.Spec.Sharding.Mongos.ReadinessProbe = &corev1.Probe{}
		}

		if cr.Spec.Sharding.Mongos.ReadinessProbe.Exec == nil {
			cr.Spec.Sharding.Mongos.ReadinessProbe.Exec = &corev1.ExecAction{
				Command: []string{
					"/data/db/mongodb-healthcheck",
					"k8s", "readiness",
					"--component", "mongos",
				},
			}

			if cr.TLSEnabled() {
				cr.Spec.Sharding.Mongos.ReadinessProbe.Exec.Command = append(cr.Spec.Sharding.Mongos.ReadinessProbe.Exec.Command,
					"--ssl", "--sslInsecure",
					"--sslCAFile", "/etc/mongodb-ssl/ca.crt",
					"--sslPEMKeyFile", "/tmp/tls.pem")
			}

			if cr.CompareVersion("1.14.0") >= 0 {
				cr.Spec.Sharding.Mongos.ReadinessProbe.Exec.Command[0] = "/opt/percona/mongodb-healthcheck"
			}
		}

		if cr.Spec.Sharding.Mongos.ReadinessProbe.InitialDelaySeconds < 1 {
			cr.Spec.Sharding.Mongos.ReadinessProbe.InitialDelaySeconds = 10
		}
		if cr.Spec.Sharding.Mongos.ReadinessProbe.TimeoutSeconds < 1 {
			cr.Spec.Sharding.Mongos.ReadinessProbe.TimeoutSeconds = 2
			if cr.CompareVersion("1.11.0") >= 0 {
				cr.Spec.Sharding.Mongos.ReadinessProbe.TimeoutSeconds = 1
			}
		}
		if cr.Spec.Sharding.Mongos.ReadinessProbe.PeriodSeconds < 1 {
			cr.Spec.Sharding.Mongos.ReadinessProbe.PeriodSeconds = 1
		}
		if cr.CompareVersion("1.11.0") >= 0 && cr.Spec.Sharding.Mongos.ReadinessProbe.SuccessThreshold == 0 {
			cr.Spec.Sharding.Mongos.ReadinessProbe.SuccessThreshold = 1
		} else if cr.Spec.Sharding.Mongos.ReadinessProbe.SuccessThreshold < 0 {
			// skip "0" for compartibility but still not allow invalid value
			cr.Spec.Sharding.Mongos.ReadinessProbe.SuccessThreshold = 1
		}
		if cr.Spec.Sharding.Mongos.ReadinessProbe.FailureThreshold < 1 {
			cr.Spec.Sharding.Mongos.ReadinessProbe.FailureThreshold = 3
		}

		if err := cr.Spec.Sharding.Mongos.reconcileOpts(cr); err != nil {
			return errors.Wrap(err, "reconcile mongos options")
		}

		if err := cr.Spec.Sharding.Mongos.Configuration.SetDefaults(); err != nil {
			return errors.Wrap(err, "failed to set configuration defaults")
		}

		if cr.Spec.Sharding.Mongos.PodDisruptionBudget == nil {
			cr.Spec.Sharding.Mongos.PodDisruptionBudget = &PodDisruptionBudgetSpec{MaxUnavailable: new(intstr.FromInt(int(1)))}
		}

		if cr.Spec.Sharding.Mongos.Expose.ExposeType == "" {
			cr.Spec.Sharding.Mongos.Expose.ExposeType = corev1.ServiceTypeClusterIP

			if deprecatedType := cr.Spec.Sharding.Mongos.Expose.DeprecatedExposeType; deprecatedType != "" {
				cr.Spec.Sharding.Mongos.Expose.ExposeType = deprecatedType
			}
		}
		if len(cr.Spec.Sharding.Mongos.Expose.DeprecatedServiceLabels) > 0 {
			cr.Spec.Sharding.Mongos.Expose.ServiceLabels = util.MapMerge(cr.Spec.Sharding.Mongos.Expose.DeprecatedServiceLabels, cr.Spec.Sharding.Mongos.Expose.ServiceLabels)
		}
		if len(cr.Spec.Sharding.Mongos.Expose.DeprecatedServiceAnnotations) > 0 {
			cr.Spec.Sharding.Mongos.Expose.ServiceAnnotations = util.MapMerge(cr.Spec.Sharding.Mongos.Expose.DeprecatedServiceAnnotations, cr.Spec.Sharding.Mongos.Expose.ServiceAnnotations)
		}

		if len(cr.Spec.Sharding.Mongos.ServiceAccountName) == 0 && cr.CompareVersion("1.16.0") >= 0 {
			cr.Spec.Sharding.Mongos.ServiceAccountName = WorkloadSA
		}

		if dns := cr.Spec.Sharding.Mongos.Expose.ExternalDNS; dns != nil {
			if dns.Domain == "" {
				return errors.New("externalDNS requires domain for mongos")
			}
			if errs := validation.IsDNS1123Subdomain(dns.Domain); len(errs) > 0 {
				return fmt.Errorf("externalDNS domain %q for mongos is not a valid domain name: %s", dns.Domain, strings.Join(errs, "; "))
			}
			if dns.Prefix == "" {
				dns.Prefix = cr.Name
			}
		}

		if s := cr.Spec.Sharding.Mongos.LogStorage(); s != nil && s.PersistentVolumeClaimSpec != nil {
			if len(cr.Spec.Sharding.Mongos.Logs.PersistentVolumeClaim.AccessModes) == 0 {
				cr.Spec.Sharding.Mongos.Logs.PersistentVolumeClaim.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			}
		}
	}

	if mongos := cr.Spec.Sharding.Mongos; mongos != nil && cr.CompareVersion("1.18.0") >= 0 && cr.Status.State == AppStateInit {
		if mongos.Expose.DeprecatedExposeType != "" {
			log.Info("Field `.spec.sharding.mongos.expose.exposeType` was deprecated in 1.18.0. Consider using `.spec.sharding.mongos.expose.type` instead", "cluster", cr.Name, "namespace", cr.Namespace)
		}
		if len(mongos.Expose.DeprecatedServiceLabels) > 0 {
			log.Info("Field `.spec.sharding.mongos.expose.serviceLabels` was deprecated in 1.18.0. Consider using `.spec.sharding.mongos.expose.labels` instead", "cluster", cr.Name, "namespace", cr.Namespace)
		}
		if len(mongos.Expose.DeprecatedServiceAnnotations) > 0 {
			log.Info("Field `.spec.sharding.mongos.expose.serviceAnnotations` was deprecated in 1.18.0. Consider using `.spec.sharding.mongos.expose.annotations` instead", "cluster", cr.Name, "namespace", cr.Namespace)
		}
	}

	repls := cr.Spec.Replsets
	if cr.Spec.Sharding.Enabled && cr.Spec.Sharding.ConfigsvrReplSet != nil {
		cr.Spec.Sharding.ConfigsvrReplSet.Arbiter.Enabled = false
		for _, rs := range repls {
			if len(rs.ExternalNodes) > 0 && len(cr.Spec.Sharding.ConfigsvrReplSet.ExternalNodes) < 1 {
				return errors.Errorf("ConfigsvrReplSet must have externalNodes if replset %s has", rs.Name)
			}
			if len(cr.Spec.Sharding.ConfigsvrReplSet.ExternalNodes) > 0 && len(rs.ExternalNodes) < 1 {
				return errors.Errorf("replset %s must have externalNodes if ConfigsvrReplSet has", rs.Name)
			}
		}

		repls = append(repls, cr.Spec.Sharding.ConfigsvrReplSet)
	}

	for _, replset := range repls {
		for _, c := range replset.storageComponents() {
			setDefaultAccessModes(JournalPVC(cr, c.journal))
			setDefaultAccessModes(LogPVC(cr, c.log))
		}

		if len(cr.Name+replset.Name) > clusterNameMaxLen {
			return errors.Errorf("cluster name (%s) + replset name (%s) is too long, must be no more than %d characters", cr.Name, replset.Name, clusterNameMaxLen)
		}

		if replset.Storage == nil {
			replset.Storage = new(MongodSpecStorage)
			replset.Storage.Engine = defaultStorageEngine
		}
		if replset.Storage.Engine == "" {
			replset.Storage.Engine = defaultStorageEngine
		}

		switch replset.Storage.Engine {
		case StorageEngineInMemory:
			if replset.Storage.InMemory == nil {
				replset.Storage.InMemory = &MongodSpecInMemory{}
			}
			if replset.Storage.InMemory.EngineConfig == nil {
				replset.Storage.InMemory.EngineConfig = &MongodSpecInMemoryEngineConfig{}
			}
			if replset.Storage.InMemory.EngineConfig.InMemorySizeRatio.Float64() == 0 {
				replset.Storage.InMemory.EngineConfig.InMemorySizeRatio = defaultInMemorySizeRatio
			}
		case StorageEngineWiredTiger:
			if replset.Storage.WiredTiger == nil {
				replset.Storage.WiredTiger = &MongodSpecWiredTiger{}
			}
			if replset.Storage.WiredTiger.CollectionConfig == nil {
				replset.Storage.WiredTiger.CollectionConfig = &MongodSpecWiredTigerCollectionConfig{}
			}
			if replset.Storage.WiredTiger.EngineConfig == nil {
				replset.Storage.WiredTiger.EngineConfig = &MongodSpecWiredTigerEngineConfig{}
			}
			if replset.Storage.WiredTiger.EngineConfig.CacheSizeRatio.Float64() == 0 {
				replset.Storage.WiredTiger.EngineConfig.CacheSizeRatio = defaultWiredTigerCacheSizeRatio
			}
			if replset.Storage.WiredTiger.IndexConfig == nil {
				replset.Storage.WiredTiger.IndexConfig = &MongodSpecWiredTigerIndexConfig{
					PrefixCompression: true,
				}
			}
		}

		if replset.Storage.Engine == StorageEngineMMAPv1 {
			return errors.Errorf("%s storage engine is not supported", StorageEngineMMAPv1)
		}
		if cr.Spec.Sharding.Enabled && replset.ClusterRole == ClusterRoleConfigSvr && replset.Storage.Engine != StorageEngineWiredTiger {
			return errors.Errorf("%s storage engine is not supported for config server replica set", replset.Storage.Engine)
		}

		replset.LivenessProbe = defaultLivenessProbe(cr, replset.LivenessProbe)

		replset.ReadinessProbe = defaultReadinessProbe(cr, replset.ReadinessProbe, replset.Name, int(replset.GetPort()))

		if cr.CompareVersion("1.24.0") >= 0 {
			replset.StartupProbe = startupProbeWithDefaults(replset.StartupProbe, defaultStartupProbe(cr))
		}

		if cr.CompareVersion("1.6.0") >= 0 && len(replset.ServiceAccountName) == 0 {
			replset.ServiceAccountName = WorkloadSA
		}

		if cr.Spec.Unmanaged && !replset.Expose.Enabled {
			log.Info("Replset is not exposed. Make sure each pod in the replset can reach each other.", "replset", replset.Name)
		}

		err := replset.SetDefaults(platform, cr, log)
		if err != nil {
			return err
		}

		if replset.InstanceMode() {
			for i := range replset.Instances {
				if err := replset.Instances[i].SetDefaults(cr, replset); err != nil {
					return err
				}
			}
		} else {
			if err := replset.NonVoting.SetDefaults(cr, replset); err != nil {
				return errors.Wrap(err, "set nonvoting defaults")
			}

			if err := replset.Hidden.SetDefaults(cr, replset); err != nil {
				return errors.Wrap(err, "set hidden defaults")
			}
		}

		if err := cr.validateStorage(replset); err != nil {
			return errors.Wrapf(err, "replset %s", replset.Name)
		}
	}

	if cr.Spec.Backup.Enabled {
		for i := range cr.Spec.Backup.Tasks {
			bkpTask := &cr.Spec.Backup.Tasks[i]

			if bkpTask.Name == "" {
				return errors.Errorf("backup task %d should have a name", i)
			}
			if string(bkpTask.CompressionType) == "" {
				bkpTask.CompressionType = compress.CompressionTypeGZIP
			}

			if cr.CompareVersion("1.21.0") >= 0 && bkpTask.Keep > 0 && bkpTask.Retention != nil && bkpTask.Retention.Count == 0 {
				log.Info(".spec.backup.tasks[].keep will be deprecated in the future. Consider using .spec.backup.tasks[].retention.count instead", "task", bkpTask.Name)
				continue
			}
		}
		if len(cr.Spec.Backup.ServiceAccountName) == 0 && cr.CompareVersion("1.15.0") < 0 {
			cr.Spec.Backup.ServiceAccountName = "percona-server-mongodb-operator"
		}

		var fsgroup *int64
		if platform == version.PlatformKubernetes {
			var tp int64 = 1001
			fsgroup = &tp
		}

		if cr.Spec.Backup.ContainerSecurityContext == nil {
			tvar := true
			cr.Spec.Backup.ContainerSecurityContext = &corev1.SecurityContext{
				RunAsNonRoot: &tvar,
				RunAsUser:    fsgroup,
			}
		}
		if cr.Spec.Backup.PodSecurityContext == nil {
			cr.Spec.Backup.PodSecurityContext = &corev1.PodSecurityContext{
				FSGroup: fsgroup,
			}
		}

		if cr.Spec.PMM.ContainerSecurityContext == nil {
			tvar := true
			cr.Spec.PMM.ContainerSecurityContext = &corev1.SecurityContext{
				RunAsNonRoot: &tvar,
				RunAsUser:    fsgroup,
			}
		}

		if cr.CompareVersion("1.20.0") < 0 && cr.Spec.Backup.PITR.Enabled {
			if len(cr.Spec.Backup.Storages) != 1 {
				cr.Spec.Backup.PITR.Enabled = false
				log.Info("Point-in-time recovery can be enabled only if one bucket is used in spec.backup.storages")
			}
		}

		if cr.CompareVersion("1.20.0") >= 0 && len(cr.Spec.Backup.Storages) > 1 {
			main := 0
			for _, stg := range cr.Spec.Backup.Storages {
				if stg.Main {
					main += 1
				}
			}

			if main == 0 {
				return errors.New("main backup storage is not specified")
			}

			if main > 1 {
				return errors.New("multiple main backup storages are specified")
			}
		}

		for name, stg := range cr.Spec.Backup.Storages {
			if stg.Type != BackupStorageS3 {
				continue
			}

			if len(stg.S3.ServerSideEncryption.SSECustomerAlgorithm) != 0 &&
				len(stg.S3.ServerSideEncryption.SSEAlgorithm) != 0 {
				return errors.New("For S3 storage only one encryption method can be used. Set either (sseAlgorithm and kmsKeyID) or (sseCustomerAlgorithm and sseCustomerKey)")
			}

			if cr.CompareVersion("1.22.0") >= 0 && stg.S3.Region == "" {
				stg.S3.Region = DefaultS3Region
				cr.Spec.Backup.Storages[name] = stg
			}
		}

		if err := validateOCIStorages(cr); err != nil {
			return errors.Wrap(err, "validate oci storages")
		}
	}

	if !cr.Spec.Backup.Enabled {
		cr.Spec.Backup.PITR.Enabled = false
	}

	if cr.Spec.Backup.PITR.Enabled && cr.Spec.Backup.PITR.OplogSpanMin.Float64() == 0 {
		cr.Spec.Backup.PITR.OplogSpanMin = numstr.MustParse("10")
	}

	if cr.Status.Replsets == nil {
		cr.Status.Replsets = make(map[string]ReplsetStatus)
	}

	if len(cr.Spec.ClusterServiceDNSSuffix) == 0 {
		cr.Spec.ClusterServiceDNSSuffix = DefaultDNSSuffix
	}

	if cr.Spec.ClusterServiceDNSMode == "" {
		cr.Spec.ClusterServiceDNSMode = DNSModeInternal
	}

	if len(cr.Spec.UpdateStrategy) == 0 {
		cr.Spec.UpdateStrategy = SmartUpdateStatefulSetStrategyType
	}

	if cr.Spec.Unmanaged && cr.Spec.UpdateStrategy == SmartUpdateStatefulSetStrategyType {
		return errors.New("SmartUpdate is not allowed on unmanaged clusters, set updateStrategy to RollingUpdate or OnDelete")
	}

	if cr.Spec.UpgradeOptions.VersionServiceEndpoint == "" {
		cr.Spec.UpgradeOptions.VersionServiceEndpoint = DefaultVersionServiceEndpoint
	}

	if cr.Spec.UpgradeOptions.Apply == "" {
		cr.Spec.UpgradeOptions.Apply = UpgradeStrategyDisabled
	}

	if len(cr.Spec.MultiCluster.DNSSuffix) == 0 {
		cr.Spec.MultiCluster.DNSSuffix = MultiClusterDefaultDNSSuffix
	}

	if !mcs.IsAvailable() && cr.Spec.MultiCluster.Enabled {
		return errors.New("MCS is not available on this cluster")
	}

	cr.setSearchDefaults(platform)

	return nil
}

func (rs *ReplsetSpec) IsEncryptionEnabled() (bool, error) {
	enabled, err := rs.Configuration.IsEncryptionEnabled()
	if err != nil {
		return false, errors.Wrap(err, "failed to parse replset configuration")
	}

	if enabled == nil {
		if rs.Storage.Engine == StorageEngineInMemory {
			return false, nil // disabled for inMemory engine by default
		}
		return true, nil // true by default
	}
	return *enabled, nil
}

// SetDefaults set default options for the replset
func (rs *ReplsetSpec) SetDefaults(platform version.Platform, cr *PerconaServerMongoDB, log logr.Logger) error {
	if rs.VolumeSpec == nil && !rs.InstanceMode() {
		return fmt.Errorf("replset %s: volumeSpec should be specified", rs.Name)
	}

	if rs.VolumeSpec != nil {
		if err := rs.VolumeSpec.reconcileOpts(); err != nil {
			return errors.Wrapf(err, "replset %s VolumeSpec", rs.Name)
		}

	}

	if rs.Expose.Enabled {
		if rs.Expose.ExposeType == "" {
			rs.Expose.ExposeType = corev1.ServiceTypeClusterIP

			if rs.Expose.DeprecatedExposeType != "" {
				rs.Expose.ExposeType = rs.Expose.DeprecatedExposeType
			}
		}
		if len(rs.Expose.DeprecatedServiceLabels) > 0 {
			rs.Expose.ServiceLabels = util.MapMerge(rs.Expose.DeprecatedServiceLabels, rs.Expose.ServiceLabels)
		}
		if len(rs.Expose.DeprecatedServiceAnnotations) > 0 {
			rs.Expose.ServiceAnnotations = util.MapMerge(rs.Expose.DeprecatedServiceAnnotations, rs.Expose.ServiceAnnotations)
		}
	}

	if dns := rs.Expose.ExternalDNS; dns != nil {
		if dns.Domain == "" {
			return fmt.Errorf("externalDNS requires domain for replset %s", rs.Name)
		}
		if errs := validation.IsDNS1123Subdomain(dns.Domain); len(errs) > 0 {
			return fmt.Errorf("externalDNS domain %q for replset %s is not a valid domain name: %s", dns.Domain, rs.Name, strings.Join(errs, "; "))
		}
		if dns.Prefix == "" {
			dns.Prefix = cr.Name
		}
	}

	if cr.CompareVersion("1.18.0") >= 0 && cr.Status.State == AppStateInit {
		if rs.Expose.DeprecatedExposeType != "" {
			log.Info("Field `.expose.exposeType` was deprecated in 1.18.0. Consider using `.expose.type` instead", "cluster", cr.Name, "namespace", cr.Namespace, "replset", rs.Name)
		}
		if len(rs.Expose.DeprecatedServiceLabels) > 0 {
			log.Info("Field `.expose.serviceLabels` was deprecated in 1.18.0. Consider using `.expose.labels` instead", "cluster", cr.Name, "namespace", cr.Namespace, "replset", rs.Name)
		}
		if len(rs.Expose.DeprecatedServiceAnnotations) > 0 {
			log.Info("Field `.expose.serviceAnnotations` was deprecated in 1.18.0. Consider using `.expose.annotations` instead", "cluster", cr.Name, "namespace", cr.Namespace, "replset", rs.Name)
		}
	}

	if err := rs.MultiAZ.reconcileOpts(cr); err != nil {
		return errors.Wrapf(err, "reconcile multiAZ options for replset %s", rs.Name)
	}

	if rs.PodDisruptionBudget == nil {
		rs.PodDisruptionBudget = rs.defaultPodDisruptionBudget(cr.Spec.Unsafe)
	}

	if rs.Arbiter.Enabled {
		if err := rs.Arbiter.MultiAZ.reconcileOpts(cr); err != nil {
			return errors.Wrapf(err, "reconcile multiAZ options for arbiter in replset %s", rs.Name)
		}
	}

	if cr.CompareVersion("1.16.0") >= 0 && cr.DeletionTimestamp == nil && !cr.Spec.Pause {
		if err := rs.checkSafeDefaults(cr.Spec.Unsafe); err != nil {
			return errors.Wrap(err, "check safe defaults")
		}
	}

	if cr.CompareVersion("1.16.0") < 0 && !cr.Spec.UnsafeConf && (cr.DeletionTimestamp == nil && !cr.Spec.Pause) {
		rs.setSafeDefaults(log)
	}

	if err := rs.Configuration.SetDefaults(); err != nil {
		return errors.Wrap(err, "failed to set configuration defaults")
	}

	var fsgroup *int64
	if platform == version.PlatformKubernetes {
		var tp int64 = 1001
		fsgroup = &tp
	}

	if rs.ContainerSecurityContext == nil {
		tvar := true
		rs.ContainerSecurityContext = &corev1.SecurityContext{
			RunAsNonRoot: &tvar,
			RunAsUser:    fsgroup,
		}
	}
	if rs.PodSecurityContext == nil {
		rs.PodSecurityContext = &corev1.PodSecurityContext{
			FSGroup: fsgroup,
		}
	}

	if len(rs.ExternalNodes) > 0 && !rs.Expose.Enabled {
		log.Info("Replset is not exposed. Make sure each pod in the replset can reach each other.", "replset", rs.Name)
	}

	for _, extNode := range rs.ExternalNodes {
		if extNode.Port == 0 {
			extNode.Port = 27017
		}
		if extNode.Votes < 0 || extNode.Votes > 1 {
			return errors.Errorf("invalid votes for %s: votes must be 0 or 1", extNode.Host)
		}
		if extNode.Priority < 0 || extNode.Priority > 1000 {
			return errors.Errorf("invalid priority for %s: priority must be between 0 and 1000", extNode.Host)
		}
		if extNode.Votes == 0 && extNode.Priority != 0 {
			return errors.Errorf("invalid priority for %s: non-voting members must have priority 0", extNode.Host)
		}
	}

	if rs.Storage != nil && rs.Storage.Engine == StorageEngineInMemory {
		encryptionEnabled, err := rs.IsEncryptionEnabled()
		if err != nil {
			return errors.Wrap(err, "failed to parse replset configuration")
		}
		if encryptionEnabled {
			return errors.New("inMemory storage engine doesn't support encryption")
		}
	}

	return nil
}

func (nv *NonVotingSpec) SetDefaults(cr *PerconaServerMongoDB, rs *ReplsetSpec) error {
	if !nv.Enabled {
		return nil
	}

	if nv.VolumeSpec != nil {
		if err := nv.VolumeSpec.reconcileOpts(); err != nil {
			return errors.Wrapf(err, "reconcile volumes for replset %s nonVoting", rs.Name)
		}
	} else {
		nv.VolumeSpec = rs.VolumeSpec
	}

	startupDelaySecondsFlag := "--startupDelaySeconds"

	if nv.LivenessProbe == nil {
		nv.LivenessProbe = new(LivenessProbeExtended)
	}
	if nv.LivenessProbe.InitialDelaySeconds < 1 {
		nv.LivenessProbe.InitialDelaySeconds = rs.LivenessProbe.InitialDelaySeconds
	}
	if nv.LivenessProbe.TimeoutSeconds < 1 {
		nv.LivenessProbe.TimeoutSeconds = rs.LivenessProbe.TimeoutSeconds
	}
	if nv.LivenessProbe.PeriodSeconds < 1 {
		nv.LivenessProbe.PeriodSeconds = rs.LivenessProbe.PeriodSeconds
	}
	if nv.LivenessProbe.FailureThreshold < 1 {
		nv.LivenessProbe.FailureThreshold = rs.LivenessProbe.FailureThreshold
	}
	if nv.LivenessProbe.StartupDelaySeconds < 1 {
		nv.LivenessProbe.StartupDelaySeconds = rs.LivenessProbe.StartupDelaySeconds
	}
	if nv.LivenessProbe.ProbeHandler.Exec == nil {
		nv.LivenessProbe.Probe.ProbeHandler.Exec = &corev1.ExecAction{
			Command: []string{"/data/db/mongodb-healthcheck", "k8s", "liveness"},
		}

		if cr.TLSEnabled() {
			nv.LivenessProbe.Probe.ProbeHandler.Exec.Command = append(
				nv.LivenessProbe.Probe.ProbeHandler.Exec.Command,
				"--ssl", "--sslInsecure", "--sslCAFile", "/etc/mongodb-ssl/ca.crt", "--sslPEMKeyFile", "/tmp/tls.pem",
			)
		}

		if cr.CompareVersion("1.14.0") >= 0 {
			nv.LivenessProbe.Probe.ProbeHandler.Exec.Command[0] = "/opt/percona/mongodb-healthcheck"
		}
	}
	if !nv.LivenessProbe.CommandHas(startupDelaySecondsFlag) {
		nv.LivenessProbe.ProbeHandler.Exec.Command = append(
			nv.LivenessProbe.ProbeHandler.Exec.Command,
			startupDelaySecondsFlag, strconv.Itoa(nv.LivenessProbe.StartupDelaySeconds),
		)
	}

	if nv.ReadinessProbe == nil {
		nv.ReadinessProbe = &corev1.Probe{}
	}

	if nv.ReadinessProbe.TCPSocket == nil && nv.ReadinessProbe.Exec == nil {
		nv.ReadinessProbe.Exec = &corev1.ExecAction{
			Command: []string{
				"/opt/percona/mongodb-healthcheck",
				"k8s", "readiness",
				"--component", "mongod",
			},
		}
		if cr.TLSEnabled() && cr.CompareVersion("1.22.0") >= 0 {
			nv.ReadinessProbe.Exec.Command = append(nv.ReadinessProbe.Exec.Command,
				"--ssl", "--sslInsecure",
				"--sslCAFile", "/etc/mongodb-ssl/ca.crt",
				"--sslPEMKeyFile", "/tmp/tls.pem")
		}

		if cr.CompareVersion("1.15.0") < 0 {
			nv.ReadinessProbe.Exec = nil
			nv.ReadinessProbe.TCPSocket = &corev1.TCPSocketAction{
				Port: intstr.FromInt(int(rs.GetPort())),
			}
		}
	}
	if nv.ReadinessProbe.InitialDelaySeconds < 1 {
		nv.ReadinessProbe.InitialDelaySeconds = rs.ReadinessProbe.InitialDelaySeconds
	}
	if nv.ReadinessProbe.TimeoutSeconds < 1 {
		nv.ReadinessProbe.TimeoutSeconds = rs.ReadinessProbe.TimeoutSeconds
	}
	if nv.ReadinessProbe.PeriodSeconds < 1 {
		nv.ReadinessProbe.PeriodSeconds = rs.ReadinessProbe.PeriodSeconds
	}
	if nv.ReadinessProbe.FailureThreshold < 1 {
		nv.ReadinessProbe.FailureThreshold = rs.ReadinessProbe.FailureThreshold
	}

	if cr.CompareVersion("1.24.0") >= 0 {
		nv.StartupProbe = startupProbeWithDefaults(nv.StartupProbe, rs.StartupProbe)
	}

	if len(nv.ServiceAccountName) == 0 {
		nv.ServiceAccountName = WorkloadSA
	}

	//nolint:staticcheck
	if err := nv.MultiAZ.reconcileOpts(cr); err != nil {
		return errors.Wrapf(err, "reconcile multiAZ options for replset %s nonVoting", rs.Name)
	}

	if nv.ContainerSecurityContext == nil {
		nv.ContainerSecurityContext = rs.ContainerSecurityContext
	}

	if nv.PodSecurityContext == nil {
		nv.PodSecurityContext = rs.PodSecurityContext
	}

	if err := nv.Configuration.SetDefaults(); err != nil {
		return errors.Wrap(err, "failed to set configuration defaults")
	}

	return nil
}

func (h *HiddenSpec) setLivenessProbe(cr *PerconaServerMongoDB, rs *ReplsetSpec) {
	if h.LivenessProbe == nil {
		h.LivenessProbe = new(LivenessProbeExtended)
	}
	if h.LivenessProbe.InitialDelaySeconds < 1 {
		h.LivenessProbe.InitialDelaySeconds = rs.LivenessProbe.InitialDelaySeconds
	}
	if h.LivenessProbe.TimeoutSeconds < 1 {
		h.LivenessProbe.TimeoutSeconds = rs.LivenessProbe.TimeoutSeconds
	}
	if h.LivenessProbe.PeriodSeconds < 1 {
		h.LivenessProbe.PeriodSeconds = rs.LivenessProbe.PeriodSeconds
	}
	if h.LivenessProbe.FailureThreshold < 1 {
		h.LivenessProbe.FailureThreshold = rs.LivenessProbe.FailureThreshold
	}
	if h.LivenessProbe.StartupDelaySeconds < 1 {
		h.LivenessProbe.StartupDelaySeconds = rs.LivenessProbe.StartupDelaySeconds
	}
	if h.LivenessProbe.Exec == nil {
		h.LivenessProbe.Exec = &corev1.ExecAction{
			Command: []string{"/opt/percona/mongodb-healthcheck", "k8s", "liveness"},
		}

		if cr.TLSEnabled() {
			h.LivenessProbe.Exec.Command = append(
				h.LivenessProbe.Exec.Command,
				"--ssl", "--sslInsecure", "--sslCAFile", "/etc/mongodb-ssl/ca.crt", "--sslPEMKeyFile", "/tmp/tls.pem",
			)
		}
	}
	startupDelaySecondsFlag := "--startupDelaySeconds"
	if !h.LivenessProbe.CommandHas(startupDelaySecondsFlag) {
		h.LivenessProbe.Exec.Command = append(
			h.LivenessProbe.Exec.Command,
			startupDelaySecondsFlag, strconv.Itoa(h.LivenessProbe.StartupDelaySeconds),
		)
	}
}

func (h *HiddenSpec) setReadinessProbe(cr *PerconaServerMongoDB, rs *ReplsetSpec) {
	if h.ReadinessProbe == nil {
		h.ReadinessProbe = &corev1.Probe{}
	}

	if h.ReadinessProbe.TCPSocket == nil && h.ReadinessProbe.Exec == nil {
		h.ReadinessProbe.Exec = &corev1.ExecAction{
			Command: []string{
				"/opt/percona/mongodb-healthcheck",
				"k8s", "readiness",
				"--component", "mongod",
			},
		}
		if cr.CompareVersion("1.22.0") >= 0 && cr.TLSEnabled() {
			h.ReadinessProbe.Exec.Command = append(h.ReadinessProbe.Exec.Command,
				"--ssl", "--sslInsecure",
				"--sslCAFile", "/etc/mongodb-ssl/ca.crt",
				"--sslPEMKeyFile", "/tmp/tls.pem")
		}
	}
	if h.ReadinessProbe.InitialDelaySeconds < 1 {
		h.ReadinessProbe.InitialDelaySeconds = rs.ReadinessProbe.InitialDelaySeconds
	}
	if h.ReadinessProbe.TimeoutSeconds < 1 {
		h.ReadinessProbe.TimeoutSeconds = rs.ReadinessProbe.TimeoutSeconds
	}
	if h.ReadinessProbe.PeriodSeconds < 1 {
		h.ReadinessProbe.PeriodSeconds = rs.ReadinessProbe.PeriodSeconds
	}
	if h.ReadinessProbe.FailureThreshold < 1 {
		h.ReadinessProbe.FailureThreshold = rs.ReadinessProbe.FailureThreshold
	}
}

func (h *HiddenSpec) SetDefaults(cr *PerconaServerMongoDB, rs *ReplsetSpec) error {
	if !h.Enabled {
		return nil
	}

	if h.VolumeSpec != nil {
		if err := h.VolumeSpec.reconcileOpts(); err != nil {
			return errors.Wrapf(err, "reconcile volumes for replset %s nonVoting", rs.Name)
		}
	} else {
		h.VolumeSpec = rs.VolumeSpec
	}

	h.setLivenessProbe(cr, rs)
	h.setReadinessProbe(cr, rs)
	if cr.CompareVersion("1.24.0") >= 0 {
		h.StartupProbe = startupProbeWithDefaults(h.StartupProbe, rs.StartupProbe)
	}

	if len(h.ServiceAccountName) == 0 {
		h.ServiceAccountName = WorkloadSA
	}

	//nolint:staticcheck
	if err := h.MultiAZ.reconcileOpts(cr); err != nil {
		return errors.Wrapf(err, "reconcile multiAZ options for replset %s-hidden", rs.Name)
	}

	if h.ContainerSecurityContext == nil {
		h.ContainerSecurityContext = rs.ContainerSecurityContext
	}

	if h.PodSecurityContext == nil {
		h.PodSecurityContext = rs.PodSecurityContext
	}

	if err := h.Configuration.SetDefaults(); err != nil {
		return errors.Wrap(err, "failed to set configuration defaults")
	}

	return nil
}

// defaultStartupProbe holds off liveness until mongod accepts connections.
func defaultStartupProbe(cr *PerconaServerMongoDB) *corev1.Probe {
	probe := &corev1.Probe{
		Exec: &corev1.ExecAction{
			Command: []string{
				"/opt/percona/mongodb-healthcheck",
				"k8s", "startup",
				"--component", "mongod",
			},
		},
		TimeoutSeconds:   10,
		PeriodSeconds:    10,
		SuccessThreshold: 1,
		FailureThreshold: 8640, // 24h with the default period
	}
	if cr.TLSEnabled() {
		probe.Exec.Command = append(probe.Exec.Command,
			"--ssl", "--sslInsecure",
			"--sslCAFile", "/etc/mongodb-ssl/ca.crt",
			"--sslPEMKeyFile", "/tmp/tls.pem")
	}
	return probe
}

func startupProbeWithDefaults(probe, defaults *corev1.Probe) *corev1.Probe {
	if probe == nil {
		return defaults.DeepCopy()
	}
	if probe.ProbeHandler == (corev1.ProbeHandler{}) {
		probe.ProbeHandler = *defaults.ProbeHandler.DeepCopy()
	}
	if probe.TimeoutSeconds < 1 {
		probe.TimeoutSeconds = defaults.TimeoutSeconds
	}
	if probe.PeriodSeconds < 1 {
		probe.PeriodSeconds = defaults.PeriodSeconds
	}
	if probe.SuccessThreshold < 1 {
		probe.SuccessThreshold = defaults.SuccessThreshold
	}
	if probe.FailureThreshold < 1 {
		probe.FailureThreshold = defaults.FailureThreshold
	}
	return probe
}

func (rs *ReplsetSpec) setSafeDefaults(log logr.Logger) {
	if rs.Arbiter.Enabled {
		if rs.Arbiter.Size != 1 {
			log.Info("Setting safe defaults, updating arbiter size", "oldSize", rs.Arbiter.Size, "newSize", 1)
			rs.Arbiter.Size = 1
		}
		if rs.GetMongodSize() < minSafeReplicasetSizeWithArbiter {
			log.Info("Setting safe defaults, updating replset size",
				"oldSize", rs.GetMongodSize(), "newSize", minSafeReplicasetSizeWithArbiter)
			rs.setMongodSize(minSafeReplicasetSizeWithArbiter)
		}
		if rs.GetMongodSize()%2 != 0 {
			log.Info("Setting safe defaults, disabling arbiter due to odd replset size", "size", rs.GetMongodSize())
			rs.Arbiter.Enabled = false
			rs.Arbiter.Size = 0
		}
	} else {
		if rs.GetMongodSize() < 2 {
			log.Info("Setting safe defaults, updating replset size to meet the minimum number of replicas",
				"oldSize", rs.GetMongodSize(), "newSize", defaultMongodSize)
			rs.setMongodSize(defaultMongodSize)
		}
		if rs.GetMongodSize()%2 == 0 {
			log.Info("Setting safe defaults, increasing replset size to have a odd number of replicas",
				"oldSize", rs.GetMongodSize(), "newSize", rs.GetMongodSize()+1)
			rs.setMongodSize(rs.GetMongodSize() + 1)
		}
	}
}

func (rs *ReplsetSpec) checkSafeInstanceDefaults(unsafe UnsafeFlags) error {
	members, voters, dataBearingVoters, primaryEligible := rs.instanceCounts()

	if members > maxReplsetMembers {
		return errors.Errorf("a replica set supports at most %d members, got %d",
			maxReplsetMembers, members)
	}

	if !rs.UseImplicitVotePolicy() {
		if voters > maxVotingMembers {
			return errors.Errorf("a replica set supports at most %d voting members, got %d",
				maxVotingMembers, voters)
		}

		if !unsafe.ReplsetSize && voters%2 == 0 {
			return errors.Errorf("the number of voting members must be odd, got %d. "+
				"Set spec.unsafeFlags.replsetSize to true to disable this check", voters)
		}
	}

	if primaryEligible == 0 {
		return errors.New("no instance can hold the primary: at least one instance needs " +
			"replicas > 0 with votes > 0 and a nonzero effective priority")
	}

	if !unsafe.ReplsetSize {
		if dataBearingVoters < minSafeDataBearingVoters {
			return errors.Errorf("a replica set needs at least %d data-bearing voting members, got %d. "+
				"Set spec.unsafeFlags.replsetSize to true to disable this check",
				minSafeDataBearingVoters, dataBearingVoters)
		}

		// Every arbiter votes and nothing else votes without holding data.
		// MongoDB 5.3+ refuses a second arbiter unless every node runs with
		// allowMultipleArbiters.
		if arbiters := voters - dataBearingVoters; arbiters > 1 {
			return errors.Errorf("a replica set must have at most one arbiter, got %d. "+
				"Set spec.unsafeFlags.replsetSize to true to disable this check", arbiters)
		}
	}

	mode, err := rs.Configuration.GetTLSMode()
	if err != nil {
		return errors.Wrap(err, "get tls mode")
	}
	if mode != "" {
		return errors.New("tlsMode must be set using spec.tls.mode")
	}

	for i := range rs.Instances {
		mode, err := rs.Instances[i].Configuration.GetTLSMode()
		if err != nil {
			return errors.Wrapf(err, "instance %s: get tls mode", rs.Instances[i].Name)
		}
		if mode != "" {
			return errors.Errorf("instance %s: tlsMode must be set using spec.tls.mode", rs.Instances[i].Name)
		}
	}

	return nil
}

func (rs *ReplsetSpec) checkSafeDefaults(unsafe UnsafeFlags) error {
	if rs.InstanceMode() {
		return rs.checkSafeInstanceDefaults(unsafe)
	}

	if !unsafe.ReplsetSize {
		if rs.Arbiter.Enabled {
			if rs.Arbiter.Size != 1 {
				return errors.New("arbiter size must be 1. Set spec.unsafeFlags.replsetSize to true to disable this check")
			}
			if rs.GetMongodSize() < minSafeReplicasetSizeWithArbiter {
				return errors.Errorf("replset size must be at least %d with arbiter. Set spec.unsafeFlags.replsetSize to true to disable this check", minSafeReplicasetSizeWithArbiter)
			}
			if rs.GetMongodSize()%2 != 0 {
				return errors.New("arbiter must disabled due to odd replset size. Set spec.unsafeFlags.replsetSize to true to disable this check")
			}
		} else {
			if rs.GetMongodSize() < 2 {
				return errors.Errorf("replset size must be at least %d. Set spec.unsafeFlags.replsetSize to true to disable this check", defaultMongodSize)
			}
			if rs.GetMongodSize()%2 == 0 {
				return errors.New("replset size must be odd. Set spec.unsafeFlags.replsetSize to true to disable this check")
			}
		}
	}

	mode, err := rs.Configuration.GetTLSMode()
	if err != nil {
		return errors.Wrap(err, "get tls mode")
	}

	if mode != "" {
		return errors.New("tlsMode must be set using spec.tls.mode")
	}

	return nil
}

func (m *MultiAZ) reconcileOpts(cr *PerconaServerMongoDB) error {
	m.reconcileAffinityOpts(cr)
	m.reconcileTopologySpreadConstraints(cr)
	if cr.CompareVersion("1.15.0") >= 0 {
		if m.TerminationGracePeriodSeconds == nil {
			m.TerminationGracePeriodSeconds = new(int64)
			*m.TerminationGracePeriodSeconds = 60
		}
	}
	if cr.CompareVersion("1.15.0") == 0 {
		if !cr.Spec.UnsafeConf && *m.TerminationGracePeriodSeconds < 30 {
			m.TerminationGracePeriodSeconds = new(int64)
			*m.TerminationGracePeriodSeconds = 60
		}
	}
	if cr.CompareVersion("1.16.0") >= 0 {
		if *m.TerminationGracePeriodSeconds < 30 && !cr.Spec.Unsafe.TerminationGracePeriod {
			return errors.New("terminationGracePeriodSeconds must be at least 30 seconds for safe configuration. Set spec.unsafeFlags.terminationGracePeriod to true to disable this check")
		}
	}
	return nil
}

var affinityValidTopologyKeys = map[string]struct{}{
	AffinityOff:                     {},
	"kubernetes.io/hostname":        {},
	"topology.kubernetes.io/zone":   {},
	"topology.kubernetes.io/region": {},
}

var affinityValidTopologyKeysPre116 = map[string]struct{}{
	AffinityOff:                                {},
	"kubernetes.io/hostname":                   {},
	"failure-domain.beta.kubernetes.io/zone":   {},
	"failure-domain.beta.kubernetes.io/region": {},
}

var defaultAffinityTopologyKey = "kubernetes.io/hostname"

const AffinityOff = "none"

// reconcileAffinityOpts ensures that the affinity is set to the valid values.
// - if the affinity doesn't set at all - set topology key to `defaultAffinityTopologyKey`
// - if topology key is set and the value not the one of `affinityValidTopologyKeys` - set to `defaultAffinityTopologyKey`
// - if topology key set to valuse of `AffinityOff` - disable the affinity at all
// - if `Advanced` affinity is set - leave everything as it is and set topology key to nil (Advanced options has a higher priority)
func (m *MultiAZ) reconcileAffinityOpts(cr *PerconaServerMongoDB) {
	validTopologyKeys := affinityValidTopologyKeys
	if cr.CompareVersion("1.16.0") < 0 {
		validTopologyKeys = affinityValidTopologyKeysPre116
	}

	switch {
	case m.Affinity == nil:
		m.Affinity = &PodAffinity{
			TopologyKey: &defaultAffinityTopologyKey,
		}

	case m.Affinity.TopologyKey == nil:
		m.Affinity.TopologyKey = &defaultAffinityTopologyKey

	case m.Affinity.Advanced != nil:
		m.Affinity.TopologyKey = nil

	case m.Affinity != nil && m.Affinity.TopologyKey != nil:
		if _, ok := validTopologyKeys[*m.Affinity.TopologyKey]; !ok {
			m.Affinity.TopologyKey = &defaultAffinityTopologyKey
		}
	}
}

func (m *MultiAZ) reconcileTopologySpreadConstraints(cr *PerconaServerMongoDB) {
	if cr.CompareVersion("1.15.0") < 0 {
		return
	}

	for i := range m.TopologySpreadConstraints {
		if m.TopologySpreadConstraints[i].MaxSkew == 0 {
			m.TopologySpreadConstraints[i].MaxSkew = 1
		}
		if m.TopologySpreadConstraints[i].TopologyKey == "" {
			m.TopologySpreadConstraints[i].TopologyKey = defaultAffinityTopologyKey
		}
		if m.TopologySpreadConstraints[i].WhenUnsatisfiable == "" {
			m.TopologySpreadConstraints[i].WhenUnsatisfiable = corev1.DoNotSchedule
		}
	}
}

func (v *VolumeSpec) reconcileOpts() error {
	if v.EmptyDir == nil && v.HostPath == nil && v.PersistentVolumeClaim.PersistentVolumeClaimSpec == nil {
		v.PersistentVolumeClaim.PersistentVolumeClaimSpec = &corev1.PersistentVolumeClaimSpec{}
	}

	if v.PersistentVolumeClaim.PersistentVolumeClaimSpec != nil {
		_, ok := v.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
		if !ok {
			return fmt.Errorf("volume.resources.storage can't be empty")
		}

		if v.PersistentVolumeClaim.AccessModes == nil || len(v.PersistentVolumeClaim.AccessModes) == 0 {
			v.PersistentVolumeClaim.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		}
	}

	return nil
}

// validateStorageAutoscaling validates the storage autoscaling configuration
func (cr *PerconaServerMongoDB) validateStorageAutoscaling() error {
	spec := cr.Spec.StorageAutoscaling()
	if spec == nil || !spec.Enabled {
		return nil
	}

	if !spec.MaxSize.IsZero() {
		minSize := resource.MustParse("1Gi")
		if spec.MaxSize.Cmp(minSize) < 0 {
			return errors.Errorf("maxSize must be at least 1Gi")
		}
	}

	return nil
}

// setStorageAutoscalingDefaults sets default values for storage autoscaling configuration
func (cr *PerconaServerMongoDB) setStorageAutoscalingDefaults() {
	spec := cr.Spec.StorageAutoscaling()
	if spec == nil {
		return
	}

	if spec.TriggerThresholdPercent == 0 {
		spec.TriggerThresholdPercent = 80
	}

	if spec.TriggerThresholdPercent == 0 {
		cr.Spec.StorageAutoscaling().TriggerThresholdPercent = 80
	}

	if spec.GrowthStep.IsZero() {
		spec.GrowthStep = resource.MustParse("2Gi")
	}
}

func (cr *PerconaServerMongoDB) setSearchDefaults(platform version.Platform) {
	if cr.Spec.Search == nil {
		return
	}

	var userId *int64
	if platform == version.PlatformKubernetes {
		userId = new(int64(1001))
	}

	if cr.Spec.Search.ContainerSecurityContext == nil {
		cr.Spec.Search.ContainerSecurityContext = &corev1.SecurityContext{
			RunAsNonRoot: new(true),
			RunAsGroup:   userId,
			RunAsUser:    userId,
		}
	}

	if cr.Spec.Search.PodSecurityContext == nil {
		cr.Spec.Search.PodSecurityContext = &corev1.PodSecurityContext{
			RunAsUser:  userId,
			RunAsGroup: userId,
			FSGroup:    userId,
		}
	}
}

func validateOCIStorages(cr *PerconaServerMongoDB) error {
	var okeWorkloadIdentityRegion string

	for _, stg := range cr.Spec.Backup.Storages {
		if stg.Type != BackupStorageOCI {
			continue
		}

		if stg.OCI.Credentials.Type == AuthTypeOkeWorkloadIdentity {
			if okeWorkloadIdentityRegion == "" {
				okeWorkloadIdentityRegion = stg.OCI.Region
			} else if okeWorkloadIdentityRegion != stg.OCI.Region {
				return errors.New("all OCI storages using okeWorkloadIdentity need to be in the same region")
			}
		}
	}

	return nil
}

func defaultReadinessProbe(
	cr *PerconaServerMongoDB,
	probe *corev1.Probe,
	rsName string,
	port int) *corev1.Probe {
	if probe == nil {
		probe = &corev1.Probe{}
	}

	if probe.TCPSocket == nil && probe.Exec == nil {
		probe.Exec = &corev1.ExecAction{
			Command: []string{
				"/opt/percona/mongodb-healthcheck",
				"k8s", "readiness",
				"--component", "mongod",
			},
		}
		if cr.TLSEnabled() && cr.CompareVersion("1.22.0") >= 0 {
			probe.Exec.Command = append(probe.Exec.Command,
				"--ssl", "--sslInsecure",
				"--sslCAFile", "/etc/mongodb-ssl/ca.crt",
				"--sslPEMKeyFile", "/tmp/tls.pem")
		}

		if cr.CompareVersion("1.15.0") < 0 {
			probe.Exec = nil
			probe.TCPSocket = &corev1.TCPSocketAction{
				Port: intstr.FromInt(int(port)),
			}
		}
	}

	if probe.InitialDelaySeconds < 1 {
		probe.InitialDelaySeconds = 10
	}
	if probe.TimeoutSeconds < 1 {
		probe.TimeoutSeconds = 2
	}
	if probe.PeriodSeconds < 1 {
		probe.PeriodSeconds = 3
	}
	if probe.SuccessThreshold < 1 {
		probe.SuccessThreshold = 1
	}
	if probe.FailureThreshold < 1 {
		if cr.CompareVersion("1.11.0") >= 0 && rsName == ConfigReplSetName {
			probe.FailureThreshold = 3
		} else {
			probe.FailureThreshold = 8
		}
	}
	return probe
}

func defaultLivenessProbe(cr *PerconaServerMongoDB, probe *LivenessProbeExtended) *LivenessProbeExtended {
	if probe == nil {
		probe = &LivenessProbeExtended{}
	}
	if probe.StartupDelaySeconds == 0 {
		probe.StartupDelaySeconds = 2 * 60 * 60
	}
	if probe.Exec == nil {
		probe.Exec = &corev1.ExecAction{
			Command: []string{"mongodb-healthcheck", "k8s", "liveness"},
		}

		probe.Exec.Command[0] = "/data/db/mongodb-healthcheck"
		if cr.TLSEnabled() {
			probe.Exec.Command = append(probe.Exec.Command,
				"--ssl", "--sslInsecure",
				"--sslCAFile", "/etc/mongodb-ssl/ca.crt",
				"--sslPEMKeyFile", "/tmp/tls.pem")
		}

		if !probe.CommandHas(startupDelaySecondsFlag) {
			probe.Exec.Command = append(
				probe.Exec.Command,
				startupDelaySecondsFlag, strconv.Itoa(probe.StartupDelaySeconds),
			)
		}

		if cr.CompareVersion("1.14.0") >= 0 {
			probe.Exec.Command[0] = "/opt/percona/mongodb-healthcheck"
		}
	}

	if probe.InitialDelaySeconds < 1 {
		probe.InitialDelaySeconds = livenessProbeInitialDelaySecondsDefault
	}
	if probe.TimeoutSeconds < 1 {
		probe.TimeoutSeconds = livenessProbeTimeoutSecondsDefault
	}
	if probe.PeriodSeconds < 1 {
		probe.PeriodSeconds = livenessProbePeriodSecondsDefault
	}
	if probe.FailureThreshold < 1 {
		probe.FailureThreshold = livenessProbeFailureThresholdDefault
	}
	return probe
}

var (
	errStorageCRVersion = errors.New("dedicated storage requires crVersion 1.24.0 or newer")
	errJournalInMemory  = errors.New("journalStorage is not supported with the inMemory storage engine")
	errJournalNoDataPVC = errors.New("journalStorage requires the data volume to be a persistentVolumeClaim")
	errLogNoCollector   = errors.New("logStorage requires the log collector to be enabled")
)

type storageComponent struct {
	prefix  string
	enabled bool
	journal *StorageSpec
	log     *StorageSpec
	volume  *VolumeSpec
}

// storageComponents lists the members of rs that can have dedicated storage. The arbiter has none.
func (rs *ReplsetSpec) storageComponents() []storageComponent {
	return []storageComponent{
		{enabled: true, journal: rs.JournalStorage, log: rs.LogStorage, volume: rs.VolumeSpec},
		{prefix: "nonvoting.", enabled: rs.NonVoting.Enabled, journal: rs.NonVoting.JournalStorage, log: rs.NonVoting.LogStorage, volume: rs.NonVoting.VolumeSpec},
		{prefix: "hidden.", enabled: rs.Hidden.Enabled, journal: rs.Hidden.JournalStorage, log: rs.Hidden.LogStorage, volume: rs.Hidden.VolumeSpec},
	}
}

func (cr *PerconaServerMongoDB) validateStorage(rs *ReplsetSpec) error {
	if rs.InstanceMode() {
		return cr.validateInstanceStorage(rs)
	}

	for _, c := range rs.storageComponents() {
		if !c.enabled {
			continue
		}
		if err := cr.validateComponentStorage(rs, c, true); err != nil {
			return err
		}
	}

	return nil
}

// validateInstanceStorage checks log and journal storage of a replset that
// declares its members through instances[]. It runs after the instances
// inherited the replset-level values, so every data-bearing instance is
// checked against its own data volume.
func (cr *PerconaServerMongoDB) validateInstanceStorage(rs *ReplsetSpec) error {
	if rs.NonVoting.JournalStorage != nil || rs.NonVoting.LogStorage != nil ||
		rs.Hidden.JournalStorage != nil || rs.Hidden.LogStorage != nil {
		return errors.New("nonvoting and hidden journalStorage/logStorage are not used with instances[]: declare them on the instance")
	}

	// The replset-level values are checked on their own so that an error
	// names the field the user set; the data volume check needs an instance.
	replsetLevel := storageComponent{enabled: true, journal: rs.JournalStorage, log: rs.LogStorage}
	if err := cr.validateComponentStorage(rs, replsetLevel, false); err != nil {
		return err
	}

	for i := range rs.Instances {
		inst := &rs.Instances[i]
		prefix := fmt.Sprintf("instances[%s].", inst.Name)

		if inst.ResolveMember().ArbiterOnly {
			if inst.JournalStorage != nil || inst.LogStorage != nil {
				return errors.Errorf("%sjournalStorage/logStorage: arbiter groups hold no data", prefix)
			}
			continue
		}

		c := storageComponent{prefix: prefix, enabled: true,
			journal: inst.JournalStorage, log: inst.LogStorage, volume: inst.VolumeSpec}
		if err := cr.validateComponentStorage(rs, c, true); err != nil {
			return err
		}
	}

	return nil
}

func (cr *PerconaServerMongoDB) validateComponentStorage(rs *ReplsetSpec, c storageComponent, checkVolume bool) error {
	if c.log != nil {
		name := c.prefix + "logStorage"
		if cr.CompareVersion("1.24.0") < 0 {
			return errors.Wrap(errStorageCRVersion, name)
		}
		if !cr.IsLogCollectorEnabled() {
			return errors.Wrap(errLogNoCollector, name)
		}
	}

	if c.journal != nil {
		name := c.prefix + "journalStorage"
		if cr.CompareVersion("1.24.0") < 0 {
			return errors.Wrap(errStorageCRVersion, name)
		}
		if rs.Storage != nil && rs.Storage.Engine == StorageEngineInMemory {
			return errors.Wrap(errJournalInMemory, name)
		}
		if checkVolume && (c.volume == nil || c.volume.PersistentVolumeClaim.PersistentVolumeClaimSpec == nil) {
			return errors.Wrap(errJournalNoDataPVC, name)
		}
	}

	return nil
}

func setDefaultAccessModes(pvc *PVCSpec) {
	if pvc == nil || pvc.PersistentVolumeClaimSpec == nil {
		return
	}
	if len(pvc.AccessModes) == 0 {
		pvc.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}
}

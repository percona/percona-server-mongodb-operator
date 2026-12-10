package v1

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	"github.com/go-logr/logr"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	"gopkg.in/yaml.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8sversion "k8s.io/apimachinery/pkg/version"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-backup-mongodb/pbm/compress"
	"github.com/percona/percona-backup-mongodb/pbm/defs"

	"github.com/percona/percona-server-mongodb-operator/pkg/mcs"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	"github.com/percona/percona-server-mongodb-operator/pkg/util/numstr"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// PerconaServerMongoDB is the Schema for the perconaservermongodbs API
// +k8s:openapi-gen=true
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName="psmdb"
// +kubebuilder:printcolumn:name="ENDPOINT",type="string",JSONPath=".status.host"
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type PerconaServerMongoDB struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PerconaServerMongoDBSpec   `json:"spec,omitempty"`
	Status PerconaServerMongoDBStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// PerconaServerMongoDBList contains a list of PerconaServerMongoDB
type PerconaServerMongoDBList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PerconaServerMongoDB `json:"items"`
}

type ClusterRole string

const (
	ClusterRoleShardSvr  ClusterRole = "shardsvr"
	ClusterRoleConfigSvr ClusterRole = "configsvr"
)

// PerconaServerMongoDBSpec defines the desired state of PerconaServerMongoDB
// +kubebuilder:validation:XValidation:rule="!self.?pmm.?enabled.orValue(false) || self.?pmm.?querySource.orValue('profiler') != 'mongolog' || self.?logcollector.?enabled.orValue(false)",message="pmm.querySource 'mongolog' requires logcollector to be enabled"
type PerconaServerMongoDBSpec struct {
	Pause             bool                          `json:"pause,omitempty"`
	Unmanaged         bool                          `json:"unmanaged,omitempty"`
	CRVersion         string                        `json:"crVersion,omitempty"`
	Platform          *version.Platform             `json:"platform,omitempty"`
	Image             string                        `json:"image"`
	ImagePullSecrets  []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	UnsafeConf        bool                          `json:"allowUnsafeConfigurations,omitempty"`
	Unsafe            UnsafeFlags                   `json:"unsafeFlags,omitempty"`
	IgnoreLabels      []string                      `json:"ignoreLabels,omitempty"`
	IgnoreAnnotations []string                      `json:"ignoreAnnotations,omitempty"`
	// +kubebuilder:validation:MaxItems=50
	Replsets                     []*ReplsetSpec                       `json:"replsets,omitempty"`
	Secrets                      *SecretsSpec                         `json:"secrets,omitempty"`
	Backup                       BackupSpec                           `json:"backup,omitempty"`
	ImagePullPolicy              corev1.PullPolicy                    `json:"imagePullPolicy,omitempty"`
	PMM                          PMMSpec                              `json:"pmm,omitempty"`
	UpdateStrategy               appsv1.StatefulSetUpdateStrategyType `json:"updateStrategy,omitempty"`
	RevisionHistoryLimit         *int32                               `json:"revisionHistoryLimit,omitempty"`
	UpgradeOptions               UpgradeOptions                       `json:"upgradeOptions,omitempty"`
	SchedulerName                string                               `json:"schedulerName,omitempty"`
	ClusterServiceDNSSuffix      string                               `json:"clusterServiceDNSSuffix,omitempty"`
	ClusterServiceDNSMode        DNSMode                              `json:"clusterServiceDNSMode,omitempty"`
	Sharding                     Sharding                             `json:"sharding,omitempty"`
	InitImage                    string                               `json:"initImage,omitempty"`
	InitContainerSecurityContext *corev1.SecurityContext              `json:"initContainerSecurityContext,omitempty"`
	MultiCluster                 MultiCluster                         `json:"multiCluster,omitempty"`
	TLS                          *TLSSpec                             `json:"tls,omitempty"`
	Users                        []User                               `json:"users,omitempty"`
	Roles                        []Role                               `json:"roles,omitempty"`
	// Deprecated: Use StorageScaling.EnableVolumeScaling instead
	VolumeExpansionEnabled bool              `json:"enableVolumeExpansion,omitempty"`
	LogCollector           *LogCollectorSpec `json:"logcollector,omitempty"`
	// Deprecated: Use StorageScaling.EnableExternalAutoscaling instead
	EnableExternalVolumeAutoscaling bool                `json:"enableExternalVolumeAutoscaling,omitempty"`
	StorageScaling                  *StorageScalingSpec `json:"storageScaling,omitempty"`
	VaultSpec                       *VaultSpec          `json:"vault,omitempty"`
	VPA                             *VPASpec            `json:"vpa,omitempty"`
	Search                          *SearchSpec         `json:"search,omitempty"`
	DefaultRWConcern                *DefaultRWConcern   `json:"defaultRWConcern,omitempty"`
}

type DefaultRWConcern struct {
	// +kubebuilder:validation:Enum={local,available,majority}
	ReadConcern  string                   `json:"readConcern,omitempty"`
	WriteConcern *DefaultWriteConcernSpec `json:"writeConcern,omitempty"`
}

type DefaultWriteConcernSpec struct {
	W string `json:"w,omitempty"`
	// +kubebuilder:validation:Minimum=0
	WTimeout int `json:"wtimeout,omitempty"`
}

type UserRole struct {
	Name string `json:"name"`
	DB   string `json:"db"`
}

type SecretKeySelector struct {
	Name string `json:"name"`
	Key  string `json:"key,omitempty"`
}

type User struct {
	Name              string             `json:"name"`
	DB                string             `json:"db,omitempty"`
	PasswordSecretRef *SecretKeySelector `json:"passwordSecretRef,omitempty"`
	Roles             []UserRole         `json:"roles"`
}

func (u *User) UserID() string {
	return u.DB + "." + u.Name
}

func (u *User) IsExternalDB() bool {
	return u.DB == "$external"
}

func (u *User) DefaultSecretName(cr *PerconaServerMongoDB) string {
	return fmt.Sprintf("%s-custom-user-secret", cr.Name)
}

func (u *User) SecretName(cr *PerconaServerMongoDB) string {
	if u.PasswordSecretRef != nil {
		return u.PasswordSecretRef.Name
	}

	return u.DefaultSecretName(cr)
}

type RoleAuthenticationRestriction struct {
	ClientSource  []string `json:"clientSource,omitempty"`
	ServerAddress []string `json:"serverAddress,omitempty"`
}

type RoleResource struct {
	Collection string `json:"collection,omitempty"`
	DB         string `json:"db,omitempty"`
	Cluster    *bool  `json:"cluster,omitempty"`
}

type RolePrivilege struct {
	Actions  []string     `json:"actions"`
	Resource RoleResource `json:"resource,omitempty"`
}

type InheritenceRole struct {
	Role string `json:"role"`
	DB   string `json:"db"`
}

type Role struct {
	Role                       string                          `json:"role"`
	DB                         string                          `json:"db"`
	Privileges                 []RolePrivilege                 `json:"privileges"`
	AuthenticationRestrictions []RoleAuthenticationRestriction `json:"authenticationRestrictions,omitempty"`
	Roles                      []InheritenceRole               `json:"roles,omitempty"`
}

type UnsafeFlags struct {
	TLS                    bool `json:"tls,omitempty"`
	ReplsetSize            bool `json:"replsetSize,omitempty"`
	MongosSize             bool `json:"mongosSize,omitempty"`
	TerminationGracePeriod bool `json:"terminationGracePeriod,omitempty"`
	BackupIfUnhealthy      bool `json:"backupIfUnhealthy,omitempty"`
}

type TLSMode string

const (
	TLSModeDisabled TLSMode = "disabled"
	TLSModeAllow    TLSMode = "allowTLS"
	TLSModePrefer   TLSMode = "preferTLS"
	TLSModeRequire  TLSMode = "requireTLS"
)

type CertManagementPolicy string

const (
	CertManagementAuto             CertManagementPolicy = "auto"
	CertManagementUserProvidedOnly CertManagementPolicy = "userProvidedOnly"
)

type TLSSpec struct {
	Mode                     TLSMode                `json:"mode,omitempty"`
	AllowInvalidCertificates *bool                  `json:"allowInvalidCertificates,omitempty"`
	CertValidityDuration     metav1.Duration        `json:"certValidityDuration,omitempty"`
	IssuerConf               cmmeta.IssuerReference `json:"issuerConf,omitempty"`
	// +kubebuilder:default=auto
	// +kubebuilder:validation:Enum={auto,userProvidedOnly}
	CertManagementPolicy CertManagementPolicy `json:"certManagementPolicy,omitempty"`
}

func (cr *PerconaServerMongoDB) InvalidCertificatesAllowed() bool {
	if cr.CompareVersion("1.24.0") < 0 {
		return true
	}
	return ptr.Deref(cr.Spec.TLS.AllowInvalidCertificates, DefaultAllowInvalidCertificates)
}

func (spec *PerconaServerMongoDBSpec) Replset(name string) *ReplsetSpec {
	switch name {
	case "":
		return nil
	case ConfigReplSetName:
		return spec.Sharding.ConfigsvrReplSet
	}
	for _, rs := range spec.Replsets {
		if rs != nil && rs.Name == name {
			return rs
		}
	}
	return nil
}

// IsExternalVolumeAutoscalingEnabled returns whether external volume autoscaling is enabled.
func (spec *PerconaServerMongoDBSpec) IsExternalVolumeAutoscalingEnabled() bool {
	if spec.StorageScaling != nil {
		return spec.StorageScaling.EnableExternalAutoscaling
	}
	return spec.EnableExternalVolumeAutoscaling
}

// IsVolumeExpansionEnabled returns whether volume expansion is enabled.
func (spec *PerconaServerMongoDBSpec) IsVolumeExpansionEnabled() bool {
	if spec.StorageScaling != nil {
		return spec.StorageScaling.EnableVolumeScaling
	}
	return spec.VolumeExpansionEnabled
}

// IsVolumeShrinkEnabled returns whether PVC shrink operations are enabled.
func (spec *PerconaServerMongoDBSpec) IsVolumeShrinkEnabled() bool {
	if spec.StorageScaling != nil {
		return spec.StorageScaling.EnableVolumeShrink
	}
	return false
}

func (spec *PerconaServerMongoDBSpec) ShrinkMaxDiskUsagePercent() float64 {
	if spec.StorageScaling != nil && spec.StorageScaling.ShrinkOpts != nil && spec.StorageScaling.ShrinkOpts.MaxDiskUsagePercent != nil {
		return float64(*spec.StorageScaling.ShrinkOpts.MaxDiskUsagePercent) / 100.0
	}
	return 0.8
}

// StorageAutoscaling returns the storage autoscaling configuration.
func (spec *PerconaServerMongoDBSpec) StorageAutoscaling() *AutoscalingSpec {
	if spec.StorageScaling == nil {
		return nil
	}
	return spec.StorageScaling.Autoscaling
}

const (
	SmartUpdateStatefulSetStrategyType appsv1.StatefulSetUpdateStrategyType = "SmartUpdate"
)

// DNSMode string describes the mode used to generate fqdn/ip for communication between nodes
// +enum
type DNSMode string

const (
	// DNSModeServiceMesh means a FQDN (<pod>.<ns>.svc.cluster.local) will be generated,
	// assumming the FQDN is resolvable and available in all clusters
	DNSModeServiceMesh DNSMode = "ServiceMesh"

	// DNSModeInternal means the local FQDN (<pod>.<svc>.<ns>.svc.cluster.local) will be used
	DNSModeInternal DNSMode = "Internal"

	// DNSModeExternal means external IPs will be used in case of the services are exposed
	DNSModeExternal DNSMode = "External"
)

type Sharding struct {
	Enabled  bool         `json:"enabled"`
	Mongos   *MongosSpec  `json:"mongos,omitempty"`
	Balancer BalancerSpec `json:"balancer,omitempty"`

	// +kubebuilder:validation:XValidation:rule="!has(self.instances)",message="cannot declare configsvrReplSet using instances[]"
	ConfigsvrReplSet *ReplsetSpec `json:"configsvrReplSet,omitempty"`
}

type BalancerSpec struct {
	Enabled *bool `json:"enabled,omitempty"`
}

func (b *BalancerSpec) IsEnabled() bool {
	return b.Enabled == nil || *b.Enabled
}

type UpgradeOptions struct {
	VersionServiceEndpoint string          `json:"versionServiceEndpoint,omitempty"`
	Apply                  UpgradeStrategy `json:"apply,omitempty"`
	Schedule               string          `json:"schedule,omitempty"`
	SetFCV                 bool            `json:"setFCV,omitempty"`
}

type ReplsetMemberStatus struct {
	Name     string            `json:"name,omitempty"`
	State    mongo.MemberState `json:"state,omitempty"`
	StateStr string            `json:"stateStr,omitempty"`
}

type MongosStatus struct {
	Size    int      `json:"size"`
	Ready   int      `json:"ready"`
	Status  AppState `json:"status,omitempty"`
	Message string   `json:"message,omitempty"`
}

type ReplsetStatus struct {
	Members     map[string]ReplsetMemberStatus `json:"members,omitempty"`
	ClusterRole ClusterRole                    `json:"clusterRole,omitempty"`

	Initialized  bool     `json:"initialized,omitempty"`
	AddedAsShard *bool    `json:"added_as_shard,omitempty"`
	Size         int32    `json:"size"`
	Ready        int32    `json:"ready"`
	Status       AppState `json:"status,omitempty"`
	Message      string   `json:"message,omitempty"`
}

type MultiCluster struct {
	Enabled   bool   `json:"enabled"`
	DNSSuffix string `json:"DNSSuffix,omitempty"`
}

type AppState string

const (
	AppStateNone     AppState = ""
	AppStateInit     AppState = "initializing"
	AppStateStopping AppState = "stopping"
	AppStatePaused   AppState = "paused"
	AppStateReady    AppState = "ready"
	AppStateError    AppState = "error"

	AppStateSharding AppState = "sharding"
)

type UpgradeStrategy string

func (us UpgradeStrategy) Lower() UpgradeStrategy {
	return UpgradeStrategy(strings.ToLower(string(us)))
}

func OneOfUpgradeStrategy(a string) bool {
	us := UpgradeStrategy(strings.ToLower(a))

	return us == UpgradeStrategyLatest ||
		us == UpgradeStrategyRecommended ||
		us == UpgradeStrategyDisabled ||
		us == UpgradeStrategyNever
}

const (
	UpgradeStrategyDisabled    UpgradeStrategy = "disabled"
	UpgradeStrategyNever       UpgradeStrategy = "never"
	UpgradeStrategyRecommended UpgradeStrategy = "recommended"
	UpgradeStrategyLatest      UpgradeStrategy = "latest"
)

const DefaultVersionServiceEndpoint = "https://check.percona.com"

func GetDefaultVersionServiceEndpoint() string {
	if endpoint := os.Getenv("PERCONA_VS_FALLBACK_URI"); len(endpoint) > 0 {
		return endpoint
	}

	return DefaultVersionServiceEndpoint
}

// PerconaServerMongoDBStatus defines the observed state of PerconaServerMongoDB
type PerconaServerMongoDBStatus struct {
	State                AppState                            `json:"state,omitempty"`
	MongoVersion         string                              `json:"mongoVersion,omitempty"`
	MongoImage           string                              `json:"mongoImage,omitempty"`
	Message              string                              `json:"message,omitempty"`
	Conditions           []ClusterCondition                  `json:"conditions,omitempty"`
	Replsets             map[string]ReplsetStatus            `json:"replsets,omitempty"`
	Mongos               *MongosStatus                       `json:"mongos,omitempty"`
	ObservedGeneration   int64                               `json:"observedGeneration,omitempty"`
	BackupVersion        string                              `json:"backupVersion,omitempty"`
	BackupImage          string                              `json:"backupImage,omitempty"`
	BackupConfigHash     string                              `json:"backupConfigHash,omitempty"`
	PMMStatus            AppState                            `json:"pmmStatus,omitempty"`
	PMMVersion           string                              `json:"pmmVersion,omitempty"`
	Host                 string                              `json:"host,omitempty"`
	Size                 int32                               `json:"size"`
	Ready                int32                               `json:"ready"`
	StorageAutoscaling   map[string]StorageAutoscalingStatus `json:"storageAutoscaling,omitempty"`
	VPAStatus            map[string]VPAComponentStatus       `json:"vpaStatus,omitempty"`
	PVCShrink            map[string]PVCShrinkState           `json:"pvcShrink,omitempty"`
	Search               map[string]SearchStatus             `json:"search,omitempty"`
	VaultLastRequestedAt *metav1.Time                        `json:"vaultLastRequestedAt,omitempty"`
}

type ConditionStatus string

const (
	ConditionTrue  ConditionStatus = "True"
	ConditionFalse ConditionStatus = "False"
)

const (
	// ConditionTypePendingSmartUpdate is a condition type set on PSMDBCluster when a smart update is required
	// but has not yet started. For e.g., if a backup/restore is running at the same time as a smart update is triggered.
	ConditionTypePendingSmartUpdate AppState = "pendingSmartUpdate"

	ConditionTypePBMReady AppState = "PBMReady"

	ConditionTypeTLSSecretsReady        AppState = "TLSSecretsReady"
	ConditionTypeImageUpgradeInProgress AppState = "ImageUpgradeInProgress"

	// ConditionTypeVPAReady reports whether the operator is able to read VerticalPodAutoscaler
	// recommendations. It is False when spec.vpa.enabled is set but the VerticalPodAutoscaler
	// CRD is not installed in the cluster, and absent when spec.vpa is disabled.
	ConditionTypeVPAReady AppState = "VPAReady"
)

type ClusterCondition struct {
	Status             ConditionStatus `json:"status"`
	Type               AppState        `json:"type"`
	LastTransitionTime metav1.Time     `json:"lastTransitionTime,omitempty"`
	Reason             string          `json:"reason,omitempty"`
	Message            string          `json:"message,omitempty"`
}

// FindCondition finds the conditionType in conditions.
func (s *PerconaServerMongoDBStatus) FindCondition(conditionType AppState) *ClusterCondition {
	for i, c := range s.Conditions {
		if c.Type == conditionType {
			return &s.Conditions[i]
		}
	}
	return nil
}

func (s *PerconaServerMongoDBStatus) IsStatusConditionTrue(conditionType AppState) bool {
	cond := s.FindCondition(conditionType)
	if cond == nil {
		return false
	}
	return cond.Status == ConditionTrue
}

func (s *PerconaServerMongoDBStatus) AddCondition(c ClusterCondition) {
	existingCondition := s.FindCondition(c.Type)
	if existingCondition == nil {
		if c.LastTransitionTime.IsZero() {
			c.LastTransitionTime = metav1.NewTime(time.Now())
		}
		s.Conditions = append(s.Conditions, c)
		return
	}

	if existingCondition.Status != c.Status {
		existingCondition.Status = c.Status
		if !c.LastTransitionTime.IsZero() {
			existingCondition.LastTransitionTime = c.LastTransitionTime
		} else {
			existingCondition.LastTransitionTime = metav1.NewTime(time.Now())
		}
	}

	if existingCondition.Reason != c.Reason {
		existingCondition.Reason = c.Reason
	}
	if existingCondition.Message != c.Message {
		existingCondition.Message = c.Message
	}
}

type PMMSpec struct {
	Enabled                  bool                    `json:"enabled,omitempty"`
	ServerHost               string                  `json:"serverHost,omitempty"`
	Image                    string                  `json:"image"`
	MongodParams             string                  `json:"mongodParams,omitempty"`
	MongosParams             string                  `json:"mongosParams,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext `json:"containerSecurityContext,omitempty"`

	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// PMM cluster name. If not set Operator uses cr.Name for PMM cluster name.
	CustomClusterName string `json:"customClusterName,omitempty"`

	// AuthenticationMechanism is the SASL mechanism the PMM client uses to
	// authenticate the clusterMonitor user against mongod/mongos.
	// +kubebuilder:validation:Enum=SCRAM-SHA-256;SCRAM-SHA-1
	AuthenticationMechanism string `json:"authenticationMechanism,omitempty"`

	// QuerySource defines the source for Query Analytics (QAN) data collection.
	// Use "profiler" to collect queries via the MongoDB profiler (default),
	// or "mongolog" to collect queries from mongod log files (requires PMM >= 3.3.0
	// and mongod configured to write logs to /data/db/logs/).
	// +kubebuilder:validation:Enum=profiler;mongolog
	// +kubebuilder:default=profiler
	QuerySource string `json:"querySource,omitempty"`

	// LivenessProbe overrides the default liveness probe of the pmm-client
	// container. When not set the Operator uses its built-in liveness probe.
	LivenessProbe *corev1.Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe sets a readiness probe for the pmm-client container.
	// When not set the pmm-client container has no readiness probe.
	ReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`
}

type MultiAZ struct {
	Affinity                      *PodAffinity                      `json:"affinity,omitempty"`
	TopologySpreadConstraints     []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	NodeSelector                  map[string]string                 `json:"nodeSelector,omitempty"`
	Tolerations                   []corev1.Toleration               `json:"tolerations,omitempty"`
	PriorityClassName             string                            `json:"priorityClassName,omitempty"`
	ServiceAccountName            string                            `json:"serviceAccountName,omitempty"`
	Annotations                   map[string]string                 `json:"annotations,omitempty"`
	Labels                        map[string]string                 `json:"labels,omitempty"`
	TerminationGracePeriodSeconds *int64                            `json:"terminationGracePeriodSeconds,omitempty"`
	RuntimeClassName              *string                           `json:"runtimeClassName,omitempty"`
	HookScript                    HookScriptSpec                    `json:"hookScript,omitempty"`

	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	Sidecars       []corev1.Container             `json:"sidecars,omitempty"`
	SidecarVolumes []corev1.Volume                `json:"sidecarVolumes,omitempty"`
	SidecarPVCs    []corev1.PersistentVolumeClaim `json:"sidecarPVCs,omitempty"`
}

func (hs HookScriptSpec) IsEmpty() bool {
	return hs.Script == "" && hs.ConfigMapRef.Name == ""
}

func (m *MultiAZ) WithSidecars(c corev1.Container) (withSidecars []corev1.Container, noSkips bool) {
	withSidecars, noSkips = []corev1.Container{c}, true

	for _, s := range m.Sidecars {
		if s.Name == c.Name {
			noSkips = false
			continue
		}

		withSidecars = append(withSidecars, s)
	}

	return
}

func (m *MultiAZ) WithSidecarVolumes(log logr.Logger, volumes []corev1.Volume) []corev1.Volume {
	names := make(map[string]struct{}, len(volumes))
	for i := range volumes {
		names[volumes[i].Name] = struct{}{}
	}

	rv := make([]corev1.Volume, 0, len(volumes)+len(m.SidecarVolumes))
	rv = append(rv, volumes...)

	for _, v := range m.SidecarVolumes {
		if _, ok := names[v.Name]; ok {
			log.Error(errors.New("Wrong sidecar volume name, it is skipped"), "volumeName", v.Name)
			continue
		}

		rv = append(rv, v)
	}

	return rv
}

func (m *MultiAZ) WithSidecarPVCs(log logr.Logger, pvcs []corev1.PersistentVolumeClaim) []corev1.PersistentVolumeClaim {
	names := make(map[string]struct{}, len(pvcs))
	for i := range pvcs {
		names[pvcs[i].Name] = struct{}{}
	}

	rv := make([]corev1.PersistentVolumeClaim, 0, len(pvcs)+len(m.SidecarPVCs))
	rv = append(rv, pvcs...)

	for _, p := range m.SidecarPVCs {
		if _, ok := names[p.Name]; ok {
			log.Error(errors.New("Wrong sidecar PVC name, it is skipped"), "PVCName", p.Name)
			continue
		}

		rv = append(rv, p)
	}

	return rv
}

type HookScriptSpec struct {
	Script       string             `json:"script,omitempty"`
	ConfigMapRef ConfigMapReference `json:"configMapRef,omitempty"`
}

func (s HookScriptSpec) Specified() bool {
	return s.Script != "" || s.ConfigMapRef.Name != ""
}

// ConfigMapReference references a ConfigMap.
// Usage of corev1.LocalObjectReference is discouraged; prefer this type instead.
type ConfigMapReference struct {
	// Name is the name of the referenced ConfigMap.
	// +optional
	Name string `json:"name,omitempty"`
}

type PodDisruptionBudgetSpec struct {
	MinAvailable   *intstr.IntOrString `json:"minAvailable,omitempty"`
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

type PodAffinity struct {
	TopologyKey *string          `json:"antiAffinityTopologyKey,omitempty"`
	Advanced    *corev1.Affinity `json:"advanced,omitempty"`
}

type ExternalNode struct {
	Host        string `json:"host"`
	Port        int    `json:"port,omitempty"`
	Priority    int    `json:"priority"`
	Votes       int    `json:"votes"`
	ArbiterOnly bool   `json:"arbiterOnly,omitempty"`

	ReplsetOverride `json:",inline"`
}

func (e *ExternalNode) HostPort() string {
	if strings.Contains(e.Host, ":") {
		return e.Host
	}

	return e.Host + ":" + strconv.Itoa(e.Port)
}

type NonVotingSpec struct {
	Enabled                  bool                       `json:"enabled"`
	Size                     int32                      `json:"size"`
	VolumeSpec               *VolumeSpec                `json:"volumeSpec,omitempty"`
	ReadinessProbe           *corev1.Probe              `json:"readinessProbe,omitempty"`
	LivenessProbe            *LivenessProbeExtended     `json:"livenessProbe,omitempty"`
	StartupProbe             *corev1.Probe              `json:"startupProbe,omitempty"`
	PodSecurityContext       *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext    `json:"containerSecurityContext,omitempty"`
	Configuration            MongoConfiguration         `json:"configuration,omitempty"`
	VPA                      *ComponentVPASpec          `json:"vpa,omitempty"`

	// JournalStorage moves the WiredTiger journal to its own PVC at /data/db/journal.
	// Enabling it on running pods needs SmartUpdate and rolls members one at a time; disabling is rejected. Only the size can change later.
	JournalStorage *StorageSpec `json:"journalStorage,omitempty"`

	// LogStorage moves mongod logs to their own PVC at /data/db/logs. Needs the log collector.
	// Toggling it on running pods needs SmartUpdate and recreates the statefulset; data PVCs are kept.
	LogStorage *StorageSpec `json:"logStorage,omitempty"`

	MultiAZ `json:",inline"`

	// Deprecated: setting this does nothing, only preserved for backward compatibility of the API
	PodDisruptionBudget *PodDisruptionBudgetSpec `json:"podDisruptionBudget,omitempty"`
}

func (nv *NonVotingSpec) GetSize() int32 {
	if !nv.Enabled {
		return 0
	}
	return nv.Size
}

type HiddenSpec struct {
	Enabled                  bool                       `json:"enabled"`
	Size                     int32                      `json:"size"`
	VolumeSpec               *VolumeSpec                `json:"volumeSpec,omitempty"`
	ReadinessProbe           *corev1.Probe              `json:"readinessProbe,omitempty"`
	LivenessProbe            *LivenessProbeExtended     `json:"livenessProbe,omitempty"`
	StartupProbe             *corev1.Probe              `json:"startupProbe,omitempty"`
	PodSecurityContext       *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext    `json:"containerSecurityContext,omitempty"`
	Configuration            MongoConfiguration         `json:"configuration,omitempty"`
	VPA                      *ComponentVPASpec          `json:"vpa,omitempty"`

	// JournalStorage moves the WiredTiger journal to its own PVC at /data/db/journal.
	// Enabling it on running pods needs SmartUpdate and rolls members one at a time; disabling is rejected. Only the size can change later.
	JournalStorage *StorageSpec `json:"journalStorage,omitempty"`

	// LogStorage moves mongod logs to their own PVC at /data/db/logs. Needs the log collector.
	// Toggling it on running pods needs SmartUpdate and recreates the statefulset; data PVCs are kept.
	LogStorage *StorageSpec `json:"logStorage,omitempty"`

	MultiAZ `json:",inline"`

	// Deprecated: setting this does nothing, only preserved for backward compatibility of the API
	PodDisruptionBudget *PodDisruptionBudgetSpec `json:"podDisruptionBudget,omitempty"`
}

func (h *HiddenSpec) GetSize() int32 {
	if !h.Enabled {
		return 0
	}
	return h.Size
}

type MongoConfiguration string

func (conf MongoConfiguration) GetOptions(name string) (map[any]any, error) {
	m := make(map[string]any)
	err := yaml.Unmarshal([]byte(conf), m)
	if err != nil {
		return nil, err
	}
	val, ok := m[name]
	if !ok {
		return nil, nil
	}
	options, _ := val.(map[any]any)
	return options, nil
}

func (conf MongoConfiguration) GetTLSMode() (string, error) {
	m, err := conf.GetOptions("net")
	if err != nil || m == nil {
		return "", err
	}

	tls, ok := m["tls"]
	if !ok {
		return "", nil
	}

	tlsMap, ok := tls.(map[any]any)
	if !ok {
		return "", errors.New("tls configuration is invalid")
	}

	tlsMode, ok := tlsMap["mode"]
	if !ok {
		return "", nil
	}

	mode, ok := tlsMode.(string)
	if !ok {
		return "", errors.Errorf("can't cast %s to string", mode)
	}

	return mode, nil
}

// IsEncryptionEnabled returns nil if "enableEncryption" field is not specified or the pointer to the value of this field.
// Nil value means that encryption was not specified and is enabled by default.
func (conf MongoConfiguration) IsEncryptionEnabled() (*bool, error) {
	m, err := conf.GetOptions("security")
	if err != nil || m == nil {
		return nil, err
	}
	enabled, ok := m["enableEncryption"]
	if !ok {
		return nil, nil
	}
	b, ok := enabled.(bool)
	if !ok {
		return nil, errors.New("enableEncryption value is not bool")
	}
	return &b, nil
}

// VaultEnabled returns whether mongo config has vault section under security
func (conf MongoConfiguration) VaultEnabled() bool {
	m, err := conf.GetOptions("security")
	if err != nil || m == nil {
		return false
	}
	_, ok := m["vault"]
	return ok
}

// QuietEnabled returns whether mongo config has `quiet` set to true under `systemLog` section.
// If `quiet` or `systemLog` sections are not present, returns true.
func (conf MongoConfiguration) QuietEnabled() bool {
	defaultValue := true

	m, err := conf.GetOptions("systemLog")
	if err != nil || m == nil {
		return defaultValue
	}
	v, ok := m["quiet"]
	if !ok {
		return defaultValue
	}
	b, ok := v.(bool)
	if !ok {
		return defaultValue
	}

	return b
}

// IsAuthorizationEnabled returns whether mongo config has `authorization` enabled under `security` section.
// https://www.mongodb.com/docs/manual/reference/configuration-options/#mongodb-setting-security.authorization
func (conf MongoConfiguration) IsAuthorizationEnabled() bool {
	m, err := conf.GetOptions("security")
	if err != nil || m == nil {
		return true
	}
	v, ok := m["authorization"]
	if !ok {
		return true
	}

	if str, ok := v.(string); ok {
		return str != "disabled"
	}

	return true
}

// GetPort returns the net.port of the mongo configuration.
// https://www.mongodb.com/docs/manual/reference/configuration-options/#mongodb-setting-net.port
func (conf MongoConfiguration) GetPort() (int32, error) {
	var cfg struct {
		Net struct {
			Port int32 `yaml:"port,omitempty"`
		} `yaml:"net,omitempty"`
	}
	err := yaml.Unmarshal([]byte(conf), &cfg)
	if err != nil {
		return 0, fmt.Errorf("error unmarshalling configuration %v", err)
	}
	return cfg.Net.Port, nil
}

// SetPort to set the mongo port in the MongoConfiguration according to the following documentation:
// https://www.mongodb.com/docs/manual/reference/configuration-options/#mongodb-setting-net.port.
// Caution using this since it overwrites the MongoConfiguration.
func (conf *MongoConfiguration) SetPort(port int32) error {
	if *conf != "" {
		return fmt.Errorf("configuration is not empty; refusing to overwrite")
	}
	var cfg struct {
		Net struct {
			Port int32 `yaml:"port,omitempty"`
		} `yaml:"net,omitempty"`
	}

	err := yaml.Unmarshal([]byte(*conf), &cfg)
	if err != nil {
		return fmt.Errorf("error unmarshalling configuration %v", err)
	}

	cfg.Net.Port = port

	newConfig, _ := yaml.Marshal(cfg)

	*conf = MongoConfiguration(newConfig)

	return nil
}

// setEncryptionDefaults sets encryptionKeyFile to a default value if enableEncryption is specified.
func (conf *MongoConfiguration) setEncryptionDefaults() error {
	m := make(map[string]any)

	err := yaml.Unmarshal([]byte(*conf), m)
	if err != nil {
		return err
	}

	val, ok := m["security"]
	if !ok {
		return nil
	}

	security, ok := val.(map[any]any)
	if !ok {
		return errors.New("security configuration section is invalid")
	}

	if _, ok := security["vault"]; ok {
		return nil
	}

	if _, ok = security["enableEncryption"]; ok {
		security["encryptionKeyFile"] = MongodRESTencryptDir + "/" + EncryptionKeyName
	}

	res, err := yaml.Marshal(m)
	if err != nil {
		return err
	}

	*conf = MongoConfiguration(res)

	return nil
}

func (conf *MongoConfiguration) SetDefaults() error {
	if err := conf.setEncryptionDefaults(); err != nil {
		return errors.Wrap(err, "failed to set encryption defaults")
	}
	return nil
}

type ReplsetOverrides map[string]ReplsetOverride

type ReplsetOverride struct {
	Host     string            `json:"host,omitempty"`
	Horizons map[string]string `json:"horizons,omitempty"`
	Tags     map[string]string `json:"tags,omitempty"`
	Priority *int              `json:"priority,omitempty"`
}

type HorizonsSpec map[string]map[string]string

type PrimaryPreferTagSelectorSpec map[string]string

// ReplsetSpec defines the specification for a MongoDB replica set.
// Any new field added here should also be added to InstanceSpec.
//
// +kubebuilder:validation:XValidation:rule="self.?clusterRole.orValue(\"\") != 'configsvr' || !has(self.instances)",message="configServer cannot have instances[]"
// +kubebuilder:validation:XValidation:rule="has(self.volumeSpec) != has(self.instances)",message="exactly one of volumeSpec or instances[] must be set: volumeSpec is required in legacy mode and must be absent when instances[] is used, where each instance declares its own"
// +kubebuilder:validation:XValidation:rule="has(self.instances) || has(self.size)",message="a replicaset must either declare a size or set named instances"
// +kubebuilder:validation:XValidation:rule="!has(self.instances) || self.?size.orValue(0) == 0",message="size must be absent when instances[] is set: declare instances[].replicas instead"
// +kubebuilder:validation:XValidation:rule="!has(self.instances) || (!self.?arbiter.?enabled.orValue(false) && self.?arbiter.?size.orValue(0) == 0)",message="arbiter must be absent when instances[] is set: declare an instance with rsConfig.arbiterOnly instead"
// +kubebuilder:validation:XValidation:rule="!has(self.instances) || (!self.?nonvoting.?enabled.orValue(false) && self.?nonvoting.?size.orValue(0) == 0)",message="nonvoting must be absent when instances[] is set: declare an instance named nonVoting instead"
// +kubebuilder:validation:XValidation:rule="!has(self.instances) || (!self.?hidden.?enabled.orValue(false) && self.?hidden.?size.orValue(0) == 0)",message="hidden must be absent when instances[] is set: declare an instance named hidden instead"
// +kubebuilder:validation:XValidation:rule="!has(self.instances) || self.?vpa.?objectName.orValue(\"\") == \"\"",message="vpa.objectName must be absent when instances[] is set: every instance inherits vpa and one VPA object targets one StatefulSet; set instances[].vpa.objectName instead"
type ReplsetSpec struct {
	MultiAZ `json:",inline"`

	// The following fields are applicable replicaset-wide.

	Name                     string                       `json:"name,omitempty"`
	ClusterRole              ClusterRole                  `json:"clusterRole,omitempty"`
	Expose                   ExposeTogglable              `json:"expose,omitempty"`
	Horizons                 HorizonsSpec                 `json:"splitHorizons,omitempty"`
	Storage                  *MongodSpecStorage           `json:"storage,omitempty"`
	Configuration            MongoConfiguration           `json:"configuration,omitempty"`
	ExternalNodes            []*ExternalNode              `json:"externalNodes,omitempty"`
	HostAliases              []corev1.HostAlias           `json:"hostAliases,omitempty"`
	ReplsetOverrides         ReplsetOverrides             `json:"replsetOverrides,omitempty"`
	PrimaryPreferTagSelector PrimaryPreferTagSelectorSpec `json:"primaryPreferTagSelector,omitempty"`
	Search                   *SearchReplsetOverride       `json:"search,omitempty"`
	PodDisruptionBudget      *PodDisruptionBudgetSpec     `json:"podDisruptionBudget,omitempty"`

	// The following fields may be overridden per-instance.

	Env                      []corev1.EnvVar            `json:"env,omitempty"`
	EnvFrom                  []corev1.EnvFromSource     `json:"envFrom,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext    `json:"containerSecurityContext,omitempty"`
	PodSecurityContext       *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	ReadinessProbe           *corev1.Probe              `json:"readinessProbe,omitempty"`
	LivenessProbe            *LivenessProbeExtended     `json:"livenessProbe,omitempty"`
	StartupProbe             *corev1.Probe              `json:"startupProbe,omitempty"`
	VolumeSpec               *VolumeSpec                `json:"volumeSpec,omitempty"`
	VPA                      *ComponentVPASpec          `json:"vpa,omitempty"`

	// JournalStorage moves the WiredTiger journal to its own PVC at /data/db/journal.
	// Enabling it on running pods needs SmartUpdate and rolls members one at a time; disabling is rejected. Only the size can change later.
	JournalStorage *StorageSpec `json:"journalStorage,omitempty"`

	// LogStorage moves mongod logs to their own PVC at /data/db/logs. Needs the log collector.
	// Toggling it on running pods needs SmartUpdate and recreates the statefulset; data PVCs are kept.
	LogStorage *StorageSpec `json:"logStorage,omitempty"`

	// The following fields will be deprecated in favor of Instances[].

	// Size of the base mongod instance.
	// Can be omitted when instances are specified.
	// +optional
	Size      *int32        `json:"size,omitempty"`
	Arbiter   Arbiter       `json:"arbiter,omitempty"`
	NonVoting NonVotingSpec `json:"nonvoting,omitempty"`
	Hidden    HiddenSpec    `json:"hidden,omitempty"`

	// Instances declares the replia set's topology as named member groups.
	// Requires crVersion > 1.24.0.
	// Mutually exclusive with size, arbiter, nonvoting and hidden.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	Instances []InstanceSpec `json:"instances,omitempty"`
}

func (r *ReplsetSpec) SearchStorage(cr *PerconaServerMongoDB) *VolumeSpec {
	if r != nil && r.Search != nil && r.Search.Storage != nil {
		return r.Search.Storage
	}
	if cr.Spec.Search != nil {
		return cr.Spec.Search.Storage
	}
	return nil
}

func (r *ReplsetSpec) GetHorizons(withPorts bool) map[string]map[string]string {
	fixDomain := func(domain string) string {
		idx := strings.IndexRune(domain, ':')
		if withPorts && idx == -1 {
			domain = fmt.Sprintf("%s:%d", domain, r.GetPort())
		} else if !withPorts && idx != -1 {
			domain = domain[:idx]
		}
		return domain
	}

	horizons := make(map[string]map[string]string)
	for podName, m := range r.Horizons {
		overrides, ok := r.ReplsetOverrides[podName]
		hasOverrides := ok && len(overrides.Horizons) > 0

		for h, domain := range m {
			if hasOverrides {
				if d, ok := overrides.Horizons[h]; ok {
					domain = d
				}
			}

			if podHorizons, ok := horizons[podName]; !ok || podHorizons == nil {
				horizons[podName] = make(map[string]string)
			}
			horizons[podName][h] = fixDomain(domain)
		}

	}

	for podName, m := range r.ReplsetOverrides {
		for h, domain := range m.Horizons {
			if podHorizons, ok := horizons[podName]; !ok || podHorizons == nil {
				horizons[podName] = make(map[string]string)
			}
			if _, ok := horizons[podName][h]; ok {
				continue
			}

			horizons[podName][h] = fixDomain(domain)
		}
	}

	return horizons
}

func (r *ReplsetSpec) PodName(cr *PerconaServerMongoDB, idx int) string {
	return fmt.Sprintf("%s-%s-%d", cr.Name, r.Name, idx)
}

func (r ReplsetSpec) CustomReplsetName() (string, error) {
	var cfg struct {
		Replication struct {
			ReplSetName string `yaml:"replSetName,omitempty"`
		} `yaml:"replication,omitempty"`
	}

	err := yaml.Unmarshal([]byte(r.Configuration), &cfg)
	if err != nil {
		return cfg.Replication.ReplSetName, errors.Wrap(err, "unmarshal configuration")
	}

	if len(cfg.Replication.ReplSetName) == 0 {
		return cfg.Replication.ReplSetName, errors.New("replSetName is not configured")
	}

	return cfg.Replication.ReplSetName, nil
}

func (ms ReplsetSpec) GetPort() int32 {
	if p, err := ms.Configuration.GetPort(); err == nil && p > 0 {
		return p
	}
	return DefaultMongoPort
}

func (r ReplsetSpec) GetSize() int32 {
	if r.InstanceMode() {
		var size int32 = 0
		for _, ins := range r.Instances {
			size += ins.Replicas
		}
		return size
	}
	return r.GetMongodSize() + r.Arbiter.GetSize() + r.NonVoting.GetSize() + r.Hidden.GetSize()
}

// GetMongodSize returns the member count of the base mongod group, which is
// zero for a replica set that declares no size at all.
func (r ReplsetSpec) GetMongodSize() int32 {
	if r.Size == nil {
		return 0
	}
	return *r.Size
}

// SetMongodSize sets the base mongod group's member count.
func (r *ReplsetSpec) SetMongodSize(size int32) {
	r.Size = &size
}

type LivenessProbeExtended struct {
	corev1.Probe `json:",inline"`
	// Deprecated: Starting from v1.23.0 this option has no effect
	StartupDelaySeconds int `json:"startupDelaySeconds,omitempty"`
}

func (l LivenessProbeExtended) CommandHas(flag string) bool {
	if l.Exec == nil {
		return false
	}

	return slices.Contains(l.Exec.Command, flag)
}

type VolumeSpec struct {
	// EmptyDir represents a temporary directory that shares a pod's lifetime.
	EmptyDir *corev1.EmptyDirVolumeSource `json:"emptyDir,omitempty"`

	// HostPath represents a pre-existing file or directory on the host machine
	// that is directly exposed to the container.
	HostPath *corev1.HostPathVolumeSource `json:"hostPath,omitempty"`

	// PersistentVolumeClaim represents a reference to a PersistentVolumeClaim.
	// It has the highest level of precedence, followed by HostPath and
	// EmptyDir. And represents the PVC specification.
	PersistentVolumeClaim PVCSpec `json:"persistentVolumeClaim,omitempty"`
}

type PVCSpec struct {
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`

	*corev1.PersistentVolumeClaimSpec `json:",inline"`
}

// AutoscalingSpec defines the configuration for automatic storage expansion
type AutoscalingSpec struct {
	// Enabled enables storage autoscaling for all replica sets
	Enabled bool `json:"enabled,omitempty"`

	// TriggerThresholdPercent is the percentage of disk usage that triggers automatic storage expansion
	// +kubebuilder:validation:Minimum=50
	// +kubebuilder:validation:Maximum=95
	// +kubebuilder:default=80
	TriggerThresholdPercent int `json:"triggerThresholdPercent,omitempty"`

	// GrowthStep is the amount to add to storage when the threshold is exceeded (e.g., "2Gi")
	// +kubebuilder:default="2Gi"
	GrowthStep resource.Quantity `json:"growthStep,omitempty"`

	// MaxSize is the maximum size for PVCs (e.g., "100Gi")
	// If set, autoscaling will not increase storage beyond this limit
	MaxSize resource.Quantity `json:"maxSize,omitempty"`
}

// StorageAutoscalingStatus tracks the autoscaling state for a specific PVC
type StorageAutoscalingStatus struct {
	CurrentSize    string      `json:"currentSize,omitempty"`
	LastResizeTime metav1.Time `json:"lastResizeTime,omitempty"`
	ResizeCount    int32       `json:"resizeCount,omitempty"`
	LastError      string      `json:"lastError,omitempty"`
}

// StorageScalingSpec defines the configuration for storage scaling behavior
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.autoscaling.enabled) || !self.autoscaling.enabled || self.enableVolumeScaling",message="autoscaling cannot be enabled when enableVolumeScaling is disabled"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.autoscaling.enabled) || !self.autoscaling.enabled || !has(self.enableExternalAutoscaling) || !self.enableExternalAutoscaling",message="autoscaling cannot be enabled when enableExternalAutoscaling is enabled"
type StorageScalingSpec struct {
	// EnableExternalAutoscaling delegates volume autoscaling to an external system (e.g., Kubernetes VPA)
	// When enabled, the operator skips internal autoscaling and resize operations
	EnableExternalAutoscaling bool `json:"enableExternalAutoscaling,omitempty"`

	// EnableVolumeScaling allows volume expansion operations
	// When disabled, PVC sizes will not be scaled up even if storage changes in the spec
	EnableVolumeScaling bool `json:"enableVolumeScaling,omitempty"`

	// EnableVolumeShrink allows PVC shrink operations by deleting and recreating PVCs
	// Requires initial sync for data recovery; only enable when replica set is healthy
	EnableVolumeShrink bool `json:"enableVolumeShrink,omitempty"`

	// ShrinkOpts configures PVC shrink behavior
	ShrinkOpts *ShrinkOptsSpec `json:"shrinkOpts,omitempty"`

	// Autoscaling configures automatic storage expansion based on disk usage
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`
}

// ShrinkOptsSpec defines options for PVC shrink operations
type ShrinkOptsSpec struct {
	// MaxDiskUsagePercent is the maximum allowed disk usage as a percentage
	// of the target PVC size. Shrink is rejected if any pod exceeds this
	// threshold. Default is 80 (20% headroom).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=99
	MaxDiskUsagePercent *int `json:"maxDiskUsagePercent,omitempty"`
}

type SecretsSpec struct {
	Users       string `json:"users,omitempty"`
	SSL         string `json:"ssl,omitempty"`
	SSLInternal string `json:"sslInternal,omitempty"`
	SSLPBM      string `json:"sslPBM,omitempty"`

	// Use (*SecretsSpec) GetInternalKey() to get InternalKey
	InternalKey string `json:"keyFile,omitempty"`

	EncryptionKey string `json:"encryptionKey,omitempty"`
	Vault         string `json:"vault,omitempty"`
	SSE           string `json:"sse,omitempty"`
	LDAPSecret    string `json:"ldapSecret,omitempty"`
}

type VaultSpec struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="isURL(self)",message="endpointURL must be a valid URL"
	EndpointURL string `json:"endpointURL,omitempty"`
	TLSSecret   string `json:"tlsSecret,omitempty"`
	//+optional
	SyncUsersSpec SyncUsersSpec `json:"syncUsers"`
	//+optional
	ReinitInterval *metav1.Duration `json:"reinitInterval,omitempty"`
	// RequestInterval controls how often the operator queries Vault for the users secret.
	// If unset, Vault is queried on every reconciliation. Set this to reduce the request
	// rate against Vault for clusters that don't need near-instant credential propagation.
	//+optional
	RequestInterval *metav1.Duration `json:"requestInterval,omitempty"`
}

type SyncUsersSpec struct {
	Role        string `json:"role,omitempty"`
	TokenSecret string `json:"tokenSecret,omitempty"`
	// ServiceAccountName is the service account in the cluster's namespace
	// that the operator uses for Vault Kubernetes auth when TokenSecret is
	// empty. The operator requests a short-lived token for it with the
	// audience "vault", so the Vault role must be bound to this service
	// account and have audience=vault. Required when TokenSecret is empty.
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
	MountPath          string `json:"mountPath,omitempty"`
	KeyPath            string `json:"keyPath,omitempty"`
}

func (s *SecretsSpec) GetInternalKey(cr *PerconaServerMongoDB) string {
	if s == nil || s.InternalKey == "" {
		return cr.Name + "-mongodb-keyfile"
	}
	return s.InternalKey
}

func SSLSecretName(cr *PerconaServerMongoDB) string {
	return cr.Spec.Secrets.SSL
}

func SSLInternalSecretName(cr *PerconaServerMongoDB) string {
	return cr.Spec.Secrets.SSLInternal
}

type MongosSpec struct {
	MultiAZ `json:",inline"`

	Port                     int32                      `json:"port,omitempty"`
	HostPort                 int32                      `json:"hostPort,omitempty"`
	SetParameter             *MongosSpecSetParameter    `json:"setParameter,omitempty"`
	Expose                   MongosExpose               `json:"expose,omitempty"`
	Size                     int32                      `json:"size,omitempty"`
	ReadinessProbe           *corev1.Probe              `json:"readinessProbe,omitempty"`
	LivenessProbe            *LivenessProbeExtended     `json:"livenessProbe,omitempty"`
	PodSecurityContext       *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext    `json:"containerSecurityContext,omitempty"`
	Configuration            MongoConfiguration         `json:"configuration,omitempty"`
	Env                      []corev1.EnvVar            `json:"env,omitempty"`
	EnvFrom                  []corev1.EnvFromSource     `json:"envFrom,omitempty"`
	HostAliases              []corev1.HostAlias         `json:"hostAliases,omitempty"`
	VPA                      *ComponentVPASpec          `json:"vpa,omitempty"`
	Logs                     *MongosLogsSpec            `json:"logs,omitempty"`
	PodDisruptionBudget      *PodDisruptionBudgetSpec   `json:"podDisruptionBudget,omitempty"`
}

type MongosLogsSpec struct {
	// PersistentVolumeClaim specifies the PVC for storing Mongos logs.
	//
	// +kubebuilder:validation:XValidation:rule="has(self.resources) && has(self.resources.requests) && 'storage' in self.resources.requests",message="logs.persistentVolumeClaim.resources.requests.storage must be set"
	PersistentVolumeClaim *PVCSpec `json:"persistentVolumeClaim,omitempty"`
}

func (ms *MongosSpec) LogStorage() *PVCSpec {
	if ms == nil || ms.Logs == nil {
		return nil
	}
	return ms.Logs.PersistentVolumeClaim
}

func (ms MongosSpec) GetPort() int32 {
	if p, err := ms.Configuration.GetPort(); err == nil && p > 0 {
		return p
	}

	if ms.Port != 0 {
		return ms.Port
	}

	return DefaultMongoPort
}

type MongosSpecSetParameter struct {
	CursorTimeoutMillis int `json:"cursorTimeoutMillis,omitempty"`
}

type StorageEngine string

var (
	StorageEngineWiredTiger StorageEngine = "wiredTiger"
	StorageEngineInMemory   StorageEngine = "inMemory"
	StorageEngineMMAPv1     StorageEngine = "mmapv1"
)

type MongodSpecStorage struct {
	Engine         StorageEngine         `json:"engine,omitempty"`
	DirectoryPerDB bool                  `json:"directoryPerDB,omitempty"`
	SyncPeriodSecs int                   `json:"syncPeriodSecs,omitempty"`
	InMemory       *MongodSpecInMemory   `json:"inMemory,omitempty"`
	MMAPv1         *MongodSpecMMAPv1     `json:"mmapv1,omitempty"`
	WiredTiger     *MongodSpecWiredTiger `json:"wiredTiger,omitempty"`
}

type MongodSpecMMAPv1 struct {
	NsSize     int  `json:"nsSize,omitempty"`
	Smallfiles bool `json:"smallfiles,omitempty"`
}

type WiredTigerCompressor string

type MongodSpecWiredTigerEngineConfig struct {
	CacheSizeRatio      numstr.NumberString   `json:"cacheSizeRatio,omitempty"`
	DirectoryForIndexes bool                  `json:"directoryForIndexes,omitempty"`
	JournalCompressor   *WiredTigerCompressor `json:"journalCompressor,omitempty"`
}

type MongodSpecWiredTigerCollectionConfig struct {
	BlockCompressor *WiredTigerCompressor `json:"blockCompressor,omitempty"`
}

type MongodSpecWiredTigerIndexConfig struct {
	PrefixCompression bool `json:"prefixCompression,omitempty"`
}

type MongodSpecWiredTiger struct {
	CollectionConfig *MongodSpecWiredTigerCollectionConfig `json:"collectionConfig,omitempty"`
	EngineConfig     *MongodSpecWiredTigerEngineConfig     `json:"engineConfig,omitempty"`
	IndexConfig      *MongodSpecWiredTigerIndexConfig      `json:"indexConfig,omitempty"`
}

type MongodSpecInMemoryEngineConfig struct {
	InMemorySizeRatio numstr.NumberString `json:"inMemorySizeRatio,omitempty"`
}

type MongodSpecInMemory struct {
	EngineConfig *MongodSpecInMemoryEngineConfig `json:"engineConfig,omitempty"`
}

type BackupTaskSpec struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// Deprecated: Use Retention instead. This field will be removed in the future
	Keep int `json:"keep,omitempty"`
	// +optional
	Retention        *BackupTaskSpecRetention `json:"retention,omitempty"`
	Schedule         string                   `json:"schedule,omitempty"`
	StorageName      string                   `json:"storageName,omitempty"`
	CompressionType  compress.CompressionType `json:"compressionType,omitempty"`
	CompressionLevel *int                     `json:"compressionLevel,omitempty"`

	// VolumeSnapshotClass is the name of the VolumeSnapshotClass to use for snapshot based backups.
	// This may be specified only when type is `external`.
	// +kubebuilder:validation:Optional
	VolumeSnapshotClass *string `json:"volumeSnapshotClass,omitempty"`

	// +kubebuilder:validation:Enum={logical,physical,incremental,incremental-base,external}
	Type defs.BackupType `json:"type,omitempty"`
}

func (task *BackupTaskSpec) GetRetention(cr *PerconaServerMongoDB) BackupTaskSpecRetention {
	if task.Retention != nil && cr.CompareVersion("1.21.0") >= 0 {
		return *task.Retention
	}
	return BackupTaskSpecRetention{
		Type:              BackupTaskSpecRetentionTypeCount,
		Count:             task.Keep,
		DeleteFromStorage: true,
	}
}

type BackupTaskSpecRetentionType string

const (
	BackupTaskSpecRetentionTypeCount = "count"
)

type BackupTaskSpecRetention struct {
	// +kubebuilder:validation:Minimum=0
	Count int `json:"count,omitempty"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum={count}
	Type string `json:"type,omitempty"`

	// +kubebuilder:validation:Required
	// +kubebuilder:default=true
	DeleteFromStorage bool `json:"deleteFromStorage,omitempty"`
}

func (task *BackupTaskSpec) JobName(cr *PerconaServerMongoDB) string {
	return fmt.Sprintf("%s-backup-%s-%s", cr.Name, task.Name, cr.Namespace)
}

type S3ServiceSideEncryption struct {
	// Used to specify the SSE algorithm used when keys are managed by the server
	SSEAlgorithm string `json:"sseAlgorithm,omitempty"`
	KMSKeyID     string `json:"kmsKeyID,omitempty"`

	// Used to specify SSE-C style encryption. For Amazon S3 SSECustomerAlgorithm must be 'AES256'
	// see https://docs.aws.amazon.com/AmazonS3/latest/userguide/ServerSideEncryptionCustomerKeys.html
	SSECustomerAlgorithm string `json:"sseCustomerAlgorithm,omitempty"`

	// If SSECustomerAlgorithm is set, this must be a base64 encoded key compatible with the algorithm
	// specified in the SseCustomerAlgorithm field.
	SSECustomerKey string `json:"sseCustomerKey,omitempty"`
}

type S3Retryer struct {
	NumMaxRetries int             `json:"numMaxRetries,omitempty"`
	MinRetryDelay metav1.Duration `json:"minRetryDelay,omitempty"`
	MaxRetryDelay metav1.Duration `json:"maxRetryDelay,omitempty"`
}

type BackupStorageS3Spec struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix,omitempty"`
	Region string `json:"region,omitempty"`
	// +kubebuilder:validation:MaxLength=2048
	EndpointURL           string                  `json:"endpointUrl,omitempty"`
	CredentialsSecret     string                  `json:"credentialsSecret,omitempty"`
	UploadPartSize        int                     `json:"uploadPartSize,omitempty"`
	MaxUploadParts        int32                   `json:"maxUploadParts,omitempty"`
	StorageClass          string                  `json:"storageClass,omitempty"`
	InsecureSkipTLSVerify bool                    `json:"insecureSkipTLSVerify,omitempty"`
	ForcePathStyle        *bool                   `json:"forcePathStyle,omitempty"`
	DebugLogLevels        string                  `json:"debugLogLevels,omitempty"`
	Retryer               *S3Retryer              `json:"retryer,omitempty"`
	ServerSideEncryption  S3ServiceSideEncryption `json:"serverSideEncryption,omitempty"`
}

type BackupStorageMinioSpec struct {
	Bucket                string                    `json:"bucket,omitempty"`
	Prefix                string                    `json:"prefix,omitempty"`
	Region                string                    `json:"region,omitempty"`
	EndpointURL           string                    `json:"endpointUrl,omitempty"`
	CredentialsSecret     string                    `json:"credentialsSecret,omitempty"`
	PartSize              int64                     `json:"partSize,omitempty"`
	InsecureSkipTLSVerify bool                      `json:"insecureSkipTLSVerify,omitempty"`
	CABundle              *corev1.SecretKeySelector `json:"caBundle,omitempty"`
	ForcePathStyle        *bool                     `json:"forcePathStyle,omitempty"`
	DebugTrace            bool                      `json:"debugTrace,omitempty"`
	Retryer               *MinioRetryer             `json:"retryer,omitempty"`
	Secure                bool                      `json:"secure,omitempty"`
}

func (spec BackupStorageMinioSpec) Validate() error {
	if spec.EndpointURL == "" {
		return errors.New("endpointURL is required")
	}
	if spec.Bucket == "" {
		return errors.New("bucket is required")
	}
	if spec.CredentialsSecret == "" {
		return errors.New("credentialsSecret is required")
	}
	return nil
}

type MinioRetryer struct {
	// NumMaxRetries is the number of max retries that will be performed.
	NumMaxRetries int `json:"numMaxRetries"`
}

type GCSRetryer struct {
	BackoffInitial    time.Duration `json:"backoffInitial"`
	BackoffMax        time.Duration `json:"backoffMax"`
	BackoffMultiplier float64       `json:"backoffMultiplier"`
}

type OSSRetryer struct {
	MaxAttempts int             `json:"maxAttempts"`
	MaxBackoff  metav1.Duration `json:"maxBackoff"`
	BaseDelay   metav1.Duration `json:"baseDelay"`
}

type BackupStorageGCSSpec struct {
	Bucket            string      `json:"bucket"`
	Prefix            string      `json:"prefix,omitempty"`
	CredentialsSecret string      `json:"credentialsSecret,omitempty"`
	ChunkSize         int         `json:"chunkSize,omitempty"`
	Retryer           *GCSRetryer `json:"retryer,omitempty"`
}

type BackupStorageAzureSpec struct {
	Container         string `json:"container,omitempty"`
	Prefix            string `json:"prefix,omitempty"`
	CredentialsSecret string `json:"credentialsSecret"`
	EndpointURL       string `json:"endpointUrl,omitempty"`
}

type BackupStorageOSSSpec struct {
	Bucket               string                  `json:"bucket,omitempty"`
	Prefix               string                  `json:"prefix,omitempty"`
	CredentialsSecret    string                  `json:"credentialsSecret"`
	EndpointURL          string                  `json:"endpointUrl,omitempty"`
	Region               string                  `json:"region,omitempty"`
	ConnectTimeout       metav1.Duration         `json:"connectTimeout,omitempty"`
	UploadPartSize       int64                   `json:"uploadPartSize,omitempty"`
	MaxUploadParts       int32                   `json:"maxUploadParts,omitempty"`
	Retryer              *OSSRetryer             `json:"retryer,omitempty"`
	ServerSideEncryption OSSServerSideEncryption `json:"serverSideEncryption,omitempty"`
}

type OSSServerSideEncryption struct {
	SecretName          string `json:"secretName,omitempty"`
	EncryptionMethod    string `json:"encryptionMethod,omitempty"`
	EncryptionAlgorithm string `json:"encryptionAlgorithm,omitempty"`
	EncryptionKeyID     string `json:"encryptionKeyId,omitempty"`
}

type BackupStorageFilesystemSpec struct {
	Path string `json:"path"`
}

type OCIAuthType string

const (
	AuthTypeUserPrincipal       OCIAuthType = "userPrincipal"
	AuthTypeInstancePrincipal   OCIAuthType = "instancePrincipal"
	AuthTypeOkeWorkloadIdentity OCIAuthType = "okeWorkloadIdentity"
)

// +kubebuilder:validation:XValidation:rule="!has(self.type) || self.type != 'userPrincipal' || has(self.secretName)",message="secretName must be set when credentials type is userPrincipal"
type OCICredentialsSpec struct {
	Type OCIAuthType `json:"type,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName,omitempty"`
}

type OCIRetryerSpec struct {
	// MaxAttempts is the total number of attempts, including the first call.
	// 0 means use the PBM default; 1 disables retries. Unlimited retries are not supported.
	MaxAttempts int `json:"maxAttempts"`
	// MaxBackoff caps the exponential retry backoff. 0 means use the PBM default.
	MaxBackoff time.Duration `json:"maxBackoff"`
}

type OCIServerSideEncryptionSpec struct {
	KmsKeyID   string `json:"kmsKeyID,omitempty"`
	SecretName string `json:"secretName,omitempty"`
}

type BackupStorageOCISpec struct {
	Region      string             `json:"region"`
	Namespace   string             `json:"namespace"`
	Bucket      string             `json:"bucket"`
	Prefix      string             `json:"prefix,omitempty"`
	Credentials OCICredentialsSpec `json:"credentials"`
	Retryer     *OCIRetryerSpec    `json:"retryer,omitempty"`

	ServerSideEncryption OCIServerSideEncryptionSpec `json:"serverSideEncryption,omitempty"`

	UploadPartSize int64    `json:"uploadPartSize,omitempty"`
	MaxObjSizeGB   *float64 `json:"maxObjSizeGB,omitempty"`

	// Increasing upload concurrency is not recommended by the OCI SDK because it can cause
	// 409 responses or client timeouts.
	UploadConcurrency int `json:"uploadConcurrency,omitempty"`
}

type BackupStorageType string

const (
	BackupStorageFilesystem BackupStorageType = "filesystem"
	BackupStorageS3         BackupStorageType = "s3"
	BackupStorageGCS        BackupStorageType = "gcs"
	BackupStorageAzure      BackupStorageType = "azure"
	BackupStorageMinio      BackupStorageType = "minio"
	BackupStorageOSS        BackupStorageType = "oss"
	BackupStorageOCI        BackupStorageType = "oci"
)

// +kubebuilder:validation:XValidation:rule="self.type != 's3' || !has(self.s3) || !has(self.s3.endpointUrl) || !self.s3.endpointUrl.contains('storage.googleapis.com')",message="S3 compatibility for Google Cloud Storage is not supported, use type 'gcs' instead"
type BackupStorageSpec struct {
	Type BackupStorageType   `json:"type"`
	Main bool                `json:"main,omitempty"`
	S3   BackupStorageS3Spec `json:"s3,omitempty"`
	// Not all S3-compatible storage services support Signature Version 4 (SigV4) used in AWS SDK v2,
	// which may result in compatibility and connectivity issues.
	// PBM (v2.12.0+) allows setting a `minio` backup storage type which uses the MinIo Go client.
	Minio      BackupStorageMinioSpec      `json:"minio,omitempty"`
	GCS        BackupStorageGCSSpec        `json:"gcs,omitempty"`
	Azure      BackupStorageAzureSpec      `json:"azure,omitempty"`
	OSS        BackupStorageOSSSpec        `json:"oss,omitempty"`
	Filesystem BackupStorageFilesystemSpec `json:"filesystem,omitempty"`
	OCI        BackupStorageOCISpec        `json:"oci,omitempty"`
}

type PITRSpec struct {
	Enabled          bool                     `json:"enabled,omitempty"`
	OplogSpanMin     numstr.NumberString      `json:"oplogSpanMin,omitempty"`
	OplogOnly        bool                     `json:"oplogOnly,omitempty"`
	CompressionType  compress.CompressionType `json:"compressionType,omitempty"`
	CompressionLevel *int                     `json:"compressionLevel,omitempty"`
}

type BackupTimeouts struct {
	Starting *uint32 `json:"startingStatus,omitempty"`
}

type BackupOptions struct {
	OplogSpanMin           float64            `json:"oplogSpanMin"`
	NumParallelCollections int                `json:"numParallelCollections,omitempty"`
	Priority               map[string]float64 `json:"priority,omitempty"`
	Timeouts               *BackupTimeouts    `json:"timeouts,omitempty"`
}

type RestoreOptions struct {
	BatchSize              int               `json:"batchSize,omitempty"`
	NumInsertionWorkers    int               `json:"numInsertionWorkers,omitempty"`
	NumDownloadWorkers     int               `json:"numDownloadWorkers,omitempty"`
	NumParallelCollections int               `json:"numParallelCollections,omitempty"`
	MaxDownloadBufferMb    int               `json:"maxDownloadBufferMb,omitempty"`
	DownloadChunkMb        int               `json:"downloadChunkMb,omitempty"`
	MongodLocation         string            `json:"mongodLocation,omitempty"`
	MongodLocationMap      map[string]string `json:"mongodLocationMap,omitempty"`
}

type BackupConfig struct {
	BackupOptions  *BackupOptions  `json:"backupOptions,omitempty"`
	RestoreOptions *RestoreOptions `json:"restoreOptions,omitempty"`
}

type BackupSpec struct {
	Enabled     bool              `json:"enabled"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	// +kubebuilder:validation:MaxProperties=64
	Storages                 map[string]BackupStorageSpec `json:"storages,omitempty"`
	Image                    string                       `json:"image"`
	Tasks                    []BackupTaskSpec             `json:"tasks,omitempty"`
	ServiceAccountName       string                       `json:"serviceAccountName,omitempty"`
	PodSecurityContext       *corev1.PodSecurityContext   `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext      `json:"containerSecurityContext,omitempty"`
	Resources                corev1.ResourceRequirements  `json:"resources,omitempty"`
	RuntimeClassName         *string                      `json:"runtimeClassName,omitempty"`
	PITR                     PITRSpec                     `json:"pitr,omitempty"`
	Configuration            BackupConfig                 `json:"configuration,omitempty"`
	VolumeMounts             []corev1.VolumeMount         `json:"volumeMounts,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=120
	StartingDeadlineSeconds *int64         `json:"startingDeadlineSeconds,omitempty"`
	HookScript              HookScriptSpec `json:"hookScript,omitempty"`

	// LivenessProbe overrides the default liveness probe of the backup-agent
	// container. When not set the backup-agent container has no liveness probe.
	LivenessProbe *corev1.Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe sets a readiness probe for the backup-agent container.
	// When not set the backup-agent container has no readiness probe.
	ReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`
}

func (b BackupSpec) IsPITREnabled() bool {
	if !b.Enabled {
		return false
	}
	if len(b.Storages) != 1 {
		return false
	}
	return b.PITR.Enabled
}

var ErrNoMainStorage = errors.New("main storage not found")

func (b BackupSpec) MainStorage() (string, BackupStorageSpec, error) {
	if len(b.Storages) == 1 {
		for name, stg := range b.Storages {
			return name, stg, nil
		}
	}

	for name, stg := range b.Storages {
		if !stg.Main {
			continue
		}

		return name, stg, nil
	}

	return "", BackupStorageSpec{}, ErrNoMainStorage
}

type Arbiter struct {
	MultiAZ `json:",inline"`

	Enabled bool  `json:"enabled"`
	Size    int32 `json:"size"`

	// Deprecated: setting this does nothing, only preserved for backward compatibility of the API
	PodDisruptionBudget *PodDisruptionBudgetSpec `json:"podDisruptionBudget,omitempty"`
}

func (a *Arbiter) GetSize() int32 {
	if !a.Enabled {
		return 0
	}
	return a.Size
}

type MongosExpose struct {
	ServicePerPod bool  `json:"servicePerPod,omitempty"`
	NodePort      int32 `json:"nodePort,omitempty"`

	Expose `json:",inline"`
}

type ExposeTogglable struct {
	Enabled bool `json:"enabled"`

	Expose `json:",inline"`
}

type Expose struct {
	ExposeType           corev1.ServiceType `json:"type,omitempty"`
	DeprecatedExposeType corev1.ServiceType `json:"exposeType,omitempty"`

	LoadBalancerSourceRanges []string `json:"loadBalancerSourceRanges,omitempty"`

	// LoadBalancerClass is the class of the load balancer implementation the Service belongs to.
	// This field can only be set when the Service type is 'LoadBalancer'.
	// This field can only be set when creating or updating a Service to type 'LoadBalancer'.
	// Once set, it can not be changed.
	LoadBalancerClass *string `json:"loadBalancerClass,omitempty"`

	ServiceAnnotations           map[string]string `json:"annotations,omitempty"`
	DeprecatedServiceAnnotations map[string]string `json:"serviceAnnotations,omitempty"`

	ServiceLabels           map[string]string `json:"labels,omitempty"`
	DeprecatedServiceLabels map[string]string `json:"serviceLabels,omitempty"`

	InternalTrafficPolicy *corev1.ServiceInternalTrafficPolicy `json:"internalTrafficPolicy,omitempty"`
	ExternalTrafficPolicy corev1.ServiceExternalTrafficPolicy  `json:"externalTrafficPolicy,omitempty"`

	ExternalDNS *ExternalDNSConfig `json:"externalDNS,omitempty"`
}

type ExternalDNSConfig struct {
	Prefix string `json:"prefix,omitempty"`
	// +kubebuilder:validation:Required
	Domain string `json:"domain"`
	// +kubebuilder:validation:Minimum=0
	TTL int `json:"ttl,omitempty"`
}

func (e *Expose) SaveOldMeta() bool {
	return len(e.ServiceAnnotations) == 0 && len(e.ServiceLabels) == 0
}

// ServerVersion represents info about k8s / openshift server version
type ServerVersion struct {
	Platform version.Platform
	Info     k8sversion.Info
}

// OwnerRef returns OwnerReference to object
func (cr *PerconaServerMongoDB) OwnerRef(scheme *runtime.Scheme) (metav1.OwnerReference, error) {
	gvk, err := apiutil.GVKForObject(cr, scheme)
	if err != nil {
		return metav1.OwnerReference{}, err
	}

	trueVar := true

	return metav1.OwnerReference{
		APIVersion: gvk.GroupVersion().String(),
		Kind:       gvk.Kind,
		Name:       cr.GetName(),
		UID:        cr.GetUID(),
		Controller: &trueVar,
	}, nil
}

func (cr *PerconaServerMongoDB) Version() *v.Version {
	return v.Must(v.NewVersion(cr.Spec.CRVersion))
}

func (cr *PerconaServerMongoDB) CompareVersion(version string) int {
	// using Must because "version" must be right format
	return cr.Version().Compare(v.Must(v.NewVersion(version)))
}

func (cr *PerconaServerMongoDB) CompareMongoDBVersion(version string) (int, error) {
	mongoVer, err := v.NewVersion(cr.Status.MongoVersion)
	if err != nil {
		return 0, errors.Wrap(err, "parse status.mongoVersion")
	}

	compare, err := v.NewVersion(version)
	if err != nil {
		return 0, errors.Wrap(err, "parse version")
	}

	return mongoVer.Compare(compare), nil
}

func (cr *PerconaServerMongoDB) ComparePBMAgentVersion(version string) (int, error) {
	existing, err := v.NewVersion(cr.Status.BackupVersion)
	if err != nil {
		return 0, errors.Wrap(err, "parse status.backupVersion")
	}

	expected, err := v.NewVersion(version)
	if err != nil {
		return 0, errors.Wrap(err, "parse version")
	}

	return existing.Compare(expected), nil
}

const (
	internalPrefix = "internal-"
	userPostfix    = "-users"
)

const (
	PMMServerToken = "PMM_SERVER_TOKEN"
)

const (
	EnvMongoDBDatabaseAdminUser      = "MONGODB_DATABASE_ADMIN_USER"
	EnvMongoDBDatabaseAdminPassword  = "MONGODB_DATABASE_ADMIN_PASSWORD"
	EnvMongoDBClusterAdminUser       = "MONGODB_CLUSTER_ADMIN_USER"
	EnvMongoDBClusterAdminPassword   = "MONGODB_CLUSTER_ADMIN_PASSWORD"
	EnvMongoDBUserAdminUser          = "MONGODB_USER_ADMIN_USER"
	EnvMongoDBUserAdminPassword      = "MONGODB_USER_ADMIN_PASSWORD"
	EnvMongoDBBackupUser             = "MONGODB_BACKUP_USER"
	EnvMongoDBBackupPassword         = "MONGODB_BACKUP_PASSWORD"
	EnvMongoDBClusterMonitorUser     = "MONGODB_CLUSTER_MONITOR_USER"
	EnvMongoDBClusterMonitorPassword = "MONGODB_CLUSTER_MONITOR_PASSWORD"
	EnvPMMServerToken                = PMMServerToken
	EnvMongoDBSearchUser             = "MONGODB_SEARCH_USER"
	EnvMongoDBSearchPassword         = "MONGODB_SEARCH_PASSWORD"
)

type SystemUserRole string

const (
	// RoleDatabaseAdmin is general-purpose superuser account for cluster administration.
	// This user is not used by the operator; it is intended for end-user access and management tasks.
	RoleDatabaseAdmin SystemUserRole = "databaseAdmin"
	// RoleClusterAdmin is used by the operator to perform cluster management operations
	// such as adding/removing replica set members and managing sharded cluster topology.
	RoleClusterAdmin SystemUserRole = "clusterAdmin"
	// RoleUserAdmin is used by the operator to manage MongoDB users and their permissions.
	RoleUserAdmin SystemUserRole = "userAdmin"
	// RoleClusterMonitor is used for monitoring purposes, including PMM (Percona Monitoring and Management).
	RoleClusterMonitor SystemUserRole = "clusterMonitor"
	// RoleBackup is used by the operator for backup and restore operations via PBM (Percona Backup for MongoDB).
	RoleBackup SystemUserRole = "backup"
	// RoleSearch is the user mongot authenticates as.
	RoleSearch SystemUserRole = "searchCoordinator"
)

func (role SystemUserRole) EnvKeyUsername() string {
	switch role {
	case RoleDatabaseAdmin:
		return EnvMongoDBDatabaseAdminUser
	case RoleClusterAdmin:
		return EnvMongoDBClusterAdminUser
	case RoleUserAdmin:
		return EnvMongoDBUserAdminUser
	case RoleClusterMonitor:
		return EnvMongoDBClusterMonitorUser
	case RoleBackup:
		return EnvMongoDBBackupUser
	case RoleSearch:
		return EnvMongoDBSearchUser
	}
	return ""
}

func (role SystemUserRole) EnvKeyPassword() string {
	switch role {
	case RoleDatabaseAdmin:
		return EnvMongoDBDatabaseAdminPassword
	case RoleClusterAdmin:
		return EnvMongoDBClusterAdminPassword
	case RoleUserAdmin:
		return EnvMongoDBUserAdminPassword
	case RoleClusterMonitor:
		return EnvMongoDBClusterMonitorPassword
	case RoleBackup:
		return EnvMongoDBBackupPassword
	case RoleSearch:
		return EnvMongoDBSearchPassword
	}
	return ""
}

func InternalUserSecretName(cr *PerconaServerMongoDB) string {
	return internalPrefix + cr.Name + userPostfix
}

func UserSecretName(cr *PerconaServerMongoDB) string {
	name := cr.Spec.Secrets.Users
	if cr.CompareVersion("1.5.0") >= 0 {
		name = InternalUserSecretName(cr)
	}

	return name
}

func (cr *PerconaServerMongoDB) NamespacedName() types.NamespacedName {
	return types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}
}

func (cr *PerconaServerMongoDB) GetReplsets() []*ReplsetSpec {
	replsets := make([]*ReplsetSpec, 0)
	replsets = append(replsets, cr.Spec.Replsets...)
	if cr.Spec.Sharding.Enabled {
		replsets = append(replsets, cr.Spec.Sharding.ConfigsvrReplSet)
	}
	return replsets
}

func (cr *PerconaServerMongoDB) CanBackup(ctx context.Context) error {
	log := logf.FromContext(ctx).V(1).WithValues("cluster", cr.Name, "namespace", cr.Namespace)
	log.Info("checking if backup is allowed")

	if cr.Status.State == AppStateReady {
		return nil
	}

	if cr.Status.State == AppStateInit && cr.Status.IsStatusConditionTrue(ConditionTypePendingSmartUpdate) {
		return nil
	}

	if cr.CompareVersion("1.15.0") <= 0 && !cr.Spec.UnsafeConf {
		return errors.Errorf("allowUnsafeConfigurations must be true to run backup on cluster with status %s", cr.Status.State)
	}

	if cr.CompareVersion("1.16.0") >= 0 && !cr.Spec.Unsafe.BackupIfUnhealthy {
		return errors.Errorf("spec.unsafeFlags.backupIfUnhealthy must be true to run backup on cluster with status %s", cr.Status.State)
	}

	for rsName, rs := range cr.Status.Replsets {
		if rs.Ready < int32(1) {
			return errors.New(rsName + " has no ready nodes")
		}
	}

	return nil
}

func (cr *PerconaServerMongoDB) CanRestore(ctx context.Context, restore *PerconaServerMongoDBRestore) error {
	log := logf.FromContext(ctx).V(1).WithValues("cluster", cr.Name, "namespace", cr.Namespace)
	log.Info("checking if restore is allowed")

	if cr.Spec.Unmanaged {
		return errors.New("can't run restore in an unmanaged cluster")
	}

	if cr.Spec.Sharding.Enabled && restore.IsCloningNamespace() {
		return errors.New("namespace cloning is not supported in sharded clusters")
	}

	return nil
}

func (s *PerconaServerMongoDBStatus) RemoveCondition(conditionType AppState) {
	for i, c := range s.Conditions {
		if c.Type == conditionType {
			s.Conditions = append(s.Conditions[:i], s.Conditions[i+1:]...)
			return
		}
	}
}

// GetExternalNodes returns all external nodes for all replsets
func (cr *PerconaServerMongoDB) GetExternalNodes() []*ExternalNode {
	extNodes := make([]*ExternalNode, 0)

	for _, replset := range cr.Spec.Replsets {
		extNodes = append(extNodes, replset.ExternalNodes...)
	}

	return extNodes
}

func (cr *PerconaServerMongoDB) MCSEnabled() bool {
	return mcs.IsAvailable() && cr.Spec.MultiCluster.Enabled
}

func (cr *PerconaServerMongoDB) TLSEnabled() bool {
	if cr.Spec.TLS != nil {
		switch cr.Spec.TLS.Mode {
		case TLSModeDisabled:
			return false
		case TLSModeAllow, TLSModePrefer, TLSModeRequire:
			return true
		}
	}

	return true
}

func (cr *PerconaServerMongoDB) UnsafeTLSDisabled() bool {
	return (cr.CompareVersion("1.16.0") >= 0 && cr.Spec.Unsafe.TLS) || (cr.CompareVersion("1.16.0") < 0 && cr.Spec.UnsafeConf)
}

// KeyFileAuthEnabled reports whether MongoDB should use keyFile internal
// cluster authentication (--clusterAuthMode=keyFile).
//
// keyFile auth is required when:
//   - spec.secrets.keyFile is explicitly set (operator-managed override)
//   - tls.mode is "allowTLS" – connections may be plain, x509 is unreliable
//   - TLS is disabled (mode: disabled + unsafe.tls: true)
//
// For the default "preferTLS" and for "requireTLS", MongoDB uses
// --clusterAuthMode=x509 and no keyfile is needed.

func (cr *PerconaServerMongoDB) KeyFileAuthEnabled() bool {
	if cr.CompareVersion("1.23.0") < 0 {
		return true
	}
	if cr.Spec.Secrets.InternalKey != "" {
		return true
	}
	if cr.TLSEnabled() {
		return cr.Spec.TLS == nil || cr.Spec.TLS.Mode == TLSModeAllow
	}
	return cr.UnsafeTLSDisabled()
}

const (
	AnnotationResyncPBM                = "percona.com/resync-pbm"
	AnnotationResyncInProgress         = "percona.com/resync-in-progress"
	AnnotationPVCResizeInProgress      = "percona.com/pvc-resize-in-progress"
	AnnotationPVCResizeClaim           = "percona.com/pvc-resize-claim"
	annotationPreservedRestartedAtBase = "percona.com/preserved-restarted-at"
)

func AnnotationPreservedRestartedAt(stsName string) string {
	return annotationPreservedRestartedAtBase + "." + stsName
}

type PVCShrinkState struct {
	TargetSize    string   `json:"targetSize"`
	StartedAt     string   `json:"startedAt"`
	Phase         string   `json:"phase"`
	ProcessedPods []string `json:"processedPods"`
	PrimaryPod    string   `json:"primaryPod"`
	WaitingFor    string   `json:"waitingFor,omitempty"`
}

func (cr *PerconaServerMongoDB) IsPVCShrinkInProgress() bool {
	return len(cr.Status.PVCShrink) > 0
}

func (cr *PerconaServerMongoDB) GetPVCShrinkState(stsName string) (PVCShrinkState, bool) {
	if cr.Status.PVCShrink == nil {
		return PVCShrinkState{}, false
	}
	state, ok := cr.Status.PVCShrink[stsName]
	return state, ok
}

func (cr *PerconaServerMongoDB) SetPVCShrinkState(stsName string, state PVCShrinkState) {
	if cr.Status.PVCShrink == nil {
		cr.Status.PVCShrink = make(map[string]PVCShrinkState)
	}
	cr.Status.PVCShrink[stsName] = state
}

func (cr *PerconaServerMongoDB) ClearPVCShrinkState(stsName string) {
	delete(cr.Status.PVCShrink, stsName)
}

func (cr *PerconaServerMongoDB) PBMResyncNeeded() bool {
	v, ok := cr.Annotations[AnnotationResyncPBM]
	return ok && v != ""
}

func (cr *PerconaServerMongoDB) PBMResyncInProgress() bool {
	v, ok := cr.Annotations[AnnotationResyncInProgress]
	return ok && v != ""
}

// SearchSpec is the cluster-wide configuration for MongoDB Vector Search
// (mongot). It applies to every replset/shard that holds data; per-shard
// differences are expressed through ReplsetSpec.Search.
type SearchSpec struct {
	// Enabled is the cluster-wide on/off switch. When true, the operator
	// deploys one mongot StatefulSet per replset (non-sharded) or per
	// shard (sharded), wires mongod and mongos to it, and provisions the
	// searchCoordinator user.
	Enabled bool `json:"enabled,omitempty"`

	// Image is the Percona mongot container image. Required when Enabled
	// is true. Applies to every mongot pod in the cluster.
	Image string `json:"image,omitempty"`

	// ImagePullPolicy is the pull policy for the mongot image. Applies
	// to every mongot pod in the cluster.
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// Configuration is raw mongot YAML merged on top of the
	// operator-generated mongot.conf. Applies to every mongot pod in
	// the cluster.
	Configuration string `json:"configuration,omitempty"`

	// Size is the cluster-wide default number of mongot pods per
	// replset/shard. v1 only supports size: 1. Per-replset overrides
	// are accepted (for forward compatibility) but every effective
	// value must equal 1.
	// +kubebuilder:default:=1
	Size int32 `json:"size,omitempty"`

	// Storage is the cluster-wide default PVC spec for mongot data.
	// Per-replset override is allowed.
	Storage *VolumeSpec `json:"storage,omitempty"`

	// Resources is the cluster-wide default CPU/memory request and
	// limits for mongot. Per-replset override is allowed.
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// JVMFlags is the cluster-wide default extra JVM flags for mongot.
	// The operator sets the JVM max heap to 50% of the effective
	// resources.memory if no -Xmx flag is set here. Per-replset
	// override is allowed.
	JVMFlags []string `json:"jvmFlags,omitempty"`

	// Affinity is the cluster-wide default pod affinity. Per-replset
	// override replaces the cluster-wide value for that shard's mongot.
	Affinity *PodAffinity `json:"affinity,omitempty"`

	// NodeSelector is the cluster-wide default. Per-replset override
	// replaces (does not merge with) the cluster-wide value.
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations is the cluster-wide default. Per-replset override
	// replaces the cluster-wide value.
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Annotations is the cluster-wide default. Per-replset override
	// replaces the cluster-wide value.
	Annotations map[string]string `json:"annotations,omitempty"`

	// Labels is the cluster-wide default. Per-replset override replaces
	// the cluster-wide value.
	Labels map[string]string `json:"labels,omitempty"`

	// ContainerSecurityContext is the cluster-wide default. Per-replset
	// override replaces the cluster-wide value.
	ContainerSecurityContext *corev1.SecurityContext `json:"containerSecurityContext,omitempty"`

	// PodSecurityContext is the cluster-wide default. Per-replset
	// override replaces the cluster-wide value.
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`

	// LivenessProbe overrides the mongot container liveness probe. Timing
	// fields (initialDelaySeconds, periodSeconds, timeoutSeconds,
	// successThreshold, failureThreshold) are applied as set. When no
	// probe handler (httpGet/exec/tcpSocket/grpc) is specified, the
	// operator keeps its default HTTP /health check. Applies to every
	// mongot pod in the cluster.
	LivenessProbe *corev1.Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe overrides the mongot container readiness probe. It
	// behaves like LivenessProbe: timing fields are applied as set, and
	// the operator's default HTTP /health check is kept when no handler
	// is specified. Applies to every mongot pod in the cluster.
	ReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`
}

// SearchReplsetOverride is an optional per-replset override for the
// cluster-wide SearchSpec. Each non-nil field fully replaces the
// matching cluster-wide value for that replset/shard's mongot
// StatefulSet — there is no merge. Fields not listed here (Enabled,
// Image, ImagePullPolicy, TLS, LogLevel, Configuration) are
// cluster-only and may not be set per replset.
type SearchReplsetOverride struct {
	Size                     *int32                       `json:"size,omitempty"`
	Storage                  *VolumeSpec                  `json:"storage,omitempty"`
	Resources                *corev1.ResourceRequirements `json:"resources,omitempty"`
	JVMFlags                 []string                     `json:"jvmFlags,omitempty"`
	Affinity                 *PodAffinity                 `json:"affinity,omitempty"`
	NodeSelector             map[string]string            `json:"nodeSelector,omitempty"`
	Tolerations              []corev1.Toleration          `json:"tolerations,omitempty"`
	Annotations              map[string]string            `json:"annotations,omitempty"`
	Labels                   map[string]string            `json:"labels,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext      `json:"containerSecurityContext,omitempty"`
	PodSecurityContext       *corev1.PodSecurityContext   `json:"podSecurityContext,omitempty"`
}

// SearchStatus is the per-replset/shard status for the mongot StatefulSet.
type SearchStatus struct {
	Size    int32    `json:"size"`
	Ready   int32    `json:"ready"`
	Status  AppState `json:"status,omitempty"`
	Message string   `json:"message,omitempty"`
}

// IsSearchEnabled reports whether vector search is enabled at the
// cluster level.
func (cr *PerconaServerMongoDB) IsSearchEnabled() bool {
	return cr.Spec.Search != nil && cr.Spec.Search.Enabled
}

// LogCollectorSpec defines the configuration for enabling and customizing
// the log collection component that stores logs in a PVC.
type LogCollectorSpec struct {
	Enabled                  bool                        `json:"enabled,omitempty"`
	Image                    string                      `json:"image,omitempty"`
	Resources                corev1.ResourceRequirements `json:"resources,omitempty"`
	Configuration            string                      `json:"configuration,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext     `json:"containerSecurityContext,omitempty"`
	ImagePullPolicy          corev1.PullPolicy           `json:"imagePullPolicy,omitempty"`
	Env                      []corev1.EnvVar             `json:"env,omitempty"`
	EnvFrom                  []corev1.EnvFromSource      `json:"envFrom,omitempty"`
	LogRotate                *LogRotateSpec              `json:"logrotate,omitempty"`

	// LivenessProbe sets a liveness probe for the logs (fluent-bit) container.
	// When not set the container has no liveness probe.
	LivenessProbe *corev1.Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe sets a readiness probe for the logs (fluent-bit) container.
	// When not set the container has no readiness probe.
	ReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`
}

// StorageSpec defines a dedicated PVC for an extra mongod volume.
type StorageSpec struct {
	// PersistentVolumeClaim specifies the PVC backing the volume. When set, the
	// data is written to a dedicated volume instead of the mongod data volume.
	//
	// +kubebuilder:validation:XValidation:rule="has(self.resources) && has(self.resources.requests) && 'storage' in self.resources.requests",message="persistentVolumeClaim.resources.requests.storage must be set"
	PersistentVolumeClaim *PVCSpec `json:"persistentVolumeClaim,omitempty"`
}

// LogRotateSpec defines the configuration for the logrotate container.
type LogRotateSpec struct {
	// Configuration allows overriding the default logrotate configuration.
	Configuration string `json:"configuration,omitempty"`
	// ExtraConfig allows specifying logrotate configuration file in addition to the main configuration file.
	// This should be a reference to a ConfigMap or a Secret in the same namespace.
	// Key must contain the .conf extension to be processed correctly.
	//
	// NOTE: mongodb.conf is reserved for the default configuration specified by .configuration field.
	ExtraConfig corev1.LocalObjectReference `json:"extraConfig,omitempty"`
	// Schedule allows specifying the schedule for logrotate.
	// This should be a valid cron expression.
	//+kubebuilder:default:="0 0 * * *"
	Schedule string `json:"schedule,omitempty"`

	// LivenessProbe sets a liveness probe for the logrotate container.
	// When not set the container has no liveness probe.
	LivenessProbe *corev1.Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe sets a readiness probe for the logrotate container.
	// When not set the container has no readiness probe.
	ReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`
}

func (cr *PerconaServerMongoDB) IsLogCollectorEnabled() bool {
	return cr.Spec.LogCollector != nil && cr.Spec.LogCollector.Enabled
}

// Component label values of replset members, aliased in pkg/naming.
const (
	ComponentNonVoting = "nonVoting"
	ComponentHidden    = "hidden"
	ComponentArbiter   = "arbiter"
)

// LogPVC returns the PVC spec for mongod logs, or nil when logs stay on the
// data volume. It follows the log collector: with it off nothing collects or
// rotates the logs.
func LogPVC(cr *PerconaServerMongoDB, storage *StorageSpec) *PVCSpec {
	if storage == nil || !cr.IsLogCollectorEnabled() {
		return nil
	}
	return storagePVC(cr, storage)
}

// JournalPVC returns the PVC spec for the WiredTiger journal, or nil when the
// journal stays on the data volume.
func JournalPVC(cr *PerconaServerMongoDB, storage *StorageSpec) *PVCSpec {
	return storagePVC(cr, storage)
}

func storagePVC(cr *PerconaServerMongoDB, storage *StorageSpec) *PVCSpec {
	// Check storage first: member groups are resolved for every replset,
	// including CRs that are not defaulted yet and have no crVersion.
	if storage == nil || cr.CompareVersion("1.24.0") < 0 {
		return nil
	}
	return storage.PersistentVolumeClaim
}

func (cr *PerconaServerMongoDB) GetAllReplsets() []*ReplsetSpec {
	replsets := make([]*ReplsetSpec, len(cr.Spec.Replsets))
	copy(replsets, cr.Spec.Replsets)
	if cr.Spec.Sharding.Enabled && cr.Spec.Sharding.ConfigsvrReplSet != nil {
		replsets = append(replsets, cr.Spec.Sharding.ConfigsvrReplSet)
	}
	return replsets
}

// VPAUpdateMode controls how the operator applies VPA recommendations.
// +kubebuilder:validation:Enum=Off;Auto
type VPAUpdateMode string

const (
	// VPAUpdateModeOff — operator reads VPA recommendations and records them in status,
	// but never patches CR resources. Use for observation/evaluation.
	VPAUpdateModeOff VPAUpdateMode = "Off"

	// VPAUpdateModeAuto — operator reads VPA recommendations, clamps them to the
	// configured bounds, checks the stabilization window, patches CR resources, and
	// triggers a SmartUpdate rolling restart.
	VPAUpdateModeAuto VPAUpdateMode = "Auto"
)

// VPAControlledValues selects which resource fields are updated when a recommendation is applied.
// +kubebuilder:validation:Enum=RequestsOnly;RequestsAndLimits
type VPAControlledValues string

const (
	// VPAControlledValuesRequestsOnly — only resource requests are updated. Limits are left unchanged.
	VPAControlledValuesRequestsOnly VPAControlledValues = "RequestsOnly"

	// VPAControlledValuesRequestsAndLimits — requests are updated to the recommendation;
	// limits are scaled proportionally to preserve the original limit/request ratio.
	VPAControlledValuesRequestsAndLimits VPAControlledValues = "RequestsAndLimits"
)

// +kubebuilder:validation:XValidation:rule="!has(self.minAllowed) || !has(self.maxAllowed) || ((!('cpu' in self.minAllowed) || !('cpu' in self.maxAllowed) || quantity(string(self.minAllowed['cpu'])).compareTo(quantity(string(self.maxAllowed['cpu']))) <= 0) && (!('memory' in self.minAllowed) || !('memory' in self.maxAllowed) || quantity(string(self.minAllowed['memory'])).compareTo(quantity(string(self.maxAllowed['memory']))) <= 0))",message="minAllowed must not exceed maxAllowed for any resource"
// VPASpec configures how the operator reads and applies VPA recommendations cluster-wide.
// The operator never creates or modifies VPA objects — an external tool (e.g. VPA Recommender,
// Goldilocks) must create and populate them. The operator only reads status.recommendation.
type VPASpec struct {
	// Enabled activates VPA recommendation reading. Defaults to false.
	Enabled bool `json:"enabled"`

	// UpdateMode controls whether recommendations are applied (Auto) or only observed (Off).
	// Defaults to Off.
	// +kubebuilder:default=Off
	UpdateMode VPAUpdateMode `json:"updateMode,omitempty"`

	// ControlledValues selects which resource fields are updated.
	// Defaults to RequestsOnly.
	// +kubebuilder:default=RequestsOnly
	ControlledValues VPAControlledValues `json:"controlledValues,omitempty"`

	// MinAllowed sets a floor for recommendations across all components.
	// Per-component MinAllowed takes precedence when both are set.
	MinAllowed corev1.ResourceList `json:"minAllowed,omitempty"`

	// MaxAllowed sets a ceiling for recommendations across all components.
	// Per-component MaxAllowed takes precedence when both are set.
	MaxAllowed corev1.ResourceList `json:"maxAllowed,omitempty"`

	// StabilizationWindow is the minimum time between adopting new recommendations.
	// Prevents thrashing when recommendations change frequently.
	// +kubebuilder:default="5m"
	StabilizationWindow metav1.Duration `json:"stabilizationWindow,omitempty"`

	// InPlaceResize applies committed resources by resizing running pods in place
	// instead of recreating them, and falls back to recreating a pod when the
	// resize is not possible. It requires Kubernetes 1.33+ and updateStrategy
	// SmartUpdate, and only takes effect with updateMode Auto.
	//
	// Enabling or disabling it changes how the WiredTiger cache size is passed
	// to mongod, which causes one rolling restart. While it is enabled, applies
	// no longer restart pods, so stabilizationWindow can be lowered.
	//
	// The VerticalPodAutoscaler objects must keep updatePolicy.updateMode Off,
	// otherwise the VPA updater evicts or resizes pods as well.
	InPlaceResize bool `json:"inPlaceResize,omitempty"`
}

// ComponentVPASpec provides per-component VPA configuration that overrides the cluster-wide VPASpec.
type ComponentVPASpec struct {
	// ObjectName is the name of the VPA object to read recommendations from.
	// When omitted the operator uses the convention "<cluster>-<component>-vpa".
	ObjectName string `json:"objectName,omitempty"`

	// MinAllowed overrides spec.vpa.minAllowed for this component.
	MinAllowed corev1.ResourceList `json:"minAllowed,omitempty"`

	// MaxAllowed overrides spec.vpa.maxAllowed for this component.
	MaxAllowed corev1.ResourceList `json:"maxAllowed,omitempty"`

	// StabilizationWindow overrides spec.vpa.stabilizationWindow for this component.
	StabilizationWindow *metav1.Duration `json:"stabilizationWindow,omitempty"`
}

// VPAComponentStatus records the last observed and applied VPA recommendation for one component.
type VPAComponentStatus struct {
	// LastObservedAt is the time the recommendation in Recommended was read from
	// the VPA object. Under updateMode Auto it is therefore also when that
	// recommendation was adopted, and stabilizationWindow is measured from it.
	LastObservedAt *metav1.Time `json:"lastObservedAt,omitempty"`

	// LastAppliedAt is the time Applied last changed. Nil when updateMode is Off
	// or nothing has been applied yet. It is informational: the stabilization
	// window is measured from LastObservedAt, not from this.
	LastAppliedAt *metav1.Time `json:"lastAppliedAt,omitempty"`

	// Recommended is the recommendation the operator is currently sizing this
	// component from. Under updateMode Auto a newer recommendation is not adopted
	// here until the stabilization window allows it, and Message names the one
	// waiting in the meantime. Under Off nothing is applied, so it simply tracks
	// the latest observation.
	Recommended corev1.ResourceList `json:"recommended,omitempty"`

	// Applied is the last set of resource requirements that the operator has actually
	// applied to the StatefulSet for this component. The StatefulSet is generated from this.
	Applied *corev1.ResourceRequirements `json:"applied,omitempty"`

	// Message contains additional explanation for the current VPA recommendations.
	Message string `json:"message,omitempty"`
}

// VPAResources returns the resource requirements to generate a component's
// StatefulSet from: the values the operator has committed from a VPA
// recommendation, or the declared spec values when VPA is not managing this
// component.
func (cr *PerconaServerMongoDB) VPAResources(
	statusKey string, declared corev1.ResourceRequirements,
) corev1.ResourceRequirements {
	// Off observes without changing anything, so the declared values apply. This
	// also means switching Auto -> Off returns the component to what spec says.
	if cr.Spec.VPA == nil || !cr.Spec.VPA.Enabled || cr.Spec.VPA.UpdateMode != VPAUpdateModeAuto {
		return declared
	}
	s, ok := cr.Status.VPAStatus[statusKey]
	if !ok || s.Applied == nil {
		return declared
	}
	return *s.Applied.DeepCopy()
}

// VPAInPlaceResizeEnabled reports whether VPA-committed resources are applied to
// running pods with in-place resize rather than by recreating them.
func (cr *PerconaServerMongoDB) VPAInPlaceResizeEnabled() bool {
	return cr.CompareVersion("1.24.0") >= 0 &&
		cr.Spec.UpdateStrategy == SmartUpdateStatefulSetStrategyType &&
		cr.Spec.VPA != nil &&
		cr.Spec.VPA.Enabled &&
		cr.Spec.VPA.UpdateMode == VPAUpdateModeAuto &&
		cr.Spec.VPA.InPlaceResize
}

func (r ReplsetSpec) MongoReplsetName() string {
	if name, err := r.CustomReplsetName(); err == nil {
		return name
	}
	return r.Name
}

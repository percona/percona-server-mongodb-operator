package vectorsearch

import (
	"fmt"
	"maps"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	psmdbInit "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/init"
)

// secretFileMode is the default mode for Secret projections
const secretFileMode int32 = 0o400

// StatefulSet returns the StatefulSet object that runs the mongot
// group for the given replset. configHash is set as a pod-template
// annotation so a ConfigMap content change rolls the pods.
func StatefulSet(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, initImage, configHash string, sslHashes map[string]string) *appsv1.StatefulSet {
	objectLabels := naming.SearchLabels(cr, rs)
	spec := getSearchSpec(cr, rs)

	podLabels := make(map[string]string, len(objectLabels)+len(spec.Labels))
	maps.Copy(podLabels, objectLabels)
	for k, v := range spec.Labels {
		if _, ok := podLabels[k]; !ok {
			podLabels[k] = v
		}
	}

	annotations := spec.Annotations
	if annotations == nil {
		annotations = map[string]string{}
	}
	if configHash != "" {
		annotations[naming.AnnotationConfigHash] = configHash
	}
	if hash := sslHashes[naming.AnnotationSSLHash]; hash != "" {
		annotations[naming.AnnotationSSLHash] = hash
	}
	if hash := sslHashes[naming.AnnotationSSLInternalHash]; hash != "" {
		annotations[naming.AnnotationSSLInternalHash] = hash
	}

	return &appsv1.StatefulSet{
		APIVersion: "apps/v1",
		Kind:       "StatefulSet",
		Name:       naming.SearchStatefulSetName(cr, rs),
		Namespace:  cr.Namespace,
		Labels:     objectLabels,
		Spec: appsv1.StatefulSetSpec{
			ServiceName:          naming.SearchServiceName(cr, rs),
			RevisionHistoryLimit: cr.Spec.RevisionHistoryLimit,
			Replicas:             &spec.Size,
			Selector: &metav1.LabelSelector{
				MatchLabels: objectLabels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      podLabels,
					Annotations: annotations,
				},
				Spec: corev1.PodSpec{
					SecurityContext:  spec.PodSecurityContext,
					Affinity:         podAffinity(spec.Affinity, podLabels),
					NodeSelector:     spec.NodeSelector,
					Tolerations:      spec.Tolerations,
					ImagePullSecrets: cr.Spec.ImagePullSecrets,
					InitContainers:   psmdbInit.Containers(cr, initImage),
					Containers:       []corev1.Container{mongotContainer(cr, spec)},
					Volumes:          podVolumes(cr, rs, spec),
					SchedulerName:    cr.Spec.SchedulerName,
				},
			},
			VolumeClaimTemplates: VolumeClaimTemplates(cr, rs),
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.RollingUpdateStatefulSetStrategyType,
			},
		},
	}
}

func getSearchSpec(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) *api.SearchSpec {
	if cr.Spec.Search == nil {
		return &api.SearchSpec{Enabled: false}
	}

	// Deep-copy before applying overrides so per-replset values don't leak
	// into cr.Spec.Search and get picked up by other replsets.
	spec := cr.Spec.Search.DeepCopy()
	// Keep storage requests shared with the CR, as in mongod claim templates.
	spec.Storage = rs.SearchStorage(cr)

	if rs == nil || rs.Search == nil {
		return spec
	}

	overrides := rs.Search
	if overrides.Size != nil {
		spec.Size = *overrides.Size
	}
	if overrides.Resources != nil {
		spec.Resources = *overrides.Resources
	}
	if overrides.JVMFlags != nil {
		spec.JVMFlags = overrides.JVMFlags
	}
	if overrides.Affinity != nil {
		spec.Affinity = overrides.Affinity
	}
	if overrides.NodeSelector != nil {
		spec.NodeSelector = overrides.NodeSelector
	}
	if overrides.Tolerations != nil {
		spec.Tolerations = overrides.Tolerations
	}
	if overrides.Annotations != nil {
		spec.Annotations = overrides.Annotations
	}
	if overrides.Labels != nil {
		spec.Labels = overrides.Labels
	}
	if overrides.ContainerSecurityContext != nil {
		spec.ContainerSecurityContext = overrides.ContainerSecurityContext
	}
	if overrides.PodSecurityContext != nil {
		spec.PodSecurityContext = overrides.PodSecurityContext
	}

	return spec
}

func jvmFlags(spec *api.SearchSpec) []string {
	flags := []string{}

	var heapConfigured bool
	for _, jvmFlag := range spec.JVMFlags {
		if strings.HasPrefix(jvmFlag, "-Xms") || strings.HasPrefix(jvmFlag, "-Xmx") {
			heapConfigured = true
			break
		}
	}

	var memory *resource.Quantity
	if !spec.Resources.Limits.Memory().IsZero() {
		memory = spec.Resources.Limits.Memory()
	}
	if !spec.Resources.Requests.Memory().IsZero() {
		memory = spec.Resources.Requests.Memory()
	}

	// it's recommended to set the minimum heap size (-Xms) and maximum heap size (-Xmx) to the same value
	// but if any of them are provided by the users we are not setting defaults. Only set defaults if
	// none of them are provided.
	if !heapConfigured && memory != nil && !memory.IsZero() {
		// MongoDB recommends to set the half of memory to the JVM heap
		// https://www.mongodb.com/docs/manual/tutorial/mongot-sizing/advanced-guidance/hardware/#jvm-heap-sizing
		// so we should do that even if the jvm flags are not configured by users.
		halfBytes := memory.Value() / 2
		halfMB := halfBytes / (1024 * 1024)
		flags = append(flags, fmt.Sprintf("-Xmx%dm", halfMB))
		flags = append(flags, fmt.Sprintf("-Xms%dm", halfMB))
	}

	return append(flags, spec.JVMFlags...)
}

func mongotContainer(cr *api.PerconaServerMongoDB, search *api.SearchSpec) corev1.Container {
	mounts := []corev1.VolumeMount{
		{
			Name:      config.BinVolumeName,
			MountPath: config.BinMountPath,
		},
		{
			Name:      DataVolumeName,
			MountPath: dataMountPath,
		},
		{
			Name:      configVolumeName,
			MountPath: configMountPath,
			ReadOnly:  true,
		},
		{
			Name:      usersSecretVolumeName,
			MountPath: usersSecretMountPath,
			ReadOnly:  true,
		},
	}

	if cr.TLSEnabled() {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      "ssl",
			MountPath: config.SSLDir,
			ReadOnly:  true,
		})
	}

	// mongot-entrypoint.sh writes /tmp/tls.pem and the password file to /tmp,
	// so mongot needs a writable /tmp when the root filesystem is read-only.
	// podVolumes adds the matching emptyDir volume.
	if tmpVolumeRequired(cr, search) {
		mounts = append(mounts, config.TmpVolumeMount())
	}

	mongotCmd := []string{
		"mongot", "--config=" + configMountPath + "/" + configFileName,
	}

	if flags := jvmFlags(search); len(flags) > 0 {
		mongotCmd = append(mongotCmd, "--jvm-flags")
		mongotCmd = append(mongotCmd, strings.Join(flags, " "))
	}

	return corev1.Container{
		Name:            naming.ContainerMongot,
		Image:           search.Image,
		ImagePullPolicy: search.ImagePullPolicy,
		Ports: []corev1.ContainerPort{
			{
				Name:          grpcPortName,
				ContainerPort: grpcPort,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Command:         []string{"/opt/percona/mongot-entrypoint.sh"},
		Args:            mongotCmd,
		Resources:       search.Resources,
		SecurityContext: search.ContainerSecurityContext,
		VolumeMounts:    mounts,
		LivenessProbe:   mongotProbe(search.LivenessProbe),
		ReadinessProbe:  mongotProbe(search.ReadinessProbe),
	}
}

// mongotProbe returns the mongot health probe. It starts from the
// operator default — an HTTP GET against /health on the health-check
// port — and overlays the user-supplied probe from spec.search. Timing
// fields are taken as set; the default handler is preserved only when
// the override specifies no handler of its own.
func mongotProbe(override *corev1.Probe) *corev1.Probe {
	probe := &corev1.Probe{
		HTTPGet: &corev1.HTTPGetAction{
			Path: "/health",
			Port: intstr.FromInt32(healthCheckPort),
		},
	}

	if override == nil {
		return probe
	}

	out := override.DeepCopy()
	if out.Exec == nil && out.HTTPGet == nil && out.TCPSocket == nil && out.GRPC == nil {
		out.ProbeHandler = probe.ProbeHandler
	}

	return out
}

// VolumeClaimTemplates builds the mongot data claim from the effective search storage,
// including any per-replset override. Inline storage does not require a claim template.
func VolumeClaimTemplates(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) []corev1.PersistentVolumeClaim {
	storage := rs.SearchStorage(cr)
	if storage == nil || storage.PersistentVolumeClaim.PersistentVolumeClaimSpec == nil {
		return nil
	}
	return []corev1.PersistentVolumeClaim{
		persistentVolumeClaim(DataVolumeName, cr.Namespace, storage),
	}
}

// podVolumes returns the pod-level volumes. PVC storage is provided by
// VolumeClaimTemplates; other storage uses an inline EmptyDir or HostPath.
func podVolumes(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, search *api.SearchSpec) []corev1.Volume {
	volumes := []corev1.Volume{
		{
			Name:     config.BinVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		{
			Name: configVolumeName,
			ConfigMap: &corev1.ConfigMapVolumeSource{
				Name: naming.SearchConfigMapName(cr, rs),
			},
		},
		{
			Name: usersSecretVolumeName,
			Secret: &corev1.SecretVolumeSource{
				SecretName:  api.InternalUserSecretName(cr),
				DefaultMode: new(secretFileMode),
			},
		},
	}

	if cr.TLSEnabled() {
		volumes = append(volumes, corev1.Volume{
			Name: "ssl",
			Secret: &corev1.SecretVolumeSource{
				SecretName:  api.SSLInternalSecretName(cr),
				DefaultMode: new(secretFileMode),
				Optional:    &cr.Spec.Unsafe.TLS,
			},
		})
	}

	if tmpVolumeRequired(cr, search) {
		volumes = config.AddTmpVolume(volumes)
	}

	switch {
	case search.Storage != nil && search.Storage.PersistentVolumeClaim.PersistentVolumeClaimSpec != nil:
		return volumes
	case search.Storage != nil && (search.Storage.HostPath != nil || search.Storage.EmptyDir != nil):
		volumes = append(volumes, corev1.Volume{
			Name:     DataVolumeName,
			HostPath: search.Storage.HostPath,
			EmptyDir: search.Storage.EmptyDir,
		})
	default:
		volumes = append(volumes, corev1.Volume{
			Name:     DataVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		})
	}

	return volumes
}

// tmpVolumeRequired reports whether mongot runs with a read-only root
// filesystem and so needs the writable /tmp emptyDir.
func tmpVolumeRequired(cr *api.PerconaServerMongoDB, search *api.SearchSpec) bool {
	return cr.CompareVersion("1.24.0") >= 0 && config.ReadOnlyRootFilesystem(search.ContainerSecurityContext)
}

func persistentVolumeClaim(name, namespace string, spec *api.VolumeSpec) corev1.PersistentVolumeClaim {
	pvc := corev1.PersistentVolumeClaim{
		Kind:       "PersistentVolumeClaim",
		APIVersion: "v1",
		Name:       name,
		Namespace:  namespace,
	}

	if spec.PersistentVolumeClaim.PersistentVolumeClaimSpec != nil {
		pvc.Spec = *spec.PersistentVolumeClaim.PersistentVolumeClaimSpec
	}

	if len(pvc.Spec.AccessModes) == 0 {
		pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}

	return pvc
}

// podAffinity converts an api.PodAffinity into a corev1.Affinity. It
// mirrors psmdb.PodAffinity but lives in this package to avoid an
// import cycle through pkg/psmdb (which already imports this package
// indirectly via the reconciler in a later change).
func podAffinity(af *api.PodAffinity, labels map[string]string) *corev1.Affinity {
	if af == nil {
		return nil
	}

	switch {
	case af.Advanced != nil:
		return af.Advanced
	case af.TopologyKey != nil:
		if *af.TopologyKey == api.AffinityOff {
			return nil
		}
		labelsCopy := make(map[string]string, len(labels))
		maps.Copy(labelsCopy, labels)
		return &corev1.Affinity{
			PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
					{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: labelsCopy,
						},
						TopologyKey: *af.TopologyKey,
					},
				},
			},
		}
	}

	return nil
}

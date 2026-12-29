package perconaservermongodb

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

const inPlaceResizeTimeout = 2 * time.Minute

type memoryChange int

const (
	memoryUnchanged memoryChange = iota
	memoryGrow
	memoryShrink
)

type inPlaceResize struct {
	container string
	target    corev1.ResourceRequirements
	// memory is only set for mongod containers, whose WiredTiger cache must follow the limit.
	memory  memoryChange
	cacheGB float64
}

// managedContainer returns the VPA-managed container of a pod component, or ""
// for components VPA does not manage.
func managedContainer(component string) string {
	switch component {
	case naming.ComponentMongod, naming.ComponentConfigSrv:
		return naming.ContainerMongod
	case naming.ComponentNonVoting:
		return naming.ContainerNonVoting
	case naming.ComponentHidden:
		return naming.ContainerHidden
	case naming.ComponentMongos:
		return naming.ContainerMongos
	}
	return ""
}

// vpaContainerForPod returns the VPA-managed container of a pod, or "" when VPA
// does not size it. Replset pods are matched to their member group, whose
// component label is the group name for a custom instances[] group; pods
// outside a replset (mongos, replset nil) are matched by component.
func vpaContainerForPod(cr *api.PerconaServerMongoDB, replset *api.ReplsetSpec, pod *corev1.Pod) (string, error) {
	if replset == nil {
		return managedContainer(pod.Labels[naming.LabelKubernetesComponent]), nil
	}

	set, err := membergroup.Resolve(cr, replset)
	if err != nil {
		return "", errors.Wrapf(err, "resolve member groups for %s", replset.Name)
	}
	group, ok := set.GetByLabels(pod.Labels)
	if !ok || !group.DataBearing {
		return "", nil
	}
	return group.ContainerName, nil
}

func findContainer(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) revisionTemplate(ctx context.Context, namespace, name string) (corev1.PodTemplateSpec, error) {
	reader := r.apiReader
	if reader == nil {
		reader = r.client
	}

	// Read uncached: the cache may not have the revision the StatefulSet status just reported.
	rev := new(appsv1.ControllerRevision)
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, rev); err != nil {
		return corev1.PodTemplateSpec{}, err
	}

	// StatefulSet revisions store the pod template as {"spec":{"template":{...}}}.
	var data struct {
		Spec struct {
			Template corev1.PodTemplateSpec `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(rev.Data.Raw, &data); err != nil {
		return corev1.PodTemplateSpec{}, errors.Wrapf(err, "decode controller revision %s", name)
	}
	return data.Spec.Template, nil
}

// onlyResourcesDiffer reports whether two pod templates differ in nothing but
// the resources of the named container. Init containers copy those resources
// and have already run, so their resources are ignored too.
func onlyResourcesDiffer(a, b corev1.PodTemplateSpec, container string) bool {
	a, b = *a.DeepCopy(), *b.DeepCopy()
	for _, t := range []*corev1.PodTemplateSpec{&a, &b} {
		if c := findContainer(t.Spec.Containers, container); c != nil {
			c.Resources = corev1.ResourceRequirements{}
		}
		for i := range t.Spec.InitContainers {
			t.Spec.InitContainers[i].Resources = corev1.ResourceRequirements{}
		}
	}
	return equality.Semantic.DeepEqual(a, b)
}

// planInPlaceResize decides whether the pod can be moved to updateRevision by
// resizing it in place. It returns nil and the reason when it cannot.
// inPlaceDisabledReason names the unmet precondition behind
// VPAInPlaceResizeEnabled() returning false. Without it a user who sets
// spec.vpa.inPlaceResize sees pods recreated on every apply with nothing in the
// log to say why: the CR is accepted, and "smart update finished" reads as
// healthy. Each reason names the setting and the value the cluster declares.
func inPlaceDisabledReason(cr *api.PerconaServerMongoDB) string {
	switch {
	case cr.Spec.VPA == nil || !cr.Spec.VPA.Enabled:
		return "spec.vpa.enabled is false"
	case !cr.Spec.VPA.InPlaceResize:
		return "spec.vpa.inPlaceResize is false"
	case cr.CompareVersion("1.24.0") < 0:
		return fmt.Sprintf(
			"spec.vpa.inPlaceResize needs crVersion 1.24.0 or higher, this cluster declares %s",
			cr.Spec.CRVersion)
	case cr.Spec.UpdateStrategy != api.SmartUpdateStatefulSetStrategyType:
		return fmt.Sprintf(
			"spec.vpa.inPlaceResize needs spec.updateStrategy SmartUpdate, this cluster uses %s",
			cr.Spec.UpdateStrategy)
	case cr.Spec.VPA.UpdateMode != api.VPAUpdateModeAuto:
		return fmt.Sprintf(
			"spec.vpa.inPlaceResize needs spec.vpa.updateMode Auto, this cluster uses %s",
			cr.Spec.VPA.UpdateMode)
	}
	return "in-place resize is disabled"
}

func (r *ReconcilePerconaServerMongoDB) planInPlaceResize(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	updateRevision string,
	pod *corev1.Pod,
) (*inPlaceResize, string, error) {
	if !cr.VPAInPlaceResizeEnabled() {
		return nil, inPlaceDisabledReason(cr), nil
	}

	container, err := vpaContainerForPod(cr, replset, pod)
	if err != nil {
		return nil, "", err
	}
	if container == "" {
		return nil, "component is not managed by VPA", nil
	}

	served, err := r.resizeServed(ctx)
	if err != nil {
		return nil, "", err
	}
	if !served {
		return nil, "the API server does not serve pods/resize; in-place resize usually needs " +
			"Kubernetes 1.33+, or 1.32 with the InPlacePodVerticalScaling feature gate on", nil
	}

	cur, err := r.revisionTemplate(ctx, pod.Namespace, pod.Labels["controller-revision-hash"])
	if k8sErrors.IsNotFound(err) {
		return nil, "pod's controller revision not found", nil
	}
	if err != nil {
		return nil, "", errors.Wrap(err, "get pod revision")
	}
	upd, err := r.revisionTemplate(ctx, pod.Namespace, updateRevision)
	if k8sErrors.IsNotFound(err) {
		return nil, "update revision not found", nil
	}
	if err != nil {
		return nil, "", errors.Wrap(err, "get update revision")
	}

	if !onlyResourcesDiffer(cur, upd, container) {
		return nil, "update changes more than the container's resources", nil
	}

	curC := findContainer(cur.Spec.Containers, container)
	updC := findContainer(upd.Spec.Containers, container)
	if curC == nil || updC == nil || findContainer(pod.Spec.Containers, container) == nil {
		return nil, "container not found", nil
	}

	plan := &inPlaceResize{container: container, target: updC.Resources}
	if container == naming.ContainerMongos {
		return plan, "", nil
	}

	// Compare against the revision the pod was created from: after an earlier,
	// interrupted attempt pod.spec may already hold the target.
	switch curC.Resources.Limits.Memory().Cmp(*updC.Resources.Limits.Memory()) {
	case -1:
		plan.memory = memoryGrow
	case 1:
		plan.memory = memoryShrink
	}
	if plan.memory == memoryUnchanged {
		return plan, "", nil
	}

	if replset == nil || replset.Storage == nil || replset.Storage.Engine != api.StorageEngineWiredTiger {
		return nil, "memory limit change needs a restart for this storage engine", nil
	}
	plan.cacheGB = psmdb.WiredTigerCacheSizeGB(updC.Resources.Limits, replset.Storage.WiredTiger.EngineConfig.CacheSizeRatio.Float64())

	return plan, "", nil
}

// tryInPlaceResize moves the pod to updateRevision by resizing it in place. It
// returns false when the pod should be recreated instead. It keeps no state of
// its own, so an interrupted attempt continues on the next call.
func (r *ReconcilePerconaServerMongoDB) tryInPlaceResize(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	updateRevision string,
	pod *corev1.Pod,
) (bool, error) {
	log := logf.FromContext(ctx).WithName("InPlaceResize").WithValues("pod", pod.Name)

	plan, reason, err := r.planInPlaceResize(ctx, cr, replset, updateRevision, pod)
	if err != nil {
		return false, errors.Wrap(err, "plan in-place resize")
	}
	if plan == nil {
		// Guard on what the user asked for, not on whether it is in effect.
		// VPAInPlaceResizeEnabled() being false is itself one of the reasons, so
		// guarding on it would silence exactly the case the user needs to see.
		if cr.Spec.VPA != nil && cr.Spec.VPA.InPlaceResize {
			log.Info("recreating pod instead of resizing in place", "reason", reason)
		}
		return false, nil
	}

	// Shrink the cache before the limit so mongod's usage fits under it.
	if plan.memory == memoryShrink {
		if err := r.setPodCacheSize(ctx, cr, replset, pod, plan.cacheGB); err != nil {
			log.Info("recreating pod: failed to shrink WiredTiger cache", "error", err.Error())
			return false, nil
		}
	}

	if err := r.resizePod(ctx, pod, plan); err != nil {
		log.Info("recreating pod: resize rejected", "error", err.Error())
		return false, nil
	}

	resized, err := r.waitPodResized(ctx, pod, plan)
	if err != nil {
		return false, errors.Wrap(err, "wait for in-place resize")
	}
	if !resized {
		return false, nil
	}

	if plan.memory == memoryGrow {
		if err := r.setPodCacheSize(ctx, cr, replset, pod, plan.cacheGB); err != nil {
			// More memory with the old cache is safe; a restart would defeat the purpose.
			log.Error(err, "failed to grow WiredTiger cache, keeping the previous size until the pod restarts")
		}
	}

	orig := pod.DeepCopy()
	pod.Labels["controller-revision-hash"] = updateRevision
	if err := r.client.Patch(ctx, pod, client.MergeFrom(orig)); err != nil {
		return false, errors.Wrap(err, "relabel pod")
	}

	log.Info("pod resized in place",
		"container", plan.container,
		"cpu", plan.target.Requests.Cpu().String(),
		"memory", plan.target.Requests.Memory().String())
	return true, nil
}

func (r *ReconcilePerconaServerMongoDB) resizePod(ctx context.Context, pod *corev1.Pod, plan *inPlaceResize) error {
	c := findContainer(pod.Spec.Containers, plan.container)
	if resourcesApplied(c.Resources, plan.target) {
		return nil
	}

	orig := pod.DeepCopy()
	c.Resources = plan.target
	return r.client.SubResource("resize").Patch(ctx, pod, client.StrategicMergeFrom(orig))
}

// podsResizeCache remembers whether the API server serves pods/resize. Only a
// successful lookup is kept, so a failed one is retried on the next call. An
// operator restart picks up a change after a cluster upgrade.
type podsResizeCache struct {
	mu     sync.Mutex
	served *bool
}

func (r *ReconcilePerconaServerMongoDB) resizeServed(ctx context.Context) (bool, error) {
	r.podsResize.mu.Lock()
	defer r.podsResize.mu.Unlock()

	if r.podsResize.served != nil {
		return *r.podsResize.served, nil
	}

	resources, err := r.discovery.ServerResourcesForGroupVersionWithContext(ctx, "v1")
	if err != nil {
		return false, errors.Wrap(err, "discover core v1 resources")
	}
	served := false
	for _, res := range resources.APIResources {
		if res.Name == "pods/resize" {
			served = true
			break
		}
	}
	r.podsResize.served = &served
	return served, nil
}

// waitPodResized polls the pod until the kubelet has applied plan.target.
// Returns false if the pod cannot be resized and needs to be recreated instead.
func (r *ReconcilePerconaServerMongoDB) waitPodResized(ctx context.Context, pod *corev1.Pod, plan *inPlaceResize) (bool, error) {
	log := logf.FromContext(ctx).WithName("InPlaceResize").WithValues("pod", pod.Name)

	err := wait.PollUntilContextTimeout(ctx, time.Second, inPlaceResizeTimeout, false,
		func(ctx context.Context) (bool, error) {
			if err := r.client.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
				return false, errors.Wrap(err, "get pod")
			}

			inProgress := false
			for _, cond := range pod.Status.Conditions {
				switch cond.Type {
				case corev1.PodResizePending:
					if cond.Reason == corev1.PodReasonInfeasible {
						return false, errors.Errorf("resize is infeasible: %s", cond.Message)
					}
					inProgress = true
				case corev1.PodResizeInProgress:
					if cond.Reason == corev1.PodReasonError {
						return false, errors.Errorf("resize failed: %s", cond.Message)
					}
					inProgress = true
				}
			}
			if inProgress {
				return false, nil
			}

			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Name == plan.container && cs.Resources != nil && resourcesApplied(*cs.Resources, plan.target) {
					return true, nil
				}
			}
			return false, nil
		})

	switch {
	case err == nil:
		return true, nil

	case ctx.Err() != nil:
		return false, errors.Wrap(ctx.Err(), "wait for resize")

	case wait.Interrupted(err):
		log.Info("recreating pod: resize did not complete",
			"reason", "timed out after "+inPlaceResizeTimeout.String())
		return false, nil

	default:
		log.Info("recreating pod: resize did not complete", "reason", err.Error())
		return false, nil
	}
}

// resourcesApplied reports whether actual (pod spec or container status) holds
// target. The API server defaults missing requests to limits, and the kubelet
// reports memory in whole bytes, so both are normalized before comparing.
func resourcesApplied(actual, target corev1.ResourceRequirements) bool {
	actual, target = normalizeResources(actual), normalizeResources(target)
	return quantitiesEqual(actual.Requests, target.Requests) && quantitiesEqual(actual.Limits, target.Limits)
}

func normalizeResources(r corev1.ResourceRequirements) corev1.ResourceRequirements {
	r = *r.DeepCopy()
	for name, limit := range r.Limits {
		if _, ok := r.Requests[name]; !ok {
			if r.Requests == nil {
				r.Requests = corev1.ResourceList{}
			}
			r.Requests[name] = limit
		}
	}
	return r
}

// quantitiesEqual reports whether two resource lists describe the same request at
// the granularity Kubernetes stores each resource at, which is not the same thing
// as Quantity.Equal.
//
// An exact comparison is wrong here because the two sides come from different
// places. ratioScaledLimits computes a limit with NewMilliQuantity, so a target
// memory limit can carry milli precision (3435973836500m); Kubernetes reports the
// applied value back in whole bytes (3435973837). Quantity.Equal would call those
// different, resourcesApplied would never see the resize land, and the operator
// would reapply it forever. Value() and MilliValue() both round up, which is the
// same normalisation Kubernetes performs.
//
// CPU is compared in millis because that is its native granularity; every other
// resource in whole units, which for memory means bytes.
func quantitiesEqual(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for name, qa := range a {
		qb, ok := b[name]
		if !ok {
			return false
		}
		if name == corev1.ResourceCPU {
			if qa.MilliValue() != qb.MilliValue() {
				return false
			}
		} else if qa.Value() != qb.Value() {
			return false
		}
	}
	return true
}

func (r *ReconcilePerconaServerMongoDB) setPodCacheSize(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	pod *corev1.Pod,
	sizeGB float64,
) error {
	c, err := r.standaloneClientWithRole(ctx, cr, replset, api.RoleClusterAdmin, *pod)
	if err != nil {
		return errors.Wrap(err, "create standalone client")
	}
	defer func() {
		if err := c.Disconnect(ctx); err != nil {
			logf.FromContext(ctx).Error(err, "failed to close connection")
		}
	}()

	return mongo.SetWiredTigerCacheSize(ctx, c, sizeGB)
}

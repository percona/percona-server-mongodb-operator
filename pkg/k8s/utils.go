package k8s

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

const WatchNamespaceEnvVar = "WATCH_NAMESPACE"

// GetWatchNamespace returns the namespace the operator should be watching for changes
func GetWatchNamespace() (string, error) {
	ns, found := os.LookupEnv(WatchNamespaceEnvVar)
	if !found {
		return "", fmt.Errorf("%s must be set", WatchNamespaceEnvVar)
	}
	return ns, nil
}

// GetOperatorNamespace returns the namespace of the operator pod
func GetOperatorNamespace() (string, error) {
	nsBytes, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(nsBytes)), nil
}

func IsPodReady(pod corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
		return false
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.ContainersReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}

	return false
}

// IsContainerAndPodRunning reports whether pod and its container containerName are running.
func IsContainerAndPodRunning(pod corev1.Pod, containerName string) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, container := range pod.Status.ContainerStatuses {
		if container.Name == containerName && container.State.Running != nil {
			return true
		}
	}
	return false
}

func DeleteIfExists(ctx context.Context, c client.Client, obj client.Object) error {
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); k8serrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return errors.Wrapf(err, "failed to get %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
	}

	// Deletion was already requested
	if obj.GetDeletionTimestamp() != nil {
		return nil
	}

	if err := c.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
		return errors.Wrapf(err, "failed to delete %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
	}
	return nil
}

// OrphanDeleteStatefulSet deletes sfs but keeps its pods and PVCs, so it can be recreated with new claim templates.
func OrphanDeleteStatefulSet(ctx context.Context, c client.Client, sfs *appsv1.StatefulSet, opts ...client.DeleteOption) error {
	opts = append(opts, client.PropagationPolicy(metav1.DeletePropagationOrphan))
	if err := c.Delete(ctx, sfs, opts...); err != nil {
		return errors.Wrapf(err, "delete statefulset/%s", sfs.Name)
	}
	return nil
}

func HasVolumeClaimTemplate(sfs *appsv1.StatefulSet, name string) bool {
	return slices.ContainsFunc(sfs.Spec.VolumeClaimTemplates, func(vct corev1.PersistentVolumeClaim) bool {
		return vct.Name == name
	})
}

func IsStatefulSetStatusStale(sfs *appsv1.StatefulSet) bool {
	return sfs.Status.ObservedGeneration < sfs.Generation
}

func HasStatefulSetChanged(sfs *appsv1.StatefulSet, podList *corev1.PodList) bool {
	if sfs.Status.UpdateRevision == "" {
		return false
	}

	if IsStatefulSetStatusStale(sfs) {
		return true
	}

	for _, pod := range podList.Items {
		if pod.Labels[naming.LabelKubernetesComponent] != sfs.Labels[naming.LabelKubernetesComponent] {
			continue
		}
		if pod.Labels["controller-revision-hash"] != sfs.Status.UpdateRevision {
			return true
		}
	}
	return false
}

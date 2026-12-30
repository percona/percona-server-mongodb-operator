package perconaservermongodb

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func instanceCR(t *testing.T, name, ns string, instances []api.InstanceSpec, mutate ...func(*api.PerconaServerMongoDB)) *api.PerconaServerMongoDB {
	t.Helper()

	cr, err := readDefaultCR(name, ns)
	require.NoError(t, err)

	rs := cr.Spec.Replsets[0]
	rs.Size = new(int32(0))
	rs.VolumeSpec = nil
	rs.Arbiter = api.Arbiter{}
	rs.NonVoting = api.NonVotingSpec{}
	rs.Hidden = api.HiddenSpec{}
	rs.Instances = instances
	cr.Spec.Sharding.Enabled = false

	for _, m := range mutate {
		m(cr)
	}

	require.NoError(t, cr.CheckNSetDefaults(t.Context(), version.PlatformKubernetes))

	return cr
}

// unsafeSize relaxes the replica-set size checks. Pass it to instanceCR for a
// topology that is deliberately not production-safe.
func unsafeSize(cr *api.PerconaServerMongoDB) { cr.Spec.Unsafe.ReplsetSize = true }

// resolveGroup resolves rs and returns the named group, failing the test if the
// topology does not declare it.
func resolveGroup(t *testing.T, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, name string) membergroup.Group {
	t.Helper()

	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)

	group, ok := set.ByName(name)
	require.Truef(t, ok, "no member group %q in replset %s (have %v)", name, rs.Name, set.StatefulSetNames())

	return group
}

// groupPod builds a Running+Ready pod of the group at the given ordinal.
//
// The component label and the container name both come from the group: code
// under test looks pods up by component and execs into group.ContainerName,
// which is not "mongod" for every group. PodIndexLabel is set because
// util.SortPodsByOrdinal* reads it, and a pod without it sorts to -1.
func groupPod(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, g membergroup.Group, idx int) *corev1.Pod {
	ls := naming.RSLabels(cr, rs)
	ls[naming.LabelKubernetesComponent] = g.Component
	ls[appsv1.PodIndexLabel] = strconv.Itoa(idx)

	return &corev1.Pod{
		Name:      naming.GroupPodName(cr, rs, g.Name, idx),
		Namespace: cr.Namespace,
		Labels:    ls,
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  g.ContainerName,
				Ports: []corev1.ContainerPort{{ContainerPort: rs.GetPort()}},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  g.ContainerName,
				Ready: true,
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()},
				},
			}},
			Conditions: []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
}

// notReady marks a pod built by groupPod as not ready, leaving everything else
// in place. Several call sites distinguish "pod exists" from "pod is usable".
func notReady(pod *corev1.Pod) *corev1.Pod {
	for i := range pod.Status.ContainerStatuses {
		pod.Status.ContainerStatuses[i].Ready = false
	}
	for i := range pod.Status.Conditions {
		pod.Status.Conditions[i].Status = corev1.ConditionFalse
	}
	return pod
}

// terminating stamps a deletion timestamp on a pod built by groupPod.
// shutdownTarget counts live and total pods separately, and a terminating pod
// must not be counted as live or the StatefulSet is scaled back up.
func terminating(pod *corev1.Pod) *corev1.Pod {
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	pod.Finalizers = []string{"test/hold"} // the fake client rejects a deletionTimestamp without one
	return pod
}

// groupSTS builds the group's StatefulSet, owned by cr.
//
// The controller owner reference is not optional: getMemberStatefulsets,
// getShardsWithWorkloads and cleanupRemovedInstances all filter on
// metav1.IsControlledBy, so a fixture without it produces an empty list and a
// vacuously passing test.
func groupSTS(cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec, g membergroup.Group, specReplicas, readyReplicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		Name:      g.STSName,
		Namespace: cr.Namespace,
		Labels:    g.Labels,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: api.SchemeGroupVersion.String(),
			Kind:       "PerconaServerMongoDB",
			Name:       cr.Name,
			UID:        cr.UID,
			Controller: new(true),
		}},
		Spec: appsv1.StatefulSetSpec{
			Replicas: new(specReplicas),
			Selector: &metav1.LabelSelector{MatchLabels: g.Labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: g.Labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  g.ContainerName,
						Ports: []corev1.ContainerPort{{ContainerPort: rs.GetPort()}},
						// Autoscaling reads the container to exec into and the
						// path to probe off this mount, so a fixture without it
						// skips for the wrong reason.
						VolumeMounts: []corev1.VolumeMount{{
							Name:      config.MongodDataVolClaimName,
							MountPath: config.MongodContainerDataDir,
						}},
					}},
				},
			},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:      specReplicas,
			ReadyReplicas: readyReplicas,
		},
	}
}

// stsGroup returns the member group that runs sts, found by its replset and
// component labels, the way reconcileReplset pairs groups with statefulsets.
func stsGroup(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) (membergroup.Group, bool) {
	rs := cr.Spec.Replset(sts.Labels[naming.LabelKubernetesReplset])
	if rs == nil {
		return membergroup.Group{}, false
	}
	set, err := membergroup.Resolve(cr, rs)
	if err != nil {
		return membergroup.Group{}, false
	}
	return set.ByLabels(sts.Labels)
}

// journalStorage returns the journal claim spec of the group running sts.
func journalStorage(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) *api.PVCSpec {
	g, ok := stsGroup(cr, sts)
	if !ok {
		return nil
	}
	return g.JournalStorage
}

// logStorage returns the log claim spec of the group running sts.
func logStorage(cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) *api.PVCSpec {
	g, ok := stsGroup(cr, sts)
	if !ok {
		return nil
	}
	return g.LogStorage
}

// mustStsGroup is stsGroup for statefulsets a test knows belong to a group.
func mustStsGroup(t interface {
	require.TestingT
	Helper()
}, cr *api.PerconaServerMongoDB, sts *appsv1.StatefulSet) membergroup.Group {
	t.Helper()

	g, ok := stsGroup(cr, sts)
	require.Truef(t, ok, "no member group runs statefulset %s", sts.Name)
	return g
}

// everyGroupCRs returns the same six-member replset, with an arbiter, a
// non-voting and a hidden group, in both formats.
func everyGroupCRs(t *testing.T, name, ns string) map[string]*api.PerconaServerMongoDB {
	t.Helper()

	// the old format wants four mongod members next to an arbiter
	legacy := legacyCR(t, name, ns, unsafeSize, func(cr *api.PerconaServerMongoDB) {
		rs := cr.Spec.Replsets[0]
		rs.Size = new(int32(3))
		rs.VolumeSpec = memberVol()
		rs.Arbiter = api.Arbiter{Enabled: true, Size: 1}
		rs.NonVoting = api.NonVotingSpec{Enabled: true, Size: 1, VolumeSpec: memberVol()}
		rs.Hidden = api.HiddenSpec{Enabled: true, Size: 1, VolumeSpec: memberVol()}
	})

	instances := instanceCR(t, name, ns, []api.InstanceSpec{
		dataGroup("hot", 3, 5),
		nonVotingInst("analytics", 1),
		{
			Name: "backup", Replicas: 1, VolumeSpec: memberVol(),
			RSConfig: &api.MemberConfigSpec{Hidden: new(true), Votes: new(int32(1)), Priority: new(int32(0))},
		},
		{
			Name: "arb", Replicas: 1,
			RSConfig: &api.MemberConfigSpec{ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))},
		},
	})

	return map[string]*api.PerconaServerMongoDB{"legacy": legacy, "instances": instances}
}

// groupObjects returns the StatefulSet and the ready pods of every group of rs.
func groupObjects(t *testing.T, cr *api.PerconaServerMongoDB, rs *api.ReplsetSpec) []client.Object {
	t.Helper()

	set, err := membergroup.Resolve(cr, rs)
	require.NoError(t, err)

	var objs []client.Object
	for _, group := range set.All() {
		objs = append(objs, groupSTS(cr, rs, group, group.Replicas, group.Replicas))
		for i := range int(group.Replicas) {
			objs = append(objs, groupPod(cr, rs, group, i))
		}
	}
	return objs
}

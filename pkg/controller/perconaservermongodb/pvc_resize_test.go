package perconaservermongodb

import (
	"context"
	"io"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

const (
	resizedGroupSize = "10Gi"
	siblingGroupSize = "20Gi"
)

// resizeCase names the topology and the group whose volume is resized. Every
// other group is a sibling that must keep its size.
type resizeCase struct {
	name     string
	topology func(rs *api.ReplsetSpec)
	groups   []string
	target   string
}

func legacyResizeTopology(rs *api.ReplsetSpec) {
	rs.Size = new(int32(1))
	rs.VolumeSpec = sizedVol(siblingGroupSize)
	rs.NonVoting = api.NonVotingSpec{Enabled: true, Size: 1, VolumeSpec: sizedVol(siblingGroupSize)}
	rs.Hidden = api.HiddenSpec{Enabled: true, Size: 1, VolumeSpec: sizedVol(siblingGroupSize)}
}

// The instance that is resized is not the first one, so that a write to the
// wrong list entry is seen.
func instanceResizeTopology(rs *api.ReplsetSpec) {
	rs.Size = nil
	rs.VolumeSpec = nil
	rs.NonVoting = api.NonVotingSpec{}
	rs.Hidden = api.HiddenSpec{}
	rs.Instances = []api.InstanceSpec{
		{Name: "hot", Replicas: 1, VolumeSpec: sizedVol(siblingGroupSize)},
		{Name: "cold", Replicas: 1, VolumeSpec: sizedVol(siblingGroupSize)},
		{Name: "backup", Replicas: 1, VolumeSpec: sizedVol(siblingGroupSize)},
	}
}

var _ = Describe("Volume resize of one member group", func() {
	ctx := context.Background()

	legacyGroups := []string{api.ReservedGroupMongod, api.ReservedGroupNonVoting, api.ReservedGroupHidden}
	instanceGroups := []string{"hot", "cold", "backup"}

	for _, tc := range []resizeCase{
		{"resize-legacy-mongod", legacyResizeTopology, legacyGroups, api.ReservedGroupMongod},
		{"resize-legacy-nonvoting", legacyResizeTopology, legacyGroups, api.ReservedGroupNonVoting},
		{"resize-legacy-hidden", legacyResizeTopology, legacyGroups, api.ReservedGroupHidden},
		{"resize-instances", instanceResizeTopology, instanceGroups, "cold"},
	} {
		It("autoscaling grows only the PVCs and the CR field of the group: "+tc.name, func() {
			f := newResizeFixture(ctx, tc.name+"-grow", tc, resizedGroupSize, true)

			f.r.clientcmd = &mockClientCmd{
				execFunc: func(_ context.Context, pod *corev1.Pod, _ string, _ []string, _ io.Reader, stdout, _ io.Writer, _ bool) error {
					// 90% used in the pods of the resized group, 10% elsewhere
					used := "1073741824 9663676416  10%"
					if pod.Name == f.sts[tc.target].Name+"-0" {
						used = "9663676416 1073741824  90%"
					}
					_, err := io.WriteString(stdout, "Filesystem 1B-blocks Used Available Use% Mounted on\n"+
						"/dev/sdb 10737418240 "+used+" /data/db\n")
					return err
				},
			}

			f.reconcileGroups(ctx)
			f.expectSizes(ctx, "12Gi", "12Gi")
		})

		It("a rejected resize reverts only the CR field of the group: "+tc.name, func() {
			// the user asked for 12Gi, the volumes have resizedGroupSize
			f := newResizeFixture(ctx, tc.name+"-revert", tc, "12Gi", false)

			f.reconcileGroups(ctx)
			f.expectSizes(ctx, resizedGroupSize, resizedGroupSize)
		})
	}
})

type resizeFixture struct {
	tc  resizeCase
	r   *ReconcilePerconaServerMongoDB
	cr  *api.PerconaServerMongoDB
	set *membergroup.Set
	sts map[string]*appsv1.StatefulSet
}

// newResizeFixture creates a cluster with one member per group in the API
// server. The volumes of the target group have resizedGroupSize, its CR field
// asks for requested. The volumes and the CR fields of the siblings have
// siblingGroupSize.
func newResizeFixture(ctx context.Context, ns string, tc resizeCase, requested string, expandable bool) *resizeFixture {
	GinkgoHelper()

	namespace := &corev1.Namespace{Name: ns}
	Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
	storageClass := &storagev1.StorageClass{
		Name:                 ns,
		Provisioner:          "test.percona.com/none",
		AllowVolumeExpansion: new(expandable),
	}
	Expect(k8sClient.Create(ctx, storageClass)).To(Succeed())
	DeferCleanup(func() {
		Expect(k8sClient.Delete(ctx, storageClass)).To(Succeed())
		Expect(k8sClient.Delete(ctx, namespace)).To(Succeed())
	})

	cr, err := readDefaultCR("resize", ns)
	Expect(err).NotTo(HaveOccurred())
	cr.Spec.Sharding.Enabled = false
	cr.Spec.Unsafe.ReplsetSize = true
	cr.Spec.StorageScaling = &api.StorageScalingSpec{
		EnableVolumeScaling: true,
		Autoscaling: &api.AutoscalingSpec{
			Enabled:                 expandable,
			TriggerThresholdPercent: 80,
			GrowthStep:              resource.MustParse("2Gi"),
		},
	}
	rs := cr.Spec.Replsets[0]
	rs.Arbiter = api.Arbiter{}
	tc.topology(rs)
	groupVolume(rs, tc.target).PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(requested)

	// the stored CR has no defaults in it, the working copy has
	Expect(k8sClient.Create(ctx, cr)).To(Succeed())
	Expect(cr.CheckNSetDefaults(ctx, version.PlatformKubernetes)).To(Succeed())
	rs = cr.Spec.Replsets[0]

	set, err := membergroup.Resolve(cr, rs)
	Expect(err).NotTo(HaveOccurred())

	f := &resizeFixture{tc: tc, r: reconciler(), cr: cr, set: set, sts: map[string]*appsv1.StatefulSet{}}
	for _, name := range tc.groups {
		group, ok := set.ByName(name)
		Expect(ok).To(BeTrue(), "group %s", name)

		size := resource.MustParse(siblingGroupSize)
		if name == tc.target {
			size = resource.MustParse(resizedGroupSize)
		}

		sts := groupSTS(cr, rs, group, 1, 1)
		sts.Spec.Template.Spec.Containers[0].Image = cr.Spec.Image
		sts.Spec.VolumeClaimTemplates = newStatefulSet(ns, sts.Name, group.Labels, size).Spec.VolumeClaimTemplates
		Expect(k8sClient.Create(ctx, sts)).To(Succeed())
		f.sts[name] = sts

		// the API server lets only a bound PVC with a storage class grow
		pvc := existingPVC(ns, f.pvcName(name), group.Labels)
		pvc.Spec.StorageClassName = &storageClass.Name
		pvc.Spec.Resources.Requests[corev1.ResourceStorage] = size
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: size}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

		pod := groupPod(cr, rs, group, 0)
		pod.Spec.Containers[0].Image = cr.Spec.Image
		mountPVC(pod, config.MongodDataVolClaimName, pvc.Name, config.MongodContainerDataDir)
		status := pod.Status
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status = status
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}
	return f
}

func (f *resizeFixture) pvcName(group string) string {
	return config.MongodDataVolClaimName + "-" + f.sts[group].Name + "-0"
}

func (f *resizeFixture) reconcileGroups(ctx context.Context) {
	GinkgoHelper()

	for _, name := range f.tc.groups {
		group, ok := f.set.ByName(name)
		Expect(ok).To(BeTrue(), "group %s", name)
		Expect(f.r.reconcilePVCs(ctx, f.cr, f.sts[name], group)).To(Succeed(), "group %s", name)
	}
}

// expectSizes checks the size of the target group's PVC and CR field, and that
// the siblings still have siblingGroupSize in both.
func (f *resizeFixture) expectSizes(ctx context.Context, wantPVC, wantCR string) {
	GinkgoHelper()

	stored := &api.PerconaServerMongoDB{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.cr), stored)).To(Succeed())

	for _, name := range f.tc.groups {
		pvcSize, crSize := siblingGroupSize, siblingGroupSize
		if name == f.tc.target {
			pvcSize, crSize = wantPVC, wantCR
		}

		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: f.cr.Namespace, Name: f.pvcName(name)}, pvc)).To(Succeed())
		got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		Expect(got.String()).To(Equal(pvcSize), "PVC of group %s", name)

		got = groupVolume(stored.Spec.Replsets[0], name).PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
		Expect(got.String()).To(Equal(crSize), "CR field of group %s", name)
	}
}

// groupVolume returns the volume spec a user edits to resize the group.
func groupVolume(rs *api.ReplsetSpec, group string) *api.VolumeSpec {
	GinkgoHelper()

	if inst := rs.Instance(group); inst != nil {
		return inst.VolumeSpec
	}
	switch group {
	case api.ReservedGroupMongod:
		return rs.VolumeSpec
	case api.ReservedGroupNonVoting:
		return rs.NonVoting.VolumeSpec
	case api.ReservedGroupHidden:
		return rs.Hidden.VolumeSpec
	}
	Fail("no volume spec for group " + group)
	return nil
}

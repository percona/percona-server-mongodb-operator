package perconaservermongodb

import (
	"context"
	"fmt"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

const stabilitySpecOverlay = `
pmm:
  enabled: true
logcollector:
  enabled: true
  configuration: |
    [OUTPUT]
         Name  stdout
         Match *
  logrotate:
    configuration: |
      size 10M
backup:
  pitr:
    enabled: true
`

const stabilityReplsetOverlay = `
size: 4
configuration: |
  operationProfiling:
    mode: slowOp
expose:
  enabled: true
  type: ClusterIP
arbiter:
  enabled: true
  size: 1
nonvoting:
  enabled: true
  size: 1
  configuration: |
    operationProfiling:
      mode: slowOp
  volumeSpec:
    persistentVolumeClaim:
      resources:
        requests:
          storage: 1Gi
hidden:
  enabled: true
  size: 1
  volumeSpec:
    persistentVolumeClaim:
      resources:
        requests:
          storage: 1Gi
`

const stabilityInstancesOverlay = `
size: 0
volumeSpec: null
arbiter:
  enabled: false
  size: 0
nonvoting:
  enabled: false
  size: 0
hidden:
  enabled: false
  size: 0
configuration: |
  operationProfiling:
    mode: slowOp
instances:
- name: inst1
  replicas: 3
  rsConfig:
    votes: 1
    priority: 2
  volumeSpec:
    persistentVolumeClaim:
      resources:
        requests:
          storage: 1Gi
- name: inst2
  replicas: 1
  rsConfig:
    votes: 0
    priority: 0
    tags:
      workload: analytics
  configuration: |
    operationProfiling:
      mode: off
  volumeSpec:
    persistentVolumeClaim:
      resources:
        requests:
          storage: 1Gi
- name: hidden
  replicas: 1
  rsConfig:
    hidden: true
    votes: 1
    priority: 0
  volumeSpec:
    persistentVolumeClaim:
      resources:
        requests:
          storage: 1Gi
- name: arbiter
  replicas: 1
  rsConfig:
    arbiterOnly: true
    votes: 1
    priority: 0
`

var _ = Describe("Reconcile stability", func() {
	DescribeTable("repeated reconciles leave every object untouched",
		func(ctx SpecContext, name string, mutate func(cr *psmdbv1.PerconaServerMongoDB)) {
			namespace := &corev1.Namespace{Name: name, Namespace: name}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))).To(Succeed())
			})

			cr, err := readDefaultCR(name, name)
			Expect(err).NotTo(HaveOccurred())
			mutate(cr)
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			r := reconciler()
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cr)}

			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			want := objectVersions(ctx, cr)

			for range 4 {
				_, err = r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(objectVersions(ctx, cr)).To(Equal(want))
			}
		},
		Entry("sharded cluster with legacy member groups", "stability-sharded", func(cr *psmdbv1.PerconaServerMongoDB) {
			overlay(&cr.Spec, stabilitySpecOverlay)
			overlay(cr.Spec.Replsets[0], stabilityReplsetOverlay)
			overlay(cr.Spec.Sharding.ConfigsvrReplSet, `{"configuration": "operationProfiling:\n  mode: slowOp\n"}`)
		}),
		Entry("replica set with instances", "stability-instances", func(cr *psmdbv1.PerconaServerMongoDB) {
			cr.Spec.Sharding.Enabled = false
			overlay(&cr.Spec, stabilitySpecOverlay)
			overlay(cr.Spec.Replsets[0], stabilityInstancesOverlay)
		}),
	)
})

func overlay[T any](obj *T, doc string) {
	GinkgoHelper()
	Expect(yaml.UnmarshalStrict([]byte(doc), obj)).To(Succeed())
}

func objectVersions(ctx context.Context, cr *psmdbv1.PerconaServerMongoDB) map[string]string {
	GinkgoHelper()

	got := make(map[string]string)

	current := new(psmdbv1.PerconaServerMongoDB)
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cr), current)).To(Succeed())
	got["PerconaServerMongoDB/"+current.Name] = strconv.FormatInt(current.Generation, 10)

	for _, list := range []client.ObjectList{
		new(corev1.SecretList),
		new(corev1.ConfigMapList),
		new(corev1.ServiceList),
		new(appsv1.StatefulSetList),
		new(policyv1.PodDisruptionBudgetList),
		new(batchv1.CronJobList),
	} {
		Expect(k8sClient.List(ctx, list, client.InNamespace(cr.Namespace))).To(Succeed())
		items, err := meta.ExtractList(list)
		Expect(err).NotTo(HaveOccurred())
		for _, item := range items {
			obj := item.(client.Object)
			got[fmt.Sprintf("%T/%s", obj, obj.GetName())] = obj.GetResourceVersion()
		}
	}

	return got
}

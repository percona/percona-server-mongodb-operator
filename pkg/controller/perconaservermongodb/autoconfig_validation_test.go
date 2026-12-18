package perconaservermongodb

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

var _ = Describe("autoConfig CRD validation", func() {
	ctx := context.Background()
	var ns string

	BeforeEach(func() {
		namespace := &corev1.Namespace{GenerateName: "autoconfig-validation-"}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
	})

	DescribeTable("replset autoConfig",
		func(name string, ac psmdbv1.AutoConfigSpec, errSubstr string) {
			cr, err := readDefaultCR(name, ns)
			Expect(err).NotTo(HaveOccurred())
			cr.Spec.Replsets[0].AutoConfig = &ac
			err = k8sClient.Create(ctx, cr)
			if errSubstr == "" {
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(k8sClient.Delete(ctx, cr)).To(Succeed()) })
				return
			}
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(errSubstr))
		},
		Entry("accepts a valid spec", "ac-valid",
			psmdbv1.AutoConfigSpec{Enabled: true, LoadType: psmdbv1.AutoConfigLoadHeavyWrites, Connections: 1, MaxMongos: 1}, ""),
		Entry("rejects an unknown loadType", "ac-bad-load",
			psmdbv1.AutoConfigSpec{Enabled: true, LoadType: "bogus"}, "spec.replsets[0].autoConfig.loadType: Unsupported value"),
		Entry("rejects negative connections", "ac-bad-conns",
			psmdbv1.AutoConfigSpec{Enabled: true, Connections: -1}, "spec.replsets[0].autoConfig.connections: Invalid value"),
		Entry("rejects negative maxMongos", "ac-bad-mongos",
			psmdbv1.AutoConfigSpec{Enabled: true, Connections: 1, MaxMongos: -1}, "spec.replsets[0].autoConfig.maxMongos: Invalid value"),
		Entry("rejects connections the calculator cannot take", "ac-too-many",
			psmdbv1.AutoConfigSpec{Enabled: true, Connections: 1000001}, "spec.replsets[0].autoConfig.connections: Invalid value"),
	)

	DescribeTable("mongos autoConfig",
		func(name string, ac psmdbv1.AutoConfigSpec, errSubstr string) {
			cr, err := readDefaultCR(name, ns)
			Expect(err).NotTo(HaveOccurred())
			cr.Spec.Sharding.Mongos.AutoConfig = &ac
			err = k8sClient.Create(ctx, cr)
			if errSubstr == "" {
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(k8sClient.Delete(ctx, cr)).To(Succeed()) })
				return
			}
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(errSubstr))
		},
		Entry("accepts a valid spec", "ac-mongos-valid",
			psmdbv1.AutoConfigSpec{Enabled: true, Connections: 100}, ""),
		Entry("accepts a disabled spec without connections", "ac-mongos-disabled",
			psmdbv1.AutoConfigSpec{}, ""),
		Entry("requires connections", "ac-mongos-no-conns",
			psmdbv1.AutoConfigSpec{Enabled: true}, "autoConfig.connections is required for mongos"),
	)
})

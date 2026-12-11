package perconaservermongodb

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	cmscheme "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned/scheme"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/percona/percona-server-mongodb-operator/clientcmd"
	"github.com/percona/percona-server-mongodb-operator/pkg/apis"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg       *rest.Config
	k8sClient client.Client
	testEnv   *envtest.Environment
)

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "K8SPSMDB Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	err = apis.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	err = cmscheme.AddToScheme(k8sClient.Scheme())
	Expect(err).ToNot(HaveOccurred())
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

var testPVCUsageBackoff = wait.Backoff{
	Steps:    defaultPVCUsageBackoff.Steps,
	Duration: time.Millisecond,
	Factor:   defaultPVCUsageBackoff.Factor,
}

const testPodRestartPoll = time.Millisecond

// nolint:all
func reconciler() *ReconcilePerconaServerMongoDB {
	cli, err := clientcmd.NewClient(cfg)
	if err != nil {
		Expect(err).ToNot(HaveOccurred())
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	Expect(err).ToNot(HaveOccurred())

	return (&ReconcilePerconaServerMongoDB{
		client:                 k8sClient,
		apiReader:              k8sClient,
		scheme:                 k8sClient.Scheme(),
		crons:                  NewCronRegistry(),
		lockers:                newLockStore(),
		clientcmd:              cli,
		discovery:              dc,
		restConfig:             cfg,
		newPBM:                 backup.NewPBM,
		newCertManagerCtrlFunc: tls.NewCertManagerController,
		recorder:               &events.FakeRecorder{},
		pvcUsageBackoff:        testPVCUsageBackoff,
		podRestartPoll:         testPodRestartPoll,
		serverVersion: &version.ServerVersion{
			Platform: version.PlatformKubernetes,
		},
	})
}

func readDefaultCR(name, namespace string) (*psmdbv1.PerconaServerMongoDB, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "cr.yaml"))
	if err != nil {
		return nil, err
	}

	cr := &psmdbv1.PerconaServerMongoDB{}

	if err := yaml.Unmarshal(data, cr); err != nil {
		return nil, err
	}

	cr.Name = name
	cr.Namespace = namespace
	cr.Spec.Image = "percona/percona-server-mongodb:sometag"
	cr.Spec.Backup.Image = "percona/percona-backup-mongodb:sometag"
	cr.Spec.LogCollector.Image = "percona/fluentbit:sometag"
	cr.Spec.InitImage = "percona/percona-server-mongodb-operator:sometag"
	return cr, nil
}

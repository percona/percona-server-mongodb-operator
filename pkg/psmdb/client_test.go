package psmdb

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	mcsv1alpha1 "sigs.k8s.io/mcs-api/pkg/apis/v1alpha1"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

func TestMongoConfigURIFromReplsetAddrs(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		dnsMode         api.DNSMode
		rsExposed       bool
		mcsEnabled      bool
		serviceImported bool
		replsetSize     int32
		expectedURI     string
		expectedSRVURI  string
	}{
		"service mesh": {
			dnsMode:        api.DNSModeServiceMesh,
			expectedURI:    "mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.database.svc.cluster.local:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI: "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"internal": {
			dnsMode:        api.DNSModeInternal,
			expectedURI:    "mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.cluster-rs0.database.svc.cluster.local:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI: "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"internal multiple hosts": {
			dnsMode:        api.DNSModeInternal,
			replsetSize:    3,
			expectedURI:    "mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.cluster-rs0.database.svc.cluster.local:27017,cluster-rs0-1.cluster-rs0.database.svc.cluster.local:27017,cluster-rs0-2.cluster-rs0.database.svc.cluster.local:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI: "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"internal MCS service not imported": {
			dnsMode:        api.DNSModeInternal,
			rsExposed:      true,
			mcsEnabled:     true,
			expectedURI:    "mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.cluster-rs0.database.svc.cluster.local:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI: "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"internal MCS service imported": {
			dnsMode:         api.DNSModeInternal,
			rsExposed:       true,
			mcsEnabled:      true,
			serviceImported: true,
			expectedURI:     "mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.database.svc.clusterset.local:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI:  "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"external not exposed": {
			dnsMode:        api.DNSModeExternal,
			expectedURI:    "mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.cluster-rs0.database.svc.cluster.local:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI: "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"external exposed": {
			dnsMode:        api.DNSModeExternal,
			rsExposed:      true,
			expectedURI:    "mongodb://app-user:p%40ss%2Fword@10.0.0.10:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI: "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"external MCS service not imported": {
			dnsMode:        api.DNSModeExternal,
			rsExposed:      true,
			mcsEnabled:     true,
			expectedURI:    "mongodb://app-user:p%40ss%2Fword@10.0.0.10:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI: "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"external MCS service imported": {
			dnsMode:         api.DNSModeExternal,
			rsExposed:       true,
			mcsEnabled:      true,
			serviceImported: true,
			expectedURI:     "mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.database.svc.clusterset.local:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI:  "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
		"default": {
			dnsMode:        api.DNSMode("unsupported"),
			expectedURI:    "mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.cluster-rs0.database.svc.cluster.local:27017/?authSource=application&replicaSet=rs0",
			expectedSRVURI: "mongodb+srv://app-user:p%40ss%2Fword@cluster-rs0.database.svc.cluster.local/?authSource=application&replicaSet=rs0",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := clientTestCluster()
			cr.Spec.ClusterServiceDNSMode = tt.dnsMode
			cr.Spec.MultiCluster = api.MultiCluster{
				Enabled:   tt.mcsEnabled,
				DNSSuffix: "svc.clusterset.local",
			}
			rs := cr.Spec.Replsets[0]
			if tt.replsetSize > 0 {
				rs.Size = tt.replsetSize
			}

			stsLabels := naming.RSLabels(cr, rs)
			stsLabels[naming.LabelKubernetesComponent] = naming.ComponentMongod
			objects := []client.Object{
				&appsv1.StatefulSet{
					Name:      "cluster-rs0",
					Namespace: cr.Namespace,
					Labels:    stsLabels,
				},
			}
			for i := range rs.Size {
				pod := clientTestPod(cr, fmt.Sprintf("cluster-rs0-%d", i), naming.RSLabels(cr, rs))
				pod.Labels[naming.LabelKubernetesComponent] = naming.ComponentMongod
				objects = append(objects, pod, &corev1.Service{
					Name:      pod.Name,
					Namespace: cr.Namespace,
					Spec: corev1.ServiceSpec{
						Type:      corev1.ServiceTypeClusterIP,
						ClusterIP: fmt.Sprintf("10.0.0.%d", 10+i),
						Ports: []corev1.ServicePort{
							{Name: "mongodb", Port: 27017},
						},
					},
				})
				if tt.serviceImported {
					objects = append(objects, &mcsv1alpha1.ServiceImport{
						Name:      pod.Name,
						Namespace: cr.Namespace,
					})
				}
			}

			cl := fake.NewClientBuilder().
				WithScheme(clientTestScheme(t)).
				WithObjects(objects...).
				Build()

			cfg, err := MongoConfig(
				t.Context(),
				cl,
				cr,
				tt.dnsMode,
				rs,
				clientTestCredentials(),
				tt.rsExposed,
			)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedURI, cfg.URI())
			assert.Equal(t, tt.expectedSRVURI, cfg.SRVURI("cluster-rs0.database.svc.cluster.local"))
		})
	}
}

func TestMongoConfigReturnsServiceImportLookupError(t *testing.T) {
	t.Parallel()

	for _, dnsMode := range []api.DNSMode{api.DNSModeInternal, api.DNSModeExternal} {
		t.Run(string(dnsMode), func(t *testing.T) {
			cr := clientTestCluster()
			cr.Spec.ClusterServiceDNSMode = dnsMode
			cr.Spec.MultiCluster.Enabled = true
			rs := cr.Spec.Replsets[0]
			pod := clientTestPod(cr, "cluster-rs0-0", naming.RSLabels(cr, rs))
			pod.Labels[naming.LabelKubernetesComponent] = naming.ComponentMongod

			stsLabels := naming.RSLabels(cr, rs)
			stsLabels[naming.LabelKubernetesComponent] = naming.ComponentMongod
			cl := fake.NewClientBuilder().
				WithScheme(clientTestScheme(t)).
				WithObjects(
					&appsv1.StatefulSet{
						Name:      "cluster-rs0",
						Namespace: cr.Namespace,
						Labels:    stsLabels,
					},
					pod,
				).
				Build()

			_, err := MongoConfig(
				t.Context(),
				serviceImportErrorClient{Client: cl},
				cr,
				dnsMode,
				rs,
				clientTestCredentials(),
				true,
			)
			require.EqualError(t, err,
				"get replset addr: failed to get external hostname for pod cluster-rs0-0: "+
					"check if service imported for cluster-rs0-0: service import lookup failed",
			)
		})
	}
}

func TestMongoConfigSkipsTerminatingPods(t *testing.T) {
	t.Parallel()

	cr := clientTestCluster()
	rs := cr.Spec.Replsets[0]
	rs.Size = 2

	stsLabels := naming.RSLabels(cr, rs)
	stsLabels[naming.LabelKubernetesComponent] = naming.ComponentMongod

	pod0 := clientTestPod(cr, "cluster-rs0-0", naming.RSLabels(cr, rs))
	pod0.Labels[naming.LabelKubernetesComponent] = naming.ComponentMongod

	pod1 := clientTestPod(cr, "cluster-rs0-1", naming.RSLabels(cr, rs))
	pod1.Labels[naming.LabelKubernetesComponent] = naming.ComponentMongod
	now := metav1.Now()
	pod1.DeletionTimestamp = &now
	pod1.Finalizers = []string{"test/finalizer"}

	cl := fake.NewClientBuilder().
		WithScheme(clientTestScheme(t)).
		WithObjects(
			&appsv1.StatefulSet{
				Name:      "cluster-rs0",
				Namespace: cr.Namespace,
				Labels:    stsLabels,
			},
			pod0,
			pod1,
		).
		Build()

	cfg, err := MongoConfig(
		t.Context(),
		cl,
		cr,
		api.DNSModeInternal,
		rs,
		clientTestCredentials(),
		false,
	)
	require.NoError(t, err)
	assert.Equal(t,
		"mongodb://app-user:p%40ss%2Fword@cluster-rs0-0.cluster-rs0.database.svc.cluster.local:27017/?authSource=application&replicaSet=rs0",
		cfg.URI(),
	)
}

func TestMongosConfigURIFromMongosAddrs(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		servicePerPod   bool
		exposeType      corev1.ServiceType
		useInternalAddr bool
		objects         func(*api.PerconaServerMongoDB) []client.Object
		expectedURI     string
	}{
		"shared service": {
			useInternalAddr: true,
			objects: func(cr *api.PerconaServerMongoDB) []client.Object {
				return []client.Object{clientTestMongosService(cr, naming.MongosServiceName(cr))}
			},
			expectedURI: "mongodb://app-user:p%40ss%2Fword@cluster-mongos.database.svc.cluster.local:27017/?authSource=application",
		},
		"service per pod": {
			servicePerPod:   true,
			useInternalAddr: true,
			objects: func(cr *api.PerconaServerMongoDB) []client.Object {
				labels := naming.MongosLabels(cr)
				return []client.Object{
					clientTestPod(cr, "cluster-mongos-0", labels),
					clientTestPod(cr, "cluster-mongos-1", labels),
					clientTestMongosService(cr, "cluster-mongos-0"),
					clientTestMongosService(cr, "cluster-mongos-1"),
				}
			},
			expectedURI: "mongodb://app-user:p%40ss%2Fword@cluster-mongos-0.database.svc.cluster.local:27017,cluster-mongos-1.database.svc.cluster.local:27017/?authSource=application",
		},
		"service per pod skips terminating pods": {
			servicePerPod:   true,
			useInternalAddr: true,
			objects: func(cr *api.PerconaServerMongoDB) []client.Object {
				labels := naming.MongosLabels(cr)
				pod0 := clientTestPod(cr, "cluster-mongos-0", labels)
				pod1 := clientTestPod(cr, "cluster-mongos-1", labels)
				now := metav1.Now()
				pod1.DeletionTimestamp = &now
				pod1.Finalizers = []string{"test/finalizer"}
				return []client.Object{
					pod0,
					pod1,
					clientTestMongosService(cr, "cluster-mongos-0"),
					clientTestMongosService(cr, "cluster-mongos-1"),
				}
			},
			expectedURI: "mongodb://app-user:p%40ss%2Fword@cluster-mongos-0.database.svc.cluster.local:27017/?authSource=application",
		},
		"load balancer internal address": {
			exposeType:      corev1.ServiceTypeLoadBalancer,
			useInternalAddr: true,
			objects: func(cr *api.PerconaServerMongoDB) []client.Object {
				svc := clientTestMongosService(cr, naming.MongosServiceName(cr))
				svc.Spec.Type = corev1.ServiceTypeLoadBalancer
				svc.Spec.ClusterIP = "10.0.0.20"
				return []client.Object{svc}
			},
			expectedURI: "mongodb://app-user:p%40ss%2Fword@cluster-mongos.database.svc.cluster.local:27017/?authSource=application",
		},
		"load balancer external address": {
			exposeType: corev1.ServiceTypeLoadBalancer,
			objects: func(cr *api.PerconaServerMongoDB) []client.Object {
				svc := clientTestMongosService(cr, naming.MongosServiceName(cr))
				svc.Spec.Type = corev1.ServiceTypeLoadBalancer
				svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{
					{Hostname: "mongos.example.com"},
				}
				return []client.Object{svc}
			},
			expectedURI: "mongodb://app-user:p%40ss%2Fword@mongos.example.com:27017/?authSource=application",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := clientTestCluster()
			cr.Spec.Sharding = api.Sharding{
				Enabled: true,
				Mongos: &api.MongosSpec{
					Expose: api.MongosExpose{
						ServicePerPod: tt.servicePerPod,
						Expose: api.Expose{
							ExposeType: tt.exposeType,
						},
					},
				},
			}
			cl := fake.NewClientBuilder().
				WithScheme(scheme.Scheme).
				WithObjects(tt.objects(cr)...).
				Build()

			cfg, err := MongosConfig(
				t.Context(),
				cl,
				cr,
				clientTestCredentials(),
				tt.useInternalAddr,
				tt.servicePerPod,
			)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedURI, cfg.URI())
		})
	}
}

func clientTestCluster() *api.PerconaServerMongoDB {
	return &api.PerconaServerMongoDB{
		Name:      "cluster",
		Namespace: "database",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion:               "1.20.0",
			ClusterServiceDNSMode:   api.DNSModeInternal,
			ClusterServiceDNSSuffix: "svc.cluster.local",
			TLS:                     &api.TLSSpec{Mode: api.TLSModeDisabled},
			Replsets: []*api.ReplsetSpec{
				{
					Name: "rs0",
					Size: 1,
				},
			},
		},
	}
}

func clientTestCredentials() Credentials {
	return Credentials{
		Username:   "app-user",
		Password:   "p@ss/word",
		AuthSource: "application",
	}
}

func clientTestPod(cr *api.PerconaServerMongoDB, name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		Name:      name,
		Namespace: cr.Namespace,
		Labels:    labels,
	}
}

func clientTestMongosService(cr *api.PerconaServerMongoDB, name string) *corev1.Service {
	return &corev1.Service{
		Name:      name,
		Namespace: cr.Namespace,
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{Name: "mongos", Port: 27017},
			},
		},
	}
}

func clientTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))
	require.NoError(t, mcsv1alpha1.Install(s))
	return s
}

type serviceImportErrorClient struct {
	client.Client
}

func (c serviceImportErrorClient) Get(
	ctx context.Context,
	key types.NamespacedName,
	obj client.Object,
	opts ...client.GetOption,
) error {
	if _, ok := obj.(*mcsv1alpha1.ServiceImport); ok {
		return errors.New("service import lookup failed")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestMongosCertCoversHosts(t *testing.T) {
	t.Parallel()

	caCert, caKey, err := tls.IssueCA()
	require.NoError(t, err)
	wildcardSAN := "*.cluster-mongos.database.svc.cluster.local"
	withoutPerPod, _, err := tls.IssueWithCA([]string{wildcardSAN}, caCert, caKey)
	require.NoError(t, err)
	withPerPod, _, err := tls.IssueWithCA([]string{
		wildcardSAN,
		"cluster-mongos-0.database.svc.cluster.local",
		"cluster-mongos-1.database.svc.cluster.local",
	}, caCert, caKey)
	require.NoError(t, err)

	tests := map[string]struct {
		tlsMode           api.TLSMode
		allowInvalidCerts bool
		userProvidedOnly  bool
		noServicePerPod   bool
		noPods            bool
		noServices        bool
		updateStrategy    appsv1.StatefulSetUpdateStrategyType
		cert              []byte
		outdatedPod       bool
		want              bool
		wantErr           bool
	}{
		"mongos runs a certificate with its per-pod hostnames": {
			tlsMode: api.TLSModeRequire,
			cert:    withPerPod,
			want:    true,
		},
		"mongos runs a certificate without its per-pod hostnames": {
			tlsMode: api.TLSModeRequire,
			cert:    withoutPerPod,
		},
		"a mongos runs a certificate older than the secret": {
			tlsMode:     api.TLSModeRequire,
			cert:        withPerPod,
			outdatedPod: true,
		},
		"hostname verification is disabled": {
			tlsMode:           api.TLSModeRequire,
			allowInvalidCerts: true,
			cert:              withoutPerPod,
			outdatedPod:       true,
			want:              true,
		},
		"TLS is disabled": {
			tlsMode:     api.TLSModeDisabled,
			outdatedPod: true,
			want:        true,
		},
		"a mongos runs an older certificate without per-pod services": {
			tlsMode:         api.TLSModeRequire,
			noServicePerPod: true,
			cert:            withoutPerPod,
			outdatedPod:     true,
			want:            true,
		},
		// nothing restarts mongos under OnDelete, so waiting would block the cluster indefinitely
		"OnDelete never restarts mongos": {
			tlsMode:        api.TLSModeRequire,
			updateStrategy: appsv1.OnDeleteStatefulSetStrategyType,
			cert:           withoutPerPod,
			outdatedPod:    true,
			want:           true,
		},
		"TLS secret is missing": {
			tlsMode: api.TLSModeRequire,
			wantErr: true,
		},
		// the operator never reissues it, so waiting would never end
		"user-provided certificate lacks the per-pod hostnames": {
			tlsMode:          api.TLSModeRequire,
			userProvidedOnly: true,
			cert:             withoutPerPod,
			wantErr:          true,
		},
		"mongos is scaled to zero": {
			tlsMode: api.TLSModeRequire,
			cert:    withoutPerPod,
			noPods:  true,
			want:    true,
		},
		// the reconcile creates the service, so MongosClient waits instead of dialing an empty host
		"per-pod service is missing": {
			tlsMode:    api.TLSModeRequire,
			cert:       withPerPod,
			noServices: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := clientTestCluster()
			// hostname verification is on from 1.24.0
			cr.Spec.CRVersion = version.Version()
			cr.Spec.Secrets = &api.SecretsSpec{SSL: "cluster-ssl"}
			cr.Spec.TLS = &api.TLSSpec{
				Mode:                     tt.tlsMode,
				AllowInvalidCertificates: new(tt.allowInvalidCerts),
			}
			cr.Spec.Sharding.Enabled = true
			cr.Spec.Sharding.Mongos = &api.MongosSpec{
				Size:   2,
				Expose: api.MongosExpose{ServicePerPod: !tt.noServicePerPod},
			}
			if tt.userProvidedOnly {
				cr.Spec.TLS.CertManagementPolicy = api.CertManagementUserProvidedOnly
			}
			cr.Spec.UpdateStrategy = api.SmartUpdateStatefulSetStrategyType
			if tt.updateStrategy != "" {
				cr.Spec.UpdateStrategy = tt.updateStrategy
			}

			var objs []client.Object
			hash := ""
			if tt.cert != nil {
				secret := &corev1.Secret{
					Name:      api.SSLSecretName(cr),
					Namespace: cr.Namespace,
					Data:      map[string][]byte{"tls.crt": tt.cert},
				}
				hash = tls.SecretHash(secret)
				objs = append(objs, secret)
			}
			for i := range cr.Spec.Sharding.Mongos.Size {
				if tt.noPods {
					break
				}
				pod := clientTestPod(cr, fmt.Sprintf("cluster-mongos-%d", i), naming.MongosLabels(cr))
				pod.Annotations = map[string]string{naming.AnnotationSSLHash: hash}
				if tt.outdatedPod && i == 0 {
					pod.Annotations[naming.AnnotationSSLHash] = "outdated-hash"
				}
				objs = append(objs, pod)
				if !tt.noServices {
					objs = append(objs, clientTestMongosService(cr, pod.Name))
				}
			}
			cl := fake.NewClientBuilder().WithScheme(clientTestScheme(t)).WithObjects(objs...).Build()

			got, err := mongosCertCoversHosts(t.Context(), cl, cr)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)

			if !tt.want {
				_, err := MongosClient(t.Context(), cl, cr, clientTestCredentials())
				require.ErrorIs(t, err, ErrMongosCertOutdated, "MongosClient must not dial mongos")
			}
		})
	}
}

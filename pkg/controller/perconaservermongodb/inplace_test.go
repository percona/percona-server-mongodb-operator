package perconaservermongodb

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"

	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

func TestOnlyResourcesDifferIgnoresInitContainers(t *testing.T) {
	tmpl := func(r corev1.ResourceRequirements) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "mongo-init", Resources: r}},
			Containers:     []corev1.Container{{Name: naming.ContainerMongod, Resources: r}},
		}}
	}
	a := tmpl(corev1.ResourceRequirements{Requests: rl("1", "2Gi")})
	b := tmpl(corev1.ResourceRequirements{Requests: rl("2", "4Gi")})

	assert.True(t, onlyResourcesDiffer(a, b, naming.ContainerMongod))
}

func TestManagedContainerConfigServer(t *testing.T) {
	assert.Equal(t, naming.ContainerMongod, managedContainer(naming.ComponentConfigSrv))
}

func TestResourcesApplied(t *testing.T) {
	t.Run("fractional memory limit reported in whole bytes", func(t *testing.T) {
		target := corev1.ResourceRequirements{
			Requests: rl("1", "2Gi"),
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: *resource.NewMilliQuantity(3435973836500, resource.DecimalSI),
			},
		}
		actual := corev1.ResourceRequirements{
			Requests: rl("1", "2Gi"),
			Limits:   rl("2", "3435973837"),
		}
		assert.True(t, resourcesApplied(actual, target))
	})

	t.Run("request defaulted from limit", func(t *testing.T) {
		target := corev1.ResourceRequirements{
			Requests: rl("", "2Gi"),
			Limits:   rl("2", "4Gi"),
		}
		actual := corev1.ResourceRequirements{
			Requests: rl("2", "2Gi"),
			Limits:   rl("2", "4Gi"),
		}
		assert.True(t, resourcesApplied(actual, target))
	})

	t.Run("different memory", func(t *testing.T) {
		target := corev1.ResourceRequirements{Requests: rl("1", "2Gi"), Limits: rl("2", "4Gi")}
		actual := corev1.ResourceRequirements{Requests: rl("1", "2Gi"), Limits: rl("2", "3Gi")}
		assert.False(t, resourcesApplied(actual, target))
	})
}

func TestRevisionTemplateReadsFromAPIReader(t *testing.T) {
	tmpl := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: naming.ContainerMongod}}}}
	raw, err := json.Marshal(map[string]any{"spec": map[string]any{"template": tmpl}})
	require.NoError(t, err)
	rev := &appsv1.ControllerRevision{
		Name: "rs0-abc", Namespace: "ns",
		Data: runtime.RawExtension{Raw: raw},
	}

	// The cached client has not seen the new revision yet.
	r := buildFakeClient()
	r.apiReader = fake.NewClientBuilder().WithObjects(rev).Build()

	got, err := r.revisionTemplate(context.Background(), "ns", "rs0-abc")
	require.NoError(t, err)
	assert.Equal(t, naming.ContainerMongod, got.Spec.Containers[0].Name)
}

// A user who sets spec.vpa.inPlaceResize and still sees pods restart has no way
// to find out why: the CR is accepted, the cluster looks healthy, and the
// operator logs nothing. These cases name the unmet precondition instead.
func TestInPlaceDisabledReasonNamesThePrecondition(t *testing.T) {
	base := func() *api.PerconaServerMongoDB {
		return &api.PerconaServerMongoDB{
			Spec: api.PerconaServerMongoDBSpec{
				CRVersion:      "1.24.0",
				UpdateStrategy: api.SmartUpdateStatefulSetStrategyType,
				VPA: &api.VPASpec{
					Enabled:       true,
					UpdateMode:    api.VPAUpdateModeAuto,
					InPlaceResize: true,
				},
			},
		}
	}

	tests := []struct {
		name     string
		mutate   func(*api.PerconaServerMongoDB)
		contains string
	}{
		{
			name:     "crVersion below 1.24.0",
			mutate:   func(cr *api.PerconaServerMongoDB) { cr.Spec.CRVersion = "1.23.0" },
			contains: "crVersion",
		},
		{
			name:     "updateStrategy is not SmartUpdate",
			mutate:   func(cr *api.PerconaServerMongoDB) { cr.Spec.UpdateStrategy = "RollingUpdate" },
			contains: "SmartUpdate",
		},
		{
			name:     "updateMode is Off",
			mutate:   func(cr *api.PerconaServerMongoDB) { cr.Spec.VPA.UpdateMode = api.VPAUpdateModeOff },
			contains: "updateMode",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := base()
			tt.mutate(cr)
			reason := inPlaceDisabledReason(cr)
			assert.Contains(t, reason, tt.contains,
				"the reason must name the setting the user has to change")
			assert.NotEqual(t, "in-place resize is disabled", reason,
				"a generic reason leaves the user no better off than silence")
		})
	}
}

func TestInPlaceDisabledReasonMentionsTheDeclaredCRVersion(t *testing.T) {
	cr := &api.PerconaServerMongoDB{
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion:      "1.23.0",
			UpdateStrategy: api.SmartUpdateStatefulSetStrategyType,
			VPA: &api.VPASpec{
				Enabled:       true,
				UpdateMode:    api.VPAUpdateModeAuto,
				InPlaceResize: true,
			},
		},
	}
	reason := inPlaceDisabledReason(cr)
	assert.Contains(t, reason, "1.23.0", "name the version the cluster actually declares")
	assert.Contains(t, reason, "1.24.0", "name the version it needs")
}

func TestVPAContainerForPod(t *testing.T) {
	cr := &api.PerconaServerMongoDB{Name: "some-name", Namespace: "ns"}
	cr.Spec.CRVersion = version.Version()
	vol := &api.VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	rs := &api.ReplsetSpec{Name: "rs0", Instances: []api.InstanceSpec{
		{Name: "hot", Replicas: 3, VolumeSpec: vol},
		{Name: "arb", Replicas: 1,
			RSConfig: &api.MemberConfigSpec{ArbiterOnly: new(true), Votes: new(int32(1)), Priority: new(int32(0))}},
	}}

	pod := func(component string) *corev1.Pod {
		return &corev1.Pod{
			Labels: map[string]string{naming.LabelKubernetesComponent: component}}
	}

	got, err := vpaContainerForPod(cr, rs, pod("hot"))
	require.NoError(t, err)
	assert.Equal(t, naming.ContainerMongod, got, "a custom group's component label is its name, not mongod")

	got, err = vpaContainerForPod(cr, rs, pod("arb"))
	require.NoError(t, err)
	assert.Empty(t, got, "arbiters are not managed by VPA")

	got, err = vpaContainerForPod(cr, nil, pod(naming.ComponentMongos))
	require.NoError(t, err)
	assert.Equal(t, naming.ContainerMongos, got)
}

// Kubernetes < 1.33, and 1.33+ with InPlacePodVerticalScaling off, do not
// serve pods/resize; OpenShift is detected the same way.
func TestPlanInPlaceResizeChecksPodsResize(t *testing.T) {
	t.Parallel()

	cpu := func(v string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(v)}}
	}
	revision := func(name string, res corev1.ResourceRequirements) *appsv1.ControllerRevision {
		tmpl := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: naming.ContainerMongod, Resources: res}}}}
		raw, err := json.Marshal(map[string]any{"spec": map[string]any{"template": tmpl}})
		require.NoError(t, err)
		return &appsv1.ControllerRevision{Name: name, Namespace: "ns", Data: runtime.RawExtension{Raw: raw}}
	}
	cr := &api.PerconaServerMongoDB{
		Name: "c", Namespace: "ns",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion:      "1.24.0",
			UpdateStrategy: api.SmartUpdateStatefulSetStrategyType,
			VPA:            &api.VPASpec{Enabled: true, UpdateMode: api.VPAUpdateModeAuto, InPlaceResize: true},
		},
	}
	pod := &corev1.Pod{
		Name: "c-rs0-0", Namespace: "ns", Labels: map[string]string{
			naming.LabelKubernetesComponent: naming.ComponentMongod,
			"controller-revision-hash":      "old",
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: naming.ContainerMongod, Resources: cpu("100m")}}},
	}

	tests := map[string]struct {
		discovery   discovery.DiscoveryInterfaceWithContext
		noRevisions bool
		wantPlan    bool
		wantReason  string
		wantErr     bool
	}{
		"served": {
			discovery: fakeDiscovery(true),
			wantPlan:  true,
		},
		"not served": {
			discovery:  fakeDiscovery(false),
			wantReason: "the API server does not serve pods/resize",
		},
		"not served, checked before revisions": {
			discovery:   fakeDiscovery(false),
			noRevisions: true,
			wantReason:  "the API server does not serve pods/resize",
		},
		"discovery fails": {
			discovery: &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}},
			wantErr:   true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := buildFakeClient()
			b := fake.NewClientBuilder()
			if !tt.noRevisions {
				b = b.WithObjects(revision("old", cpu("100m")), revision("new", cpu("200m")))
			}
			r.apiReader = b.Build()
			r.discovery = tt.discovery

			plan, reason, err := r.planInPlaceResize(t.Context(), cr, &api.ReplsetSpec{Name: "rs0"}, "new", pod.DeepCopy())
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, plan)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPlan, plan != nil)
			assert.Contains(t, reason, tt.wantReason)
		})
	}
}

func TestResizeServedCachesOnlySuccess(t *testing.T) {
	t.Parallel()

	d := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	r := buildFakeClient()
	r.discovery = d

	_, err := r.resizeServed(t.Context())
	require.Error(t, err)

	d.Resources = fakeDiscovery(true).(*fakediscovery.FakeDiscovery).Resources
	for range 2 {
		served, err := r.resizeServed(t.Context())
		require.NoError(t, err)
		assert.True(t, served)
	}
	assert.Len(t, d.Actions(), 2, "the error is retried, the success is cached")
}

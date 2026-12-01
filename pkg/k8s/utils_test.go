package k8s

import (
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

func TestHasStatefulSetChanged(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		generation         int64
		observedGeneration int64
		updateRevision     string
		podRevisions       []string
		want               bool
	}{
		"pods on the update revision": {
			generation: 2, observedGeneration: 2, updateRevision: "rev-2",
			podRevisions: []string{"rev-2", "rev-2"},
			want:         false,
		},
		"pod on an older revision": {
			generation: 2, observedGeneration: 2, updateRevision: "rev-2",
			podRevisions: []string{"rev-2", "rev-1"},
			want:         true,
		},
		// The template was written again before the controller saw it: pods match a revision that is
		// already outdated.
		"status not observed yet": {
			generation: 3, observedGeneration: 2, updateRevision: "rev-2",
			podRevisions: []string{"rev-2", "rev-2"},
			want:         true,
		},
		"no update revision": {
			generation: 1, observedGeneration: 0,
			podRevisions: []string{"rev-1"},
			want:         false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sts := &appsv1.StatefulSet{
				Generation: tc.generation,
				Labels:     map[string]string{naming.LabelKubernetesComponent: "mongod"},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: tc.observedGeneration,
					UpdateRevision:     tc.updateRevision,
				},
			}

			pods := &corev1.PodList{}
			for _, rev := range tc.podRevisions {
				pods.Items = append(pods.Items, corev1.Pod{Labels: map[string]string{
					naming.LabelKubernetesComponent: "mongod",
					"controller-revision-hash":      rev,
				}})
			}

			assert.Equal(t, tc.want, HasStatefulSetChanged(sts, pods))
		})
	}
}

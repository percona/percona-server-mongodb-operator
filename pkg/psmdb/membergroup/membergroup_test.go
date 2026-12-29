package membergroup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
)

func TestGroupDesiredPods(t *testing.T) {
	pod := func(name string) corev1.Pod {
		return corev1.Pod{Name: name}
	}

	all := []corev1.Pod{
		pod("cluster1-rs0-0"),
		pod("cluster1-rs0-1"),
		pod("cluster1-rs0-2"),
		pod("cluster1-rs0-10"),
	}

	tests := map[string]struct {
		pods     []corev1.Pod
		replicas int32
		want     []string
	}{
		"zero keeps nothing": {
			pods: all, replicas: 0, want: []string{},
		},
		"one keeps the lowest ordinal": {
			pods: all, replicas: 1, want: []string{"cluster1-rs0-0"},
		},
		"three keeps ordinals 0 to 2": {
			pods: all, replicas: 3,
			want: []string{"cluster1-rs0-0", "cluster1-rs0-1", "cluster1-rs0-2"},
		},
		"eleven keeps the double-digit ordinal too": {
			pods: all, replicas: 11,
			want: []string{"cluster1-rs0-0", "cluster1-rs0-1", "cluster1-rs0-2", "cluster1-rs0-10"},
		},
		"a name with no ordinal is dropped": {
			pods: []corev1.Pod{pod("cluster1-rs0"), pod("cluster1-rs0-0")}, replicas: 3,
			want: []string{"cluster1-rs0-0"},
		},
		"a non-numeric suffix is dropped": {
			pods: []corev1.Pod{pod("cluster1-rs0-abc"), pod("cluster1-rs0-0")}, replicas: 3,
			want: []string{"cluster1-rs0-0"},
		},
		"input order is preserved, not sorted": {
			// The caller sorts before filtering; this must not reorder.
			pods: []corev1.Pod{pod("cluster1-rs0-2"), pod("cluster1-rs0-0")}, replicas: 3,
			want: []string{"cluster1-rs0-2", "cluster1-rs0-0"},
		},
		"no pods": {
			pods: nil, replicas: 3, want: []string{},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			g := Group{Replicas: tt.replicas}
			got := g.DesiredPods(tt.pods)

			names := make([]string, 0, len(got))
			for i := range got {
				names = append(names, got[i].Name)
			}
			assert.Equal(t, tt.want, names)
		})
	}
}

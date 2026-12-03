package k8s_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/percona/percona-server-mongodb-operator/pkg/k8s"
)

func TestPatchAnnotations(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		patch map[string]*string
		want  map[string]string
	}{
		"empty map changes nothing": {
			want: map[string]string{"kept": "1", "drop": "1", "added-later": "1"},
		},
		"nil value removes only that key": {
			patch: map[string]*string{"drop": nil, "new": new("1")},
			want:  map[string]string{"kept": "1", "added-later": "1", "new": "1"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stale := &corev1.ConfigMap{
				Name: "cm", Namespace: "ns",
				Annotations: map[string]string{"kept": "1", "drop": "1"},
			}
			cl := fake.NewClientBuilder().WithObjects(stale.DeepCopy()).Build()

			current := &corev1.ConfigMap{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(stale), current))
			current.Annotations["added-later"] = "1"
			require.NoError(t, cl.Update(t.Context(), current))

			require.NoError(t, k8s.PatchAnnotations(t.Context(), cl, stale, tt.patch))

			got := &corev1.ConfigMap{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(stale), got))
			assert.Equal(t, tt.want, got.Annotations)
		})
	}
}

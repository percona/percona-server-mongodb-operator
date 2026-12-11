package k8s_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/percona/percona-server-mongodb-operator/pkg/k8s"
)

func TestPatchAnnotations(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		patch map[string]*string
		want  map[string]string
	}{
		"nil map changes nothing": {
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

func TestPatchAnnotationsIgnoresStaleCache(t *testing.T) {
	t.Parallel()

	stored := &corev1.ConfigMap{
		Name: "cm", Namespace: "ns",
		Annotations: map[string]string{"kept": "1", "drop": "1"},
	}
	cached := stored.DeepCopy()
	cached.Annotations = map[string]string{"kept": "1"}

	server := fake.NewClientBuilder().WithObjects(stored).Build()
	cl := interceptor.NewClient(server, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cm, ok := obj.(*corev1.ConfigMap); ok {
				cached.DeepCopyInto(cm)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	require.NoError(t, k8s.PatchAnnotations(t.Context(), cl, cached, map[string]*string{"drop": nil}))

	got := &corev1.ConfigMap{}
	require.NoError(t, server.Get(t.Context(), client.ObjectKeyFromObject(stored), got))
	assert.Equal(t, map[string]string{"kept": "1"}, got.Annotations)
}

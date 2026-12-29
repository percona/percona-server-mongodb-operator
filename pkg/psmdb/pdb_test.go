package psmdb

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

func TestPodDisruptionBudgetSelector(t *testing.T) {
	t.Parallel()

	cr := &api.PerconaServerMongoDB{Name: "cr", Namespace: "ns"}
	rs := &api.ReplsetSpec{Name: "rs0"}
	spec := &api.PodDisruptionBudgetSpec{MaxUnavailable: new(intstr.FromInt32(1))}

	customGroup := naming.RSLabels(cr, rs)
	customGroup[naming.LabelKubernetesComponent] = "hot"

	t.Run("the replset PDB selects its members but not search pods", func(t *testing.T) {
		pdb := PodDisruptionBudget(spec, "cr-rs0", "ns", naming.RSLabels(cr, rs), naming.ComponentSearch)

		selector, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
		require.NoError(t, err)

		for name, ls := range map[string]map[string]string{
			"mongod":         naming.GroupLabels(cr, rs, api.ReservedGroupMongod),
			"arbiter":        naming.GroupLabels(cr, rs, api.ReservedGroupArbiter),
			"nonVoting":      naming.GroupLabels(cr, rs, api.ReservedGroupNonVoting),
			"hidden":         naming.GroupLabels(cr, rs, api.ReservedGroupHidden),
			"instance group": customGroup,
		} {
			assert.True(t, selector.Matches(labels.Set(ls)), "%s pods must be covered", name)
		}
		assert.False(t, selector.Matches(labels.Set(naming.SearchLabels(cr, rs))),
			"search pods are not members and must not use up the budget")

		assert.Equal(t, naming.RSLabels(cr, rs), pdb.Labels, "the PDB's own labels are unchanged")
	})

	t.Run("without exclusions the selector is the labels alone", func(t *testing.T) {
		ls := naming.MongosLabels(cr)
		pdb := PodDisruptionBudget(spec, "cr-mongos", "ns", maps.Clone(ls))

		assert.Equal(t, ls, pdb.Spec.Selector.MatchLabels)
		assert.Empty(t, pdb.Spec.Selector.MatchExpressions)
	})
}

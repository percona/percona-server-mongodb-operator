package psmdb

import (
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

// PodDisruptionBudget builds a PDB over the pods carrying labels. Pods whose
// component label is one of excludeComponents are left out of it, so they
// neither count towards the budget nor use it up.
func PodDisruptionBudget(spec *api.PodDisruptionBudgetSpec, name, namespace string, labels map[string]string, excludeComponents ...string) *policyv1.PodDisruptionBudget {
	selector := &metav1.LabelSelector{
		MatchLabels: labels,
	}
	if len(excludeComponents) > 0 {
		selector.MatchExpressions = []metav1.LabelSelectorRequirement{{
			Key:      naming.LabelKubernetesComponent,
			Operator: metav1.LabelSelectorOpNotIn,
			Values:   excludeComponents,
		}}
	}

	return &policyv1.PodDisruptionBudget{
		APIVersion: "policy/v1",
		Kind:       "PodDisruptionBudget",
		Name:       name,
		Namespace:  namespace,
		Labels:     labels,
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable:   spec.MinAvailable,
			MaxUnavailable: spec.MaxUnavailable,
			Selector:       selector,
		},
	}
}

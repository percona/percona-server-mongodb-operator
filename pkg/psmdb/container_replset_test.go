package psmdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

// TestReplSetNameFromStatefulSet checks that ReplSetNameFromStatefulSet reads
// back the replica set name that container writes into the mongod arguments.
func TestReplSetNameFromStatefulSet(t *testing.T) {
	t.Parallel()

	allowInvalidCerts := true
	cr := &psmdbv1.PerconaServerMongoDB{
		Spec: psmdbv1.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			Secrets:   &psmdbv1.SecretsSpec{Users: "some-users"},
			TLS: &psmdbv1.TLSSpec{
				Mode:                     psmdbv1.TLSModePrefer,
				AllowInvalidCertificates: &allowInvalidCerts,
			},
		},
	}

	tests := map[string]struct {
		configuration psmdbv1.MongoConfiguration
		want          string
	}{
		"custom replSetName": {
			configuration: "replication:\n  replSetName: application-rs\n",
			want:          "application-rs",
		},
		"no custom replSetName": {
			want: "rs0",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, err := container(t.Context(), cr, containerFnParams{
				replset: &psmdbv1.ReplsetSpec{
					Name:          "rs0",
					Configuration: tt.configuration,
					Storage:       &psmdbv1.MongodSpecStorage{},
				},
				name:          naming.ContainerMongod,
				livenessProbe: &psmdbv1.LivenessProbeExtended{},
			})
			require.NoError(t, err)

			sts := stsWithContainers(naming.ComponentMongod, corev1.Container{Name: "backup-agent"}, c)
			assert.Equal(t, tt.want, ReplSetNameFromStatefulSet(sts, "fallback"))
		})
	}
}

func TestReplSetNameFromStatefulSetArgs(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		sts  *appsv1.StatefulSet
		want string
	}{
		"config server": {
			sts:  stsWithContainers(naming.ComponentConfigSrv, corev1.Container{Name: naming.ContainerMongod, Args: []string{"--replSet=application-cfg"}}),
			want: "application-cfg",
		},
		"arbiter container": {
			sts:  stsWithContainers(naming.ComponentArbiter, corev1.Container{Name: naming.ContainerArbiter, Args: []string{"--replSet=application-rs"}}),
			want: "application-rs",
		},
		"empty argument": {
			sts:  stsWithContainers(naming.ComponentMongod, corev1.Container{Name: naming.ContainerMongod, Args: []string{"--replSet="}}),
			want: "fallback",
		},
		"no argument": {
			sts:  stsWithContainers(naming.ComponentMongod, corev1.Container{Name: naming.ContainerMongod, Args: []string{"--bind_ip_all"}}),
			want: "fallback",
		},
		"argument only in a sidecar": {
			sts: stsWithContainers(naming.ComponentMongod,
				corev1.Container{Name: "sidecar", Args: []string{"--replSet=other"}},
				corev1.Container{Name: naming.ContainerMongod, Args: []string{"--bind_ip_all"}},
			),
			want: "fallback",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, ReplSetNameFromStatefulSet(tt.sts, "fallback"))
		})
	}
}

func stsWithContainers(component string, containers ...corev1.Container) *appsv1.StatefulSet {
	sts := &appsv1.StatefulSet{}
	sts.Labels = map[string]string{naming.LabelKubernetesComponent: component}
	sts.Spec.Template.Spec.Containers = containers
	return sts
}

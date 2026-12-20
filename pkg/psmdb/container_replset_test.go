package psmdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

// TestReplSetNameFromStatefulSet checks that ReplSetNameFromStatefulSet reads
// back the replica set name that container writes into the mongod arguments.
func TestReplSetNameFromStatefulSet(t *testing.T) {
	t.Parallel()

	allowInvalidCerts := true
	cr := &api.PerconaServerMongoDB{
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: version.Version(),
			Secrets:   &api.SecretsSpec{Users: "some-users"},
			TLS: &api.TLSSpec{
				Mode:                     api.TLSModePrefer,
				AllowInvalidCertificates: &allowInvalidCerts,
			},
		},
	}

	tests := map[string]struct {
		configuration api.MongoConfiguration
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
				replset: &api.ReplsetSpec{
					Name:          "rs0",
					Configuration: tt.configuration,
					Storage:       &api.MongodSpecStorage{},
				},
				name:          naming.ContainerMongod,
				livenessProbe: &api.LivenessProbeExtended{},
			})
			require.NoError(t, err)

			sts := &appsv1.StatefulSet{}
			sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "backup-agent"}, c}

			got, ok := ReplSetNameFromStatefulSet(sts)
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("no replSet argument", func(t *testing.T) {
		t.Parallel()

		sts := &appsv1.StatefulSet{}
		sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: naming.ContainerMongod, Args: []string{"--bind_ip_all"}}}

		_, ok := ReplSetNameFromStatefulSet(sts)
		assert.False(t, ok)
	})
}

package backup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-backup-mongodb/pbm/compress"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

func TestBackupFromTaskCompression(t *testing.T) {
	t.Parallel()

	cr := &api.PerconaServerMongoDB{
		Name: "cluster", Namespace: "ns",
		Spec: api.PerconaServerMongoDBSpec{CRVersion: "1.26.0"},
	}
	bcp, err := BackupFromTask(cr, &api.BackupTaskSpec{
		Name:             "daily",
		StorageName:      "s3",
		CompressionType:  compress.CompressionTypeGZIP,
		CompressionLevel: new(6),
	})
	require.NoError(t, err)

	assert.Equal(t, compress.CompressionTypeGZIP, bcp.Spec.Compression)
	assert.Equal(t, new(6), bcp.Spec.CompressionLevel)
}

package perconaservermongodbrestore

import (
	"context"

	"github.com/pkg/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
)

// annotateRestoreBootstrap makes the cluster controller start each restored replset
// with only a majority of its voting members (see backup.RestoreBootstrapSize). It must
// run before the statefulsets are deleted, so they are not recreated with all members.
func (r *ReconcilePerconaServerMongoDBRestore) annotateRestoreBootstrap(ctx context.Context, cluster *psmdbv1.PerconaServerMongoDB) error {
	if !backup.RestoreBootstrapEnabled(cluster) {
		return nil
	}

	replsets := cluster.GetAllReplsets()
	names := make([]string, 0, len(replsets))
	for _, rs := range replsets {
		names = append(names, rs.Name)
	}
	value := backup.SetRestoreBootstrapReplsets(nil, names)[naming.AnnotationRestoreBootstrap]

	changed, err := r.annotateCluster(ctx, cluster, naming.AnnotationRestoreBootstrap, value)
	if err != nil {
		return errors.Wrap(err, "annotate cluster for restore bootstrap")
	}
	if changed {
		logf.FromContext(ctx).Info("Restored replsets will start with a majority of their voting members", "replsets", value)
	}
	return nil
}

// annotateCluster sets the annotation key to value on the cluster read from the API
// server. It returns false when the annotation already had that value.
func (r *ReconcilePerconaServerMongoDBRestore) annotateCluster(ctx context.Context, cluster *psmdbv1.PerconaServerMongoDB, key, value string) (bool, error) {
	changed := false
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		changed = false

		c := new(psmdbv1.PerconaServerMongoDB)
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(cluster), c); err != nil {
			return err
		}
		if v, ok := c.Annotations[key]; ok && v == value {
			return nil
		}

		orig := c.DeepCopy()
		if c.Annotations == nil {
			c.Annotations = make(map[string]string)
		}
		c.Annotations[key] = value

		if err := r.client.Patch(ctx, c, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

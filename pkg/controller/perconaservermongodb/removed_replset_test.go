package perconaservermongodb

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	mongoFake "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo/fake"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
)

// removedRSMongoProvider records how the operator connects to a removed replset
// and the shard names passed to removeShard.
type removedRSMongoProvider struct {
	userDBs        []string
	removeShardErr error

	dialedRS          *psmdbv1.ReplsetSpec
	dialedReplSetName string
	dialedReplsets    []string
	removedShards     []string
}

func (p *removedRSMongoProvider) Mongo(_ context.Context, _ *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec, _ psmdbv1.SystemUserRole, opts ...mongo.ConfigOption) (mongo.Client, error) {
	// Apply the options the way mongo.Dial does, on top of the replset name the
	// production config takes from rs.
	conf := mongo.DialConfig{ReplSetName: rs.Name}
	for _, opt := range opts {
		opt(&conf)
	}
	p.dialedRS = rs
	p.dialedReplsets = append(p.dialedReplsets, rs.Name)
	p.dialedReplSetName = conf.ReplSetName
	return &removedRSClient{Client: mongoFake.NewClient(), p: p}, nil
}

func (p *removedRSMongoProvider) Mongos(_ context.Context, _ *psmdbv1.PerconaServerMongoDB, _ psmdbv1.SystemUserRole, _ ...mongo.ConfigOption) (mongo.Client, error) {
	return &removedRSClient{Client: mongoFake.NewClient(), p: p}, nil
}

func (p *removedRSMongoProvider) Standalone(_ context.Context, _ *psmdbv1.PerconaServerMongoDB, _ psmdbv1.SystemUserRole, _ string, _ bool, _ ...mongo.ConfigOption) (mongo.Client, error) {
	return mongoFake.NewClient(), nil
}

type removedRSClient struct {
	mongo.Client
	p *removedRSMongoProvider
}

func (c *removedRSClient) ListDBs(_ context.Context) (mongo.DBList, error) {
	list := mongo.DBList{}
	for _, name := range append([]string{"admin", "config", "local"}, c.p.userDBs...) {
		list.DBs = append(list.DBs, struct {
			Name string `bson:"name" json:"name"`
		}{Name: name})
	}
	return list, nil
}

func (c *removedRSClient) RemoveShard(_ context.Context, shard string) (mongo.ShardRemoveResp, error) {
	c.p.removedShards = append(c.p.removedShards, shard)
	if c.p.removeShardErr != nil {
		return mongo.ShardRemoveResp{}, c.p.removeShardErr
	}
	return mongo.ShardRemoveResp{State: mongo.ShardRemoveCompleted}, nil
}

// TestDeleteRemovedReplsetSTS covers issue #2793: when a replset is removed from
// the CR, the operator must connect to it and remove its shard with the replica
// set name MongoDB runs with, which is the custom replication.replSetName if one
// was set. A replset that still holds user data must be kept.
func TestDeleteRemovedReplsetSTS(t *testing.T) {
	const customName = "replication:\n  replSetName: application-rs\n"

	tests := map[string]struct {
		configuration  psmdbv1.MongoConfiguration
		sharded        bool
		nonVoting      bool
		arbiter        bool
		userDBs        []string
		removeShardErr error
		deleteErr      error

		wantReplSetName string
		wantPort        int32
		wantErr         string
		wantShards      []string
		wantDeleted     bool
	}{
		"custom replSetName": {
			configuration:   customName,
			sharded:         true,
			wantReplSetName: "application-rs",
			wantPort:        27017,
			wantShards:      []string{"application-rs"},
			wantDeleted:     true,
		},
		"custom replSetName and port": {
			configuration:   "net:\n  port: 27018\n" + customName,
			sharded:         true,
			wantReplSetName: "application-rs",
			wantPort:        27018,
			wantShards:      []string{"application-rs"},
			wantDeleted:     true,
		},
		"no custom replSetName": {
			sharded:         true,
			wantReplSetName: "rs0",
			wantPort:        27017,
			wantShards:      []string{"rs0"},
			wantDeleted:     true,
		},
		"non-voting member": {
			configuration:   customName,
			sharded:         true,
			nonVoting:       true,
			wantReplSetName: "application-rs",
			wantPort:        27017,
			wantShards:      []string{"application-rs"},
			wantDeleted:     true,
		},
		"arbiter": {
			configuration:   customName,
			sharded:         true,
			arbiter:         true,
			wantReplSetName: "application-rs",
			wantPort:        27017,
			wantShards:      []string{"application-rs"},
			wantDeleted:     true,
		},
		"not sharded": {
			configuration:   customName,
			wantReplSetName: "application-rs",
			wantPort:        27017,
			wantDeleted:     true,
		},
		"user data is kept": {
			configuration:   customName,
			sharded:         true,
			userDBs:         []string{"app"},
			wantReplSetName: "application-rs",
			wantPort:        27017,
			wantErr:         "non system db found: app",
		},
		"remove shard fails": {
			configuration:   customName,
			sharded:         true,
			removeShardErr:  errors.New("shard is busy"),
			wantReplSetName: "application-rs",
			wantPort:        27017,
			wantErr:         "remove shard application-rs",
			wantShards:      []string{"application-rs"},
		},
		"delete fails": {
			configuration:   customName,
			deleteErr:       errors.New("api is down"),
			wantReplSetName: "application-rs",
			wantPort:        27017,
			wantErr:         "delete statefulset removed-rs-cr-rs0",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			const ns = "removed-rs"

			cr, err := readDefaultCR("removed-rs-cr", ns)
			require.NoError(t, err)
			cr.Spec.Replsets[0].Configuration = tt.configuration
			if tt.nonVoting {
				cr.Spec.Replsets[0].NonVoting.Enabled = true
				cr.Spec.Replsets[0].NonVoting.Size = 1
			}
			if tt.arbiter {
				cr.Spec.Replsets[0].Size = 4
				cr.Spec.Replsets[0].Arbiter.Enabled = true
				cr.Spec.Replsets[0].Arbiter.Size = 1
			}
			require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))

			// Build the rs0 StatefulSet with the real spec builder, as the operator
			// created it before rs0 was removed from the CR.
			oldRS := cr.Spec.Replset("rs0")
			objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)
			if tt.configuration != "" {
				objs = append(objs, &corev1.ConfigMap{
					Name:      naming.MongodCustomConfigName(cr, oldRS),
					Namespace: ns,
					Data:      map[string]string{"mongod.conf": string(oldRS.Configuration)},
				})
			}
			oldSTS, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, oldRS, naming.MongodLabels(cr, oldRS))
			require.NoError(t, err)
			stsObjs := []client.Object{oldSTS}
			if tt.nonVoting {
				nvSTS, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, oldRS, naming.NonVotingLabels(cr, oldRS))
				require.NoError(t, err)
				stsObjs = append(stsObjs, nvSTS)
			}
			if tt.arbiter {
				arbiterSTS, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, oldRS, naming.ArbiterLabels(cr, oldRS))
				require.NoError(t, err)
				stsObjs = append(stsObjs, arbiterSTS)
			}

			// Replace rs0 with rs1 in the CR, as in the issue.
			newRS := oldRS.DeepCopy()
			newRS.Name = "rs1"
			newRS.Configuration = ""
			newRS.NonVoting.Enabled = false
			newRS.Arbiter.Enabled = false
			cr.Spec.Replsets = []*psmdbv1.ReplsetSpec{newRS}
			cr.Spec.Sharding.Enabled = tt.sharded

			r := buildFakeClient(append([]client.Object{cr}, stsObjs...)...)
			if tt.deleteErr != nil {
				r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
					Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
						return tt.deleteErr
					},
				})
			}
			provider := &removedRSMongoProvider{userDBs: tt.userDBs, removeShardErr: tt.removeShardErr}
			r.mongoClientProvider = provider

			removed, err := r.getSTSForDeletionWithTheirRSDetails(ctx, cr)
			require.NoError(t, err)
			require.Len(t, removed, len(stsObjs))
			for _, rr := range removed {
				assert.Equal(t, "rs0", rr.rsName)
				assert.Equal(t, tt.wantReplSetName, rr.replSetName)
				assert.Equal(t, tt.wantPort, rr.rsPort)
			}

			// Reconcile deletes them in this order and stops at the first error.
			for _, rr := range removed {
				if err = r.deleteRemovedReplsetSTS(ctx, cr, rr); err != nil {
					break
				}
			}
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}

			require.NotNil(t, provider.dialedRS)
			assert.Equal(t, "rs0", provider.dialedRS.Name, "pods are looked up by the logical replset name")
			assert.Equal(t, tt.wantPort, provider.dialedRS.GetPort())
			assert.Equal(t, tt.wantReplSetName, provider.dialedReplSetName)

			// addShard registers the shard under the MongoDB replica set name,
			// so removeShard must use that name too.
			assert.Equal(t, tt.wantShards, provider.removedShards)

			for _, sts := range stsObjs {
				err = r.client.Get(ctx, client.ObjectKeyFromObject(sts), new(appsv1.StatefulSet))
				if tt.wantDeleted {
					assert.True(t, k8serrors.IsNotFound(err), "statefulset %s must be deleted, got %v", sts.GetName(), err)
				} else {
					assert.NoError(t, err, "statefulset %s must be kept", sts.GetName())
				}
			}
		})
	}
}

// TestDeleteRemovedReplsetSTSKeepsConfigServer checks that the config server
// StatefulSet, which is not in spec.replsets, is never treated as a removed
// replset: it is not checked, not removed from the shards and not deleted, also
// when it has a custom replSetName or sharding is disabled.
func TestDeleteRemovedReplsetSTSKeepsConfigServer(t *testing.T) {
	tests := map[string]struct {
		sharded    bool
		wantShards []string
	}{
		"sharded": {
			sharded:    true,
			wantShards: []string{"application-rs"},
		},
		"sharding disabled": {},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			const ns = "removed-rs-cfg"

			cr, err := readDefaultCR("removed-rs-cfg-cr", ns)
			require.NoError(t, err)
			require.NotNil(t, cr.Spec.Sharding.ConfigsvrReplSet)
			cr.Spec.Sharding.Enabled = true
			cr.Spec.Replsets[0].Configuration = "replication:\n  replSetName: application-rs\n"
			cr.Spec.Sharding.ConfigsvrReplSet.Configuration = "replication:\n  replSetName: application-cfg\n"
			require.NoError(t, cr.CheckNSetDefaults(ctx, version.PlatformKubernetes))

			oldRS := cr.Spec.Replset("rs0")
			cfgRS := cr.Spec.Sharding.ConfigsvrReplSet
			objs := append([]client.Object{cr}, tlsSecrets(cr, nil)...)
			for _, rs := range []*psmdbv1.ReplsetSpec{oldRS, cfgRS} {
				objs = append(objs, &corev1.ConfigMap{
					Name:      naming.MongodCustomConfigName(cr, rs),
					Namespace: ns,
					Data:      map[string]string{"mongod.conf": string(rs.Configuration)},
				})
			}

			// Build both StatefulSets as reconcileStatefulSet does, which sets the
			// cfg component label for the config server.
			oldSTS, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, oldRS, naming.MongodLabels(cr, oldRS))
			require.NoError(t, err)
			cfgLabels := naming.MongodLabels(cr, cfgRS)
			cfgLabels[naming.LabelKubernetesComponent] = naming.ComponentConfigSrv
			cfgSTS, err := buildFakeClient(objs...).getStatefulsetFromReplset(ctx, cr, cfgRS, cfgLabels)
			require.NoError(t, err)
			require.Equal(t, cr.Name+"-"+psmdbv1.ConfigReplSetName, cfgSTS.Name)
			require.Equal(t, "application-cfg", psmdb.ReplSetNameFromStatefulSet(cfgSTS, cfgRS.Name))

			// Replace rs0 with rs1 in the CR.
			newRS := oldRS.DeepCopy()
			newRS.Name = "rs1"
			newRS.Configuration = ""
			cr.Spec.Replsets = []*psmdbv1.ReplsetSpec{newRS}
			cr.Spec.Sharding.Enabled = tt.sharded

			r := buildFakeClient(cr, oldSTS, cfgSTS)
			provider := &removedRSMongoProvider{}
			r.mongoClientProvider = provider

			removed, err := r.getSTSForDeletionWithTheirRSDetails(ctx, cr)
			require.NoError(t, err)
			var removedNames []string
			for _, rr := range removed {
				removedNames = append(removedNames, rr.sts.Name+"/"+rr.replSetName)
			}
			require.Equal(t, []string{oldSTS.Name + "/application-rs"}, removedNames, "only rs0 is a removed replset")

			for _, rr := range removed {
				require.NoError(t, r.deleteRemovedReplsetSTS(ctx, cr, rr))
			}

			assert.Equal(t, []string{"rs0"}, provider.dialedReplsets, "the config server must not be checked for user data")
			assert.Equal(t, tt.wantShards, provider.removedShards, "the config server must not be removed from the shards")

			err = r.client.Get(ctx, client.ObjectKeyFromObject(oldSTS), new(appsv1.StatefulSet))
			assert.True(t, k8serrors.IsNotFound(err), "statefulset %s must be deleted, got %v", oldSTS.Name, err)
			assert.NoError(t, r.client.Get(ctx, client.ObjectKeyFromObject(cfgSTS), new(appsv1.StatefulSet)), "config server statefulset must be kept")
		})
	}
}

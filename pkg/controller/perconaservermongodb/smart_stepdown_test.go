package perconaservermongodb

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

type memberClient struct {
	mongo.Client

	cfg       mongo.RSConfig
	status    mongo.Status
	statusErr error
}

func (c *memberClient) ReadConfig(context.Context) (mongo.RSConfig, error) { return c.cfg, nil }
func (c *memberClient) RSStatus(context.Context) (mongo.Status, error) {
	return c.status, c.statusErr
}
func (c *memberClient) Disconnect(context.Context) error { return nil }

type memberClientProvider struct {
	MongoClientProvider

	members map[string]*memberClient
}

func (p *memberClientProvider) Standalone(_ context.Context, _ *api.PerconaServerMongoDB, _ api.SystemUserRole, host string, _ bool, _ ...mongo.ConfigOption) (mongo.Client, error) {
	c, ok := p.members[host]
	if !ok {
		return nil, errors.New("server selection timeout")
	}
	return c, nil
}

func selfIn(state mongo.MemberState) *memberClient {
	return &memberClient{status: mongo.Status{Members: []*mongo.Member{{Self: true, State: state}}}}
}

func TestCheckElectableSecondary(t *testing.T) {
	t.Parallel()

	primary := &memberClient{
		cfg: mongo.RSConfig{Members: mongo.ConfigMembers{
			{Host: "rs0-0", Priority: 1, Votes: 1},
			{Host: "rs0-1", Priority: 1, Votes: 1},
			{Host: "rs0-2", Priority: 1, Votes: 1},
			{Host: "hidden-0", Hidden: true, Votes: 1},
		}},
		status: mongo.Status{Members: []*mongo.Member{
			{Name: "rs0-0", State: mongo.MemberStatePrimary},
		}},
	}

	cases := []struct {
		name    string
		members map[string]*memberClient
		wantErr string
	}{
		{
			name: "one electable secondary is enough",
			members: map[string]*memberClient{
				"rs0-1": selfIn(mongo.MemberStateRecovering),
				"rs0-2": selfIn(mongo.MemberStateSecondary),
			},
		},
		{
			name: "broken hidden member does not block",
			members: map[string]*memberClient{
				"rs0-1": selfIn(mongo.MemberStateSecondary),
			},
		},
		{
			name: "no working electable secondary",
			members: map[string]*memberClient{
				"rs0-1":    selfIn(mongo.MemberStateRecovering),
				"rs0-2":    {statusErr: mongo.ErrInvalidReplsetConfig},
				"hidden-0": selfIn(mongo.MemberStateSecondary),
			},
			wantErr: "no electable member is a working secondary: rs0-1: RECOVERING; rs0-2: REMOVED",
		},
		{
			name: "unreachable and unreadable members",
			members: map[string]*memberClient{
				"rs0-2": {status: mongo.Status{Members: []*mongo.Member{{State: mongo.MemberStateSecondary}}}},
			},
			wantErr: "no electable member is a working secondary: rs0-1: state unknown; rs0-2: state unknown",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := &ReconcilePerconaServerMongoDB{mongoClientProvider: &memberClientProvider{members: tt.members}}

			err := r.checkElectableSecondary(t.Context(), &api.PerconaServerMongoDB{}, primary)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

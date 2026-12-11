package perconaservermongodb

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

func TestMemberStatusReason(t *testing.T) {
	t.Parallel()

	self := func(state mongo.MemberState) mongo.Status {
		return mongo.Status{
			MyState: state,
			Members: []*mongo.Member{{Name: "rs0-1", Self: true, State: state}},
		}
	}

	cases := []struct {
		name   string
		status mongo.Status
		want   string
	}{
		{name: "secondary", status: self(mongo.MemberStateSecondary)},
		{name: "removed", status: self(mongo.MemberStateRemoved), want: "REMOVED"},
		{name: "recovering", status: self(mongo.MemberStateRecovering), want: "RECOVERING"},
		{name: "primary", status: self(mongo.MemberStatePrimary), want: "PRIMARY"},
		{name: "down", status: self(mongo.MemberStateDown), want: "DOWN"},
		{name: "not in its own status", status: mongo.Status{MyState: mongo.MemberStateSecondary}, want: "not found"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := memberStatusReason("rs0-1", tt.status)
			if tt.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tt.want)
		})
	}
}

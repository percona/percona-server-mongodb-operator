package backup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

func TestRestoreBootstrapSize(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		rs       api.ReplsetSpec
		expected int32
		ok       bool
	}{
		"three members start two": {
			rs:       api.ReplsetSpec{Size: 3},
			expected: 2, ok: true,
		},
		"five members start three": {
			rs:       api.ReplsetSpec{Size: 5},
			expected: 3, ok: true,
		},
		"nine members, seven voters, start four": {
			rs:       api.ReplsetSpec{Size: 9},
			expected: 4, ok: true,
		},
		"single member is not capped": {
			rs: api.ReplsetSpec{Size: 1},
		},
		"two members are already a majority": {
			rs: api.ReplsetSpec{Size: 2},
		},
		"arbiter is held back": {
			rs:       api.ReplsetSpec{Size: 2, Arbiter: api.Arbiter{Enabled: true, Size: 1}},
			expected: 2, ok: true,
		},
		"hidden members are held back": {
			rs:       api.ReplsetSpec{Size: 3, Hidden: api.HiddenSpec{Enabled: true, Size: 2}},
			expected: 3, ok: true,
		},
		"disabled arbiter is not counted": {
			rs: api.ReplsetSpec{Size: 2, Arbiter: api.Arbiter{Size: 1}},
		},
		"non-voting members are not counted": {
			rs:       api.ReplsetSpec{Size: 3, NonVoting: api.NonVotingSpec{Enabled: true, Size: 3}},
			expected: 2, ok: true,
		},
		"mongod members alone are not a majority": {
			rs: api.ReplsetSpec{Size: 1, Arbiter: api.Arbiter{Enabled: true, Size: 1}},
		},
		"external voting member skips the bootstrap": {
			rs: api.ReplsetSpec{Size: 3, ExternalNodes: []*api.ExternalNode{{Host: "ext-0", Votes: 1, Priority: 1}}},
		},
		"external non-voting member is ignored": {
			rs:       api.ReplsetSpec{Size: 3, ExternalNodes: []*api.ExternalNode{{Host: "ext-0"}}},
			expected: 2, ok: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			size, ok := RestoreBootstrapSize(&tt.rs)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.expected, size)
		})
	}
}

func TestInRestoreBootstrap(t *testing.T) {
	t.Parallel()

	rs := &api.ReplsetSpec{Name: "rs0", Size: 3}

	tests := map[string]struct {
		crVersion   string
		annotations map[string]string
		rs          *api.ReplsetSpec
		expected    bool
	}{
		"listed": {
			crVersion:   "1.24.0",
			annotations: map[string]string{naming.AnnotationRestoreBootstrap: "cfg,rs0"},
			rs:          rs,
			expected:    true,
		},
		"not listed": {
			crVersion:   "1.24.0",
			annotations: map[string]string{naming.AnnotationRestoreBootstrap: "cfg"},
			rs:          rs,
		},
		"no annotations": {
			crVersion: "1.24.0",
			rs:        rs,
		},
		"older crVersion": {
			crVersion:   "1.23.0",
			annotations: map[string]string{naming.AnnotationRestoreBootstrap: "rs0"},
			rs:          rs,
		},
		"listed but no bootstrap needed": {
			crVersion:   "1.24.0",
			annotations: map[string]string{naming.AnnotationRestoreBootstrap: "rs0"},
			rs:          &api.ReplsetSpec{Name: "rs0", Size: 1},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := &api.PerconaServerMongoDB{Spec: api.PerconaServerMongoDBSpec{CRVersion: tt.crVersion}}
			assert.Equal(t, tt.expected, InRestoreBootstrap(cr, tt.annotations, tt.rs))
		})
	}
}

func TestSetRestoreBootstrapReplsets(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		annotations map[string]string
		replsets    []string
		expected    map[string]string
	}{
		"nil annotations are allocated": {
			replsets: []string{"rs0", "cfg"},
			expected: map[string]string{naming.AnnotationRestoreBootstrap: "rs0,cfg"},
		},
		"other annotations are kept": {
			annotations: map[string]string{"other": "x", naming.AnnotationRestoreBootstrap: "rs0,rs1"},
			replsets:    []string{"rs1"},
			expected:    map[string]string{"other": "x", naming.AnnotationRestoreBootstrap: "rs1"},
		},
		"empty list removes the annotation": {
			annotations: map[string]string{"other": "x", naming.AnnotationRestoreBootstrap: "rs0"},
			expected:    map[string]string{"other": "x"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := SetRestoreBootstrapReplsets(tt.annotations, tt.replsets)
			assert.Equal(t, tt.expected, got)
			assert.Equal(t, tt.replsets, RestoreBootstrapReplsets(got))
		})
	}
}

func TestRestoreBootstrapDone(t *testing.T) {
	t.Parallel()

	primary := &mongo.Member{Name: "rs0-0:27017", State: mongo.MemberStatePrimary}
	secondary := &mongo.Member{Name: "rs0-1:27017", State: mongo.MemberStateSecondary}
	committed := &mongo.StatusOptimes{
		LastCommittedOpTime: &mongo.Optime{Timestamp: bson.Timestamp{T: 1796671450, I: 1}, Term: 3},
	}

	tests := map[string]struct {
		status   mongo.Status
		expected bool
	}{
		"primary with a committed write": {
			status:   mongo.Status{Members: []*mongo.Member{primary, secondary}, Optimes: committed},
			expected: true,
		},
		"no primary yet": {
			status: mongo.Status{Members: []*mongo.Member{secondary}, Optimes: committed},
		},
		"nothing committed since the restore": {
			status: mongo.Status{
				Members: []*mongo.Member{primary, secondary},
				Optimes: &mongo.StatusOptimes{LastCommittedOpTime: &mongo.Optime{Term: -1}},
			},
		},
		"no optimes": {
			status: mongo.Status{Members: []*mongo.Member{primary, secondary}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.expected, RestoreBootstrapDone(&tt.status))
		})
	}
}

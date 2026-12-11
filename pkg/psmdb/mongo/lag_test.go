package mongo_test

import (
	"context"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

func TestElectableSecondaryLag(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	electable := func(host string) mongo.ConfigMember {
		return mongo.ConfigMember{Host: host, Priority: 1, Votes: 1}
	}
	member := func(name string, state mongo.MemberState, health mongo.MemberHealth, behind time.Duration) *mongo.Member {
		return &mongo.Member{Name: name, State: state, Health: health, OptimeDate: now.Add(-behind)}
	}

	cases := []struct {
		name       string
		cfg        mongo.ConfigMembers
		members    []*mongo.Member
		wantMember string
		wantLag    time.Duration
		wantErr    string
	}{
		{
			name: "least lagging secondary",
			cfg:  mongo.ConfigMembers{electable("rs0-0"), electable("rs0-1"), electable("rs0-2")},
			members: []*mongo.Member{
				member("rs0-0", mongo.MemberStatePrimary, mongo.MemberHealthUp, 0),
				member("rs0-1", mongo.MemberStateSecondary, mongo.MemberHealthUp, 30*time.Second),
				member("rs0-2", mongo.MemberStateSecondary, mongo.MemberHealthUp, 5*time.Second),
			},
			wantMember: "rs0-2",
			wantLag:    5 * time.Second,
		},
		{
			name: "secondary ahead of primary optime",
			cfg:  mongo.ConfigMembers{electable("rs0-0"), electable("rs0-1")},
			members: []*mongo.Member{
				member("rs0-0", mongo.MemberStatePrimary, mongo.MemberHealthUp, time.Second),
				member("rs0-1", mongo.MemberStateSecondary, mongo.MemberHealthUp, 0),
			},
			wantMember: "rs0-1",
			wantLag:    0,
		},
		{
			name: "not electable and unhealthy members are skipped",
			cfg: mongo.ConfigMembers{
				electable("rs0-0"),
				electable("rs0-1"),
				electable("rs0-2"),
				{Host: "hidden-0", Hidden: true, Votes: 1},
				{Host: "nv-0", Priority: 0, Votes: 0},
				{Host: "novote-0", Priority: 1, Votes: 0},
				{Host: "arbiter-0", ArbiterOnly: true, Votes: 1},
			},
			members: []*mongo.Member{
				member("rs0-0", mongo.MemberStatePrimary, mongo.MemberHealthUp, 0),
				member("rs0-1", mongo.MemberStateSecondary, mongo.MemberHealthDown, 0),
				member("rs0-2", mongo.MemberStateSecondary, mongo.MemberHealthUp, time.Minute),
				member("hidden-0", mongo.MemberStateSecondary, mongo.MemberHealthUp, 0),
				member("nv-0", mongo.MemberStateSecondary, mongo.MemberHealthUp, 0),
				member("novote-0", mongo.MemberStateSecondary, mongo.MemberHealthUp, 0),
				member("arbiter-0", mongo.MemberStateArbiter, mongo.MemberHealthUp, 0),
			},
			wantMember: "rs0-2",
			wantLag:    time.Minute,
		},
		{
			name: "recovering member is skipped",
			cfg:  mongo.ConfigMembers{electable("rs0-0"), electable("rs0-1"), electable("rs0-2")},
			members: []*mongo.Member{
				member("rs0-0", mongo.MemberStatePrimary, mongo.MemberHealthUp, 0),
				member("rs0-1", mongo.MemberStateRecovering, mongo.MemberHealthUp, 0),
				member("rs0-2", mongo.MemberStateSecondary, mongo.MemberHealthUp, 10*time.Second),
			},
			wantMember: "rs0-2",
			wantLag:    10 * time.Second,
		},
		{
			name: "no primary",
			cfg:  mongo.ConfigMembers{electable("rs0-0"), electable("rs0-1")},
			members: []*mongo.Member{
				member("rs0-0", mongo.MemberStateSecondary, mongo.MemberHealthUp, 0),
				member("rs0-1", mongo.MemberStateSecondary, mongo.MemberHealthUp, 0),
			},
			wantErr: "primary not found in replset status",
		},
		{
			name: "no electable secondary",
			cfg: mongo.ConfigMembers{
				electable("rs0-0"),
				{Host: "hidden-0", Hidden: true, Votes: 1},
			},
			members: []*mongo.Member{
				member("rs0-0", mongo.MemberStatePrimary, mongo.MemberHealthUp, 0),
				member("hidden-0", mongo.MemberStateSecondary, mongo.MemberHealthUp, 0),
			},
			wantErr: "no electable secondary found",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotMember, gotLag, err := mongo.ElectableSecondaryLag(
				mongo.RSConfig{Members: tt.cfg},
				mongo.Status{Members: tt.members},
			)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantMember, gotMember)
			assert.Equal(t, tt.wantLag, gotLag)
		})
	}
}

func TestElectableOptimes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	cfg := mongo.RSConfig{Members: mongo.ConfigMembers{
		{Host: "rs0-0", Priority: 1, Votes: 1},
		{Host: "rs0-1", Priority: 1, Votes: 1},
		{Host: "rs0-2", Priority: 1, Votes: 1},
		{Host: "hidden-0", Hidden: true, Votes: 1},
	}}
	status := mongo.Status{Members: []*mongo.Member{
		{Name: "rs0-0", State: mongo.MemberStatePrimary, Health: mongo.MemberHealthUp, OptimeDate: now},
		{Name: "rs0-1", State: mongo.MemberStateSecondary, Health: mongo.MemberHealthUp, OptimeDate: now.Add(-time.Second)},
		// unreachable member keeps the last optime the primary saw, it must still be tracked
		{Name: "rs0-2", State: mongo.MemberStateSecondary, Health: mongo.MemberHealthDown, OptimeDate: now.Add(-time.Minute)},
		{Name: "hidden-0", State: mongo.MemberStateSecondary, Health: mongo.MemberHealthUp, OptimeDate: now},
	}}

	assert.Equal(t, map[string]time.Time{
		"rs0-1": now.Add(-time.Second),
		"rs0-2": now.Add(-time.Minute),
	}, mongo.ElectableOptimes(cfg, status))
}

func TestSecondaryProgressed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		prev map[string]time.Time
		cur  map[string]time.Time
		want bool
	}{
		{
			name: "first sample",
			prev: nil,
			cur:  map[string]time.Time{"rs0-1": now},
			want: false,
		},
		{
			name: "no member moved",
			prev: map[string]time.Time{"rs0-1": now, "rs0-2": now},
			cur:  map[string]time.Time{"rs0-1": now, "rs0-2": now},
			want: false,
		},
		{
			name: "one member moved",
			prev: map[string]time.Time{"rs0-1": now, "rs0-2": now},
			cur:  map[string]time.Time{"rs0-1": now, "rs0-2": now.Add(time.Second)},
			want: true,
		},
		{
			name: "member went back",
			prev: map[string]time.Time{"rs0-1": now},
			cur:  map[string]time.Time{"rs0-1": now.Add(-time.Second)},
			want: false,
		},
		{
			name: "new member is not progress",
			prev: map[string]time.Time{"rs0-1": now},
			cur:  map[string]time.Time{"rs0-1": now, "rs0-2": now.Add(time.Second)},
			want: false,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, mongo.SecondaryProgressed(tt.prev, tt.cur))
		})
	}
}

func TestWaitSecondaryCatchUp(t *testing.T) {
	t.Parallel()

	const (
		poll   = time.Millisecond
		maxLag = 10 * time.Second
	)

	cfg := mongo.RSConfig{Members: mongo.ConfigMembers{
		{Host: "rs0-0", Priority: 1, Votes: 1},
		{Host: "rs0-1", Priority: 1, Votes: 1},
	}}
	// status returns the replset state with the secondary the given duration behind the primary
	// and at the given applied optime.
	status := func(secondaryOptime time.Time, lag time.Duration) mongo.Status {
		return mongo.Status{Members: []*mongo.Member{
			{Name: "rs0-0", State: mongo.MemberStatePrimary, Health: mongo.MemberHealthUp, OptimeDate: secondaryOptime.Add(lag)},
			{Name: "rs0-1", State: mongo.MemberStateSecondary, Health: mongo.MemberHealthUp, OptimeDate: secondaryOptime},
		}}
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	readErr := errors.New("connection refused")

	t.Run("already caught up", func(t *testing.T) {
		t.Parallel()

		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			return cfg, status(base, time.Second), nil
		}
		require.NoError(t, mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, time.Minute))
	})

	t.Run("catches up after a few polls", func(t *testing.T) {
		t.Parallel()

		polls := 0
		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			polls++
			// the secondary applies oplog, so there is progress, and the lag shrinks
			return cfg, status(base.Add(time.Duration(polls)*time.Minute), time.Duration(4-polls)*time.Minute), nil
		}
		require.NoError(t, mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, time.Minute))
		assert.Equal(t, 4, polls)
	})

	t.Run("no other electable member", func(t *testing.T) {
		t.Parallel()

		onlyPrimary := mongo.RSConfig{Members: mongo.ConfigMembers{{Host: "rs0-0", Priority: 1, Votes: 1}}}
		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			return onlyPrimary, status(base, time.Hour), nil
		}
		err := mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, time.Minute)
		require.ErrorIs(t, err, mongo.ErrNoOtherElectableMember)
	})

	t.Run("replication stalled", func(t *testing.T) {
		t.Parallel()

		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			return cfg, status(base, time.Hour), nil // the optime never moves
		}
		err := mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, 20*time.Millisecond, time.Minute)
		require.ErrorIs(t, err, mongo.ErrReplicationStalled)
		assert.NotErrorIs(t, err, mongo.ErrCatchUpTimeout)
	})

	t.Run("secondary applies oplog but never catches up", func(t *testing.T) {
		t.Parallel()

		polls := 0
		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			polls++
			return cfg, status(base.Add(time.Duration(polls)*time.Second), time.Hour), nil
		}
		err := mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, 20*time.Millisecond)
		require.ErrorIs(t, err, mongo.ErrCatchUpTimeout)
		assert.NotErrorIs(t, err, mongo.ErrReplicationStalled)
	})

	t.Run("a secondary that applies oplog slowly is not stalled", func(t *testing.T) {
		t.Parallel()

		const (
			slowPoll     = 2 * time.Millisecond
			stallTimeout = 100 * time.Millisecond
			catchUpPoll  = 100 // takes longer than the stall timeout
		)
		polls := 0
		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			polls++
			lag := time.Hour
			if polls >= catchUpPoll {
				lag = 0
			}
			return cfg, status(base.Add(time.Duration(polls)*time.Second), lag), nil
		}
		require.NoError(t, mongo.WaitSecondaryCatchUp(t.Context(), state, slowPoll, maxLag, stallTimeout, time.Minute))
		assert.Equal(t, catchUpPoll, polls)
	})

	t.Run("lag equal to the maximum is caught up", func(t *testing.T) {
		t.Parallel()

		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			return cfg, status(base, maxLag), nil
		}
		require.NoError(t, mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, time.Minute))
	})

	t.Run("lag over the maximum is not caught up", func(t *testing.T) {
		t.Parallel()

		polls := 0
		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			polls++
			return cfg, status(base.Add(time.Duration(polls)*time.Second), maxLag+time.Nanosecond), nil
		}
		err := mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, 20*time.Millisecond)
		require.ErrorIs(t, err, mongo.ErrCatchUpTimeout)
	})

	t.Run("no healthy electable secondary until the timeout", func(t *testing.T) {
		t.Parallel()

		polls := 0
		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			polls++
			st := status(base.Add(time.Duration(polls)*time.Second), 0)
			st.Members[1].Health = mongo.MemberHealthDown // applies oplog as far as we know, but is not healthy
			return cfg, st, nil
		}
		err := mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, 20*time.Millisecond)
		require.ErrorIs(t, err, mongo.ErrCatchUpTimeout)
		assert.NotContains(t, err.Error(), "lag", "there is no secondary to measure a lag of")
	})

	t.Run("primary is not in the replset status", func(t *testing.T) {
		t.Parallel()

		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			st := status(base, 0)
			st.Members = st.Members[1:] // an election is in progress
			return cfg, st, nil
		}
		err := mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, time.Minute)
		require.ErrorContains(t, err, "primary not found")
		assert.NotErrorIs(t, err, mongo.ErrCatchUpTimeout)
	})

	t.Run("replset state can't be read", func(t *testing.T) {
		t.Parallel()

		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			return mongo.RSConfig{}, mongo.Status{}, readErr
		}
		err := mongo.WaitSecondaryCatchUp(t.Context(), state, poll, maxLag, time.Minute, time.Minute)
		require.ErrorIs(t, err, readErr)
	})

	t.Run("context is cancelled while waiting", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		polls := 0
		state := func(context.Context) (mongo.RSConfig, mongo.Status, error) {
			polls++
			if polls == 2 {
				cancel()
			}
			return cfg, status(base.Add(time.Duration(polls)*time.Second), time.Hour), nil
		}
		err := mongo.WaitSecondaryCatchUp(ctx, state, poll, maxLag, time.Minute, time.Minute)
		require.ErrorIs(t, err, context.Canceled)
	})
}

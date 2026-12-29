package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// declared builds an instance with an rsConfig object. A non-nil rsConfig —
// even an empty one — is what takes the replica set out of the implicit vote
// policy, so the choice between declared and bare decides half of what these
// tests assert.
func declared(name string, replicas int32, cfg *MemberConfigSpec) InstanceSpec {
	if cfg == nil {
		cfg = &MemberConfigSpec{}
	}
	return InstanceSpec{Name: name, Replicas: replicas, RSConfig: cfg}
}

// bare builds an instance with no rsConfig at all.
func bare(name string, replicas int32) InstanceSpec {
	return InstanceSpec{Name: name, Replicas: replicas}
}

func TestUseImplicitVotePolicy(t *testing.T) {
	tests := map[string]struct {
		instances []InstanceSpec
		want      bool
	}{
		"no instances at all": {
			// A legacy replica set always keeps the historical vote algorithm.
			instances: nil,
			want:      true,
		},
		"every reserved name, none declaring rsConfig": {
			// The format-only translation of a legacy CR: it states no member
			// intent, so the reserved names keep meaning what they always meant.
			instances: []InstanceSpec{
				bare(ReservedGroupMongod, 3),
				bare(ReservedGroupArbiter, 1),
				bare(ReservedGroupNonVoting, 1),
				bare(ReservedGroupHidden, 1),
			},
			want: true,
		},
		"a reserved name with an empty rsConfig": {
			// Presence of the object is the signal, not its contents. Declaring
			// rsConfig at all means the user is stating member intent.
			instances: []InstanceSpec{declared(ReservedGroupMongod, 3, &MemberConfigSpec{})},
			want:      false,
		},
		"a reserved name with a populated rsConfig": {
			instances: []InstanceSpec{
				declared(ReservedGroupMongod, 3, &MemberConfigSpec{Votes: new(int32(1))}),
			},
			want: false,
		},
		"one custom name among reserved ones": {
			// A name the operator has no legacy meaning for cannot be resolved
			// implicitly, so the whole replica set becomes explicit.
			instances: []InstanceSpec{bare(ReservedGroupMongod, 3), bare("hot", 1)},
			want:      false,
		},
		"only custom names": {
			instances: []InstanceSpec{bare("hot", 2), bare("cold", 1)},
			want:      false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			rs := &ReplsetSpec{Name: "rs0", Instances: tt.instances}
			assert.Equal(t, tt.want, rs.UseImplicitVotePolicy())
		})
	}
}

func TestInstanceSpecMemberAccessors(t *testing.T) {
	tests := map[string]struct {
		inst InstanceSpec

		wantHasConfig   bool
		wantPriority    int32
		wantVotes       int32
		wantResolved    int32
		wantHidden      bool
		wantArbiterOnly bool
		wantEligible    bool
		wantDataBearing bool
	}{
		"no rsConfig takes the instance defaults": {
			inst:          bare("hot", 1),
			wantHasConfig: false,
			wantPriority:  defaultInstancePriority, wantVotes: defaultVotes,
			wantResolved: 2, wantEligible: true, wantDataBearing: true,
		},
		"an empty rsConfig takes the same defaults but is declared": {
			// Identical values, opposite HasMemberConfig. That difference alone
			// flips the replica set's vote policy.
			inst:          declared("hot", 1, &MemberConfigSpec{}),
			wantHasConfig: true,
			wantPriority:  defaultInstancePriority, wantVotes: defaultVotes,
			wantResolved: 2, wantEligible: true, wantDataBearing: true,
		},
		"explicit priority": {
			inst:          declared("hot", 1, &MemberConfigSpec{Priority: new(int32(10))}),
			wantHasConfig: true,
			wantPriority:  10, wantVotes: 1, wantResolved: 10,
			wantEligible: true, wantDataBearing: true,
		},
		"priority zero cannot be elected": {
			inst:          declared("cold", 1, &MemberConfigSpec{Priority: new(int32(0))}),
			wantHasConfig: true,
			wantPriority:  0, wantVotes: 1, wantResolved: 0,
			wantEligible: false, wantDataBearing: true,
		},
		"votes zero flattens the resolved priority": {
			inst: declared("an", 1, &MemberConfigSpec{
				Votes: new(int32(0)), Priority: new(int32(0)),
			}),
			wantHasConfig: true,
			wantPriority:  0, wantVotes: 0, wantResolved: 0,
			wantEligible: false, wantDataBearing: true,
		},
		"hidden with a stale priority still resolves to zero": {
			// MongoDB rejects a hidden member with a nonzero priority. The
			// declared value survives GetPriority so the user's input is not
			// silently rewritten, but ResolvedPriority is what reaches rs.conf().
			inst: declared("an", 1, &MemberConfigSpec{
				Hidden: new(true), Priority: new(int32(5)),
			}),
			wantHasConfig: true,
			wantPriority:  5, wantVotes: 1, wantResolved: 0,
			wantHidden: true, wantEligible: false, wantDataBearing: true,
		},
		"arbiterOnly holds no data and cannot be elected": {
			// Priority is unset here, so GetPriority returns the instance
			// default of 2 while ResolvedPriority returns 0. Anything reading
			// GetPriority directly for an arbiter would be wrong.
			inst: declared("arb", 1, &MemberConfigSpec{
				ArbiterOnly: new(true), Votes: new(int32(1)),
			}),
			wantHasConfig: true,
			wantPriority:  defaultInstancePriority, wantVotes: 1, wantResolved: 0,
			wantArbiterOnly: true, wantEligible: false, wantDataBearing: false,
		},
		"a group scaled to zero keeps its priority but cannot hold the primary": {
			// ResolvedPriority is a configuration property; eligibility also
			// needs a member to exist. bootstrapPod depends on the distinction.
			inst:          declared("hot", 0, &MemberConfigSpec{Priority: new(int32(5))}),
			wantHasConfig: true,
			wantPriority:  5, wantVotes: 1, wantResolved: 5,
			wantEligible: false, wantDataBearing: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.wantHasConfig, tt.inst.HasMemberConfig(), "HasMemberConfig")
			assert.Equal(t, tt.wantPriority, tt.inst.GetPriority(), "GetPriority")
			assert.Equal(t, tt.wantVotes, tt.inst.GetVotes(), "GetVotes")
			assert.Equal(t, tt.wantResolved, tt.inst.ResolvedPriority(), "ResolvedPriority")
			assert.Equal(t, tt.wantHidden, tt.inst.IsHidden(), "IsHidden")
			assert.Equal(t, tt.wantArbiterOnly, tt.inst.IsArbiterOnly(), "IsArbiterOnly")
			assert.Equal(t, tt.wantEligible, tt.inst.IsPrimaryEligible(), "IsPrimaryEligible")
			assert.Equal(t, tt.wantDataBearing, tt.inst.IsDataBearing(), "IsDataBearing")
		})
	}
}

func TestInstanceSpecGetTags(t *testing.T) {
	assert.Nil(t, bare("hot", 1).GetTags(),
		"no rsConfig means no tags, not an empty map")
	assert.Nil(t, declared("hot", 1, &MemberConfigSpec{}).GetTags())
	assert.Equal(t,
		map[string]string{"workload": "analytics"},
		declared("an", 1, &MemberConfigSpec{
			Tags: map[string]string{"workload": "analytics"},
		}).GetTags())
}

func TestInstanceCounts(t *testing.T) {
	tests := map[string]struct {
		rs *ReplsetSpec

		wantMembers     int32
		wantVoters      int32
		wantDataVoters  int32
		wantElectable   int32
		wantImplicitPol bool
	}{
		"every reserved role, nothing declared": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				bare(ReservedGroupMongod, 3),
				bare(ReservedGroupArbiter, 1),
				bare(ReservedGroupNonVoting, 2),
				bare(ReservedGroupHidden, 1),
			}},
			wantMembers: 7, wantVoters: 5, wantDataVoters: 4, wantElectable: 3,
			wantImplicitPol: true,
		},
		"the same names and counts, every one declared": {
			// Identical topology on paper. Declaring rsConfig strips every
			// reserved name of its legacy meaning, so the arbiter becomes a
			// data-bearing voter and the non-voting group starts voting. Read
			// this row next to the one above: that is the whole hinge.
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared(ReservedGroupMongod, 3, nil),
				declared(ReservedGroupArbiter, 1, nil),
				declared(ReservedGroupNonVoting, 2, nil),
				declared(ReservedGroupHidden, 1, nil),
			}},
			wantMembers: 7, wantVoters: 7, wantDataVoters: 7, wantElectable: 7,
			wantImplicitPol: false,
		},
		"reserved names without rsConfig keep their role next to a declared one": {
			// The resolver decides this per group, so the counts must too.
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared(ReservedGroupMongod, 3, nil),
				bare(ReservedGroupArbiter, 1),
				bare(ReservedGroupNonVoting, 2),
				bare(ReservedGroupHidden, 1),
			}},
			wantMembers: 7, wantVoters: 5, wantDataVoters: 4, wantElectable: 3,
			wantImplicitPol: false,
		},
		"a mixed explicit topology": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared("hot", 2, &MemberConfigSpec{Priority: new(int32(10))}),
				declared("cold", 1, &MemberConfigSpec{Priority: new(int32(0)), Votes: new(int32(1))}),
				declared("an", 1, &MemberConfigSpec{Votes: new(int32(0)), Priority: new(int32(0))}),
				declared("arb", 1, &MemberConfigSpec{ArbiterOnly: new(true), Votes: new(int32(1))}),
			}},
			wantMembers: 5, wantVoters: 4, wantDataVoters: 3, wantElectable: 2,
			wantImplicitPol: false,
		},
		"external voters count toward the replica set": {
			// External nodes have no workload, but MongoDB's limits are over
			// the whole config, so they enter every count.
			rs: &ReplsetSpec{Name: "rs0",
				Instances: []InstanceSpec{bare(ReservedGroupMongod, 3)},
				ExternalNodes: []*ExternalNode{
					{Host: "ext1", Votes: 1, Priority: 2},
					{Host: "ext2", Votes: 1, Priority: 2},
				},
			},
			wantMembers: 5, wantVoters: 5, wantDataVoters: 5, wantElectable: 3,
			wantImplicitPol: true,
		},
		"an external arbiter votes without bearing data": {
			rs: &ReplsetSpec{Name: "rs0",
				Instances: []InstanceSpec{bare(ReservedGroupMongod, 3)},
				ExternalNodes: []*ExternalNode{
					{Host: "ext1", Votes: 1, ArbiterOnly: true},
				},
			},
			wantMembers: 4, wantVoters: 4, wantDataVoters: 3, wantElectable: 3,
			wantImplicitPol: true,
		},
		"a non-voting external node adds a member only": {
			rs: &ReplsetSpec{Name: "rs0",
				Instances:     []InstanceSpec{bare(ReservedGroupMongod, 3)},
				ExternalNodes: []*ExternalNode{{Host: "ext1", Votes: 0}},
			},
			wantMembers: 4, wantVoters: 3, wantDataVoters: 3, wantElectable: 3,
			wantImplicitPol: true,
		},
		"a nil external entry is skipped": {
			// The slice holds pointers, so a malformed CR can leave a nil in it.
			rs: &ReplsetSpec{Name: "rs0",
				Instances:     []InstanceSpec{bare(ReservedGroupMongod, 3)},
				ExternalNodes: []*ExternalNode{nil},
			},
			wantMembers: 3, wantVoters: 3, wantDataVoters: 3, wantElectable: 3,
			wantImplicitPol: true,
		},
		"a group scaled to zero contributes nothing": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared("hot", 3, &MemberConfigSpec{Priority: new(int32(10))}),
				declared("cold", 0, &MemberConfigSpec{Priority: new(int32(1))}),
			}},
			wantMembers: 3, wantVoters: 3, wantDataVoters: 3, wantElectable: 3,
			wantImplicitPol: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tt.wantImplicitPol, tt.rs.UseImplicitVotePolicy(),
				"the counts below depend on the policy, so pin it first")

			members, voters, dataVoters, electable := tt.rs.instanceCounts()
			assert.Equal(t, tt.wantMembers, members, "members")
			assert.Equal(t, tt.wantVoters, voters, "voters")
			assert.Equal(t, tt.wantDataVoters, dataVoters, "data-bearing voters")
			assert.Equal(t, tt.wantElectable, electable, "primary-eligible members")
		})
	}
}

func TestMaxUnavailablePods(t *testing.T) {
	tests := map[string]struct {
		rs   *ReplsetSpec
		want int32
	}{
		"one voter can lose nobody": {
			rs:   &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{declared("hot", 1, nil)}},
			want: 0,
		},
		"two voters can lose nobody": {
			// A majority of two is two, so the second pod is already load-bearing.
			rs:   &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{declared("hot", 2, nil)}},
			want: 0,
		},
		"three voters can lose one": {
			rs:   &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{declared("hot", 3, nil)}},
			want: 1,
		},
		"four voters can still only lose one": {
			rs:   &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{declared("hot", 4, nil)}},
			want: 1,
		},
		"five voters can lose two": {
			rs:   &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{declared("hot", 5, nil)}},
			want: 2,
		},
		"seven voters can lose three": {
			rs:   &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{declared("hot", 7, nil)}},
			want: 3,
		},

		"an implicit arbiter raises the majority but cannot acknowledge writes": {
			// Four voters need a write majority of three: all three mongods.
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				bare(ReservedGroupMongod, 3),
				bare(ReservedGroupArbiter, 1),
			}},
			want: 0,
		},
		"three data-bearing voters, an arbiter and a hidden voter": {
			// Five voters, write majority three, four members hold data.
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared("hot", 3, nil),
				declared("arb", 1, &MemberConfigSpec{ArbiterOnly: new(true)}),
				declared("backup", 1, &MemberConfigSpec{Hidden: new(true)}),
			}},
			want: 1,
		},
		"an implicit nonVoting group does not vote": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				bare(ReservedGroupMongod, 3),
				bare(ReservedGroupNonVoting, 2),
			}},
			want: 1,
		},
		"an implicit hidden group votes": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				bare(ReservedGroupMongod, 3),
				bare(ReservedGroupHidden, 1),
			}},
			want: 1,
		},
		"an explicitly non-voting group is excluded": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared("hot", 3, nil),
				declared("an", 2, &MemberConfigSpec{Votes: new(int32(0)), Priority: new(int32(0))}),
			}},
			want: 1,
		},
		"a group scaled to zero contributes no voters": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared("hot", 3, nil),
				declared("cold", 0, nil),
			}},
			want: 1,
		},
		"external voters do not raise the budget": {
			rs: &ReplsetSpec{Name: "rs0",
				Instances: []InstanceSpec{declared("hot", 3, nil)},
				ExternalNodes: []*ExternalNode{
					{Host: "ext1", Votes: 1, Priority: 2},
					{Host: "ext2", Votes: 1, Priority: 2},
				},
			},
			want: 1,
		},
		"an external arbiter does not raise the budget": {
			rs: &ReplsetSpec{Name: "rs0",
				Instances:     []InstanceSpec{declared("hot", 3, nil)},
				ExternalNodes: []*ExternalNode{{Host: "ext1", Votes: 1, ArbiterOnly: true}},
			},
			want: 1,
		},
		"a non-voting external node is in neither count": {
			rs: &ReplsetSpec{Name: "rs0",
				Instances:     []InstanceSpec{declared("hot", 3, nil)},
				ExternalNodes: []*ExternalNode{{Host: "ext1", Votes: 0}},
			},
			want: 1,
		},
		"a nil external entry is skipped": {
			rs: &ReplsetSpec{Name: "rs0",
				Instances:     []InstanceSpec{declared("hot", 3, nil)},
				ExternalNodes: []*ExternalNode{nil},
			},
			want: 1,
		},
		"no voting pods at all": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared("an", 3, &MemberConfigSpec{Votes: new(int32(0)), Priority: new(int32(0))}),
			}},
			want: 0,
		},
		"every voter is external": {
			rs: &ReplsetSpec{Name: "rs0",
				Instances: []InstanceSpec{
					declared("an", 1, &MemberConfigSpec{Votes: new(int32(0)), Priority: new(int32(0))}),
				},
				ExternalNodes: []*ExternalNode{
					{Host: "ext1", Votes: 1}, {Host: "ext2", Votes: 1}, {Host: "ext3", Votes: 1},
				},
			},
			want: 0,
		},
		"an empty instance list": {
			rs:   &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{}},
			want: 0,
		},
		"at least one electeable primary must be available": {
			// 4+3 voters, 4 is majority so 3 can be unavailable, but the 3 unavailable could be all electable primaries.
			// So the maximum unavailable is limited to 2.
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				declared("hot", 3, &MemberConfigSpec{Votes: new(int32(1)), Priority: new(int32(1))}),
				declared("cold", 4, &MemberConfigSpec{Votes: new(int32(1)), Priority: new(int32(0))}),
			}},
			want: 2,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := tt.rs.maxUnavailablePods()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMaxUnavailablePodsLegacyReplset(t *testing.T) {
	tests := map[string]struct {
		rs   *ReplsetSpec
		want int32
	}{
		"the stock three-node replica set can lose one": {
			rs:   &ReplsetSpec{Name: "rs0", Size: new(int32(3))},
			want: 1,
		},
		"five mongods can lose two": {
			rs:   &ReplsetSpec{Name: "rs0", Size: new(int32(5))},
			want: 2,
		},
		"a single mongod can lose nobody": {
			rs:   &ReplsetSpec{Name: "rs0", Size: new(int32(1))},
			want: 0,
		},
		"nine mongods still only lose three": {
			// SetVotes seats at most maxVotingMembers, so the four members past
			// the seventh carry no vote and buy no extra room.
			rs:   &ReplsetSpec{Name: "rs0", Size: new(int32(9))},
			want: 3,
		},

		"an arbiter votes but cannot acknowledge writes": {
			// Five voters need a write majority of three, and only the four
			// mongods count towards it, so one may go.
			rs: &ReplsetSpec{Name: "rs0", Size: new(int32(4)),
				Arbiter: Arbiter{Enabled: true, Size: 1}},
			want: 1,
		},
		"an arbiter keeps its vote past the voting ceiling": {
			// Seven of the nine vote: the arbiter and six mongods. The write
			// majority is four, so two mongods may go.
			rs: &ReplsetSpec{Name: "rs0", Size: new(int32(8)),
				Arbiter: Arbiter{Enabled: true, Size: 1}},
			want: 2,
		},
		"hidden members vote": {
			rs: &ReplsetSpec{Name: "rs0", Size: new(int32(3)),
				Hidden: HiddenSpec{Enabled: true, Size: 2}},
			want: 2,
		},
		"nonVoting members do not vote": {
			// Five pods, but only the three mongods vote, so the budget is the
			// three-node one. The two nonVoting pods are still covered by the
			// budget -- a PDB counts pods, not votes.
			rs: &ReplsetSpec{Name: "rs0", Size: new(int32(3)),
				NonVoting: NonVotingSpec{Enabled: true, Size: 2}},
			want: 1,
		},
		"every legacy role at once": {
			// Three mongods and an arbiter vote, the two nonVoting pods do not:
			// four voters, and the write majority takes all three mongods.
			rs: &ReplsetSpec{Name: "rs0", Size: new(int32(3)),
				Arbiter:   Arbiter{Enabled: true, Size: 1},
				NonVoting: NonVotingSpec{Enabled: true, Size: 2}},
			want: 0,
		},
		"a disabled section contributes nothing": {
			// Size survives a round trip through the API even when enabled is
			// false, so the budget has to read GetSize(), not Size.
			rs: &ReplsetSpec{Name: "rs0", Size: new(int32(3)),
				Arbiter:   Arbiter{Enabled: false, Size: 1},
				Hidden:    HiddenSpec{Enabled: false, Size: 4},
				NonVoting: NonVotingSpec{Enabled: false, Size: 4}},
			want: 1,
		},

		"a majority of hidden members cannot elect": {
			// Five voters would allow two, but only the one mongod can take the
			// primary. Evicting it leaves a quorum that cannot hold an election.
			rs: &ReplsetSpec{Name: "rs0", Size: new(int32(1)),
				Hidden: HiddenSpec{Enabled: true, Size: 4}},
			want: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			require.False(t, tt.rs.InstanceMode(),
				"the counts below come from the legacy fields, so pin the mode first")

			got := tt.rs.maxUnavailablePods()
			assert.Equal(t, tt.want, got)
			assert.GreaterOrEqual(t, got, int32(0),
				"maxUnavailable feeds intstr.FromInt32 and must never go negative")
		})
	}
}

func TestCheckSafeInstanceDefaults(t *testing.T) {
	tlsModeConf := MongoConfiguration("net:\n  tls:\n    mode: requireTLS")

	tests := map[string]struct {
		rs      *ReplsetSpec
		unsafe  UnsafeFlags
		wantErr string
	}{
		"a healthy three-member set": {
			rs: &ReplsetSpec{Instances: []InstanceSpec{declared("hot", 3, nil)}},
		},
		"no instance can hold the primary": {
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				declared("hot", 3, &MemberConfigSpec{Votes: new(int32(1)), Priority: new(int32(0))}),
			}},
			wantErr: "no instance can hold the primary",
		},
		"too few data-bearing voters": {
			// Three voters, but two of them are arbiters, so a single node
			// failure loses the only copy of the data.
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				declared("hot", 1, nil),
				declared("arb", 2, &MemberConfigSpec{ArbiterOnly: new(true), Votes: new(int32(1))}),
			}},
			wantErr: "a replica set needs at least 3 data-bearing voting members, got 1",
		},
		"beyond the voting ceiling": {
			rs:      &ReplsetSpec{Instances: []InstanceSpec{declared("hot", 9, nil)}},
			wantErr: "a replica set supports at most 7 voting members, got 9",
		},
		"the voting ceiling does not apply under the implicit policy": {
			rs: &ReplsetSpec{Instances: []InstanceSpec{bare(ReservedGroupMongod, 9)}},
		},
		"the voting ceiling does not apply under the implicit policy with legacy base + hidden beyond the ceiling": {
			// 8 voters, SetVotes reduces to 7
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				bare(ReservedGroupMongod, 5),
				bare(ReservedGroupHidden, 3),
			}},
		},
		"external nodes count toward the voting ceiling": {
			rs: &ReplsetSpec{
				Instances: []InstanceSpec{declared("hot", 5, nil)},
				ExternalNodes: []*ExternalNode{
					{Host: "e1", Votes: 1}, {Host: "e2", Votes: 1}, {Host: "e3", Votes: 1},
				},
			},
			wantErr: "a replica set supports at most 7 voting members, got 8",
		},
		"an even voter count": {
			rs:      &ReplsetSpec{Instances: []InstanceSpec{declared("hot", 4, nil)}},
			wantErr: "the number of voting members must be odd, got 4",
		},
		"bare nonVoting and hidden groups count as what they resolve to": {
			// Three mongods and two hidden members vote, nonVoting does not.
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				declared(ReservedGroupMongod, 3, nil),
				bare(ReservedGroupNonVoting, 1),
				bare(ReservedGroupHidden, 2),
			}},
		},
		"a bare nonVoting group does not hide an even voter count": {
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				bare(ReservedGroupMongod, 2),
				declared(ReservedGroupArbiter, 1, &MemberConfigSpec{ArbiterOnly: new(true)}),
				bare(ReservedGroupNonVoting, 1),
				bare(ReservedGroupHidden, 1),
			}},
			wantErr: "the number of voting members must be odd, got 4",
		},
		"an even voter count is allowed when unsafe": {
			rs:     &ReplsetSpec{Instances: []InstanceSpec{declared("hot", 4, nil)}},
			unsafe: UnsafeFlags{ReplsetSize: true},
		},
		"parity is not enforced under the implicit policy": {
			// mongod 3 + hidden 1 is four voters, which the legacy SetVotes
			// engine resolves at runtime. Enforcing parity here would reject a
			// topology the operator has always accepted.
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				bare(ReservedGroupMongod, 3),
				bare(ReservedGroupHidden, 1),
			}},
		},
		"beyond the member ceiling, even when unsafe": {
			// 50 members is a MongoDB hard limit, not a safety preference, so
			// unsafeFlags does not waive it.
			rs:      &ReplsetSpec{Instances: []InstanceSpec{declared("hot", 51, nil)}},
			unsafe:  UnsafeFlags{ReplsetSize: true},
			wantErr: "a replica set supports at most 50 members, got 51",
		},
		"unsafe does not waive electability": {
			// primaryEligible moved out of the unsafe block in cd7e79f81: a
			// replica set with nothing electable can never serve a write, so
			// there is no configuration in which it is merely "unsafe".
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				declared("hot", 1, &MemberConfigSpec{Votes: new(int32(0)), Priority: new(int32(0))}),
			}},
			unsafe:  UnsafeFlags{ReplsetSize: true},
			wantErr: "no instance can hold the primary",
		},
		"unsafe waives only the quorum minimum": {
			rs:     &ReplsetSpec{Instances: []InstanceSpec{declared("hot", 1, nil)}},
			unsafe: UnsafeFlags{ReplsetSize: true},
		},
		"external data-bearing voters satisfy the quorum minimum": {
			// The minimum is about the replica set, not about the workloads the
			// operator owns.
			rs: &ReplsetSpec{
				Instances:     []InstanceSpec{declared("hot", 1, nil)},
				ExternalNodes: []*ExternalNode{{Host: "e1", Votes: 1}, {Host: "e2", Votes: 1}},
			},
		},
		"more than one arbiter in a group": {
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				declared("hot", 3, nil),
				declared("arb", 2, &MemberConfigSpec{ArbiterOnly: new(true)}),
			}},
			wantErr: "a replica set must have at most one arbiter, got 2",
		},
		"more than one arbiter across groups": {
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				declared("hot", 3, nil),
				bare(ReservedGroupArbiter, 1),
				declared("arb", 1, &MemberConfigSpec{ArbiterOnly: new(true)}),
			}},
			wantErr: "a replica set must have at most one arbiter, got 2",
		},
		"an external arbiter counts too": {
			rs: &ReplsetSpec{
				Instances: []InstanceSpec{
					declared("hot", 3, nil),
					declared("arb", 1, &MemberConfigSpec{ArbiterOnly: new(true)}),
				},
				ExternalNodes: []*ExternalNode{{Host: "e1", Votes: 1, ArbiterOnly: true}},
			},
			wantErr: "a replica set must have at most one arbiter, got 2",
		},
		"one arbiter": {
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				declared("hot", 4, nil),
				declared("arb", 1, &MemberConfigSpec{ArbiterOnly: new(true)}),
			}},
		},
		"more than one arbiter is allowed when unsafe": {
			rs: &ReplsetSpec{Instances: []InstanceSpec{
				declared("hot", 3, nil),
				declared("arb", 2, &MemberConfigSpec{ArbiterOnly: new(true)}),
			}},
			unsafe: UnsafeFlags{ReplsetSize: true},
		},
		"tlsMode in the mongod configuration": {
			rs: &ReplsetSpec{
				Configuration: tlsModeConf,
				Instances:     []InstanceSpec{declared("hot", 3, nil)},
			},
			wantErr: "tlsMode must be set using spec.tls.mode",
		},
		"tlsMode is rejected even when unsafe": {
			rs: &ReplsetSpec{
				Configuration: tlsModeConf,
				Instances:     []InstanceSpec{declared("hot", 3, nil)},
			},
			unsafe:  UnsafeFlags{ReplsetSize: true},
			wantErr: "tlsMode must be set using spec.tls.mode",
		},
		"an unparseable mongod configuration": {
			rs: &ReplsetSpec{
				Configuration: MongoConfiguration("net:\n  tls: requireTLS"),
				Instances:     []InstanceSpec{declared("hot", 3, nil)},
			},
			wantErr: "get tls mode",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := tt.rs.checkSafeInstanceDefaults(tt.unsafe)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestDerivedStatefulSetName(t *testing.T) {
	tests := map[string]struct {
		group string
		want  string
	}{
		// The base group keeps the bare replica set name: renaming it would
		// orphan every existing StatefulSet.
		"mongod takes no suffix":       {ReservedGroupMongod, "cluster1-rs0"},
		"nonVoting uses a short alias": {ReservedGroupNonVoting, "cluster1-rs0-nv"},
		"arbiter uses its own name":    {ReservedGroupArbiter, "cluster1-rs0-arbiter"},
		"hidden uses its own name":     {ReservedGroupHidden, "cluster1-rs0-hidden"},
		"a custom group is appended":   {"hot", "cluster1-rs0-hot"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, DerivedStatefulSetName("cluster1", "rs0", tt.group))
		})
	}

	// The collision the "nv" CEL rule exists to prevent: a custom group called
	// "nv" derives the same StatefulSet name as the reserved nonVoting group.
	assert.Equal(t,
		DerivedStatefulSetName("cluster1", "rs0", ReservedGroupNonVoting),
		DerivedStatefulSetName("cluster1", "rs0", "nv"))
}

func TestReplsetGetSize(t *testing.T) {
	tests := map[string]struct {
		rs   ReplsetSpec
		want int32
	}{
		"legacy sums every enabled role": {
			rs: ReplsetSpec{
				Size:      new(int32(3)),
				Arbiter:   Arbiter{Enabled: true, Size: 1},
				NonVoting: NonVotingSpec{Enabled: true, Size: 2},
				Hidden:    HiddenSpec{Enabled: true, Size: 1},
			},
			want: 7,
		},
		"a disabled role contributes nothing even with a size": {
			rs: ReplsetSpec{
				Size:      new(int32(3)),
				Arbiter:   Arbiter{Enabled: false, Size: 1},
				NonVoting: NonVotingSpec{Enabled: false, Size: 2},
			},
			want: 3,
		},
		"instance mode sums the instances": {
			rs:   ReplsetSpec{Instances: []InstanceSpec{bare("a", 2), bare("b", 3)}},
			want: 5,
		},
		"instance mode ignores a stray size": {
			// The CRD forbids setting both, but GetSize feeds member limits and
			// status, so it must not double-count if one slips through.
			rs: ReplsetSpec{
				Size:      new(int32(9)),
				Arbiter:   Arbiter{Enabled: true, Size: 4},
				Instances: []InstanceSpec{bare("a", 2), bare("b", 3)},
			},
			want: 5,
		},
		"instance mode at zero": {
			rs:   ReplsetSpec{Instances: []InstanceSpec{bare("a", 0)}},
			want: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.rs.GetSize())
		})
	}
}
func TestReplsetInstanceLookup(t *testing.T) {
	rs := &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
		bare("hot", 3), bare("cold", 1),
	}}

	assert.True(t, rs.InstanceMode())
	assert.False(t, (&ReplsetSpec{Name: "rs0", Size: new(int32(3))}).InstanceMode())

	hot := rs.Instance("hot")
	require.NotNil(t, hot)

	hot.Replicas = 2
	assert.Equal(t, int32(2), rs.Instances[0].Replicas,
		"the returned pointer must alias the slice element")

	assert.Nil(t, rs.Instance("gone"))
	assert.Nil(t, rs.Instance(""), "an empty name must never match")
	assert.Nil(t, (&ReplsetSpec{Name: "rs0", Size: new(int32(3))}).Instance("hot"))
}

func TestDefaultPodDisruptionBudget(t *testing.T) {
	tests := map[string]struct {
		rs     *ReplsetSpec
		unsafe bool
		want   int32
	}{
		"a single mongod without the unsafe flag can lose nobody": {
			rs:   &ReplsetSpec{Name: "rs0", Size: new(int32(1))},
			want: 0,
		},
		"a single mongod under the unsafe flag can be drained, as before": {
			rs:     &ReplsetSpec{Name: "rs0", Size: new(int32(1))},
			unsafe: true,
			want:   1,
		},
		"two mongods without an arbiter under the unsafe flag": {
			rs:     &ReplsetSpec{Name: "rs0", Size: new(int32(2))},
			unsafe: true,
			want:   1,
		},
		"two mongods and an arbiter under the unsafe flag can be drained, as before": {
			rs: &ReplsetSpec{Name: "rs0", Size: new(int32(2)),
				Arbiter: Arbiter{Enabled: true, Size: 1}},
			unsafe: true,
			want:   1,
		},
		"the flag does not lower a quorum-based budget": {
			rs:     &ReplsetSpec{Name: "rs0", Size: new(int32(5))},
			unsafe: true,
			want:   2,
		},
		"an instance set with one primary-eligible member stays protected without the flag": {
			rs: &ReplsetSpec{Name: "rs0", Instances: []InstanceSpec{
				{Name: "hot", Replicas: 1},
				{Name: "cold", Replicas: 2, RSConfig: &MemberConfigSpec{Priority: new(int32(0))}},
			}},
			want: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := tt.rs.defaultPodDisruptionBudget(UnsafeFlags{ReplsetSize: tt.unsafe})
			require.NotNil(t, got.MaxUnavailable)
			assert.Nil(t, got.MinAvailable)
			assert.Equal(t, tt.want, got.MaxUnavailable.IntVal)
		})
	}
}

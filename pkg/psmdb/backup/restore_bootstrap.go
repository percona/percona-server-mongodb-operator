package backup

import (
	"slices"
	"strings"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
)

// The restore bootstrap starts each replset with only a majority of its voting
// members after a physical or snapshot restore.
//
// After such a restore every member starts from the same oplog with no stable
// checkpoint, so a member that loses an election before its first write is
// majority-committed can't roll back and crashes on every start. Two members win
// consecutive elections only when a third member votes for the second one. With just
// a majority of the voting members running, the second candidate needs the vote of
// the first winner, which refuses it because its oplog is ahead. The remaining members
// start once a write is majority-committed: their oplog is a prefix of the primary's.
//
// The restore controller lists the replsets in naming.AnnotationRestoreBootstrap on the
// cluster before it deletes the statefulsets; the cluster controller removes each one
// when its bootstrap is done.

// RestoreBootstrapEnabled reports whether the restore bootstrap applies to cr.
func RestoreBootstrapEnabled(cr *api.PerconaServerMongoDB) bool {
	return cr.CompareVersion("1.24.0") >= 0
}

// RestoreBootstrapReplsets returns the replsets listed in the restore bootstrap
// annotation of annotations.
func RestoreBootstrapReplsets(annotations map[string]string) []string {
	v := annotations[naming.AnnotationRestoreBootstrap]
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// SetRestoreBootstrapReplsets lists replsets in the restore bootstrap annotation of
// annotations, or removes the annotation when replsets is empty. It returns the
// annotations, allocated when nil.
func SetRestoreBootstrapReplsets(annotations map[string]string, replsets []string) map[string]string {
	if len(replsets) == 0 {
		delete(annotations, naming.AnnotationRestoreBootstrap)
		return annotations
	}
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[naming.AnnotationRestoreBootstrap] = strings.Join(replsets, ",")
	return annotations
}

// RestoreBootstrapSize returns how many mongod members of rs start first after a
// restore. It is false when the bootstrap does not apply to rs:
//   - starting every member is already safe, because they are a majority;
//   - the mongod members alone are not a majority of the voting members;
//   - rs has external voting members, whose state the operator doesn't control:
//     counting them as running could leave too few members to elect a primary.
func RestoreBootstrapSize(rs *api.ReplsetSpec) (int32, bool) {
	if slices.ContainsFunc(rs.ExternalNodes, func(n *api.ExternalNode) bool { return n.Votes > 0 }) {
		return 0, false
	}

	voters := rs.Size
	held := false
	if rs.Arbiter.Enabled && rs.Arbiter.Size > 0 {
		voters += rs.Arbiter.Size
		held = true
	}
	if rs.Hidden.Enabled && rs.Hidden.Size > 0 {
		voters += rs.Hidden.Size
		held = true
	}
	voters = min(voters, mongo.MaxVotingMembers)

	majority := voters/2 + 1
	if rs.Size < majority || (majority == rs.Size && !held) {
		return 0, false
	}
	return majority, true
}

// InRestoreBootstrap reports whether rs is in its restore bootstrap according to the
// annotations, which are cr's own unless the caller read fresher ones.
func InRestoreBootstrap(cr *api.PerconaServerMongoDB, annotations map[string]string, rs *api.ReplsetSpec) bool {
	if !RestoreBootstrapEnabled(cr) || !slices.Contains(RestoreBootstrapReplsets(annotations), rs.Name) {
		return false
	}
	_, ok := RestoreBootstrapSize(rs)
	return ok
}

// RestoreBootstrapDone reports whether a primary exists and a write of the replset
// is majority-committed. The commit point is null until then.
func RestoreBootstrapDone(status *mongo.Status) bool {
	if status.Primary() == nil || status.Optimes == nil || status.Optimes.LastCommittedOpTime == nil {
		return false
	}
	return !status.Optimes.LastCommittedOpTime.Timestamp.IsZero()
}

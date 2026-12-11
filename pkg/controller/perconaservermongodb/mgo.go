package perconaservermongodb

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	"github.com/percona/percona-server-mongodb-operator/pkg/util"
)

var errReplsetLimit = fmt.Errorf("maximum replset member (%d) count reached", mongo.MaxMembers)

func defaultRWConcern(cr *api.PerconaServerMongoDB) (string, string, int) {
	readConcern, writeConcernW, writeConcernWTimeout := mongo.DefaultReadConcern, mongo.DefaultWriteConcern, 0
	c := cr.Spec.DefaultRWConcern
	if c == nil {
		return readConcern, writeConcernW, writeConcernWTimeout
	}
	if c.ReadConcern != "" {
		readConcern = c.ReadConcern
	}
	if c.WriteConcern != nil {
		if c.WriteConcern.W != "" {
			writeConcernW = c.WriteConcern.W
		}
		writeConcernWTimeout = c.WriteConcern.WTimeout
	}
	return readConcern, writeConcernW, writeConcernWTimeout
}

// isUnsafePSA reports whether the topology is an unsafe primary-secondary-
// arbiter, for which votes are left even and the arbiter is dropped while only
// one data member votes.
//
// A replset under the implicit vote policy (legacy, or instances[] made only of
// reserved names without rsConfig) keeps the rule it always had: two mongod
// members, one arbiter and no nonVoting group, with hidden members not taken
// into account. Changing it would reconfigure the votes of an existing cluster
// on upgrade. Under the explicit policy there is no such history, so the
// replset is a PSA when it has exactly two data-bearing voters, one arbiter and
// no non-voting member.
func isUnsafePSA(cr *api.PerconaServerMongoDB, set *membergroup.Set) bool {
	if !cr.Spec.Unsafe.ReplsetSize {
		return false
	}

	if set.GetPolicy() == membergroup.PolicyImplicit {
		mongod, ok := set.GetByName(naming.GroupMongod)
		if !ok || mongod.Replicas != 2 {
			return false
		}
		arbiter, ok := set.GetByName(naming.GroupArbiter)
		if !ok || arbiter.Replicas != 1 {
			return false
		}
		_, hasNonVoting := set.GetByName(naming.GroupNonVoting)
		return !hasNonVoting
	}

	return set.GetDataBearingVoterCount() == 2 &&
		set.GetArbiterMemberCount() == 1 &&
		set.GetNonVotingMemberCount() == 0
}

// PSA replsets need the explicit push since MongoDB's implicit default is w:1; user-set
// values must also be propagated. Sharded clusters are handled via mongos.
func shouldSetDefaultRWConcern(cr *api.PerconaServerMongoDB, set *membergroup.Set, replset *api.ReplsetSpec) bool {
	if cr.Spec.Sharding.Enabled {
		return false
	}

	for _, ext := range replset.ExternalNodes {
		if ext != nil && ext.ArbiterOnly {
			return true
		}
	}

	// Any arbiter in any group changes the implicit default write concern, so
	// the explicit default has to be set before the topology change lands.
	return set.GetArbiterMemberCount() > 0 || cr.Spec.DefaultRWConcern != nil
}

// dnsResolver resolves hostnames to IP addresses. It is satisfied by
// *net.Resolver and can be replaced in tests.
type dnsResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// resolver returns the configured DNS resolver, falling back to the default
// system resolver when none is set.
func (r *ReconcilePerconaServerMongoDB) resolver() dnsResolver {
	if r.dnsResolver != nil {
		return r.dnsResolver
	}
	return net.DefaultResolver
}

// hostResolvable reports whether host resolves to at least one IP address.
// A resolver error is returned to the caller; a successful lookup with no
// addresses returns (false, nil).
func hostResolvable(ctx context.Context, resolver dnsResolver, host string) (bool, error) {
	ips, err := resolver.LookupIPAddr(ctx, strings.TrimSuffix(host, ".")+".")
	if err != nil {
		return false, err
	}
	return len(ips) > 0, nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileCluster(ctx context.Context, cr *api.PerconaServerMongoDB, replset *api.ReplsetSpec, mongosPods []corev1.Pod) (api.AppState, map[string]api.ReplsetMemberStatus, error) {
	log := logf.FromContext(ctx)

	replsetSize := replset.GetSize()

	set, err := membergroup.Resolve(cr, replset)
	if err != nil {
		return api.AppStateError, nil, errors.Wrap(err, "resolve member group")
	}

	physicalRestoreInProgress, err := r.physicalRestoreInProgress(ctx, cr, set)
	if err != nil {
		return api.AppStateError, nil, errors.Wrap(err, "check if restore in progress")
	}

	if physicalRestoreInProgress {
		return api.AppStateInit, nil, nil
	}

	if replsetSize == 0 {
		return api.AppStateReady, make(map[string]api.ReplsetMemberStatus), nil
	}

	pods, err := psmdb.GetRSPods(ctx, r.client, cr, replset.Name)
	if err != nil {
		return api.AppStateInit, nil, errors.Wrap(err, "failed to get replset pods")
	}

	// all pods needs to be scheduled to reconcile
	if int(replsetSize) > len(pods.Items) {
		for _, pod := range pods.Items {
			for _, containerStatus := range pod.Status.ContainerStatuses {
				if containerStatus.State.Waiting != nil && containerStatus.State.Waiting.Reason == "CrashLoopBackOff" {
					return api.AppStateError, nil, errors.Errorf("pod %s is in CrashLoopBackOff state", pod.Name)
				}
			}
		}
		log.Info("Waiting for the pods", "replset", replset.Name, "size", replsetSize, "pods", len(pods.Items))
		return api.AppStateInit, nil, nil
	}

	if cr.MCSEnabled() {
		seList, err := psmdb.GetExportedServices(ctx, r.client, cr)
		if err != nil {
			return api.AppStateError, nil, errors.Wrap(err, "get exported services")
		}

		if len(seList.Items) == 0 {
			log.Info("waiting for service exports")
			return api.AppStateInit, nil, nil
		}

		for _, se := range seList.Items {
			imported, err := psmdb.IsServiceImported(ctx, r.client, cr, se.Name)
			if err != nil {
				return api.AppStateError, nil, errors.Wrapf(err, "check if service is imported for %s", se.Name)
			}
			if !imported {
				log.Info("waiting for service import", "replset", replset.Name, "serviceExport", se.Name)
				return api.AppStateInit, nil, nil
			}
			// check if the hostname is resolvable yet; DNS may lag behind the service import
			if !cr.Status.Replsets[replset.Name].Initialized {
				host := psmdb.GetMCSHost(cr, se.Name)
				resolved, err := hostResolvable(ctx, r.resolver(), host)
				if err != nil || !resolved {
					log.Info("waiting for imported service hostname to resolve to an IP", "replset", replset.Name, "host", host, "error", err)
					return api.AppStateInit, nil, nil
				}
			}
		}
	}

	// We don't retry if replset is initialized to not delay initialization,
	// after init we start retrying to not force reconfig replset on a transient error
	var opts []mongo.ConfigOption
	if !cr.Status.Replsets[replset.Name].Initialized {
		opts = append(opts, mongo.WithoutRetry())
	}
	cli, err := r.mongoClientWithRole(ctx, cr, replset, api.RoleClusterAdmin, opts...)
	if err != nil {
		if cr.Spec.Unmanaged {
			return api.AppStateInit, nil, nil
		}
		if cr.Status.Replsets[replset.Name].Initialized {
			if errors.As(err, &topology.ServerSelectionError{}) && strings.Contains(err.Error(), "ReplicaSetNoPrimary") {
				log.Error(err, "FULL CLUSTER CRASH")

				err := r.handleReplicaSetNoPrimary(ctx, cr, replset, set, pods.Items)
				if err != nil {
					return api.AppStateError, nil, errors.Wrap(err, "handle ReplicaSetNoPrimary")
				}

				return api.AppStateError, nil, nil
			}

			return api.AppStateError, nil, errors.Wrap(err, "dial")
		}

		pod, primary, err := r.handleReplsetInit(ctx, cr, replset, set)
		if err != nil {
			if errors.Is(err, errNoRunningMongodContainers) {
				return api.AppStateInit, nil, nil
			}
			return api.AppStateInit, nil, errors.Wrap(err, "handleReplsetInit")
		}

		err = r.createOrUpdateSystemUsers(ctx, cr, replset)
		if err != nil {
			return api.AppStateInit, nil, errors.Wrap(err, "create system users")
		}

		rs := cr.Status.Replsets[replset.Name]
		rs.Initialized = true
		rs.Members = map[string]api.ReplsetMemberStatus{pod.Name: *primary}
		cr.Status.Replsets[replset.Name] = rs

		cr.Status.AddCondition(api.ClusterCondition{
			Status:             api.ConditionTrue,
			Type:               api.AppStateInit,
			Message:            replset.Name,
			LastTransitionTime: metav1.NewTime(time.Now()),
		})

		return api.AppStateInit, rs.Members, nil
	}
	defer func() {
		if err := cli.Disconnect(ctx); err != nil {
			log.Error(err, "failed to close connection")
		}
	}()

	if cr.Spec.Unmanaged {
		status, err := cli.RSStatus(ctx)
		if err != nil {
			return api.AppStateError, nil, errors.Wrap(err, "failed to get rs status")
		}
		if status.Primary() == nil {
			return api.AppStateInit, nil, nil
		}
		return api.AppStateReady, nil, nil
	}

	rstRunning, err := r.isRestoreRunning(ctx, cr)
	if err != nil {
		return api.AppStateInit, nil, errors.Wrap(err, "failed to check running restore")
	}

	if !rstRunning {
		err = r.createOrUpdateSystemUsers(ctx, cr, replset)
		if err != nil {
			return api.AppStateInit, nil, errors.Wrap(err, "create system users")
		}
	}

	// this can happen if cluster is initialized but status update failed
	if !cr.Status.Replsets[replset.Name].Initialized {
		rs := cr.Status.Replsets[replset.Name]
		rs.Initialized = true
		cr.Status.Replsets[replset.Name] = rs

		cr.Status.AddCondition(api.ClusterCondition{
			Status:             api.ConditionTrue,
			Type:               api.AppStateInit,
			Message:            replset.Name,
			LastTransitionTime: metav1.NewTime(time.Now()),
		})

		return api.AppStateInit, nil, nil
	}

	// mongos may not be reachable until it's updated
	mongosFirst, err := r.shouldUpdateMongosFirst(ctx, cr)
	if err != nil {
		return api.AppStateError, nil, errors.Wrap(err, "should update mongos first")
	}

	if cr.Spec.Sharding.Enabled &&
		cr.Spec.Sharding.Mongos.Size > 0 &&
		!rstRunning &&
		!mongosFirst &&
		replset.ClusterRole == api.ClusterRoleShardSvr {

		rsStatus := cr.Status.Replsets[replset.Name]
		addedAsShard := rsStatus.AddedAsShard != nil && *rsStatus.AddedAsShard

		switch {
		case addedAsShard && replsetPVCShrinkInProgress(cr, set):
			// The replset status stays Init until the shrink finishes, but the
			// members it replaces must be reconciled in the meantime.
			log.V(1).Info("PVC shrink in progress, reconciling shard members", "replset", replset.Name)
		case len(mongosPods) > 0 &&
			rsStatus.Initialized &&
			rsStatus.Status == api.AppStateReady &&
			cr.Status.Mongos != nil &&
			cr.Status.Mongos.Status == api.AppStateReady:

			// mongos can't be reached through hostnames missing from the certificate it runs,
			// e.g. per-pod services right after servicePerPod is enabled
			certOK, err := r.mongosCertCoversHosts(ctx, cr)
			if err != nil {
				return api.AppStateError, nil, errors.Wrap(err, "check mongos certificate")
			}
			if !certOK {
				log.V(1).Info("Waiting for mongos to serve a certificate valid for its hostnames", "replset", replset.Name)
				break
			}

			mongosSession, err := r.mongosClientWithRole(ctx, cr, api.RoleClusterAdmin)
			if err != nil {
				return api.AppStateError, nil, errors.Wrap(err, "failed to get mongos connection")
			}

			defer func() {
				err := mongosSession.Disconnect(ctx)
				if err != nil {
					log.Error(err, "failed to close mongos connection")
				}
			}()

			readConcern, writeConcernW, writeConcernWTimeout := defaultRWConcern(cr)
			err = mongosSession.SetDefaultRWConcern(ctx, readConcern, writeConcernW, writeConcernWTimeout)
			// SetDefaultRWConcern introduced in MongoDB 4.4
			if err != nil && !strings.Contains(err.Error(), "CommandNotFound") {
				return api.AppStateError, nil, errors.Wrap(err, "set default RW concern")
			}

			rsName := replset.Name
			name, err := replset.CustomReplsetName()
			if err == nil {
				rsName = name
			}

			in, err := inShard(ctx, mongosSession, rsName)
			if err != nil {
				return api.AppStateError, nil, errors.Wrap(err, "get shard")
			}

			if !in {
				log.Info("adding rs to shard", "rs", rsName)
				err := r.handleRsAddToShard(ctx, cr, replset, set, mongosPods[0])
				if err != nil {
					return api.AppStateError, nil, errors.Wrap(err, "add shard")
				}

				log.Info("added to shard", "rs", rsName)
			}

			rsStatus.AddedAsShard = new(true)
			cr.Status.Replsets[replset.Name] = rsStatus
		default:
			// Keep the members recorded on init. Smart update waits for them,
			// and mongos isn't created until smart update finishes.
			return api.AppStateInit, rsStatus.Members, nil
		}
	}

	if shouldSetDefaultRWConcern(cr, set, replset) {
		readConcern, writeConcernW, writeConcernWTimeout := defaultRWConcern(cr)
		err := cli.SetDefaultRWConcern(ctx, readConcern, writeConcernW, writeConcernWTimeout)
		// SetDefaultRWConcern introduced in MongoDB 4.4
		if err != nil && !strings.Contains(err.Error(), "CommandNotFound") {
			return api.AppStateError, nil, errors.Wrap(err, "set default RW concern")
		}
	}

	rsMembers, liveMembers, votesPending, err := r.updateConfigMembers(ctx, cli, cr, replset, set, pods.Items)
	if err != nil {
		return api.AppStateError, nil, errors.Wrap(err, "failed to update config members")
	}

	if votesPending {
		log.Info("Replset is not ready, voting changes are pending", "replset", replset.Name)
		return api.AppStateInit, rsMembers, nil
	}

	if liveMembers == len(pods.Items) {
		return api.AppStateReady, rsMembers, nil
	}

	log.V(1).Info("Replset is not ready", "liveMembers", liveMembers, "pods", len(pods.Items))

	return api.AppStateInit, rsMembers, nil
}

func (r *ReconcilePerconaServerMongoDB) getConfigMemberForPod(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	set *membergroup.Set,
	id int,
	pod *corev1.Pod,
) (mongo.ConfigMember, error) {
	host, err := psmdb.MongoHost(ctx, r.client, cr, cr.Spec.ClusterServiceDNSMode, rs, rs.Expose.Enabled, *pod)
	if err != nil {
		return mongo.ConfigMember{}, errors.Wrapf(err, "get host for pod %s", pod.Name)
	}

	group, ok := set.GetByLabels(pod.Labels)
	if !ok {
		return mongo.ConfigMember{}, errors.Errorf(
			"pod %s belongs to no declared member group (component %q) in replset %s",
			pod.Name, pod.Labels[naming.LabelKubernetesComponent], rs.Name)
	}

	member := mongo.ConfigMember{
		ID:   id,
		Host: host,
		// Always true. buildIndexes is not exposed (D4) and the operator has
		// always written true for every member.
		BuildIndexes: true,
		Priority:     group.Member.Priority,
		Votes:        group.Member.Votes,
		Hidden:       group.Member.Hidden,
		ArbiterOnly:  group.Member.ArbiterOnly,
	}

	if horizons, ok := rs.GetHorizons(true)[pod.Name]; ok && len(horizons) > 0 {
		member.Horizons = horizons
	}

	overrides := rs.ReplsetOverrides[pod.Name]

	identityTags := mongo.ReplsetTags{
		"nodeName":    pod.Spec.NodeName,
		"podName":     pod.Name,
		"serviceName": cr.Name,
	}
	nodeLabels, labelErr := psmdb.GetNodeLabels(ctx, r.client, cr, *pod)
	if labelErr == nil {
		identityTags["region"] = nodeLabels[corev1.LabelTopologyRegion]
		identityTags["zone"] = nodeLabels[corev1.LabelTopologyZone]
	}

	if set.GetPolicy() == membergroup.PolicyImplicit {
		return r.setImplicitMemberConfig(member, group, rs, overrides, identityTags), nil
	}

	if !member.ArbiterOnly {
		member.Tags = util.MapMerge(
			util.MapCopy(group.Member.Tags),
			overrides.Tags,
			identityTags,
		)
	}

	requiresZeroPriority := member.ArbiterOnly || member.Hidden || member.Votes == 0
	switch {
	case overrides.Priority != nil:
		if requiresZeroPriority && *overrides.Priority != 0 {
			return mongo.ConfigMember{}, errors.Errorf(
				"spec.replsets[%s].replsetOverrides[%s].priority: instance %q requires priority 0",
				rs.Name, pod.Name, group.Name)
		}
		member.Priority = *overrides.Priority
	case member.Priority > 0 && compareTags(member.Tags, rs.PrimaryPreferTagSelector):
		member.Priority++
	}

	return member, nil
}

// setImplicitMemberConfig is used when member config is inferred implicitly,
// i.e, when using the base replset and hidden, non-voting, or arbiter blocks (and not using []instances)
func (r *ReconcilePerconaServerMongoDB) setImplicitMemberConfig(
	member mongo.ConfigMember,
	group membergroup.Group,
	rs *api.ReplsetSpec,
	overrides api.ReplsetOverride,
	identityTags mongo.ReplsetTags,
) mongo.ConfigMember {
	member.Priority = mongo.DefaultPriority
	member.Votes = mongo.DefaultVotes
	member.Hidden = false
	member.ArbiterOnly = false

	if overrides.Priority != nil {
		member.Priority = *overrides.Priority
	}

	tags := util.MapMerge(mongo.ReplsetTags{
		"nodeName":    identityTags["nodeName"],
		"podName":     identityTags["podName"],
		"serviceName": identityTags["serviceName"],
	}, overrides.Tags)

	if _, ok := identityTags["region"]; ok {
		tags = util.MapMerge(tags, mongo.ReplsetTags{
			"region": identityTags["region"],
			"zone":   identityTags["zone"],
		})
	}

	if compareTags(tags, rs.PrimaryPreferTagSelector) {
		member.Priority = mongo.DefaultPriority + 1
	}

	switch group.Name {
	case naming.GroupArbiter:
		member.ArbiterOnly = true
		member.Priority = 0
	case naming.GroupNonVoting:
		member.Tags = util.MapMerge(mongo.ReplsetTags{naming.ComponentNonVoting: "true"}, tags)
		member.Priority = 0
		member.Votes = 0
	case naming.GroupHidden:
		member.Hidden = true
		member.Tags = util.MapMerge(mongo.ReplsetTags{naming.ComponentHidden: "true"}, tags)
		member.Priority = 0
		member.Votes = 1
	default: // mongod, including the config server
		member.Tags = tags
	}

	return member
}

func (r *ReconcilePerconaServerMongoDB) getConfigMemberForExternalNode(id int, extNode api.ExternalNode) mongo.ConfigMember {
	member := mongo.ConfigMember{
		ID:           id,
		Votes:        extNode.Votes,
		Priority:     extNode.Priority,
		BuildIndexes: true,
		ArbiterOnly:  extNode.ArbiterOnly,
	}

	if !extNode.ArbiterOnly {
		member.Tags = mongo.ReplsetTags{"external": "true"}
	}

	member.Host = extNode.HostPort()

	for k, v := range extNode.Tags {
		if member.Tags == nil {
			member.Tags = make(mongo.ReplsetTags)
		}
		member.Tags[k] = v
	}

	horizons := make(map[string]string)
	for h, domain := range extNode.Horizons {
		d := domain
		if !strings.Contains(d, ":") {
			d = fmt.Sprintf("%s:%d", d, api.DefaultMongoPort)
		}
		horizons[h] = d
	}
	if len(horizons) > 0 {
		member.Horizons = horizons
	}

	return member
}

func (r *ReconcilePerconaServerMongoDB) updateConfigMembers(
	ctx context.Context,
	cli mongo.Client,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	set *membergroup.Set,
	pods []corev1.Pod,
) (map[string]api.ReplsetMemberStatus, int, bool, error) {
	log := logf.FromContext(ctx)
	// Primary with a Secondary and an Arbiter (PSA)
	unsafePSA := isUnsafePSA(cr, set)

	cnf, err := cli.ReadConfig(ctx)
	if err != nil {
		return nil, 0, false, errors.Wrap(err, "get replset config")
	}

	rsStatus, err := cli.RSStatus(ctx)
	if err != nil {
		return nil, 0, false, errors.Wrap(err, "get replset status")
	}

	members := mongo.ConfigMembers{}
	for key := range pods {
		if key >= mongo.MaxMembers {
			log.Error(errReplsetLimit, "skipping replset member", "rs", rs.Name)
			break
		}
		member, err := r.getConfigMemberForPod(ctx, cr, rs, set, key, &pods[key])
		if err != nil {
			return nil, 0, false, errors.Wrapf(err, "get config member for pod %s", pods[key].Name)
		}
		members = append(members, member)
	}

	// sort config members by priority, descending
	sort.SliceStable(members, func(i, j int) bool {
		return members[i].Priority > members[j].Priority
	})

	memberC := len(members)
	for i, extNode := range rs.ExternalNodes {
		if memberC+i+1 > mongo.MaxMembers {
			log.Error(errReplsetLimit, "skipping replset member", "rs", rs.Name)
			break
		}

		members = append(members, r.getConfigMemberForExternalNode(memberC+i, *extNode))
	}

	if member, changed := cnf.Members.FixMemberHostnames(ctx, members, rsStatus); changed {
		if member.State == mongo.MemberStatePrimary {
			log.Info("Stepping down the primary", "member", member.Name)
			if err := cli.StepDown(ctx, 60, false); err != nil {
				return nil, 0, false, errors.Wrap(err, "step down primary")
			}
		}

		cnf.Version++

		log.Info("Fixing hostname of member", "replset", rs.Name, "id", member.Id, "member", member.Name)

		if err := cli.WriteConfig(ctx, cnf, false); err != nil {
			return nil, 0, false, errors.Wrap(err, "fix member hostname: write mongo config")
		}

		return nil, 0, false, nil
	}

	if cnf.Members.FixMemberConfigs(ctx, members) {
		cnf.Version++

		log.Info("Fixing member configurations", "replset", rs.Name)

		if err := cli.WriteConfig(ctx, cnf, false); err != nil {
			return nil, 0, false, errors.Wrap(err, "fix member configurations: write mongo config")
		}
	}

	if cnf.Members.RemoveOld(ctx, members) {
		cnf.Version++

		log.Info("Removing old nodes", "replset", rs.Name)

		err = cli.WriteConfig(ctx, cnf, false)
		if err != nil {
			if strings.Contains(err.Error(), "NodeNotFound") {
				log.V(1).Info("NodeNotFound error during replset reconfig after removing old members, will retry on next reconcile", "replset", rs.Name)
				return nil, 0, false, nil
			}
			return nil, 0, false, errors.Wrap(err, "delete: write mongo config")
		}
	}

	if cnf.Members.RemoveArbiterIfNeeded(ctx, unsafePSA) {
		cnf.Version++

		log.Info("Removing arbiter members", "replset", rs.Name)

		if err := cli.WriteConfig(ctx, cnf, false); err != nil {
			return nil, 0, false, errors.Wrap(err, "remove arbiter if needed: write mongo config")
		}
	} else if cnf.Members.AddNew(ctx, members) {
		cnf.Version++

		log.Info("Adding new nodes", "replset", rs.Name)

		if err := cli.WriteConfig(ctx, cnf, false); err != nil {
			return nil, 0, false, errors.Wrap(err, "add new: write mongo config")
		}
	}

	if cnf.Members.ExternalNodesChanged(members) {
		cnf.Version++

		log.Info("Updating external nodes", "replset", rs.Name)

		err = cli.WriteConfig(ctx, cnf, false)
		if err != nil {
			return nil, 0, false, errors.Wrap(err, "update external nodes: write mongo config")
		}
	}

	primaryHost := ""
	if primary := rsStatus.Primary(); primary != nil {
		primaryHost = primary.Name
	}

	votesPending, err := applyMemberConfig(ctx, cli, &cnf, members, set, unsafePSA, primaryHost)
	if err != nil {
		return nil, 0, false, errors.Wrapf(err, "apply member config: replset %s", rs.Name)
	}

	rsStatus, err = cli.RSStatus(ctx)
	if err != nil {
		return nil, 0, false, errors.Wrap(err, "unable to get replset members")
	}

	rsMembers := make(map[string]api.ReplsetMemberStatus)
	liveMembers := countLiveMembers(rsStatus, cnf, rs, rsMembers)

	return rsMembers, liveMembers, votesPending, nil
}

// number of seconds for the outgoing primary to stay out of the election after a handover.
const stepDownSeconds = 60

// applyMemberConfig converges the mutable settings of the live replset config
// on the desired members and writes the config back if anything changed.
//
// The two topology policies converge differently:
//   - PolicyImplicit derives votes and priorities from the members themselves
//     via UpdateVotes, which also changes at most one member's votes per call.
//   - PolicyExplicit applies what the user declared per member group through
//     ApplyMemberConfig, which changes at most one member's votes per call.
//
// It reports pending when another voting change is still outstanding: the
// caller must stop and let the next reconciliation re-read the live config and
// call again.
func applyMemberConfig(
	ctx context.Context,
	cli mongo.Client,
	cnf *mongo.RSConfig,
	members mongo.ConfigMembers,
	set *membergroup.Set,
	unsafePSA bool,
	primaryHost string,
) (bool, error) {
	log := logf.FromContext(ctx)
	rsName := set.GetReplsetName()

	if set.GetPolicy() == membergroup.PolicyImplicit {
		changed, pending := cnf.Members.UpdateVotes(ctx, members, unsafePSA, primaryHost)
		if !changed {
			return pending, nil
		}

		cnf.Version++

		log.Info("Configuring member votes and priorities", "replset", rsName)

		if err := cli.WriteConfig(ctx, *cnf, false); err != nil {
			return false, errors.Wrap(err, "set votes: write mongo config")
		}

		return pending, nil
	}

	changed, votePending, stepDownPrimary, err := cnf.Members.ApplyMemberConfig(ctx, members, primaryHost)
	if err != nil {
		return false, err
	}

	if changed {
		cnf.Version++

		log.Info("Applying member configuration", "replset", rsName,
			"votingChangePending", votePending)

		if err := cli.WriteConfig(ctx, *cnf, false); err != nil {
			return false, errors.Wrap(err, "apply member config: write mongo config")
		}
	}

	// We cannot reconfigure the primary out of being electable (votes 0 -> 1),
	// so it needs to step down and the change is re-applied next pass.
	if stepDownPrimary && !changed {
		log.Info("handing the primary over so its member configuration can be applied",
			"replset", rsName, "primary", primaryHost)

		if err := cli.StepDown(ctx, stepDownSeconds, false); err != nil {
			return false, errors.Wrap(err, "step down primary: apply member config")
		}
	}

	if votePending {
		log.V(1).Info("More voting changes outstanding, will continue next reconcile",
			"replset", rsName)
	}

	return votePending, nil
}

// countLiveMembers counts the members reported as live (primary, secondary or
// arbiter) in the replset status, ignoring external members and external
// arbiters. It also populates rsMembers with the status of every member that
// maps to an operator-managed pod (identified by the podName tag).
func countLiveMembers(rsStatus mongo.Status, cnf mongo.RSConfig, rs *api.ReplsetSpec, rsMembers map[string]api.ReplsetMemberStatus) int {
	count := 0
	for _, member := range rsStatus.Members {
		var cm mongo.ConfigMember

		for i := range cnf.Members {
			if member.Id == cnf.Members[i].ID {
				cm = cnf.Members[i]
				break
			}
		}

		if _, ok := cm.Tags["external"]; ok {
			continue
		}

		// arbiters can't have tags
		if cm.ArbiterOnly && isExternalArbiter(cm, rs) {
			continue
		}

		if podName, ok := cm.Tags["podName"]; ok {
			rsMembers[podName] = api.ReplsetMemberStatus{
				Name:     member.Name,
				State:    member.State,
				StateStr: member.StateStr,
			}
		}

		switch member.State {
		case mongo.MemberStatePrimary, mongo.MemberStateSecondary, mongo.MemberStateArbiter:
			count++
		}
	}

	return count
}

func isExternalArbiter(cm mongo.ConfigMember, rs *api.ReplsetSpec) bool {
	for _, extNode := range rs.ExternalNodes {
		if !extNode.ArbiterOnly {
			continue
		}

		if cm.Host == extNode.HostPort() {
			return true
		}
	}

	return false
}

func inShard(ctx context.Context, client mongo.Client, rsName string) (bool, error) {
	shardList, err := client.ListShard(ctx)
	if err != nil {
		return false, errors.Wrap(err, "unable to get shard list")
	}

	for _, shard := range shardList.Shards {
		if shard.ID == rsName {
			return true, nil
		}
	}

	return false, nil
}

var errNoRunningMongodContainers = errors.New("no mongod containers in running state")

// mongoExpression creates a mongodb shell call with a JSON-encoded argument
func mongoExpression(function string, argument any) (string, error) {
	arg, err := json.Marshal(argument)
	if err != nil {
		return "", errors.Wrap(err, "marshal mongo expression argument")
	}

	return fmt.Sprintf("%s(%s)", function, arg), nil
}

func mongoInitAdminUser(user, pwd string) (string, error) {
	expr, err := mongoExpression(`db.getSiblingDB("admin").createUser`, map[string]any{
		"user":  user,
		"pwd":   pwd,
		"roles": []string{"userAdminAnyDatabase"},
	})
	if err != nil {
		return "", errors.Wrap(err, "create user admin expression")
	}

	return "'" + strings.ReplaceAll(expr, "'", `'"'"'`) + "'", nil
}

func (r *ReconcilePerconaServerMongoDB) removeRSFromShard(ctx context.Context, cr *api.PerconaServerMongoDB, rsName string) error {
	log := logf.FromContext(ctx)

	if !cr.Spec.Sharding.Enabled {
		return nil
	}

	cli, err := r.mongosClientWithRole(ctx, cr, api.RoleClusterAdmin)
	if err != nil {
		return errors.Errorf("failed to get mongos connection: %v", err)
	}

	defer func() {
		err := cli.Disconnect(ctx)
		if err != nil {
			log.Error(err, "failed to close mongos connection")
		}
	}()

	for {
		resp, err := cli.RemoveShard(ctx, rsName)
		if err != nil {
			return errors.Wrap(err, "remove shard")
		}

		if resp.State == mongo.ShardRemoveCompleted {
			log.Info(resp.Msg, "shard", rsName)
			return nil
		}

		log.Info(resp.Msg,
			"shard", rsName,
			"note", resp.Note,
			"dbsToMove", resp.DBsToMove,
			"remaining dbs", resp.Remaining.DBs,
			"remaining chunks", resp.Remaining.Chunks,
			"remaining jumbo chunks", resp.Remaining.JumboChunks)

		time.Sleep(10 * time.Second)
	}
}

// handleRsAddToShard registers the replica set with the sharded cluster.
//
// The seed host has to be an electable member. mongos discovers the rest of the
// set from it, and neither a hidden member (absent from the hello response) nor
// an arbiter (holds no data) can serve that role. bootstrapPod applies that
// rule, and it knows the owning group's container name, which is not "mongod"
// for every group.
func (r *ReconcilePerconaServerMongoDB) handleRsAddToShard(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	set *membergroup.Set,
	mongosPod corev1.Pod,
) error {
	if !isContainerAndPodRunning(mongosPod, "mongos") || !isPodReady(mongosPod) {
		return errors.New("mongos pod is not ready")
	}

	rspod, _, err := r.bootstrapPod(ctx, cr, replset, set)
	if err != nil {
		return errors.Wrap(err, "get seed pod")
	}

	host, err := psmdb.MongoHost(ctx, r.client, cr, cr.Spec.ClusterServiceDNSMode, replset, replset.Expose.Enabled, *rspod)
	if err != nil {
		return errors.Wrapf(err, "get rsPod %s host", rspod.Name)
	}

	cli, err := r.mongosClientWithRole(ctx, cr, api.RoleClusterAdmin)
	if err != nil {
		return errors.Wrap(err, "failed to get mongos client")
	}

	defer func() {
		err := cli.Disconnect(ctx)
		if err != nil {
			logf.FromContext(ctx).Error(err, "failed to close mongos connection")
		}
	}()

	rsName := replset.Name
	name, err := replset.CustomReplsetName()
	if err == nil {
		rsName = name
	}

	err = cli.AddShard(ctx, rsName, host)
	if err != nil {
		return errors.Wrap(err, "failed to add shard")
	}

	return nil
}

// handleReplsetInit initializes the replset within the first running pod's mongod container.
// This must be run from within the running container to utilize the MongoDB Localhost Exception.
//
// See: https://www.mongodb.com/docs/manual/core/localhost-exception/
func (r *ReconcilePerconaServerMongoDB) handleReplsetInit(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	set *membergroup.Set,
) (*corev1.Pod, *api.ReplsetMemberStatus, error) {
	log := logf.FromContext(ctx)

	pod, group, err := r.bootstrapPod(ctx, cr, replset, set)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get bootstrap pod")
	}

	replsetName := replset.Name
	if name, err := replset.CustomReplsetName(); err == nil {
		replsetName = name
	}

	log.Info("initiating replset", "replset", replsetName, "pod", pod.Name, "group", group.Name)

	member, err := r.getConfigMemberForPod(ctx, cr, replset, set, 0, pod)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "get config member for pod %s", pod.Name)
	}

	var errb, outb bytes.Buffer

	err = r.clientcmd.Exec(ctx, pod, group.ContainerName, []string{"mongod", "--version"}, nil, &outb, &errb, false)
	if err != nil {
		return nil, nil, fmt.Errorf("exec --version: %v / %s / %s", err, outb.String(), errb.String())
	}

	mongoArgs := []string{"mongosh"}
	if strings.Contains(outb.String(), "v4.4") || strings.Contains(outb.String(), "v5.0") {
		mongoArgs[0] = "mongo"
	}

	if cr.TLSEnabled() {
		mongoArgs = append(mongoArgs, "--tls", "--tlsCertificateKeyFile", "/tmp/tls.pem", "--tlsAllowInvalidCertificates", "--tlsCAFile", "/etc/mongodb-ssl/ca.crt")
	}

	mongoArgs = append(mongoArgs, "--port", fmt.Sprint(replset.GetPort()))
	mongoCmd := strings.Join(mongoArgs, " ")

	replsetInitExpression, err := mongoExpression("rs.initiate", map[string]any{
		"_id":     replsetName,
		"version": 1,
		"members": []mongo.ConfigMember{member},
	})
	if err != nil {
		return nil, nil, errors.Wrap(err, "create replset config expression")
	}

	errb.Reset()
	outb.Reset()
	err = r.clientcmd.Exec(ctx, pod, group.ContainerName, mongoArgs, strings.NewReader(replsetInitExpression+"\n"), &outb, &errb, false)
	if err != nil {
		return nil, nil, fmt.Errorf("exec rs.initiate: %v / %s / %s", err, outb.String(), errb.String())
	}

	backoff := wait.Backoff{
		Steps:    5,
		Duration: 50 * time.Millisecond,
		Factor:   5.0,
		Jitter:   0.1,
	}
	err = retry.OnError(backoff, func(err error) bool { return true }, func() error {
		var stderr, stdout bytes.Buffer

		hello := []string{"sh", "-c",
			mongoCmd + " --quiet --eval 'db.hello().isWritablePrimary'"}
		err := r.clientcmd.Exec(ctx, pod, group.ContainerName, hello, nil, &stdout, &stderr, false)
		if err != nil {
			return errors.Wrapf(err, "run hello stdout: %s, stderr: %s", stdout.String(), stderr.String())
		}

		out := strings.TrimSpace(stdout.String())
		if out != "true" {
			return errors.Errorf("%s is not the writable primary", pod.Name)
		}

		log.Info(pod.Name+" is the writable primary", "replset", replsetName)

		return nil
	})
	if err != nil {
		return nil, nil, errors.Wrap(err, "wait for replset initialization")
	}
	log.Info("replset initialized", "replset", replsetName, "pod", pod.Name)

	if err := r.createUserAdminIfNeeded(ctx, cr, pod, replsetName, group, mongoCmd); err != nil {
		return nil, nil, err
	}

	return pod, &api.ReplsetMemberStatus{
		Name:     member.Host,
		State:    mongo.MemberStatePrimary,
		StateStr: mongo.MemberStateStrings[mongo.MemberStatePrimary],
	}, nil
}

func (r *ReconcilePerconaServerMongoDB) createUserAdminIfNeeded(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	pod *corev1.Pod,
	replsetName string,
	group *membergroup.Group,
	mongoCmd string,
) error {
	log := logf.FromContext(ctx)

	userAdmin, err := getInternalCredentials(ctx, r.client, cr, api.RoleUserAdmin)
	if err != nil {
		return errors.Wrap(err, "failed to get userAdmin credentials")
	}

	canAuth, err := r.userAdminCanAuthenticate(ctx, pod, group, mongoCmd, userAdmin.Username, userAdmin.Password)
	if err != nil {
		return err
	}
	if canAuth {
		log.Info("user admin already exists and can authenticate, skipping creation", "replset", replsetName, "pod", pod.Name, "user", api.RoleUserAdmin)
		return nil
	}

	log.Info("creating user admin", "replset", replsetName, "pod", pod.Name, "user", api.RoleUserAdmin)

	quotedCreateUserExpression, err := mongoInitAdminUser(userAdmin.Username, userAdmin.Password)
	if err != nil {
		return err
	}

	var outb, errb bytes.Buffer
	cmd := []string{
		"sh", "-c",
		fmt.Sprintf(`%s --eval %s`, mongoCmd, quotedCreateUserExpression),
	}

	err = r.clientcmd.Exec(ctx, pod, group.ContainerName, cmd, nil, &outb, &errb, false)
	if err != nil {
		canAuth, authErr := r.userAdminCanAuthenticate(ctx, pod, group, mongoCmd, userAdmin.Username, userAdmin.Password)
		if authErr != nil {
			return fmt.Errorf("exec add admin user: %v / %s / %s; check userAdmin authentication: %v", err, outb.String(), errb.String(), authErr)
		}
		if !canAuth {
			return fmt.Errorf("exec add admin user: %v / %s / %s", err, outb.String(), errb.String())
		}
		log.Info("user admin can authenticate after createUser error, continuing", "replset", replsetName, "pod", pod.Name, "user", api.RoleUserAdmin)
		return nil
	}

	log.Info("user admin created", "replset", replsetName, "pod", pod.Name, "user", api.RoleUserAdmin)
	return nil
}

func (r *ReconcilePerconaServerMongoDB) userAdminCanAuthenticate(
	ctx context.Context,
	pod *corev1.Pod,
	group *membergroup.Group,
	mongoCmd, user, pwd string) (bool, error) {
	log := logf.FromContext(ctx)

	var outb, errb bytes.Buffer
	cmd := []string{
		"sh", "-c",
		fmt.Sprintf(
			`%s --quiet -u '%s' -p '%s' --authenticationDatabase admin --eval 'quit(db.adminCommand({connectionStatus: 1}).authInfo.authenticatedUsers.length > 0 ? 0 : 1)'`,
			mongoCmd,
			strings.ReplaceAll(user, "'", `'"'"'`),
			strings.ReplaceAll(pwd, "'", `'"'"'`),
		),
	}

	if err := r.clientcmd.Exec(ctx, pod, group.ContainerName, cmd, nil, &outb, &errb, false); err != nil {
		if isMongoAuthFailure(err, outb.String(), errb.String()) {
			log.V(1).Info("userAdmin authentication failed", "pod", pod.Name, "error", err, "stdout", outb.String(), "stderr", errb.String())
			return false, nil
		}

		return false, fmt.Errorf("exec userAdmin authentication check: %v / %s / %s", err, outb.String(), errb.String())
	}

	return true, nil
}

func isMongoAuthFailure(err error, stdout, stderr string) bool {
	msg := strings.ToLower(strings.Join([]string{err.Error(), stdout, stderr}, " "))
	return strings.Contains(msg, "authentication failed") ||
		strings.Contains(msg, "auth failed") ||
		strings.Contains(msg, "requires authentication") ||
		strings.Contains(msg, "unauthorized")
}

// handleReplicaSetNoPrimary recovers a replica set that has lost its primary
// by rewriting the live configuration with force from a ready data-bearing
// member, dropping members that no longer have a pod behind them.
func (r *ReconcilePerconaServerMongoDB) handleReplicaSetNoPrimary(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	set *membergroup.Set,
	pods []corev1.Pod,
) error {
	pod, _, err := r.getEligibleMemberPod(ctx, cr, replset, set, IsReadyDataBearingPod)
	if err != nil {
		return errors.Wrap(err, "get a member to recover from")
	}

	if err := r.forceReconfigFromPod(ctx, cr, replset, pods, *pod); err != nil {
		return errors.Wrap(err, "force reconfig member pod")
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) forceReconfigFromPod(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	pods []corev1.Pod,
	targetPod corev1.Pod,
) error {
	log := logf.FromContext(ctx).WithName("handleReplicaSetNoPrimary")
	log.Info("Connecting to pod", "pod", targetPod.Name, "user", api.RoleClusterAdmin)
	cli, err := r.standaloneClientWithRole(ctx, cr, replset, api.RoleClusterAdmin, targetPod)
	if err != nil {
		return errors.Wrap(err, "get standalone mongo client")
	}
	defer func() {
		if err := cli.Disconnect(ctx); err != nil {
			log.Error(err, "failed to close connection")
		}
	}()

	cfg, err := cli.ReadConfig(ctx)
	if err != nil {
		return errors.Wrap(err, "read replset config")
	}

	// Members whose pods are gone still count towards the voting majority, so they can
	// hold the surviving members below the quorum needed to elect a primary. Writing the
	// config back unchanged leaves the replset exactly as it was (even if stuck).
	r.removeUndesiredMembers(ctx, cr, replset, pods, &cfg)

	if err := cli.WriteConfig(ctx, cfg, true); err != nil {
		return errors.Wrap(err, "reconfigure replset")
	}
	return nil
}

// memberHasPod reports whether a config member still has a backing pod.
func memberHasPod(member mongo.ConfigMember, podNames, hosts map[string]struct{}) bool {
	if podName, ok := member.Tags["podName"]; ok {
		if _, exists := podNames[podName]; exists {
			return true
		}
	}

	_, exists := hosts[member.Host]
	return exists
}

// removeUndesiredMembers drops config members that have neither a live pod nor a
// configured external node behind them. It leaves the config untouched when the hosts can't
// be resolved or when dropping them would empty the member list, so an incomplete pod list
// can't wipe the replset: recovery is left to a later reconcile instead.
func (r *ReconcilePerconaServerMongoDB) removeUndesiredMembers(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	replset *api.ReplsetSpec,
	pods []corev1.Pod,
	cfg *mongo.RSConfig,
) {
	log := logf.FromContext(ctx)

	podNames := make(map[string]struct{}, len(pods))
	hosts := make(map[string]struct{}, len(pods)+len(replset.ExternalNodes))
	for _, pod := range pods {
		podNames[pod.Name] = struct{}{}

		host, err := psmdb.MongoHost(ctx, r.client, cr, cr.Spec.ClusterServiceDNSMode, replset, replset.Expose.Enabled, pod)
		if err != nil {
			// Without every host we can't tell which members are orphaned, so keep them all
			// and fall back to rewriting the config as it is.
			log.Info("Can't resolve host for pod, keeping every replset member", "pod", pod.Name, "error", err.Error())
			return
		}
		hosts[host] = struct{}{}
	}
	for _, extNode := range replset.ExternalNodes {
		hosts[extNode.HostPort()] = struct{}{}
	}

	keep := make(mongo.ConfigMembers, 0, len(cfg.Members))
	drop := make(mongo.ConfigMembers, 0, len(cfg.Members))
	for _, member := range cfg.Members {
		if memberHasPod(member, podNames, hosts) {
			keep = append(keep, member)
			continue
		}
		drop = append(drop, member)
	}

	if len(drop) == 0 || len(keep) == 0 {
		return
	}

	for _, member := range drop {
		log.Info("Removing member with no pod from replset", "replset", replset.Name, "_id", member.ID, "host", member.Host)
	}
	cfg.Members = keep
}

func getRoles(cr *api.PerconaServerMongoDB, role api.SystemUserRole) []mongo.Role {
	roles := make([]mongo.Role, 0)
	switch role {
	case api.RoleDatabaseAdmin:
		return []mongo.Role{
			{DB: "admin", Role: "readWriteAnyDatabase"},
			{DB: "admin", Role: "readAnyDatabase"},
			{DB: "admin", Role: "restore"},
			{DB: "admin", Role: "backup"},
			{DB: "admin", Role: "dbAdminAnyDatabase"},
			{DB: "admin", Role: string(api.RoleClusterMonitor)},
		}
	case api.RoleClusterMonitor:
		roles = []mongo.Role{
			{DB: "admin", Role: "explainRole"},
			{DB: "local", Role: "read"},
		}
		if cr.CompareVersion("1.20.0") >= 0 {
			roles = append(roles, mongo.Role{DB: "admin", Role: "directShardOperations"})
		}
	case api.RoleBackup:
		roles = []mongo.Role{
			{DB: "admin", Role: "readWrite"},
			{DB: "admin", Role: string(api.RoleClusterMonitor)},
			{DB: "admin", Role: "restore"},
			{DB: "admin", Role: "pbmAnyAction"},
		}
	case api.RoleClusterAdmin:
		if cr.CompareVersion("1.20.0") >= 0 {
			roles = []mongo.Role{
				{DB: "admin", Role: "directShardOperations"},
			}
		}
	}
	roles = append(roles, mongo.Role{DB: "admin", Role: string(role)})
	return roles
}

// compareResources compares two map[string]interface{} values and returns true if they are equal
func compareResources(x, y map[string]any) bool {
	if len(x) != len(y) {
		return false
	}
	for k, v := range x {
		if !reflect.DeepEqual(y[k], v) {
			return false
		}
	}
	return true
}

// compareSlices compares two non-sorted string slices, returns true if they have the same values
func compareSlices(x, y []string) bool {
	if len(x) != len(y) {
		return false
	}
	xMap := make(map[string]struct{}, len(x))
	for _, v := range x {
		xMap[v] = struct{}{}
	}
	for _, v := range y {
		if _, ok := xMap[v]; !ok {
			return false
		}
	}
	return true
}

// privilegesChanged compares 2 RolePrivilege arrays and returns true if they are not equal
func privilegesChanged(x []mongo.RolePrivilege, y []mongo.RolePrivilege) bool {
	if len(x) != len(y) {
		return true
	}
	for i := range x {
		if !compareResources(x[i].Resource, y[i].Resource) || !compareSlices(x[i].Actions, y[i].Actions) {
			return true
		}
	}
	return false
}

func compareTags(tags mongo.ReplsetTags, selector api.PrimaryPreferTagSelectorSpec) bool {
	if len(selector) == 0 {
		return false
	}
	for tag, v := range selector {
		if val, ok := tags[tag]; ok && val == v {
			continue
		}
		return false
	}
	return true
}

func (r *ReconcilePerconaServerMongoDB) createOrUpdateSystemRoles(ctx context.Context, cli mongo.Client, role string, privileges []mongo.RolePrivilege) error {
	roleInfo, err := cli.GetRole(ctx, "admin", role)
	if err != nil {
		return errors.Wrap(err, "mongo get role")
	}

	mo := mongo.Role{
		Role:       role,
		Privileges: privileges,
		Roles:      []mongo.InheritenceRole{},
	}

	if roleInfo == nil {
		err = cli.CreateRole(ctx, "admin", mo)
		return errors.Wrapf(err, "create role %s", role)
	}
	if privilegesChanged(privileges, roleInfo.Privileges) {
		err = cli.UpdateRole(ctx, "admin", mo)
		return errors.Wrapf(err, "update role")
	}
	return nil
}

// compareRoles compares 2 role arrays and returns true if they are equal
func compareRoles(x []mongo.Role, y []mongo.Role) bool {
	if len(x) != len(y) {
		return false
	}

	sortFunc := func(a mongo.Role, b mongo.Role) int {
		return cmp.Or(cmp.Compare(a.DB, b.DB), cmp.Compare(a.Role, b.Role))
	}

	slices.SortFunc(x, sortFunc)
	slices.SortFunc(y, sortFunc)

	for i := range x {
		if !reflect.DeepEqual(x[i], y[i]) {
			return false
		}
	}
	return true
}

func (r *ReconcilePerconaServerMongoDB) createOrUpdateSystemUsers(ctx context.Context, cr *api.PerconaServerMongoDB, replset *api.ReplsetSpec) error {
	log := logf.FromContext(ctx)

	cli, err := r.mongoClientWithRole(ctx, cr, replset, api.RoleUserAdmin)
	if err != nil {
		return errors.Wrap(err, "failed to get mongo client")
	}

	defer func() {
		err := cli.Disconnect(ctx)
		if err != nil {
			log.Error(err, "failed to close mongo connection")
		}
	}()

	if cr.CompareVersion("1.12.0") >= 0 {
		privileges := []mongo.RolePrivilege{
			{
				Resource: map[string]any{
					"db":         "",
					"collection": "system.profile",
				},
				Actions: []string{
					"listIndexes",
					"listCollections",
					"dbStats",
					"dbHash",
					"collStats",
					"find",
				},
			},
		}
		if cr.CompareVersion("1.15.0") >= 0 {
			privileges = []mongo.RolePrivilege{
				{
					Resource: map[string]any{
						"db":         "",
						"collection": "",
					},
					Actions: []string{
						"listIndexes",
						"listCollections",
						"dbStats",
						"dbHash",
						"collStats",
						"find",
					},
				},
				{
					Resource: map[string]any{
						"db":         "",
						"collection": "system.profile",
					},
					Actions: []string{
						"indexStats",
						"dbStats",
						"collStats",
					},
				},
			}
		}
		if cr.CompareVersion("1.16.0") >= 0 {
			privileges = append(privileges, mongo.RolePrivilege{
				Resource: map[string]any{
					"db":         "admin",
					"collection": "system.version",
				},
				Actions: []string{
					"find",
				},
			})
		}

		err = r.createOrUpdateSystemRoles(ctx, cli, "explainRole", privileges)
		if err != nil {
			return errors.Wrap(err, "create or update system role")
		}
	}

	err = r.createOrUpdateSystemRoles(ctx, cli, "pbmAnyAction",
		[]mongo.RolePrivilege{{
			Resource: map[string]any{"anyResource": true},
			Actions:  []string{"anyAction"},
		}})
	if err != nil {
		return errors.Wrap(err, "create or update system role")
	}

	users := []api.SystemUserRole{api.RoleClusterAdmin, api.RoleClusterMonitor, api.RoleBackup, api.RoleDatabaseAdmin}
	if cr.IsSearchEnabled() {
		users = append(users, api.RoleSearch)
	}

	for _, role := range users {
		creds, err := getInternalCredentials(ctx, r.client, cr, role)
		if err != nil {
			log.Error(err, "failed to get credentials", "role", role)
			continue
		}
		user, err := cli.GetUserInfo(ctx, creds.Username, "admin")
		if err != nil {
			return errors.Wrap(err, "get user info")
		}
		if user == nil {
			log.Info("Creating user", "database", "admin", "user", creds.Username)
			err = cli.CreateUser(ctx, "admin", creds.Username, creds.Password, getRoles(cr, role)...)
			if err != nil {
				return errors.Wrapf(err, "failed to create user %s", role)
			}
			continue
		}
		if !compareRoles(user.Roles, getRoles(cr, role)) {
			log.Info("Updating user roles", "database", "admin", "user", creds.Username, "currentRoles", user.Roles, "newRoles", getRoles(cr, role))
			err = cli.UpdateUserRoles(ctx, "admin", creds.Username, getRoles(cr, role))
			if err != nil {
				return errors.Wrapf(err, "failed to create user %s", role)
			}
		}
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) physicalRestoreInProgress(ctx context.Context, cr *api.PerconaServerMongoDB, set *membergroup.Set) (bool, error) {
	for _, stsName := range set.GetStatefulSetNames() {
		sts := appsv1.StatefulSet{}
		nn := types.NamespacedName{Name: stsName, Namespace: cr.Namespace}
		if err := r.client.Get(ctx, nn, &sts); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return false, errors.Wrapf(err, "get statefulset %s", stsName)
		}

		if _, ok := sts.Annotations[api.AnnotationRestoreInProgress]; ok {
			return true, nil
		}
	}

	return false, nil
}

// isContainerAndPodRunning returns a boolean reflecting if
// a container and pod are in a running state
func isContainerAndPodRunning(pod corev1.Pod, containerName string) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, container := range pod.Status.ContainerStatuses {
		if container.Name == containerName && container.State.Running != nil {
			return true
		}
	}
	return false
}

// isPodReady returns a boolean reflecting if a pod is in a "ready" state
func isPodReady(pod corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		if condition.Type == corev1.PodReady {
			return true
		}
	}
	return false
}

// bootstrapPod returns a member suitable for initiating the replica set,
// creating system users, and joining the cluster as a shard.
func (r *ReconcilePerconaServerMongoDB) bootstrapPod(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	set *membergroup.Set,
) (*corev1.Pod, *membergroup.Group, error) {
	eligible := set.GetPrimaryEligible()
	if len(eligible) == 0 {
		return nil, nil, errors.Errorf(
			"replset %s has no primary-eligible member group", rs.Name)
	}

	// Highest configured priority first, then by name for a stable choice.
	sort.SliceStable(eligible, func(i, j int) bool {
		if eligible[i].Member.Priority != eligible[j].Member.Priority {
			return eligible[i].Member.Priority > eligible[j].Member.Priority
		}
		return eligible[i].Name < eligible[j].Name
	})

	for _, group := range eligible {
		pods, err := psmdb.GetGroupPods(ctx, r.client, cr, rs, group)
		if err != nil {
			return nil, nil, err
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			if ordinal, ok := naming.PodOrdinal(pod.Name); !ok || ordinal >= int(group.Replicas) {
				continue
			}
			if isContainerAndPodRunning(*pod, group.ContainerName) && isPodReady(*pod) {
				return pod, &group, nil
			}
		}
	}

	return nil, nil, errors.Wrapf(errNoRunningMongodContainers,
		"replset %s has no ready primary-eligible member pod", rs.Name)
}

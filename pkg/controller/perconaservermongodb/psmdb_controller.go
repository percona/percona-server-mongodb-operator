package perconaservermongodb

import (
	"context"
	"crypto/md5"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cm "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	"github.com/robfig/cron/v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	policyv1 "k8s.io/api/policy/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/percona/percona-server-mongodb-operator/clientcmd"
	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	k8sutils "github.com/percona/percona-server-mongodb-operator/pkg/k8s"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
	psmdbconfig "github.com/percona/percona-server-mongodb-operator/pkg/psmdb/config"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/logcollector"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/logcollector/logrotate"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/mongo"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/pmm"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/secret"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/tls"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/vectorsearch"
	pkgSecret "github.com/percona/percona-server-mongodb-operator/pkg/secret"
	"github.com/percona/percona-server-mongodb-operator/pkg/secret/vault"
	"github.com/percona/percona-server-mongodb-operator/pkg/util"
	"github.com/percona/percona-server-mongodb-operator/pkg/version"
	"github.com/percona/percona-server-mongodb-operator/pkg/versionservice"
)

const (
	controllerName          = "psmdb-controller"
	eventRegardingNameIndex = "regarding.name"
)

func eventRegardingNameIndexer(o client.Object) []string {
	evt, ok := o.(*eventsv1.Event)
	if !ok {
		return nil
	}
	if evt.Regarding.Name == "" {
		return nil
	}
	return []string{evt.Regarding.Name}
}

// Add creates a new PerconaServerMongoDB Controller and adds it to the Manager. The Manager will set fields on the Controller
// and Start it when the Manager is Started.
func Add(ctx context.Context, mgr manager.Manager) error {
	r, err := newReconciler(ctx, mgr)
	if err != nil {
		return err
	}

	// the volume resize logic lists PVC events through the cached client,
	// which requires the field to be indexed
	err = mgr.GetFieldIndexer().IndexField(ctx, &eventsv1.Event{}, eventRegardingNameIndex, eventRegardingNameIndexer)
	if err != nil {
		return errors.Wrapf(err, "index events by %s", eventRegardingNameIndex)
	}

	return add(mgr, r)
}

// newReconciler returns a new reconcile.Reconciler
func newReconciler(ctx context.Context, mgr manager.Manager) (reconcile.Reconciler, error) {
	cli, err := clientcmd.NewClient(mgr.GetConfig())
	if err != nil {
		return nil, errors.Wrap(err, "create clientcmd")
	}

	sv, err := version.Server(ctx, cli)
	if err != nil {
		return nil, errors.Wrap(err, "get server version")
	}

	mgr.GetLogger().Info("server version", "platform", sv.String(), "version", sv.Info)

	dc, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return nil, errors.Wrap(err, "create discovery client")
	}

	initImage, err := getOperatorPodImage(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get operator pod image")
	}

	secretProviders := []pkgSecret.Provider{
		new(vault.Provider),
	}

	return &ReconcilePerconaServerMongoDB{
		client:                 mgr.GetClient(),
		apiReader:              mgr.GetAPIReader(),
		scheme:                 mgr.GetScheme(),
		serverVersion:          sv,
		reconcileIn:            util.ReconcileInterval(logf.Log.WithName(controllerName), "RECONCILE_INTERVAL"),
		crons:                  NewCronRegistry(),
		lockers:                newLockStore(),
		newPBM:                 backup.NewPBM,
		restConfig:             mgr.GetConfig(),
		recorder:               mgr.GetEventRecorder(controllerName),
		newCertManagerCtrlFunc: tls.NewCertManagerController,
		secretProviderHandler:  pkgSecret.NewProviderHandler(secretProviders...),

		initImage: initImage,

		clientcmd: cli,
		discovery: dc,
	}, nil
}

func getOperatorPodImage(ctx context.Context) (string, error) {
	cfg, err := config.GetConfig()
	if err != nil {
		return "", err
	}

	c, err := client.New(cfg, client.Options{})
	if err != nil {
		return "", err
	}

	nsBytes, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return "", err
	}

	ns := strings.TrimSpace(string(nsBytes))

	pod := &corev1.Pod{}
	err = c.Get(ctx, types.NamespacedName{Namespace: ns, Name: os.Getenv("HOSTNAME")}, pod)
	if err != nil {
		return "", err
	}

	return pod.Spec.Containers[0].Image, nil
}

// add adds a new Controller to mgr with r as the reconcile.Reconciler
func add(mgr manager.Manager, r reconcile.Reconciler) error {
	return builder.ControllerManagedBy(mgr).
		For(&api.PerconaServerMongoDB{}).
		Named(controllerName).
		Complete(r)
}

var _ reconcile.Reconciler = &ReconcilePerconaServerMongoDB{}

type CronRegistry struct {
	crons             *cron.Cron
	ensureVersionJobs *sync.Map
	backupJobs        *sync.Map
}

// AddFuncWithSeconds does the same as cron.AddFunc but changes the schedule so that the function will run the exact second that this method is called.
func (r *CronRegistry) AddFuncWithSeconds(spec string, cmd func()) (cron.EntryID, error) {
	schedule, err := cron.ParseStandard(spec)
	if err != nil {
		return 0, errors.Wrap(err, "failed to parse cron schedule")
	}
	schedule.(*cron.SpecSchedule).Second = uint64(1 << time.Now().Second())
	id := r.crons.Schedule(schedule, cron.FuncJob(cmd))
	return id, nil
}

func NewCronRegistry() CronRegistry {
	c := CronRegistry{
		crons:             cron.New(),
		ensureVersionJobs: new(sync.Map),
		backupJobs:        new(sync.Map),
	}

	c.crons.Start()

	return c
}

// ClientCmd is an interface for executing commands in pods
type ClientCmd interface {
	Exec(ctx context.Context, pod *corev1.Pod, containerName string, command []string, stdin io.Reader, stdout, stderr io.Writer, tty bool) error
}

// ReconcilePerconaServerMongoDB reconciles a PerconaServerMongoDB object
type ReconcilePerconaServerMongoDB struct {
	// This client, initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	client     client.Client
	apiReader  client.Reader
	scheme     *runtime.Scheme
	restConfig *rest.Config
	recorder   events.EventRecorder

	crons                 CronRegistry
	clientcmd             ClientCmd
	discovery             discovery.DiscoveryInterfaceWithContext
	podsResize            podsResizeCache
	serverVersion         *version.ServerVersion
	reconcileIn           time.Duration
	mongoClientProvider   MongoClientProvider
	secretProviderHandler *pkgSecret.ProviderHandler

	newCertManagerCtrlFunc tls.NewCertManagerControllerFunc

	newPBM backup.NewPBMFunc

	initImage string

	lockers lockStore

	// dnsResolver resolves hostnames when checking imported multi-cluster
	// services. Defaults to net.DefaultResolver; overridable in tests.
	dnsResolver     dnsResolver
	pvcUsageBackoff wait.Backoff
	podRestartPoll  time.Duration
}

type lockStore struct {
	store *sync.Map
}

func newLockStore() lockStore {
	return lockStore{
		store: new(sync.Map),
	}
}

func (l lockStore) LoadOrCreate(key string) lock {
	val, _ := l.store.LoadOrStore(key, lock{
		statusMutex: new(sync.Mutex),
		resyncMutex: new(sync.Mutex),
		updateSync:  new(int32),
	})

	return val.(lock)
}

type lock struct {
	statusMutex *sync.Mutex
	resyncMutex *sync.Mutex
	updateSync  *int32
}

const (
	updateDone = 0
	updateWait = 1
)

// Reconcile reads that state of the cluster for a PerconaServerMongoDB object and makes changes based on the state read
// and what is in the PerconaServerMongoDB.Spec
// Note:
// The Controller will requeue the Request to be processed again if the returned error is non-nil or
// Result.Requeue is true, otherwise upon completion it will remove the work from the queue.
func (r *ReconcilePerconaServerMongoDB) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	log := logf.FromContext(ctx)

	rr := reconcile.Result{
		RequeueAfter: r.reconcileIn,
	}

	// As operator can handle a few clusters
	// lock should be created per cluster to not lock cron jobs of other clusters
	l := r.lockers.LoadOrCreate(request.NamespacedName.String())

	// PerconaServerMongoDB object is also accessed and changed by a version service's cron job (that runs concurrently)
	l.statusMutex.Lock()
	defer l.statusMutex.Unlock()
	// we have to be sure the reconcile loop will be run at least once
	// in-between any version service jobs (hence any two vs jobs shouldn't be run sequentially).
	// the version service job sets the state to  `updateWait` and the next job can be run only
	// after the state was dropped to`updateDone` again
	defer atomic.StoreInt32(l.updateSync, updateDone)

	// Fetch the PerconaServerMongoDB instance
	cr := &api.PerconaServerMongoDB{}
	err := r.client.Get(ctx, request.NamespacedName, cr)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return rr, err
	}

	clusterStatus := api.AppStateInit

	defer func() {
		err = r.updateStatus(ctx, cr, err, clusterStatus)
		if err != nil {
			log.Error(err, "failed to update cluster status", "replset", cr.Spec.Replsets[0].Name)
		}
	}()

	if err := r.setCRVersion(ctx, cr); err != nil {
		return reconcile.Result{}, errors.Wrap(err, "set CR version")
	}

	err = cr.CheckNSetDefaults(ctx, r.serverVersion.Platform)
	if err != nil {
		// If the user created a cluster with finalizers and wrong options, it would be impossible to delete a cluster.
		// We need to delete finalizers.
		//
		// TODO: Separate CheckNSetDefaults into two different methods "Check" and "SetDefaults".
		//       Use "SetDefaults" and try to run "checkFinalizers" instead of just deleting finalizers.
		//       Currently we can't run the "checkFinalizers" method because we will get nil pointer reference panics,
		//       due to defaults not being set.
		if cr.DeletionTimestamp != nil {
			if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				c := &api.PerconaServerMongoDB{}

				if err := r.client.Get(ctx, client.ObjectKeyFromObject(cr), c); err != nil {
					return err
				}

				c.SetFinalizers([]string{})
				return r.client.Update(ctx, c)
			}); err != nil {
				log.Error(err, "failed to remove finalizers")
			}
		}

		err = errors.Wrap(err, "wrong psmdb options")
		return reconcile.Result{}, err
	}

	if err := r.secretProviderHandler.Update(ctx, r.client, cr); err != nil {
		// Provider resources (service account, secrets) may already be gone
		// in a terminating namespace; that must not block the finalizers.
		if pkgSecret.IsCriticalErr(err) && cr.DeletionTimestamp == nil {
			return reconcile.Result{}, errors.Wrap(err, "update secret providers")
		}
		log.Error(err, "failed update secret providers")
	}

	if cr.ObjectMeta.DeletionTimestamp != nil {
		rec, err := r.checkFinalizers(ctx, cr)
		if rec || err != nil {
			return rr, err
		}
		if len(cr.GetFinalizers()) == 0 {
			return reconcile.Result{}, nil
		}
	}

	err = r.reconcilePause(ctx, cr)
	if err != nil {
		return reconcile.Result{}, err
	}

	err = r.checkConfiguration(ctx, cr)
	if err != nil {
		return reconcile.Result{}, err
	}

	_, err = r.safeDownscale(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "safe downscale")
	}

	err = r.reconcileUsersSecret(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile users secret")
	}
	repls := cr.Spec.Replsets
	if cr.Spec.Sharding.Enabled && cr.Spec.Sharding.ConfigsvrReplSet != nil {
		repls = append([]*api.ReplsetSpec{cr.Spec.Sharding.ConfigsvrReplSet}, repls...)
	}

	clearStalePVCShrinkStates(ctx, cr, repls)

	err = r.reconcileMongodConfigMaps(ctx, cr, repls)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile mongod configmaps")
	}

	if err := r.reconcileMongosConfigMaps(ctx, cr); err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile mongos config map")
	}

	if cr.CompareVersion("1.21.0") >= 0 {
		if err := r.reconcileLogCollectorConfigMaps(ctx, cr); err != nil {
			return reconcile.Result{}, errors.Wrap(err, "reconcile log collector config map")
		}
	}

	if cr.CompareVersion("1.22.0") >= 0 {
		if err := r.reconcileLogRotateConfigMaps(ctx, cr); err != nil {
			return reconcile.Result{}, errors.Wrap(err, "reconcile log rotate config map")
		}
	}

	err = r.reconcileUsers(ctx, cr, repls)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "failed to reconcile users")
	}

	err = r.cleanupReplsetShards(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "cleanup replset shards")
	}

	if cr.Status.MongoVersion == "" || strings.HasSuffix(cr.Status.MongoVersion, "intermediate") {
		err := r.ensureVersion(ctx, cr, versionservice.Client{})
		if err != nil {
			log.Info("failed to ensure version, running with default", "error", err)
		}
	}

	err = r.reconcileSSL(ctx, cr)
	if err != nil {
		if errors.Is(err, errTLSNotReady) {
			// certManagementPolicy is userProvidedOnly and the TLS secret isn't there yet.
			// Stay in init state and wait for the user to create it instead of erroring out.
			log.Info("waiting for user-provided TLS secret before continuing reconciliation", "secret", api.SSLSecretName(cr))
			err = nil
			return rr, nil
		}
		errString := `TLS secrets handler: "%v". Please create your TLS secret ` + api.SSLSecretName(cr) + ` manually or setup cert-manager correctly`
		if cr.Spec.TLS.IssuerConf.Kind == cm.ClusterIssuerKind {
			errString += ". Make sure the operator has permissions for ClusterIssuer resources, or create the ClusterIssuer manually."
		}
		err = errors.Errorf(errString, err)
		return reconcile.Result{}, err
	}

	err = r.ensureSecurityKeys(ctx, cr)
	if err != nil {
		return reconcile.Result{}, err
	}

	err = r.reconcileBackups(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile backup tasks")
	}

	err = r.reconcileVPARecommendations(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile VPA recommendations")
	}

	clusterStatus, err = r.reconcileReplsets(ctx, cr, repls)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile statefulsets")
	}

	err = r.reconcileMongos(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile mongos")
	}

	if err := r.upgradeFCVIfNeeded(ctx, cr, cr.Status.MongoVersion); err != nil {
		return reconcile.Result{}, errors.Wrap(err, "failed to set FCV")
	}

	// The PVCs of pods a scale-down removed are cleaned up once those pods are
	// gone, which can be a few reconciles after the scale-down itself.
	err = r.deleteOrphanPVCs(ctx, cr)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to delete orphan PVCs: %v", err)
	}

	err = r.reconcileCustomUsers(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile custom users")
	}

	err = r.exportServices(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "export services")
	}

	err = r.scheduleEnsureVersion(ctx, cr, versionservice.Client{})
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "schedule ensure version job")
	}

	err = r.scheduleTelemetryRequests(ctx, cr, versionservice.Client{})
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "schedule telemetry job")
	}

	err = r.reconcilePBM(ctx, cr, clusterStatus)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile PBM")
	}

	return rr, nil
}

func (r *ReconcilePerconaServerMongoDB) cleanupReplsetShards(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)
	stsForDeletion, err := r.getSTSForDeletionWithTheirRSDetails(ctx, cr)
	if err != nil {
		return err
	}

	for _, rsd := range replsetsToRemove(stsForDeletion) {
		if err := r.checkIfUserDataExistInRS(ctx, cr, rsd.name, rsd.port); err != nil {
			return errors.Wrapf(err, "check remove posibility for rs %s", rsd.name)
		}

		if err := r.removeRSFromShard(ctx, cr, rsd.name); err != nil {
			return errors.Wrapf(err, "failed to remove rs %s", rsd.name)
		}

		for i := range rsd.workloads {
			sts := &rsd.workloads[i]
			log.Info("Deleting STS component from replset",
				"sts", sts.Name, "rs", rsd.name, "port", rsd.port)

			if err := r.client.Delete(ctx, sts); err != nil {
				return errors.Wrapf(err, "failed to remove rs %s", rsd.name)
			}
		}

		if err := r.deletePDB(ctx, cr, naming.ReplsetPDBName(cr, rsd.name)); err != nil {
			return errors.Wrapf(err, "failed to remove rs %s", rsd.name)
		}
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileReplset(ctx context.Context, cr *api.PerconaServerMongoDB, replset *api.ReplsetSpec) error {
	set, err := membergroup.Resolve(cr, replset)
	if err != nil {
		return errors.Wrapf(err, "resolve member groups for %s", replset.Name)
	}

	for _, group := range set.GetAll() {
		if _, err := r.reconcileStatefulSet(ctx, cr, replset, group); err != nil {
			return errors.Errorf("reconcile StatefulSet %s for %s: %v", group.STSName, replset.Name, err)
		}
	}

	if err := r.cleanupStalePDBs(ctx, cr, replset); err != nil {
		return errors.Wrapf(err, "cleanup stale PDBs")
	}

	// The budget protects the voters. Search (mongot) pods carry the replset
	// labels but are not members, and non-voting members don't count towards a
	// majority: neither may use up the budget or satisfy minAvailable.
	excluded := []string{naming.ComponentSearch}
	for _, group := range set.GetAll() {
		if group.Member.Votes == 0 {
			excluded = append(excluded, group.Component)
		}
	}
	if err := r.reconcilePDB(ctx, cr, replset.PodDisruptionBudget, naming.RSLabels(cr, replset), naming.ReplsetPDBName(cr, replset.Name), cr.GetNamespace(), excluded...); err != nil {
		return errors.Wrapf(err, "reconcile PDB for replset %s", replset.Name)
	}

	if err := r.cleanupRemovedInstances(ctx, cr, replset, set); err != nil {
		return errors.Wrapf(err, "retire removed groups for replset %s", replset.Name)
	}

	if err := r.reconcileSearch(ctx, cr, replset); err != nil {
		return errors.Wrapf(err, "reconcile search for replset %s", replset.Name)
	}

	if _, ok := cr.Status.Replsets[replset.Name]; !ok {
		cr.Status.Replsets[replset.Name] = api.ReplsetStatus{}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileReplsets(ctx context.Context, cr *api.PerconaServerMongoDB, repls []*api.ReplsetSpec) (api.AppState, error) {
	log := logf.FromContext(ctx)

	if err := r.reconcileServices(ctx, cr, repls); err != nil {
		return "", errors.Wrap(err, "reconcile services")
	}

	for _, replset := range repls {
		if cr.Spec.Sharding.Enabled && replset.ClusterRole != api.ClusterRoleConfigSvr && replset.Name == api.ConfigReplSetName {
			return "", errors.Errorf("%s is reserved name for config server replset", api.ConfigReplSetName)
		}

		if err := r.reconcileReplset(ctx, cr, replset); err != nil {
			return "", errors.Wrapf(err, "reconcile replset %s", replset.Name)
		}

		// TODO: why do we do it for each replset??
		if err := r.fetchVersionFromMongo(ctx, cr, replset); err != nil {
			return "", errors.Wrap(err, "update mongo version")
		}
	}

	mongosPods, err := r.getMongosPods(ctx, cr)
	if err != nil && !k8serrors.IsNotFound(err) {
		return "", errors.Wrap(err, "get pods list for mongos")
	}

	var errs []error
	clusterStatus := api.AppStateNone
	for _, replset := range repls {
		replsetStatus, members, err := r.reconcileCluster(ctx, cr, replset, mongosPods.Items)
		if err != nil {
			log.Error(err, "failed to reconcile cluster", "replset", replset.Name)
			errs = append(errs, err)
		}

		switch replsetStatus {
		case api.AppStateInit, api.AppStateError:
			log.V(1).Info("Replset status is not healthy", "replset", replset.Name, "status", replsetStatus)
		}

		statusPriority := []api.AppState{
			api.AppStateError,
			api.AppStateStopping,
			api.AppStatePaused,
			api.AppStateInit,
			api.AppStateReady,
		}
		for _, s := range statusPriority {
			if replsetStatus == s || clusterStatus == s {
				clusterStatus = s
				break
			}
		}

		if rs, ok := cr.Status.Replsets[replset.Name]; ok && members != nil {
			rs.Members = make(map[string]api.ReplsetMemberStatus)
			maps.Copy(rs.Members, members)
			cr.Status.Replsets[replset.Name] = rs
		}
	}
	return clusterStatus, stderrors.Join(errs...)
}

var errShardingConditionNotInCache = errors.New("sharding condition is not in the cache yet")

func (r *ReconcilePerconaServerMongoDB) handleShardingToggle(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if cr.Spec.Pause || !cr.Spec.Backup.Enabled {
		return nil
	}

	getShardingStatus := func(cr *api.PerconaServerMongoDB) api.ConditionStatus {
		if cr.Spec.Sharding.Enabled {
			return api.ConditionTrue
		}

		return api.ConditionFalse
	}

	toggleShardingStatus := func(s api.ConditionStatus) bool {
		return s != api.ConditionTrue
	}

	condition := cr.Status.FindCondition(api.AppStateSharding)
	if condition == nil {
		cr.Status.AddCondition(api.ClusterCondition{
			Status:             getShardingStatus(cr),
			Type:               api.AppStateSharding,
			LastTransitionTime: metav1.NewTime(time.Now()),
		})
		return nil
	}
	if condition.Status == getShardingStatus(cr) {
		return nil
	}

	log := logf.FromContext(ctx)
	if toggleShardingStatus(condition.Status) {
		log.Info("Sharding is enabled, pausing the cluster")
	} else {
		log.Info("Sharding is disabled, pausing the cluster")
	}

	cr.Spec.Sharding.Enabled = toggleShardingStatus(condition.Status)
	cr.Spec.Pause = true
	if err := cr.CheckNSetDefaults(ctx, r.serverVersion.Platform); err != nil {
		return errors.Wrap(err, "check and set defaults")
	}

	memberPods, err := r.getMemberPods(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get member pods")
	}
	// Config server pods are not waited for. Enabling sharding creates the
	// config server while the cluster is paused, and disabling it removes the
	// config server afterwards (deleteCfgIfNeeded): waiting for its pods would
	// scale a config server that has just been created down to zero and back.
	shardPods := slices.DeleteFunc(memberPods.Items, func(pod corev1.Pod) bool {
		return pod.Labels[naming.LabelKubernetesReplset] == api.ConfigReplSetName
	})
	mongosPods, err := r.getMongosPods(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get mongos pods")
	}
	if len(shardPods) != 0 || len(mongosPods.Items) != 0 {
		return nil
	}

	cr.Spec.Sharding.Enabled = toggleShardingStatus(condition.Status)
	cr.Spec.Pause = false
	// toggling sharding status removes all PBM collections, so we need to reconfigure
	cr.Status.BackupConfigHash = ""
	if err := cr.CheckNSetDefaults(ctx, r.serverVersion.Platform); err != nil {
		return errors.Wrap(err, "check and set defaults")
	}

	condition.Status = getShardingStatus(cr)
	condition.LastTransitionTime = metav1.NewTime(time.Now())

	if err := r.writeStatus(ctx, cr); err != nil {
		return errors.Wrap(err, "write status")
	}

	// Pods must not be created before the cache has the new condition.
	// Otherwise the next reconcile sees the old one and pauses the cluster again.
	return retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return errors.Is(err, errShardingConditionNotInCache)
	}, func() error {
		c := &api.PerconaServerMongoDB{}
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(cr), c); err != nil {
			return errors.Wrap(err, "get cluster")
		}
		if cond := c.Status.FindCondition(api.AppStateSharding); cond == nil || cond.Status != condition.Status {
			return errShardingConditionNotInCache
		}
		return nil
	})
}

func (r *ReconcilePerconaServerMongoDB) reconcilePause(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if err := r.handleShardingToggle(ctx, cr); err != nil {
		return errors.Wrap(err, "handle sharding toggle")
	}
	if !cr.Spec.Pause || cr.DeletionTimestamp != nil {
		return nil
	}

	log := logf.FromContext(ctx)

	backupRunning, err := r.isBackupRunning(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "check if backup is running")
	}
	if backupRunning {
		cr.Spec.Pause = false
		if err := cr.CheckNSetDefaults(ctx, r.serverVersion.Platform); err != nil {
			return errors.Wrap(err, "failed to set defaults")
		}
		log.Info("cluster will pause after all backups finished")
		return nil
	}

	if cr.Status.State == api.AppStateStopping {
		for _, rs := range cr.Spec.Replsets {
			log.Info("pausing cluster", "replset", rs.Name)
		}
	}

	if err := r.deletePSMDBPods(ctx, cr); err != nil {
		if errors.Is(err, errWaitingTermination) {
			return nil
		}
		return errors.Wrap(err, "delete psmdb pods")
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) setCRVersion(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if len(cr.Spec.CRVersion) > 0 {
		return nil
	}

	orig := cr.DeepCopy()
	cr.Spec.CRVersion = version.Version()

	if err := r.client.Patch(ctx, cr, client.MergeFrom(orig)); err != nil {
		return errors.Wrap(err, "patch CR")
	}

	logf.FromContext(ctx).Info("Set CR version", "version", cr.Spec.CRVersion)

	return nil
}

func (r *ReconcilePerconaServerMongoDB) checkConfiguration(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	// check if sharding has already been enabled
	_, cfgErr := r.getCfgStatefulset(ctx, cr)
	if cfgErr != nil && !k8serrors.IsNotFound(cfgErr) {
		return errors.Wrap(cfgErr, "failed to get cfg replset")
	}

	shards, rsErr := r.getShardsWithWorkloads(ctx, cr)
	if rsErr != nil && !k8serrors.IsNotFound(rsErr) {
		return errors.Wrap(rsErr, "failed to get all replsets")
	}

	if !cr.Spec.Sharding.Enabled {
		// means we have already had sharded cluster and try to disable sharding
		if cfgErr == nil && len(shards) > 1 {
			return errors.Errorf("failed to disable sharding with %d active replsets", len(shards))
		}

		// means we want to run multiple replsets without sharding
		if len(cr.Spec.Replsets) > 1 {
			return errors.New("running multiple replsets without sharding is prohibited")
		}
	}

	return nil
}

// safeDownscale ensures replica set pods downscaled one by one and returns true if a downscale is in progress
func (r *ReconcilePerconaServerMongoDB) safeDownscale(ctx context.Context, cr *api.PerconaServerMongoDB) (bool, error) {
	isDownscale := false

	for _, rs := range cr.Spec.Replsets {
		set, err := membergroup.Resolve(cr, rs)
		if err != nil {
			return false, errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
		}

		target, err := r.downscaleTarget(ctx, cr, set)
		if err != nil {
			return false, err
		}

		for _, group := range set.GetAll() {
			want, ok := target[group.STSName]
			if !ok || want == group.Replicas {
				continue
			}
			isDownscale = true

			if rs.InstanceMode() {
				if inst := rs.Instance(group.Name); inst != nil {
					inst.Replicas = want
				}
				continue
			}

			switch group.Name {
			case naming.GroupMongod:
				rs.SetMongodSize(want)
			case naming.GroupArbiter:
				rs.Arbiter.Size = want
			case naming.GroupNonVoting:
				rs.NonVoting.Size = want
			case naming.GroupHidden:
				rs.Hidden.Size = want
			}
		}
	}

	return isDownscale, nil
}

type statefulSetWithReplicaNameAndPort struct {
	sts    appsv1.StatefulSet
	rsName string
	rsPort int32
}

// removedReplset is every workload of one no-longer-declared replica set,
// together with what the replica-set-level cleanup needs from it.
type removedReplset struct {
	name      string
	port      int32
	workloads []appsv1.StatefulSet
}

// replsetsToRemove groups the workloads scheduled for deletion by the replica
// set that owned them, so replica-set operations run once each rather than
// once per group.
//
// Ordering is by replica set name for a stable sequence, and within a replica
// set the caller's order is preserved: getSTSForDeletionWithTheirRSDetails
// sorts so that secondary workloads go before the base one.
func replsetsToRemove(removed []statefulSetWithReplicaNameAndPort) []removedReplset {
	byName := make(map[string][]statefulSetWithReplicaNameAndPort, len(removed))
	names := make([]string, 0, len(removed))

	for _, item := range removed {
		if _, ok := byName[item.rsName]; !ok {
			names = append(names, item.rsName)
		}
		byName[item.rsName] = append(byName[item.rsName], item)
	}

	sort.Strings(names)

	out := make([]removedReplset, 0, len(names))
	for _, name := range names {
		items := byName[name]

		rs := removedReplset{name: name, port: replsetPort(items)}
		for _, item := range items {
			rs.workloads = append(rs.workloads, item.sts)
		}

		out = append(out, rs)
	}

	return out
}

func replsetPort(items []statefulSetWithReplicaNameAndPort) int32 {
	for _, item := range items {
		if item.sts.Labels[naming.LabelKubernetesComponent] == naming.ComponentSearch {
			continue
		}
		return item.rsPort
	}

	return api.DefaultMongoPort
}

// getSTSForDeletionWithTheirRSDetails identifies StatefulSets that should be deleted and returns them
// along with their associated replica set name and port. This information is used to create a MongoDB
// client and perform necessary operations before the sts deletion.
func (r *ReconcilePerconaServerMongoDB) getSTSForDeletionWithTheirRSDetails(ctx context.Context, cr *api.PerconaServerMongoDB) ([]statefulSetWithReplicaNameAndPort, error) {
	existingSTSList := appsv1.StatefulSetList{}
	if err := r.client.List(
		ctx, &existingSTSList,
		&client.ListOptions{
			Namespace: cr.Namespace,
			LabelSelector: labels.SelectorFromSet(map[string]string{
				naming.LabelKubernetesInstance: cr.Name,
			}),
		},
	); err != nil {
		return nil, errors.Wrap(err, "failed to get statefulset list")
	}

	newlyAppliedRSNames := make(map[string]struct{}, len(cr.Spec.Replsets))

	for _, rs := range cr.Spec.Replsets {
		newlyAppliedRSNames[rs.Name] = struct{}{}
	}

	var removed []statefulSetWithReplicaNameAndPort

	for _, sts := range existingSTSList.Items {
		component := sts.Labels[naming.LabelKubernetesComponent]
		if component == naming.ContainerMongos || sts.Name == cr.Name+"-"+api.ConfigReplSetName {
			continue
		}

		rsName := sts.Labels[naming.LabelKubernetesReplset]

		if _, ok := newlyAppliedRSNames[rsName]; ok {
			continue
		}

		port, err := getComponentPortFromSTS(sts, component)
		if err != nil {
			return nil, errors.Wrap(err, "get component port from sts")
		}
		removed = append(removed, statefulSetWithReplicaNameAndPort{rsName: rsName, rsPort: port, sts: sts})
	}

	// Sorting in reverse order to ensure that we first delete non-voting/arbiter before the main RS sts.
	sort.Slice(removed, func(i, j int) bool {
		return removed[i].sts.Name > removed[j].sts.Name
	})

	return removed, nil
}

// getComponentPortFromSTS returns the port a workload serves MongoDB on.
func getComponentPortFromSTS(sts appsv1.StatefulSet, componentName string) (int32, error) {
	for _, container := range sts.Spec.Template.Spec.Containers {
		if !isMemberContainer(container.Name) {
			continue
		}
		if len(container.Ports) > 0 {
			return container.Ports[0].ContainerPort, nil
		}
		return 0, fmt.Errorf("no ports found for container %s", container.Name)
	}

	// Nothing to read a port from, so this is not a member workload at all
	if componentName != naming.ComponentMongod {
		return api.DefaultMongoPort, nil
	}

	return 0, fmt.Errorf("container not found: %s", componentName)
}

// checkIfUserDataExistInRS verifies if a MongoDB replica set with particular name can be safely removed. It checks
// whether any user (non-system) databases exist, if they do, that would indicate that the replica set cannot be safely deleted.
func (r *ReconcilePerconaServerMongoDB) checkIfUserDataExistInRS(ctx context.Context, cr *api.PerconaServerMongoDB, rsName string, port int32) error {
	log := logf.FromContext(ctx)

	systemDBs := map[string]struct{}{
		"local":  {},
		"admin":  {},
		"config": {},
	}

	rs := &api.ReplsetSpec{Name: rsName}
	// Setting the port using the mongo configuration because currently we are not
	// exposing the port on the rs spec as an option.
	err := rs.Configuration.SetPort(port)
	if err != nil {
		return errors.Wrap(err, "failed to set port")
	}

	mc, err := r.mongoClientWithRole(ctx, cr, rs, api.RoleClusterAdmin)
	if err != nil {
		return errors.Wrap(err, "dial:")
	}

	defer func() {
		err := mc.Disconnect(ctx)
		if err != nil {
			log.Error(err, "failed to close connection")
		}
	}()

	list, err := mc.ListDBs(ctx)
	if err != nil {
		return errors.Wrapf(err, "list databases for rs %s", rsName)
	}

	for _, db := range list.DBs {
		if _, ok := systemDBs[db.Name]; !ok {
			return errors.Errorf("non system db found: %s", db.Name)
		}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) ensureSecurityKeys(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	if cr.KeyFileAuthEnabled() {
		ikCreated, err := r.ensureSecurityKey(ctx, cr, cr.Spec.Secrets.GetInternalKey(cr), api.InternalKeyName, 768, true)
		if err != nil {
			return errors.Wrapf(err, "ensure mongo Key %s", cr.Spec.Secrets.GetInternalKey(cr))
		}
		if ikCreated {
			log.Info("Created a new mongo key", "KeyName", cr.Spec.Secrets.GetInternalKey(cr))
		}
	}

	if cr.Spec.Secrets.Vault == "" || cr.CompareVersion("1.23.0") < 0 {
		created, err := r.ensureSecurityKey(ctx, cr, cr.Spec.Secrets.EncryptionKey, api.EncryptionKeyName, 32, false)
		if err != nil {
			return errors.Wrapf(err, "ensure mongo Key %s", cr.Spec.Secrets.EncryptionKey)
		}
		if created {
			log.Info("Created a new mongo key", "KeyName", cr.Spec.Secrets.EncryptionKey)
		}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) ensureSecurityKey(ctx context.Context, cr *api.PerconaServerMongoDB, secretName, keyName string, keyLen int, setOwner bool) (created bool, err error) {
	key := &corev1.Secret{
		APIVersion: "v1",
		Kind:       "Secret",
		Name:       secretName,
		Namespace:  cr.Namespace,
	}

	err = r.client.Get(ctx, types.NamespacedName{Name: key.Name, Namespace: key.Namespace}, key)
	if err != nil && k8serrors.IsNotFound(err) {
		created = true
		if setOwner {
			err = setControllerReference(cr, key, r.scheme)
			if err != nil {
				return false, errors.Wrap(err, "set owner ref")
			}
		}

		key.Data = make(map[string][]byte)
		key.Data[keyName], err = secret.GenerateKey1024(keyLen)
		if err != nil {
			return false, errors.Wrap(err, "key generation")
		}

		key.Labels = naming.ClusterLabels(cr)

		err = r.client.Create(ctx, key)
		if err != nil {
			return false, errors.Wrap(err, "create key")
		}
	} else if err != nil {
		return false, errors.Wrap(err, "get key")
	}

	return created, nil
}

// deleteOrphanPVCs deletes the PVCs of member pods a scale-down removed, when
// the CR opts in with the delete-psmdb-pvc finalizer.
//
// A PVC is deleted only when nothing can bring its pod back: it belongs to a
// data-bearing group's StatefulSet, its ordinal is at or above both the
// group's desired replicas and the StatefulSet's current replicas, and that
// pod no longer exists. Other groups, other replsets and pods that are only
// missing for a moment (a restart, an eviction) are never touched. A group
// whose StatefulSet is gone or being shrunk is skipped: it is being recreated
// and its pods and PVCs are in flux.
func (r *ReconcilePerconaServerMongoDB) deleteOrphanPVCs(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	// A pause sets the desired replicas to zero in memory, so every PVC would
	// look orphaned. The cluster needs them to resume.
	if cr.Spec.Pause {
		return nil
	}

	log := logf.FromContext(ctx)

	optedIn := false
	for _, f := range cr.GetFinalizers() {
		switch f {
		case "delete-psmdb-pvc":
			log.Info("The value delete-psmdb-pvc is deprecated and will be deleted in 1.20.0. Use percona.com/delete-psmdb-pvc instead")
			optedIn = true
		case naming.FinalizerDeletePVC:
			optedIn = true
		}
	}
	if !optedIn {
		return nil
	}

	for _, rs := range cr.GetAllReplsets() {
		set, err := membergroup.Resolve(cr, rs)
		if err != nil {
			return errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
		}

		for _, group := range set.GetDataBearing() {
			if err := r.deleteGroupOrphanPVCs(ctx, cr, group); err != nil {
				return errors.Wrapf(err, "group %s of replset %s", group.Name, rs.Name)
			}
		}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) deleteGroupOrphanPVCs(ctx context.Context, cr *api.PerconaServerMongoDB, group membergroup.Group) error {
	log := logf.FromContext(ctx)

	sts := new(appsv1.StatefulSet)
	if err := r.client.Get(ctx, types.NamespacedName{Name: group.STSName, Namespace: cr.Namespace}, sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	if sts.Spec.Replicas == nil {
		return nil
	}
	if _, ok := cr.GetPVCShrinkState(sts.Name); ok {
		return nil
	}

	floor := max(*sts.Spec.Replicas, group.Replicas)

	pvcs := new(corev1.PersistentVolumeClaimList)
	if err := r.client.List(ctx, pvcs, &client.ListOptions{
		Namespace:     cr.Namespace,
		LabelSelector: labels.SelectorFromSet(group.Labels),
	}); err != nil {
		return errors.Wrap(err, "list pvcs")
	}

	claims := []string{psmdbconfig.MongodDataVolClaimName, psmdbconfig.MongodLogVolClaimName, psmdbconfig.MongodJournalVolClaimName}
	for i := range pvcs.Items {
		pvc := &pvcs.Items[i]

		for _, claimName := range claims {
			podName, ok := pvcPodName(claimName, pvc.Name, sts)
			if !ok {
				continue
			}

			ordinal, err := strconv.Atoi(strings.TrimPrefix(podName, sts.Name+"-"))
			if err != nil || int32(ordinal) < floor {
				break
			}

			err = r.client.Get(ctx, types.NamespacedName{Name: podName, Namespace: cr.Namespace}, new(corev1.Pod))
			if err == nil {
				break
			}
			if !k8serrors.IsNotFound(err) {
				return errors.Wrapf(err, "get pod %s", podName)
			}

			log.Info("remove orphan pvc", "pvc", pvc.Name, "statefulset", sts.Name, "replicas", floor)
			if err := r.client.Delete(ctx, pvc); client.IgnoreNotFound(err) != nil {
				return errors.Wrapf(err, "failed to delete PVC %s", pvc.Name)
			}
			break
		}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) deleteCfgIfNeeded(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if cr.Spec.Sharding.Enabled {
		return nil
	}

	upToDate, err := r.isAllSfsUpToDate(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "failed to check is all sfs up to date")
	}

	if !upToDate {
		return nil
	}

	sfsName := cr.Name + "-" + api.ConfigReplSetName
	sfs := psmdb.NewStatefulSet(sfsName, cr.Namespace)
	if err := k8sutils.DeleteIfExists(ctx, r.client, sfs); err != nil {
		return errors.Wrapf(err, "failed to delete sfs: %s", sfs.Name)
	}

	svc := corev1.Service{
		Name:      cr.Name + "-" + api.ConfigReplSetName,
		Namespace: cr.Namespace,
	}
	if err := k8sutils.DeleteIfExists(ctx, r.client, &svc); err != nil {
		return errors.Wrapf(err, "failed to delete config service: %s", svc.Name)
	}

	if err := r.deletePDB(ctx, cr, naming.ReplsetPDBName(cr, api.ConfigReplSetName)); err != nil {
		return errors.Wrap(err, "failed to delete config server PDB")
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) upgradeFCVIfNeeded(ctx context.Context, cr *api.PerconaServerMongoDB, newFCV string) error {
	if !cr.Spec.UpgradeOptions.SetFCV || newFCV == "" {
		return nil
	}

	up, err := r.isAllSfsUpToDate(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "failed to check is all sfs up to date")
	}

	if !up {
		return nil
	}

	fcvsv, err := v.NewSemver(newFCV)
	if err != nil {
		return errors.Wrap(err, "invalid version")
	}

	fcv, err := r.getFCV(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "failed to get FCV")
	}

	if !versionservice.CanUpgradeVersion(fcv, versionservice.MajorMinor(fcvsv)) {
		return nil
	}

	err = r.setFCV(ctx, cr, newFCV)
	return errors.Wrap(err, "failed to set FCV")
}

func (r *ReconcilePerconaServerMongoDB) deleteMongosIfNeeded(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if cr.Spec.Sharding.Enabled {
		return nil
	}

	upToDate, err := r.isAllSfsUpToDate(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "failed to check is all sfs up to date")
	}

	if !upToDate {
		return nil
	}

	ss, err := psmdb.GetMongosServices(ctx, r.client, cr)
	if err != nil {
		return errors.Wrap(err, "failed to list mongos services")
	}

	for _, svc := range ss.Items {
		err = r.client.Delete(ctx, &svc)
		if err != nil && !k8serrors.IsNotFound(err) {
			return errors.Wrap(err, "failed to delete mongos services")
		}
	}

	if err := k8sutils.DeleteIfExists(ctx, r.client, psmdb.MongosStatefulset(cr)); err != nil {
		return errors.Wrap(err, "failed to delete mongos statefulset")
	}

	if err := r.deletePDB(ctx, cr, naming.MongosPDBName(cr)); err != nil {
		return errors.Wrap(err, "failed to delete mongos PDB")
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileMongodConfigMaps(ctx context.Context, cr *api.PerconaServerMongoDB, repls []*api.ReplsetSpec) error {
	reconcileConfigMap := func(rs *api.ReplsetSpec, name string, configuration string) error {
		configuration, err := vectorsearch.InjectMongodConfig(configuration, cr, rs)
		if err != nil {
			return errors.Wrap(err, "inject search setParameters")
		}
		if configuration == "" {
			if err := deleteConfigMapIfExists(ctx, r.client, cr, name); err != nil {
				return errors.Wrapf(err, "failed to delete mongod config map %s", name)
			}
			return nil
		}
		cm := &corev1.ConfigMap{
			Name:      name,
			Namespace: cr.Namespace,
			Labels:    naming.RSLabels(cr, rs),
			Data: map[string]string{
				"mongod.conf": string(configuration),
			},
		}
		if err := r.createOrUpdateConfigMap(ctx, cr, cm); err != nil {
			return errors.Wrap(err, "create or update config map")
		}
		return nil
	}

	reconcileHookscript := func(rs *api.ReplsetSpec, component string, hookscript api.HookScriptSpec) error {
		name := naming.HookScriptConfigMapName(cr, rs, component)
		if hookscript.Script == "" || hookscript.ConfigMapRef.Name != "" {
			if err := deleteConfigMapIfExists(ctx, r.client, cr, name); err != nil {
				return errors.Wrapf(err, "failed to delete mongod config map %s", name)
			}
			return nil
		}
		cm := &corev1.ConfigMap{
			Name:      name,
			Namespace: cr.Namespace,
			Labels:    naming.RSLabels(cr, rs),
			Data: map[string]string{
				"hook.sh": hookscript.Script,
			},
		}

		if err := r.createOrUpdateConfigMap(ctx, cr, cm); err != nil {
			return errors.Wrap(err, "create or update config map")
		}
		return nil
	}

	for _, rs := range repls {
		set, err := membergroup.Resolve(cr, rs)
		if err != nil {
			return errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
		}

		want := make(map[string]struct{}, set.Len()*2)
		for _, group := range set.GetAll() {
			want[group.ConfigName] = struct{}{}
			if err := reconcileConfigMap(rs, group.ConfigName, string(group.Configuration)); err != nil {
				return errors.Wrapf(err, "reconcile config map for group %s", group.Name)
			}

			hookName := naming.GroupHookScriptConfigMapName(cr, rs, group.Component)
			want[hookName] = struct{}{}
			if err := reconcileHookscript(rs, group.Component, group.MultiAZ.HookScript); err != nil {
				return errors.Wrapf(err, "reconcile hookscript for group %s", group.Name)
			}
		}

		if err := r.cleanupStaleGroupConfigs(ctx, cr, rs, want); err != nil {
			return errors.Wrapf(err, "clean up retired group configuration for replset %s", rs.Name)
		}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileMongosConfigMaps(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	reconcileConfigMap := func() error {
		name := naming.MongosCustomConfigName(cr)
		var userConfig string
		if cr.Spec.Sharding.Enabled {
			userConfig = string(cr.Spec.Sharding.Mongos.Configuration)
		}
		configuration, err := vectorsearch.InjectMongosConfig(userConfig, cr)
		if err != nil {
			return errors.Wrap(err, "inject search setParameters")
		}
		if !cr.Spec.Sharding.Enabled || configuration == "" {
			if err := deleteConfigMapIfExists(ctx, r.client, cr, name); err != nil {
				return errors.Wrapf(err, "failed to delete mongos config map: %s", name)
			}

			return nil
		}
		cm := &corev1.ConfigMap{
			Name:      name,
			Namespace: cr.Namespace,
			Labels:    naming.MongosLabels(cr),
			Data: map[string]string{
				"mongos.conf": configuration,
			},
		}
		if err := r.createOrUpdateConfigMap(ctx, cr, cm); err != nil {
			return errors.Wrap(err, "create or update configmap")
		}
		return nil
	}

	reconcileHookscript := func() error {
		name := naming.MongosHookScriptConfigMapName(cr)
		if !cr.Spec.Sharding.Enabled || cr.Spec.Sharding.Mongos.HookScript.ConfigMapRef.Name != "" || cr.Spec.Sharding.Mongos.HookScript.Script == "" {
			if err := deleteConfigMapIfExists(ctx, r.client, cr, name); err != nil {
				return errors.Wrapf(err, "failed to delete mongos config map: %s", name)
			}

			return nil
		}
		cm := &corev1.ConfigMap{
			Name:      name,
			Namespace: cr.Namespace,
			Labels:    naming.MongosLabels(cr),
			Data: map[string]string{
				"hook.sh": cr.Spec.Sharding.Mongos.HookScript.Script,
			},
		}
		if err := r.createOrUpdateConfigMap(ctx, cr, cm); err != nil {
			return errors.Wrap(err, "create or update configmap")
		}
		return nil
	}

	if err := reconcileConfigMap(); err != nil {
		return errors.Wrap(err, "reconcile configmap")
	}

	if err := reconcileHookscript(); err != nil {
		return errors.Wrap(err, "reconcile hookscript")
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileLogCollectorConfigMaps(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if !cr.IsLogCollectorEnabled() {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, logcollector.ConfigMapName(cr.Name)); err != nil {
			return errors.Wrap(err, "failed to delete log collector config map when log collector is disabled")
		}
		return nil
	}

	if cr.Spec.LogCollector.Configuration == "" {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, logcollector.ConfigMapName(cr.Name)); err != nil {
			return errors.Wrap(err, "failed to delete log collector config map when the configuration is empty")
		}
		return nil
	}

	cm := &corev1.ConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Name:       logcollector.ConfigMapName(cr.Name),
		Namespace:  cr.Namespace,
		Labels:     naming.ClusterLabels(cr),
		Data: map[string]string{
			logcollector.FluentBitCustomConfigurationFile: cr.Spec.LogCollector.Configuration,
		},
	}

	err := r.createOrUpdateConfigMap(ctx, cr, cm)
	if err != nil {
		return errors.Wrap(err, "create or update config map")
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileLogRotateConfigMaps(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if !cr.IsLogCollectorEnabled() {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, logrotate.ConfigMapName(cr.Name)); err != nil {
			return errors.Wrap(err, "failed to delete log rotate config map when log collector is disabled")
		}
		return nil
	}

	if cr.Spec.LogCollector.LogRotate == nil || cr.Spec.LogCollector.LogRotate.Configuration == "" {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, logrotate.ConfigMapName(cr.Name)); err != nil {
			return errors.Wrap(err, "failed to delete log rotate config map when the configuration is empty")
		}
		return nil
	}

	cm := &corev1.ConfigMap{
		Name:      logrotate.ConfigMapName(cr.Name),
		Namespace: cr.GetNamespace(),
		Labels:    naming.ClusterLabels(cr),
		Data: map[string]string{
			logrotate.MongodbConfig: cr.Spec.LogCollector.LogRotate.Configuration,
		},
	}

	err := r.createOrUpdateConfigMap(ctx, cr, cm)
	if err != nil {
		return errors.Wrap(err, "create or update config map")
	}

	return nil
}

func deleteConfigMapIfExists(ctx context.Context, cl client.Client, cr *api.PerconaServerMongoDB, cmName string) error {
	configMap := &corev1.ConfigMap{}

	err := cl.Get(ctx, types.NamespacedName{
		Namespace: cr.Namespace,
		Name:      cmName,
	}, configMap)
	if err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "get config map")
	}

	if k8serrors.IsNotFound(err) {
		return nil
	}

	if !metav1.IsControlledBy(configMap, cr) {
		return nil
	}

	return client.IgnoreNotFound(cl.Delete(ctx, configMap))
}

func (r *ReconcilePerconaServerMongoDB) createOrUpdateConfigMap(ctx context.Context, cr *api.PerconaServerMongoDB, configMap *corev1.ConfigMap) error {
	err := setControllerReference(cr, configMap, r.scheme)
	if err != nil {
		return errors.Wrapf(err, "failed to set controller ref for config map %s", configMap.Name)
	}

	currMap := &corev1.ConfigMap{}
	err = r.client.Get(ctx, types.NamespacedName{
		Namespace: configMap.Namespace,
		Name:      configMap.Name,
	}, currMap)
	if err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "get current configmap")
	}

	if k8serrors.IsNotFound(err) {
		return r.client.Create(ctx, configMap)
	}

	if !util.MapEqual(currMap.Data, configMap.Data) {
		return r.client.Update(ctx, configMap)
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileMongos(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if err := r.resizeMongosPVCs(ctx, cr); err != nil {
		return errors.Wrap(err, "resize mongos PVCs")
	}

	if err := r.reconcileMongosStatefulset(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile mongos")
	}

	if err := r.enableBalancerIfNeeded(ctx, cr); err != nil {
		return errors.Wrap(err, "failed to start balancer")
	}

	if err := r.disableBalancerIfNeeded(ctx, cr); err != nil {
		return errors.Wrap(err, "failed to disable balancer")
	}

	if err := r.deleteMongosIfNeeded(ctx, cr); err != nil {
		return errors.Wrap(err, "delete mongos")
	}

	if err := r.deleteCfgIfNeeded(ctx, cr); err != nil {
		return errors.Wrap(err, "delete config server")
	}

	return nil
}

// mongosLogStorageResizable reports whether mongos log volumes are resized and shrunk.
func mongosLogStorageResizable(cr *api.PerconaServerMongoDB) bool {
	return cr.Spec.Sharding.Enabled && cr.CompareVersion("1.24.0") >= 0 && cr.Spec.Sharding.Mongos.LogStorage() != nil
}

func (r *ReconcilePerconaServerMongoDB) resizeMongosPVCs(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	if !mongosLogStorageResizable(cr) {
		return nil
	}
	pvcSpec := cr.Spec.Sharding.Mongos.LogStorage()

	if rstRunning, err := r.isRestoreRunning(ctx, cr); err != nil {
		return errors.Wrap(err, "failed to check running restores")
	} else if rstRunning {
		return nil
	}

	msSts := psmdb.MongosStatefulset(cr)
	err := r.client.Get(ctx, types.NamespacedName{Name: msSts.Name, Namespace: msSts.Namespace}, msSts)
	if k8serrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return errors.Wrapf(err, "get statefulset %s", msSts.Name)
	}

	// When a PVC shrink is in progress the STS was deleted (cascade=orphan) and
	// recreated with a new revision. Orphaned pods keep the old revision, so
	// UpdatedReplicas stays at 0 until the shrink state machine deletes each pod.
	// Skip the staleness gates so the state machine can advance.
	if _, shrinking := cr.GetPVCShrinkState(msSts.Name); !shrinking {
		if uptodate, err := r.isAllSfsUpToDate(ctx, cr); err != nil {
			return errors.Wrap(err, "failed to check if all sfs are up to date")
		} else if !uptodate {
			return nil
		}
		if msSts.Status.UpdatedReplicas < msSts.Status.Replicas {
			return nil
		}
	}

	ls := naming.MongosLabels(cr)
	if err := r.reconcileStorageAutoscaling(ctx, cr, msSts, psmdbconfig.MongosLogVolClaimName, pvcSpec,
		ls, r.mongosLogStorageWriter(cr)); err != nil {
		logf.FromContext(ctx).Error(err, "failed to reconcile storage autoscaling", "statefulset", msSts.Name)
	}

	if _, err := r.resizeVolumesIfNeeded(ctx, cr, msSts, ls, psmdbconfig.MongosLogVolClaimName, *pvcSpec); err != nil {
		return errors.Wrap(err, "resize mongos volumes")
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileMongosStatefulset(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	if !cr.Spec.Sharding.Enabled {
		return nil
	}

	stsList, err := r.getStatefulsetsExceptMongos(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "failed to get all non-mongos sts")
	}
	uptodate, err := r.isStsListUpToDate(ctx, cr, &stsList)
	if err != nil {
		return errors.Wrap(err, "failed to check if all non-mongos sts are up to date")
	}

	rstRunning, err := r.isRestoreRunning(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "failed to check running restores")
	}

	mongosFirst, err := r.shouldUpdateMongosFirst(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "should update mongos first")
	}
	if (!uptodate && !mongosFirst) || rstRunning {
		return nil
	}

	var currentVCT []corev1.PersistentVolumeClaim

	sts := psmdb.MongosStatefulset(cr)
	err = setControllerReference(cr, sts, r.scheme)
	if err != nil {
		return errors.Wrapf(err, "set owner ref for statefulset %s", sts.Name)
	}
	err = r.client.Get(ctx, types.NamespacedName{Name: sts.Name, Namespace: sts.Namespace}, sts)
	if err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrapf(err, "get statefulset %s", sts.Name)
	}
	if err == nil && cr.CompareVersion("1.23.1") >= 0 {
		currentVCT = sts.Spec.VolumeClaimTemplates
		recreated, err := r.recreateStsForClaims(ctx, cr, sts, map[string]bool{
			psmdbconfig.MongosLogVolClaimName: cr.Spec.Sharding.Mongos.LogStorage() != nil,
		})
		if err != nil || recreated {
			return err
		}

		if _, ok := sts.Annotations[api.AnnotationPVCResizeInProgress]; ok {
			log.V(1).Info("PVC resize in progress, skipping reconciliation of statefulset", "name", sts.Name)
			return nil
		}

		if _, ok := cr.GetPVCShrinkState(sts.Name); ok {
			log.V(1).Info("PVC shrink in progress, skipping reconciliation of mongos statefulset", "name", sts.Name)
			return nil
		}
	}

	cfgPods, err := psmdb.GetRSPods(ctx, r.client, cr, api.ConfigReplSetName)
	if err != nil {
		return errors.Wrap(err, "get configsvr pods")
	}

	// wait all configsvr pods to prevent unnecessary updates to mongos
	if int(cr.Spec.Sharding.ConfigsvrReplSet.GetMongodSize()) > len(cfgPods.Items) {
		return nil
	}

	cfgRs := cr.Spec.Sharding.ConfigsvrReplSet
	cfgInstances := make([]string, 0, len(cfgPods.Items)+len(cr.Spec.Sharding.ConfigsvrReplSet.ExternalNodes))
	for _, pod := range cfgPods.Items {
		host, err := psmdb.MongoHost(ctx, r.client, cr, cr.Spec.ClusterServiceDNSMode, cfgRs, false, pod)
		if err != nil {
			return errors.Wrapf(err, "get host for pod '%s'", pod.Name)
		}
		cfgInstances = append(cfgInstances, host)
	}

	for _, ext := range cr.Spec.Sharding.ConfigsvrReplSet.ExternalNodes {
		cfgInstances = append(cfgInstances, ext.Host)
	}

	keyfileSecretErr := r.client.Get(ctx, types.NamespacedName{Name: cr.Spec.Secrets.GetInternalKey(cr), Namespace: cr.Namespace}, &corev1.Secret{})
	if client.IgnoreNotFound(keyfileSecretErr) != nil {
		return errors.Wrap(keyfileSecretErr, "check keyfile secret for mongos")
	}

	configs := psmdb.StatefulConfigParams{}
	configs.MongoDConf, err = r.getCustomConfig(ctx, cr.Namespace, naming.MongosCustomConfigName(cr))
	if err != nil {
		return errors.Wrap(err, "check if mongos custom configuration exists")
	}

	if cr.CompareVersion("1.23.1") >= 0 {
		if cr.IsLogCollectorEnabled() {
			configs.LogCollectionConf, err = r.getCustomConfig(ctx, cr.Namespace, logcollector.ConfigMapName(cr.Name))
			if err != nil {
				return errors.Wrap(err, "check if log collection custom configuration exists")
			}

			configs.LogRotateConf, err = r.getCustomConfig(ctx, cr.Namespace, logrotate.ConfigMapName(cr.Name))
			if err != nil {
				return errors.Wrap(err, "check if log rotate configuration exists")
			}

			if cr.Spec.LogCollector.LogRotate != nil && cr.Spec.LogCollector.LogRotate.ExtraConfig.Name != "" {
				configs.LogRotateExtraConf, err = r.getCustomConfig(ctx, cr.Namespace, cr.Spec.LogCollector.LogRotate.ExtraConfig.Name)
				if err != nil {
					return errors.Wrap(err, "check if log rotate extra configuration exists")
				}
			}
		}
	}

	templateSpec, err := psmdb.MongosTemplateSpec(cr, r.initImage, log, configs, cfgInstances, keyfileSecretErr == nil)
	if err != nil {
		return errors.Wrapf(err, "create template spec for mongos")
	}

	sslAnn, err := r.sslAnnotation(ctx, cr)
	if err != nil {
		if errors.Is(err, errTLSNotReady) {
			return nil
		}
		return errors.Wrap(err, "failed to get ssl annotations")
	}
	if templateSpec.Annotations == nil {
		templateSpec.Annotations = make(map[string]string)
	}

	maps.Copy(templateSpec.Annotations, sslAnn)

	secret := new(corev1.Secret)
	err = r.client.Get(ctx, types.NamespacedName{Name: api.UserSecretName(cr), Namespace: cr.Namespace}, secret)
	if client.IgnoreNotFound(err) != nil {
		return errors.Wrapf(err, "check pmm secrets: %s", api.UserSecretName(cr))
	}
	pmmC := pmm.Container(ctx, cr, secret, cfgRs.GetPort(), cr.Spec.PMM.MongosParams)
	if pmmC != nil {
		templateSpec.Spec.Volumes = psmdb.AddPMMTmpVolume(cr, pmmC, templateSpec.Spec.Volumes)
		templateSpec.Spec.Containers = append(
			templateSpec.Spec.Containers,
			*pmmC,
		)
	}

	pvcs := cr.Spec.Sharding.Mongos.SidecarPVCs
	if err := ensurePVCs(ctx, r.client, cr.Namespace, pvcs); err != nil {
		return errors.Wrap(err, "ensure pvc")
	}

	sts.Spec = psmdb.MongosStatefulsetSpec(cr, templateSpec)

	if len(currentVCT) > 0 {
		// Pin the volumeClaimTemplates, they should never change here.
		sts.Spec.VolumeClaimTemplates = currentVCT
	}
	// The statefulset was deleted for the shrink, recreate it with the shrink target.
	if state, ok := cr.GetPVCShrinkState(sts.Name); ok {
		target, err := resource.ParseQuantity(state.TargetSize)
		if err != nil {
			return errors.Wrapf(err, "parse shrink target size of %s", sts.Name)
		}
		pinShrinkTarget(sts, psmdbconfig.MongosLogVolClaimName, target)
	}

	err = r.createOrUpdate(ctx, sts)
	if err != nil {
		return errors.Wrapf(err, "update or create mongos %s", sts)
	}

	err = r.reconcilePDB(ctx, cr, cr.Spec.Sharding.Mongos.PodDisruptionBudget, naming.MongosLabels(cr), naming.MongosPDBName(cr), cr.GetNamespace())
	if err != nil {
		return errors.Wrap(err, "reconcile PodDisruptionBudget for mongos")
	}

	err = r.smartMongosUpdate(ctx, cr, sts)
	if err != nil {
		return errors.Wrap(err, "smart update")
	}

	return nil
}

func ensurePVCs(
	ctx context.Context,
	cl client.Client,
	namespace string,
	pvcs []corev1.PersistentVolumeClaim,
) error {
	for _, pvc := range pvcs {
		// ignore pvc namespace
		pvc.Namespace = namespace

		err := cl.Get(ctx,
			types.NamespacedName{Namespace: pvc.Namespace, Name: pvc.Name},
			&corev1.PersistentVolumeClaim{})
		if err == nil {
			// already exists
			continue
		}

		if !k8serrors.IsNotFound(err) {
			return errors.Wrapf(err, "get %v/%v", pvc.Namespace, pvc.Name)
		}

		if err := cl.Create(ctx, &pvc); err != nil {
			return errors.Wrapf(err, "create PVC %v/%v", pvc.Namespace, pvc.Name)
		}
	}

	return nil
}

var errTLSNotReady = errors.New("waiting for TLS secret")

// currentSSLAnnotation reads the current SSL annotations from existing StatefulSets
// to preserve them when the TLS secret is missing.
func (r *ReconcilePerconaServerMongoDB) currentSSLAnnotation(ctx context.Context, cr *api.PerconaServerMongoDB) (map[string]string, error) {
	annotation := map[string]string{
		naming.AnnotationSSLHash:         "",
		naming.AnnotationSSLInternalHash: "",
	}

	sfsList := appsv1.StatefulSetList{}
	if err := r.client.List(
		ctx, &sfsList,
		&client.ListOptions{
			Namespace: cr.Namespace,
			LabelSelector: labels.SelectorFromSet(map[string]string{
				naming.LabelKubernetesInstance: cr.Name,
			}),
		},
	); err != nil {
		return nil, errors.Wrap(err, "failed to get statefulset list")
	}

	if len(sfsList.Items) > 0 {
		sts := sfsList.Items[0]
		if v, ok := sts.Spec.Template.Annotations[naming.AnnotationSSLHash]; ok {
			annotation[naming.AnnotationSSLHash] = v
		}
		if v, ok := sts.Spec.Template.Annotations[naming.AnnotationSSLInternalHash]; ok {
			annotation[naming.AnnotationSSLInternalHash] = v
		}
		if v, ok := sts.Spec.Template.Annotations[naming.AnnotationPBMTLSHash]; ok {
			annotation[naming.AnnotationPBMTLSHash] = v
		}
	}

	return annotation, nil
}

func (r *ReconcilePerconaServerMongoDB) sslAnnotation(ctx context.Context, cr *api.PerconaServerMongoDB) (map[string]string, error) {
	annotation := make(map[string]string)

	annotation[naming.AnnotationSSLHash] = ""
	annotation[naming.AnnotationSSLInternalHash] = ""

	getSecret := func(name string) (*corev1.Secret, error) {
		secretObj := corev1.Secret{}
		err := r.client.Get(
			ctx,
			types.NamespacedName{
				Namespace: cr.Namespace,
				Name:      name,
			},
			&secretObj,
		)
		if err != nil {
			return nil, err
		}
		return &secretObj, nil
	}

	isUserProvidedOnly := cr.Spec.TLS != nil && cr.Spec.TLS.CertManagementPolicy == api.CertManagementUserProvidedOnly

	sslSecret, err := getSecret(api.SSLSecretName(cr))
	if err != nil {
		if k8serrors.IsNotFound(err) {
			if cr.UnsafeTLSDisabled() {
				return annotation, nil
			}
			if isUserProvidedOnly {
				logf.FromContext(ctx).Error(nil, "TLS secret not found, skipping annotation update since certManagementPolicy is userProvidedOnly", "secret", api.SSLSecretName(cr))
				cr.Status.AddCondition(api.ClusterCondition{
					Status:  api.ConditionFalse,
					Type:    api.ConditionTypeTLSSecretsReady,
					Reason:  "TLSSecretNotFound",
					Message: fmt.Sprintf("TLS secret %s is missing, certManagementPolicy is userProvidedOnly", api.SSLSecretName(cr)),
				})
				return r.currentSSLAnnotation(ctx, cr)
			}
			return nil, errTLSNotReady
		}
		return nil, errors.Wrapf(err, "get secret/%s", api.SSLSecretName(cr))
	}
	annotation[naming.AnnotationSSLHash] = secretHash(sslSecret)
	if cr.CompareVersion("1.24.0") >= 0 && cr.TLSEnabled() && cr.Spec.Backup.Enabled {
		name := tls.CertificatePBMClient(cr).SecretName()
		secret, err := getSecret(name)
		if k8serrors.IsNotFound(err) {
			if isUserProvidedOnly {
				logf.FromContext(ctx).Error(nil, "TLS secret not found, skipping annotation update since certManagementPolicy is userProvidedOnly", "secret", name)
				cr.Status.AddCondition(api.ClusterCondition{
					Status:  api.ConditionFalse,
					Type:    api.ConditionTypeTLSSecretsReady,
					Reason:  "TLSSecretNotFound",
					Message: fmt.Sprintf("TLS secret %s is missing, certManagementPolicy is userProvidedOnly", name),
				})
				return r.currentSSLAnnotation(ctx, cr)
			}
			return nil, errTLSNotReady
		}
		if err != nil {
			return nil, errors.Wrapf(err, "get secret/%s", name)
		}
		annotation[naming.AnnotationPBMTLSHash] = secretHash(secret)
	}

	sslInternalSecret, err := getSecret(api.SSLInternalSecretName(cr))
	if err != nil {
		if k8serrors.IsNotFound(err) {
			isCustomSecret, serr := tls.IsSecretCreatedByUser(ctx, r.client, cr, sslSecret)
			if serr != nil {
				return nil, errors.Wrap(serr, "failed to check if secret is created by user")
			}
			if cr.UnsafeTLSDisabled() || isCustomSecret {
				return annotation, nil
			}
			if isUserProvidedOnly {
				logf.FromContext(ctx).Error(nil, "TLS secret not found, skipping annotation update since certManagementPolicy is userProvidedOnly", "secret", api.SSLInternalSecretName(cr))
				cr.Status.AddCondition(api.ClusterCondition{
					Status:  api.ConditionFalse,
					Type:    api.ConditionTypeTLSSecretsReady,
					Reason:  "TLSSecretNotFound",
					Message: fmt.Sprintf("TLS secret %s is missing, certManagementPolicy is userProvidedOnly", api.SSLInternalSecretName(cr)),
				})
				return r.currentSSLAnnotation(ctx, cr)
			}
			return nil, errTLSNotReady
		}
		return nil, errors.Wrapf(err, "get secret/%s", api.SSLInternalSecretName(cr))
	}
	annotation[naming.AnnotationSSLInternalHash] = secretHash(sslInternalSecret)

	cr.Status.AddCondition(api.ClusterCondition{
		Status: api.ConditionTrue,
		Type:   api.ConditionTypeTLSSecretsReady,
	})

	return annotation, nil
}

func secretHash(secret *corev1.Secret) string {
	if secret == nil {
		return ""
	}
	secretString := fmt.Sprintln(secret.Data)
	return fmt.Sprintf("%x", md5.Sum([]byte(secretString)))
}

// deletePDB removes a PodDisruptionBudget reconcilePDB created. They are owned
// by the cluster, so they are not garbage-collected with the workload: the
// code that removes a replset or mongos removes its budget too.
func (r *ReconcilePerconaServerMongoDB) deletePDB(ctx context.Context, cr *api.PerconaServerMongoDB, name string) error {
	pdb := &policyv1.PodDisruptionBudget{Name: name, Namespace: cr.Namespace}
	if err := k8sutils.DeleteIfExists(ctx, r.client, pdb); err != nil {
		return errors.Wrapf(err, "delete PDB %s", pdb.Name)
	}
	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcilePDB(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	spec *api.PodDisruptionBudgetSpec,
	labels map[string]string,
	name string,
	namespace string,
	excludeComponents ...string,
) error {
	if spec == nil {
		return nil
	}

	pdb := psmdb.PodDisruptionBudget(spec, name, namespace, labels, excludeComponents...)
	if cr.CompareVersion("1.17.0") < 0 {
		pdb.Labels = nil
	}

	if err := controllerutil.SetOwnerReference(cr, pdb, r.scheme); err != nil {
		return errors.Wrap(err, "set owner reference")
	}

	return r.createOrUpdate(ctx, pdb)
}

func (r *ReconcilePerconaServerMongoDB) createOrUpdate(ctx context.Context, obj client.Object) error {
	log := logf.FromContext(ctx).WithValues(
		"name", obj.GetName(),
		"kind", obj.GetObjectKind(),
		"generation", obj.GetGeneration(),
		"resourceVersion", obj.GetResourceVersion(),
	)

	status, err := util.Apply(ctx, r.client, obj)

	switch status {
	case util.ApplyStatusCreated:
		log.V(1).Info("Object created")
	case util.ApplyStatusUpdated:
		log.V(1).Info("Object updated")
	}
	return err
}

func (r *ReconcilePerconaServerMongoDB) createOrUpdateSvc(ctx context.Context, cr *api.PerconaServerMongoDB, svc *corev1.Service, saveOldMeta bool) error {
	if !saveOldMeta && len(cr.Spec.IgnoreAnnotations) == 0 && len(cr.Spec.IgnoreLabels) == 0 {
		return r.createOrUpdate(ctx, svc)
	}
	oldSvc := new(corev1.Service)
	err := r.client.Get(ctx, types.NamespacedName{
		Name:      svc.GetName(),
		Namespace: svc.GetNamespace(),
	}, oldSvc)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return r.createOrUpdate(ctx, svc)
		}
		return errors.Wrap(err, "get object")
	}

	if saveOldMeta {
		oldAnnotations := oldSvc.GetAnnotations()
		removeStaleExternalDNSAnnotations(oldAnnotations, svc.GetAnnotations())
		svc.SetAnnotations(util.MapMerge(oldAnnotations, svc.GetAnnotations()))
		svc.SetLabels(util.MapMerge(oldSvc.GetLabels(), svc.GetLabels()))
	}
	setIgnoredAnnotations(cr, svc, oldSvc)
	setIgnoredLabels(cr, svc, oldSvc)
	return r.createOrUpdate(ctx, svc)
}

func removeStaleExternalDNSAnnotations(oldAnnotations, desired map[string]string) {
	if oldAnnotations[naming.AnnotationExternalDNSManaged] == "" && desired[naming.AnnotationExternalDNSManaged] == "" {
		return
	}
	for _, k := range []string{
		naming.AnnotationExternalDNSHostname,
		naming.AnnotationExternalDNSTTL,
		naming.AnnotationExternalDNSManaged,
	} {
		if _, ok := desired[k]; !ok {
			delete(oldAnnotations, k)
		}
	}
}

func setIgnoredAnnotations(cr *api.PerconaServerMongoDB, obj, oldObject client.Object) {
	oldAnnotations := oldObject.GetAnnotations()
	if len(oldAnnotations) == 0 {
		return
	}

	ignoredAnnotations := util.MapFilterByKeys(oldAnnotations, cr.Spec.IgnoreAnnotations)

	annotations := util.MapMerge(obj.GetAnnotations(), ignoredAnnotations)
	obj.SetAnnotations(annotations)
}

func setIgnoredLabels(cr *api.PerconaServerMongoDB, obj, oldObject client.Object) {
	oldLabels := oldObject.GetLabels()
	if len(oldLabels) == 0 {
		return
	}

	ignoredLabels := util.MapFilterByKeys(oldLabels, cr.Spec.IgnoreLabels)

	labels := util.MapMerge(obj.GetLabels(), ignoredLabels)
	obj.SetLabels(labels)
}

func setControllerReference(owner client.Object, obj metav1.Object, scheme *runtime.Scheme) error {
	ownerRef, err := OwnerRef(owner, scheme)
	if err != nil {
		return err
	}
	obj.SetOwnerReferences(append(obj.GetOwnerReferences(), ownerRef))
	return nil
}

// OwnerRef returns OwnerReference to object
func OwnerRef(ro client.Object, scheme *runtime.Scheme) (metav1.OwnerReference, error) {
	gvk, err := apiutil.GVKForObject(ro, scheme)
	if err != nil {
		return metav1.OwnerReference{}, err
	}

	trueVar := true

	ca, err := meta.Accessor(ro)
	if err != nil {
		return metav1.OwnerReference{}, err
	}

	return metav1.OwnerReference{
		APIVersion: gvk.GroupVersion().String(),
		Kind:       gvk.Kind,
		Name:       ca.GetName(),
		UID:        ca.GetUID(),
		Controller: &trueVar,
	}, nil
}

func (r *ReconcilePerconaServerMongoDB) getCustomConfig(ctx context.Context, namespace, name string) (psmdbconfig.CustomConfig, error) {
	n := types.NamespacedName{
		Namespace: namespace,
		Name:      name,
	}

	sources := []psmdbconfig.VolumeSourceType{
		psmdbconfig.VolumeSourceSecret,
		psmdbconfig.VolumeSourceConfigMap,
	}

	for _, s := range sources {
		obj := psmdbconfig.VolumeSourceTypeToObj(s)

		ok, err := getObjectByName(ctx, r.client, n, obj.GetRuntimeObject())
		if err != nil {
			return psmdbconfig.CustomConfig{}, errors.Wrapf(err, "get %s", s)
		}
		if !ok {
			continue
		}

		hashHex, err := obj.GetHashHex()
		if err != nil {
			return psmdbconfig.CustomConfig{}, errors.Wrapf(err, "failed to get hash of %s", s)
		}

		conf := psmdbconfig.CustomConfig{
			Type:    s,
			HashHex: hashHex,
		}

		return conf, nil
	}

	return psmdbconfig.CustomConfig{}, nil
}

func getObjectByName(ctx context.Context, c client.Client, n types.NamespacedName, obj client.Object) (bool, error) {
	err := c.Get(ctx, n, obj)
	if err != nil && !k8serrors.IsNotFound(err) {
		return false, err
	}

	// object exists
	if err == nil {
		return true, nil
	}

	return false, nil
}

// getStatefulSetsToRemove returns the member StatefulSets of a replica set that the
// desired topology no longer declares, sorted by name.
func (r *ReconcilePerconaServerMongoDB) getStatefulSetsToRemove(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	set *membergroup.Set,
) ([]appsv1.StatefulSet, error) {
	observed := appsv1.StatefulSetList{}
	if err := r.client.List(ctx, &observed, &client.ListOptions{
		Namespace: cr.Namespace,
		LabelSelector: labels.SelectorFromSet(map[string]string{
			naming.LabelKubernetesInstance: cr.Name,
			naming.LabelKubernetesReplset:  set.GetReplsetName(),
		}),
	}); err != nil {
		return nil, errors.Wrap(err, "list statefulsets")
	}

	desired := make(map[string]struct{}, set.Len())
	for _, name := range set.GetStatefulSetNames() {
		desired[name] = struct{}{}
	}

	out := make([]appsv1.StatefulSet, 0)
	for i := range observed.Items {
		sts := observed.Items[i]

		// Neither is a replica set member, so neither is ours to retire.
		switch sts.Labels[naming.LabelKubernetesComponent] {
		case naming.ComponentMongos, naming.ComponentSearch:
			continue
		}
		if !metav1.IsControlledBy(&sts, cr) {
			continue
		}
		if _, ok := desired[sts.Name]; ok {
			continue
		}

		out = append(out, sts)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	return out, nil
}

func (r *ReconcilePerconaServerMongoDB) cleanupRemovedInstances(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	set *membergroup.Set,
) error {
	log := logf.FromContext(ctx).WithName("retireGroups").WithValues("replset", rs.Name)

	retiring, err := r.getStatefulSetsToRemove(ctx, cr, set)
	if err != nil {
		return err
	}
	if len(retiring) == 0 {
		return nil
	}

	target, err := r.downscaleTarget(ctx, cr, set)
	if err != nil {
		return err
	}

	for i := range retiring {
		sts := &retiring[i]

		observed := int32(0)
		if sts.Spec.Replicas != nil {
			observed = *sts.Spec.Replicas
		}

		if observed > 0 {
			// Scale to the budgeted target rather than straight to zero.
			// MongoDB drops one member from rs.conf() per reconciliation, so a
			// workload emptied in one update leaves the rest of its members in
			// the live config with no pod behind them -- and if they carried
			// enough votes, no primary is left to reconfigure them away.
			want, ok := target[sts.Name]
			if !ok || want >= observed {
				log.V(1).Info("holding retiring group until the next pass", "statefulset", sts.Name, "replicas", observed)
				continue
			}

			log.Info("scaling down retiring group", "statefulset", sts.Name, "from", observed, "to", want)
			sts.Spec.Replicas = new(want)
			if err := r.client.Update(ctx, sts); err != nil {
				return errors.Wrapf(err, "scale down retiring statefulset %s", sts.Name)
			}
			continue
		}

		if sts.Status.Replicas > 0 {
			log.V(1).Info("waiting for retiring group pods to terminate", "statefulset", sts.Name)
			continue
		}

		log.Info("deleting retired group workload", "statefulset", sts.Name)
		if err := k8sutils.DeleteIfExists(ctx, r.client, sts); err != nil {
			return errors.Wrapf(err, "delete retired statefulset %s", sts.Name)
		}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) cleanupStaleGroupConfigs(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	want map[string]struct{},
) error {
	log := logf.FromContext(ctx)

	list := new(corev1.ConfigMapList)
	if err := r.client.List(ctx, list, &client.ListOptions{
		Namespace:     cr.Namespace,
		LabelSelector: labels.SelectorFromSet(naming.RSLabels(cr, rs)),
	}); err != nil {
		return errors.Wrap(err, "list config maps")
	}

	prefix := cr.Name + "-" + rs.Name + "-"

	for i := range list.Items {
		cm := &list.Items[i]
		if !metav1.IsControlledBy(cm, cr) {
			continue
		}
		if !strings.HasPrefix(cm.Name, prefix) {
			continue
		}
		if _, ok := want[cm.Name]; ok {
			continue
		}

		// separate sub-system, ignore
		if cm.Name == naming.SearchConfigMapName(cr, rs) {
			continue
		}

		log.Info("deleting configuration of retired group", "configMap", cm.Name)
		if err := k8sutils.DeleteIfExists(ctx, r.client, cm); err != nil {
			return errors.Wrapf(err, "delete config map %s", cm.Name)
		}
	}

	return nil
}

// downscaleTarget returns the member count each workload should be reconciled
// to on a given pass, keyed by StatefulSet name.
//
// At most one member is removed per replica set per reconciliation. Removing
// one voter from every group independently could take a majority offline in a
// single pass.
//
// Instances that have been removed from the spec are budgeted here too,
// and they are budgeted first. They are on their way out either way, and
// holding one at its old size while a declared group shrinks only keeps its
// members in rs.conf() for longer.
func (r *ReconcilePerconaServerMongoDB) downscaleTarget(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	set *membergroup.Set,
) (map[string]int32, error) {
	target := make(map[string]int32, set.Len()) // statefulset -> replicas mapping
	budget := 1                                 // how many members are downscaled each pass

	retiring, err := r.getStatefulSetsToRemove(ctx, cr, set)
	if err != nil {
		return nil, err
	}

	for i := range retiring {
		sts := &retiring[i]

		observed := int32(0)
		if sts.Spec.Replicas != nil {
			observed = *sts.Spec.Replicas
		}
		if observed == 0 {
			target[sts.Name] = 0
			continue
		}

		if budget == 0 {
			target[sts.Name] = observed
			continue
		}
		budget--

		target[sts.Name] = observed - 1
	}

	for _, group := range set.GetAll() {
		target[group.STSName] = group.Replicas

		sts := new(appsv1.StatefulSet)
		err := r.client.Get(ctx,
			types.NamespacedName{Name: group.STSName, Namespace: cr.Namespace}, sts)
		if k8serrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, errors.Wrapf(err, "get statefulset %s", group.STSName)
		}
		if sts.Spec.Replicas == nil {
			continue
		}

		observed := *sts.Spec.Replicas
		gap := observed - group.Replicas

		if gap <= 0 {
			continue
		}

		if budget == 0 {
			// Hold this group at its observed size until a later pass.
			target[group.STSName] = observed
			continue
		}
		budget--

		if gap > 1 {
			target[group.STSName] = observed - 1
		}
	}

	return target, nil
}

// shutdownTarget returns the member count each group should be scaled to on
// a given reconciliation while the replica set is shutting down, and whether
// the shutdown is complete.
//
// Ordering is based on replica set quorum and observed primary state.
// A group that cannot hold the primary may still vote (hidden members vote,
// arbiters vote). Dropping them alongside the primary's group would lose
// quorum mid-shutdown.
//
// Phases:
//  1. Every non-voting group goes to zero immediately.
//  2. Voting groups that do not hold the live primary are drained one member
//     per pass while more than one voting member remains.
//  3. The group holding the live primary is drained last, lowest ordinal
//     surviving, so the final member standing is the one holding every
//     acknowledged write.
//
// It is not a pure computation: phase 3 steps the primary down onto the lowest
// ordinal when it is not already there, because a StatefulSet removes its
// highest ordinal first.
func (r *ReconcilePerconaServerMongoDB) shutdownTarget(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	set *membergroup.Set,
) (map[string]int32, bool, error) {
	log := logf.FromContext(ctx).WithName("shutdown").WithValues("replset", rs.Name)

	type observedGroup struct {
		group membergroup.Group
		// pods is every pod of the group, terminating ones included: the
		// shutdown is only finished once they have all gone.
		pods []corev1.Pod
		// live excludes pods that are already terminating. Targets come from
		// this, because counting a terminating pod would scale the StatefulSet
		// back to the size it has just left.
		live       []corev1.Pod
		primary    bool
		primaryPod string
	}

	target := make(map[string]int32, set.Len())
	observed := make([]observedGroup, 0, set.Len())
	totalRunning := 0

	for _, group := range set.GetAll() {
		pods, err := psmdb.GetGroupPods(ctx, r.client, cr, rs, group)
		if err != nil {
			return nil, false, err
		}

		og := observedGroup{group: group, pods: pods.Items}
		for i := range pods.Items {
			if pods.Items[i].DeletionTimestamp == nil {
				og.live = append(og.live, pods.Items[i])
			}
		}

		target[group.Name] = 0
		totalRunning += len(og.pods)
		observed = append(observed, og)
	}

	if totalRunning == 0 {
		return target, true, nil
	}

	primaryGroup := ""
	readyDataBearing := 0
	var probePods []corev1.Pod // all pods that can give us the memberConfig

	for i := range observed {
		og := &observed[i]
		if !og.group.DataBearing {
			continue
		}
		for j := range og.live {
			pod := og.live[j]
			if !k8sutils.IsContainerAndPodRunning(pod, og.group.ContainerName) || !isPodReady(pod) {
				continue
			}
			readyDataBearing++
			probePods = append(probePods, pod)

			isPrimary, err := r.isPodPrimary(ctx, cr, pod, rs)
			if err != nil {
				return nil, false, errors.Wrapf(err, "is pod %s primary", pod.Name)
			}
			if isPrimary {
				og.primary = true
				og.primaryPod = pod.Name
				primaryGroup = og.group.Name
				break
			}
		}
		if og.primary {
			break
		}
	}

	// Phase 1: non-voting groups go straight to zero. None of them affects
	// quorum.
	votingLive := 0
	for i := range observed {
		og := &observed[i]
		if og.group.Member.Votes == 0 {
			target[og.group.Name] = 0
			continue
		}
		target[og.group.Name] = int32(len(og.live))
		votingLive += len(og.live)
	}

	// configVoters is how many voters are still configured in mongodb.
	configVoters, known := r.configuredVoters(ctx, cr, rs, probePods)
	if !known { // config not known, assume it matches the live members
		log.V(1).Info("no member could report the replica set config, assuming it matches the live members")
		configVoters = votingLive
	}

	if quorum := configVoters/2 + 1; configVoters > votingLive && votingLive-1 < quorum {
		if votingLive >= quorum {
			// dead voters, wait for them to be reconciled in mongodb
			log.Info("holding the shutdown until the replica set config catches up",
				"liveVoters", votingLive, "configuredVoters", configVoters, "quorum", quorum)
			return target, false, nil
		}

		log.Info("quorum cannot be recovered, shutting every member group down",
			"liveVoters", votingLive, "configuredVoters", configVoters, "quorum", quorum)
		for name := range target {
			target[name] = 0
		}
		return target, false, nil
	}

	// Phase 2: drain one voting non-primary member per pass.
	for i := range observed {
		og := &observed[i]
		if og.group.Member.Votes == 0 || og.primary || len(og.live) == 0 {
			continue
		}
		// Never take the last voter down here. Leaving it to phase 3 keeps it
		// alive until the primary's group is drained instead of dying alongside it.
		if votingLive <= 1 {
			break
		}
		target[og.group.Name] = int32(len(og.live)) - 1
		log.V(1).Info("draining voting member", "group", og.group.Name,
			"from", len(og.live), "to", target[og.group.Name])
		return target, false, nil
	}

	// Phase 3: only the primary's group has voting members left. Drain it to
	// one, then to zero.
	for i := range observed {
		og := &observed[i]
		if og.group.Name != primaryGroup {
			continue
		}

		if len(og.live) <= 1 {
			target[og.group.Name] = 0
			return target, false, nil
		}

		// A StatefulSet removes its highest ordinal first, so the primary has
		// to sit on the lowest one before this group may shrink. Otherwise the
		// member holding the newest writes is the first to go.
		if og.live[0].Name != og.primaryPod {
			// Hold at the current size either way: nothing may shrink until the
			// primary has moved.
			target[og.group.Name] = int32(len(og.live))

			if len(og.live) != len(og.pods) {
				log.V(1).Info("waiting for terminating pods before moving the primary",
					"group", og.group.Name)
				return target, false, nil
			}

			log.Info("moving the primary to the lowest ordinal before shrinking",
				"group", og.group.Name, "pod", og.live[0].Name)
			if err := r.setPrimary(ctx, cr, rs, set, og.live[0]); err != nil {
				return nil, false, errors.Wrap(err, "set primary")
			}

			return target, false, nil
		}

		target[og.group.Name] = int32(len(og.live)) - 1
		return target, false, nil
	}

	// No primary was observed. If a data bearing node exists, wait for one to be elected
	// before scaling down everything.
	if readyDataBearing > 0 {
		log.Info("no primary at the moment, holding the shutdown until one is elected")
		return target, false, nil
	}

	// Nothing is ready, so nothing can be elected and there is no last writer
	// left to protect. Take it all down.
	log.Info("no ready data-bearing member, shutting every member group down")
	for name := range target {
		target[name] = 0
	}
	return target, false, nil
}

// configuredVoters counts the voting members in the live replica set config,
// reporting whether any member could be asked at all.
func (r *ReconcilePerconaServerMongoDB) configuredVoters(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	pods []corev1.Pod,
) (int, bool) {
	cnf, _, ok := r.readLiveReplset(ctx, cr, rs, pods)
	if !ok {
		return 0, false
	}

	voters := 0
	for _, member := range cnf.Members {
		if member.Votes > 0 {
			voters++
		}
	}
	return voters, true
}

// readLiveReplset returns the replica set config and status from the first of
// the pods that can report them, and whether any of them could.
func (r *ReconcilePerconaServerMongoDB) readLiveReplset(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	pods []corev1.Pod,
) (mongo.RSConfig, mongo.Status, bool) {
	log := logf.FromContext(ctx)

	for i := range pods {
		cnf, status, err := r.readReplsetFromPod(ctx, cr, rs, pods[i])
		if err != nil {
			log.V(1).Info("could not read the replset config",
				"pod", pods[i].Name, "error", err.Error())
			continue
		}
		return cnf, status, true
	}

	return mongo.RSConfig{}, mongo.Status{}, false
}

func (r *ReconcilePerconaServerMongoDB) readReplsetFromPod(
	ctx context.Context,
	cr *api.PerconaServerMongoDB,
	rs *api.ReplsetSpec,
	pod corev1.Pod,
) (mongo.RSConfig, mongo.Status, error) {
	cli, err := r.standaloneClientWithRole(ctx, cr, rs, api.RoleClusterAdmin, pod)
	if err != nil {
		return mongo.RSConfig{}, mongo.Status{}, errors.Wrapf(err, "connect to %s", pod.Name)
	}
	defer func() {
		if err := cli.Disconnect(ctx); err != nil {
			logf.FromContext(ctx).Error(err, "failed to close connection")
		}
	}()

	cnf, err := cli.ReadConfig(ctx)
	if err != nil {
		return mongo.RSConfig{}, mongo.Status{}, errors.Wrapf(err, "read replset config from %s", pod.Name)
	}

	// An empty read is not a zero-voter replica set, it is no information.
	if len(cnf.Members) == 0 {
		return mongo.RSConfig{}, mongo.Status{}, errors.Errorf("replset config read from %s has no members", pod.Name)
	}

	status, err := cli.RSStatus(ctx)
	if err != nil {
		return mongo.RSConfig{}, mongo.Status{}, errors.Wrapf(err, "read replset status from %s", pod.Name)
	}

	return cnf, status, nil
}

// applyShutdownTarget writes the target into the working copy of the spec so
// downstream StatefulSet reconciliation scales the workloads. It never touches
// a group that is absent from the target.
func (r *ReconcilePerconaServerMongoDB) applyShutdownTarget(rs *api.ReplsetSpec, target map[string]int32) {
	if rs.InstanceMode() {
		for name, want := range target {
			if inst := rs.Instance(name); inst != nil {
				inst.Replicas = want
			}
		}
		return
	}

	for name, want := range target {
		switch name {
		case naming.GroupMongod:
			rs.SetMongodSize(want)
		case naming.GroupArbiter:
			rs.Arbiter.Size = want
		case naming.GroupNonVoting:
			rs.NonVoting.Size = want
		case naming.GroupHidden:
			rs.Hidden.Size = want
		}
	}
}

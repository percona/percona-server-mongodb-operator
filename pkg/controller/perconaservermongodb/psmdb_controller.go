package perconaservermongodb

import (
	"context"
	"crypto/md5"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"os"
	"sort"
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

	isDownscale, err := r.safeDownscale(ctx, cr)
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

	stsForDeletion, err := r.getSTSForDeletionWithTheirRSDetails(ctx, cr)
	if err != nil {
		return reconcile.Result{}, err
	}

	for _, rr := range stsForDeletion {
		if err := r.deleteRemovedReplsetSTS(ctx, cr, rr); err != nil {
			return reconcile.Result{}, err
		}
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

	// clean orphan PVCs if downscale
	if isDownscale {
		err = r.deleteOrphanPVCs(ctx, cr)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to delete orphan PVCs: %v", err)
		}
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

func (r *ReconcilePerconaServerMongoDB) reconcileReplset(ctx context.Context, cr *api.PerconaServerMongoDB, replset *api.ReplsetSpec) error {
	matchLabels := naming.MongodLabels(cr, replset)

	_, err := r.reconcileStatefulSet(ctx, cr, replset, matchLabels)
	if err != nil {
		err = errors.Errorf("reconcile StatefulSet for %s: %v", replset.Name, err)
		return err
	}

	if replset.Arbiter.Enabled {
		matchLabels = naming.ArbiterLabels(cr, replset)
		_, err := r.reconcileStatefulSet(ctx, cr, replset, matchLabels)
		if err != nil {
			err = errors.Errorf("reconcile Arbiter StatefulSet for %s: %v", replset.Name, err)
			return err
		}
	} else {
		if err := k8sutils.DeleteIfExists(ctx, r.client, psmdb.NewStatefulSet(naming.ArbiterStatefulSetName(cr, replset), cr.Namespace)); err != nil {
			return errors.Wrapf(err, "failed to delete arbiter statefulset: %s", naming.ArbiterStatefulSetName(cr, replset))
		}
	}

	if replset.NonVoting.Enabled {
		matchLabels = naming.NonVotingLabels(cr, replset)
		_, err := r.reconcileStatefulSet(ctx, cr, replset, matchLabels)
		if err != nil {
			err = errors.Errorf("reconcile nonVoting StatefulSet for %s: %v", replset.Name, err)
			return err
		}
	} else {
		if err := k8sutils.DeleteIfExists(ctx, r.client, psmdb.NewStatefulSet(naming.NonVotingStatefulSetName(cr, replset), cr.Namespace)); err != nil {
			return errors.Wrapf(err, "failed to delete non voting statefulset: %s", naming.NonVotingStatefulSetName(cr, replset))
		}
	}

	if replset.Hidden.Enabled {
		matchLabels = naming.HiddenLabels(cr, replset)
		_, err := r.reconcileStatefulSet(ctx, cr, replset, matchLabels)
		if err != nil {
			err = errors.Errorf("reconcile hidden StatefulSet for %s: %v", replset.Name, err)
			return err
		}
	} else {
		if err := k8sutils.DeleteIfExists(ctx, r.client, psmdb.NewStatefulSet(naming.HiddenStatefulSetName(cr, replset), cr.Namespace)); err != nil {
			return errors.Wrapf(err, "failed to delete hidden statefulset: %s", naming.HiddenStatefulSetName(cr, replset))
		}
	}

	if err := r.reconcileSearch(ctx, cr, replset); err != nil {
		return errors.Wrapf(err, "reconcile search for replset %s", replset.Name)
	}

	_, ok := cr.Status.Replsets[replset.Name]
	if !ok {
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

		if rs, ok := cr.Status.Replsets[replset.Name]; ok {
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

	mongodPods, err := r.getMongodPods(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get mongod pods")
	}
	mongosPods, err := r.getMongosPods(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get mongos pods")
	}
	if len(mongodPods.Items) != 0 || len(mongosPods.Items) != 0 {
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

	for _, rs := range cr.Spec.Replsets {
		if cr.Status.State == api.AppStateStopping {
			log.Info("pausing cluster", "replset", rs.Name)
		}
		rs.Arbiter.Enabled = false
		rs.NonVoting.Enabled = false
		rs.Hidden.Enabled = false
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

	rs, rsErr := r.getMongodStatefulsets(ctx, cr)
	if rsErr != nil && !k8serrors.IsNotFound(rsErr) {
		return errors.Wrap(rsErr, "failed to get all replsets")
	}

	if !cr.Spec.Sharding.Enabled {
		// means we have already had sharded cluster and try to disable sharding
		if cfgErr == nil && len(rs.Items) > 1 {
			return errors.Errorf("failed to disable sharding with %d active replsets", len(rs.Items))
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
		sf, err := r.getRsStatefulset(ctx, cr, rs.Name)
		if err != nil && !k8serrors.IsNotFound(err) {
			return false, errors.Wrap(err, "get rs statefulset")
		}

		if k8serrors.IsNotFound(err) {
			continue
		}

		// downscale 1 pod on each reconciliation
		if *sf.Spec.Replicas-rs.Size > 1 {
			rs.Size = *sf.Spec.Replicas - 1
			isDownscale = true
		}
	}

	return isDownscale, nil
}

type statefulSetWithReplicaNameAndPort struct {
	sts    appsv1.StatefulSet
	rsName string
	// replSetName is the replica set name MongoDB uses. It differs from rsName
	// when the replset configuration sets replication.replSetName.
	replSetName string
	rsPort      int32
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
		if component == "mongos" || sts.Name == cr.Name+"-"+api.ConfigReplSetName {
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
		removed = append(removed, statefulSetWithReplicaNameAndPort{
			sts:         sts,
			rsName:      rsName,
			replSetName: replSetNameFromSTS(&sts, rsName),
			rsPort:      port,
		})
	}

	// Sorting in reverse order to ensure that we first delete non-voting/arbiter before the main RS sts.
	sort.Slice(removed, func(i, j int) bool {
		return removed[i].sts.Name > removed[j].sts.Name
	})

	return removed, nil
}

// deleteRemovedReplsetSTS deletes the StatefulSet of a replset that is no longer
// in the CR, after checking that the replset holds no user data and removing it
// from the cluster shards.
func (r *ReconcilePerconaServerMongoDB) deleteRemovedReplsetSTS(ctx context.Context, cr *api.PerconaServerMongoDB, rr statefulSetWithReplicaNameAndPort) error {
	log := logf.FromContext(ctx)
	log.Info("Deleting STS component from replset", "sts", rr.sts.Name, "replset", rr.rsName, "replSetName", rr.replSetName, "port", rr.rsPort)

	if err := r.checkIfUserDataExistInRS(ctx, cr, rr); err != nil {
		return errors.Wrapf(err, "check remove possibility for rs %s", rr.rsName)
	}

	if rr.sts.Labels[naming.LabelKubernetesComponent] == "mongod" {
		// addShard registers the shard under the MongoDB replica set name.
		if err := r.removeRSFromShard(ctx, cr, rr.replSetName); err != nil {
			return errors.Wrapf(err, "remove shard %s", rr.replSetName)
		}
	}

	if err := r.client.Delete(ctx, &rr.sts); err != nil {
		return errors.Wrapf(err, "delete statefulset %s", rr.sts.Name)
	}

	return nil
}

// replSetNameFromSTS returns the MongoDB replica set name of a StatefulSet, or
// fallback if the StatefulSet does not set it. The CR no longer holds the
// configuration of a removed replset, so the StatefulSet is the only place where
// a custom replication.replSetName is still known.
func replSetNameFromSTS(sts *appsv1.StatefulSet, fallback string) string {
	if name, ok := psmdb.ReplSetNameFromStatefulSet(sts); ok {
		return name
	}
	return fallback
}

func getComponentPortFromSTS(sts appsv1.StatefulSet, componentName string) (int32, error) {
	for _, container := range sts.Spec.Template.Spec.Containers {
		if container.Name == componentName {
			if len(container.Ports) > 0 {
				return container.Ports[0].ContainerPort, nil
			}
			return 0, fmt.Errorf("no ports found for container %s", componentName)
		}
	}

	// With this check we are catching cases like arbiter and non-voting
	// where the container name is different from the component name. For now,
	// we don't modify the ports of these components.
	if componentName != "mongod" {
		return api.DefaultMongoPort, nil
	}

	return 0, fmt.Errorf("container not found: %s", componentName)
}

// checkIfUserDataExistInRS verifies if a MongoDB replica set with particular name can be safely removed. It checks
// whether any user (non-system) databases exist, if they do, that would indicate that the replica set cannot be safely deleted.
func (r *ReconcilePerconaServerMongoDB) checkIfUserDataExistInRS(ctx context.Context, cr *api.PerconaServerMongoDB, rr statefulSetWithReplicaNameAndPort) error {
	log := logf.FromContext(ctx)

	systemDBs := map[string]struct{}{
		"local":  {},
		"admin":  {},
		"config": {},
	}

	rs := &api.ReplsetSpec{Name: rr.rsName}
	// Setting the port using the mongo configuration because currently we are not
	// exposing the port on the rs spec as an option.
	err := rs.Configuration.SetPort(rr.rsPort)
	if err != nil {
		return errors.Wrap(err, "failed to set port")
	}
	// The mongo client takes a custom replica set name from the configuration.
	if rr.replSetName != rr.rsName {
		if err := rs.Configuration.SetReplSetName(rr.replSetName); err != nil {
			return errors.Wrap(err, "set replset name")
		}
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
		return errors.Wrapf(err, "list databases for rs %s", rr.rsName)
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

func (r *ReconcilePerconaServerMongoDB) deleteOrphanPVCs(ctx context.Context, cr *api.PerconaServerMongoDB) error {
	for _, f := range cr.GetFinalizers() {
		switch f {
		case "delete-psmdb-pvc":
			logf.FromContext(ctx).Info("The value delete-psmdb-pvc is deprecated and will be deleted in 1.20.0. Use percona.com/delete-psmdb-pvc instead")
			fallthrough
		case naming.FinalizerDeletePVC:
			// remove orphan pvc
			mongodPVCs, err := r.getMongodPVCs(ctx, cr)
			if err != nil {
				return err
			}
			mongodPods, err := r.getMongodPods(ctx, cr)
			if err != nil {
				return err
			}
			mongodPodsMap := make(map[string]bool)
			for _, pod := range mongodPods.Items {
				mongodPodsMap[pod.Name] = true
			}
			for _, pvc := range mongodPVCs.Items {
				for _, claimName := range []string{psmdbconfig.MongodDataVolClaimName, psmdbconfig.MongodLogVolClaimName, psmdbconfig.MongodJournalVolClaimName} {
					after, ok := strings.CutPrefix(pvc.Name, claimName+"-")
					if !ok {
						continue
					}

					podName := after
					if _, ok := mongodPodsMap[podName]; !ok {
						// remove the orphan pvc
						logf.FromContext(ctx).Info("remove orphan pvc", "pvc", pvc.Name)
						err := r.client.Delete(ctx, &pvc)
						if err != nil {
							return errors.Wrapf(err, "failed to delete PVC %s", pvc.Name)
						}
					}
					break
				}
			}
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
		if err := reconcileConfigMap(rs, naming.MongodCustomConfigName(cr, rs), string(rs.Configuration)); err != nil {
			return errors.Wrap(err, "failed to reconcile config map")
		}
		component := naming.ComponentMongod
		if rs.ClusterRole == api.ClusterRoleConfigSvr {
			component = api.ConfigReplSetName
		}
		if err := reconcileHookscript(rs, component, rs.HookScript); err != nil {
			return errors.Wrap(err, "failed to reconcile hookscript")
		}

		if rs.NonVoting.Enabled {
			if err := reconcileConfigMap(rs, naming.NonVotingConfigMapName(cr, rs), string(rs.NonVoting.Configuration)); err != nil {
				return errors.Wrap(err, "failed to reconcile config map")
			}
			if err := reconcileHookscript(rs, naming.ComponentNonVoting, rs.NonVoting.HookScript); err != nil {
				return errors.Wrap(err, "failed to reconcile hookscript")
			}
		}

		if rs.Hidden.Enabled {
			if err := reconcileConfigMap(rs, naming.HiddenConfigMapName(cr, rs), string(rs.Hidden.Configuration)); err != nil {
				return errors.Wrap(err, "failed to reconcile config map")
			}
			if err := reconcileHookscript(rs, naming.ComponentHidden, rs.Hidden.HookScript); err != nil {
				return errors.Wrap(err, "failed to reconcile hookscript")
			}
		}

		if rs.Arbiter.Enabled {
			if err := reconcileHookscript(rs, naming.ComponentArbiter, rs.Arbiter.HookScript); err != nil {
				return errors.Wrap(err, "failed to reconcile hookscript")
			}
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

	// autoscaling grows the request in the spec, which the resize below applies
	pvcSpec, err = r.reconcileStorageAutoscaling(ctx, cr, msSts, psmdbconfig.MongosLogVolClaimName, pvcSpec, ls)
	if err != nil {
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
	if int(cr.Spec.Sharding.ConfigsvrReplSet.Size) > len(cfgPods.Items) {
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

	err = r.reconcilePDB(ctx, cr, cr.Spec.Sharding.Mongos.PodDisruptionBudget, templateSpec.Labels, cr.Namespace, sts)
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

func (r *ReconcilePerconaServerMongoDB) reconcilePDB(ctx context.Context, cr *api.PerconaServerMongoDB, spec *api.PodDisruptionBudgetSpec, labels map[string]string, namespace string, owner client.Object) error {
	if spec == nil {
		return nil
	}

	metaAccessor, ok := owner.(metav1.ObjectMetaAccessor)
	if !ok {
		return errors.New("can't convert object to ObjectMetaAccessor")
	}

	ownerMeta := metaAccessor.GetObjectMeta()

	if ownerMeta.GetUID() == "" {
		err := r.client.Get(ctx, types.NamespacedName{
			Name:      ownerMeta.GetName(),
			Namespace: ownerMeta.GetNamespace(),
		}, owner)
		if err != nil {
			return errors.Wrap(err, "failed to get owner uid for pdb")
		}
	}

	pdb := psmdb.PodDisruptionBudget(spec, labels, namespace)
	if cr.CompareVersion("1.17.0") < 0 {
		pdb.Labels = nil
	}
	err := setControllerReference(owner, pdb, r.scheme)
	if err != nil {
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

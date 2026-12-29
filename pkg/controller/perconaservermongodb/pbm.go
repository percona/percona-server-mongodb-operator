package perconaservermongodb

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/auth"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-backup-mongodb/pbm/config"
	pbmVersion "github.com/percona/percona-backup-mongodb/pbm/version"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/k8s"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/backup"
	"github.com/percona/percona-server-mongodb-operator/pkg/psmdb/membergroup"
)

func (r *ReconcilePerconaServerMongoDB) reconcilePBM(
	ctx context.Context,
	cr *psmdbv1.PerconaServerMongoDB,
	currentState psmdbv1.AppState,
) error {
	log := logf.FromContext(ctx).WithName("PBM")
	ctx = logf.IntoContext(ctx, log)

	if err := r.reconcileBackupVersion(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile backup version")
	}

	// clusterStatus is what reconcileCluster found by connecting to mongod in this reconcile.
	// cr.Status.State is ready only once PBM is configured, so it can't gate this, and
	// cr.Status.Replsets[].Status only counts ready pods, which can be ready with no primary.
	if currentState != psmdbv1.AppStateReady {
		log.V(1).Info("waiting for cluster to be ready", "status", currentState)
		return nil
	}

	if cr.CompareVersion("1.20.0") >= 0 {
		if err := r.reconcilePBMConfig(ctx, cr); err != nil {
			return errors.Wrap(err, "reconcile configuration")
		}
	}

	if err := r.reconcilePiTRConfig(ctx, cr); err != nil {
		return errors.Wrap(err, "update PiTR config")
	}

	if err := r.resyncPBMIfNeeded(ctx, cr); err != nil {
		return errors.Wrap(err, "resync PBM if needed")
	}

	return nil
}

func isPBMUnreachable(err error) bool {
	// The driver wraps authentication failures in a ConnectionError too.
	if errors.As(err, new(*auth.Error)) {
		return false
	}

	return errors.Is(err, backup.ErrNoReplsetAddrs) ||
		mongo.IsTimeout(err) ||
		mongo.IsNetworkError(err) ||
		errors.As(err, &topology.ConnectionError{})
}

func (r *ReconcilePerconaServerMongoDB) reconcilePBMConfig(ctx context.Context, cr *psmdbv1.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	if !cr.Spec.Backup.Enabled ||
		cr.Status.BackupVersion == "" ||
		cr.Spec.Pause {
		return nil
	}

	// Restore will resync the storage. We shouldn't change config during the restore
	isRestoring, err := r.isRestoreRunning(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "checking if restore running on pbm update")
	}

	if isRestoring {
		return nil
	}

	mainStgName, mainStg, err := cr.Spec.Backup.MainStorage()
	if err != nil {
		// no storage found
		return nil
	}

	for rs, status := range cr.Status.Replsets {
		if !status.Initialized {
			log.V(1).Info("waiting for replset to be initialized", "replset", rs)
			return nil
		}

		if rs == psmdbv1.ConfigReplSetName {
			continue
		}

		if cr.Spec.Sharding.Enabled && (status.AddedAsShard == nil || !*status.AddedAsShard) {
			log.V(1).Info("waiting for replset to be added as shard", "replset", rs)
			return nil
		}
	}

	main, err := backup.GetPBMConfig(ctx, r.client, cr, mainStg)
	if err != nil {
		return errors.Wrap(err, "get config")
	}

	// PITR config will be handled by reconcilePiTRConfig function
	main.PITR = nil

	var external []config.Config
	for name, stg := range cr.Spec.Backup.Storages {
		if name == mainStgName {
			continue
		}

		profile, err := backup.GetPBMProfile(ctx, r.client, cr, name, stg)
		if err != nil {
			return errors.Wrap(err, "get profile")
		}

		external = append(external, profile)
	}

	c := append([]config.Config{main}, external...)
	slices.SortFunc(c, func(a config.Config, b config.Config) int {
		if a.IsProfile && !b.IsProfile {
			return 1
		}

		if !a.IsProfile && b.IsProfile {
			return -1
		}

		return strings.Compare(a.Name, b.Name)
	})

	hash, err := hashPBMConfiguration(c, cr)
	if err != nil {
		return errors.Wrap(err, "hash config")
	}

	pbm, err := backup.NewPBM(ctx, r.client, cr)
	if err != nil {
		if isPBMUnreachable(err) {
			log.V(1).Info("mongod is not reachable yet, skipping PBM configuration", "error", err.Error())
			return nil
		}
		return errors.Wrap(err, "new PBM connection")
	}
	defer func() {
		if err := pbm.Close(ctx); err != nil {
			log.Error(err, "failed to close PBM connection")
		}
	}()

	currentCfg, err := pbm.GetConfig(ctx)
	if err != nil && !backup.IsErrNoDocuments(err) {
		return errors.Wrap(err, "get current config")
	}
	if currentCfg == nil {
		currentCfg = new(config.Config)
	}

	// Hashes can be equal even if the actual PBM configuration differs from the one that was hashed
	// For example, a restore can modify the PBM config
	// We should use `isResyncNeeded` to compare the current configuration with the one we need
	if cr.Status.BackupConfigHash == hash && !isResyncNeeded(currentCfg, &main) {
		return nil
	}

	err = r.updateCondition(ctx, cr, psmdbv1.ClusterCondition{
		Type:   psmdbv1.ConditionTypePBMReady,
		Reason: "PBMConfigurationIsChanged",
		Status: psmdbv1.ConditionFalse,
	})
	if err != nil {
		return errors.Wrapf(err, "update %s condition", psmdbv1.ConditionTypePBMReady)
	}

	log.Info("configuration changed or resync is needed", "oldHash", cr.Status.BackupConfigHash, "newHash", hash)

	if err := pbm.GetNSetConfig(ctx, r.client, cr); err != nil {
		return errors.Wrap(err, "set config")
	}

	if isResyncNeeded(currentCfg, &main) {
		if err := pbm.ResyncMainStorageAndWait(ctx); err != nil {
			return errors.Wrap(err, "resync")
		}
	}

	cr.Status.BackupConfigHash = hash

	err = r.updateCondition(ctx, cr, psmdbv1.ClusterCondition{
		Type:   psmdbv1.ConditionTypePBMReady,
		Reason: "PBMConfigurationIsUpToDate",
		Status: psmdbv1.ConditionTrue,
	})
	if err != nil {
		return errors.Wrapf(err, "update %s condition", psmdbv1.ConditionTypePBMReady)
	}

	return nil
}

func hashPBMConfiguration(c []config.Config, cr *psmdbv1.PerconaServerMongoDB) (string, error) {
	// storage.MaskedString masks credentials in JSON and YAML but not in BSON,
	// so BSON is the only marshaller that lets credential rotation change the hash.
	if cr.CompareVersion("1.23.0") >= 0 {
		v, err := canonicalConfigBSON(c)
		if err != nil {
			return "", err
		}
		return sha256Hash(v), nil
	}
	// 1.22.0 used yaml, earlier versions used json. Both mask credentials in
	// storage.MaskedString fields, so credential rotation is not detected
	// through the hash on those versions.
	if cr.CompareVersion("1.22.0") >= 0 {
		v, err := yaml.Marshal(c)
		if err != nil {
			return "", err
		}
		return sha256Hash(v), nil
	}
	v, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return sha256Hash(v), nil
}

func canonicalConfigBSON(c []config.Config) ([]byte, error) {
	// bson.Marshal requires a top-level document since it can't marshal a bare slice, that's why configs was used.
	raw, err := bson.Marshal(struct {
		Configs []config.Config `bson:"configs"`
	}{Configs: c})
	if err != nil {
		return nil, err
	}
	var d bson.D
	if err := bson.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	sortBSONKeys(d)
	return bson.Marshal(d)
}

// sortBSONKeys recursively sorts keys in every bson.D reachable from v.
func sortBSONKeys(v any) {
	switch x := v.(type) {
	case bson.D:
		sort.Slice(x, func(i, j int) bool { return x[i].Key < x[j].Key })
		for i := range x {
			sortBSONKeys(x[i].Value)
		}
	case bson.A:
		for i := range x {
			sortBSONKeys(x[i])
		}
	}
}

func isResyncNeeded(currentCfg *config.Config, newCfg *config.Config) bool {
	return !currentCfg.Storage.IsSameStorage(&newCfg.Storage)
}

func (r *ReconcilePerconaServerMongoDB) reconcilePiTRStorageLegacy(
	ctx context.Context,
	pbm backup.PBM,
	cr *psmdbv1.PerconaServerMongoDB,
) error {
	log := logf.FromContext(ctx)

	if len(cr.Spec.Backup.Storages) != 1 {
		log.Info("Expected exactly one storage for PiTR in legacy version", "configured", len(cr.Spec.Backup.Storages))
		return nil
	}

	// if PiTR is enabled user can configure only one storage
	var stg psmdbv1.BackupStorageSpec
	for name, s := range cr.Spec.Backup.Storages {
		stg = s
		log.Info("Configuring PBM with storage", "storage", name)
		break
	}

	var secretName string
	switch stg.Type {
	case psmdbv1.BackupStorageS3:
		secretName = stg.S3.CredentialsSecret
	case psmdbv1.BackupStorageAzure:
		secretName = stg.Azure.CredentialsSecret
	case psmdbv1.BackupStorageOSS:
		secretName = stg.OSS.CredentialsSecret
	}

	if secretName != "" {
		exists, err := secretExists(ctx, r.client, types.NamespacedName{Name: secretName, Namespace: cr.Namespace})
		if err != nil {
			return errors.Wrap(err, "check storage credentials secret")
		}

		if !exists {
			log.Error(nil, "Storage credentials secret does not exist", "secret", secretName)
			return nil
		}
	}

	err := pbm.GetNSetConfigLegacy(ctx, r.client, cr, stg)
	if err != nil {
		return errors.Wrap(err, "set PBM config")
	}

	log.Info("Configured PBM storage")

	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcilePiTRConfig(ctx context.Context, cr *psmdbv1.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	if !cr.Spec.Backup.Enabled {
		return nil
	}

	if cr.PBMResyncNeeded() || cr.PBMResyncInProgress() {
		return nil
	}

	// pitr is disabled right before restore so it must not be re-enabled during restore
	isRestoring, err := r.isRestoreRunning(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "checking if restore running on pbm update")
	}

	if isRestoring || cr.Status.State != psmdbv1.AppStateReady {
		return nil
	}

	var stgName string
	for name := range cr.Spec.Backup.Storages {
		stgName = name
		break
	}
	if cr.CompareVersion("1.20.0") >= 0 {
		stgName, _, err = cr.Spec.Backup.MainStorage()
		if err != nil {
			// no storage found
			return nil
		}
	}

	if cr.Spec.Backup.PITR.Enabled && !cr.Spec.Backup.PITR.OplogOnly {
		hasFullBackup, err := r.hasFullBackup(ctx, cr, stgName)
		if err != nil {
			return errors.Wrap(err, "check full backup")
		}

		if !hasFullBackup {
			log.Info(
				fmt.Sprintf("Point-in-time recovery will work only with full backup in main storage (%s).", stgName) +
					" Please create one manually or wait for scheduled backup to be created (if configured).",
			)
			return nil
		}
	}

	pbm, err := backup.NewPBM(ctx, r.client, cr)
	if err != nil {
		return errors.Wrap(err, "create pbm object")
	}
	defer func() {
		if err := pbm.Close(ctx); err != nil {
			log.Error(err, "failed to close PBM connection")
		}
	}()

	if err := enablePiTRIfNeeded(ctx, pbm, cr); err != nil {
		if backup.IsErrNoDocuments(err) {
			if cr.CompareVersion("1.20.0") < 0 {
				if err := r.reconcilePiTRStorageLegacy(ctx, pbm, cr); err != nil {
					return errors.Wrap(err, "reconcile pitr storage")
				}
			}
			return nil
		}

		return errors.Wrap(err, "enable pitr if needed")
	}

	if !cr.Spec.Backup.PITR.Enabled {
		return nil
	}

	if err := updateOplogOnlyIfNeed(ctx, pbm, cr); err != nil {
		return errors.Wrap(err, "update oplog only if needed")
	}

	if err := updateOplogSpanMinIfNeeded(ctx, pbm, cr); err != nil {
		return errors.Wrap(err, "update oplog span min if needed")
	}

	if err := updateCompressionIfNeeded(ctx, pbm, cr); err != nil {
		return errors.Wrap(err, "update compression if needed")
	}

	if err := updateLatestRestorableTime(ctx, r.client, pbm, cr); err != nil {
		return errors.Wrap(err, "update latest restorable time")
	}

	return nil
}

func enablePiTRIfNeeded(ctx context.Context, pbm backup.PBM, cr *psmdbv1.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	val, err := pbm.GetConfigVar(ctx, "pitr.enabled")
	if err != nil {
		return errors.Wrap(err, "get pitr.enabled")
	}

	enabled, ok := val.(bool)
	if !ok {
		return errors.Errorf("unexpected value of pitr.enabled: %T", val)
	}

	if enabled == cr.Spec.Backup.PITR.Enabled {
		return nil
	}

	valBool := strconv.FormatBool(cr.Spec.Backup.PITR.Enabled)

	log.Info("Setting pitr.enabled", "enabled", valBool)

	if err := pbm.SetConfigVar(ctx, "pitr.enabled", valBool); err != nil {
		return errors.Wrap(err, "update pitr.enabled")
	}

	return nil
}

func updateOplogOnlyIfNeed(ctx context.Context, pbm backup.PBM, cr *psmdbv1.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	val, err := pbm.GetConfigVar(ctx, "pitr.oplogOnly")
	if err != nil {
		if errors.Is(err, bsoncore.ErrElementNotFound) {
			val = false
		} else {
			return errors.Wrap(err, "get pitr.oplogOnly")
		}
	}

	oplogOnly, ok := val.(bool)
	if !ok {
		return errors.Errorf("unexpected value of pitr.oplogOnly: %T", val)
	}

	if oplogOnly == cr.Spec.Backup.PITR.OplogOnly {
		return nil
	}

	enabled := strconv.FormatBool(cr.Spec.Backup.PITR.OplogOnly)

	log.Info("Setting pitr.oplogOnly", "value", enabled)

	if err := pbm.SetConfigVar(ctx, "pitr.oplogOnly", enabled); err != nil {
		return errors.Wrap(err, "update pitr.oplogOnly")
	}

	return nil
}

func updateOplogSpanMinIfNeeded(ctx context.Context, pbm backup.PBM, cr *psmdbv1.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	val, err := pbm.GetConfigVar(ctx, "pitr.oplogSpanMin")
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil
		}
		// PBM-1387
		// PBM has a bug to return config fields if they use default value
		if errors.Is(err, bsoncore.ErrElementNotFound) {
			val = 0.0
		} else {
			return errors.Wrap(err, "get pitr.oplogSpanMin")
		}
	}

	oplogSpanMin, ok := val.(float64)
	if !ok {
		return errors.Errorf("unexpected value of pitr.oplogSpanMin: %T", val)
	}

	if oplogSpanMin == cr.Spec.Backup.PITR.OplogSpanMin.Float64() {
		return nil
	}

	valStr := cr.Spec.Backup.PITR.OplogSpanMin.String()

	log.Info("Setting pitr.oplogSpanMin", "value", valStr)

	if err := pbm.SetConfigVar(ctx, "pitr.oplogSpanMin", valStr); err != nil {
		return errors.Wrap(err, "update pitr.oplogSpanMin")
	}

	return nil
}

func updateCompressionIfNeeded(ctx context.Context, pbm backup.PBM, cr *psmdbv1.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	val, err := pbm.GetConfigVar(ctx, "pitr.compression")
	compression := ""
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil
		} else if !errors.Is(err, bsoncore.ErrElementNotFound) {
			return errors.Wrap(err, "get pitr.compression")
		}
	} else {
		var ok bool
		compression, ok = val.(string)
		if !ok {
			return errors.Errorf("unexpected value of pitr.compression: %T", val)
		}
	}

	if compression != string(cr.Spec.Backup.PITR.CompressionType) {
		if string(cr.Spec.Backup.PITR.CompressionType) == "" {
			cfg, err := pbm.GetConfig(ctx)
			if err != nil {
				return errors.Wrap(err, "get pbm config")
			}

			cfg.PITR.Compression = ""
			log.Info("Delete pitr.compression")
			if err := pbm.SetConfig(ctx, cfg); err != nil {
				return errors.Wrap(err, "delete pitr.compression")
			}
		} else {
			val := string(cr.Spec.Backup.PITR.CompressionType)
			err := pbm.SetConfigVar(ctx, "pitr.compression", val)
			log.Info("Setting pitr.compression", "value", val)
			if err != nil {
				return errors.Wrap(err, "update pitr.compression")
			}
		}

		// PBM needs to disabling and enabling PITR to change compression type
		if err := pbm.SetConfigVar(ctx, "pitr.enabled", "false"); err != nil {
			return errors.Wrap(err, "disable pitr")
		}
		if err := pbm.SetConfigVar(ctx, "pitr.enabled", "true"); err != nil {
			return errors.Wrap(err, "enable pitr")
		}
	}

	val, err = pbm.GetConfigVar(ctx, "pitr.compressionLevel")
	var compressionLevel *int = nil
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil
		} else if !errors.Is(err, bsoncore.ErrElementNotFound) {
			return errors.Wrap(err, "get pitr.compressionLevel")
		}
	} else {
		var iVal int
		switch v := val.(type) {
		case int64:
			iVal = int(v)
		case int32:
			iVal = int(v)
		default:
			return errors.Errorf("unexpected value of pitr.compressionLevel: %T", val)
		}
		compressionLevel = &iVal
	}

	if !reflect.DeepEqual(compressionLevel, cr.Spec.Backup.PITR.CompressionLevel) {
		if cr.Spec.Backup.PITR.CompressionLevel == nil {
			cfg, err := pbm.GetConfig(ctx)
			if err != nil {
				return errors.Wrap(err, "get pbm config")
			}

			cfg.PITR.CompressionLevel = nil
			if err := pbm.SetConfig(ctx, cfg); err != nil {
				return errors.Wrap(err, "delete pitr.compressionLevel")
			}
		} else {
			val := strconv.FormatInt(int64(*cr.Spec.Backup.PITR.CompressionLevel), 10)
			log.Info("Setting pitr.compressionLevel", "value", val)
			err := pbm.SetConfigVar(ctx, "pitr.compressionLevel", val)
			if err != nil {
				return errors.Wrap(err, "update pitr.compressionLevel")
			}
		}

		// PBM needs to disabling and enabling PITR to change compression level
		if err := pbm.SetConfigVar(ctx, "pitr.enabled", "false"); err != nil {
			return errors.Wrap(err, "disable pitr")
		}
		if err := pbm.SetConfigVar(ctx, "pitr.enabled", "true"); err != nil {
			return errors.Wrap(err, "enable pitr")
		}
	}

	return nil
}

func (r *ReconcilePerconaServerMongoDB) resyncPBMIfNeeded(ctx context.Context, cr *psmdbv1.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	if cr.Status.State != psmdbv1.AppStateReady || !cr.Spec.Backup.Enabled || !cr.PBMResyncNeeded() {
		return nil
	}

	l := r.lockers.LoadOrCreate(cr.NamespacedName().String())
	if !l.resyncMutex.TryLock() {
		return nil
	}

	log.Info("resync is needed for all storages")

	orig := cr.DeepCopy()
	if cr.Annotations == nil {
		cr.Annotations = make(map[string]string)
	}
	cr.Annotations[psmdbv1.AnnotationResyncInProgress] = "true"
	delete(cr.Annotations, psmdbv1.AnnotationResyncPBM)
	if err := r.patchCR(ctx, cr, orig); err != nil {
		cr.Annotations = orig.Annotations
		l.resyncMutex.Unlock()
		return errors.Wrap(err, "patch resync annotations")
	}

	// running in separate goroutine to not block reconciliation
	// until all resync operations finished
	go func() {
		defer l.resyncMutex.Unlock()

		pbm, err := backup.NewPBM(ctx, r.client, cr)
		if err != nil {
			log.Error(err, "failed to open PBM connection")
			return
		}
		defer func() {
			if err := pbm.Close(ctx); err != nil {
				log.Error(err, "failed to close PBM connection")
			}
		}()

		log.Info("starting resync for main storage")

		if err := pbm.ResyncMainStorageAndWait(ctx); err != nil {
			log.Error(err, "failed to resync main storage")
			return
		}

		if len(cr.Spec.Backup.Storages) > 1 {
			log.Info("starting resync for all profiles")

			if err := pbm.ResyncProfileAndWait(ctx, "all"); err != nil {
				log.Error(err, "failed to resync profiles")
				return
			}
		}

		err = k8s.DeannotateObject(ctx, r.client, cr, psmdbv1.AnnotationResyncInProgress)
		if err != nil {
			log.Error(err, "failed to delete annotation")
			return
		}
	}()

	return nil
}

func (r *ReconcilePerconaServerMongoDB) reconcileBackupVersion(ctx context.Context, cr *psmdbv1.PerconaServerMongoDB) error {
	log := logf.FromContext(ctx)

	if !cr.Spec.Backup.Enabled {
		return nil
	}

	if cr.Status.BackupVersion != "" && cr.Status.BackupImage == cr.Spec.Backup.Image {
		return nil
	}

	if cr.Status.Ready < 1 {
		return nil
	}

	if len(cr.Spec.Replsets) < 1 {
		return errors.New("no replsets found")
	}

	pod, err := r.pbmDiscoveryPod(ctx, cr)
	if err != nil {
		if errors.Is(err, errNoEligibleMemberPod) {
			// Usual while pods start or roll: try again on a later reconcile.
			log.V(1).Info("no pod available to read the pbm-agent version")
			return nil
		}
		return errors.Wrap(err, "find a pod to read the pbm-agent version")
	}

	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd := []string{"pbm-agent", "version", "--short"}

	err = r.clientcmd.Exec(ctx, pod, naming.ContainerBackupAgent, cmd, nil, stdout, stderr, false)
	if err != nil {
		return errors.Wrap(err, "get pbm-agent version")
	}

	// PBM v2.9.0 and above prints version to stderr, below prints it to stdout
	stdoutStr := strings.TrimSpace(stdout.String())
	stderrStr := strings.TrimSpace(stderr.String())
	if stdoutStr != "" && stderrStr != "" {
		log.V(1).Info("pbm-agent version found in both stdout and stderr; using stdout",
			"stdout", stdoutStr, "stderr", stderrStr)
		cr.Status.BackupVersion = stdoutStr
	} else if stdoutStr != "" {
		cr.Status.BackupVersion = stdoutStr
	} else if stderrStr != "" {
		cr.Status.BackupVersion = stderrStr
	} else {
		return errors.New("pbm-agent version not found in stdout or stderr")
	}

	cr.Status.BackupImage = cr.Spec.Backup.Image

	log.Info("pbm-agent version",
		"pod", pod.Name,
		"image", cr.Status.BackupImage,
		"version", cr.Status.BackupVersion)

	pbmInfo := pbmVersion.Current()

	compare, err := cr.ComparePBMAgentVersion(pbmInfo.Version)
	if err != nil {
		return errors.Wrap(err, "compare pbm-agent version with go module")
	}

	if compare != 0 {
		log.Info("pbm-agent version is different than the go module, this might create problems",
			"pbmAgentVersion", cr.Status.BackupVersion,
			"goModuleVersion", pbmInfo.Version)
	}

	return nil
}

// pbmDiscoveryPod returns a pod to read the pbm-agent version from: ready,
// not terminating, running a backup agent, and already on its StatefulSet's
// update revision with the current backup image. Pods still waiting for a
// rollout are skipped, so the version follows the first updated pod rather
// than the order pods are restarted in. It tries the config server first, then
// every replset and every data-bearing group. When no pod qualifies the error
// wraps errNoEligibleMemberPod.
func (r *ReconcilePerconaServerMongoDB) pbmDiscoveryPod(ctx context.Context, cr *psmdbv1.PerconaServerMongoDB) (*corev1.Pod, error) {
	repls := cr.Spec.Replsets
	if cr.Spec.Sharding.Enabled && cr.Spec.Sharding.ConfigsvrReplSet != nil {
		repls = append([]*psmdbv1.ReplsetSpec{cr.Spec.Sharding.ConfigsvrReplSet}, repls...)
	}

	for _, rs := range repls {
		set, err := membergroup.Resolve(cr, rs)
		if err != nil {
			return nil, errors.Wrapf(err, "resolve member groups for replset %s", rs.Name)
		}

		revisions := make(map[string]string, set.Len())
		for _, group := range set.DataBearing() {
			sts, err := r.getGroupStatefulset(ctx, cr, group)
			if k8serrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, errors.Wrapf(err, "get statefulset %s", group.STSName)
			}
			revisions[group.STSName] = sts.Status.UpdateRevision
		}

		pod, _, err := r.getEligibleMemberPod(ctx, cr, rs, set.All(),
			func(group membergroup.Group, pod *corev1.Pod) bool {
				revision, ok := revisions[group.STSName]
				return ok &&
					group.DataBearing() &&
					backup.EligibleForBackup(group, cr) == nil &&
					k8s.IsPodReady(*pod) &&
					k8s.IsContainerAndPodRunning(*pod, group.ContainerName) &&
					k8s.IsContainerAndPodRunning(*pod, naming.ContainerBackupAgent) &&
					isPodUpToDate(pod, revision, cr.Spec.Backup.Image)
			})
		if err == nil {
			return pod, nil
		}
		if !errors.Is(err, errNoEligibleMemberPod) {
			return nil, err
		}
	}

	return nil, errors.Wrap(errNoEligibleMemberPod, "no up-to-date pod with a running backup agent")
}

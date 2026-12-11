package mongo

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/auth"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"
	"k8s.io/apimachinery/pkg/util/wait"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

var log = logf.Log.WithName("mongo")

type Config struct {
	Hosts       []string
	ReplSetName string
	Username    string
	Password    string
	AuthSource  string
	TLSConf     *tls.Config
	Direct      bool
	Timeout     time.Duration
	AppName     string
}

// DialConfig is the Config used by a single Dial call, with the settings that
// only matter while dialing.
type DialConfig struct {
	Config

	// Backoff makes Dial retry on transient errors, optional
	Backoff *wait.Backoff
}

type ConfigOption func(*DialConfig)

func WithAppName(name string) ConfigOption {
	return func(conf *DialConfig) {
		conf.AppName = name
	}
}

func WithBackoff(backoff *wait.Backoff) ConfigOption {
	return func(conf *DialConfig) {
		conf.Backoff = backoff
	}
}

// WithoutRetry makes Dial give up on the first error
func WithoutRetry() ConfigOption {
	return func(conf *DialConfig) {
		conf.Backoff = nil
	}
}

// DefaultBackoff is the retry policy for callers which expect the connection
// to succeed. Every attempt is additionally bounded by the connect timeout, so
// Dial gives up after ~80s at worst.
func DefaultBackoff() *wait.Backoff {
	return &wait.Backoff{
		Steps:    5,
		Duration: 2 * time.Second,
		Factor:   2.0,
		Jitter:   0.1,
	}
}

func (conf *Config) URI() string {
	return conf.uri(connstring.SchemeMongoDB, "")
}

func (conf *Config) SRVURI(hostname string) string {
	return conf.uri(connstring.SchemeMongoDBSRV, hostname)
}

func (conf *Config) uri(scheme, hostname string) string {
	if len(conf.Hosts) == 0 {
		return ""
	}
	u := url.URL{
		Scheme: scheme,
		Host:   strings.Join(conf.Hosts, ","),
	}
	if hostname != "" {
		u.Host = hostname
	}

	if conf.Username != "" || conf.Password != "" {
		u.User = url.UserPassword(conf.Username, conf.Password)
	}

	q := url.Values{}
	if conf.ReplSetName != "" {
		q.Set("replicaSet", conf.ReplSetName)
	}
	if conf.AuthSource != "" {
		q.Set("authSource", conf.AuthSource)
	}
	if scheme != connstring.SchemeMongoDBSRV && conf.TLSConf != nil {
		q.Set("tls", "true")
	}
	if conf.Direct {
		q.Set("directConnection", "true")
	}
	u.RawQuery = q.Encode()
	if u.RawQuery != "" {
		u.Path = "/"
	}

	return u.String()
}

func (conf *Config) Options() *options.ClientOptions {
	timeout := 10 * time.Second
	if conf.Timeout != 0 {
		timeout = conf.Timeout
	}

	journal := true
	wc := writeconcern.Majority()
	wc.Journal = &journal
	opts := options.Client().
		SetHosts(conf.Hosts).
		SetWriteConcern(wc).
		SetReadPreference(readpref.Primary()).
		SetTLSConfig(conf.TLSConf).
		SetDirect(conf.Direct).
		SetConnectTimeout(timeout).
		SetServerSelectionTimeout(timeout)

	if conf.ReplSetName != "" {
		opts.SetReplicaSet(conf.ReplSetName)
	}
	if conf.AppName != "" {
		opts.SetAppName(conf.AppName)
	}
	if conf.Username != "" || conf.Password != "" {
		opts.SetAuth(options.Credential{
			Password:   conf.Password,
			Username:   conf.Username,
			AuthSource: conf.AuthSource,
		})
	}
	return opts
}

type Client interface {
	Disconnect(ctx context.Context) error
	Database(name string, opts ...options.Lister[options.DatabaseOptions]) ClientDatabase
	Ping(ctx context.Context, rp *readpref.ReadPref) error

	SetDefaultRWConcern(ctx context.Context, readConcern, writeConcernW string, writeConcernWTimeout int) error
	ReadConfig(ctx context.Context) (RSConfig, error)
	CreateRole(ctx context.Context, db string, role Role) error
	UpdateRole(ctx context.Context, db string, role Role) error
	GetRole(ctx context.Context, db, role string) (*Role, error)
	CreateUser(ctx context.Context, db, user, pwd string, roles ...Role) error
	AddShard(ctx context.Context, rsName, host string) error
	WriteConfig(ctx context.Context, cfg RSConfig, force bool) error
	RSStatus(ctx context.Context) (Status, error)
	StartBalancer(ctx context.Context) error
	StopBalancer(ctx context.Context) error
	IsBalancerRunning(ctx context.Context) (bool, error)
	GetFCV(ctx context.Context) (string, error)
	SetFCV(ctx context.Context, version string) error
	ListDBs(ctx context.Context) (DBList, error)
	ListShard(ctx context.Context) (ShardList, error)
	RemoveShard(ctx context.Context, shard string) (ShardRemoveResp, error)
	RSBuildInfo(ctx context.Context) (BuildInfo, error)
	StepDown(ctx context.Context, seconds int, force bool) error
	WaitSecondaryCatchUp(ctx context.Context, maxLag, stallTimeout, timeout time.Duration) error
	Freeze(ctx context.Context, seconds int) error
	IsMaster(ctx context.Context) (*IsMasterResp, error)
	GetUserInfo(ctx context.Context, username, db string) (*User, error)
	UpdateUserRoles(ctx context.Context, db, username string, roles []Role) error
	UpdateUserPass(ctx context.Context, db, name, pass string) error
	DropUser(ctx context.Context, db, name string) error
}

type ClientDatabase interface {
	RunCommand(ctx context.Context, runCommand any, opts ...options.Lister[options.RunCmdOptions]) *mongo.SingleResult
}

type mongoClient struct {
	*mongo.Client
}

func (c *mongoClient) Database(name string, opts ...options.Lister[options.DatabaseOptions]) ClientDatabase {
	return c.Client.Database(name, opts...)
}

func ToInterface(client *mongo.Client) Client {
	return &mongoClient{client}
}

// Dial connects to mongo and verifies the connection with a ping.
func Dial(ctx context.Context, c *Config, opts ...ConfigOption) (Client, error) {
	conf := DialConfig{Config: *c}
	for _, opt := range opts {
		opt(&conf)
	}

	clientOpts := conf.Options()

	client, err := mongo.Connect(clientOpts)
	if err != nil {
		return nil, errors.Wrap(err, "connect to mongo rs")
	}

	defer func() {
		if err != nil {
			derr := client.Disconnect(ctx)
			if derr != nil {
				log.Error(derr, "failed to disconnect")
			}
		}
	}()

	ping := func() error {
		tCtx, cancel := context.WithTimeout(ctx, *clientOpts.ConnectTimeout)
		defer cancel()

		return client.Ping(tCtx, readpref.Primary())
	}

	var backoff wait.Backoff
	if conf.Backoff != nil {
		backoff = *conf.Backoff
	}

	err = ping()
	for isTransientError(err) && backoff.Steps > 1 {
		log.Info("retrying mongo connection", "hosts", conf.Hosts, "error", err.Error())

		if !sleep(ctx, backoff.Step()) {
			break
		}

		err = ping()
	}
	if err != nil {
		return nil, errors.Wrap(err, "ping mongo")
	}

	return ToInterface(client), nil
}

// sleep waits for d and reports whether it finished before ctx was done.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// IsAuthenticationError reports whether MongoDB returned AuthenticationFailed.
func IsAuthenticationError(err error) bool {
	// https://www.mongodb.com/docs/manual/reference/error-codes/#mongodb-error-18
	const authenticationFailedCode = 18

	var cmdErr mongo.CommandError
	return errors.As(err, &cmdErr) && cmdErr.HasErrorCode(authenticationFailedCode)
}

// isTransientError reports whether err is a connection level failure that may succeed on a retry.
func isTransientError(err error) bool {
	if err == nil {
		return false
	}

	var authErr *auth.Error
	if errors.As(err, &authErr) {
		return false
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}

	if mongo.IsTimeout(err) || mongo.IsNetworkError(err) {
		return true
	}

	return errors.As(err, &topology.ServerSelectionError{}) || errors.As(err, &topology.ConnectionError{})
}

func (client *mongoClient) SetDefaultRWConcern(ctx context.Context, readConcern, writeConcernW string, writeConcernWTimeout int) error {
	cmd := bson.D{
		{Key: "setDefaultRWConcern", Value: 1},
		{Key: "defaultReadConcern", Value: bson.D{{Key: "level", Value: readConcern}}},
		{Key: "defaultWriteConcern", Value: bson.D{
			{Key: "w", Value: parseWriteConcernW(writeConcernW)},
			{Key: "wtimeout", Value: writeConcernWTimeout},
		}},
	}

	res := client.Database("admin").RunCommand(ctx, cmd)
	if res.Err() != nil {
		return errors.Wrap(res.Err(), "setDefaultRWConcern")
	}

	return nil
}

// parseWriteConcernW returns the value for defaultWriteConcern.w with the
// correct BSON type. MongoDB rejects {w: "1"} as a missing custom tag, so any
// non-negative integer string is sent as an int; everything else (including
// "majority" and custom getLastErrorModes tags) stays a string.
func parseWriteConcernW(w string) any {
	if n, err := strconv.Atoi(w); err == nil && n >= 0 {
		return n
	}
	return w
}

func (client *mongoClient) ReadConfig(ctx context.Context) (RSConfig, error) {
	resp := ReplSetGetConfig{}
	res := client.Database("admin").RunCommand(ctx, bson.D{{Key: "replSetGetConfig", Value: 1}})
	if res.Err() != nil {
		return RSConfig{}, errors.Wrap(res.Err(), "replSetGetConfig")
	}
	if err := res.Decode(&resp); err != nil {
		return RSConfig{}, errors.Wrap(err, "failed to decode to replSetGetConfig")
	}

	if resp.Config == nil {
		return RSConfig{}, errors.Errorf("mongo says: %s", resp.Errmsg)
	}

	return *resp.Config, nil
}

func (client *mongoClient) CreateRole(ctx context.Context, db string, role Role) error {
	resp := OKResponse{}

	privilegesArr := bson.A{}
	for _, p := range role.Privileges {
		privilegesArr = append(privilegesArr, p)
	}

	rolesArr := bson.A{}
	for _, r := range role.Roles {
		rolesArr = append(rolesArr, r)
	}

	authRestrictionsArr := bson.A{}
	for _, r := range role.AuthenticationRestrictions {
		m := bson.M{}

		if len(r.ServerAddress) > 0 {
			m["serverAddress"] = r.ServerAddress
		}

		if len(r.ClientSource) > 0 {
			m["clientSource"] = r.ClientSource
		}

		authRestrictionsArr = append(authRestrictionsArr, m)
	}

	m := bson.D{
		{Key: "createRole", Value: role.Role},
		{Key: "privileges", Value: privilegesArr},
		{Key: "roles", Value: rolesArr},
		{Key: "authenticationRestrictions", Value: authRestrictionsArr},
	}

	res := client.Database(db).RunCommand(ctx, m)
	if res.Err() != nil {
		return errors.Wrap(res.Err(), "failed to create role")
	}

	err := res.Decode(&resp)
	if err != nil {
		return errors.Wrap(err, "failed to decode response")
	}

	if resp.OK != 1 {
		return errors.Errorf("mongo says: %s", resp.Errmsg)
	}

	return nil
}

func (client *mongoClient) UpdateRole(ctx context.Context, db string, role Role) error {
	resp := OKResponse{}

	privilegesArr := bson.A{}
	for _, p := range role.Privileges {
		privilegesArr = append(privilegesArr, p)
	}

	rolesArr := bson.A{}
	for _, r := range role.Roles {
		rolesArr = append(rolesArr, r)
	}

	authRestrictionsArr := bson.A{}
	for _, r := range role.AuthenticationRestrictions {
		m := bson.M{}

		if len(r.ServerAddress) > 0 {
			m["serverAddress"] = r.ServerAddress
		}

		if len(r.ClientSource) > 0 {
			m["clientSource"] = r.ClientSource
		}

		authRestrictionsArr = append(authRestrictionsArr, m)
	}

	m := bson.D{
		{Key: "updateRole", Value: role.Role},
		{Key: "privileges", Value: privilegesArr},
		{Key: "roles", Value: rolesArr},
		{Key: "authenticationRestrictions", Value: authRestrictionsArr},
	}

	res := client.Database(db).RunCommand(ctx, m)
	if res.Err() != nil {
		return errors.Wrap(res.Err(), "failed to create role")
	}

	err := res.Decode(&resp)
	if err != nil {
		return errors.Wrap(err, "failed to decode response")
	}

	if resp.OK != 1 {
		return errors.Errorf("mongo says: %s", resp.Errmsg)
	}

	return nil
}

func (client *mongoClient) GetRole(ctx context.Context, db, role string) (*Role, error) {
	resp := RoleInfo{}

	res := client.Database(db).RunCommand(ctx, bson.D{
		{Key: "rolesInfo", Value: role},
		{Key: "showPrivileges", Value: true},
		{Key: "showAuthenticationRestrictions", Value: true},
	})
	if res.Err() != nil {
		return nil, errors.Wrap(res.Err(), "run command")
	}

	err := res.Decode(&resp)
	if err != nil {
		return nil, errors.Wrap(err, "failed to decode response")
	}
	if resp.OK != 1 {
		return nil, errors.Errorf("mongo says: %s", resp.Errmsg)
	}
	if len(resp.Roles) == 0 {
		return nil, nil
	}

	r := &Role{
		Role:       role,
		DB:         resp.Roles[0].DB,
		Roles:      resp.Roles[0].Roles,
		Privileges: resp.Roles[0].Privileges,
	}

	if len(resp.Roles[0].AuthenticationRestrictions) > 0 {
		r.AuthenticationRestrictions = resp.Roles[0].AuthenticationRestrictions[0]
	}

	return r, nil
}

func (client *mongoClient) CreateUser(ctx context.Context, db, user, pwd string, roles ...Role) error {
	resp := OKResponse{}

	d := bson.D{
		{Key: "createUser", Value: user},
		{Key: "roles", Value: roles},
	}

	if db != "$external" {
		d = append(d, bson.E{Key: "pwd", Value: pwd})
	}

	res := client.Database(db).RunCommand(ctx, d)
	if res.Err() != nil {
		return errors.Wrap(res.Err(), "failed to create user")
	}

	err := res.Decode(&resp)
	if err != nil {
		return errors.Wrap(err, "failed to decode response")
	}

	if resp.OK != 1 {
		return errors.Errorf("mongo says: %s", resp.Errmsg)
	}

	return nil
}

func (client *mongoClient) AddShard(ctx context.Context, rsName, host string) error {
	resp := OKResponse{}

	res := client.Database("admin").RunCommand(ctx, bson.D{{Key: "addShard", Value: rsName + "/" + host}})
	if res.Err() != nil {
		return errors.Wrap(res.Err(), "add shard")
	}

	if err := res.Decode(&resp); err != nil {
		return errors.Wrap(err, "failed to decode addShard response")
	}

	if resp.OK != 1 {
		return errors.Errorf("add shard: %s", resp.Errmsg)
	}

	return nil
}

func (client *mongoClient) WriteConfig(ctx context.Context, cfg RSConfig, force bool) error {
	log := logf.FromContext(ctx)
	resp := OKResponse{}

	log.V(1).Info("Running replSetReconfig config", "cfg", cfg)

	res := client.Database("admin").RunCommand(ctx, bson.D{
		{Key: "replSetReconfig", Value: cfg},
		{Key: "force", Value: force},
	})
	if res.Err() != nil {
		return errors.Wrap(res.Err(), "replSetReconfig")
	}

	if err := res.Decode(&resp); err != nil {
		return errors.Wrap(err, "failed to decode to replSetReconfigResponse")
	}

	if resp.OK != 1 {
		return errors.Errorf("mongo says: %s", resp.Errmsg)
	}

	return nil
}

var ErrInvalidReplsetConfig = errors.New("invalid replicaset config")

func (client *mongoClient) RSStatus(ctx context.Context) (Status, error) {
	status := Status{}

	resp := client.Database("admin").RunCommand(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}})
	if resp.Err() != nil {
		if cmdErr, ok := resp.Err().(mongo.CommandError); ok {
			if cmdErr.Code == 93 {
				return status, ErrInvalidReplsetConfig
			}
		}
		return status, errors.Wrap(resp.Err(), "replSetGetStatus")
	}

	if err := resp.Decode(&status); err != nil {
		return status, errors.Wrap(err, "failed to decode rs status")
	}

	if status.OK != 1 {
		return status, errors.Errorf("mongo says: %s", status.Errmsg)
	}

	return status, nil
}

func (client *mongoClient) StartBalancer(ctx context.Context) error {
	return switchBalancer(ctx, client, "balancerStart")
}

func (client *mongoClient) StopBalancer(ctx context.Context) error {
	return switchBalancer(ctx, client, "balancerStop")
}

func switchBalancer(ctx context.Context, client *mongoClient, command string) error {
	res := OKResponse{}

	resp := client.Database("admin").RunCommand(ctx, bson.D{{Key: command, Value: 1}})
	if resp.Err() != nil {
		return errors.Wrap(resp.Err(), command)
	}

	if err := resp.Decode(&res); err != nil {
		return errors.Wrapf(err, "failed to decode %s response", command)
	}

	if res.OK != 1 {
		return errors.Errorf("mongo says: %s", res.Errmsg)
	}

	return nil
}

func (client *mongoClient) IsBalancerRunning(ctx context.Context) (bool, error) {
	res := BalancerStatus{}

	resp := client.Database("admin").RunCommand(ctx, bson.D{{Key: "balancerStatus", Value: 1}})
	if resp.Err() != nil {
		return false, errors.Wrap(resp.Err(), "balancer status")
	}

	if err := resp.Decode(&res); err != nil {
		return false, errors.Wrap(err, "failed to decode balancer status response")
	}

	if res.OK != 1 {
		return false, errors.Errorf("mongo says: %s", res.Errmsg)
	}

	return res.Mode == "full", nil
}

func (client *mongoClient) GetFCV(ctx context.Context) (string, error) {
	res := FCV{}

	resp := client.Database("admin").RunCommand(ctx, bson.D{
		{Key: "getParameter", Value: 1},
		{Key: "featureCompatibilityVersion", Value: 1},
	})

	if err := resp.Decode(&res); err != nil {
		return "", errors.Wrap(err, "failed to decode balancer status response")
	}

	if res.OK != 1 {
		return "", errors.Errorf("mongo says: %s", res.Errmsg)
	}

	return res.FCV.Version, nil
}

func (client *mongoClient) SetFCV(ctx context.Context, version string) error {
	res := OKResponse{}
	command := "setFeatureCompatibilityVersion"

	var resp *mongo.SingleResult
	if version == "4.4" || version == "5.0" || version == "6.0" {
		resp = client.Database("admin").RunCommand(ctx, bson.D{{Key: command, Value: version}})
	} else {
		resp = client.Database("admin").RunCommand(ctx, bson.D{{Key: command, Value: version}, {Key: "confirm", Value: true}})
	}
	if resp.Err() != nil {
		return errors.Wrap(resp.Err(), command)
	}

	if err := resp.Decode(&res); err != nil {
		return errors.Wrapf(err, "failed to decode %v response", *resp)
	}

	if res.OK != 1 {
		return errors.Errorf("mongo says: %s", res.Errmsg)
	}

	return nil
}

func (client *mongoClient) ListDBs(ctx context.Context) (DBList, error) {
	dbList := DBList{}

	resp := client.Database("admin").RunCommand(ctx, bson.D{{Key: "listDatabases", Value: 1}})
	if resp.Err() != nil {
		return dbList, errors.Wrap(resp.Err(), "listDatabases")
	}

	if err := resp.Decode(&dbList); err != nil {
		return dbList, errors.Wrap(err, "failed to decode db list")
	}

	if dbList.OK != 1 {
		return dbList, errors.Errorf("mongo says: %s", dbList.Errmsg)
	}

	return dbList, nil
}

func (client *mongoClient) ListShard(ctx context.Context) (ShardList, error) {
	shardList := ShardList{}

	resp := client.Database("admin").RunCommand(ctx, bson.D{{Key: "listShards", Value: 1}})
	if resp.Err() != nil {
		return shardList, errors.Wrap(resp.Err(), "listShards")
	}

	if err := resp.Decode(&shardList); err != nil {
		return shardList, errors.Wrap(err, "failed to decode shard list")
	}

	if shardList.OK != 1 {
		return shardList, errors.Errorf("mongo says: %s", shardList.Errmsg)
	}

	return shardList, nil
}

func (client *mongoClient) RemoveShard(ctx context.Context, shard string) (ShardRemoveResp, error) {
	removeResp := ShardRemoveResp{}

	resp := client.Database("admin").RunCommand(ctx, bson.D{{Key: "removeShard", Value: shard}})
	if resp.Err() != nil {
		return removeResp, errors.Wrap(resp.Err(), "remove shard")
	}

	if err := resp.Decode(&removeResp); err != nil {
		return removeResp, errors.Wrap(err, "failed to decode shard list")
	}

	if removeResp.OK != 1 {
		return removeResp, errors.Errorf("mongo says: %s", removeResp.Errmsg)
	}

	return removeResp, nil
}

func (client *mongoClient) RSBuildInfo(ctx context.Context) (BuildInfo, error) {
	bi := BuildInfo{}

	resp := client.Database("admin").RunCommand(ctx, bson.D{{Key: "buildinfo", Value: 1}})
	if resp.Err() != nil {
		return bi, errors.Wrap(resp.Err(), "buildinfo")
	}

	if err := resp.Decode(&bi); err != nil {
		return bi, errors.Wrap(err, "failed to decode build info")
	}

	if bi.OK != 1 {
		return bi, errors.Errorf("mongo says: %s", bi.Errmsg)
	}

	return bi, nil
}

func (client *mongoClient) StepDown(ctx context.Context, seconds int, force bool) error {
	resp := OKResponse{}

	res := client.Database("admin").RunCommand(ctx, bson.D{{Key: "replSetStepDown", Value: seconds}, {Key: "force", Value: force}})
	err := res.Err()
	if err != nil {
		cErr, ok := err.(mongo.CommandError)
		if ok && cErr.HasErrorLabel("NetworkError") {
			// https://docs.mongodb.com/manual/reference/method/rs.stepDown/#client-connections
			return nil
		}
		return errors.Wrap(err, "replSetStepDown")
	}

	if err := res.Decode(&resp); err != nil {
		return errors.Wrap(err, "failed to decode response of replSetStepDown")
	}

	if resp.OK != 1 {
		return errors.Errorf("mongo says: %s", resp.Errmsg)
	}

	return nil
}

// ErrReplicationStalled means no electable secondary applied oplog for the stall timeout.
var ErrReplicationStalled = errors.New("replication stalled")

var errNoElectableSecondary = errors.New("no electable secondary found")

// ErrNoOtherElectableMember means the replset config has no member besides the primary that can become primary,
// so waiting for a secondary to catch up is pointless.
var ErrNoOtherElectableMember = errors.New("no other electable member in the replset config")

// ErrCatchUpTimeout means no electable secondary got within the allowed lag before the timeout.
var ErrCatchUpTimeout = errors.New("no electable secondary caught up")

// secondaryCatchUpPollInterval is how often WaitSecondaryCatchUp reads the replset state.
const secondaryCatchUpPollInterval = 2 * time.Second

// WaitSecondaryCatchUp waits until some electable secondary is at most maxLag behind the primary.
// It returns ErrReplicationStalled if no electable secondary optime moves for stallTimeout,
// and ErrCatchUpTimeout if none caught up in timeout.
func (client *mongoClient) WaitSecondaryCatchUp(ctx context.Context, maxLag, stallTimeout, timeout time.Duration) error {
	state := func(ctx context.Context) (RSConfig, Status, error) {
		cfg, err := client.ReadConfig(ctx)
		if err != nil {
			return RSConfig{}, Status{}, errors.Wrap(err, "read replset config")
		}
		status, err := client.RSStatus(ctx)
		if err != nil {
			return RSConfig{}, Status{}, errors.Wrap(err, "get replset status")
		}
		return cfg, status, nil
	}

	return waitSecondaryCatchUp(ctx, state, secondaryCatchUpPollInterval, maxLag, stallTimeout, timeout)
}

// waitSecondaryCatchUp is WaitSecondaryCatchUp with the replset state source and the poll interval injected.
func waitSecondaryCatchUp(
	ctx context.Context,
	state func(context.Context) (RSConfig, Status, error),
	pollInterval, maxLag, stallTimeout, timeout time.Duration,
) error {
	log := logf.FromContext(ctx)

	start := time.Now()
	deadline := start.Add(timeout)
	lastProgress := start
	var prevOptimes map[string]time.Time
	for {
		cfg, status, err := state(ctx)
		if err != nil {
			return err
		}

		optimes := electableOptimes(cfg, status)
		if len(optimes) == 0 {
			return ErrNoOtherElectableMember
		}
		if secondaryProgressed(prevOptimes, optimes) {
			lastProgress = time.Now()
		}
		prevOptimes = optimes

		member, lag, err := electableSecondaryLag(cfg, status)
		if err != nil && !errors.Is(err, errNoElectableSecondary) {
			return err
		}
		if err == nil && lag <= maxLag {
			log.Info("secondary caught up", "member", member, "lag", lag.String())
			return nil
		}
		if time.Since(lastProgress) > stallTimeout {
			return errors.Wrapf(ErrReplicationStalled, "no electable secondary applied oplog in %s", stallTimeout)
		}
		if time.Now().After(deadline) {
			if err != nil {
				return errors.Wrapf(ErrCatchUpTimeout, "in %s: %s", timeout, err)
			}
			return errors.Wrapf(ErrCatchUpTimeout, "in %s, lag %s", timeout, lag)
		}

		if err != nil {
			log.Info("waiting for secondary to catch up", "reason", err.Error())
		} else {
			log.Info("waiting for secondary to catch up", "member", member, "lag", lag.String())
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func isElectable(m ConfigMember) bool {
	return !m.ArbiterOnly && !m.Hidden && m.Priority > 0 && m.Votes > 0
}

// electableHosts returns the hosts of the members that can become primary.
func electableHosts(cfg RSConfig) map[string]bool {
	electable := make(map[string]bool, len(cfg.Members))
	for _, m := range cfg.Members {
		if isElectable(m) {
			electable[m.Host] = true
		}
	}
	return electable
}

// electableOptimes returns the last applied optime of electable members other than the primary, whatever their health.
func electableOptimes(cfg RSConfig, status Status) map[string]time.Time {
	electable := electableHosts(cfg)

	optimes := make(map[string]time.Time)
	for _, m := range status.Members {
		if m.State != MemberStatePrimary && electable[m.Name] {
			optimes[m.Name] = m.OptimeDate
		}
	}
	return optimes
}

// secondaryProgressed reports whether some member optime moved forward since prev.
func secondaryProgressed(prev, cur map[string]time.Time) bool {
	for name, optime := range cur {
		if p, ok := prev[name]; ok && optime.After(p) {
			return true
		}
	}
	return false
}

// electableSecondaryLag returns the least lagging electable secondary and its lag behind the primary.
func electableSecondaryLag(cfg RSConfig, status Status) (string, time.Duration, error) {
	electable := electableHosts(cfg)

	var primaryOptime time.Time
	for _, m := range status.Members {
		if m.State == MemberStatePrimary {
			primaryOptime = m.OptimeDate
		}
	}
	if primaryOptime.IsZero() {
		return "", 0, errors.New("primary not found in replset status")
	}

	best, bestLag := "", time.Duration(math.MaxInt64)
	for _, m := range status.Members {
		if m.State != MemberStateSecondary || m.Health != MemberHealthUp || !electable[m.Name] {
			continue
		}
		lag := max(primaryOptime.Sub(m.OptimeDate), 0)
		if lag < bestLag {
			best, bestLag = m.Name, lag
		}
	}
	if best == "" {
		return "", 0, errNoElectableSecondary
	}

	return best, bestLag, nil
}

func (client *mongoClient) Freeze(ctx context.Context, seconds int) error {
	resp := OKResponse{}

	res := client.Database("admin").RunCommand(ctx, bson.D{{Key: "replSetFreeze", Value: seconds}})
	err := res.Err()
	if err != nil {
		return errors.Wrap(err, "replSetStepDown")
	}

	if err := res.Decode(&resp); err != nil {
		return errors.Wrap(err, "failed to decode response of replSetStepDown")
	}

	if resp.OK != 1 {
		return errors.Errorf("mongo says: %s", resp.Errmsg)
	}

	return nil
}

func (client *mongoClient) IsMaster(ctx context.Context) (*IsMasterResp, error) {
	cur := client.Database("admin").RunCommand(ctx, bson.D{{Key: "isMaster", Value: 1}})
	if cur.Err() != nil {
		return nil, errors.Wrap(cur.Err(), "run isMaster")
	}

	resp := IsMasterResp{}
	if err := cur.Decode(&resp); err != nil {
		return nil, errors.Wrap(err, "decode isMaster response")
	}

	if resp.OK != 1 {
		return nil, errors.Errorf("mongo says: %s", resp.Errmsg)
	}

	return &resp, nil
}

func (client *mongoClient) GetUserInfo(ctx context.Context, username, db string) (*User, error) {
	resp := UsersInfo{}
	res := client.Database(db).RunCommand(ctx, bson.D{{Key: "usersInfo", Value: username}})
	if res.Err() != nil {
		return nil, errors.Wrap(res.Err(), "run command")
	}

	err := res.Decode(&resp)
	if err != nil {
		return nil, errors.Wrap(err, "failed to decode response")
	}
	if resp.OK != 1 {
		return nil, errors.Errorf("mongo says: %s", resp.Errmsg)
	}
	if len(resp.Users) == 0 {
		return nil, nil
	}
	return &resp.Users[0], nil
}

func (client *mongoClient) UpdateUserRoles(ctx context.Context, db, username string, roles []Role) error {
	return client.Database(db).RunCommand(ctx, bson.D{{Key: "updateUser", Value: username}, {Key: "roles", Value: roles}}).Err()
}

// UpdateUserPass updates user's password
func (client *mongoClient) UpdateUserPass(ctx context.Context, db, name, pass string) error {
	return client.Database(db).RunCommand(ctx, bson.D{{Key: "updateUser", Value: name}, {Key: "pwd", Value: pass}}).Err()
}

func (client *mongoClient) DropUser(ctx context.Context, db, name string) error {
	return client.Database(db).RunCommand(ctx, bson.D{{Key: "dropUser", Value: name}}).Err()
}

// RemoveOld removes from the list those members which are not present in the given list.
// It always should leave at least one element. The config won't be valid for mongo otherwise.
// Better, if the last element has the smallest ID in order not to produce defragmentation
// when the next element will be added (ID = maxID + 1). Mongo replica set member ID must be between 0 and 255, so it matters.
func (m *ConfigMembers) RemoveOld(ctx context.Context, compareWith ConfigMembers) bool {
	log := logf.FromContext(ctx)

	cm := make(map[string]struct{}, len(compareWith))

	for _, member := range compareWith {
		cm[member.Host] = struct{}{}
	}

	removed := false
	votingRemoved := false

	// going from the end to the starting in order to leave last element with the smallest id
	for i := len(*m) - 1; i >= 0 && len(*m) > 1; i-- {
		member := []ConfigMember(*m)[i]
		if _, ok := cm[member.Host]; ok {
			continue
		}

		// mongodb allows removing only 1 voting member at a time
		if member.Votes > 0 {
			if votingRemoved {
				continue
			}
			votingRemoved = true
		}

		*m = append([]ConfigMember(*m)[:i], []ConfigMember(*m)[i+1:]...)
		log.Info("Removing old member from replset", "_id", member.ID, "host", member.Host)
		removed = true
	}

	return removed
}

func (m *ConfigMembers) FixMemberHostnames(ctx context.Context, compareWith ConfigMembers, rsStatus Status) (member *Member, changes bool) {
	log := logf.FromContext(ctx)

	if len(*m) < 1 {
		return member, changes
	}

	type configMember struct {
		Host string `bson:"host" json:"host"`
	}

	cm := make(map[string]configMember, len(compareWith))

	for _, mem := range compareWith {
		name, ok := mem.Tags["podName"]
		if !ok {
			continue
		}
		cm[name] = configMember{Host: mem.Host}
	}

	// Update secondaries first
	for _, sMem := range rsStatus.Members {
		if sMem.State == MemberStatePrimary {
			continue
		}

		for i := 0; i < len(*m); i++ {
			mem := []ConfigMember(*m)[i]
			if sMem.Id != mem.ID {
				continue
			}
			podName, ok := mem.Tags["podName"]
			if !ok {
				continue
			}
			c, ok := cm[podName]
			if ok && c.Host != mem.Host {
				log.Info(
					"Host changed",
					"pod", podName,
					"state", MemberStateStrings[sMem.State],
					"old", mem.Host,
					"new", c.Host,
				)
				[]ConfigMember(*m)[i].Host = c.Host
				return sMem, true
			}
		}
	}

	// Update primary last
	for _, sMem := range rsStatus.Members {
		if sMem.State == MemberStateSecondary {
			continue
		}

		for i := 0; i < len(*m); i++ {
			mem := []ConfigMember(*m)[i]
			if sMem.Id != mem.ID {
				continue
			}
			podName, ok := mem.Tags["podName"]
			if !ok {
				continue
			}
			c, ok := cm[podName]
			if ok && c.Host != mem.Host {
				log.Info(
					"Host changed",
					"pod", podName,
					"state", MemberStateStrings[sMem.State],
					"old", mem.Host,
					"new", c.Host,
				)
				[]ConfigMember(*m)[i].Host = c.Host
				return sMem, true
			}
		}
	}

	return member, false
}

func (m *ConfigMembers) FixMemberConfigs(ctx context.Context, compareWith ConfigMembers) (changes bool) {
	log := logf.FromContext(ctx)

	if len(*m) < 1 {
		return changes
	}

	type configMember struct {
		Tags     ReplsetTags       `bson:"tags,omitempty" json:"tags,omitempty"`
		Horizons map[string]string `bson:"horizons,omitempty" json:"horizons,omitempty"`
	}

	cm := make(map[string]configMember, len(compareWith))

	for _, member := range compareWith {
		cm[member.Host] = configMember{
			Tags:     member.Tags,
			Horizons: member.Horizons,
		}
	}

	for i := 0; i < len(*m); i++ {
		member := []ConfigMember(*m)[i]
		c, ok := cm[member.Host]
		if ok && !member.ArbiterOnly && c.Tags != nil && !reflect.DeepEqual(c.Tags, member.Tags) {
			changes = true
			[]ConfigMember(*m)[i].Tags = c.Tags
			log.Info("Tags changed", "host", member.Host, "old", member.Tags, "new", c.Tags)
		}
		if ok && !reflect.DeepEqual(c.Horizons, member.Horizons) {
			changes = true
			[]ConfigMember(*m)[i].Horizons = c.Horizons
			log.Info("Horizons changed", "host", member.Host, "old", member.Horizons, "new", c.Horizons)
		}
	}

	return changes
}

// ExternalNodesChanged checks if votes or priority fields changed for external nodes
func (m *ConfigMembers) ExternalNodesChanged(compareWith ConfigMembers) bool {
	cm := make(map[string]struct {
		votes    int
		priority int
		tags     ReplsetTags
	}, len(compareWith))

	for _, member := range compareWith {
		_, ok := member.Tags["external"]
		if !ok {
			continue
		}
		cm[member.Host] = struct {
			votes    int
			priority int
			tags     ReplsetTags
		}{
			votes:    member.Votes,
			priority: member.Priority,
			tags:     member.Tags,
		}
	}

	for i := 0; i < len(*m); i++ {
		member := []ConfigMember(*m)[i]
		if ext, ok := cm[member.Host]; ok {
			if ext.votes != member.Votes ||
				ext.priority != member.Priority ||
				!reflect.DeepEqual(ext.tags, member.Tags) {

				[]ConfigMember(*m)[i].Votes = ext.votes
				[]ConfigMember(*m)[i].Priority = ext.priority
				[]ConfigMember(*m)[i].Tags = ext.tags

				return true
			}
		}
	}

	return false
}

// AddNew adds a new member from given list to the config.
// It adds only one at a time. Returns true if it adds any member.
func (m *ConfigMembers) AddNew(ctx context.Context, from ConfigMembers) bool {
	log := logf.FromContext(ctx)

	cm := make(map[string]struct{}, len(*m))
	lastID := 0

	for _, member := range *m {
		cm[member.Host] = struct{}{}
		if member.ID > lastID {
			lastID = member.ID
		}
	}

	for _, member := range from {
		if _, ok := cm[member.Host]; !ok {
			lastID++
			member.ID = lastID
			*m = append(*m, member)
			log.Info("Adding new member to replset", "_id", member.ID, "host", member.Host)
			return true
		}
	}

	return false
}

func (m *ConfigMembers) RemoveArbiterIfNeeded(ctx context.Context, unsafePSA bool) bool {
	if !unsafePSA {
		return false
	}

	votingMembers := 0
	hasArbiter := false
	for _, member := range *m {
		if member.ArbiterOnly {
			hasArbiter = true
			continue
		}
		if member.Votes > 0 {
			votingMembers++
		}
	}
	if !hasArbiter || votingMembers > 1 {
		return false
	}
	log := logf.FromContext(ctx)

	for i := len(*m) - 1; i >= 0 && len(*m) > 1; i-- {
		member := []ConfigMember(*m)[i]
		if member.ArbiterOnly {
			log.Info("Removing arbiter member because of 1 writable node", "_id", member.ID, "host", member.Host)
			*m = append([]ConfigMember(*m)[:i], []ConfigMember(*m)[i+1:]...)
		}
	}
	return true
}

func (m *ConfigMembers) setMemberVoteAndPriority(i int, votes, priority int) {
	(*m)[i].Votes = votes
	(*m)[i].Priority = priority
}

// setVotes sets voting parameters for members list
func (m *ConfigMembers) setVotes(compareWith ConfigMembers, unsafePSA bool, primary string) {
	cm := make(map[string]int, len(compareWith))

	for _, member := range compareWith {
		if member.ArbiterOnly {
			continue
		}

		cm[member.Host] = member.Priority
	}

	votes := 0
	// Members whose vote can be removed. mongod rejects removing the vote of the primary.
	var withVote, withoutVote, hiddenWithVote, hiddenWithoutVote []int
	addRemovable := func(i int, member ConfigMember) {
		switch {
		case member.Host == primary:
		case member.Hidden && member.Votes == 0:
			hiddenWithoutVote = append(hiddenWithoutVote, i)
		case member.Hidden:
			hiddenWithVote = append(hiddenWithVote, i)
		case member.Votes == 0:
			withoutVote = append(withoutVote, i)
		default:
			withVote = append(withVote, i)
		}
	}

	for i, member := range *m {
		_, isNonVoting := member.Tags["nonVoting"]
		_, isExternal := member.Tags["external"]

		switch {
		case isNonVoting:
			// Non voting member is a regular ReplSet member with
			// votes and priority equals to 0.
			m.setMemberVoteAndPriority(i, 0, 0)
		case isExternal:
			m.setMemberVoteAndPriority(i, member.Votes, member.Priority)
			if member.Votes == 1 {
				votes++
			}
		case member.Hidden:
			// Hidden member is a voting ReplSet member
			// but it is not listed in hello command.
			m.setMemberVoteAndPriority(i, DefaultVotes, 0)
			addRemovable(i, member)
			votes++
		case member.ArbiterOnly:
			// Arbiter should always have a vote
			// Arbiter should never have priority
			m.setMemberVoteAndPriority(i, DefaultVotes, 0)
			votes++
		default:
			// Priority can be any number in range [0,1000].
			// We're setting it to 2 as default, to allow
			// users to configure external nodes with lower
			// priority than local nodes.
			priority := DefaultPriority

			// In unsafe PSA (Primary with a Secondary and an Arbiter),
			// we are unable to set the votes and the priority simultaneously.
			// Therefore, setting only the priority.
			if !unsafePSA || member.Votes == DefaultVotes {
				if c, ok := cm[member.Host]; ok {
					priority = c
				}
			}

			m.setMemberVoteAndPriority(i, DefaultVotes, priority)
			addRemovable(i, member)
			votes++
		}
	}

	// The votes are removed starting from the end: hidden members first since they can't become primary,
	// then members without a vote to avoid swapping votes.
	removable := slices.Concat(withVote, withoutVote, hiddenWithVote, hiddenWithoutVote)
	removeVote := func() {
		m.setMemberVoteAndPriority(removable[len(removable)-1], 0, 0)
		removable = removable[:len(removable)-1]
		votes--
	}

	for votes > MaxVotingMembers && len(removable) > 0 {
		removeVote()
	}

	if votes > 0 && votes%2 == 0 && !unsafePSA && len(removable) > 0 {
		removeVote()
	}
}

// limitVotingChanges ensures reconfig adds or remove exactly 1 voting member by
// reverting all voting changes of the members in prev except one. Returns true
// if any vote change is deferred.
func (m *ConfigMembers) limitVotingChanges(ctx context.Context, prev ConfigMembers, primary string) bool {
	prevMembers := make(map[string]ConfigMember, len(prev))
	prevVoters := 0
	for _, member := range prev {
		prevMembers[member.Host] = member
		if member.Votes > 0 {
			prevVoters++
		}
	}

	var added, removed []int
	for i, member := range *m {
		p, ok := prevMembers[member.Host]
		if !ok {
			continue
		}

		switch {
		case p.Votes > 0 && member.Votes == 0:
			removed = append(removed, i)
		case p.Votes == 0 && member.Votes > 0:
			added = append(added, i)
		}
	}

	if len(added)+len(removed) <= 1 {
		return false
	}

	// Adding a vote first keeps the fault tolerance of the replset during a vote swap,
	// unless it would exceed the max number of voting members.
	changed := slices.Concat(added, removed)
	candidates := changed
	if prevVoters >= MaxVotingMembers && len(removed) > 0 {
		candidates = removed
	}

	// mongod rejects removing the vote of the primary, it shouldn't block the other changes.
	apply := candidates[0]
	for _, i := range candidates {
		if (*m)[i].Host != primary {
			apply = i
			break
		}
	}

	var deferred []string
	for _, i := range changed {
		if i == apply {
			continue
		}
		p := prevMembers[(*m)[i].Host]
		m.setMemberVoteAndPriority(i, p.Votes, p.Priority)
		deferred = append(deferred, p.Host)
	}

	logf.FromContext(ctx).Info("Deferring voting changes to the next reconciles", "applied", (*m)[apply].Host, "deferred", deferred)
	return true
}

// UpdateVotes sets voting parameters for members list, limited to one voting change compared to the current members.
// It reports whether the members changed and whether some voting changes are deferred to the next reconciles.
func (m *ConfigMembers) UpdateVotes(ctx context.Context, compareWith ConfigMembers, unsafePSA bool, primary string) (changed, pending bool) {
	prev := append(ConfigMembers(nil), *m...)
	m.setVotes(compareWith, unsafePSA, primary)
	pending = m.limitVotingChanges(ctx, prev, primary)
	return !reflect.DeepEqual(prev, *m), pending
}

func (m ConfigMember) String() string {
	return fmt.Sprintf("{votes: %d, priority: %d}", m.Votes, m.Priority)
}

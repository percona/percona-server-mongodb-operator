// Package autoconfig tunes mongod and mongos for their container resources
// with the MongoDB operator calculator
// (github.com/igroene/mongodboperatorcalculator).
package autoconfig

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	mocalc "github.com/igroene/mongodboperatorcalculator/src/mongodboperatorcalculator"
	"github.com/pkg/errors"
	"gopkg.in/yaml.v2"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

var (
	// errResourcesRequired means the container has no CPU or memory limit or
	// request to size for. CheckNSetDefaults rejects that first.
	errResourcesRequired = errors.New("CPU and memory limits or requests are required")
	// errOverloaded means the resources cannot serve the requested
	// connections under the selected workload profile. Callers see it as
	// Result.Overloaded: the limit is still applied.
	errOverloaded = errors.New("resources do not fit the requested connections")
	// ErrConnectionsRequired means autoConfig.connections is not set and
	// cannot be derived.
	ErrConnectionsRequired = errors.New("autoConfig.connections is required")
)

// calcVersion is the MongoDB version passed to the calculator. It only
// validates the version (7.0 to 8.x); its output does not depend on it.
var calcVersion = mocalc.Version{Major: 7, Minor: 0, Patch: 0}

// request describes a mongod container and the workload it is tuned for.
type request struct {
	cpuMilli    int64
	memoryBytes int64
	loadType    psmdbv1.AutoConfigLoadType
	// connections is the peak number of open client connections to a member.
	connections int
	// idleConnections are internal pooled connections, such as mongos pools
	// to a shard member. They are added to the limit; the calculator charges
	// them only a stack allowance, which this mode does not model.
	idleConnections int
}

// Result is the calculator's answer for a mongod container.
type Result struct {
	// MaxIncomingConnections is the connection limit for one member.
	MaxIncomingConnections int
	// CloseToLimit is set when estimated utilization is above 85%.
	CloseToLimit bool
	// Overloaded is set when the resources cannot serve the connections. The
	// limit still holds: autoConfig applies it and warns.
	Overloaded bool
	// Message is the calculator's utilization estimate.
	Message string
}

// MongosResult is the calculator's answer for one mongos.
type MongosResult struct {
	// MaxIncomingConnections is the connection limit for one mongos.
	MaxIncomingConnections int
	// RecommendedCPUMilli and RecommendedMemoryBytes are the container limits
	// the calculator sizes one mongos to.
	RecommendedCPUMilli    int64
	RecommendedMemoryBytes int64
	// Undersized explains how the mongos resources fall short of the
	// recommendation; empty when they do not.
	Undersized string
	// Overloaded is set when no mongos size can serve the connections. The
	// limit still holds: autoConfig applies it and warns.
	Overloaded bool
	// Message is the calculator's explanation of an overload.
	Message string
}

func loadTypeID(t psmdbv1.AutoConfigLoadType) int {
	switch t {
	case psmdbv1.AutoConfigLoadMostlyReads:
		return mocalc.LoadTypeMostlyReads
	case psmdbv1.AutoConfigLoadEqualReadsWrites:
		return mocalc.LoadTypeEqualReadsWrites
	case psmdbv1.AutoConfigLoadHeavyWrites:
		return mocalc.LoadTypeHeavyWrites
	default:
		return mocalc.LoadTypeSomeWrites
	}
}

// runCalculator runs one calculation and maps an overload to errOverloaded;
// the calculator's explanation is in the returned message.
func runCalculator(req mocalc.ConfigurationRequest) (mocalc.ResponseMessage, map[string]mocalc.Family, error) {
	var conf mocalc.Configuration
	conf.Init()

	req.Output = mocalc.ResultOutputFormatJson
	req.MongoDBVersion = calcVersion

	var calc mocalc.MongoDBOperatorCalculator
	calc.Init(req, conf)

	calcErr, msg, families := calc.GetCalculate()
	if calcErr != nil {
		if msg.MType == mocalc.OverutilizingI {
			return msg, nil, errOverloaded
		}
		return msg, nil, errors.Wrap(calcErr, "run calculator")
	}
	return msg, families, nil
}

// limitFor is the calculator's net.maxIncomingConnections for a connection
// count. The calculator returns no configuration when the resources are
// overloaded, but the limit does not depend on them, so autoConfig still
// applies it.
func limitFor(connections int) int {
	return int(math.Ceil(float64(connections)*mocalc.ConnectionHeadroomPct)) + mocalc.InternalConnectionOverhead
}

func maxIncomingConnectionsOf(f mocalc.Family) (int, error) {
	v := f.Groups[mocalc.GroupNameConfiguration].Parameters["net.maxIncomingConnections"].Value
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, errors.Wrap(err, "parse net.maxIncomingConnections")
	}
	return n, nil
}

// calculate runs the calculator for one mongod container. The container is
// the whole budget (dedicated mode): PMM and backup sidecars have their own
// resources in the CR.
func calculate(req request) (*Result, error) {
	if req.cpuMilli <= 0 || req.memoryBytes <= 0 {
		return nil, errResourcesRequired
	}
	if req.connections <= 0 {
		return nil, ErrConnectionsRequired
	}

	msg, families, err := runCalculator(mocalc.ConfigurationRequest{
		DBType:           mocalc.DbTypeReplicaSet,
		LoadType:         mocalc.LoadType{Id: loadTypeID(req.loadType)},
		Connections:      req.connections,
		MongoDBDedicated: true,
		Dimension: mocalc.Dimension{
			Id:          mocalc.DimensionOpen,
			Cpu:         int(req.cpuMilli),
			MemoryBytes: float64(req.memoryBytes),
		},
	})
	if errors.Is(err, errOverloaded) {
		return &Result{
			MaxIncomingConnections: limitFor(req.connections) + req.idleConnections,
			Overloaded:             true,
			Message:                msg.MText,
		}, nil
	}
	if err != nil {
		return nil, err
	}

	maxConns, err := maxIncomingConnectionsOf(families[mocalc.FamilyTypeMongoDB])
	if err != nil {
		return nil, err
	}
	return &Result{
		MaxIncomingConnections: maxConns + req.idleConnections,
		CloseToLimit:           msg.MType == mocalc.ClosetolimitI,
		Message:                msg.MText,
	}, nil
}

// requestFor builds a request for a replset. In a sharded cluster a shard
// also holds the pools of up to autoConfig.maxMongos mongos, and the config
// server's clients are those pools: its connections default from maxMongos,
// as the calculator assumes for sharded clusters. CheckNSetDefaults sets
// maxMongos and the load type.
func requestFor(cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) request {
	cpu, mem := psmdbv1.CPUAndMemory(rs.Resources)
	ac := rs.AutoConfig
	req := request{
		cpuMilli:    cpu,
		memoryBytes: mem,
		loadType:    ac.LoadType,
		connections: ac.Connections,
	}
	if !cr.Spec.Sharding.Enabled {
		return req
	}
	if rs.ClusterRole == psmdbv1.ClusterRoleConfigSvr {
		if req.connections == 0 {
			req.connections = int(ac.MaxMongos) * mocalc.MongosPoolConnectionsPerConfig
		}
		return req
	}
	req.idleConnections = int(ac.MaxMongos) * mocalc.MongosPoolConnectionsPerShard
	return req
}

// InjectMongodConfig adds the calculated net.maxIncomingConnections to the
// replset's mongod configuration, also when the resources are overloaded
// (Result.Overloaded). Only a value the user set in the configuration wins.
// When autoconfig does not apply it returns the configuration unchanged and a
// nil Result. On error it returns the user configuration and the error.
func InjectMongodConfig(userConfig string, cr *psmdbv1.PerconaServerMongoDB, rs *psmdbv1.ReplsetSpec) (string, *Result, error) {
	if !cr.AutoConfigEnabled(rs.AutoConfig) {
		return userConfig, nil, nil
	}

	res, err := calculate(requestFor(cr, rs))
	if err != nil {
		return userConfig, nil, err
	}

	conf, err := setMaxIncomingConnections(userConfig, res.MaxIncomingConnections)
	if err != nil {
		return userConfig, nil, err
	}
	return conf, res, nil
}

// mongosDimension is the shard budget passed when only a mongos is
// calculated. The calculator has no mongos-only mode and checks a shard too,
// charging it every client connection. The largest dimension it accepts keeps
// that check from failing for any connection count a mongos can serve; mongos
// sizing does not depend on it.
var mongosDimension = mocalc.Dimension{
	Id:          mocalc.DimensionOpen,
	Cpu:         mocalc.MaxDimensionCPU,
	MemoryBytes: mocalc.MaxDimensionMemory,
}

// calculateMongos sizes one mongos for its peak client connections. It does
// not depend on the number of mongos, so scaling mongos does not change the
// result.
func calculateMongos(connections int, load psmdbv1.AutoConfigLoadType) (*MongosResult, error) {
	if connections <= 0 {
		return nil, ErrConnectionsRequired
	}

	msg, families, err := runCalculator(mocalc.ConfigurationRequest{
		DBType:      mocalc.DbTypeShardedCluster,
		LoadType:    mocalc.LoadType{Id: loadTypeID(load)},
		Connections: connections,
		Dimension:   mongosDimension,
		Mongos:      mocalc.MongosConfiguration{Count: 1},
	})
	if errors.Is(err, errOverloaded) {
		return &MongosResult{
			MaxIncomingConnections: limitFor(connections),
			Overloaded:             true,
			Message:                msg.MText,
		}, nil
	}
	if err != nil {
		return nil, err
	}

	mongos := families[mocalc.FamilyTypeMongos]
	maxConns, err := maxIncomingConnectionsOf(mongos)
	if err != nil {
		return nil, err
	}
	res := mongos.Groups[mocalc.GroupNameResources].Parameters
	cpu, err := strconv.ParseInt(strings.TrimSuffix(res["limit_cpu"].Value, "m"), 10, 64)
	if err != nil {
		return nil, errors.Wrap(err, "parse mongos limit_cpu")
	}
	mem, err := strconv.ParseInt(res["limit_memory"].Value, 10, 64)
	if err != nil {
		return nil, errors.Wrap(err, "parse mongos limit_memory")
	}

	return &MongosResult{
		MaxIncomingConnections: maxConns,
		RecommendedCPUMilli:    cpu,
		RecommendedMemoryBytes: mem,
	}, nil
}

// InjectMongosConfig adds the calculated net.maxIncomingConnections to the
// mongos configuration and reports whether the mongos resources are below the
// calculator's recommendation. A value the user set wins. When autoconfig
// does not apply it returns the configuration unchanged and a nil result.
func InjectMongosConfig(userConfig string, cr *psmdbv1.PerconaServerMongoDB) (string, *MongosResult, error) {
	ms := cr.Spec.Sharding.Mongos
	if !cr.Spec.Sharding.Enabled || ms == nil || !cr.AutoConfigEnabled(ms.AutoConfig) {
		return userConfig, nil, nil
	}

	res, err := calculateMongos(ms.AutoConfig.Connections, ms.AutoConfig.LoadType)
	if err != nil {
		return userConfig, nil, err
	}

	cpu, mem := psmdbv1.CPUAndMemory(ms.Resources)
	if !res.Overloaded && (cpu < res.RecommendedCPUMilli || mem < res.RecommendedMemoryBytes) {
		res.Undersized = fmt.Sprintf("mongos resources %dm CPU / %dMi memory are below the calculated %dm / %dMi for %d connections per mongos",
			cpu, mem>>20, res.RecommendedCPUMilli, res.RecommendedMemoryBytes>>20, ms.AutoConfig.Connections)
	}

	conf, err := setMaxIncomingConnections(userConfig, res.MaxIncomingConnections)
	if err != nil {
		return userConfig, nil, err
	}
	return conf, res, nil
}

// setMaxIncomingConnections sets net.maxIncomingConnections in a mongod or
// mongos configuration unless the configuration already sets it.
func setMaxIncomingConnections(conf string, n int) (string, error) {
	top := yaml.MapSlice{}
	if conf != "" {
		if err := yaml.Unmarshal([]byte(conf), &top); err != nil {
			return "", errors.Wrap(err, "parse configuration")
		}
	}

	netIdx := -1
	for i, item := range top {
		if item.Key == "net" {
			netIdx = i
			break
		}
	}
	if netIdx == -1 {
		top = append(top, yaml.MapItem{Key: "net", Value: yaml.MapSlice{}})
		netIdx = len(top) - 1
	}
	net, ok := top[netIdx].Value.(yaml.MapSlice)
	if !ok {
		return "", errors.New("configuration: net is not a map")
	}
	for _, item := range net {
		if item.Key == "maxIncomingConnections" {
			return conf, nil
		}
	}
	top[netIdx].Value = append(net, yaml.MapItem{Key: "maxIncomingConnections", Value: n})

	out, err := yaml.Marshal(top)
	if err != nil {
		return "", errors.Wrap(err, "marshal configuration")
	}
	return string(out), nil
}

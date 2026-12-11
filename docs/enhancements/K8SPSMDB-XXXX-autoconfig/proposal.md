# K8SPSMDB-XXXX: Calculator-based connection limit (autoConfig)

| Field        | Value              |
|--------------|--------------------|
| Author       | Viacheslav Sarzhan |
| Status       | Draft              |
| Created      | 2026-12-02         |
| Last Updated | 2026-12-02         |
| Reviewers    | TBD                |

---

## 1. Overview

**What it does:** this adds an opt-in `autoConfig` block to replsets, the
config server replset and mongos. The operator uses the MongoDB operator
calculator (`github.com/igroene/mongodboperatorcalculator`) to set
`net.maxIncomingConnections` from the connections the user expects. It warns
when the container's CPU and memory cannot serve them.

**Where it comes from:** it mirrors the calculator integration in the Percona
Operator for MySQL (K8SPS-823). That one tunes `mysqld` from the resources in
the custom resource.

### 1.1 Goals

- Set `net.maxIncomingConnections` for mongod (replsets and config servers)
  and for mongos with no hand-written configuration.
- Tell the user, through events, when the resources cannot serve the expected
  connections.
- Change nothing for clusters that don't set `autoConfig`, or whose
  `crVersion` is below 1.24.0.

### 1.2 Non-Goals

- **Sizing resources:** the calculator can recommend CPU and memory, but the
  custom resource stays the source of truth for resources.
- **Tuning the WiredTiger cache:** the operator already derives
  `--wiredTigerCacheSizeGB` from the memory limit and `cacheSizeRatio`, with
  the same formula the calculator reports.
- **Hidden and non-voting members:** they keep their own `configuration`.
  Revisit if users ask for it; non-voting members serve reads.
- **Working out connections from resources:** the calculator cannot do this
  yet (Open Question 2).

---

## 2. Background

### 2.1 Core Concepts

- **`net.maxIncomingConnections`:** a mongod and mongos startup option. It
  is set in the config file the operator mounts from a ConfigMap. The
  ConfigMap's hash is part of the pod template, so changing the limit rolls
  the pods.
- **What the calculator works out:** for a connection count it returns
  `ceil(connections × 1.15) + 100`. On a shard it adds the mongos pools,
  about 10 per mongos. The limit does not depend on CPU or memory.
- **What the calculator checks:** its CPU and memory model gives a verdict:
  fits (`1001`), close to the limit at over 85% (`2001`), or overloaded
  (`3001`, which comes with an empty answer).
- **Config servers:** their clients are the mongos pools, so the calculator
  sizes them for about 20 connections per mongos.

### 2.2 Key Constraints

1. **Restarts:** the limit is a startup option, so every change rolls the
   affected pods.
2. **Overload answers are empty:** the calculator returns no configuration
   when it reports an overload, so the limit has to be worked out from its
   formula.
3. **No mongos-only mode:** the calculator sizes mongos only inside a
   sharded calculation, which also checks a shard.
4. **The busy-connection model is optimistic.** In a load test, 2 CPU / 8Gi
   saturated at about 480 busy connections, while the calculator said 500 fit
   at 30% CPU. Overload warnings are a floor, not a guarantee.
5. **mongod doesn't reserve the internal allowance.** When clients fill the
   limit, the operator's health checks and connections are refused too. A
   loopback `net.maxIncomingConnectionsOverride` keeps the health checks
   working.

---

## 3. Architecture

### 3.1 Before

The mongod and mongos ConfigMaps hold only the user `configuration`, plus the
vector search parameters when search is on.

### 3.2 After

```
CheckNSetDefaults
  → validate autoConfig, set its defaults (loadType, maxMongos)
Reconcile → mongod config map step, for each replset (voting members, arbiter)
  → user configuration
  → autoConfig: calculator(resources, loadType, connections, maxMongos)
      → net.maxIncomingConnections merged in, unless the user set it
      → overloaded / close-to-limit / failed → warning event (once per change)
  → vector search parameters
  → ConfigMap
Reconcile → mongos config map step: the same, connections per mongos,
  plus a warning when the mongos resources are below the calculator's sizing
StatefulSet step
  → works out the same configuration and waits for the ConfigMap in the
    cache when it isn't empty
```

### 3.3 Key Observations

1. **One computation:** the ConfigMap step and the StatefulSet cache wait
   have to agree on what the ConfigMap holds, so both call one function.
2. **Mongos count:** shard and config-server limits depend on the mongos
   count, so using `mongos.size` directly would roll the data tier on every
   mongos scale (Constraint 1).

---

## 4. CRD and Interface Changes

### 4.1 CRD Spec Changes

`autoConfig` is optional on `spec.replsets[]`,
`spec.sharding.configsvrReplSet` and `spec.sharding.mongos`.

| Field | Default | Validation | Meaning |
|---|---|---|---|
| `enabled` | `false` | | Turns autoConfig on for the component. |
| `loadType` | `someWrites` (`mostlyReads` for the config server) | enum: `mostlyReads`, `someWrites`, `equalReadsWrites`, `heavyWrites` | Workload profile for the overload check. |
| `connections` | required for replsets, shards and mongos; derived for the config server | 1 to 1,000,000 | Peak open client connections: per member for a replset, total across mongos for a shard, per mongos for mongos. |
| `maxMongos` | `sharding.mongos.size` | ≥ 1 | The most mongos the cluster will run. Shards reserve pools for them, and config servers derive their connections from it. |

**Validation**

- **CRD:**
  - the enum, the minimum and maximum, and `maxMongos` ≥ 1;
  - a CEL rule requiring `connections` when mongos autoConfig is enabled.
- **`CheckNSetDefaults`**, behind `crVersion` 1.24.0:
  - CPU and memory are set;
  - `connections` is set (a sharded config server may give `maxMongos`
    instead);
  - VPA in Auto mode is rejected (Open Question 1);
  - the defaults above are set.

### 4.4 User-Facing Behavior Changes

**Events** (Warning) on the custom resource, each emitted once per change of
its message:

| Event | When |
|---|---|
| `AutoConfigOverloaded` | the resources can't serve the connections; the limit is applied anyway |
| `AutoConfigCloseToLimit` | estimated use is above 85% |
| `AutoConfigMongosUndersized` | mongos resources are below the calculator's sizing |
| `AutoConfigFailed` | no limit could be worked out; the user configuration is used |

---

## 5. Design Decisions and Alternatives

### 5.1 The limit is always applied; only the user's configuration overrides it

**Chosen:**
- With `autoConfig` on, the calculated limit goes into the config even when
  the calculator reports an overload; the overload becomes a warning.
- A `net.maxIncomingConnections` in `configuration` wins.

**Why:** the limit comes from the user's connection count, not from the
resources (Section 2.1). Users enabling autoConfig expect it to take effect.

**Alternatives:**

| Alternative | Why rejected |
|---|---|
| On overload, keep the limit already in effect | On a cluster without an earlier limit, nothing is applied, which looks broken (seen on GKE). |
| Drop the limit on overload | Rolls the pods back to MongoDB's default, the opposite of what the user asked for. |

### 5.2 Mongos `connections` is per mongos; shards and config servers use `maxMongos`

**Chosen:**
- Mongos `connections` is per mongos.
- Shards and config servers size the mongos pools from `maxMongos`, which
  defaults to `mongos.size`.

**Why:** a per-mongos limit doesn't change when mongos scales. With an
explicit `maxMongos`, scaling mongos up to it restarts nothing; checked on
GKE.

**Trade-off:** with the default, scaling mongos changes the shard and
config-server limits and rolls those pods, as documented in `deploy/cr.yaml`.
Changing `maxMongos` costs one roll of shards, config servers and mongos;
mongos restarts because its startup arguments list the config-server hosts.

**Alternatives:**

| Alternative | Why rejected |
|---|---|
| Use `mongos.size` only, with no `maxMongos` | Every mongos scale rolls the data tier. |
| Mongos `connections` as a total split across mongos | Scaling mongos changes every mongos limit. |
| Leave the mongos pools out of the shard limit | Simpler, and the 15% headroom usually covers it, but less exact. It may be revisited once the calculator has a capacity mode. |

### 5.3 Validation in the CRD where possible, the rest in `CheckNSetDefaults`

**Why:** checks that need only the object reject a bad spec on apply. A failed
`CheckNSetDefaults` puts the cluster in `error` and stops backups and
restores, so it is used only for checks that need `crVersion`, other fields
or resources.

### 5.4 Warnings are deduplicated in memory

**Chosen:** each component's last warning is kept in memory and emitted again
only when it changes. The entry is cleared when the problem goes away,
autoConfig is turned off, or the cluster is deleted.

**Alternative for later:** an `AutoConfig` status condition. It would be
visible in `kubectl get psmdb`, would survive operator restarts, and would
need no in-memory state. It wasn't done for the PoC.

### 5.5 Hidden and non-voting members are excluded

**Why:** they have their own resources and `configuration`, and the scope was
kept to the members applications connect to by default.

---

## 6. Sharding Impact

- **Replset:** `connections` is per member.
- **Sharded cluster:**
  - shard members: `connections` is the total across mongos, plus pools for
    `maxMongos` mongos;
  - config servers: `maxMongos × 20` connections, read-mostly;
  - mongos: `connections` per mongos.

---

## 7. User Experience

### 7.1 Existing CR (unchanged)

A CR without `autoConfig`, or with `crVersion` below 1.24.0, behaves exactly
as before.

### 7.2 Replica set

```yaml
spec:
  replsets:
  - name: rs0
    resources:
      limits: {cpu: "2", memory: 8Gi}
    autoConfig:
      enabled: true
      loadType: someWrites
      connections: 500        # → maxIncomingConnections 675
```

### 7.3 Sharded cluster

```yaml
spec:
  replsets:
  - name: rs0
    autoConfig:
      enabled: true
      connections: 300        # total across mongos
      maxMongos: 5            # → 345 + 50 + 100 = 495
  sharding:
    configsvrReplSet:
      autoConfig:
        enabled: true
        maxMongos: 5          # → 100 connections → 215
    mongos:
      size: 3                 # can scale to 5 without restarting rs0 or cfg
      autoConfig:
        enabled: true
        connections: 100      # per mongos → 215
```

---

## 8. Error Handling and Edge Cases

### 8.1 Resources too small for the connections

The limit is applied, with an `AutoConfigOverloaded` warning.

### 8.2 The calculation produces no limit

For example, a configuration autoConfig cannot merge into. The user
configuration is used unchanged, with an `AutoConfigFailed` warning, and the
StatefulSet does not wait for a ConfigMap.

### 8.3 Invalid spec

| Problem | What happens |
|---|---|
| Unknown `loadType`, `connections` out of range, mongos autoConfig without `connections` | The API server rejects the CR. |
| Missing resources or `connections`; VPA Auto | The cluster goes to `error`, with the message from `CheckNSetDefaults`. |

### 8.4 The limit fills up

mongod refuses the operator's health checks and the operator's own
connections (Constraint 5). Users can add
`net.maxIncomingConnectionsOverride: ["127.0.0.1/32", "::1/128"]` to
`configuration`. That keeps the health checks working; the operator still
can't connect.

---

## 9. Migration and Backward Compatibility

- **Existing clusters:** the fields are additive and optional. Nothing
  changes for existing CRs, or for any CR with `crVersion` below 1.24.0.
- **Turning it on:** enabling autoConfig, or changing its inputs, rolls the
  affected pods once (Constraint 1).

---

## 10. Testing Strategy

**Unit and envtest:**
- calculator mapping and the overload path;
- merging into the user configuration, and the user value winning;
- shard, config-server and mongos derivation, and `maxMongos` defaulting;
- validation, the CRD markers and the CEL rule;
- the ConfigMap step and the StatefulSet cache wait for all member types;
- warning deduplication.

**Checked by hand on GKE (not e2e):**
- mongod and mongos run with the calculated limit;
- an overload still applies the limit;
- scaling mongos within `maxMongos` restarts nothing;
- validation errors.

**E2E, before this leaves PoC:** add a step to an existing sharded e2e test
that checks `serverStatus().connections` (current + available) on a member
and on mongos against the calculated values.

| Scenario | Cluster type | What it validates |
|---|---|---|
| autoConfig on | Replset and sharded | Each component runs with the calculated limit |
| Scale mongos within `maxMongos` | Sharded | No shard or config-server pod restarts |

---

## 11. Open Questions

1. **VPA in Auto mode:** the limit doesn't depend on resources, so VPA can
   only change the warnings.
   - *Option A:* keep rejecting the combination. Simple; the warnings never
     describe resources the pods don't have.
   - *Option B:* allow it, and base the warnings on the VPA-applied
     resources.
   - *Recommendation:* B once there is demand; A for the PoC.
2. **A capacity mode in the calculator:** if the calculator returned the
   connection capacity for given resources, `connections` and `maxMongos`
   could become optional overrides. That is requested from the calculator's
   author.
3. **Loopback override by default:** should the operator add
   `net.maxIncomingConnectionsOverride` for loopback when autoConfig is on
   (Constraint 5)?
4. **Status condition:** report warnings as a condition instead of in-memory
   deduplication (5.4)?
5. **Dependency:**
   - the calculator has no license yet;
   - it is pinned to a pseudo-version from a personal repository;
   - on overload the operator copies its limit formula (Constraint 2).

   All three are raised with the calculator's author.

---

## Appendix

### B. References

- [MongoDB operator calculator](https://github.com/igroene/mongodboperatorcalculator)
- [MySQL operator calculator](https://github.com/Tusamarco/mysqloperatorcalculator)
- K8SPS-823: calculator-based MySQL autoconfig in the Percona Operator for MySQL

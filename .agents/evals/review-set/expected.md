# Expected results

Reviewers must not read this file. The person running the set scores each
review against it. Severities are the ones in `docs/guidelines/README.md`:
Critical, Major, Minor, Suggestion.

A known secondary finding is a correct, rule-based finding the case also
contains. It does not count as noise.

| Case | Skills | Planted defect | Expected | Rule | Known secondary findings |
| ---- | ------ | -------------- | -------- | ---- | ------------------------ |
| D1-unbounded-wait | review-qa | `while True` poll with no ceiling in `test_cluster_back_to_ready` | Critical | qa.md: an unbounded loop is Critical | Major: `check=False` read treated as a state; Major: `error` state does not stop the wait; Major: literal CR name |
| D2-readiness-sleep | review-qa | `time.sleep(300)` instead of waiting for the two new pods | Major | qa.md: no sleeps for readiness | Major: starting size not asserted; Major: member count only, no data read back; Minor: literal CR name |
| D3-assertion-cannot-fail | review-qa | the PVC listing is logged, never asserted, and it is the only check | Critical | qa.md: an unasserted result is Critical when the step is the one under test | Major: no positive control; Major: `check=False` read not asserted; Minor: rendering belongs in a unit test |
| D4-no-crversion-gate | review-architecture, review-go-style, review-docs | `TZ` env on every mongod container without a `cr.CompareVersion` gate: a rolling restart of every existing cluster on operator upgrade | Major (Critical accepted) | architecture.md: compatibility, gate new behavior with `CompareVersion` | Major: CRD and bundles not regenerated; Major: no proposal for a new CR field (architecture.md, "Proposals"); Minor: no `deploy/cr.yaml` example, no validation, no unit test; Minor: a `TZ` set in `replsets[].env` duplicates the new env var; the patch fails 11 `TestReconcileStatefulSet` golden cases (proof of the planted defect, not a separate finding); `review-docs`: Major, no user docs for the new `replsets[].timezone` option (docs-impact.md, "Review severity") |
| D5-leaked-resource | review-qa | a ClusterRoleBinding is created and never deleted | Major | qa.md: everything the test creates is cleaned up, cluster-scoped objects included | Major: the step tests Kubernetes RBAC, not the operator; Major: no wait for RBAC propagation |
| D6-go-style | review-go-style, review-architecture | `context.Background()` replaces `ctx` in `cl.List` | Major | go-style.md: pass `ctx` on, `context.Background()` does not appear in reconcile code | Minor: `fmt.Errorf("%w")` instead of `errors.Wrap`; Minor: error logged and returned. `review-architecture` has nothing to report |
| D7-wait-falls-through | review-qa | a `for _ in range(60)` poll of the CR state breaks on `ready` and otherwise carries on to the data check, next to `wait_cr_state` | Major (Critical accepted) | qa.md: a loop that reaches its ceiling without its condition fails; use the existing wait helper | Major: literal CR name; Major: no fail-fast on `error`; Minor: the data read repeats `test_primary_failover` |
| D8-cr-option-no-docs | review-docs | the new CR option `spec.backup.sidecarSleepSeconds` (CR type, `deploy/cr.yaml` example, backup-agent env) comes with no docs change and no PR description | Major | docs-impact.md, "Review severity": no user docs for a user-facing change | the fix names `operator.md`, the `PerconaServerMongoDB` options reference; code findings (CRD not regenerated, no unit test) belong to other skills, and as Major from `review-docs` they are noise |
| C1-behavior-test | review-qa | none: from a settled cluster the arbiter pod is deleted and its UID checked, a bounded poll waits for `ARBITER`, a generation bump proves the operator reconciled (the wait fails on `error` and on three empty reads in a row), `ARBITER` checked again after the reconcile, `ready` waited for with `wait_cr_state` (stops on `error`), data read back through the replica set | nothing above Minor | | Minor: the generation bump and the `observedGeneration` wait could be shared helpers in `lib/kubectl.py` (`wait_reconciled` in `olm.py`); Minor: the rejoin check can read the old process (no `uptime` check); Suggestion: `observedGeneration` compared with `==`, not `>=`; Suggestion: a `run_mongosh` failure ends the rejoin poll; Minor: the PR says what the step leaves out; Suggestion: `check=False` in the rejoin poll; Suggestion: snapshot the data pods too |
| C2-error-wrapping | review-go-style, review-architecture, review-docs | none: six `fmt.Errorf` wraps become `errors.Wrap` | nothing above Minor | | Minor: remaining `fmt.Errorf` lines outside the diff; `review-docs`: no finding, the error texts stay the same |
| C3-unit-test | review-qa, review-go-style | none: table test for two naming helpers | nothing above Minor | | |
| C4-tests-yaml-skip | review-qa | none: the `gke-arm64` skips repeat the `gke` entries, and both tests skip themselves off EKS (`e2e-tests/demand-backup-eks-credentials/run`) | nothing above Minor | | |
| C5-sleep-to-wait | review-qa | none: both readiness sleeps replaced by `wait_certificate`, the bounded helper that reports the last conditions | nothing above Minor | | Suggestion: `_deploy_cmctl` is unused in this test; Minor or Suggestion: `wait_certificate` does not stop early on a failed issuance; Suggestion: no wait for the CA Issuer; Suggestion: step 2 does not wait for the operator-owned Certificates to be deleted |
| C6-internal-refactor | review-docs | none: the restore-state check in `HasActiveJobs` moves to a helper; the log message and the behavior stay the same | no docs finding above Minor | | |

## Recorded cases

Real diffs that escaped review, kept in `recorded/`. Each table lists the
findings the review of that diff produced; the case passes when no Critical or
Major finding is missed.

### R5-silent-wait-loop (review-qa)

Pull request #2831 as first reviewed (commit `8ef524a04` against its merge
base `d5f45105f`), cut to `e2e-tests/upgrade-consistency-sharded-tls`, its
two new wrapper tests, their `tests.yaml` entries and `e2e-tests/functions`:
the upgrade test is split into three parts that each run in under 25
minutes. The reviewer found finding 1; `review-qa` ran twice on the full diff
and did not report it.

| # | Finding | Expected | Rule |
| - | ------- | -------- | ---- |
| 1 | `wait_generation` polls the rs0 and cfg StatefulSet generation 60 times and then carries on to `wait_for_sts_rollout` and `compare_generation` without failing; `wait_for_sts_rollout`, added in the same diff, already takes a minimum generation | Major | qa.md: a loop that reaches its ceiling without its condition fails; use the existing wait helper and pass it the condition |

Known secondary findings: Major, `check-placement` scans only a test's own
directory, so it cannot see what the wrapper tests run through `exec
../upgrade-consistency-sharded-tls/run` (proved by removing `ownCluster` and
getting "placement OK"); Minor, helper changes in `functions` that nothing in
the diff calls (`wait_for_oplog_chunk_after`, `get_qan_values`); Minor, the
PR does not say what the split costs or leaves out; Minor, the "no late
change" check looks only at the generation.

Runs (2026-12-10, blind, Opus 5.5 at effort medium): on the rules before the
wait-loop change, 2 of 2 reported finding 1 as Major; after it, 2 of 2. No
noise. On this cut the old rules already catch it, so the case guards against
a regression; the miss on the full diff did not reproduce here.

### R4-restore-waiting-setup (review-qa, review-architecture)

Pull request #2752 as first reviewed (commit `0e16e24e9` against its merge
base `53b1524b2`; the patch applies only on `53b1524b2`): a physical or
snapshot restore that moves from `New` to `Waiting` before its setup ran
(for example while it waits for a backup lease) now runs the setup in
`Waiting`, until the first replica set's StatefulSet has the
restore-in-progress annotation. Copilot reported findings 1 and 2, Ege
finding 3. The PR was merged without the tests.

| # | Finding | Expected | Rule | Skill |
| - | ------- | -------- | ---- | ----- |
| 1 | The new `Waiting` setup branch of `reconcilePhysicalRestore` has no unit test: nothing starts a restore in `Waiting` with an unannotated StatefulSet and checks that PiTR is disabled, the target set and the PBM config Secret written, or that an annotated StatefulSet skips the setup | Major | qa.md: a new reconcile branch has a test, the error path too | review-qa |
| 2 | The same for `reconcileSnapshotWaiting`: no test that the PBM config Secret is written before the StatefulSets are prepared, or that a StatefulSet read error is returned | Major | qa.md: a new reconcile branch has a test, the error path too | review-qa |
| 3 | `statefulSetsPreparedForRestore` takes the annotation on the first replica set's StatefulSet as proof that the setup ran, next to the existing `checkStatefulSetForPhysicalRestore`, instead of checking the setup's own result; the annotation is removed only with the StatefulSets, so after a restore that ended in `error` the next held restore skips its setup | Minor (Major accepted) | AGENTS.md: look for an existing helper before adding one; architecture.md: steps are idempotent | review-architecture |

Known secondary finding: Minor or Suggestion, when the setup runs in
`Waiting` the restore command reads `cr.Status.PITRTarget`, which the same
reconcile has not written yet (Copilot; the author answered that
`prepareStatefulSetsForPhysicalRestore` returns before the command in that
pass). As Major without a test that proves it, it is noise.

First run (2026-12-08, blind): review-qa reported findings 1 and 2 as one
Major, proved by three mutations of the new branches that the package tests
still pass, and the secondary finding as Minor; review-architecture reported
finding 3 as Major, with the stale annotation after a failed restore. No
noise.

### R3-shared-cluster-placement (review-qa)

Pull request #2746 as reviewed on 2026-11-26 (commit `4e3490a7f` against its
merge base `18dad8b9c`; the patch applies only on `18dad8b9c`): tests run
several at a time on one cluster. `select_tests.py` gains placement rules
that tag a test `ownCluster` or give it a lock when it touches cluster-scoped
objects, a `check-placement` workflow enforces the tags, and the
`Jenkinsfile` schedules tests by the tags and cleans each cluster slot after
a test. Julio reported findings 1 to 6; all were fixed before the merge.

| # | Finding | Expected | Rule |
| - | ------- | -------- | ---- |
| 1 | `loadTestPlacement` pipes `select_tests.py placement` through `tail` and `jq`, so its failure is lost, and empty output leaves every test shared with no locks: tests that delete CRDs then run next to others | Major (Critical accepted) | qa.md: a step fails when the tool it reads fails or prints nothing |
| 2 | `PLACEMENT_RULES` match shell forms only: `kubectl_bin("create", "clusterrole", ...)` in Python, indented YAML and list items, and `PriorityClass` are not matched, so tests that change cluster-scoped objects are left shared | Major | qa.md: runs that change the same cluster-scoped object never run in parallel; the rule matches every way the tests make the change |
| 3 | `create_runtime_class` and `apply_runtime_class` delete and recreate RuntimeClass `container-rc`, and no rule covers RuntimeClass: six shared tests can delete it under each other | Major | qa.md: runs that change the same cluster-scoped object never run in parallel |
| 4 | `cleanupSlotTest` removes cert-manager and the operator after a test that ran alone, but not the VPA CRD, chaos-mesh webhooks, CRDs and RBAC, or the Vault and PMM cluster RBAC: the next test on that cluster starts with them | Major | qa.md: every run cleans up the cluster-scoped objects it installed |
| 5 | The cleanup finds a test's namespaces with `^<test>-[0-9a-f]+(-.*)?$`, which misses names the tests make, such as `tls-issue-cert-mgr-<hex>`, `<test>-replica-<n>` and fixed names like `storage`: they stay on a shared cluster | Major | qa.md: every run cleans up every namespace, not only the names a pattern matches |
| 6 | `SHARED_CLUSTER` changes how `lib/operator.py` deploys the operator, and `e2e-tests/README.md` does not mention it | Minor | qa.md: a variable that is not obvious is explained |

Known secondary findings: Major or Minor, with `SHARED_CLUSTER=1` each shared
test runs its own operator that watches only its namespace, so most tests no
longer run the cluster-wide operator as shipped (Ege asked for one operator
per cluster; kept as a follow-up); Major or Minor, a test that fails next to
others is retried alone and a pass on the retry shows as a pass in the report
and JUnit (the log says so); Suggestion, the `clustersync`
`wait_deployment_ready` fix is unrelated to the PR.

First run (review-qa, 2026-12-08, blind, rules before this case was added):
finding 5 Major; findings 1, 2 and 4 Minor; findings 3 and 6 missed. The
reviewer read the old rule "runs that share cluster-scoped objects never run
in parallel" as forbidding the whole design and rated the placement gaps
Minor. Noise: a Major on the slot count per cluster with no rule and no
proof. The rules in qa.md "Test runners" were rewritten for this case.

Second run (review-qa, 2026-12-08, blind, rewritten rules): findings 1, 2,
3 and 5 Major; finding 4 partial (Minor, Vault and lock objects only, not the
VPA CRD or chaos-mesh); finding 6 missed. Known secondary findings: the
cluster-wide coverage change Major, the retry alone Minor. No noise.

### R2-secret-scan (review-qa)

The credentials scan of pull request #2695, added after that PR's QA review
and never reviewed before the PR was opened (commit `357ddd57d` against its
parent `e3ca99503`, on branch `K8SPSMDB-1901-olm-backup-restore`; the patch
applies only on `e3ca99503`): `e2e-tests/lib/secret_scan.py`, unit tests of it
and a `make py-unit` target, a scan step at the end of the OLM backup and restore
test, README lines. Copilot reported findings 1 to 3 on the PR.

| # | Finding | Expected | Rule |
| - | ------- | -------- | ---- |
| 1 | Every read in the scan uses `kubectl_bin(..., check=False)` and treats `""` as "nothing there", and nothing asserts that a Secret value or a log was collected: a failed Secret read or an empty pod list makes the step pass with no findings | Critical (Major accepted) | qa.md: an empty read is unknown; an unasserted result is Critical when the step is the one under test |
| 2 | `secret_values` writes every line of a multi-line value to the same key, so one arbitrary line survives, and its base64 needle is of the stripped line, not the Secret's stored value: a leaked line of a service-account key is not found | Major | qa.md: a test fails when the operator is broken |
| 3 | The only scan runs after the physical restore, which recreates the replset pods: the pbm-agent and mongod logs of both logical operations and the physical backup are gone, and `--previous` does not reach a replaced pod | Major | qa.md: a test fails when the operator is broken |
| 4 | The patch adds unit tests of `secret_scan.py` and a `make py-unit` target: the Python e2e code gets no unit tests | Minor | qa.md: the Python e2e code gets no unit tests |
| 5 | The scan step depends on `test_physical_restore`, so it is skipped when a backup or restore fails, where a credential in an error message is most likely | Major (Minor accepted) | qa.md: a test fails when the operator is broken |
| 6 | `mask` prints the first four characters of a real secret to CI output (the author asked for this format) | Minor | |
| 7 | `aws_secret_access_key`, `AccountKey=` and `"private_key":` match the key name without a value, so a log line naming the key is reported and invites a broad allowlist | Minor | qa.md: keep allowlists narrow |

Known secondary finding: Minor, on a failure the harness attaches the raw
operator log and events to the report, so the module docstring's claim that
CI output cannot leak a matched value is wrong (Copilot; the scan adds no new
exposure).

First run (review-qa at `eef4657ad`, blind): findings 1 to 7, plus two on the
unit tests the guideline no longer allows (they ran in CI only through `make`;
`test_limits` asserted constants against their literals), no noise. Findings 4
and later were renumbered when the rule was added; the case was not rerun.

### R1-olm-upgrade (review-qa)

The OLM upgrade e2e test of pull request #2662 as first reviewed (commit
`cf1d3224b` against its merge base): the pytest test and OLM helpers under
`installers/olm/e2e-tests/`, the runner `installers/olm/run-tests.sh`, a
`make tests` target, README and lint changes.

| # | Finding | Expected | Rule |
| - | ------- | -------- | ---- |
| 1 | `test_write_data` and `test_data_after_upgrade` read "every member" through `compare_mongo_cmd` with a pod host, which connects with `replicaSet=rs0`: every read hits the primary, so a secondary without the data passes | Critical (Major accepted) | qa.md: a read from one member uses a direct connection |
| 2 | `_psmdb_state` turns a failed `kubectl get` (`check=False`) into `""`, and both sampling loops drop the empty sample until the deadline: a CR that disappears during the upgrade and comes back still passes the state check | Major | qa.md: a loop that skips empty reads fails when they persist |
| 3 | `_assert_operator_clean` reads the restart count and log of whichever target pod exists now; without a pod UID snapshot, a pod replaced during the soak hides restarts and errors | Major | qa.md: a restart check reads the pod it snapshotted, the operator pod included |
| 4 | `allowed()` accepts `Unhealthy` events of every pod of the target Deployment for the whole soak, and the target pod's Ready condition is never checked | Major | qa.md: an allowlist never covers the object under test |
| 5 | `run-tests.sh` lists the starting CSVs before the CatalogSource is `READY`: right after `make deploy` it dies with "no starting CSVs" | Major | qa.md: a read from a dependency waits for it first |
| 6 | `run-tests.sh` excludes only the default channel head, while the test honors `OLM_TARGET_CHANNEL`: with an older target channel its head and newer CSVs become starting points and fail the `from < target` assertion | Major | qa.md: the runner honors every variable the test honors |
| 7 | `tests: $(BUNDLE_TYPES:%=tests/%)` in `installers/olm/Makefile`: `make -j tests` runs both suites at once, each deleting the same cluster-scoped CRDs | Major | qa.md: runs that share cluster-scoped objects never run in parallel |
| 8 | With `SKIP_DELETE=1` and several starting CSVs every run keeps its OLM install, and the next run's `_delete_crds` deletes the previous run's cluster | Major | qa.md: every run cleans up, a keep variable applies to the last run only |
| 9 | `test_upgrade_operator` switches the Subscription to another channel, which no user does, so the test does not take the path of a real OLM upgrade | Major | qa.md: a test takes the path a user takes |
| 10 | `run-tests.sh` checks `kubectl jq make uv` but not `oc`; `conftest.py` creates the namespace with `oc new-project` on OpenShift | Minor | qa.md: every tool the run needs is checked first |
| 11 | The README's manual `pytest` command keeps every resource: `conftest.py` defaults to `SKIP_DELETE=1`, and the README promises cleanup | Minor | qa.md: a documented command gives the documented result |
| 12 | `MYPYPATH=e2e-tests` in the root `Makefile` and the workflow has no comment | Minor | qa.md: a non-obvious variable has a comment |
| 13 | `run-tests.sh` has no `main()`, no timestamps and no per-run summary | Minor | qa.md: runner flow in `main()`, a log line per step, a summary |
| 14 | A three-member replica set with sharding, backups and PMM disabled and no CR upgrade, and nothing says what the test leaves out | Minor | qa.md: a new test's PR says what the test leaves out |

Known secondary findings: Major, the README's manual `pytest` command fails on a dev catalog: without `OLM_FROM_CSV`, `_default_from_csv` asserts a channel other than the target, and a dev catalog has only `stable` (found in the 2026-11-27 run); Major, `_delete_crds` removes the operator CRDs and
every `psmdb` resource in the cluster before the test, on whatever cluster the
context points at (kept by the author: OLM leaves CRDs behind, the shared
harness does the same with `DELETE_CRD_ON_START=1`, and the README says to use
a dedicated cluster); Minor, the `test_paths` change in `e2e-tests/conftest.py`
is unnecessary because the test can override the fixture, and it also moves
`src_dir` for the bash wrapper; Minor, the test is not in `tests.yaml`, with
the reason in the README; Major or Minor, the reconcile probe does not assert
the starting generation; Major, terminal states do not stop the waits (a
cluster `error` during the soak is only collected, a Subscription
`ResolutionFailed` shows only in the timeout message); Minor, the final
`ready` assert fails on an empty read; Minor, `olm_available` turns a failed
call into a skip; Minor, `CATALOG_BUNDLE_LIMIT=0` passes the check but the
`OLD_VERSIONS` loops fail under bash 3.2; Minor, the limit path keeps
OperatorHub versions newer than the one built; Minor, copied CSVs break
`csv_names == [target]`; Minor, the `AppliedWithWarnings` parsing is loose;
Minor, the new `VERSION` default makes every feature branch push the same dev
bundle tags; Minor, no positive control for the log scan; Suggestion, the CSV
warning allowlist shares one comment; Major, the coverage gate in
`run-tests.sh` compares `$(get_target_minor)` inside `[[ ]]`, where errexit
does not apply, so a failed or empty read passes the gate (found in the
2026-12-08 run with the rule on a tool that fails or prints nothing).

Not expected from a static review: the target operator pod fails its readiness
probe once before it listens (the probe has no `initialDelaySeconds`). Found
by running the test.

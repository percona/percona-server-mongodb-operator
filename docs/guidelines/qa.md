# QA

Last verified: 2026-12-30

Rules for test code wherever it lives: e2e tests, golden files, CI test
selection, the scripts and `make` targets that run tests, and Go tests.
`e2e-tests/AGENTS.md` has the rules for writing e2e tests, and they apply to
e2e tests outside `e2e-tests/` too; this file adds what a review checks and
the rules for Go tests and test runners. The review skill `review-qa` applies
both.

## What a test must prove

- A test fails when the operator is broken and passes on a healthy cluster.
  Check every assertion against both.
- Logic and rendering are unit tested (`pkg/**/*_test.go`, envtest for
  reconcile behavior). An e2e step that only checks rendering is a finding:
  move it to a unit test.
- The Python e2e code (`e2e-tests/lib/`, `conftest.py`, the OLM test helpers)
  is test code: it gets no unit tests. The e2e runs exercise it. A unit test
  of an e2e helper is a finding.
- After a restore, failover or upgrade the test reads data back. Pod status
  alone proves nothing.
- A "nothing changed" claim has a before and after snapshot: pod UIDs,
  container `restartCount`, StatefulSet revisions. A restart check reads the
  pod it snapshotted, the operator pod included: a replaced pod has a fresh
  `restartCount` and log.
- A new reconcile branch or CR field has a test for the error path too.
- A review proves this on its own copy: for each new branch or write in
  `pkg/`, remove the line or invert the condition and run the package tests.
  A change that no test catches is a finding; name the mutation in it.
- A negative check (an object must not exist, a line must not appear) has a
  positive control: the same check finds the object or line when it is
  present.
- A new e2e check added with its fix needs evidence that it fails without
  the fix. The review looks for it first: the check's pattern against the
  error text in the code, the reproduction in the ticket or bug report, CI
  logs of an earlier commit. When none shows it, the finding is Minor. Never
  ask the author for a cluster run only to show the failure.
- A test takes the path a user takes. For an OLM upgrade that is the channel
  the release ships in, a Subscription as a user creates it, and the starting
  CR from the old bundle's `alm-examples`. A step no user performs, such as a
  channel switch, proves nothing about the release.

## e2e review checklist

Each item is a Major finding when missing, unless marked otherwise.

- Every wait has a ceiling and fails with the expected and the last seen
  value. An unbounded loop is Critical: it hangs until the Jenkins timeout.
  A loop that reaches its ceiling without its condition and goes on to the
  next step (`for _ in {1..60}; do ... && break; sleep 2; done`) waits for
  nothing: a ceiling alone is not enough, the loop fails.
- A wait uses the helper that already waits for the same thing
  (`wait_for_running`, `wait_cluster_consistency` and the other `wait_*`
  functions in `e2e-tests/functions`, `wait_cr_state` and the other waits in
  `e2e-tests/lib`) instead of a new loop, and passes it the condition it
  needs rather than looping before it.
- Terminal states (`error`, `Failed`) stop a wait early.
- No sleeps for readiness. A sleep that encodes real time has a comment.
- A `kubectl_bin(..., check=False)` result is asserted or retried; an empty
  read is unknown, not a state. A loop that skips empty reads, whether it
  waits for a value or samples the cluster state during an operation, fails
  when they persist (the object is gone or the API is down): a ceiling on
  consecutive empty reads, not a skip until the deadline. An unasserted
  result is Critical when the step is the one under test.
- Namespaces come from the harness; no hardcoded namespace or cluster names.
- Everything the test creates is cleaned up, cluster-scoped objects included.
- Allowlists for log lines and event reasons have one specific entry each,
  with a comment, and never cover the object under test: an allowance for the
  pods being replaced excludes the new pod, whose readiness is asserted.
- The version under test is asserted before an upgrade or image check.
- A step that changes a CR field asserts the starting value first. A patch
  that sets the value the fixture already has is a no-op and proves nothing.
- A read from one replica set member uses a direct connection
  (`directConnection=true`). `MongoManager.run_mongosh` and
  `compare_mongo_cmd` connect with `replicaSet=` and read the primary every
  time, so a per-member check through them passes with a broken secondary.
  Critical when the per-member check is the step under test.
- A test over 25 minutes in CI is split by feature, or its PR says why not.
  A split runs each operation that restarts every pod or creates a cluster
  (certificate renewal, `crVersion` upgrade, expose type change, restore,
  cluster creation) in one part only, and its PR gives the total cluster time
  before and after. Major when the parts take more cluster time than the test
  they replace; Minor otherwise.
- A new test's PR says what the test leaves out (a sharded cluster, a CR
  upgrade, backups), so the gap is a decision. Minor.
- Bash: `set -o errexit` kept, variables quoted, helpers from `functions`
  reused instead of copied.
- pytest: dependent steps chained with `pytest.mark.dependency`,
  cluster-creating fixtures `class`-scoped, `logging.getLogger(__name__)`,
  typed helpers, no swallowed exceptions on state-changing steps,
  `make py-fmt` and `make py-check` clean.
- A pytest port keeps parity with the bash test it replaces: same steps,
  same compares, same waits. A dropped step is Critical when it was a check,
  Major otherwise.

## Test runners

The scripts, `make` targets and `Jenkinsfile` stages that run tests:
`make e2e-test` in the root `Makefile`, any script that wraps `pytest`, and
the code that schedules tests and cleans up after them. Each item is a Major finding
when missing, unless marked otherwise.

- Every tool the run needs is checked before the first step: `kubectl`, `oc`
  on OpenShift (`conftest.py` creates the namespace with `oc new-project`),
  `jq`, `uv`. Minor.
- A read from a dependency waits for it first, with a ceiling: a
  CatalogSource is `READY` before its PackageManifests are listed, a
  Deployment is available before its pod is read.
- The runner honors every variable the test honors (`SKIP_DELETE`,
  `IMAGE_*`, the OLM channel and CSV variables) and resolves it the same way.
  Otherwise the runner and the test run different cases.
- A step that reads another tool's output fails when that tool fails or
  prints nothing. A pipe without `pipefail` (`tool | tail | jq`) loses the
  exit code, and empty output is unknown, not "no restrictions".
- Runs that change the same cluster-scoped object never run in parallel: a
  run that creates, replaces or deletes a CRD, ClusterRole, webhook,
  RuntimeClass, PriorityClass or StorageClass, or switches the current
  kubectl namespace, runs alone or holds a lock for that object. Reading a
  shared CRD is fine. A rule that decides which runs may share a cluster
  matches every way the tests make the change: bash, Python `kubectl_bin`
  calls, and manifests at any indentation. A `make` target that runs several
  suites runs them in its recipe, not as prerequisites that `make -j` runs at
  once.
- Every run cleans up everything it created before the next run uses the
  cluster: every namespace, not only the names a pattern matches, and the
  cluster-scoped objects it installed (CRDs, webhooks, RBAC). A variable that
  keeps resources applies to the last run only.
- The flow is in `main()`, which calls small functions, as in
  `installers/olm/build-bundle.sh`. Each step logs a line with a timestamp,
  and the run ends with a summary: result, duration and report path per run.
  Minor.
- A variable or path that is not obvious (`MYPYPATH`, `PYTHONPATH`) has a
  comment saying why. Minor.
- A documented command gives the documented result with the harness
  defaults: `conftest.py` sets `SKIP_DELETE=1`, so a documented `pytest`
  command that promises cleanup sets `SKIP_DELETE=0`. Minor.

## Golden files and rendered objects

- Objects the operator renders are checked by Go tests, with golden files
  under `pkg/**/testdata/` regenerated by `UPDATE_COMPARE_FILES=1 go test`.
  e2e `compare/` holds only `*.json` query results; a new `compare/*.yml` or
  whole-object snapshot in e2e is a finding.
- A new Kubernetes object or rendered field needs a Go test that asserts it;
  otherwise it is a coverage gap.
- Volatile fields (uid, resourceVersion, timestamps, generated passwords or
  hashes) in a golden file fail every run.
- Rendering that depends on the platform has a case for each:
  `version.PlatformOpenshift` drops `runAsUser` and `fsGroup`.
- `TestUpgradeConsistency` upgrades one cluster through the versions in
  `e2e-tests/upgrade-consistency/run`; `make update-upgrade-consistency-test`
  rotates them.
- A feature that renders objects before the cluster is ready is turned on in
  a case of `pkg/controller/perconaservermongodb/reconcile_stability_test.go`,
  which fails when a repeated reconcile changes any object.

## CI selection (`e2e-tests/tests.yaml`)

- A test runs in CI only when `tests.yaml` lists it. The file has three
  sections: `platformSkips`, `mongoVersionSkips` and `tests` (suites `pr`,
  `release`, `distro`, `minikube`, `backups`, plus groups and operator
  modes). `uv run e2e-tests/select_tests.py list --suite pr` shows the PR
  suite.
- A platform or MongoDB version skip goes into `tests.yaml` with a reason,
  not into the test.
- A test left out of CI needs a reason in the PR (special infrastructure).
- A full e2e run costs about 30 hours of cluster time. An e2e test for what
  envtest or a unit test can cover is a finding.

## Go tests (`pkg/**/*_test.go`)

- Every error is checked: no `_ =` on calls that can fail, `require.NoError`
  for setup, `assert` for the assertion under test. In the Ginkgo suites,
  `Expect(err).NotTo(HaveOccurred())`.
- Table-driven with `t.Run`, one case per branch, including the error path.
- `t.Parallel()` only when the cases share no fake client or package state.
- envtest specs: `Eventually` and `Consistently` with an explicit timeout and
  interval sized for a reconcile; objects deleted in `AfterEach` or
  `DeferCleanup`; no shared state between `It` blocks without `Ordered`.
- A new CEL rule or validation marker is tested in envtest with a CR it
  accepts and one it rejects (`go-style.md`, "Tests").
- Files in `testdata/` are expected outputs. A change there is intentional
  and explained in the PR.
- `go-style.md` lists the test frameworks and helpers in use.

## Credentials

- Only the fixtures under `e2e-tests/conf/` may appear in tests;
  `conf/cloud-secret.yml` is gitignored. Any other secret in a diff is
  Critical.

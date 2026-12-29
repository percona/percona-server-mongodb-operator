# End-to-end tests: notes for coding agents

Read the root [`AGENTS.md`](../AGENTS.md) first. These rules cover
`e2e-tests/`. Setup and tool installation are in [`README.md`](README.md).

## Layout

- One directory per test: `e2e-tests/<name>/`. A test is either a bash script
  `run` (shared helpers in `e2e-tests/functions`) or a pytest file
  `test_<name>.py` (fixtures in `conftest.py`, helpers in `lib/`). The suite
  is being ported from bash to pytest; follow the existing pytest tests.
- `make e2e-test TEST=<name>` runs one test. It prefers `test_*.py` and falls
  back to the bash `run` through `test_pytest_wrapper.py`.
- Expected query results live in `<name>/compare/*.json`. Kubernetes objects
  the operator renders are checked by unit tests, not by e2e.
- CI picks tests from `tests.yaml` (suites `pr`, `release`, `distro`,
  `minikube`, `backups`, plus platform and MongoDB version skips), listed with
  `uv run e2e-tests/select_tests.py list --suite pr`. A test directory that is
  not in `tests.yaml` never runs in CI. Leaving it out is right only for a test
  that needs special infrastructure; say so in the PR.
- CI can run several tests on one cluster. A test that changes anything outside
  its own namespaces (CRDs, cert-manager, Vault, ClusterRoles, nodes,
  StorageClasses) needs `ownCluster: true` or `locks: [...]` in `tests.yaml`;
  the notes above `tests:` explain both. `uv run e2e-tests/select_tests.py
  check-placement` prints the tag a test needs, and a PR check runs it.
- The check finds cluster-wide actions by pattern, including helper names such
  as `deploy_cert_manager`. A new helper in `functions` or `lib/` that changes
  anything outside the test namespace needs a matching rule in
  `PLACEMENT_RULES` (`select_tests.py`) in the same PR.
- Many tests run at the same time on one CI machine. Write local files into a
  `mktemp -d` directory, never to a fixed path such as `/tmp/s3-cert.pem`.
- Keep a test under 25 minutes in CI, so the PR check can spread the tests
  over its clusters. Most of a long test's time goes to a few operations that
  restart every pod or create a cluster: a certificate renewal, a `crVersion`
  upgrade that changes the StatefulSets, an expose type change, a restore, a
  new or recreated cluster. A renewal or an upgrade rollout takes about
  6 minutes on a sharded cluster.
- Split a longer test by feature, so each part runs each of these operations
  once, and start a part at the state it needs (create the cluster at that
  version) instead of repeating another part's steps. Compare the total
  cluster time before and after, not only the longest test. Example: the
  sharded upgrade test became `upgrade-consistency-sharded` (upgrades) and
  `upgrade-minor-sharded-tls` (certificate renewals): 22 minutes at most and
  39 cluster-minutes, where three parts that each repeated the renewals took
  78.
- Each part has its own cluster and its own directory with its own test
  code, not a call into another test's `run`. Write a new part in pytest,
  also when it splits a bash test, with shared steps in `lib/` and its own
  copies of the conf and compare files it reads. Older bash parts such as
  `pitr-backup-source` still start a shared `run` through `E2E_TEST_PART`;
  do not add new ones.

## Running locally

- Tests create nothing but namespaces: they use the current kubectl context.
  Check `kubectl config current-context` before every run.
- Harness defaults (`conftest.py`): `SKIP_DELETE=1` keeps namespaces after a
  run, and `DELETE_CRD_ON_START=1` deletes the operator CRDs before one, which
  removes every PerconaServerMongoDB in the cluster. Use a dedicated cluster.
- Images default to `perconalab/...:<branch>` and `main-*`; override with
  `IMAGE`, `IMAGE_MONGOD` and the other `IMAGE_*` variables.
- Cloud backup tests need `conf/cloud-secret.yml` (gitignored). Without it,
  `SKIP_BACKUPS_TO_AWS_GCP_AZURE` is set and those steps are skipped.
- OpenShift on macOS: right after an install, the system resolver can cache
  "no such host" for the new API name, while `dig` resolves it. Go tools
  (kubectl, oc, openshift-install) skip that cache with `GODEBUG=netdns=go`.

## Rules for test code

A test is useful only if it fails when the operator is broken. Review every
check against that.

- **Do not assert in e2e what a unit test can check.** Pure logic and
  rendering (how a CR field becomes a StatefulSet, Service or container spec,
  defaults, validation, version parsing) belong in Go unit tests
  (`pkg/**/*_test.go`, envtest for reconcile logic), which run in seconds. A
  full e2e run takes about 30 hours of test time on 15 GKE clusters. Keep e2e
  for what needs a real cluster: MongoDB behavior, data, backups and restores,
  upgrades, failover, networking, and integration with Kubernetes and external
  systems. Do not snapshot whole objects in e2e: a new rendering gets a unit
  test that asserts the rendered fields. When an e2e step must prove the
  operator acted on the cluster, check that one field with `check_jsonpath`
  (`e2e-tests/functions`) or `kubectl get -o jsonpath`.
- **No unit tests for the Python e2e code.** `lib/`, `conftest.py` and the
  OLM test helpers are test code; the e2e runs exercise them. `make py-check`
  (ruff, mypy, the fixture check) is the only check they get without a
  cluster.
- **Every wait has a ceiling** and fails with what it expected and the last
  value it saw. No unbounded `until` loops.
- **Fail fast on terminal states.** When the watched object reports `Failed`
  or `Error`, stop with its message instead of waiting out the timeout.
- **Treat an empty read as unknown.** A `kubectl_bin(..., check=False)` that
  returns `""` is not a state; retry it or skip that sample. When every sample
  is empty, fail: the object is gone or the API is down.
- **No sleeps for readiness.** Poll the condition. Sleeps that encode real
  time (a soak, a PITR window, a known upstream bug workaround) stay, with a
  comment saying why.
- **Assertions must be able to fail.** A `kubectl_bin(..., check=False)` or
  `grep` result that nothing asserts is not a check.
- **Check data, not only status.** After a restore, failover or upgrade,
  read the data back (`compare_mongo_cmd`, `simple_data_check`), do not stop
  at pods being `Running`.
- **Per-member reads need a direct connection.** `MongoManager.run_mongosh`
  always connects with `replicaSet=rs0` (or `cfg`), so "read from every
  member" through it reads the primary each time.
- **Test the version you mean to test.** Before testing an upgrade or a
  built artifact, assert it is the version under test (for example against
  `crVersion` in `deploy/cr.yaml`); a stale image or catalog passes otherwise.
- **"Nothing changed" needs a before/after snapshot.** To prove no restart,
  compare pod UIDs, container `restartCount` and StatefulSet
  `currentRevision`/`updateRevision`, not just the current state.
- **Prove the controller acted.** An unchanged cluster also looks healthy
  when the operator never reconciled. Bump the CR generation with a field that
  does not touch the pod template and wait for `status.observedGeneration`.
- **Check again at the end of a soak.** Problems often show up on a later
  reconcile: repeat the restart, error-log and Warning-event checks after the
  observation window, not only at its start.
- **A coverage gate fails, it does not warn.** When a run covers less than it
  must (versions, platforms), exit non-zero; offer an explicit variable to
  lower the bar. Warnings pass CI unseen.
- **Test version-selection logic with patch releases** (`1.24.1`), not only
  `.0` releases, and with fewer versions available than requested.
- **Keep allowlists narrow.** Allowed log lines or event reasons get one
  entry each, matched as specifically as possible, with a comment on why they
  are expected.
- **Clean up what you create**, cluster-scoped objects included (CRDs,
  ClusterRoles, webhooks), and use the unique namespace the harness creates.
- **Bash:** keep `set -o errexit`, quote variables, and reuse helpers from
  `functions` instead of copying them.
- **pytest:** chain dependent steps with `pytest.mark.dependency`, give
  cluster-creating fixtures `class` scope, log with
  `logging.getLogger(__name__)`, type every helper, and never swallow errors
  of a step that changes state. `make py-fmt` and `make py-check` must pass.

## OLM and OpenShift tests

- `installers/olm/e2e-tests/` (the OLM tests) imports `lib/` and
  `conftest.py` from here, loaded with `-p conftest`. When you rename or
  remove a fixture or helper, update those tests too. `make py-check`
  resolves every test's fixtures without a cluster (`make py-setup-plan`) and
  type-checks both trees, so CI fails on a stale name; a behaviour change is
  only caught by running the OLM tests on OpenShift (`make -C installers/olm
  tests`).
- Use fully qualified OLM resource names (`subscriptions.operators.coreos.com`,
  `installplans.operators.coreos.com`, ...). On OpenShift, `subscription` can
  resolve to Knative's Subscription.
- Select a PackageManifest by its catalog label (`-l catalog=<source>`): the
  same package name is served by several catalogs.
- Upgrade the way users do: install the old version with `startingCSV` on
  the channel it ships in and upgrade in that channel, without switching it.
- With `installPlanApproval: Manual`, OLM creates the InstallPlan for the
  upgrade as soon as the old version is installed. Leave it unapproved until
  the cluster and data are in place. A Subscription can still name a plan or
  CSV that OLM already replaced; read referenced plans and CSVs as "may be
  gone".
- Approve only the plan you intend to test. The bundles skip every older
  version (`olm.skipRange` in community bundles, `spec.skips` in certified
  ones), so an upgrade to the newest version is one hop.
- OLM does not delete CRDs when a CSV is removed, and a newer CRD blocks
  installing an older bundle. Delete the CRDs before and after such a test.
- Applying the operator CRD makes an InstallPlan emit `AppliedWithWarnings` for the
  deprecated `psmdb.percona.com/v1-x-0` versions. Allow that event only when
  every warning in it is a deprecation notice.
- Build the starting CR, and the backup and restore objects, from the
  bundle's `alm-examples`, so `crVersion` and images match the version under
  test.

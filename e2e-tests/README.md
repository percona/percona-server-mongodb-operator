# Building and testing the Operator

## Requirements

You need to install a number of software packages on your system to satisfy the build dependencies for building the Operator and/or to run its automated tests:

* [kubectl](https://kubernetes.io/docs/tasks/tools/) - Kubernetes command-line tool
* [docker](https://www.docker.com/) - platform for developing, shipping, and running applications in containers
* [sed](https://www.gnu.org/software/sed/manual/sed.html) - CLI stream editor
* [helm](https://helm.sh/) - the package manager for Kubernetes
* [jq](https://stedolan.github.io/jq/) - command-line JSON processor
* [yq](https://github.com/mikefarah/yq) - command-line YAML processor
* [oc](https://docs.openshift.com/container-platform/4.7/cli_reference/openshift_cli/getting-started-cli.html) - Openshift command-line tool
* [gcloud](https://cloud.google.com/sdk/gcloud) - Google Cloud command-line tool

### CentOS

```
sudo yum -y install epel-release
sudo yum -y install coreutils sed jq curl docker
sudo curl -s -L https://github.com/mikefarah/yq/releases/download/v4.27.2/yq_linux_amd64 -o /usr/bin/yq
sudo chmod a+x /usr/bin/yq
curl -s -L https://github.com/openshift/origin/releases/download/v3.11.0/openshift-origin-client-tools-v3.11.0-0cbc58b-linux-64bit.tar.gz \
    | tar -C /usr/bin --strip-components 1 --wildcards -zxvpf - '*/oc' '*/kubectl'
curl -s https://get.helm.sh/helm-v3.2.4-linux-amd64.tar.gz \
    | tar -C /usr/bin --strip-components 1 -zxvpf - '*/helm'
curl https://sdk.cloud.google.com | bash
```

### Ubuntu

```
echo "deb [signed-by=/usr/share/keyrings/cloud.google.gpg] https://packages.cloud.google.com/apt cloud-sdk main" | sudo tee -a /etc/apt/sources.list.d/google-cloud-sdk.list
curl https://packages.cloud.google.com/apt/doc/apt-key.gpg | sudo apt-key --keyring /usr/share/keyrings/cloud.google.gpg add -
sudo apt-get update
sudo apt-get install -y google-cloud-sdk docker.io kubectl jq
sudo snap install helm --classic
sudo snap install yq
curl -s -L https://github.com/openshift/origin/releases/download/v3.11.0/openshift-origin-client-tools-v3.11.0-0cbc58b-linux-64bit.tar.gz | sudo tar -C /usr/bin --strip-components 1 --wildcards -zxvpf - '*/oc'
```

### MacOS

Install [Docker](https://docs.docker.com/docker-for-mac/install/), and run the following commands for the other required components:

```
brew install coreutils gnu-sed jq yq kubernetes-cli openshift-cli kubernetes-helm
curl https://sdk.cloud.google.com | bash
```

### Runtime requirements

Also, you need a Kubernetes platform of [supported version](https://www.percona.com/doc/kubernetes-operator-for-psmongodb/System-Requirements.html#officially-supported-platforms) to run the Operator in available clouds (install instructions [EKS](https://www.percona.com/doc/kubernetes-operator-for-psmongodb/eks.html), [GKE](https://www.percona.com/doc/kubernetes-operator-for-psmongodb/gke.html), [OpenShift](https://www.percona.com/doc/kubernetes-operator-for-psmongodb/openshift.html) or [minikube](https://www.percona.com/doc/kubernetes-operator-for-psmongodb/minikube.html) ).  Other Kubernetes flavors and versions depend on the backward compatibility offered by Kubernetes.

**Note:** there is no need to build an image if you are going to test some already-released version.

## Building and testing the Operator

There are scripts which build the image and run tests. Both building and testing
needs some repository for the newly created docker images. If nothing is
specified, scripts use Percona's experimental repository `perconalab/percona-server-mongodb-operator`, which
requires decent access rights to make a push.

To specify your own repository for the Percona Operator for MongoDB docker image, you can use IMAGE environment variable:

```
export IMAGE=bob/my_repository_for_test_images:K8SPSMDB-372-fix-feature-X
```
We use linux/amd64 platform by default. To specify another platform, you can use DOCKER_DEFAULT_PLATFORM environment variable

```
export DOCKER_DEFAULT_PLATFORM=linux/amd64
```
Use the following script to build the image:

```
./e2e-tests/build
```
Please note the following:

* You might need to add your user to the docker group or run the build as root to access the docker UNIX socket. 
* Make sure you have enabled the experimental features for docker by adding the following into /etc/docker/daemon.json:
```
{
    "experimental": true
}
```
* You need to be authorized to push the image to the registry of your choice

You can also build the image and run your cluster in one command:

```
./e2e-tests/build-and-run
```

Running all tests at once can be done with the following command:

```
./e2e-tests/run
```

To schedule e2e workloads on nodes with a specific architecture, set `ARCH` when running the tests:

```
ARCH=arm64 ./e2e-tests/run
ARCH=arm64 make e2e-test TEST=init-deploy
```

For GKE Arm nodes, this adds `kubernetes.io/arch: arm64` node selectors and the matching `kubernetes.io/arch=arm64:NoSchedule` toleration to test workloads. On GKE clusters where all current nodes are `arm64`, the tests enable this automatically.

(see how to configure the testing infrastructure [here](#using-environment-variables-to-customize-the-testing-process)).

Tests can also be run one-by-one. Prefer the make target (handles both Python and bash tests):

```
make e2e-test TEST=init-deploy
```

HTML and JUnit reports are written to `e2e-tests/reports/` and Allure results to `e2e-tests/allure-results/` by default (see [Allure report](#allure-report)). Override or disable with `REPORT_OPTS`:

```
make e2e-test TEST=init-deploy REPORT_OPTS=
```

Test environment variables (images, platform, versions, flags) are defined only in `init_env` in `e2e-tests/conftest.py`, so tests must run through pytest. Invoking a test's `run` script directly (e.g. `./e2e-tests/smart-update/run`) is no longer supported and exits with an error. Override any default by exporting it before running:

```
IMAGE_MONGOD=perconalab/percona-server-mongodb-operator:main-mongod8.3 make e2e-test TEST=init-deploy
```

Test execution produces excessive output. It is recommended to redirect the output to the file and analyze it later:
```
./e2e-tests/run >> /tmp/tests-run.out 2>&1
```

## Running e2e tests on a PR from a comment

PR checks run the PR suite of `e2e-tests/tests.yaml` on GKE (cluster-wide mode). A repository collaborator can choose what runs with a PR comment. Jenkins starts a build for the comment within seconds; comments from other users are ignored.

| Comment | What runs |
| ------- | --------- |
| `/run arbiter limits` or `/run tests=arbiter,limits` | Only these tests, also when they already passed on this commit |
| `/run group=backup` or `/run groups=backup,sharding` | The PR suite tests of these groups (`groups:` in `tests.yaml`) |
| `/run arbiter groups=tls` | Tests and groups together |
| `/retest` (or plain `/run`) | The tests that did not pass on this commit yet, like Build Now in Jenkins |

Rules:

- Only the first line of the comment counts, and it must start with the command. Text on the next lines is ignored.
- Some names are both a test and a group (`pitr`, `storage`, `upgrade`, `users`): `/run pitr` runs one test, `/run group=pitr` runs the group.
- A malformed comment (for example `/run Arbiter` or `/retest arbiter`) starts nothing and gets no reply. An unknown test or group name gets a reply on the PR and starts no tests.
- A new build stops the build still running on the same PR. Use `/retest` afterwards to run what is left.
- Editing a command comment starts a new build.

Labels:

- `only-targeted-e2e-tests`: push builds skip e2e tests. The required Jenkins check stays failed until a `/run` or `/retest` build passes on the PR's latest commit, so every new push needs a new run before merge. A push that changes only `.e2eignore` files (docs, README) keeps the previous green result.
- `skip-e2e-tests`: push builds skip e2e tests, with no merge gate.

A test that failed on a PR keeps the Jenkins check failed until it passes, also after new pushes and when a later `/run` of other tests passes. The test report comment lists these tests with a `/run` command to rerun them. Failures of tests that are no longer in the PR suite (renamed or removed) are ignored. The report also says when a build ran selected tests only.

The PR has one test report comment. Each build replaces it with a new one at the bottom of the PR. The report lists failed and errored tests; passed tests and tests that did not run in the build are in a collapsed table. A collapsed "Earlier runs on this PR" list keeps one line per earlier build (time, commit, trigger, passed count, tests that did not pass, job duration and total test time, links), newest first, up to 20 builds.

## Python development setup

The e2e tests are being migrated to pytest. This section covers setting up the Python environment.

### Installing uv

[uv](https://github.com/astral-sh/uv) is used for Python dependency management. Install it via make:

```
make uv
```

Or manually:

```
curl -LsSf https://astral.sh/uv/install.sh | sh
```

### Python make targets

```
make py-deps          # Install Python dependencies (locked versions)
make py-update-deps   # Update Python dependencies
make py-fmt           # Format code and organize imports with ruff
make py-check         # Run ruff linter and mypy type checks
make e2e-test TEST=<name>  # Run a single e2e test (Python or bash via pytest)
```

### Running tests with pytest

First, install dependencies:

```
make py-deps
```

Run a single test (recommended — same path Jenkins uses):

```
make e2e-test TEST=init-deploy
```

Run all pytest-based tests:

```
uv run pytest e2e-tests/
```

Run a specific test file:

```
uv run pytest e2e-tests/init-deploy/test_init_deploy.py
```

Run a specific test:

```
uv run pytest e2e-tests/init-deploy/test_init_deploy.py::TestInitDeploy::test_cluster_creation
```

Run tests matching a pattern:

```
uv run pytest e2e-tests/ -k "init"
```

### Allure report

`make e2e-test` writes Allure results to `e2e-tests/allure-results/`. Results from several runs add up in that folder; delete it to start a clean report.

To view the report, install the [Allure 2 CLI](https://allurereport.org/docs/install/) (needs Java), then run:

```
make allure-report
```

It generates `e2e-tests/allure-report/` and opens it in a browser. History and trends are kept between runs of this target.

What the report contains:

* One Allure test per pytest test case, grouped by e2e test (the test directory). A bash test shows as one test without steps.
* Steps from the shared helpers in `lib/` and `conftest.py` (deploy operator, apply CR, wait for pods, mongosh calls).
* On failure: operator logs, Kubernetes resources, events, PBM status and mongod logs. For a bash test, also the last 1000 lines of the script output.
* Secrets are masked in step titles, attachments and kubectl error messages, and in the failure diagnostics of the HTML report:
  * the exact values of the users and storage Secrets of the test namespace, read when the test fails, wherever they appear (user names and values shorter than 8 characters stay visible);
  * `user:password@host` and `pwd: ...`;
  * `KEY=value` anywhere, and `key: value` at the start of a line or a JSON field, when the key names a password, secret, token, credentials or a key (for example `AWS_SECRET_ACCESS_KEY=`, `secretAccessKey:`, `tls.key:`);
  * `--password ...`, `mongosh -p ...`, `Bearer ...`, `vault operator unseal ...`;
  * AWS access key IDs, Vault and Grafana tokens, PEM private keys (from the BEGIN line on; a key cut before its BEGIN line is not masked).

  Keys that only name a Secret (`secret`, `secretName`, `credentialsSecret`) stay visible, and so do values that are file paths under `/etc`, `/tmp` and similar roots, `<...>` placeholders and `$VAR` references. Not masked: the failure traceback (it shows the values of function arguments), positional arguments such as `admin:pass` passed to a script function, and multi-line YAML values.

When adding code:

* Mark a new shared helper as a step with `@step` from `lib.allure_support`. The title is formatted with the call arguments:

  ```python
  from lib.allure_support import step


  @step("Wait for backup {backup_name} to be {target_state}")
  def wait_backup(backup_name: str, target_state: str = "ready", timeout: int = 600) -> None: ...
  ```

* Link a test to Jira with `issue()` from `lib.allure_support`, not `@allure.issue` (it is untyped and fails `make py-check`):

  ```python
  from lib.allure_support import issue


  @issue("K8SPSMDB-1753")
  def test_upgrade(self) -> None: ...
  ```

* Attach text with `attach_text()`, which masks passwords, instead of `allure.attach()`.

## Using environment variables to customize the testing process

### Re-declaring default image names

You can use environment variables to override the default images used for testing:

* `IMAGE` - Percona Server for MongoDB Operator, `perconalab/percona-server-mongodb-operator:${GIT_BRANCH}` by default
* `IMAGE_MONGOD` - mongod, `perconalab/percona-server-mongodb-operator:main-mongod8.3` by default
* `IMAGE_MONGOD_CHAIN` - newline-separated mongod images used by upgrade tests; versions 7.0, 8.0, and 8.3 by default
* `IMAGE_SEARCH` - Percona Search, `perconalab/percona-server-mongodb-operator:main-mongot` by default
* `IMAGE_BACKUP` - backup, `perconalab/percona-server-mongodb-operator:main-backup` by default
* `IMAGE_PMM_CLIENT` - PMM client, `perconalab/pmm-client:3-dev-latest` by default
* `IMAGE_PMM_SERVER` - PMM server, `perconalab/pmm-server:3-dev-latest` by default
* `IMAGE_LOGCOLLECTOR` - log collector, `perconalab/fluentbit:main-logcollector` by default
* `IMAGE_CLUSTERSYNC` - cluster sync, `perconalab/percona-clustersync-mongodb:latest` by default

`REGISTRY_NAME` changes the registry prefix for `percona/*` and `perconalab/*`
images. It defaults to `docker.io`.

### Other test configuration

* `ARCH` - schedules test workloads on the requested architecture; automatically set to `arm64` when all nodes are Arm
* `LOG_LEVEL` - Python test log level: `DEBUG`, `INFO`, `WARNING`, `ERROR`, or `CRITICAL`; `INFO` by default
* `NO_COLOR` - disables colored terminal output when set
* `CLEAN_NAMESPACE=1` - removes non-system namespaces before creating a test namespace
* `DELETE_CRD_ON_START` - deletes existing CRDs before a test, `1` by default
* `SKIP_DELETE` - keeps test resources after completion, `1` by default for pytest tests
* `SKIP_BACKUPS_TO_AWS_GCP_AZURE` - skips cloud backup tests, `1` by default when cloud credentials are unavailable
* `UPDATE_COMPARE_FILES=1` - replaces expected query results in `compare/*.json` with the current output
* `OPERATOR_NS` - deploys the operator in a separate namespace
* `CERT_MANAGER_VER`, `SEAWEEDFS_VER`, `CHAOS_MESH_VER`, and `PMM_SERVER_VER` - override dependency versions

### Running several tests on one cluster

The PR check in the `Jenkinsfile` runs several tests at the same time on each cluster. It sets these variables for each test; a serial run, local or in CI, does not set them and behaves as before.

* `SHARED_CLUSTER=1` - other tests run on the same cluster. With `OPERATOR_NS` set, the test's operator gets its own namespace (`<test>-<hex>-op`), a ClusterRole and ClusterRoleBinding named after it, and `WATCH_NAMESPACE` set to the test namespace, so each test has its own operator and tests do not reconcile each other's clusters. Tests tagged `ownCluster` in `tests.yaml` run without it and keep the operator that watches all namespaces. One operator per test, rather than one cluster-wide operator for all tests on the cluster, keeps tests apart: tests restart, upgrade or kill their operator and read its logs, and one operator would reconcile all clusters through one queue (`MAX_CONCURRENT_RECONCILES` is 1 by default).
* `E2E_NAMESPACE_OWNER` - `create_namespace` (bash) and the `create_namespace` / `create_infra` fixtures (pytest) label each namespace they create with `e2e.percona.com/owner=<value>`. After the test the runner deletes the namespaces with its label, so create test namespaces with these helpers.

Which tests may share a cluster is set by `ownCluster` and `locks` in `tests.yaml`; `uv run e2e-tests/select_tests.py check-placement` finds tests that need them. These tags are for cluster-wide state, not for heavy tests. Load is handled by the start guard in the `Jenkinsfile`: next to running tests, a slot does not start a new test while the busiest node is at 60% CPU or memory, a pod is `Unschedulable` for lack of CPU, memory or pod slots, or a node is lost, in the last two samples (taken every 30s), nor within 120s of the previous start on the cluster. Samples that stop coming keep the cluster busy. A cluster with nothing running always starts a test. The job log prints each wait per cluster, and a test that waited shows "Waited for cluster load" in the Allure report.

### Using automatic clean-up after testing

By default, each test creates its own namespace and does not clean up objects in case of failure.

To avoid manual deletion of such leftovers, you can run tests on a separate cluster and use the following environment variable to make the ultimate clean-up:

```
export CLEAN_NAMESPACE=1
```

**Note:** this will cause **deleting all namespaces** except default and system ones!

### Skipping backup tests on S3-compatible storage

Making backups [on S3-compatible storage](https://www.percona.com/doc/kubernetes-operator-for-psmongodb/backups.html#making-scheduled-backups) needs creating Secrets to have the access to the S3 buckets. There is an environment variable enabled by default, which skips all tests requiring such Secrets:

```
SKIP_BACKUPS_TO_AWS_GCP_AZURE=1
```

The backups tests will use only the in-cluster [SeaweedFS](https://github.com/seaweedfs/seaweedfs)
S3-compatible storage if this variable is declared, which is enough for local testing.

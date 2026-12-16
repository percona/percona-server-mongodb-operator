# OLM bundles and catalogs: notes for coding agents

Read the root [`AGENTS.md`](../../AGENTS.md) first. Usage, targets and
variables are in [`README.md`](README.md); keep it the source of truth and
update it with any change here.

## What lives here

- `generate.sh` renders a bundle (CSV, CRDs, metadata) into
  `bundles/<community|certified>`; `distributions/<type>.sh` holds what
  differs per bundle type (images, `olm.skipRange` or `spec.skips`).
- `build-bundle.sh` builds and pushes bundle images.
- `build-catalog.sh` downloads previous bundles from the OperatorHub GitHub
  repositories, builds catalog images and applies the CatalogSource.
- `run-tests.sh` runs the OLM tests against the deployed dev catalog
  (`make tests`, `make tests/<type>`, `OLM_TESTS` selects them):
  `olm-default-install` and `olm-backup-restore` once against the target,
  `olm-upgrade` once per starting version.
- `e2e-tests/` holds the OLM pytest tests (`olm-default-install/`,
  `olm-backup-restore/`, `olm-upgrade/`) and their helpers (`olm.py`:
  install through OLM, objects from a bundle's `alm-examples`, data and
  operator checks). They reuse the shared harness from the root `e2e-tests/`
  and follow
  [`e2e-tests/AGENTS.md`](../../e2e-tests/AGENTS.md).
- `Makefile` wraps these; `make help` lists the targets.

Vocabulary: a **bundle** is one operator version as an image, its main
manifest is the **CSV**, a **catalog** indexes bundles, a **channel** is an
upgrade stream inside it (`stable`), and a cluster installs from a
catalog through a **Subscription** and **InstallPlans**.

## Rules

- Versions come from `VERSION`/`CSV_VERSION`; `CSV_VERSION` must be a plain
  `x.y.z`. Do not hardcode a release number in scripts.
- Dev targets push to `DEV_REPOSITORY` (default `perconalab`). Use a personal
  namespace for experiments, `make deploy/community DEV_REPOSITORY=<you>`, and
  never point dev targets at `percona`. Catalog images of all targets go to
  `CATALOG_REPO` (default `BUNDLE_DEV_REPO`), never to `percona`. Keep
  `CONFIRM_PUSH=1` for interactive runs.
- Dev catalogs have the layout of the published Red Hat catalogs: one
  `stable` channel with every bundle. Add other catalog content behind a
  variable (such as `CATALOG_PREVIOUS_MINORS`) and leave the old content when
  it is unset.
- Scripts run under `set -euo pipefail` on Linux and on macOS (bash 3.2, BSD
  `awk`/`sed`, GNU make 3.81). An empty array is "unbound" under `set -u` in
  bash 3.2: check its length before expanding it. Test version-selection logic
  with both BSD awk and gawk.
- On macOS, `opm` needs `~/.config/containers/policy.json` to pull bundles;
  Linux ships it in `/etc/containers/policy.json`.
- Run `make validate` after changing bundle generation.
- `olm-default-install` applies the first `alm-examples` entry, built from
  `deploy/cr.yaml`, unchanged. Do not change it in the test: a failure there
  means the example users create from the console does not deploy cleanly.

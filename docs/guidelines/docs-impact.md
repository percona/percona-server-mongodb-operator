# Docs impact

Last verified: 2026-12-22

Rules for the user docs of a change while they live in
[percona/k8spsmdb-docs](https://github.com/percona/k8spsmdb-docs), not in this
repository. When `docs/AGENTS.md` exists here, it replaces this file: follow it
delete this one, and
update the files that link to it.

The agent drafts; the docs team decides what is published and where.

## User-facing changes

A change is user-facing when the diff changes any of these:

- the CR types in `pkg/apis/`: a field, its JSON name, a validation or
  default marker; comments and generated files alone do not count;
- `deploy/cr.yaml` or the other example resources under `deploy/`
  (`deploy/backup/`, `deploy/cr-minimal.yaml`);
- a default the operator sets in code, for example in
  `pkg/apis/psmdb/v1/psmdb_defaults.go`;
- a status, a condition type or reason, or a CR state users read;
- a message users see: an operator log line at the default level (not
  `V(1)` and higher), an error written to a CR status or an event;
- an operator environment variable in `deploy/operator.yaml`, the RBAC users
  apply, an image or a supported version.

Not user-facing: refactors that keep behavior and messages, tests, CI, agent
files, and debug logs.

## Where the docs go

The pages are under `docs/` in `k8spsmdb-docs`. Check that a page exists
before you name it:

```
gh api repos/percona/k8spsmdb-docs/contents/docs/<page>.md --jq .path
```

| Change | Page |
| ------ | ---- |
| `PerconaServerMongoDB` option added, changed or removed, or a new default | `operator.md`, plus the how-to page for the task |
| Backup or restore resource option | `backup-resource-options.md`, `restore-options.md` |
| Operator environment variable | `env-vars-operator.md`; for cluster components `env-vars-cluster.md` |
| Status, condition or CR state | `cr-statuses.md`, plus the matching `debug-*.md` page |
| Behavior that depends on `crVersion`, or an upgrade step | `update-crversion.md`, the `update-*.md` page that applies |
| Images, supported versions, Helm chart values | the Documentation section only; the docs team updates `System-Requirements.md` and `versions.md` at release, and the charts live in percona/percona-helm-charts |

Search the other pages for the option or feature name and list every page that
states the old behavior.

## The Documentation section

A user-facing change adds this section to the PR description:

```
**Documentation**

- Personas: <platform engineer, DBA, SRE, app developer, evaluator>
- Pages: `<page>.md`: <what to add or change>, one line per page
- Behavior change: <what worked differently before; what users do on upgrade>
- Open questions: <claims you could not confirm from the code>
- Release notes: <one sentence on the user benefit>
```

Name the option with its full path (`spec.backup.pitr.oplogSpanMin`), its
default and its effect on running clusters (restarts, failover). A change
with no user docs says so in one line instead, with the reason:

```
Docs: none (<reason, for example: internal refactor, messages unchanged>)
```

The Jira ticket gets the `Needs Doc` status (see the PR template). How the
docs team writes and builds the pages:
[k8spsmdb-docs CONTRIBUTING.md](https://github.com/percona/k8spsmdb-docs/blob/main/CONTRIBUTING.md#contribute-to-documentation-yourself).

## Review severity

- Major, titled "No user docs for a user-facing change": the diff is
  user-facing, and it has no docs change, no `Docs: none` line with a reason,
  and no Documentation section that names at least one page that exists in
  `k8spsmdb-docs`. Without a PR description (a branch or a patch), there is
  no section.
- Minor: a page that does not fit the table above, a missing page that
  states the old behavior, a missing option path, default or upgrade effect,
  a page name that does not exist next to one that does, and style.
- A `Docs: none` line with a reason clears the Major. A reason the diff
  contradicts is a Minor finding.

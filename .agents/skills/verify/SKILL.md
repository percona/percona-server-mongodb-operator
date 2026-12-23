---
name: verify
description: Verify an implemented change in this Percona operator repo against its acceptance criteria, run the project checks and the matching review skills, and report what was and was not verified. Use before opening or updating a PR, or when the user asks to verify, check or validate a change.
---

# Verify a change

Input: the branch to verify (the current one by default) and the plan with
its acceptance criteria. Without a plan, derive the criteria from the ticket
and the PR description, and say that you did.

Start from the list of changed files:

```
git diff --name-only main...HEAD
```

## 1. Checks

Run the commands from the "Checks to run before pushing" table in `AGENTS.md`
that match the changed files. If CR types or RBAC changed, run
`make generate manifests` and confirm that `git status` shows no new changes.

User docs: when `docs/AGENTS.md` exists and the diff changes the docs, build
them with `mkdocs build --strict` as that file describes. Otherwise report the
docs build as not verified: the docs live in percona/k8spsmdb-docs.

## 2. Tests

- Go: `make test`. Run the changed packages first, then the full target.
- e2e: needed when the change touches reconcile logic, CR fields, images,
  backups, restores or upgrades. Pick the test under `e2e-tests/` that covers
  the behavior and run it as `e2e-tests/AGENTS.md` describes. A context
  name does not say who owns the cluster: before running, show the user
  `kubectl config current-context` and wait for them to confirm it, unless
  they named the context for this run. If no cluster is available, write
  that in the report; never skip silently.
- Manual checks: for what no test covers, the `test-plan` skill writes the
  steps; put the plan or its link in the report.

## 3. Acceptance criteria

For each criterion report done, partly done or not done, with the evidence:
the command and its result, the test name, or the file and line. Every
user-facing criterion (`docs/guidelines/docs-impact.md` says what is
user-facing) has a docs change in the diff or a line in the Documentation
section of the PR description; otherwise it is partly done.

## 4. Reviews

Run the review skills that match the diff:

- Go code: `review-go-style` and `review-architecture`, plus `review-qa` for
  changes under `pkg/`, which checks that each new branch, CR field or
  behavior has a unit or envtest test;
- test code anywhere: a path with an `e2e-tests/` segment, `test_*.py`,
  `*_test.go`, golden files, `e2e-tests/tests.yaml`, and the scripts and
  `make` targets that run tests: `review-qa`;
- user-facing changes (see `docs/guidelines/docs-impact.md`) or user docs:
  `review-docs`.

If your tool runs subagents, run them in parallel. Otherwise run each in a
fresh session, so the review does not inherit this session's assumptions.
A reviewer that builds or runs code needs its own copy at the head of this
branch (step 6 of the procedure in `docs/guidelines/README.md`); when your
tool makes the copies, check where they start. Fix Critical and Major
findings before the PR.

Note the commit the reviews ran on (`git rev-parse HEAD`). A commit added
after it, a fix included, is reviewed before the PR is opened or updated:
run the matching skills on `git diff <reviewed>..HEAD` and note the new head.
The reviews must cover the commit you push.

## 5. Report

```
Checks: <command>: pass | fail (<summary>)
Tests: <command>: pass | fail | not run (<reason>)
Docs: <docs change | Documentation section | none (<reason>)>; build: pass | fail | not verified (<reason>)
Acceptance criteria:
  1. <criterion>: done | partly | not done. Evidence: <...>
Not verified: <item>: <reason>
Review findings: <n> fixed, <n> open (<list>)
Reviewed at: <commit>; unreviewed commits: none | <list>
```

If a bug later turns out to be something this skill should have caught, apply
the escape rule in `docs/guidelines/agent-files.md`.

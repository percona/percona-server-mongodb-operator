---
name: review-pr
description: Review a pull request or branch across all applicable disciplines (architecture, Go style, QA, user docs), add a manual test plan for Go changes, synthesize findings, and prepare a GitHub review comment. Use when asked to review a PR or branch.
---

# Review a pull request or branch

Review a PR or branch across the disciplines that match the changed files,
following the procedure in `docs/guidelines/README.md`. Input: a pull request
number or URL, or a branch name (the current branch by default).

## 1. Scope

Collect, before any review starts:

- the diff, the changed files and the head commit:
  `gh pr diff <pr>`, `gh pr view <pr> --json files,commits,headRefOid`;
- the PR description and the comments already on the PR:
  `gh api repos/<owner>/<repo>/pulls/<pr>/reviews`, `.../pulls/<pr>/comments`
  and `.../issues/<pr>/comments`;
- the Jira ticket named in the title and its acceptance criteria: read it
  with a Jira tool if you have one, or from the public API:
  `curl -s https://perconadev.atlassian.net/rest/api/3/issue/<KEY>?fields=summary,description`.
  If neither works, ask the user to paste it; without a user, go on
  without it and say so in the report;
- the CI status: `gh pr checks <pr>`.

Sort each changed file into one group, checking the groups in this order,
and run only the reviews of the groups that have files:

| Group | Files | Reviews |
| ----- | ----- | ------- |
| Test code | any path with an `e2e-tests/` segment, `*_test.go`, `testdata/`, golden files, `tests.yaml`, the scripts and `make` targets that run tests | `review-qa` |
| Go code | other `*.go` files | `review-architecture`, `review-go-style`, `review-qa`, `test-plan` |
| Manifests and OLM | `deploy/`, `config/`, `installers/olm/` | `review-architecture` |
| Agent files | `AGENTS.md` files, `docs/guidelines/`, `.agents/`, `.claude/` | checked in step 3 |

A diff with test code only gets `review-qa` alone; it applies the "Tests"
section of `go-style.md` to Go tests itself. Also run `review-docs` when the
diff is user-facing (CR types in `pkg/apis`, `deploy/cr.yaml`, defaults,
statuses and conditions, user-visible log or error messages; the full list is
in `docs/guidelines/docs-impact.md`) or touches the user docs. Other files get
no review; say so in the report.

## 2. Review execution

If your tool runs subagents, run the matching skills in parallel on a clean
checkout (a `git worktree`) at the head commit. Otherwise run each in a fresh
session so the review does not inherit this session's assumptions.

Give each reviewer the same brief and nothing more: the PR, the head commit,
the worktree path, the diff command, the ticket and its acceptance criteria.
Facts only: no findings, suspicions or areas to focus on, so the reviews stay
independent. Tell each one to change nothing outside its worktree, to post
nothing, and that no cluster is available unless the user said otherwise.

Confirm findings locally when possible: run `make py-check`, `make test`, or
the specific unit test packages on the worktree copy.

## 3. Synthesize and report

- Merge the same finding from several reviewers into one, at the highest
  severity given.
- Drop findings already raised in the PR's comments. Name what was raised
  and fixed at the head commit in one line, so the author sees it was read.
- Check each acceptance criterion of the ticket: done, partly done or not
  done, with the test or the file and line.
- Agent files: check them against `docs/guidelines/agent-files.md` and
  against the code they describe. A rule the diff itself breaks is a finding.
- Add the plan from `test-plan` as its own section after the action items.

Write the review in the format of step 5 of `docs/guidelines/README.md`.
Before showing it, check it against the format list there, item by item, and
fix what does not match.

Output: present the complete review to the user for approval. Once approved,
post it as one review comment: `gh pr review <pr> --comment --body-file <file>`.

If a commit lands on the PR before posting, rerun the reviews on the new
head, or say in the footer which commit was reviewed.

## Without a user

The `ai-review` label runs this skill in CI
(`.github/workflows/ai-review.yml`), where no one reads the report first:

- Review the head commit the prompt names. No cluster is available.
- Review the checkout in place (head commit; `main` is the base branch).
  Run reviewers in the foreground and tell each that the checkout is shared:
  a test that proves a finding goes in the report and is deleted after it ran.
- Write the review to the file the prompt names, in the format above, and
  post nothing: the workflow posts it as one pull request review, with the
  line comments the prompt asks for.
- The workflow collapses its earlier reviews and hides their line comments
  when it posts this one, so do not drop findings an earlier `ai-review`
  review raised: report each one still open at the head commit again, with
  its line comment. Drop only findings people raised.
- Say in the footer that the review ran in CI, which commit it reviewed and
  what was run to confirm findings.

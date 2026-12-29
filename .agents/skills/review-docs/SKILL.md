---
name: review-docs
description: Review whether a change in this Percona operator repo comes with user docs (a docs change, a Documentation section in the PR description, or a line that says why no docs are needed). Use when a diff changes CR types, deploy/cr.yaml, defaults, statuses, conditions or user-visible messages, or touches the user docs, and from the review-pr and verify skills.
---

# Review the user docs of a change

Follow the review procedure in `docs/guidelines/README.md`. The guideline is
`docs/AGENTS.md` when it exists; otherwise it is
`docs/guidelines/docs-impact.md`, which also defines what is user-facing.

Scope: the diff of the current branch against `main`, or the PR or patch the
user names, and the PR description: `gh pr view <pr> --json body`. A branch or
a patch without a PR has no description; say so in the report.

## Steps

1. List the user-facing changes in the diff, each with its file and line, as
   the guideline defines them. With none, report that the change needs no
   docs and stop.
2. Find the docs for each one: a docs change in the diff, the Documentation
   section of the PR description, or a `Docs: none` line with a reason.
3. Check that every page the section names exists, with the `gh api` command
   in the guideline. If you cannot reach GitHub, say which pages you could not
   check.
4. Report with the severities the guideline gives. Title the missing-docs
   finding exactly "No user docs for a user-facing change", list the
   user-facing changes it covers, and give as the fix a draft Documentation
   section with real page names.

Stay in this discipline: code, tests and compatibility belong to the other
review skills. The agent drafts; the docs team decides. How the docs team
writes pages:
[k8spsmdb-docs CONTRIBUTING.md](https://github.com/percona/k8spsmdb-docs/blob/main/CONTRIBUTING.md#contribute-to-documentation-yourself),
or the guide `docs/AGENTS.md` links to once it exists.

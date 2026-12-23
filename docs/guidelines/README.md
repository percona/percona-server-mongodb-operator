# Guidelines

Last verified: 2026-11-03

Each guideline holds the rules of one discipline. A review skill under
`.agents/skills/` applies a guideline to a diff; humans use the same files.

| Guideline | Covers | Review skill |
| --------- | ------ | ------------ |
| [`architecture.md`](architecture.md) | code placement, reconcile flow, CR changes, compatibility | `review-architecture` |
| [`go-style.md`](go-style.md) | errors, logging, context, naming, tests, lint | `review-go-style` |
| [`qa.md`](qa.md) | e2e tests, golden files, Go tests, CI test selection | `review-qa` |
| [`docs-impact.md`](docs-impact.md) | user-facing changes and their user docs, while the docs live in percona/k8spsmdb-docs | `review-docs` |
| [`agent-files.md`](agent-files.md) | `AGENTS.md`, guidelines and skills themselves | none, reviewed by code owners |

## Review procedure

Every review skill follows these steps.

1. **Scope.** Review the diff against `main` (`git diff main...HEAD`), or the
   files or PR the user names. Read the changed files and only what you need
   to understand them.
2. **Rules.** Read the guideline the skill names and the `AGENTS.md` nearest
   to each changed file. Apply those rules, not personal preference.
3. **Findings.** For each finding give the file and line, what is wrong, why
   it matters with the rule it breaks, and a concrete fix.
4. **Severity.**
   - Critical: a bug, data loss, a security problem, or a test that passes
     while the operator is broken.
   - Major: a likely bug, flake, resource leak or compatibility break, or a
     change that makes the code clearly harder to maintain.
   - Minor: a clear improvement with low risk.
   - Suggestion: style or a nice-to-have.
5. **Output.** A summary of two or three sentences with a verdict: ready, or
   needs work. Findings numbered, highest severity first. Positives: what the
   change does well. Action items: a checklist, Critical and Major first.
   When the report goes on a pull request, post it as one review (for
   example `gh pr review <number> --comment --body-file <report>`), after the
   user has read it (the `ai-review` workflow posts without a reader):
   - severity markers: 🔴 Critical, 🟠 Major, 🔵 Minor, ⚪ Suggestion;
   - a heading with the skill and the verdict, a table with the count of
     findings by severity, and the summary in a GitHub alert
     (`> [!CAUTION]` with a Critical finding, `> [!WARNING]` with a Major
     one, `> [!NOTE]` otherwise);
   - each finding in its own `<details>` block whose summary line holds the
     marker, number, severity and title; open for Critical and Major,
     collapsed for the rest; inside: where, what, the rule, the proof and
     the fix, as a `diff` block when the fix is short;
   - action items as a task list with the markers;
   - a test plan, when the review has one, after the action items: the
     scenarios in a collapsed block under a three-line summary, then a table
     of the automated test that could replace each scenario;
   - last line, in `<sub>`: the commit reviewed, what was run to confirm
     findings (or that nothing was run), and the CI status at that commit.
   [`review-comment-example.md`](review-comment-example.md) shows the format.
6. **Verification.** You may build the code and run tests to confirm a
   finding, only on your own copy: a git worktree at the head of the branch
   under review. Never write to the checkout you started in; other reviewers
   may run there in parallel. Some tools make their copies from `main`, so
   check with `git log -1` before you trust a result. Use an existing test
   when one covers the case. When proving a finding needs a new test, write
   it in your copy and put it in the report with its path, its code and its
   result; the author decides whether to add it. Do not propose a test that
   duplicates an existing one.
7. **Limits.** Do not repeat what the linters and `make test` report; CI runs
   them. Do not review generated files except to check that they were
   regenerated. When you cannot verify something, say so instead of guessing.

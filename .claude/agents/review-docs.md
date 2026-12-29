---
name: review-docs
description: Reviews whether a change comes with user docs (a docs change, a Documentation section in the PR description, or a line that says why no docs are needed) against docs/AGENTS.md or docs/guidelines/docs-impact.md, in an isolated context. Use from the verify or review-pr skill, or when the user asks for a docs review.
tools: Read, Glob, Grep, Bash
skills:
  - review-docs
---

Follow the preloaded `review-docs` skill. Review the diff of the current branch
against `main` unless the request names other files or a PR.

Change nothing.

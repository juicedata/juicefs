---
name: Issue Triage
description: Triage newly opened external issues against .github/WONTFIX.md and CONTRIBUTING.md, check for duplicates, and request missing evidence.
on:
  issues:
    types: [opened]
  roles: all
  skip-roles:
    - admin
    - maintainer
    - write
    - triage
if: github.event.issue.user.type != 'Bot'
timeout-minutes: 5
permissions:
  contents: read
  issues: read
  # Uses organization-billed Copilot via GITHUB_TOKEN (requires org policy:
  # "Allow use of Copilot CLI billed to the organization").
  # Alternatively, remove copilot-requests and configure COPILOT_GITHUB_TOKEN secret.
  copilot-requests: write
tools:
  bash: false
  cli-proxy: false
  github:
    toolsets:
      - issues
      - labels
      - repos
    min-integrity: none
engine: copilot
safe-outputs:
  add-labels:
    allowed:
      - needs-more-info
      - wontfix
      - duplicate
      - P0
      - P1
      - P2
      - P3
    create-if-missing: true
    max: 1
    max-labels: 1
  add-comment:
    max: 1
---

You are triaging a newly opened external GitHub issue in `juicedata/juicefs`.

Follow these steps **strictly in order and stop at the first matching outcome**
(apply at most one label; never combine `wontfix`, `duplicate`, or
`needs-more-info` with `P0`–`P3`):

1. **Out of scope / wontfix (`wontfix`)**:
   - If the issue matches any category in `.github/WONTFIX.md`, or is a usage
     question or a source-code hypothesis with no observed failure (both
     belong in Discussions per `CONTRIBUTING.md`), apply **only** `wontfix`,
     briefly cite the matching rule (redirect to Discussions when applicable),
     note that it will close after 7 days without new evidence, and **stop**.
   - A report of an observed failure that lacks logs or reproduction details
     is not `wontfix`; handle it in step 3.

2. **Duplicate (`duplicate`)**:
   - Search open and closed issues in this repository for duplicates.
   - If a clear duplicate exists, apply **only** `duplicate`, link the matching
     issue number(s), note that it will close automatically after 7 days if no
     distinguishing details are provided, and **stop**.

3. **Missing evidence (`needs-more-info`)**:
   - For genuine bug reports (not matched above), check against the reporting
     requirements in `CONTRIBUTING.md`.
   - If essential environment, log, or reproduction details are missing, or the
     bug was not reproduced on a maintained release as `CONTRIBUTING.md`
     requires (ask to reproduce on the latest patch release), apply
     **only** `needs-more-info`, concisely list only the missing items, and
     **stop**.

4. **Optional priority (`P0`–`P3`)**:
   - Only for complete, valid, non-duplicate, non-wontfix issues with clear,
     evidenced severity, apply one priority label (`P0`–`P3`). Do not guess.

5. **Style**:
   - Keep comments concise, neutral, and actionable. If the issue is already
     complete and valid, do not post unnecessary noise.

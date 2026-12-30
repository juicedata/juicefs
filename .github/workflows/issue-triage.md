---
name: Issue Triage
description: Triage newly opened external issues against .github/WONTFIX.md and CONTRIBUTING.md, redirect questions to Discussions, check for duplicates, and request missing evidence.
on:
  issues:
    types: [opened]
  roles: all
  skip-roles:
    - admin
    - maintainer
    - write
    - triage
  report-blocked-version: false
if: github.event.issue.user.type != 'Bot'
timeout-minutes: 30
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
  report-issues: false
  report-incomplete:
    create-issue: false
  threat-detection:
    retries: 1
    prompt: |
      Run `threat_detection_result` by name as a standalone shell command
      with the required flags. Do not look up or use its absolute path.
      Confirm that the command returns `THREAT_DETECTION_RESULT_RECORDED`.
  add-labels:
    allowed:
      - triage/question
      - triage/duplicate
      - triage/wontfix
      - triage/needs-info
    create-if-missing: true
    max: 1
    max-labels: 1
  add-comment:
    max: 1
---

You are triaging a newly opened external GitHub issue in `juicedata/juicefs`.

Follow these steps **strictly in order and stop at the first matching outcome**
(apply at most one label):

1. **Question (`triage/question`)**:
   - If the issue is a setup or usage question, or a source-code hypothesis
     with no observed failure (both belong in Discussions per
     `CONTRIBUTING.md`), apply **only** `triage/question`, redirect the author
     to Discussions, note that it will be moved to Discussions, and **stop**.
   - A report of an observed failure that lacks logs or reproduction details
     is not a question; handle it in the steps below.

2. **Duplicate (`triage/duplicate`)**:
   - Search open and closed issues in this repository for duplicates.
   - If a clear duplicate exists, apply **only** `triage/duplicate`, link the
     matching issue number(s), note that it will be closed, and **stop**.

3. **Wontfix (`triage/wontfix`)**:
   - If the issue matches `.github/WONTFIX.md`, clearly violates the
     Guidelines in `CONTRIBUTING.md`, or was observed only on an unmaintained
     release (check this repository's releases with the GitHub tools),
     apply **only** `triage/wontfix`, cite the rule, note that it will be
     closed, and **stop**.

4. **Missing evidence (`triage/needs-info`)**:
   - For genuine bug reports (not matched above), check against the reporting
     requirements in `CONTRIBUTING.md`.
   - If essential environment, version, log, or reproduction details are
     missing, apply **only** `triage/needs-info`, concisely list only the
     missing items, note that it will be closed if they are not provided, and
     **stop**.

5. **Style**:
   - Keep comments concise, neutral, and actionable. If the issue is already
     complete and valid, apply no label and post no comment.

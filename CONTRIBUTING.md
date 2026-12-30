# Contributing to JuiceFS

## Guidelines

- Before starting work, search existing issues and PRs for related reports and ongoing work.
- See [`.github/WONTFIX.md`](.github/WONTFIX.md) for issues and PRs we do not plan to accept.
- Discuss new features and changes to public interfaces or persisted formats in an issue before implementing them. For a major change, explain the design and tradeoffs first.
- Small fixes and documentation corrections can go straight to a PR.
- Do not add complexity for rare or hypothetical failures unless their likelihood and impact justify it. Refactors, style changes and optimizations need a real bug or benchmark evidence.
- Review and verify AI-generated content yourself before submitting.
- New contributors can start with [kind/good-first-issue](https://github.com/juicedata/juicefs/labels/kind%2Fgood-first-issue) or [kind/help-wanted](https://github.com/juicedata/juicefs/labels/kind%2Fhelp-wanted) issues.

## Reporting Issues

- Use [Discussions](https://github.com/juicedata/juicefs/discussions) or [Discord](https://go.juicefs.com/discord) for setup and usage questions. Use the [bug report](.github/ISSUE_TEMPLATE/bug-report.md) or [enhancement request](.github/ISSUE_TEMPLATE/enhancement.md) template for problems and proposals.
- Report what you observed: a minimal reproduction you ran, logs, or a failing test. A root-cause analysis is not required.
- Reproduce on the latest patch release of either of the two most recent release lines; older releases are not maintained.
- A source-code hypothesis alone is not a bug report; post it in [Discussions](https://github.com/juicedata/juicefs/discussions). Reproduce metadata engine or object storage bugs against the real backend, not a mock or emulator.
- Separate observations from suspected causes, and state the versions and environments you checked.
- Call out suspected data loss or corruption explicitly.
- Remove credentials and private data from commands and logs.

## Coding Style

- We're following ["Effective Go"](https://go.dev/doc/effective_go) and ["Go Code Review Comments"](https://go.dev/wiki/CodeReviewComments).
- Use `go fmt` to format your code before committing.
- Write self-explanatory code. Use concise comments to explain non-obvious decisions.
- Every new source file must begin with a license header. For Go files, use the Apache 2.0 header in [`main.go`](main.go).
- Run `pre-commit install` once in the repository root; the hooks run [golangci-lint](https://golangci-lint.run) with [`.golangci.yml`](.golangci.yml).

## Sign the CLA

Sign the [Contributor License Agreement](https://cla-assistant.io/juicedata/juicefs) before contributing. The CLA assistant will prompt you on your first pull request.

## What Makes a PR Ready for Review

- Keep each PR focused on one purpose. Submit unrelated features, refactoring and formatting changes separately.
- Explain the problem or use case, why the change addresses it, and any known limitations. Link the related issue.
- Add regression tests for behavior changes.
- Update the relevant English and Chinese documentation for user-facing behavior changes.
- Fill in the [PR template](.github/PULL_REQUEST_TEMPLATE.md), including only the checks you actually ran.

Maintainers may ask for missing evidence, a narrower scope or a design discussion before reviewing the implementation. A successful CI run supports the review but does not establish that the approach is correct.

## Contribution Flow

1. Create a topic branch from `main`.
1. Make commits of logical units, with messages in the form `<area>: <summary>`.
1. Push the branch to your fork.
1. Submit a pull request to [`juicedata/juicefs`](https://github.com/juicedata/juicefs/compare).
1. The PR must be approved by at least one maintainer before it can be merged.

Happy hacking!

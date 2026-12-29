# Contributing to JuiceFS

## Guidelines

- Before starting work, search existing issues and PRs for related reports and ongoing work.
- Discuss new features and changes to public interfaces or persisted formats in an issue before implementing them. For a major change, explain the design and tradeoffs so we can agree on the direction first.
- Before adding complexity for a rare or hypothetical failure, agree on whether its likelihood and impact justify the cost.
- Small, self-contained fixes and documentation corrections can explain their motivation directly in the PR without opening a separate issue.
- In issues, PRs and comments, state the problem briefly and link to related discussions.
- Review and verify AI-generated changes yourself before submitting a PR.
- A good way to find a project properly sized for a first time contributor is to search for open issues with the label ["kind/good-first-issue"](https://github.com/juicedata/juicefs/labels/kind%2Fgood-first-issue) or ["kind/help-wanted"](https://github.com/juicedata/juicefs/labels/kind%2Fhelp-wanted).

## Reporting Issues

- Use [Discussions](https://github.com/juicedata/juicefs/discussions) or [Discord](https://go.juicefs.com/discord) for setup and usage questions. Use the [bug report](.github/ISSUE_TEMPLATE/bug-report.md) or [enhancement request](.github/ISSUE_TEMPLATE/enhancement.md) template for problems and proposals.
- For bugs, describe what happened, what you expected, the affected version and relevant environment. Provide minimal reproduction steps when possible. For intermittent or production-only failures, logs or a specific code path are useful even without a reliable reproduction; you do not need to establish the root cause before reporting.
- **A source-code hypothesis is not sufficient evidence for a bug report.** For metadata engine or object storage backend bugs, reproduce against the actual backend rather than a mock server or emulator. Submit unverified source-code hypotheses as a [Discussion](https://github.com/juicedata/juicefs/discussions), not a bug report.
- Check [`.github/WONTFIX.md`](.github/WONTFIX.md) for categories of issues and PRs that maintainers do not plan to accept or fix.
- Separate observed results from suspected causes and suggested reproduction steps you have not run. State which versions and environments you actually checked.
- Keep logs relevant and remove credentials and private data. Clearly describe any suspected data loss or corruption so maintainers can prioritize investigation.
- For enhancements, describe the workload, the limitation it encounters, and why existing options are insufficient. A proposed implementation is optional.

## Coding Style

- We're following ["Effective Go"](https://go.dev/doc/effective_go) and ["Go Code Review Comments"](https://github.com/golang/go/wiki/CodeReviewComments).
- Use `go fmt` to format your code before committing. You can find information in editor support for Go tools in ["IDEs and Plugins for Go"](https://github.com/golang/go/wiki/IDEsAndTextEditorPlugins).
- Write self-explanatory code. Use concise comments to explain non-obvious decisions.
- Every new source file must begin with a license header. For Go files, use the Apache 2.0 header in [`main.go`](main.go).
- Install [pre-commit](https://pre-commit.com) and run `pre-commit install`
  in the repository root.
- We use [golangci-lint](https://golangci-lint.run) for static analysis.
  See [`.golangci.yml`](.golangci.yml) for configuration.

## Compatibility Requirements

- Keep metadata and dump/load formats backward compatible. Older clients must not silently drop new fields when rewriting records.
- If mixed client versions are unsafe, raise `MinClientVersion` and wait for older clients to exit before enabling the change.
- Preserve [FUSE option names and defaults](pkg/fuse/fuse.go). Check how [graceful restarts](cmd/mount_unix.go) normalize older configurations and compare [`FuseOptions` using `StripOptions`](pkg/vfs/vfs.go).

## Sign the CLA

Before you can contribute to JuiceFS, you will need to sign the [Contributor License Agreement](https://cla-assistant.io/juicedata/juicefs). There're a CLA assistant to guide you when you first time submit a pull request.

## What Makes a PR Ready for Review

- Explain the problem or use case, why the change addresses it, and any known limitations or open design questions.
- Keep PRs small and focused. Submit unrelated features, refactoring and formatting changes separately. Explain the benefit of style-only changes.
- Cover behavior changes with focused regression tests, reusing existing coverage where it already verifies the behavior. Record the commands and results, and identify checks you could not run. Documentation-only changes do not need code tests.
- Keep related test cases together by extending existing tests where practical.
- For behavior changes in `pkg/meta/`, use shared tests to verify identical behavior across Redis, SQL and KV.
- Explain any impact on [compatibility](#compatibility-requirements) or failure recovery.
- Update the relevant English and Chinese documentation for user-facing behavior changes.
- Review your own diff, follow the coding style, and use explanatory commit messages.

Maintainers may ask for missing evidence, a narrower scope or a design discussion before reviewing the implementation. A successful CI run supports the review but does not establish that the approach is correct.

## Contribution Flow

This is a rough outline of what a contributor's workflow looks like:

1. Create a topic branch from where to base the contribution. This is usually `main`.
1. Make commits of logical units.
1. Make sure commit messages are in the proper format.
1. Push changes in a topic branch to a personal fork of the repository.
1. Submit a pull request to [`juicedata/juicefs`](https://github.com/juicedata/juicefs/compare) using the [PR template](.github/PULL_REQUEST_TEMPLATE.md).
1. The PR must receive approval from at least one maintainer before it be merged.

Happy hacking!

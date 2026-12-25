---
name: Bug Report
about: Report a bug encountered while operating JuiceFS
labels: kind/bug
---

<!--
Keep the report focused on one problem and link related issues or PRs.
A source-code hypothesis alone (or a mock/emulator-only reproduction for a
backend bug) is not sufficient evidence for a bug report; post unverified
hypotheses in GitHub Discussions instead. Check .github/WONTFIX.md before filing.
Remove credentials and private data from commands and logs.
Report what you know; a root-cause analysis is not required.
Fill in the relevant environment fields; mark unknown or inapplicable details.
-->

**What happened**:

**What you expected to happen**:

**How to reproduce it (as minimally and precisely as possible)**:

<!--
Include the steps you actually ran and the observed output. For intermittent
failures, give the workload, frequency and relevant logs if a reliable repro is
not available. Label suggested commands you have not run as unverified.
-->

**Anything else we need to know?**

<!--
Optional: affected versions you checked, relevant logs or code paths, related
issues, and workarounds. Separate suspected causes from observations. If AI
generated substantial analysis or report text, briefly describe its use.
-->

**Environment**:

- JuiceFS version (use `juicefs --version`) or SDK name and version:
- Access method (FUSE, gateway, SDK, etc.) and relevant options:
- Cloud provider or hardware configuration running JuiceFS:
- OS (e.g `cat /etc/os-release`):
- Kernel (e.g. `uname -a`):
- Object storage (cloud provider and region, or self maintained):
- Metadata engine info (version, cloud provider managed or self maintained):
- Network connectivity (JuiceFS to metadata engine, JuiceFS to object storage):
- Others:

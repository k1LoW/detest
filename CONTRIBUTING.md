# Contributing to detest

Thank you for your interest in detest. Issues are welcome. Pull requests are not accepted, for the reason below.

## How detest is developed

detest is developed by its maintainer together with an AI agent. Many issues are found and filed by the agent during its work, and the agent fixes them under the maintainer's judgment. Which behaviors of a real database server detest must match exactly, which it rejects as unsupported, and which it may approximate are decided by the guidelines in [AGENTS.md](AGENTS.md). The accumulation of those decisions, made between the maintainer and the agent, is the most important part of the project.

A pull request from outside, whether written by a person or by an AI, adds a diff the maintainer's agent could produce, and the burden of reviewing it. This is not a judgment on the quality of any pull request. It is how detest is developed. Pull requests are closed without being merged, so please open an issue instead.

## Opening an issue

An issue is the way to contribute. A good issue makes the problem reproducible and the decision easy.

### Bug reports

- The version of detest and Go, and the database kind (PostgreSQL or MySQL).
- The smallest test that shows the problem. When detest reported a violation, include the schedule printed after `DETEST_REPLAY=`.
- What you expected and what happened.

### A simulated database behaves differently from the real server

- The statements, the schema they run against, and the isolation level.
- What the real server returns, such as rows, the error code, or the affected-row count, and the server's version.
- Why the difference can change what your application observes. AGENTS.md describes how a difference is judged, and a difference that cannot change an outcome of the application's concurrent execution is out of scope.

### Proposals

- The use case and why the current API cannot serve it.
- The shape of the API you have in mind, if any. The final shape is decided on the issue and may differ from the proposal.

A local patch you used to confirm an idea is welcome as a note in the issue, but please do not open a pull request with it.

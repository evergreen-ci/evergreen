# Contributing to Evergreen

We only accept pull requests from MongoDB employees. This page is our policy for PRs from employees outside the Evergreen team, which we call outside contributions. We only accept the kinds of PRs listed below. For anything else, [file a ticket](#filing-an-evergreen-ticket) instead of opening a PR. If a PR doesn't fit this policy, we'll close it and link it here.

AI-assisted PRs are fine. We judge the change and its description, not the tool that wrote it. That being said, be mindful of agentic PR descriptions, which can be long and difficult to understand. Help us help you by tailoring your PR to describe the problem at hand, a rough summary of how you solved it, and any other relevant context.

## Which pull requests we accept

These are the only outside PRs we accept:

- **Small bug fixes**, unless the PR:
  - Serves only one team's niche use case.
  - Needs a UI follow-up.
  - Needs a staging deploy or staging access, for example because it touches a feature that crosses systems within Evergreen.
  - Changes more than 300 lines. Tests count toward the limit, generated code doesn't.
- **Performance improvements** with a well-defined scope, clear metrics with before and after data that show the improvement, and effectively no behavior change.

We don't accept PRs for features or larger changes. [File a ticket](#filing-an-evergreen-ticket) instead and we'll triage it.

Every accepted PR must also:

- Explain why the change is needed.
- Include tests.
- Have a human-readable description that follows the [pull request template](https://github.com/evergreen-ci/evergreen/blob/main/.github/pull_request_template.md).
- Have a Jira ticket whose description explains the context and reasoning behind the change. A ticket created from the PR starts as a copy of the PR description, so update it.
- Link any tickets that depend on this change to the PR's Jira ticket.
- Have an author who answers review questions. We close PRs after 2 weeks without a response.
- Follow up work: if the change is needed for downstream work, link the ticket in which the change will be used.

## Filing an Evergreen ticket

File tickets in the [DEVPROD Jira project](https://jira.mongodb.org/projects/DEVPROD) with the Evergreen component. Include:

- **Impact:** who is affected, how often, and whether you're blocked or have a workaround.
- **Goal:** what you're trying to accomplish and how you'd use this.
- **Details:** anything we'd need to act on it, like a link to an example task or patch, any screenshot you mention, or a deadline date.

The team triages new tickets once a week. If something is high impact or a priority, post it in [#ask-devprod](https://mongodb.enterprise.slack.com/archives/C69UXN1CP).

## Making the change

- Follow [AGENTS.md](https://github.com/evergreen-ci/evergreen/blob/main/AGENTS.md). It has our Go conventions, the checks CI runs, and when to bump the agent or CLI version.
- If you change user-facing behavior, update the [Evergreen docs](https://docs.devprod.prod.corp.mongodb.com/evergreen/Home/) in `docs/`.
  <!-- Doc page can also be found at docs/Home.md -->
- Never commit credentials or pass them in as [patch parameters](https://docs.devprod.prod.corp.mongodb.com/evergreen/Project-Configuration/Parameterized-Builds), since parameters are not private.
  <!-- Doc page can also be found at docs/Project-Configuration/Parameterized-Builds.md -->

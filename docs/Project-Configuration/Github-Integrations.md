# GitHub Integration

Specific GitHub pull request behavior can trigger behavior in Evergreen.

## Help Text

```bash
evergreen help
```

We have documentation here but we also provide it on the PR itself. It will display commands that are available for your project, with some context about when to use them. If PR testing isn't enabled for the branch but [PR testing is set up for untracked branches](../Project-Configuration/Repo-Level-Settings#how-to-use-pr-testing-for-untracked-branches) then we will also still show the related GitHub Pull request commands (detailed below).

## GitHub Pull Request Testing

Evergreen has an option to create patches for pull requests and this can be defined on the project page.

If "Automated Testing" is enabled, Evergreen will automatically create a patch for each pull request opened in the repository. It will also create a patch for every subsequent push to the pull request as well as automatic base changes.

If you'd like the option of creating patches but wouldn't like it to happen automatically, you can enable "Manual Testing".

You can read more about these options [here](../Project-Configuration/Project-and-Distro-Settings#github-pull-request-testing).

### Retry a patch

```bash
evergreen retry
```

Sometimes Evergreen has trouble creating a PR patch, due to internal server errors or GitHub flakiness. Commenting `evergreen retry` will attempt to recreate this patch. This can also be used to submit a new patch.

If the latest commit of a PR has no patch when "Merge when ready" (auto-merge) is enabled on it, Evergreen creates one automatically.

### Set PR patches to reuse a patch definition

```bash
evergreen keep-definitions
```

By default, `evergreen retry` will create a new patch using the default GitHub PR patch definition. If you comment `evergreen keep-definitions`, the latest patch you ran (including all tasks that were manually scheduled) will be used to select tasks to run in newer PR patch definitions. Any new patches in the PR will reuse that template patch's definition.

Note that if you schedule more tasks in a patch created after `evergreen keep-definitions` and wish to overwrite the existing patch definition to use the new one, you'll have to comment `evergreen keep-definitions` again.

### Stop PR patches from reusing a patch definition

```bash
evergreen reset-definitions
```

If you used `evergreen keep-definitions`, then `evergreen reset-definitions` will reset your PR patches back to using the original GitHub PR patch definition.

### Skip CI Testing

Sometimes you may want to avoid having Evergreen create patches (perhaps because the work is in progress, or testing isn't relevant yet).
Simply including `[skip-ci]` or `[skip ci]` in the PR title or the first 100 characters of the description will prevent Evergreen from creating a patch (both from commits and `evergreen retry` comments)
until the label is removed and a new commit or `evergreen retry` comment is pushed.

### Create a patch for manual testing

```bash
evergreen patch
```

If your project is configured for manual testing, then Evergreen will only add GitHub checks to the PR when prompted, as opposed to for every commit. Commenting `evergreen patch` will trigger this.

```bash
evergreen patch --alias <alias> [--alias <alias>]...
```

Override the default GitHub PR patch definition with custom aliases.

### Refresh GitHub checks

```bash
evergreen refresh
```

Sometimes Evergreen has trouble sending updated GitHub statuses, so the checks on the PR may not accurately reflect the state of patch on Evergreen. This is especially troublesome when the repository requires passing checks. To re-sync the GitHub checks with Evergreen, comment `evergreen refresh` on the PR.

### GitHub status names

Evergreen sends these statuses to GitHub, which you can use as required status checks:

- `evergreen` for the whole patch.
- `evergreen/<build_variant_name>` for each build variant. This uses the variant's `name`, not its display name.
- `evergreen/<child_project_identifier>` for each child patch. When a patch has more than one child patch, all but one of them get a number appended (for example, `evergreen/<child_project_identifier>/1`). Which child patch gets which number can change between patches, so if a patch has more than one child patch, don't require any of its child patch statuses.

On PRs, Evergreen only sends a variant's status if the base branch requires it. The `evergreen` status and child patch statuses are always sent, and merge queue patches still send a status for every variant.

To require a variant whose status isn't being sent yet, add a [ruleset](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/about-rulesets) for the branch and type the exact status name into its required status checks. The classic branch protection UI only lets you pick checks that reported recently, so the variant won't show up there. If you use classic branch protection, a repo admin can add it with the GitHub API instead:

```bash
gh api -X POST repos/<owner>/<repo>/branches/<branch>/protection/required_status_checks/contexts \
  -f 'contexts[]=evergreen/<build_variant_name>'
```

Make sure the variant runs on every PR before requiring it. A required status that's never sent blocks the PR, stuck on "Waiting for status to be reported".

Required checks are looked up when a patch is created, so open PRs only pick up a newly required status after a new commit is pushed.

### Handling same SHA PRs

GitHub only allows one set of statuses for every commit SHA. If you have a situation where you have two PRs where the HEAD commit is the same, Evergreen will only create a patch for the first one and will make a comment on the second one explaining why. In general, if your tasks do not require the context of the PR (most notably the branch name, which is known to be used in some s3.put tasks), then the status displayed for the PRs will be correct. If the tasks do require the context of the PR, you may comment 'evergreen retry' and force Evergreen to abort currently running patches in favor of a new one in the context of the PR you have commented on.

## GitHub Merge Queue

See [GitHub Merge Queue](../Project-Configuration/Merge-Queue.md) for more information.

## GitHub Hooks

Evergreen receives GitHub Events through the Evergreen GitHub App that's installed on your repository.
When looking through the events on the GitHub app, some events may be labeled as `timed out.` This
is expected because GitHub expects to receive a response within 10 seconds of sending the event but
some Evergreen operations, like creating a version, can take longer than that. For more accurate debugging,
we recommend asking the Evergreen Slack channel for help.

## Github Check Runs

Evergreen offers integration with the GitHub checks API. Users have the option to specify check runs with or without output and they will then be sent to GitHub once the task finishes running. The check run will include basic information about the task such as the status and complete time as well as whatever information is sent as output.

### Configuration

A GitHub App must be configured in the project or repo settings to have more than 10 check runs defined in a project. The app must have `checks:write` permission.

To add a check run to a task, specify it in the list of tasks in the build variant definition.
Check runs cannot be defined in the task level and will be ignored if done so.

Specifying a task tag (like in the example below) will create a check run for all the tasks matching the tag. However, this means if there are more tasks matching that tag than the check run limit, it will fail the check run validation. To use the check run on a few select tasks matching the tag, we recommend separating out the tag into two (e.g. [task_tag] into [task_tag_no_check_run] and [task_task_with_check_run]) to not exceed the limit and still use the tags.

```yaml
pre:
  - command: git.get_project
    params:
      directory: src
tasks:
  - name: print_apple
    commands:
      - command: shell.exec
        params:
          script: echo "this is a task"
buildvariants:
  - name: ubuntu2204
    display_name: Ubuntu 22.04
    run_on:
      - ubuntu2204-small
    tasks:
      - name: "print_apple"
        create_check_run:
          path_to_outputs: "src/output.json" ## this file will be checked after the task finishes running
      - name: "valid_check_run"
        create_check_run:
          path_to_outputs: "" ## Evergreen will create a default output if a path is not specified
      - name: ".task_tag" ## this will create a check run for every task tagged with `[task_tag]`
        create_check_run:
          path_to_outputs: ""
    expansions:
      checkRun_key: apple
```

The `path_to_outputs` value is a path relative to the task's working directory (`${workdir}`), **not** the cloned repository. If `git.get_project` clones into a subdirectory (e.g. `directory: src`), the path must include that prefix — for example, `src/output.json` as shown above. A common mistake is writing the file from a script running inside `src/` and configuring `path_to_outputs` without the subdirectory prefix; Evergreen will look for the file at `${workdir}/output.json` and not find it.

The output json file can specify the following fields. Required fields are only required if an output file is specified. Please see [the github docs](https://docs.github.com/en/rest/checks/runs?apiVersion=2022-11-28#create-a-check-run) for the most up to date information on supported fields.

- `title`: required, title of the check
- `summary`: can use markdown
- `text`: optional
- `annotations`: optional, array of objects with the following parameters
  - `path`: required, path of the file to add an annotation to. For example, assets/css/main.css.
  - `start_line`: required, start line of the annotation. Line numbers start at 1.
  - `end_line`: required, end line of the annotation.
  - `start_column`: optional, start column of the annotation. Annotations only support start_column and end_column on the same line. Omit this parameter if start_line and end_line have different values. Column numbers start at 1.
  - `end_column`: optional, end column of the annotation. Annotations only support start_column and end_column on the same line. Omit this parameter if start_line and end_line have different values.
  - `annotation_level`: required, level of the annotation. Can be one of: notice, warning, failure
  - `message`: equired, short description of the feedback for these lines of code. The maximum size is 64 KB.
  - `title`: optional, title that represents the annotation. The maximum size is 255 characters.
  - `raw_details`: optional, details about this annotation. The maximum size is 64 KB.

Evergreen supports using expansions in the output file, but please be careful to not pass any keys or sensitive data.

### Example output.json file

```json
{
  "title": "This is my report for ${checkRun_key}",
  "summary": "We found 6 failures and 2 warnings",
  "text": "It looks like there are some errors on lines 2 and 4.",
  "annotations": [
    {
      "path": "README.md",
      "annotation_level": "warning",
      "title": "Why did the line of code change its mind",
      "message": "Because it had too many branches and decided to 'git' back on track!",
      "raw_details": "Do you mean this other thing?",
      "start_line": 2,
      "end_line": 2
    }
  ]
}
```

### Interacting with the GitHub UI

Once a check run is created with GitHub, a GitHub status will be posted to the PR.
![Check Run Status](../images/check_run_status.png)

When applicable, annotations will be visible in the files tab.
![Check Run Annotation](../images/check_run_annotation.png)

The checks can also be viewed in the checks tab.
![Check Run Checks Tab](../images/check_run_checks_tab.png)

The check run will include a `view more details` link which will link back to the corresponding evergreen task. The task can be restarted with the re-run button on the check run.

### Restrictions

- Check runs only apply to PR patches
- There is a limit on how many check runs can be added per version. This limit is set by evergreen based on demand and available resources and is subject to change.

## Dynamic GitHub Access Tokens

Evergreen offers the [github.generate_token](Project-Commands#github_generate_token) project command that dynamically generates a short lived token from a user-provided GitHub app. Before you can use the command you will need to set up your github app in your project settings. This feature is also available as a [repo-level setting](Repo-Level-Settings).

> Note: Adding a GitHub app to your project setting won't automatically impact your tasks. The `git.get_project` command will not default to it. It will simply enable you to use the `github.generate_token` command if and when you choose to.

If you run into any issues, please see our [FAQ](../FAQ/Dynamic-Github-Tokens-FAQ#dynamic-github-access-tokens).

If you don't already have a github app, please request one [here](https://jira.mongodb.org/plugins/servlet/desk/portal/95/create/1502?).

### Saving An App Id and Key

To get started, save your app ID and app key in your project settings in the GitHub App Settings tab. ![save-app.png](../images/github-app-save.png)

Once an app id and key are saved, the app id will remain visible, but the app key will be redacted. If you need to make any changes to it, you can delete it and save it again.

### Restricting Generated Tokens

When tokens are generated by the github.generate_token project command, they will, by default, only have `contents: read` permissions, so they can clone but cannot write to GitHub. To give a token other read permissions or any write access, specify the permissions it should have in the [github.generate_token command](Project-Commands#github_generate_token). Permissions can also be restricted in project settings.

To restrict it in project settings, start by creating a GitHub permission group in the GitHub Permission Groups tab.

![permission-group.png](../images/github_permission_groups.png)

For a list of available permission types and levels, please take a look at `properties of permissions` in [the github documentation](https://docs.github.com/en/rest/apps/apps?apiVersion=2022-11-28#create-an-installation-access-token-for-an-app).
Creating a permission group will on it's own not have any affect until it's applied to a requester type.

Once you have created a permission group, head back over to the GitHub App Settings page and assign the group to all the requester types that you want to restrict to that permission group. For example, if you select "clone only" from the dropdown for `GitHub Pull Request`, any tokens generated by pull request patches will only have `contents:read` permissions and nothing else.

![github token requester type](../images/github_token_requester.png)

### Tokens Restricted in Both Project Settings and The Command

If token restrictions are specified both in the project configuration file under the `github.generate_token` project command directly and in project settings, the generated token will have the most restrictive intersection of the two.

For example, if the project settings for the requester specifies

```json
{
    checks: write
    pull-request: write
    actions: read
}
```

and the command specifies

```json
{
    pull-request: read
    actions: write
}
```

The permissions for the resulting token will be

```json
# note that checks not being specified is the
# equivalent of asking for no secret permissions

{
    pull-request: read
    actions: read
}
```

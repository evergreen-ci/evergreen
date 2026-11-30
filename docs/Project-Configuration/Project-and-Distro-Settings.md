# Project and Distro Settings

The Project and Distro settings pages can be found at the right side
dropdown on the navigation menu. All users can access the distro
settings page and Project Admins and Superusers can access the project
settings page. All users can access basic project information via the /projects route
(this omits project variables, task annotation and workstation settings, and container secrets).

## Types of Special Users

### Superusers

Superusers can be set in the Evergreen settings file and have access to
all Evergreen projects and Evergreen distro settings.

### Project Administrators

Project Administrators have access to specific projects that they
maintain and can be set by an Evergreen Superuser in the Project
Settings page for that specific project. After adding the user's
Evergreen username to the list of Administrators, that user will be able
to access the Project Settings page for that project only and modify
repository information, access settings, alerts, and keys.

### Service Users

Service users cannot be managed through MANA. Instead, they have a special
role called `api_user_access`. This role grants them permission to submit
patches and to edit tasks (restart, set priority, abort) in unrestricted
projects. If a service user needs permission to submit patches on behalf
of another user, the Evergreen team must grant this explicitly.

### Permissions Requested with MANA

Functionality has been added to Mana to make permission requests more
granular. Mana Entitlements can specify whether the user should have
read or write (or no) access to project settings, logs, task
annotations, and more. These can be requested for specific members or
for entire guilds. The project admins (or Evergreen admins, if no
project admins exist) are then able to approve/reject requested access
for their project.

In order to access this functionality, you must look up the MANA resource
with the type `Evergreen Project` with the name of the project that
permissions need to be requested for on [MANA](https://mana.corp.mongodbgov.com/).
Using the filter icon to only view resources of type `Evergreen Project` makes this easier.
Once the project is selected, click on the `Request Access` button and fill out the
`Requesting for` field to see the specific types of permissions that can be
requested on Evergreen as pictured below.

![update_mana_permission.png](../images/update-mana-permission.png)

If you'd like to use Entitlements for entire teams, then the team
should be part of a Guild, as this is refreshed every day and better
supports employees moving teams. Guilds can also dynamically add users
who match certain characteristics.

To verify what permissions have been granted to a specific user, use the [permission-details API endpoint](../API/REST-V2-Usage#tag/users/paths/~1users~1{user_id}~1permission-details/get).

## Project Settings

The Project Settings file displays information about the Project itself,
as well as configurable fields for managing your project

There are two types of users that can view and edit these settings:
Superusers and Project Admins.

### General Project Settings

If a Project Administrator wants Evergreen to discontinue or start
tracking a project, it can be changed via the Enabled and Disabled radio
buttons. The display name field corresponds to what users will see in
the project dropdown on the navigation bar. Admins can change the
location or name of the config file in the repository if they would like
to have Evergreen run tests using a different project file located
elsewhere, or if they move the config file. The batch time corresponds
to the interval of time (in minutes) that Evergreen should wait in
between activating the latest version. For more on batch time and how
it differs from cron and [periodic builds](Project-and-Distro-Settings#periodic-builds), see [controlling when tasks run](Controlling-when-tasks-run).

Admins can modify which GitHub repository the project points to and
change the owner, repository name, or branch that is to be tracked by
Evergreen.

Admins can also set the branch project to inherit values from a
repo-level project settings configuration. This can be learned about at
[Using Repo Level Settings](../Project-Configuration/Repo-Level-Settings).

#### Spawn Host Script Path

The spawn host script path provides an option to run a script from your repo
when a spawn host starts. This should be specified as a file path relative to
the project root.

Warning: be careful if the script is meant to run on Windows. On Windows, this
script does _not_ run as Administrator but rather as a separate service user
(mci-exec), so you may see differences in things like file permissions and the
user's home directory (which is `/home/mci-exec` rather than
`/home/Administrator`). If the script is supposed to run on Windows spawn hosts,
your script has to handle user-specific things like using `/home/Administrator`
since user-dependent environment variables like `${HOME}` will not be what you
expect.

### Project Flags

Under project flags, admins have a number of options for users to configure what
runs for their project. For example, admins can enable the ability to unschedule old
tasks if a more recent commit passes, or configure tasks to stepback on failure to
isolate the cause.

Check out the settings on the page to see more options.

#### Stepback Bisection

By default, Evergreen does linear stepback which attempts to find out where a
task failed by activating previous commits as needed.

Admins can enable Stepback Bisection which recursively divides the commits
in half to reduce the tasks taken from O(n) to O(logn).

#### Stepback Push Triggers

By default, stepback only activates tasks in versions with the same requester as the failing task, so stepback on a
mainline version skips versions created by [push level triggers](#project-triggers), such as versions for module
commits.

Admins can optionally enable Stepback Push Triggers so that stepback on mainline and push level trigger versions
steps back through both kinds of versions, which lets it find failures caused by a module commit. When it's on,
versions created by task and build level triggers are still skipped.

#### Virtual Tasks

Project admins can enable virtual tasks to allow tasks in the project to be defined as
[virtual tasks](Virtual-Tasks). A virtual task can have its results pushed by
another task in the version instead of running on a host. If virtual tasks are
disabled, any tasks defined as virtual are not created.

#### Repotracker Settings

By default, Evergreen creates mainline commits (also known as waterfall versions or
cron builds) for enabled projects.

Note that the repotracker requires at least one task to be scheduled to run for it to properly create a commit version. If all build variants or tasks have `activate: false`, the repotracker will not be able to pick up new commits. Ensure that at least one task in your project is configured to run to trigger the repotracker.

Admins can prevent projects from creating mainline commits by **disabling repotracking**,
while still allowing for other kinds of versions (periodic builds, patches, etc).

Additionally, admins can **Force Repotracker Run** to check for new commits if needed
(Evergreen occasionally misses commits due to misconfiguration or GitHub outages).
(Users for the project can also trigger the repotracker via an undocumented rest route.)

The repotracker does not guarantee every commit runs their corresponding version, please see [run every mainline commit](#run-every-mainline-commit) for more details.

**Important: Do not rewrite commit history on tracked branches.** The repotracker polls
the GitHub API for commits on the tracked branch and processes all commits between the
branch HEAD and the last commit it has seen. If the commit history on a tracked branch is
modified — for example, by force-pushing rebased commits, or by merging another branch
while preserving its commit history — the repotracker will treat any previously unseen
commits as new and create versions for them. This can result in unexpected versions being
created and activated for commits that were not originally part of the tracked branch. To avoid
this, use squash merges or other strategies that do not rewrite the commit history
of the tracked branch.

### Task Ownership Settings

Project admins can require that tasks added by
[`generate.tasks`](Project-Commands#generatetasks) carry at least one tag that
has a matching prefix. The tag must be on the task itself; build variant tags do
not count.

In the task ownership settings, admins can configure:

- **Generated task validation prefix**: the prefix that generated tasks must
  have on at least one of its tags.
- **Track generated task tag validation**: Tracks generated tasks
  that fail tag validation. Failing tasks are reported to Honeycomb under the
  [`generate_tasks_tag_validation_failures` span](Task_Traces#tag-validation-tracking);
  task generation is not affected.
- **Block generated tasks on tag validation**: Fails the `generate.tasks`
  command and generates no tasks if any generated task fails tag validation.

### Access and Admin Settings

To set a Project Administrator edit the
Admin list (which can only be viewable by Superusers or Project Admins
for the project) for the project by adding the Evergreen username to the
list and saving the project settings.

Not pictured, the Restricted Project checkbox controls whether logged-in
users have basic access to the project (able to view tasks and logs,
able to submit patches). If checked, users will by default not have any
access, and access must be manually granted through an external system
via the REST API. The default for this setting is to allow logged-in
users basic access to this project.

### Variables

Admins can store project variables that can be referenced in the config
file via an expansion.

Project variables have three tiers, which differ in who can see the value
and which tasks receive it:

| Tier       | Visibility                                         | Delivered to                                                                                                  | Typical uses                                                                                                                                |
| ---------- | -------------------------------------------------- | ------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| Public     | Visible to anyone who can view the project         | Every task, including patches and PRs                                                                         | Non-sensitive configuration, feature flags, URLs                                                                                            |
| Private    | Redacted from the UI, API responses, and task logs | Every task, including patches and PRs from non-admin users                                                    | Values that should not appear in logs or the UI but are safe to expose to any patch, such as internal identifiers or low-sensitivity tokens |
| Admin only | Redacted like private variables                    | Only tasks from mainline commits, periodic builds, or trigger versions, or tasks activated by a project admin | Values that should be limited to trusted builds, such as release signing credentials or cloud credentials                                   |

Note that the private tier controls _display_: it hides the value from
logs, the UI, and API responses, but the plaintext value is still delivered
in full to the task environment of any patch on the project. The admin-only
tier is the one that changes which tasks receive the value.

Options:

- Checking **private** makes the variable redacted so the value won't be
  visible on the projects page or by API routes. Private variables will
  also be redacted from task logs, and after saving them, private
  variables cannot be retrieved. Note that private
  variables may still be accessible on [debug spawn hosts](../Hosts/Debug-Spawn-Hosts.md) by users,
  since these hosts run tasks on behalf of the user, which requires fetching expansions as part of that
  process. For values that must not be accessible even on debug hosts, use **admin only** instead, as these will be restricted even on debug spawn hosts.
- Checking **admin only** restricts the variable so it is only available
  to tasks in mainline commits, periodic builds, or trigger versions, or
  to tasks activated by a project admin.

Project variables have some limitations:

- Project variable names can consist of alphanumeric characters, dashes (`-`),
  underscores (`_`), and periods (`.`). Other special characters are not
  allowed.
- Project variable names cannot contain the suffix `.gz`.
- Project variable names must be unique.
- Project variable names and values cannot be an empty string.
- A project variable's value cannot exceed 8 KB in length. If you need to store
  a value longer than 8 KB, you can store it in multiple variables and
  concatenate them together in a script when your task runs.

#### Admin Only

Admin-only variables are injected into a task's environment only when the task
belongs to a mainline commit, periodic build, or trigger version, or when the
task was activated by a user with project admin permissions. Patches and PRs
activated by non-admin users will not have access to these variables.

Note that access is determined by who activated the task, not who authored
the code being run. If a project admin schedules or restarts a task in a
patch created by another user, that task runs the patch author's code but
still receives admin-only variables.

### Aliases

Aliases can be used for patch testing, merge queue testing, GitHub PRs,
GitHub checks, git tag triggers, project triggers, and patch triggers.

For most aliases, you must define a variant regex or tags, and a task
regex or tags to match. The matching variants/tasks will be included for the
alias. If matching by tags, alias tags support a limited set of the [tag
selector syntax](../Project-Configuration-Files/#task-and-variant-tags).
In particular, it supports tag negation and multiple tag criteria separated by
spaces to get the set intersection of those tags. Unlike the project tag selector
syntax linked above, alias tags should not be prefixed by a period.

For example, when defining task tags:

- `primary` would return all tasks with the tag `primary`.
- `!primary` would return all tasks that are NOT tagged with "primary".
- `cool !primary` would return all items that are tagged "cool" and NOT tagged
  with "primary".
- `!cool !primary` would return all items that are NOT tagged "cool" and NOT tagged
  with "primary".
- `!.cool !.primary` is invalid and will not work as expected. Alias tags should not
  be prefixed by a period.

Important note: Each tag definition is considered independently, so as long as a task
fully matches one tag definition, it will be included. In other words, the matching
variants/tasks are the set union of all the individual tag definitions.

For example:

- `["!cool", "!primary"]` would return all items that are not tagged "cool" OR not tagged
  "primary". That means that something with the tag "cool" (because it's !primary)
  and something with the tag "primary" (because it's !cool) will still be included.
- `["!cool !primary"]` would return all items that are not tagged "cool" AND not tagged
  with "primary". That means only items that don't have these tags will be included.

Aliases can also be defined locally as shown [here](../CLI#local-aliases).

#### Multiple Aliases

A patch can be run with multiple aliases specified via the CLI. A deduplicated set of tasks from all specified patches will be scheduled, as long as parameters on all aliases match after user-supplied parameter overrides are applied.

### GitHub Pull Request Testing

Definitions for this section exist under the GitHub "Pull Request Testing" tab.

Enabling "Automated Testing" will have Evergreen automatically create a patch for
each pull request opened in the repository as well as each subsequent
push to each pull request. In order for this to work, you must fill out
at least 1 row in the section titled "GitHub Patch Definitions," as
those define what tasks will be run in this patch.

The status of each build and the patch overall will appear as GitHub statuses
under your pull request. These will update as tasks in your PR complete. All the
tasks selected by the GitHub patch definition **must** pass for the patch to be
considered successful (except if they have specific activation conditions like
`activate: false`). For example, if you unschedule some of the tasks
automatically configured by the GitHub patch definition, the GitHub build status
will refuse to show a green check until all those tasks finish running.

If you'd like the option of creating patches but wouldn't like it to happen automatically,
you can enable "Manual Testing".

![github_settings.png](../images/github_settings.png)

You can also have tasks run for a _different_ project for
each pull request opened in the repository as well as each subsequent
push to each pull request. To do that, add a trigger aliases to the
"GitHub Trigger Alias" section. Before an alias can be added, it needs
to be defined in the "Patch Trigger Aliases" section.

![github_pr_trigger_alias.png](../images/github_pr_trigger_alias.png)

For security reasons, commits by users outside of your organization will
not automatically be run. A patch will still be created and must be
manually authorized to run by a logged-in user.
Any user with the project's "Submit and edit patches" permission can authorize another user's pending GitHub PR patch, allowing work to continue when the original author cannot authorize it.

#### Label-Based PR Testing

You can conditionally include PR alias entries based on GitHub PR labels by adding a
`required_labels` field to your `github_pr_aliases` in the project YAML. This lets teams
gate specific test suites behind labels like `myproject:e2e`, reducing work on PRs that don't need those tests.

Removing labels is a no-op. Tasks that were already created are not removed. Labels added
before the PR patch finishes creating won't take effect until the next push or `evergreen retry`.

##### Configuration

Add `required_labels` to any `github_pr_aliases` entry in your project YAML:

```yaml
github_pr_aliases:
  # Always runs
  - variant: "^lint$"
    task: "^generate-lint$"

  # Only runs when the PR has the "evergreen:e2e" or "evergreen:full" label.
  - variant_tags: ["e2e"]
    task: ".*"
    required_labels:
      - "evergreen:e2e"
      - "evergreen:full"
```

For [build Variant Path Filtering](Project-Configuration-Files#build-variant-path-filtering),
label-triggered tasks still respect `paths` on their build variants. If a variant's path
patterns don't match the PR's changed files, it will not run even if the label condition is
satisfied.

#### Limiting when PR patches will run

You can optionally specify the oldest commit SHA that is allowed to be a merge base
for a PR, otherwise a PR patch will not be created. To do so, input the oldest SHA
on your project's branch you want to accept as the merge base via the 'Oldest Allowed Merge Base' field.

### GitHub Commit Checks

Definitions for this section exist under the GitHub "Commit Checks" tab.

This supports GitHub checks on commits (i.e. to be visible at
`https://github.com/<owner>/<repo>/commits`). Task/variant
regexes/tags are required, and GitHub statuses will be sent with only
the status of those tasks on the mainline commit version.

### Run Every Mainline Commit

Definitions for this section exist under the "General Settings" tab.

Although a version gets created for every commit on a project with the repotracker, it does not necessarily activate each version. Evergreen runs a job periodically that activates the latest repotracker version. This is to avoid running unnecessary versions if there are a lot of commits in a short period of time. If you would like to activate every version created by the repotracker, you can enable "Run Every Mainline Commit". This will ensure that every version created by the repotracker gets activated and runs its tasks.

#### Interaction with batchtime and cron

"Run Every Mainline Commit" does not override batchtime and cron. Batchtime will still result in only the latest task or build variant being activated after the specified batchtime. Cron will still result in only the latest task or build variant being activated at the specified cron time.

![run-every-mainline-commit-project-setting.png](../images/run-every-mainline-commit-project-setting.png)

### Triggering Versions With Git Tags

Definitions for this section exist under the GitHub "Git Tags" tab.

This allows for versions to be created automatically from pushed git tags,
and these versions will have the following properties:

- The author of the version will match the author from the original waterfall version.
- The tag must be pushed after the commit has been merged to ensure
  that the waterfall version has already been created for the
  revision.
  - It is possible to push the tag on the same line as the commit
    using `&&` but this is recommended for low-risk commits only.
- Versions are displayed on the waterfall page.
- The version is titled "Triggered From Git Tag '`<`git tag`>`':
  `<`commit message for this revision`>`"
- The expansion `${triggered_by_git_tag}` is set to the git tag that
  was pushed.
- If the same revision exists for multiple projects, Evergreen will check
  each project to determine if a git tag version should be created.

#### How to Configure Git Tag Versions

The following are the **required** steps needed to create versions from a
git tag:

##### Configure what users/teams are authorized to trigger versions with git tags for the project

![authorized_git_tags.png](../images/authorized_git_tags.png)

This must be defined in a list on the project settings page. For users,
these should be GitHub users or bot names. For teams, this should be the
slug for the team (for example, the team Evergreen Users would be
evergreen-users), and any member in the team is authorized. Both teams
and individual users can be configured.

Alternatively, you can use Mana to give users permission to trigger git
tag versions for a project; however the user will need to add their
GitHub username to their [settings
page](https://evergreen.corp.mongodb.com/settings) in order for us to connect
the GitHub user to an Evergreen user.

**NOTE**: If the person who pushed the tag is not part of the authorized users or
authorized teams, no version will be created. **If git tag versions are not being
created as you expect them to**, please first check that the tag pusher is part of
one of the above fields.

If you'd like for Git Tag triggered versions to be associated with the pusher,
ensure that they've set their GitHub username in
[their Evergreen preferences](https://spruce.corp.mongodb.com/preferences/profile).

##### Add aliases to determine what tasks will run

There are two options for aliases:

- **Define a new config file.** With this option, all tasks/variants
  in the config file will be used, so regexes/tags are not accepted.
  This is useful if you want to keep git-tag tasks and variants
  entirely separate from the main project config.
- Use the default config file, and **define task/variant regexes or
  tags** to use with the existing project configuration (as you would
  for other aliases).

##### Ensure that a valid waterfall version is created for the commit you're tagging

Evergreen uses the existing yaml to validate that this is a valid project and simplify internal logic,
as well as to ensure that the tagged commit is tested.

Example:
![git_tag_aliases.png](../images/git_tag_aliases.png)

If you choose to use the project's existing project config file, you
can set `git_tag_only` to true for tasks you only want running on
git-tag-triggered versions, or `allow_for_git_tags` to false for tasks
you don't want to run on git-tag-triggered versions).

Ambiguous behavior is outlined here:

- If the git tag that is pushed matches no git tag regexes, then no
  version will be created.
- If the tag matches only one alias, then it will either use the file
  or use the task/variants defined.
- If the git tag that is pushed matches multiple git tag regexes,
  then:
  - If one or more have a file defined, then this is ambiguous and
    no version will be created.
  - If all have variant/tasks configured, the union of these will
    determine what variants/tasks are created.

### Project Triggers

Users can specify that commits to another project (the "upstream"
project) will trigger builds in their current project (the "downstream"
project). Configure triggers **in the downstream project** from the Project Triggers
section of the project configuration page. Click "Add Project Trigger".

The purpose of a trigger is to trigger all needed tasks; as such **project triggers do not respect batchtime, cron,
or other activation settings.** To reduce the number of tasks/variants run in a trigger, we recommend supplying a
smaller config file, or an alias.

Options:

- **Project**: The upstream project identifier to listen to for commits.
- **Config file**: The path to the downstream project's config file.
  This may be the same as the main project configuration file but does
  not have to be.
- **Level**: Accepted values are task, build, and push. Task and build levels will trigger
  based on the completion of either a task or a build in the upstream project.
  - Push level triggers do not require any upstream build or task to run, but instead trigger a downstream version once
    a commit is pushed to the upstream project. This is helpful if the upstream project doesn't regularly run or create commit tasks.
  - For push level triggers, if the upstream project is a module of the downstream project's YAML,
    the manifest of the downstream version will use the commit hash of the upstream project's commit. All other modules
    keep the revisions from the previous version's manifest.
- **Status**: Specify which status of the upstream build or task should trigger a downstream version.
  (Only applicable to build and task level triggers.)
- **Date cutoff**: Do not trigger a downstream build if a user manually
  schedules a build older than this number of days.
- **Variant and task regexes**: Trigger based on these variants (if
  build-level) or variants and tasks (if task-level) completing.
- **Alias**: Run a subset of downstream tasks by specifying an alias. Otherwise, all
  tasks run. Aliases are defined on the Patch Aliases section.
- **Unschedule Downstream Versions**: If toggled, all tasks in the triggered
  downstream version will be unscheduled by default, requiring manual scheduling or stepback.
  Otherwise, all tasks will be immediately scheduled once the downstream version is created.

**Example:** to have new commits for the Evergreen project trigger end-to-end tests in Spruce,
a configuration like this could be added to **Spruce's project page:**

![project-trigger-example.png](../images/project-trigger-example.png)

In this example, notice that Spruce tasks matching the e2e alias will trigger _only if_ the Evergreen dist task succeeds (and is less than one day old, per the date cutoff), and by default the Spruce tasks are unscheduled.
(This is helpful if you only want these tasks to be available for manual scheduling or stepback.)

### Patch Trigger Aliases

Users can create aliases that can be used in patch builds (in the
"upstream" project) to kick off a child patch (in the "downstream"
project). Create aliases **in the upstream project** in the Patch
Aliases section of the project configuration page. Click "Add Patch Trigger
Alias".

Options:

- **Alias**: The name of the alias.
- **Project**: The downstream project identifier.
- **Module**: If you want tests to include the upstream project's changes,
  add the upstream project as a module in the downstream project yaml, and specify that module name here.
- **Wait on**: You can have the child patch wait on a complete (success or
  failed), success, or failed status from the parent. Otherwise, the
  child patch will run immediately. If the patch depends on the parent
  status, at least one parent task must be scheduled.
- **Patch alias, variant and task regexes**: Run a subset of tasks in the
  downstream project by specifying an alias or by specifying task and
  variant regexes.

Once the Patch alias is created, you can use it when creating a patch
build, either by appending `--trigger-alias my_alias` to the evergreen
patch command when creating a patch via the CLI, or by selecting that
alias on the patch configure page on the UI. The alias can also be
added as a GitHub Trigger Alias in the GitHub Pull Request Testing
section to kick off a child patch for each pull request opened in the
repository as well as each subsequent push to each pull request. If the
child patch tracks the same project and branch as the parent patch, the
child patch will also include the changes from the parent patch.

To pass information from the upstream patch to the downstream patch use
[downstream_expansions.set](Project-Commands#downstream_expansionsset)

**Example**: to allow testing Spruce tasks as part of patches for the Evergreen project,
a configuration like this could be added to **Evergreen's project page:**

![patch_trigger_alias_example.png](../images/patch-trigger-alias-example.png)

This makes it possible to optionally add tasks matching the defined regex to any patch.

You can select "Schedule in GitHub Pull Requests" or "Schedule in GitHub Merge Queue" to have these tasks run automatically for each PR or merge queue patch.

Additionally, because "evergreen" is defined as a module in the yaml (pictured below), the Spruce tasks will incorporate the patch changes.

![module_example.png](../images/module-example.png)

### Periodic Builds

Evergreen has the capability to periodically run a set of tasks in the
project. The Periodic Builds section of the Project Settings page allows you to specify
what should be run periodically, and how often. **This is different than build variant crons** because
a build variant cron activates build variants on _existing waterfall commits_ based on the cron you specify
(so if you want it to run daily, it’ll activate the most recent build variant at that time daily),
whereas a new periodic build will be created each interval regardless of whether there are new commits. For
more on those differences, see [controlling when tasks run](Controlling-when-tasks-run).

Options:

- Interval: (Interval or cron required) Evergreen will create a version and run the specified tasks every X hours, with
  X being specified by this field. Unless set to a future time, the first run will happen immediately after the settings are saved.
- Cron: (Interval or cron required) Evergreen will create a version on the specified [cron schedule](https://crontab.guru/)
  (i.e. Min \| Hour \| DayOfMonth \| Month \| DayOfWeekOptional). All cron schedules run in UTC timezone regardless of your local timezone. This also accepts descriptors
  such as `@daily` (reference [cron](https://godoc.org/github.com/robfig/cron) for more example),
  but does not accept intervals. (i.e.`@every <duration>`).
- Config File: The .yml file that defines tasks to run. This can be
  the same one that defines tasks for commits in the project, or a
  different one.
- Patch Alias: Optional, you can specify an already-defined patch
  alias here to limit the tasks or variants that are run.
- Message: Optional, this will be saved as the description of the
  version that ends up being created when the tasks are run.

Periodic builds can be viewed on the project waterfall page, and can be
filtered on Spruce. You can also find out about the results of
periodic builds by adding a notification subscription on the project
settings page. In the notification popup, select "when any version
finishes" with Build Initiator = Periodic Build.

Also note that periodic builds cannot currently be used to schedule
tasks for which you hope to use performance tooling, like performance
monitoring charts. Use a cron to schedule your tasks if you'd like to
use performance tooling.

### Views and Filters

#### Parsley Filters

Define default filters for your project. Users can access these filters in Parsley and apply them directly to their logs.

![parsley_filters.png](../images/parsley_filters.png)

### Virtual Workstation Commands

Users can specify custom commands to be run when setting up their
virtual workstation. See more info [here](../Hosts/Developer-Workstations#project-setup).

Options:

- Enable Git Clone: A git clone will automatically be run on the
  defined project, i.e. "git clone -b v20210623
  <git@github.com>:10gen/mms.git"
- Commands: Specify commands to be run on the project in order using
  the setup CLI command from the workstation, allowing for an optional
  working subdirectory to be passed in.

### Performance Plugin

Users can enable the performance plugin for tracking historical
performance of tasks and tests.

### Project-Level Notifications

Project admins can subscribe to notifications for when some events happen within the project.

Subscriptions defined at the repo level apply to all untracked branches and all branches that are attached to the repo.
**These are merged with project-level subscriptions**, meaning users could receive duplicate notifications if both the repo and branch
are subscribed to the same event.

Admins can set up events when:

- Any version/build/task finishes/fails - these can be filtered by build initiator (commit, patch, PR,
  periodic build).
- First failure occurs in a version, for each build or for each task name - these can be filtered by build initiator
  (commit, patch, PR, periodic build).
- A previously-passing task fails - these can be filtered by failure type (any, test, system, setup). Furthermore, to
  reduce the amount of notifications received, the re-notification interval can be explicitly set.
- A previously-passing test fails - these can be filtered by test name and failure type (any, test, system, setup).
  Furthermore, to reduce the amount of notifications received, the re-notification interval can be explicitly set.
- The runtime for any/failed task exceeds some duration (in seconds).
- The runtime for a successful task changes by a percentage.

When the event happens, the notification can be delivered via:

- Jira comment under a specific Jira issue.
- New Jira issue - must specify a Jira project and issue type.
- Slack channel or user.
- Email address.
- Webhook URL - Notifications will be sent to the specified URL, and the payload
  body will contain the same data as would be returned from [the REST API](../API/REST-V2-Usage). For
  example, if receiving notifications whenever versions finish, it'll return the
  same JSON data as requesting [a single version from the REST API](../API/REST-V2-Usage#tag/versions/paths/~1versions~1{version_id}/get).
  Admins can configure the behavior for resending notifications in case of transient failure.

### Ticket Creation

Configure task Failure Details tab options.

#### Jira Ticket Search and Create

Specify Jira projects to create and search tickets for.

Options:

- Ticket Search Projects: Jira projects for Evergreen to search
  in when looking for failures to populate the "Related Tickets
  from Jira" Failure Details tab section
- Ticket Create Project: The Jira project to file tickets for using
  the "File Ticket" Failure Details tab button. Additionally, you
  can configure the issue type.

#### Custom Ticket Creation

Specify the endpoint and secret for a custom webhook to be called when the
File Ticket button is clicked on a failing task.

Options:

- Webhook Endpoint: The endpoint to be called.
- Webhook Secret: The secret to be used for the given endpoint.

### Task Annotation Settings

Configure custom API integrations when generating failure tickets.

Options:

- Webhook: A custom setup for creating failure tickets,
  specifying an endpoint an optional secret.

### Metadata Links

Customize additional links to show on patch metadata under the Plugins section
of the project page. Projects can specify a maximum of 5 different metadata links.

Special Fields:

- `{requesters}` — defines what kind of patches to show the metadata link on (e.g. only show the link on periodic builds)
- `{version_id}` — if this is included in the metadata link, we will sub in the ID when rendering the link

This may also be added to individual tasks using `metadata_links`
for [task annotations](../API/REST-V2-Usage#task-annotations).

## Distro Settings

The Distros page allows all users to see all available distros a project
can run tasks on. As a superuser or admin, one can also add new distro
configurations to be used by other users.

Distros describe machine configuration that run tasks as well as the
worker pools were tasks execute. As a result much of the available
configuration that controls how tasks execute occurs at the distro
level. For more information about available distro choices see [Guidelines around Evergreen distros](https://wiki.corp.mongodb.com/x/CZ7yBg)

### IaC-Managed Distros

Distro configuration can be managed as code instead of through the UI. Each
distro is either **IaC-managed** or **unmanaged**.

| | IaC-managed | Unmanaged |
| --- | --- | --- |
| Source of truth | Templates in `10gen/distro-settings` | The Evergreen UI |
| Changing settings | PR against the templates | Edit the distro in the UI |
| UI edits | Reverted the next time the templates are synced | Kept, and copied into the templates |
| Template edits | Applied when the PR merges | Ignored, and replaced with the UI values |
| If deleted in the UI | Recreated from its template | Gone (dropped from the templates) |
| History and review | Every change is a reviewed commit | UI audit log only |

**If you edit an IaC-managed distro in the UI, your change will be reverted.**
Edits aren't rejected. They are short lived until the next sync, which
runs whenever the templates change. Evergreen shows a warning on the distro
settings page when a distro is IaC-managed. To change one, open a PR against
[`distro-settings`](https://github.com/10gen/distro-settings) instead; changes
take effect when the PR merges to `main`.

Two cases work differently:

- **Host allocator settings:** UI edits to these are kept. Evergreen's current
  values win unless a PR changes that field in the template.
- **Regions:** templates hold one set of settings per distro, taken from
  `us-east-1`. Once a distro is IaC-managed, every region gets the `us-east-1`
  settings (excluding AMIs), and per-region differences made in the UI are overwritten.

#### What this means for you

- **Using a distro in a project:** nothing changes. `run_on`, aliases and task
  configuration work the same for both kinds.
- **Needing a change to a distro:** for an IaC-managed distro, open a PR against
  `distro-settings` or a ticket with the DEVPROD Build team. For an unmanaged distro, 
  change it in the UI; a PR that edits only its template has no effect unless it also 
  sets `"is_iac_managed": true`.
- **Seeing what changed and when:** for IaC-managed distros, the `distro-settings`
  commit history is the change log.
- **Creating a distro:** add it to the templates (it is IaC-managed by default),
  or create it in the UI. A distro created in the UI is added to the templates
  within a weekday, as unmanaged unless you tick "IaC-managed".
- **Turning IaC management on:** tick "IaC-managed" in the UI, or set
  `"is_iac_managed": true` in the template. A distro ticked in the UI is adopted
  with its current UI settings.
- **Turning IaC management off:** set `"is_iac_managed": false` in the template
  and merge. Unticking it in the UI doesn't stick; the next sync turns it back on.
  This also deletes the distro's `-compliant` copy, if it has one.
- **Deleting a distro:** set `"delete": true` on it in the templates and merge,
  whether it's IaC-managed or not. Removing its template doesn't delete it.
  Deleting a distro also deletes its `-compliant` copy.
- **AMI updates:** new AMIs are deployed automatically to every distro for the
  image, IaC-managed or not.

The REST API exposes `is_iac_managed` and GraphQL exposes `isIaCManaged` on each distro.

#### Managed fields

Templates manage only the fields below, which use the names from the
[REST API distro model](../API/REST-V2-Usage). The list comes from
[`payload_definitions.json`](https://github.com/10gen/distro-settings/blob/main/definitions/payload_definitions.json).
Fields that aren't listed, such as `planner_settings`, `icecream_settings`,
`cost_data` and `task_host_overrides`, are never sent from the templates, so
they keep whatever is set in the UI.

| Area | Fields |
| --- | --- |
| General | `name`, `aliases`, `arch`, `image_id`, `note`, `warning_note`, `disabled`, `admin_only`, `user_spawn_allowed`, `valid_projects`, `single_task_distro`, `is_cluster`, `is_virtual_workstation`, `is_iac_managed` |
| Provider | `provider`, `provider_account`, `provider_settings` (see below) |
| Host setup | `setup`, `setup_as_sudo`, `user`, `exec_user`, `work_dir`, `authorized_keys_file`, `ssh_options`, `expansions`, `mountpoints`, `disable_shallow_clone`, `container_pool` |
| `bootstrap_settings` | `method`, `communication`, `client_dir`, `jasper_binary_dir`, `jasper_credentials_path`, `root_dir`, `service_user`, `shell_path`, `env`, `precondition_scripts`, `resource_limits` (`num_files`, `num_processes`, `num_tasks`, `locked_memory`, `virtual_memory`) |
| Scheduling | `finder_settings.version`, `dispatcher_settings.version` |
| `host_allocator_settings` | `version`, `minimum_hosts`, `maximum_hosts`, `auto_tune_maximum_hosts`, `acceptable_host_idle_time`, `future_host_fraction`, `rounding_rule`, `feedback_rule`, `hosts_overallocated_rule` |
| `home_volume_settings` | `format_command` |

Each entry in `provider_settings` can set `region`, `ami`, `instance_type`,
`user_data`, `merge_user_data_parts`, `mount_points` (`device_name`,
`virtual_name`, `volume_type`, `size`, `iops`, `throughput`), `is_vpc`,
`vpc_name`, `subnet_id`, `subnet_tag_name`, `subnet_tag_value`,
`security_group_ids`, `do_not_assign_public_ipv4_address`,
`elastic_ips_enabled`, `enable_nested_virtualization`,
`iam_instance_profile_arn`, `key_name`, `hosts` (static hosts),
`build_type`, `image_url` and `docker_registry_user`.

For distros with `auto_tune_maximum_hosts`, Evergreen sets `maximum_hosts`
itself, so the templates leave it out.

#### Private-subnet (`-compliant`) distros

Some IaC-managed distros have a parallel copy named `<distro>-compliant`, for
example `ubuntu2204-small-compliant`. Hosts for these distros launch in private
subnets without public IPv4 addresses. The original distro is unchanged, so
nothing moves until you switch your workflow's `run_on` to the copy.

A copy follows its original: AMI deploys, setup scripts, instance type and
deletion all carry over. These settings differ:

| Setting | On the copy |
| --- | --- |
| Regions | `us-east-1` only, because the private subnets only exist there |
| Networking | A private subnet, chosen per distro. No public IPv4, no Elastic IPs, and no VPC subnet prefix |
| Aliases | None. Tasks that run on the original through an alias don't run on the copy, so name the copy in `run_on` |
| Spawn hosts | Not allowed unless enabled for that distro |
| IaC management | Always IaC-managed |
| Host allocator settings | Start as the original's, with `minimum_hosts` set to 0 (see below) |

How copies work:

- **Getting a copy:** a distro gets a copy once it's IaC-managed and its family
  is in the rollout. You can't opt a distro out. Static-host distros (macOS,
  POWER, zSeries) never get copies, and neither do distros in another AWS
  account or with a provider other than `ec2-fleet` or `ec2-ondemand`.
- **Host allocator settings:** a new copy keeps no idle hosts, so it doesn't use
  private-subnet capacity before workflows switch to it. After it's created, it
  keeps its own UI values, so you can tune it separately in the UI. A PR that
  changes the original's host allocator settings changes the copy's as well,
  except for `minimum_hosts`. To set a copy's `minimum_hosts`, use the UI.
- **Turning IaC management off on the original** deletes its copy in the same
  sync.
- **Deleting the original** (`"delete": true`) deletes the copy first, then the
  original. If an unmanaged original is deleted in the UI, its copy is deleted
  automatically.
- **Other edits:** apart from host allocator settings, don't edit a copy in the
  UI. It is generated from its original and IaC-managed, so UI edits are
  reverted. Change the original instead.
- **Names ending in `-compliant` are reserved.** A distro you create in the UI
  with that suffix isn't picked up by the templates.

Limitation: tasks that create hosts with `host.create` can't use a copy yet,
because that command always requests a public IPv4 address.

For how to change templates, see the
[`distro-settings` README](https://github.com/10gen/distro-settings/blob/main/README.md).
Questions: #ask-devprod-evergreen.

### Scheduler Options

The process of scheduling tasks contains a number of distinct phases
that all execute independently:

1. _Task Finding_ identifies all runable undispatched runnable tasks
   for a distro. You can choose to include tasks which have unsatisfied
   dependencies, if the task dispatcher supports having these tasks in
   the queue. There are multiple implementations of the task finder in
   evergreen, which use different approaches to returning these
   queries. Evergreen typically uses the "Legacy" implementation in
   production because it is the most stable, but the other
   implementations are equivalent.

2. _Task Planning_ manages how tasks are ordered in the queue. We currently
   use the "tunable" implementation, which uses a point-based
   algorithm that makes it possible to tune the factors that impact
   the ordering of a task. The tunable factors are:
   - _Target Time_ is the ideal maximum number of minutes that a
     task should be in the queue.
   - _Patch Factor_ how much to weight patches over non-patch builds.
     For most workloads, privileging patches over mainline builds
     will improve the throughput of your team to complete requests,
     if patch builds are a prerequisite to committing.
   - _Git Tag Factor_ how much to weight tasks from versions triggered
     by a git tag over other versions.
   - _Time in Queue_ how much to weight tasks that have been waiting
     for a long period of time over tasks that have entered the queue
     more recently. This factor privileges older patches and newer
     mainline tasks. Modifying this value may make it easier to meet
     SLAs for task latency.
   - _Expected Runtime_ how to weight longer tasks over shorter
     tasks. Generally running longer tasks first will lead to higher
     overall throughput, at the cost of increasing the latency for
     first responses.
   - _Task Ordering_ provides the operation to interleave patches and
     mainline builds; however, you can opt prefer patches over
     mainline tasks, at the risk of starving one or the other.
   - _Group Versions_ typically evergreen will sort individual tasks
     which allows tasks from different versions to run in parallel;
     however, you can tell evergreen to group all tasks from a single
     version in the queue together.

   If dependencies are included in the queue, the tunable planner is
   the only implementation that can properly manage these dependencies.

3. _Host Allocation_ controls how Evergreen starts new machines to
   run hosts. The utilization-based implementation is aware of task
   groups, is the most recent implementation, and works well. All
   implementations have a slight over-allocation bias.

4. _Task Dispatching_ controls how Evergreen dispatches tasks to hosts.
   There is currently only one implementation, revised-with-dependencies,
   which is a scheduling system developed with the tunable planner and is the only dispatcher that can
   handle dependencies have not yet been satisfied.

## Version Control

A subset of the above project settings can also be specified in [config YAML](Project-Configuration-Files).
To enable this feature, the "version control" flag must be enabled on the project settings page.
![container_metadata.png](../images/version_control.png)

Once toggled, the settings specified [below](#available-fields) may be defined in YAML, rather than in the project or repo settings page.

Version-controlled configuration may be defined in the main YAML file or in [included files](Project-Configuration-Files#include).
Alias lists defined across multiple files are combined in include order, with the main config file's entries first. Settings
structs (`build_baron_settings`, `workstation_config`) may only be defined in one file; defining
them in multiple files is a validation error.

### Hierarchical Inheritance

Since these settings may be defined in either the project settings page, repo settings page, or YAML, there is a hierarchy of inheritance,
which is as follows:

1. Project settings page
2. Repo settings page
3. YAML

This means that YAML settings are overridden by repo page settings, which are overridden by project page settings. For example,
if the YAML defines a [field](#available-fields) such as `patch_aliases`, and the project / repo settings page also defines
patch aliases, the YAML settings will be ignored until the corresponding project / repo settings are cleared. This
is applicable for all settings that may be defined in YAML.

### Available Fields

The following are example configurations for how to define each setting that may be
defined in the project YAML, along with a link to its equivalent project setting.

### Project Aliases

[View setting
definition](#aliases)

### Patch Aliases

```yaml
patch_aliases:
  - alias: "patch_alias_1"
    variant_tags: ["pr_check", "pr_check_all"]
    task_tags: ["pr_check"]

  - alias: "patch_alias_2"
    variant: "^ubuntu1604$"
    task: "^test.*$"
    parameters:
      - key: "myParam"
        value: "defaultValue"
      - key: "myOtherParam"
        value: "anotherOne"
```

### Merge Queue Aliases

These apply to the [GitHub merge queue integration](../Project-Configuration/Merge-Queue).

```yaml
commit_queue_aliases:
  - variant: "^ubuntu1604$"
    task: "^smoke-test$"
```

### PR Aliases

```yaml
github_pr_aliases:
  - variant: "^lint$"
    task: "^generate-lint$"

  - variant_tags: ["e2e"]
    task: ".*"
    required_labels:
      - "evergreen:e2e"
      - "evergreen:full"
```

PR aliases support an optional `required_labels` field. When set, the alias only
includes its variants and tasks if the PR carries at least one of the
listed labels. See [Label-Based PR Testing](#label-based-pr-testing) for full details.

### Git Tag Aliases

```yaml
git_tag_aliases:
  git_tag: "v*"
  remote_path: ""
  variant_tags: ["pr_check_all"]
  task_tags: ["pr_check"]
```

### GitHub Checks Aliases

```yaml
github_checks_aliases:
  - variant: "^ubuntu1604$"
    task: "^test.*$"
```

### Scheduling Settings

[View setting
definition](#scheduling-settings)

```yaml
deactivate_previous: true
```

### Virtual Workstation Commands

[View setting
definition](#virtual-workstation-commands)

```yaml
git_clone: true
setup_commands:
  - command: "./run-test.sh"
    directory: "/etc"
```

### Ticket Creation

[View setting
definition](#ticket-creation)

```yaml
build_baron_settings: # This name is a holdover from legacy naming.
  ticket_create_project: EVG
  ticket_search_projects:
    - SERVER
    - EVG
```

## Test Selection Settings

Test selection is a feature to help projects reduce testing that provides low signal. For example, if you submit a patch
for your change but one of the tests fails due to a known issue that's not related to your change, then the test did not
need to run because it's giving a false negative signal about your patch's mergeability. This can improve the signal of
a project's tests, reduce time for versions to finish, and save on the cost of running low-signal tasks.

To allow any test selection features to be used in your project, first go to "Test Selection" -> "Project-Level Test
Selection" and enable it. This setting controls whether the project can use test selection features, including test
quarantine.

The "Task-Level Test Selection" setting controls which tasks run test selection by default:

- "Disabled" leaves test selection disabled by default. Manual patches can still enable it for selected variants or
  tasks from [the CLI](../CLI.md#test-selection).
- "Enabled for patches" enables test selection by default for manual patches, GitHub pull requests, and merge queue
  patches.
- "Enabled for patches and mainline commits" additionally enables test selection for commits created by repotracker.

The task-level setting only has an effect when project-level test selection is enabled. Git tags, periodic builds,
triggered versions, and other non-patch versions do not run the
[test selection command](Project-Commands#test_selectionget).

The "Require Jira Tickets When Quarantining Tests" setting (off by default) requires users to link at least one existing Jira ticket when manually quarantining a test from the task page.

## GitHub App Settings

Project and repo settings include a GitHub App Settings tab where you can save a GitHub App ID and private key. These
credentials allow Evergreen to act on behalf of your GitHub App for certain features.

![github_app_creds.png](../images/github_app_creds.png)

Configuring a GitHub App is required or recommended for the following:

- **[GitHub check runs](Github-Integrations#github-check-runs)**: Required to define more than 10 check runs in a
  project. The app must have `checks:write` permission.
- **[Dynamic GitHub access tokens](Github-Integrations#dynamic-github-access-tokens)**: Required to use the
  `github.generate_token` command to generate short-lived GitHub tokens.
- **[Included files](Project-Configuration-Files#include)**: Recommended. Using a GitHub App for included file
  retrieval reduces pressure on shared GitHub API rate limits.

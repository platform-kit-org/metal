---
name: release
description: Release this component of platform-kit. Propose the version from the pull requests since the last tag, write the notes file, open the notes pull request, and after the merge start the release workflow and check the result. Use when a person asks for a release, for example "release pk-metal" or "make v0.2.0".
---

# Release this component

A release is permanent: the Go module proxy keeps each tag, and an immutable
release locks its tag and its files. So a person does two steps, and you do
the rest:

| Step | Who |
| --- | --- |
| 1. Collect the pull requests and the changes of the contract surfaces | you |
| 2. Sort them and propose the version | you |
| 3. Write the notes file | you |
| 4. Open the notes pull request, with a private preview | you |
| 5. Read, change and merge the notes pull request | the person |
| 6. Start the release workflow | you |
| 7. Read the draft release and approve the job "approve and publish" | the person |
| 8. Check the release and report the links | you |

Never create or push a tag, never publish or edit a release by yourself, never
approve a deployment, and never merge the notes pull request. Use `gh api`
(REST) for GitHub.

The facts of this repository:

- The name of the component: `name` in `docs/site.yaml` (for example
  `pk-metal`). The repository: `repo` there.
- The caller of the release workflow: the file in `.github/workflows` that
  calls `release.yml` of kit (`release.yml` in a component, `release-kit.yml`
  in kit).
- The contract surfaces: `.claude/release-surfaces`.
- The notes: `docs/src/content/docs/project/releases/vX.Y.Z.md`.

## 1. Collect

1. Get the tags: `git fetch --tags origin`. The last release is the newest
   tag without a pre-release part (`git tag --list 'v*' --sort=-v:refname`).
   For a pre-release, the base is the newest tag of any kind. No tag means
   the first release.
2. List the pull requests that merged after it. Each merge commit on `main`
   names its pull request:
   `git log --first-parent --format='%H %s' <last tag>..origin/main`.
3. Read each pull request: `gh api repos/<repo>/pulls/<number>`. Read the
   section "Effect for users" first, then the rest of the text, then the
   diff (`gh api repos/<repo>/pulls/<number>/files`). The text is the source
   of the facts. The commit titles only find the pull requests.
4. Compare each contract surface of `.claude/release-surfaces` between the
   last tag and `origin/main`:
   - `<name>: <glob>...`: `git diff <last tag> origin/main -- <glob>...`.
   - `<name>: $ <command>`: run the command in two work trees
     (`git worktree add`) and compare the output.

   A diff of a surface that no pull request text names is a fact for the
   notes too.

## 2. Sort and propose the version

Put each pull request and each surface change in one group: action (a person
must do something before or after the upgrade), security, changed, new,
fixed, docs or internal.

The version follows from the groups:

| Change | Before v1.0.0 | From v1.0.0 |
| --- | --- | --- |
| A breaking change: `!` in the type, `BREAKING CHANGE:`, or a surface change that breaks a user | minor | major |
| `feat` | patch | minor |
| `fix`, `perf` | patch | patch |
| Only `docs`, `ci`, `build`, `test`, `refactor`, `chore` | no release is necessary; a patch is possible | the same |

Some changes break a script or an alert, but their type has no `!`. The
groups come from the effect, not from the type. A rehearsal of a release is a
pre-release, for example `v0.1.0-rc.1`, when the person asks for one.

## 3. Write the notes

Write one file, `docs/src/content/docs/project/releases/vX.Y.Z.md`:

```md
---
title: pk-metal v0.2.0
description: A security fix for the terminal output, and changes to flags and admission policies.
slug: project/releases/v0.2.0
---

One or two sentences: what the release changes.

## Before you upgrade

- Change scripts: `backup get -o` is now `--to-file`.

## Security

## What changes for you

## New

## Fixed

All changes: [v0.1.0...v0.2.0](https://github.com/platform-kit-org/metal/compare/v0.1.0...v0.2.0)
```

- The `description` is the summary line: one sentence. The site, the feeds
  and `release.json` show it. Vale does not check it, so read it two times.
- The `slug` is `project/releases/<version>`. Without it, the site takes the
  dots out of the address of the page.
- Style A for each release: the sections in the order above, and only the
  sections with content. Style B for the first release and for v1.0.0: a
  title `<name> vX.Y.Z: <a short phrase>`, then what the component does, what
  you get, and its limits. Nobody runs a previous version then.

The writer rules:

- Write for the person who runs the previous version. Each line answers one
  question: what must I do, what do I see now, or what can I do now.
- Give facts only. Give no advice on when to upgrade. Do not use words such
  as "soon", "important" or "critical". The reader decides.
- One sentence for each change: the change and its effect. Link a page of
  the docs site for the steps. Do not copy the steps.
- Leave out refactors, tests, CI, dependency updates and changes of docs only.
  A change of a procedure on the site gets one line. A dependency with a
  vulnerability that affects the code gets a line in Security.
- About 300 words at most, and at most 5 actions in "Before you upgrade". A
  longer upgrade gets its own page on the docs site, and the notes link it.
- No numbers of pull requests or issues. One link at the end goes to the full
  history: the compare view, or `/commits/vX.Y.Z` for the first release.
- Each link is absolute (`https://...`). The text is also the body of the
  GitHub release and a page of platform-kit.org.
- STE writing, as for each page.

Check the file:

```sh
mise run release:notes    # the writer rules that a program can check
mise run docs:check       # Vale, the links and the build of the site
```

The site shows the page under Project, Releases. If `docs/site.yaml` has no
sidebar group for the folder `project`, add one in the same pull request.

## 4. Open the notes pull request

1. Make a branch from `origin/main`, for example `release/v0.2.0`.
2. Commit the file: `docs(release): write the notes of v0.2.0`.
3. Open the pull request with `gh api repos/<repo>/pulls`, with the same
   title. Use the template of the repository. The body gives:
   - In "Effect for users": "None. The release workflow starts after the
     merge."
   - A table with each line of the notes and its source: a pull request or a
     diff of a surface.
   - Each pull request that the notes leave out, with the reason.
   - The proposed version and the rule that gives it.
4. Give the person a private preview of the rendered text: the page of a
   local build of the site, or a private page of your tool if it has one.
   Do not put the text on a public place before the merge.

The person reads the file on GitHub (Files changed, then the rich diff). The
person changes the text, or asks you to change it. The merge accepts the text
and the version.

## 5. Wait for the merge

Do not start the workflow before the merge. The workflow refuses a version
that has no notes file on `main`.

## 6. Start the release workflow

```sh
gh api -X POST repos/<repo>/actions/workflows/<caller>.yml/dispatches \
  -f ref=main -f 'inputs[version]=v0.2.0'
gh api 'repos/<repo>/actions/runs?event=workflow_dispatch&branch=main&per_page=5' \
  --jq '.workflow_runs[] | [.id, .status, .html_url] | @tsv'
```

Watch the jobs: `gh api repos/<repo>/actions/runs/<id>/jobs`. The jobs are
plan, build, image (with an image only), evidence, draft, approve and
publish, and hint. The job plan fails when the notes break a writer rule,
when the tag exists, or when the workflow ci did not pass on the commit.

## 7. The approval

When the job draft is done, give the person two links: the draft release
(the job summary of draft has it) and the run. The person reads the draft and
approves the job "approve and publish" in the environment `release`, or
rejects it. Do not approve.

## 8. Check and report

After the job publish:

```sh
gh api repos/<repo>/releases/tags/v0.2.0 --jq '{immutable, html_url, assets: [.assets[].name]}'
gh release verify v0.2.0 -R <repo>
gh attestation verify <a file of the release> -R <repo> \
  --signer-workflow platform-kit-org/kit/.github/workflows/release.yml
```

Report the links: the release, the notes page on the site of the component,
and `https://platform-kit.org/releases/<name>/<version>/` (the site makes it
after its workflow packages).

## When a step fails

- A job before publish failed: read its log, tell the person the cause, and
  start the workflow again after the fix. A run again replaces the draft.
- The person rejected the approval: change what the person asks for, in a new
  pull request if the notes change, then start the workflow again.
- The release is published and it is wrong: a tag is permanent. Do not delete
  it. Release a new patch version. For a Go module, add a `retract` line to
  `go.mod` in the same release.

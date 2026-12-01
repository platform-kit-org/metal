# Notes for coding agents

Read [CONTRIBUTING.md](CONTRIBUTING.md) and the develop page
([docs/src/content/docs/project/develop.mdx](docs/src/content/docs/project/develop.mdx))
first. This file adds the rules that a change most often breaks without a
failing test, and the check that now catches each one.

## Commands

The Go module is at the repository root. Run tasks from there.

| Task | When |
| --- | --- |
| `mise run test` | Each change to Go code. Minutes. |
| `go test -run <Name> ./internal/<pkg>/` | While you work on one test. |
| `mise run envtest` | A change to a controller, a CRD, RBAC or an admission policy. About 5 minutes; run one test with `mise run envtest -run <Name>`. A plain `go test` skips these tests and prints `ok`. |
| `mise run lint` | Before each commit: golangci-lint (also gofmt and goimports), the typed checks, shellcheck, govulncheck, promtool. |
| `mise run spec` | After a change to a TLA+ specification in `spec`, or to a Go function that one names. Needs a Java runtime. |
| `mise run generate`, then `mise run generate:check` | After a change to API types, kubebuilder markers or `pk-metal` commands. |
| `mise run docs:check` | After a change to a page or the glossary. It also runs `docs:lint`. |

Never edit a generated file: `config/crd/`, `config/rbac/role.yaml`,
`docs/src/data/generated/`, `zz_generated.deepcopy.go`. `.claude/generated-files`
lists them, and the hook in `.claude/settings.json` refuses such an edit.

## Rules that a test now holds

Each row is a defect that a review found. Keep the check green; do not change
the check to make a change pass.

| Rule | What went wrong without it | The check |
| --- | --- | --- |
| A decision that a later pass cannot undo reads its inputs through the API reader (`r.reader()`, `APIReader`), not the cache. Mark the function `//pk:uncached`. A function that removes a finalizer has `//pk:uncached`, or `//pk:cached-ok <reason>`. | Two rollouts on one cluster, a second key for a BMC identity, an old password set again, a finalizer released while a claim held the node. | `mise run lint:reads` (`internal/lint`). Each fixed decision is in `mustBeUncached`. |
| A field selector on a list from the API reader names a field that the CRD declares with `// +kubebuilder:selectablefield`. In unit tests, give the fake client the same field with `WithIndex`. | The API server refuses the list, and nothing starts. The fake client accepts any field. | `TestFieldSelectorsAreSelectableFields`, envtest `TestAPIServerFiltersByHostAndCluster`. |
| A change of the code of a Go function that a model names (a `\* go:` line in a TLA+ specification in `spec`, a `// go:` line in `internal/controller/protocol_model_test.go`) also changes the model. | The model proves an older protocol. | `TestSpecSync` (`go test ./spec`, part of `mise run test`). Its failure message says what to do. |
| An alert names only series that the manager serves, and a runbook that exists. | An alert that never fires. | `TestAlertRulesNameServedSeriesAndRunbooks`, `mise run metrics:rules`. |
| A name stamp (mutating policy) and the validating policy of the same field agree. | The API server writes a value that the next check refuses. | envtest `TestNameStampMatchesTheValidatingPolicies`. |
| A runbook step uses only what `pk-metal-oncall` may do. | 403 in the first step of an incident. | envtest `TestOnCallRole` lists the steps. Add a case when a runbook gets a new `kubectl` verb or resource. |
| BMC behavior lives in the simulator (`sim`) and in the conformance checks (`bmctest`) of [platform-kit-org/lab](https://github.com/platform-kit-org/lab), for each fixture. Take a change of them with `mise run lab:update <commit>`. | The client works on the simulator only. | `bmctest.Run`. Model a vendor quirk only from a record of real hardware. |
| The manifests and the ledger that the render of the lab (`internal/lab`) writes have only fields of the API types. | The API server refuses the files of the lab, and a lab run fails after minutes. | `TestTheOperatorReadsTheFilesOfTheLab` (`go test ./internal/lab`). |
| The lab script (`lab/lab.sh`) uses the lab tool only through `bin/pk-lab` and the inventory that it writes. `pk-lab` comes from the commit of lab in `go.mod`. Take a newer one with `mise run lab:update <commit>`. | A script that names a file of the lab repository works on one workstation only. | The workflow `lab-e2e`. |
| A change of `lab/lab.yaml` or of the render code comes with new golden files: `go test ./internal/lab -update`. Read the diff. | The lab applies manifests that nobody read. | `TestGolden` (`go test ./internal/lab`). |

## Keep the repository consistent

The skill `.claude/skills/change-checklist` lists what else to change for each
kind of change, so that the code, the tests, the docs and the generated files
agree.

## How to prove a fix of a stale cache

Give the reconciler a client whose reads answer from an older snapshot
(`internal/controller/stalecache_test.go` has them), and the real store as
`APIReader`. The rules of "How to prove a fix" below apply too.

<!-- kit:begin agents -->
## The common files

Some files of this repository come from
[platform-kit-org/kit](https://github.com/platform-kit-org/kit): the agent
hooks, the lint settings, the common tasks and this section.
`.claude/kit-files` lists them. Do not change them here: the hook in
`.claude/settings.json` refuses such an edit, and `mise run kit:check` fails
in CI. Change the file in kit (`harness/`). Then run
`mise run kit:update <commit>` here.

| Task | When |
| --- | --- |
| `mise run kit:check` | Before each commit. It checks the common files and the structure of the repository. |
| `mise run kit:sync` | After a change of `kit.ref`. It copies the common files again. |
| `mise run kit:update <commit>` | To take a newer commit of kit. It changes `kit.ref`, `go.mod`, the docs package and the workflows together. |
| `mise run lint:actions` | After a change to `.github/`. It runs actionlint and zizmor. |
| `mise run pr:check -- --title '<title>' --body-file <file>` | Before you open a pull request. It checks the title and the text against the rules in `CONTRIBUTING.md`. |
| `mise run release:snapshot` | After a change to `.goreleaser.yaml`, `packaging.yaml` or the caller of the release workflow. It writes all files of a release into `dist/`, with no signature and no upload. |

A release starts with the skill `release` (`.claude/skills/release`). An
agent writes the notes and starts the workflow. A person merges the notes and
approves the publication.

Each repository has the same structure. A Go module is at the repository
root. A documentation site is in `docs/`. Each other part has one folder at
the root.

## How to prove a fix

1. Write the test first. It must fail on the code without the fix, for the
   reason that the fix removes. Revert the fix once, run the test, and see it
   fail; then restore the fix.
2. A test that passes either way proves nothing. A check that waits for a
   later read-back can hide an error of an earlier step.

## Writing

- Pages and commit bodies use ASD-STE100 rules: short sentences, one
  instruction for each step, the words of the STE style of the docs system.
  Vale checks the pages (`mise run docs:lint`); an error fails CI.
- Commits: Conventional Commits, one logical change for each commit, a body
  of short bullets that says what was wrong and what changed.
- A commit message has no temporary or local context: no link to a chat, a
  session or a work folder.
<!-- kit:end agents -->

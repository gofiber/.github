# Reusable workflow opportunities across gofiber repositories

The following repositories were scanned for existing GitHub Actions workflows:

- `gofiber/fiber`
- `gofiber/storage`
- `gofiber/recipes`
- `gofiber/cli`
- `gofiber/contrib`
- `gofiber/template`

Several workflows appear in multiple repositories and can be centralized in this `.github` repository as reusable workflows triggered via `workflow_call`.

## High-value candidates for centralization

### Quality and testing
- **Go linters**: `linter.yml`/`golangci-lint.yml` are present in `fiber`, `cli`, `storage`, `contrib`, and `template`. Standardize on a single `golangci-lint` reusable workflow with inputs for Go version and optional module path overrides.
- **Unit/integration tests**: General `test.yml` (`fiber`, `cli`) and many `test-*.yml` matrices (`storage`, `contrib`, `template`). Provide a reusable test workflow that accepts a matrix definition as an input file or inline JSON, plus flags for Docker services (e.g., databases) to keep per-repo jobs thin.
- **Benchmark runs**: `benchmark.yml` exists in `fiber`, `storage`, and `template`. A reusable benchmark workflow could unify Go version, caching, and artifact publishing.

### Documentation and labeling
- **Doc sync**: `sync-docs.yml` appears in `fiber`, `storage`, `recipes`, `contrib`, and `template`. Centralize into a reusable workflow with inputs for source/target paths and branch protections.
- **Markdown checks**: `markdown.yml` is used in `fiber` and `cli`; a reusable job for `markdownlint`/`mdformat` keeps rules consistent.
- **Spell checking**: `spell-check.yml` is specific to `fiber` but can be generalized as a reusable spelling workflow used where needed.
- **Auto labeling**: `auto-labeler.yml` shows up in `fiber`, `storage`, `contrib`, and `template`. A reusable labeler can centralize label mappings and path globs.

### Release and dependency hygiene
- **Release drafter**: `release-drafter.yml` is in every repository scanned. Moving the workflow and configuration to this repository lets each repo just call the reusable job and, if desired, keep only a small YAML pointing to org-level config.
- **Dependabot auto-merge**: Variants (`dependabot_automerge.yml`, `dependabot-automerge.yml`, `manual-dependabot.yml`) appear across repos. A reusable workflow with inputs for allowed package ecosystems and environments would unify the behavior.

### Security
- **Code scanning**: `codeql-analysis.yml` (`fiber`, `cli`) and `gosec`/`govulncheck` (`template`) plus `vulncheck.yml` (`fiber`, `cli`). These can be merged into a single security reusable workflow with inputs to enable CodeQL, `govulncheck`, or `gosec` per repository, sharing caching and SARIF upload patterns.

### Observations and next steps
- The per-driver tests in `storage` and `contrib` (e.g., `test-mysql.yml`, `test-redis.yml`, `test-otel.yml`) mostly follow the same pattern: set up service container, run `go test ./...`. By parameterizing service images, env vars, and matrix axes, one or two reusable workflows could cover these cases.
- `sync-docs` and `release-drafter` are the most ubiquitous and lowest-risk to centralize first. Follow up with reusable lint/test/security workflows that accept inputs for Go version, cache keys, and optional matrix definitions.
- When publishing reusable workflows here, document required secrets (e.g., `GITHUB_TOKEN`, `NPM_TOKEN`, `CODECOV_TOKEN`) and default permissions so consuming repositories only need a minimal wrapper.

## Implemented reusable workflows

The following reusable workflows now live in this repository and can be called from the other gofiber projects:

- `go-lint-single.yml`: Runs `golangci-lint` once at the repo root for single-module repos (fiber, utils, cli, schema, boilerplate).
- `go-lint-multi.yml`: Discovers Go modules, detects changed packages on PRs, and lints each in parallel for multi-module repos (contrib, storage, template).
- `go-test.yml`: Runs `gotestsum` across a configurable Go/platform matrix and mirrors the coverage uploads used in `gofiber/fiber`.
- `api-docs.yml`: Regenerates the Markdown blocks owned by `genapidocs` and fails on any drift in the tree. Builds the generator from `.github/actions/api-docs` at the `generator-ref` input (default `main`) with the caller's Go version, so a caller can pin a ref and take output changes when ready; the generator pins its own build context (`linux/amd64`, cgo on).
- `markdown-check.yml`: Provides Markdown linting via `markdownlint-cli2` with the org-standard globs.
- `workflow-lint.yml`: Runs `actionlint` (plus its shellcheck pass over every `run:` block) on a repo's workflows. Each caller needs a `.github/actionlint.yaml` listing `blacksmith-*` under `self-hosted-runner.labels`, otherwise every job is reported as using an unknown runner label. The actionlint version is pinned by input so a new release cannot break all repos at once.
- `pr-title-lint.yml`: Checks that a pull request title is a Conventional Commits subject, because a squash merge writes the title as the commit subject. The allowed types are an input; `Revert "..."` is accepted as-is, since GitHub's revert button writes that title itself.
- `release-drafter.yml`: Central Release Drafter runner with customizable config path and token.
- `dependabot-automerge.yml`: Merges Dependabot pull requests using the GitHub CLI. Waits until every check run matching `match_pattern` (the default `^test|^discover|^go|^workflows /|^scripts` fits this repo, not the callers - each one passes its own job names) has succeeded or been skipped, and refuses to merge when one fails or when a check that `required_checks` lists for the update's ecosystem has not started within 10 minutes. Then approves and merges exactly that head commit, retrying the merge to ride out a moving base branch or a check that lands late. `wait-delay` controls how long it waits before the first poll so triggered checks can register. Needs `github-token` mapped explicitly to a PAT, because the Actions bot may not approve a pull request. Merges minor and patch updates plus `github_actions` majors, excluding three glue actions and excluding this repository itself, where no pull request check exercises the reusable workflows.
- `security-golang.yml`: Runs `govulncheck` and optionally CodeQL for Go projects.
- `sync-docs.yml`: Syncs documentation (or any path) to another repository and branch with a provided token. Source READMEs may wrap GitHub-only sections with `<!-- skip-docs --><!-- skip-docs -->` comment markers; everything between a marker pair is stripped from the copied .md files before the docs build sees them, so the Sponsors block and similar repo-page-only content stay out of gofiber.io.
- `auto-labeler.yml`: Applies centralized label mappings and can optionally sync label definitions across repositories.
- `sync-sponsors.yml`: Refreshes the GitHub Sponsors table in a repo's top-level README. Calls `.github/scripts/sync_sponsors.py`, which fetches the org's tier listing and current sponsorships via the GraphQL API, derives each tier's display title from the first heading line of the tier description (so renaming or adding tiers on github.com/sponsors/&lt;org&gt; propagates without code changes), buckets sponsors by their monthly price, and replaces the content between `<!-- sponsors-table -->` markers. Requires the org-level `SPONSORS_TOKEN` secret (classic PAT with `read:user` + `read:org` + `repo` scopes; `read:user` is mandatory because the GraphQL query touches `privacyLevel` and `createdAt`).
- `benchmark.yml`: Runs the Go benchmarks and drives github-action-benchmark: on pull requests it compares against the latest default-branch results (restored from the actions cache via a CPU-model-aware key with a prefix fallback) and fails or comments on regressions; on default-branch pushes it stores the new baseline and publishes the results to the `benchmarks/` directory of the gh-pages branch. `max-items-in-chart` is a required input and should be set to roughly three months of default-branch pushes per repo (fiber 185, utils 60, schema 60, template 35, storage 30 per package); the action prunes the existing data.js down to that count on the next publish. Further inputs cover multi-module repos (`multi-module`, used by template), per-package matrix legs (`working-directory` + `benchmark-data-dir-path` + `setup-script` + `sync-pages: false`, used by storage), fiber's `filter-parallel`/`go-force-package-suffix`, `alert-threshold`, and `go-test-flags`. Uses the plain `GITHUB_TOKEN`; callers need `deployments: write`, `contents: write`, and `pull-requests: write`. The gh-pages branch must already exist (the action does not create it).
- `benchmark-comment.yml`: Posts the benchmark report of a fork PR. A fork's `pull_request` run only gets a read-only token, so `benchmark-report` stages the report as an artifact; this `workflow_run` follow-up takes the PR from the event (never from the artifact), validates the staged files and posts them with the same comment scripts. It checks out and runs nothing from the fork. Callers trigger on `workflow_run` of their `Benchmark` workflow (`types: [completed]`) and need `actions: read`, `contents: read` and `pull-requests: write`. `gofiber/fiber` uses it; the other benchmark repos see almost no fork PRs.
- `pr-command.yml`: Turns a pull request comment into a repository command. A caller names the slash command and the script to run; this workflow matches the command on its own line, checks the commenter's effective permission on the repository (`write`, `maintain` or `admin`, which `author_association` does not tell apart), reacts to the comment, runs the script on the pull request head and pushes what it changed onto the branch, then answers with one pull request comment. Because `issue_comment` always runs with a write-capable token while the command executes pull request code, the two are split across jobs: the command runs with a read-only token and no git credentials and hands its result over as a patch artifact, and the pushing job re-checks `paths` against that patch before it commits. `gofiber/utils` uses it for `/bench-readme` and `/bench-readme-amd64` (re-measure the README benchmark tables of that architecture), `gofiber/fiber` for `/generate` (re-run msgp and ifacemaker). Fork branches need the optional `push-token` PAT, and so does starting the repository's own checks on the pushed commit, because a push made with `GITHUB_TOKEN` creates no workflow run. Both callers pass the existing `PR_TOKEN`; without it the patch stays on the run for a maintainer to apply. The PAT lives only in the pushing job, which runs nothing from the pull request.
- `pr-command-hint.yml`: Companion to `pr-command.yml`. On `pull_request_target: opened` it appends one small line naming the repository's commands to the pull request's description, skipping pull requests opened by bots. One call per repository rather than per command, so `gofiber/utils` with two commands still gets a single line. It fetches the description fresh instead of taking it from the event, so an edit the author made right after opening is not overwritten, and an HTML marker keeps a re-run from appending twice. It checks out nothing and handles the description only as data, which is why the write token of `pull_request_target` is safe here. The line never reaches a commit, since neither caller takes the description into its squash message.

Composite actions:

- `.github/actions/api-docs`: Source of the `genapidocs` generator (Go declarations, doc comments and executable examples to marked Markdown blocks) plus the build, generate and drift steps the `api-docs` workflow runs.
- `.github/actions/gotestsum`: Test runner used by the go-test workflow and repo test matrices.
- `.github/actions/benchmark-pages`: Syncs the shared benchmark page (the `index.html` colocated with the action) into a repo's gh-pages branch, writes a marker-guarded root redirect to `benchmarks/`, and, for multi-folder layouts like storage, regenerates `folders.json` and replaces the per-package stock pages with redirect stubs that preselect the package filter. The page renders lazily, merges the per-metric entries of each benchmark, groups by package, and surfaces recent changes: per-card badges and a top-movers summary compare the latest run against the median of the previous runs, with sorting by change and a 30/90-day range filter (state lives in the URL hash). Runs automatically as the last step of the `benchmark.yml` workflow (disable with `sync-pages: false`) or standalone as a post-matrix job. Because the page is copied on every publish, edits to the central `index.html` roll out to all repos with their next benchmark run.

Shared configuration that accompanies these workflows:

- `.github/release-drafter.yml`: Organization-wide release notes template and categories.
- `.github/labeler.yml`: Organization-wide label globs used by the auto-labeler workflow.
- `.github/.golangci.yml`: Organization-wide golangci-lint configuration consumed by the `go-lint` workflow.

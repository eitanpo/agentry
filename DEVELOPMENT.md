# Development

Contributor guide for building, testing, and installing `agentry` from source. For what `agentry`
does see [PRODUCT.md](PRODUCT.md); for install-via-brew and usage see [README.md](README.md).

## Prerequisites

- Go — version in the `go` directive of [go.mod](go.mod).
- For `go install` to make `agentry` runnable everywhere, `$(go env GOPATH)/bin` (usually
  `~/go/bin`) must be on your `PATH`.

## Build, run, install

| Command | Use |
|---|---|
| `go run .` | quickest iteration inside the repo (prints the bare base version, e.g. `0.1.0`) |
| `make` / `make build` | check formatting, compile-check the whole module, **and** install to `~/go/bin`, stamped — the default goal, so the global `agentry` you run from other projects always reflects your latest work |
| `make fmt` | fail if any file is unformatted, naming each one; runs first under `make build` |
| `make install` | install only, skipping both the format check and the whole-module compile-check — the install step `make release` reuses, and the way past a formatting failure you do not want to fix yet |

The global binary is the only one you invoke — `agentry` resolves the session from the
**current** directory, so you run the installed binary from the project whose log you want, not
from this repo. So any change you want to *run* must be installed; bare `make` (or `make build`)
does that as the second half of building, which is why building no longer produces a throwaway
local artifact.

`make build`/`make install` stamp the binary with a UTC build timestamp as semver build metadata,
plus a `.dirty` suffix when the working tree has uncommitted changes — so `agentry --version`
both distinguishes each rebuild and flags an unreleased dev build (see [Versioning](#versioning)).
Plain `go build`/`go install` (no make) print the bare base version.

The installed binary is a snapshot, not a live link: re-run `make` after each change you want
reflected in the global `agentry`.

## Tests

- Run: `make test` — `go test ./...` with its own output and exit status, plus one JSON line
  per run appended to `.test-runs.jsonl` (gitignored): start, wall seconds, outcome, packages
  passed and failed, and each package's seconds. Pass `go test` arguments as `ARGS`:
  `make test ARGS='-run TestTag ./internal/list/'`. Run the suite this way, not with bare
  `go test`, so a change to its speed can be judged against earlier runs.
- Tests sit beside the code as `*_test.go`; fixtures live in `testdata/` (e.g.
  `internal/parse/testdata/sample.jsonl`). Add a fixture session there to cover new parsing
  cases.
- A render test that asserts on color must `lipgloss.SetColorProfile(termenv.ANSI256)` first.
  Test stdout is not a TTY, so lipgloss auto-detects "no color" and strips all lipgloss styling
  (backgrounds, foregrounds) even when `Options.Color` is true — glamour keeps its own colors,
  which makes the stripping easy to miss.
- A usage-error test must check the message as well as the exit code. A test runs in a
  directory with no Claude project, and "no Claude project for this directory" exits with the
  same usage code, so a command whose own check was removed still reaches that error and the
  test passes. Assert that stderr names the flag or word the case is about.
- To judge a change to what a run keeps in memory, read the live heap after each collection
  (`GODEBUG=gctrace=1`, the middle figure of `A->B->C MB`), not peak resident size from
  `/usr/bin/time -l`: the collector lets garbage pile up between collections, so peak size
  can rise for a run that holds less. Measure `agentry list` over the same selection beside
  it, since selecting sessions reads every candidate's summary and can set the peak on its own.

## Auto build-test-install hook (optional, per-developer)

A local [`.claude/settings.local.json`](.claude/settings.local.json) `Stop` hook can run
`go build ./... && make test` after each change and `make install` on success — blocking
and reporting the failure otherwise. It is gitignored (personal, not shared). After creating
or editing it, open `/hooks` once or restart so Claude Code reloads the config.

## Versioning

The base version is canonical in `main.go` (`var Version`), and holds the **last published**
release. `make build` and `make install` append a UTC build timestamp as the semver
build-metadata segment, plus a `.dirty` suffix when the working tree has uncommitted changes —
e.g. `0.5.0+20260527T131005Z` when clean, `0.5.0+20260527T131005Z.dirty` with local edits — so
every local build is distinct (confirming a rebuild took effect) and an unreleased dev build is
obvious. Plain `go build`/`go install`/`go run` (no make) print the bare base version.

Release builds set the full version from the git tag via `-ldflags "-X main.Version=<v>"`
(GoReleaser does this on tag).

The increment policy lives in [AGENTS.md](AGENTS.md) § Versioning, which owns the bump
decision — do not restate it here. This file owns the mechanics only: `var Version` is set at
step 1 of the flow below.

## Releasing

Releases are cut locally with [GoReleaser](https://goreleaser.com) (`brew install goreleaser`),
driven by [`.goreleaser.yaml`](.goreleaser.yaml). It builds the binaries, creates the GitHub
release, and pushes the Homebrew **cask** to the `eitanpo/homebrew-tap` repo (which must exist).

Nothing leaves this machine until step 4, so a failure in steps 1 to 3 costs a local reset and
no more. Do not reorder them: an earlier revision pushed the tag before the dry run, which paid
for a failed dry run with a tag deletion on the remote — the one step in this flow that is
awkward to undo.

1. Set `var Version` in `main.go` to the release version (drop the `v`, e.g. `0.1.0`) so non-tag
   builds report it; commit.
2. Tag **locally**, and push nothing: `git tag v0.1.0`. GoReleaser derives the version from the
   tag and injects it via `-ldflags`, so the tag has to exist before the next step for that step
   to be representative of what will ship.
3. Dry-run: `make release-dry` (builds all targets locally, publishes nothing, installs nothing).
   Confirm the archive names carry the version you just set.
4. Push the commit, then the tag: `git push origin main` followed by `git push origin v0.1.0`.
   The tag has to be on the remote before publishing, since the release is created against it.
5. Publish: `make release`. This runs `goreleaser release --clean` (sourcing both tokens from
   `gh auth token`, since the same account owns both repos) and then `make install`, so this
   machine ends up running the version just shipped. Refreshing the local install is part of the
   release target, not a separate step to remember.

The cask lands at `Casks/agentry.rb` in the tap. macOS binaries are unsigned, so the cask strips
the quarantine attribute with a postflight step at install time. Linux has no cask — `go install` instead.

The `--snapshot` cask under `dist/homebrew/` is **not** representative: its `version` is
`<last-tag>-SNAPSHOT-<sha>` and its download URLs are pinned to the previous tag. Only the
real `release --clean` regenerates the cask with the correct `version` and `v#{version}`
URLs. Verify the published cask in the tap (read `Casks/agentry.rb` back from
`eitanpo/homebrew-tap`), not the snapshot artifact.

## Re-verifying the log format

[docs/session-format.md](docs/session-format.md) records a format Claude Code changes without
notice, so it goes stale silently — nothing fails, agentry just stops covering the newest
entries. `scripts/schema-scan.sh` measures the drift: it walks every log under
`~/.claude/projects/`, and for each schema element (top-level field, entry type, `system`
subtype, content-block type, `entrypoint` value) reports the occurrence count, the file count,
the Claude Code version range that wrote it, when it was last seen, and whether the doc mentions
it. Three targets wrap it: `make schema-scan` for the full report, `make schema-scan-new`
for only the elements the doc has never named, and `make schema-scan-test` for the
scanner's own checks. The script also takes `--kind type` to narrow to one category,
`--root` / `--doc` to point at something other than the defaults, and `--binary` to read
the entry-type roster from a file other than the `claude` on PATH.

It is deliberately **not** part of `make build`: the sweep reads the whole log tree and takes
minutes, so it belongs to touching the parser or the format doc, not to every compile. The
cost of that choice is that nothing reminds you — run it when you change either.

Three things it does that a hand-rolled `jq` sweep will not, each guarding a way the survey
lies rather than fails:

- **Skips malformed lines instead of stopping at them.** `jq` aborts a file at its first parse
  error, which silently truncates every later line out of the survey; the scan reads raw and
  parses per line, and reports the skipped count as a `scan malformed-lines` row.
- **Dates the version-less entries.** Meta lines (`ai-title`, `mode`, `agent-name`, …) carry no
  `version`, so a naive scan reports them as undated forever. Each is attributed to the highest
  version its own file carries — one build wrote the meta line and the turns around it.
- **Derives "documented" from the doc itself**, by collecting its backticked tokens rather than
  from a second list that would have to be kept in lockstep with the prose and silently would
  not be.
- **Reads the entry-type roster out of the installed binary**, which carries its JavaScript
  bundle as plain text including the table that assigns every type it knows a retention class.
  The logs answer what Claude Code wrote here and cannot answer what it can write, so a type
  added upstream is invisible to a log-only sweep until some session happens to produce
  one. The report closes with what that comparison found: how many types the binary knows, which
  of them no local log has written, which of those the doc has never named, and — the mirror
  case — which types the logs hold that the table omits. When the roster cannot be read, the
  scan says so on stderr instead of printing no block, because a missing block reads exactly
  like a build whose types the logs already cover.

Run it serially. An earlier parallel version wrote long lines from several `jq` processes into
one pipe, and the interleaved writes produced plausible-looking garbage values
(`assistantffort`) rather than an error.

## Where things are documented

- Claude Code log format (files, folders, JSONL): [docs/session-format.md](docs/session-format.md)
- Code/runtime traps: [docs/implementation-gotchas.md](docs/implementation-gotchas.md)
- Build / test / install / local-tooling gotchas: capture them here.

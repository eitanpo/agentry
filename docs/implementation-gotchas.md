# Implementation gotchas

Non-obvious traps hit while building agentry. Append new ones as they're found — see
[AGENTS.md](../AGENTS.md) → Implementation notes for when. Format: symptom → cause → fix.
Format-of-the-log findings go in [session-format.md](session-format.md) instead.

## Subagent parsing

**Forked-skill stitching prefers `toolUseResult.agentId`; name-match is a fallback.**
`Agent` and forked-`Skill` results both carry `toolUseResult.agentId`, which `sidecarIDs`
maps to the sidecar unambiguously. Only pre-structured logs (no `agentId`) fall back to
matching a sidecar by skill name — and that fallback is first-match-wins, so a skill
forked more than once in those old logs still resolves later calls to the first sidecar.

**Inline skills must NOT be nested under their `Skill` call.** A skill that runs inline
(result `Launching skill: <name>`) writes no sidecar; its work is ordinary main-chain
turns tagged `attributionSkill: <name>`. That tag persists until the next user prompt, so
it covers the bulk of the turn's real work — not a short delimited sub-execution. Folding
those turns into the call's `Subagent` would hide them whenever the subagents channel is
off (minimal/standard), violating PRODUCT.md's "response text is always shown." So
`attachSubagent` leaves an inline skill as a leaf; only forked skills (real sidecars)
expand.

**Subagent references can cycle.** A skill sidecar can contain a `Skill` call that
matches itself by name, so naive recursive expansion infinite-loops (stack overflow).
`buildEvents` threads a `seen` set of sidecar ids to break cycles.

## Rendering and dependencies

**Backticks in a flag's help string become the value placeholder.** pflag's `UnquoteUsage`
reads the first back-quoted word as the name of the flag's argument, so a help string
mentioning another command in backticks rendered as `--format agentry schema` in the usage
line. Write flag help in plain prose; the backtick is reserved there, unlike everywhere else
in this repo's writing. It surfaces only in rendered `--help` output, so a review of the
string alone will not catch it.

**Any figure computed by walking `Session.Turns` silently becomes the slice's the
moment a selector exists.** Adding `--turn` narrowed `Turns` and left the header counting
turns and tools out of it, so a one-turn render read "1 turn" beside the whole session's
tokens and dollars — one turn appearing to cost the lot. `Meta` is the session and `Turns` is
what the caller asked to render; read session-level figures off `Meta`, which a selector does
not touch. The two sources agree exactly on a whole session because the tallies are the
per-turn counts grouped rather than recounted, and a test pins that agreement, since nothing
else would catch them drifting. A hand-built test session must now fill both, and a fixture
whose `Meta` tally disagrees with its turns describes no real session.

**A cap that counts display lines cannot name its remainder in source lines.**
Subtracting one from the other reported `… -6 more lines` on a truncated tool result,
and `… 0 more lines` at other widths — wrong in a direction that reads as a complete
body. It only shows once lines wrap, so it is invisible at a wide terminal and present
on every long body at a narrow one. Track the two counts apart: fill the cap in display
lines, count the remainder in source lines not printed whole, and never derive one from
the length of the other. Assert the exact count in a test, since a non-negative check
passes on zero.

**`termenv.Ascii` is `3`, not `0`.** Passing a literal `0` to
`lipgloss.SetColorProfile` selects `TrueColor` (color on) — the opposite of intent. Use
the named `termenv.Ascii` constant to strip ANSI, and verify "no color" by counting ESC
bytes in piped output, not by eye.

**glamour pads wrapped lines with trailing spaces.** Right-trim each rendered line or
boxed/prefixed layouts inherit ragged trailing whitespace.

**glamour bakes a 2-space left margin into every rendered line.** The standard `dark`
and `notty` styles set `Document.Margin = 2`, so prose never hugs a custom left-rail
prefix. To remove it, copy the style config (`styles.DarkStyleConfig` /
`NoTTYStyleConfig` — both values, so assignment is a safe deep copy of the embedded
`Document` block), set `Document.Margin` to a pointer to `0`, and pass it via
`WithStyles` instead of `WithStandardStyle`. Do *not* strip leading spaces from output
lines — that also flattens the relative indentation of code blocks and nested lists.

**lipgloss `Background`/`BorderBackground` emit an empty `\x1b[;m` under the Ascii
profile.** Setting a background on a style still writes a (color-stripped but non-empty)
SGR sequence, so a style that renders clean under `termenv.Ascii` starts leaking ESC
bytes once a background is added — breaking any "no color → zero ESC bytes" check. A
plain foreground-only border does not. Fix: apply background colors only when color is
on (guard on the color flag), not relying on the Ascii profile to strip them.

**glamour renders inline links as `text url`, never OSC 8 — and pre-render OSC 8 gets
mangled.** glamour v1.0.0's `LinkElement` prints the link text then the raw URL (its
`SkipHref` is set only for links inside tables; there is no global option). Injecting an
OSC 8 hyperlink into the markdown *source* before glamour fails too: glamour's reflow
word-wrap is CSI-aware but treats OSC sequences as ordinary text, so it counts the URL
bytes as width and wraps *inside* the escape, leaking the URL. The working approach
(`extractLinks` + `linkifyMarkdown`): strip `[text](url)` to just `text` before
glamour so it renders clean prose, then wrap the rendered text in OSC 8 afterward.

**glamour auto-links and colors bare `http(s)://` URLs, but not other schemes.** goldmark's
linkify recognizes `http`/`https` in prose and glamour paints them in its link color (still
no OSC 8) — so a bare `https://…` reaches `linkifyMarkdown` already styled, while a bare
`obsidian://…` (or any non-http scheme) arrives as plain text. Either way our own linkify
matches the URL substring and re-wraps it, so the difference is only cosmetic — but don't
assume a bare URL is plain when you match it.

**Anything you feed glamour is parsed as markdown — including text you reconstruct.** When
a rendered label isn't verbatim source but something we build (the `[[note]]` wikilink from
an `obsidian://open?file=…` URI), a name containing `*`, `` ` ``, `[]`, `_` etc. is
interpreted as markup: glamour drops the `*`, and the post-render substring match for the
recorded label then fails, so the link silently doesn't attach. Escape reconstructed text
with `escapeMarkdown` before it goes into the glamour source. (The surrounding `[[ ]]`
survive unescaped — a `[…]` with no matching reference definition renders literally.)

**glamour interleaves SGR codes through inline text — even between adjacent chars.** Text
comes back fragmented as `Re`·`\x1b[0m\x1b[1m`·`searcher`·…, so a regex/substring run on
the styled output can miss a span. To match text in glamour output, strip ANSI to a plain
string while recording each plain byte's offset in the styled string (`stripANSI`), match
on the plain text, then splice insertions back at the mapped offsets.

**A CSI-skip loop must step past the `[` before scanning for the final byte.** `[` is
0x5b, inside the CSI final-byte range 0x40–0x7e, so a loop that stops at the first
in-range byte treats the `[` itself as the terminator and consumes only `\x1b[`, leaving
the parameter bytes in the "plain" text. Advance past `[` first, then scan.

**`bufio.Scanner`'s default 64 KB token limit is too small.** Session lines embed full
tool results and can exceed it; raise the scanner buffer or long lines silently drop.

## CLI / Cobra

**Cobra's built-in did-you-mean (`SuggestionsMinimumDistance`) never fires when the root
command is runnable.** It triggers only on the "unknown subcommand" path. A root with its
own `RunE` (agentry renders on the bare command) treats an unmatched first token as a
positional arg and passes it to `RunE` — so `agentry lst` reaches the render path with
id `"lst"`, not an unknown-command error. Verb suggestions are therefore hand-rolled in
`renderSession`: a first token that is not hex-shaped (`looksLikeID`) can only be a
mistyped verb, so it is run through `nearest()` against the verb list. The hex-vs-word
invariant is what makes this unambiguous — a real session id never reaches the verb check.

**pflag emits a bare `unknown flag: --x` with no suggestion.** Cobra's suggestion machinery
covers subcommands only; flag-name typos are not covered. agentry layers `nearest()` over
the failing command's flag set via `SetFlagErrorFunc` on the root (Cobra resolves it up the
parent chain, so it applies to every verb, and the `*cobra.Command` it receives is the verb
whose flags failed — the correct candidate pool). Flag *values* (`--include prompt`,
`--level detaild`) are validated by agentry itself, so those suggestions live at each enum
site, not in the flag-error hook.

## Project-folder lookup

**A wrong project-folder name fails as "no project", never as a mismatch.** The lookup stats
one derived path, so an encoder bug and a genuinely absent project are the same observable.
`locate.ProjectDirName` replaced only `/` with `-` for months while Claude Code replaces every
non-alphanumeric character, and the symptom was `agentry` reporting no project in directories
that held sessions — every path with a dot component, so every worktree Claude Code creates
under `<repo>/.claude/worktrees/`. A negative result from a name-derivation function is not
evidence of absence; check the derived name against a folder that exists before believing it.

**Never reverse the folder name; read `cwd` from the log.** The encoding is lossy — `-a-b-c`
could be `/a/b/c` or `/a/b-c` — but every entry records the working directory outright, which
also survives the directory being deleted or renamed. Project directories get deleted or
renamed often enough that anything walking the filesystem to enumerate projects will miss a
meaningful share of them.

**Subtree matching compares path components, not string prefixes.** `strings.HasPrefix` accepts
`/a/bc` as living under `/a/b`, which silently sweeps a sibling repository into a `--project`
listing. Compare against `root + separator`, and keep a same-prefix sibling in the fixture — the
naive version passes every test that lacks one.

**A folder's name and its sessions' recorded `cwd` can disagree, so a scope keyed on the
recorded value alone loses the folder you are standing in.** Selecting projects by recorded `cwd`
is what makes subtree matching work, but a folder holding a session that records some other path
is then unreachable from its own directory — the widened scope returns less than the narrow
name lookup it replaced. `locate.SessionsUnder` takes the subtree's root by name and everything
nested by recorded `cwd`, and dedupes. The symptom when this was missed was four unrelated CLI
tests failing: their fixtures copy a shared sample log, whose recorded `cwd` is not the temp
directory its folder name encodes. Widening any lookup, check it is a superset of what it
replaced, and treat a fixture that disagrees as the case rather than as fixture noise.

**A test that builds a fixture path with its own copy of an encoding rule pins the copy.** The
project-folder name was open-coded in the CLI test helpers; when the real encoder was corrected
the helpers kept producing the old name and the tests failed for the wrong reason. `ProjectDirName`
is exported so fixtures and lookup share one implementation.

## Output streams in tests

**Payload goes to `os.Stdout`; diagnostics go to the command's streams.** `render.Session*` and
`list.Render*` write to `os.Stdout` directly, while errors and notes use `cmd.ErrOrStderr()` /
`root.ErrOrStderr()`, which the test harness redirects into a buffer. So a test reads rendered
output through `captureStdout` and reads messages through `exec`'s returned strings — mixing
them up yields an empty string rather than a failure that names the cause. The same split bites
production code: a diagnostic written to `os.Stderr` directly bypasses wherever the caller routed
diagnostics, which is why the listing's hidden-sessions note uses `cmd.ErrOrStderr()`.

## Reading a log that is still being written

**Two code paths over the same corpus are only comparable if they read it at the same speed.**
Claude Code appends to a session log while agentry reads it, so wall-clock duration is part of
what a total measures: a path that takes seconds longer prices entries the faster path never
saw. `agentry cost` (parallel `parse.SummarizeAll`) and `agentry cost --all-projects --from all
--since 30d` (a sequential loop over `parse.Summarize`) can cross the same tree at very
different speeds and report totals differing by cents over an identical session count. The
difference reads exactly like an accumulation bug — same session count, dollars apart,
reproducible, and the slower path always higher. Any bulk scan uses `parse.SummarizeAll`; a sequential loop over `Summarize` is for resolving a
single named session.

**Before comparing any two figures from this tool, freeze the input.** `CLAUDE_CONFIG_DIR` is the
seam — it names a config directory whose `projects` subdirectory `locate.ProjectsRoot` reads (see
`locate.defaultProjectsRoot`), so `cp -a ~/.claude/projects <scratch>/projects` and
`CLAUDE_CONFIG_DIR=<scratch>` compare two runs over a corpus that cannot move. Repeated runs
against a frozen tree are byte-identical; unfrozen runs minutes or milliseconds apart are not,
and no in-package fixture reproduces the difference, because the moving input is the cause.

## Pairing a spawning call to its sidecar

**A fallback that guesses an owner steals from the call that has one.** `attachSubagent`'s
legacy path matched a Skill call with no structured sidecar id to any sidecar whose log named
the same skill. Most sidecars carry that name because the subagent *loaded* the skill, not
because the skill forked them — so the match hit sidecars an `Agent` call already owned via
`toolUseResult.agentId`, and because every expansion is recorded in `seen`, the owner then
rendered as a bare leaf and its whole subtree left the transcript. The bug showed up as a
render that was both nondeterministic (the match ranged a map) and inflated, showing far
more expansions than there were sidecars. `sidecarNameLinks`
now computes the pairing once per session, excluding every sidecar a structured link claims,
pairing what remains in log order against start order, each sidecar used once. A fallback
belongs only where no authoritative link exists; make it prove that before it picks.

**Nondeterminism in a tree render can come from the parse, not the printer.** Suppressing
nested output (`--no-subagents`) did not stabilize the digest, because what varied was whether
a call was considered to *have* a subagent at all. When repeated renders differ, bisect by
which layer still varies once a surface is suppressed, not by re-reading the renderer.

## Refusing a run without taking `--help` with it

**Cobra settles `--help` and `--version` before it reaches `PersistentPreRunE`.** That
ordering is what lets a bad settings file refuse every verb while those two flags keep
answering: the refusal lives in the hook rather than in an early exit from `Execute`. It also
cuts the other way — a hook is the wrong place for anything help output depends on. Flag
defaults are the case in point: help is rendered from `DefValue`, so the settings file has to
be planted on the flags while the tree is being built, not in a hook that help never runs.

## A parsed pattern's character class does not list its members

**`syntax.Regexp.Rune` holds range pairs for an `OpCharClass` and literal runes for an
`OpLiteral`, so one slice means two different things by op.** A membership test written
against it reads correctly and answers a different question: `slices.Contains(re.Rune, '\n')`
on `\s` is true because a range *boundary* is a newline, not because the caller asked for one.
That matters for any rule about what a pattern requires — `agentry search` refuses a pattern
that needs a line break, and refusing `\s` instead would reject the commonest way to write
"any whitespace". The check inspects `OpLiteral` only: a class that *may* match a break is not
a pattern that *needs* one, and only the second can never match a line.

## git names worktrees by their resolved path

**`git worktree list --porcelain` prints every path with symlinks resolved, while a session's
recorded `cwd` and `os.Getwd` keep the path as it was reached.** On macOS a temp directory
under `/var` is `/private/var` to git, so comparing the caller's directory against git's list
as typed says no directory is ever a working tree's top folder, and the worktree rule silently
never fires. `locate.Worktrees` compares both forms of the caller's directory. Matching a
session against a worktree still compares git's resolved path with the recorded `cwd`, so a
session started through a symlinked path to an outside worktree is not reached by the rule;
tests build their fixtures under a resolved temp directory for the same reason.

## TypeSafe reads every turn a request carries as the subject

**Jev does not treat earlier turns sent beside the one asked about as background.** The frame
asks whether the question is true of "the turns shown", and an exchange sent under `before` is
one of them, so a turn sent with the turn before it is answered yes for what that earlier turn
did: a commit it ran or a correction it made lands on a turn where nothing happened. That is
why `--context` defaults to 0 (PRODUCT.md, "Asking questions of turns"). Anything that adds
history to a turn's request needs the same check: put a turn whose predecessor did the thing
through the request with and without the history, and compare.

# clisurface — Claude Code instructions

A Go library, not a CLI. No `main` package, nothing to install; it ships as git
tags and is consumed by anything that needs a CLI's command tree as data.

Read the README's "What a surface is, and what it is not" before writing any
code here. The boundary between this library and its consumers is the decision
this repo exists to hold. A function operating on the model belongs here. One
that knows where a consumer keeps things, or what a consumer considers good,
does not.

## Constraints that must not regress

- **Nothing the walk discovers is run bare.** Discovery runs `--help` at any
  depth, a framework's completion callback, and a recipe's hand-written entry
  point such as `git help -a` or `tmux list-commands`, and nothing else. The
  shape most worth finding is a noun that performs a read when invoked with no
  verb, and detecting it by running it would fire real reads against production
  APIs and databases. This is the invariant the whole library is trusted on.

- **The completion callback is probed only after the help screen names a
  command section.** A recipe's entry point is written for one tool, while the
  callback is the one argument besides `--help` that every tool can be handed.
  Detecting a framework by probing for it meant handing every tool an argument
  it might not implement. An argument is not inert on a tool that takes free
  text. Measured 2026-08-21: `wl-copy __complete` wrote `__complete` to the
  clipboard, then daemonized holding the stdout pipe, which stalled the walk
  until the process was killed by hand. `listsCommands` gates it, and the tool
  it protects is the one the probe could never have helped.

- **No consumer's own knowledge reaches this package.** It never reads a repo
  registry, never resolves a repo to a binary, and holds no opinion about
  whether a verb was well chosen. Those are questions about *one portfolio's*
  CLIs; this answers questions about *a* CLI. A consumer passes in a binary
  name and gets a tree back. Strangers use this package, so no one
  deployment's knowledge belongs in its API.

- **A recipe names an entry point, never a command list.** `recipe.go` holds
  per-tool knowledge for tools no reader can reach, one entry per tool in its
  `recipes` table. That is not a violation of the rule above: git is every
  reader's git, not one portfolio's. What it must never hold is *what commands a tool has*. A list
  would be stale the day the tool released, while an entry point outlives it, so
  `git switch` appeared without anything here changing. The same goes for a
  refusal: `gitNeverRead` skips one screen that sleeps by design and still
  shows the command.

- **A recipe is also where a tool is stopped from being walked.** direnv reads
  `--help` as a path, so `direnv allow --help` authorizes a file called
  `--help` rather than printing anything. A reader would have found those
  commands and handed the walk a list it must not follow; a recipe says one
  level and means it. Reading a tool better can make it more dangerous, and
  this is where that is answered.

- **A recipe is frozen and a reader is not, so a tool a reader already handles
  never gets one.** Every entry in the table earns its place by being
  unreachable otherwise. Reading every CLI on PATH before and after a change,
  and diffing each tool's framework and node count, is what proves it.

- **The core takes no third-party dependencies; anything that needs one gets its
  own package.** What binds is containment rather than a blanket ban, so a
  consumer importing the core inherits nothing.

  Nothing needs the split yet. Reading a tool's help the way a person sees it
  takes no pseudo-terminal: `COLUMNS`, `FORCE_COLOR` and a declared `TERM`
  reproduce everything one produces. `DisplayRunner` is stdlib-only for that
  reason. Measure before reaching for a dependency here.

- **Every reader gets a hostile fixture.** A parser change can silently *reduce*
  coverage, and the failure looks like a tool that legitimately has no
  subcommands, so nothing downstream flags it. A reader without a fixture
  pinning its shape is a reader nothing will notice breaking.

- **The `go.mod` floor is chosen for callers, not derived from the lowest
  version the code needs.** Raising it excludes every caller on an older Go. A
  security fix to the standard library moves the `toolchain` directive and
  leaves the floor alone.

## Every external effect has one door

Anything that leaves the process goes through one named function, and every
caller uses it. A timeout, an environment change or a process-group rule
attaches there, once.

- **A subprocess** is built only in `capture` in `extract.go`. It holds the
  help timeout, the pipe delay and `isolateGroup`. `execRunner` and
  `DisplayRunner` are the two runners this package supplies, and both call
  it. A caller's own `Options.Runner` replaces them, and what it runs is that
  caller's business. No other file builds an `exec.Cmd`. `exec_unix.go` and
  `exec_other.go` import `os/exec` only to type `isolateGroup`'s argument.
- **The one file this package writes** is a snapshot version, written only by
  `Save` in `snapshot.go`, through `claimVersion`. It publishes each version whole by linking a temp
  file to `N.json`. Every other file is read.
- **The network** is never reached.

## Rules that live elsewhere

Layout, gofumpt, golangci-lint v2, doc comments, the module rules, and what to
test at which layer are house-wide standards rather than this repo's, and are
not restated here.

## Sanctioned exceptions

- **No goreleaser.** goreleaser builds binaries, and this package ships none.
  `release.yml` still cuts the tag, because the tag is what a consumer
  resolves.

## Never write the breaking-change trailer in a commit message

Those two words — either number, colon or not, subject or body — cut a major
release once this repo is past 0.x, and a major from v1 on is an outage rather
than a version. On 0.x, `allow-initial-development-versions` cuts them as a
minor. The analyzer matches them unanchored against the raw message and ORs the
result with the configured rules, so no config can stop it and it majors even a
`fix:` commit. **The ban covers a commit that merely discusses the trailer**;
name it some other way and never quote it.

The module path carries no `/vN` suffix, so once a v2 exists every consumer
resolving `@latest` silently keeps the highest v1 instead. The release workflow
reads this repo's own `.semrelrc`, and there is none, so no commit subject maps
to a major. Reaching 1.0 is dropping `allow-initial-development-versions`, and
v1 needs no path suffix. A deliberate v2 or later needs a `.semrelrc` mapping
`chore(release-major)` to a major, and the same release adds `/v2` to the module
path.

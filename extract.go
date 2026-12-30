package clisurface

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Framework is how a tool's tree has to be read. The distinction is not
// cosmetic: cobra ships a machine-readable command list, and everything else
// has to be scraped out of rendered help.
type Framework string

const (
	// FrameworkCobra is read from the tool's own completion callback rather
	// than from a screen, which is the only source here that is not scraped.
	FrameworkCobra Framework = "cobra"

	// FrameworkRich is typer/click: commands in box-drawn panels.
	FrameworkRich Framework = "rich"

	// FrameworkSection is a bare "Commands" heading under an underline rule,
	// with the whole tree on the root screen, so it is assembled from that
	// screen rather than walked. Only a command whose row defers its verbs with
	// <verb>, <command> or <subcommand> is read on its own screen.
	FrameworkSection Framework = "section"

	// FrameworkHeading is a heading ending in "commands:" followed by indented
	// rows, with help at every level, so it is walked. clap writes it, and so
	// do tools with no relation to clap — the name is the shape rather than any
	// library, because npm and terraform are read by it too.
	FrameworkHeading Framework = "heading"

	// FrameworkArgparse is Python's standard library: subcommands listed under
	// "positional arguments:" as a brace-wrapped set of choices, then one
	// indented row each.
	FrameworkArgparse Framework = "argparse"

	// FrameworkTraitlets is IPython's application framework, which every
	// jupyter binary is built on: a "Subcommands" heading over a rule, then one
	// bare command per line at column zero, each with an optional indented
	// description below it.
	FrameworkTraitlets Framework = "traitlets"

	// FrameworkGrouped files commands under headings of the tool's own, none of
	// them saying "commands", with help at every level, so it is walked. kong
	// writes it where commands declare a group.
	FrameworkGrouped Framework = "grouped"

	// FrameworkFlat is a tool presenting no subcommands at all.
	FrameworkFlat Framework = "flat"
)

// DefaultMaxDepth bounds the walk when [Options].MaxDepth is not set.
//
// The bound exists because a parser that mistakes an argument list for a
// command list recurses until the process dies, and a Rich "Arguments" panel
// is shaped exactly like a command list. The walk is therefore always bounded
// by something, whatever the number is.
//
// Four is meant to be generous rather than tight, sitting above how deep
// cobra, clap and Typer tools such as kubectl, docker and gh nest. A tree the
// bound cuts says so: the command it stopped at carries [Node].Bounded. Raise
// it through [Options] for a surface that nests further.
const DefaultMaxDepth = 4

// helpTimeout bounds one invocation. A var rather than a const so a test can
// lower it; it is unexported, so nothing outside this package can.
var helpTimeout = 20 * time.Second

// pipeDelay bounds the wait after the command itself is finished. A tool that
// daemonizes hands its stdout to a process the context cannot reach, so the
// read blocks on an EOF that never arrives. wl-copy does this and stalled a
// walk for as long as it was left running.
const pipeDelay = 2 * time.Second

// A Runner runs a command and returns everything it printed, stdout and stderr
// together. It returns the empty string when the command could not be run, or
// was stopped before it finished, because a screen cut short reads as a whole
// one. The walk takes nothing printed as no answer: [Extract] refuses such a
// root, and marks such a command below it with [Node].Unread. The string
// carries no reason, so the walk treats a missing binary and a silent one
// alike. At the root, [Extract] tells the two apart only for the default
// runner, as its doc says.
//
// A non-zero exit is not a failure here. Several tools print perfectly good
// help and then exit 1, so the status is deliberately ignored and only the
// output is read.
type Runner func(binary string, args ...string) string

// Options control how a surface is read. The zero value is usable: it runs the
// binary directly with color disabled, bounds the walk at [DefaultMaxDepth],
// and keeps no help bodies.
type Options struct {
	// Runner runs the tool. Nil selects the default, which executes the binary
	// with NO_COLOR, TERM=dumb and a wide COLUMNS. Whatever escape sequences
	// survive are stripped before any reader sees the text, under this runner
	// or any other. Supply one to read a tool under a pty, at a chosen width,
	// or with color preserved.
	Runner Runner

	// WithBody fills [Node].Body with each node's whole help screen. Off by
	// default because the bytes are real: a consumer that only wants the tree
	// should not carry every screen that produced it.
	WithBody bool

	// MaxDepth bounds how many words deep the walk goes. Zero selects
	// [DefaultMaxDepth].
	MaxDepth int

	// Concurrency bounds how many child commands are read at once. Zero selects
	// [runtime.NumCPU]; one reads serially, which is what a test wanting
	// deterministic ordering of side effects should ask for.
	//
	// This bounds processes, not goroutines. Reading a tool is spent almost
	// entirely waiting on the tool's own startup, so the limit that matters is
	// how many of those exist at once.
	Concurrency int
}

// maxDepth resolves the bound, so the zero value of Options stays meaningful.
func (o Options) maxDepth() int {
	if o.MaxDepth > 0 {
		return o.MaxDepth
	}
	return DefaultMaxDepth
}

// runner resolves the Runner, so callers never see a nil function value.
func (o Options) runner() Runner {
	if o.Runner != nil {
		return o.Runner
	}
	return execRunner
}

// concurrency resolves the process limit, so the zero value of Options stays
// meaningful.
func (o Options) concurrency() int {
	if o.Concurrency > 0 {
		return o.Concurrency
	}
	return runtime.NumCPU()
}

// limited wraps a Runner so that at most n of them are in flight.
//
// The limit is deliberately here rather than around the recursion. A parent
// waiting on its children holds no slot, so it cannot block the children it is
// waiting for — bounding the recursion instead would deadlock as soon as every
// slot was held by a parent.
func limited(run Runner, n int) Runner {
	sem := make(chan struct{}, n)
	return func(binary string, args ...string) string {
		sem <- struct{}{}
		defer func() { <-sem }()
		return run(binary, args...)
	}
}

// Node is one command in a tool's tree.
type Node struct {
	Path     []string `json:"path"`
	Name     string   `json:"name"`
	Short    string   `json:"short"`
	Usage    string   `json:"usage,omitempty"`
	Flags    []string `json:"flags,omitempty"`
	Children []*Node  `json:"children,omitempty"`

	// Body is everything the node printed when asked for its help, filled only
	// when [Options].WithBody is set. Usage and Flags are parsed out of it, so
	// a consumer that wants to render the screen a person would see takes this
	// rather than reassembling it. Short is not: it is the description the
	// parent's listing gave this command.
	Body string `json:"body,omitempty"`

	// Unread marks a command that was named but not read, so its children are
	// missing rather than absent. Call [ExtractAt] with its Path to read them.
	//
	// A surface can be too large to read whole. aws has hundreds of services,
	// and reading every one up front costs a call per service to show one screen.
	// A command is marked too when asking for its help or its completions got no
	// answer: the run timed out, never started, was killed or printed nothing.
	Unread bool `json:"unread,omitempty"`

	// Bounded marks a command the walk stopped at, under [Options].MaxDepth or a
	// recipe's own depth, so nothing below it was looked for. Its children are
	// unknown rather than absent, and a leaf at the bound is marked the same way.
	Bounded bool `json:"bounded,omitempty"`

	// childIndex is scratch used while assembling a section-format tree, where
	// a parent is implied by its rows rather than listed on its own.
	childIndex map[string]*Node

	// verbsElsewhere is scratch from the same assembly: the row named this
	// command with a verb placeholder, so its verbs are on its own screen.
	verbsElsewhere bool
}

// Leaf reports whether the node runs something rather than holding verbs.
func (n *Node) Leaf() bool { return len(n.Children) == 0 }

// Depth is how many words follow the binary name.
func (n *Node) Depth() int { return len(n.Path) }

// Tool is one binary's whole surface.
type Tool struct {
	Binary    string    `json:"binary"`
	Framework Framework `json:"framework"`
	Root      *Node     `json:"root"`
}

// Walk calls fn for every node below the root, parents before children.
func (t *Tool) Walk(fn func(*Node)) {
	if t.Root == nil {
		return
	}
	var rec func(*Node)
	rec = func(n *Node) {
		if n.Depth() > 0 {
			fn(n)
		}
		for _, c := range n.Children {
			rec(c)
		}
	}
	rec(t.Root)
}

var (
	usageRe     = regexp.MustCompile(`(?m)^\s*Usage:\s+(.*)$`)
	flagRe      = regexp.MustCompile(`(--[a-z][a-z0-9-]*)`)
	panelOpenRe = regexp.MustCompile(`^╭─+\s*(.*?)\s*─+╮`)
	panelRowRe  = regexp.MustCompile(`^[│|]\s+([a-z][a-z0-9:_-]*)\s{2,}(.*?)\s*[│|]\s*$`)

	// ansiRe matches every ECMA-48 escape sequence, in three alternatives
	// tried in order. CSI carries color, cursor movement and erasing. The
	// string sequences OSC, DCS, SOS, PM and APC run to BEL or ST, and a
	// hyperlink is one. The last takes the two-byte escapes and the nF ones,
	// such as the charset reset tput's sgr0 writes. It has to come last,
	// because the bytes that open the other two fall inside its range.
	ansiRe = regexp.MustCompile(`\x1b(?:\[[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]|[\]PX^_][^\x07\x1b]*(?:\x07|\x1b\\)|[\x20-\x2f]*[\x30-\x7e])`)
)

// skip are the commands every framework generates, which say nothing about the
// tool's own grammar.
var skip = map[string]bool{"help": true, "completion": true, "__complete": true}

// notCommandPanel are Rich panel titles that hold something other than
// subcommands. An "Arguments" panel read as a command list sends the walk into
// every argument, so a tool of a dozen commands can grow to about 2,000 nodes.
var notCommandPanel = []string{"option", "argument", "usage", "flag"}

// notCommandGroup are the titles a hand-written screen files something other
// than commands under, beyond what notCommandPanel already names.
var notCommandGroup = []string{
	"example", "environment", "exit", "output", "see also", "note", "file", "path", "variable", "format", "key",
}

// minGroupedRows is the fewest rows that read as a command list. One indented
// row under a title is as likely to be a sentence.
const minGroupedRows = 2

// maxGroupTitleWords keeps a sentence ending in a colon from opening a block.
const maxGroupTitleWords = 4

func execRunner(binary string, args ...string) string {
	return capture(binary, args, "COLUMNS=200", "NO_COLOR=1", "TERM=dumb")
}

// DisplayRunner returns a [Runner] that reads a tool the way a person would see
// it: wrapped to width, with color left intact. Pass it to [Options] when the
// help screen is going to be rendered rather than only parsed.
//
// A terminal type is declared rather than inherited, so the text a consumer
// gets does not change with the terminal it happens to run in. TERM=dumb
// suppresses color even where FORCE_COLOR is set, which is why the default
// runner — reading a surface to parse or diff it — sets exactly that.
//
// Measured against Typer, clap and cobra tools: this reproduces everything a
// pseudo-terminal produces, so no pty is involved. Two limits are the tools'
// own. Cobra tools emit no color under any environment or terminal. And a tool
// that wraps its help in source ignores COLUMNS, gh being one.
func DisplayRunner(width int) Runner {
	return func(binary string, args ...string) string {
		return capture(binary, args, "COLUMNS="+strconv.Itoa(width), "FORCE_COLOR=1", "CLICOLOR_FORCE=1", "TERM=xterm-256color")
	}
}

func capture(binary string, args []string, env ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), helpTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(cmd.Environ(), env...)
	cmd.WaitDelay = pipeDelay
	isolateGroup(cmd)
	// The error is not read, because it covers two runs that did answer: a
	// non-zero exit still prints usable help, and so does a tool whose daemon
	// holds the pipe after the tool itself exits.
	out, _ := cmd.CombinedOutput()
	if ctx.Err() != nil || cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
		return "" // timed out, never started, or killed by a signal
	}
	return string(out)
}

// unanswered reports whether a run gave nothing to read, which says that the
// command was not read rather than that it holds no commands.
func unanswered(raw string) bool { return strings.TrimSpace(StripANSI(raw)) == "" }

// StripANSI removes every ECMA-48 escape sequence from s: color and other CSI
// sequences, private and colon-form ones included, OSC hyperlinks and the other
// string sequences, and the two-byte and charset escapes such as the one
// tput's sgr0 writes. A parser then matches on the text rather than on what
// the tool wrapped it in.
//
// Every reader here runs on the result; only [Node].Body keeps what the tool
// actually printed. A caller rendering or matching a body as plain text strips
// it with this.
func StripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

// Extract reads one binary's whole command tree.
//
// It returns an error when the binary gives no answer to --help, which is what
// a name that is not on PATH does. Reading that as a tool with no subcommands
// is the failure worth refusing: the result would be well formed, carry no
// signal that anything was missing, and confidently describe a tool that does
// not exist.
//
// With the default runner, the error says when the binary cannot be found on
// PATH. A caller's own [Runner] may run the binary somewhere else, so with one
// the error says only that nothing was printed.
func Extract(binary string, opts Options) (*Tool, error) {
	run := limited(opts.runner(), opts.concurrency())
	if r, ok := recipeFor(binary); ok {
		return extractByRecipe(binary, r, opts, run)
	}
	rootRaw := run(binary, "--help")
	if unanswered(rootRaw) {
		return nil, noRootHelp(binary, opts)
	}
	rootHelp := StripANSI(rootRaw)
	fw, rootCompletion := detectFramework(binary, rootHelp, run)
	w := walk{binary: binary, fw: fw, opts: opts, run: run, rootCompletion: rootCompletion}
	t := &Tool{Binary: binary, Framework: w.fw}
	t.Root = build(w, nil, "", 0, "", rootRaw)
	return t, nil
}

// noRootHelp refuses a root that gave nothing to read. A [Runner] returns no
// reason, so the error names a cause only where this package can check one.
// The default runner runs the binary from this process's PATH, so a failed
// lookup there is the cause. A caller's own runner may run it anywhere, and a
// lookup here would say nothing about that place.
func noRootHelp(binary string, opts Options) error {
	if opts.Runner == nil {
		if _, err := exec.LookPath(binary); err != nil {
			return fmt.Errorf("clisurface: cannot run %q: %w", binary, err)
		}
	}
	return fmt.Errorf("clisurface: %q printed no help, or did not finish printing it", binary)
}

// walk carries what does not change between levels, so build takes one of these
// rather than repeating four arguments down every recursive call.
type walk struct {
	binary string
	fw     Framework
	opts   Options
	run    Runner

	// rootCompletion is what the root's completion callback answered while the
	// framework was detected, so build reads the root from it rather than
	// running the probe a second time. Nil unless the tool is cobra.
	rootCompletion []child
}

// detectFramework takes the root help rather than fetching it, because Extract
// has already paid for that spawn and spawning is the whole cost of a read. For
// a cobra tool it also returns the root's completion answer, which detecting
// the framework already paid for in the same way.
func detectFramework(binary, rootHelp string, run Runner) (Framework, []child) {
	if listsCommands(rootHelp) {
		if kids := cobraChildren(binary, nil, run); kids != nil {
			return FrameworkCobra, kids
		}
	}
	for _, r := range readers {
		if r.recognizes(binary, rootHelp) {
			return r.fw, nil
		}
	}
	return FrameworkFlat, nil
}

// A reader is one help-screen shape: the [Framework] it reports, how a root
// screen is recognized as that shape, and how a screen of that shape yields its
// commands.
type reader struct {
	fw         Framework
	recognizes func(binary, rootHelp string) bool

	// children is nil for a shape whose tree is not walked level by level.
	children func(binary, help string) []child
}

// readers are the shapes read from the help screen, in the order
// detectFramework tries them. Each one sees only a root screen that no earlier
// entry claimed, so the order is part of what each recognizes.
//
// Cobra is not listed, because it is recognized by probing the tool rather
// than by reading its screen, and its commands come from that probe.
// [FrameworkFlat] is what no entry recognizes.
var readers = []reader{
	{
		fw:         FrameworkRich,
		recognizes: func(_, rootHelp string) bool { return strings.Contains(rootHelp, "╭─") },
		children:   func(_, help string) []child { return richChildren(help) },
	},
	{
		// The whole tree is on the root screen, so build assembles it there
		// rather than reading children at each level.
		fw:         FrameworkSection,
		recognizes: func(binary, rootHelp string) bool { return len(sectionRows(binary, rootHelp)) > 0 },
	},
	{
		// After section, because that format writes a bare "Commands" heading
		// with an underline rule where this one writes "…commands:" and no rule.
		fw:         FrameworkHeading,
		recognizes: func(binary, rootHelp string) bool { return len(headingChildren(binary, rootHelp)) > 0 },
		children:   headingChildren,
	},
	{
		fw:         FrameworkArgparse,
		recognizes: func(_, rootHelp string) bool { return len(argparseChildren(rootHelp)) > 0 },
		children:   func(_, help string) []child { return argparseChildren(help) },
	},
	{
		fw:         FrameworkTraitlets,
		recognizes: func(_, rootHelp string) bool { return len(traitletsChildren(rootHelp)) > 0 },
		children:   func(_, help string) []child { return traitletsChildren(help) },
	},
	{
		// Last, because its only mark is a title of the tool's choosing, so it
		// may claim only a screen no reader with a firmer mark recognized.
		fw:         FrameworkGrouped,
		recognizes: func(_, rootHelp string) bool { return len(groupedChildren(rootHelp)) >= minGroupedRows },
		children:   func(_, help string) []child { return groupedChildren(help) },
	},
}

// readerFor is the entry in readers that reports fw, and false for cobra and
// flat, which no entry reports.
func readerFor(fw Framework) (reader, bool) {
	for _, r := range readers {
		if r.fw == fw {
			return r, true
		}
	}
	return reader{}, false
}

// build reads one node and everything below it. prefetched is the help screen
// the caller already paid for, empty at every level but the root: Extract runs
// the root --help to detect the framework, and running it a second time here
// would double the cost of every tool and any side effect it has.
func build(w walk, path []string, short string, depth int, parentHelp, prefetched string) *Node {
	raw := prefetched
	if raw == "" {
		args := append(append([]string{}, path...), "--help")
		raw = w.run(w.binary, args...)
	}
	help := StripANSI(raw)

	n := nodeFromHelp(w.binary, path, short, raw, w.opts)
	if unanswered(raw) {
		n.Unread = true
		return n
	}
	// A tool with no per-command help answers `tool sub --help` with the root
	// screen, which hand-rolled help renderers routinely do. Reading that as
	// sub's own children makes every command list its siblings, at every level,
	// until the depth bound stops it.
	if parentHelp != "" && help == parentHelp {
		return n
	}
	if depth >= w.opts.maxDepth() {
		n.Bounded = true
		return n
	}

	// The section format prints its tree on the root screen, so it is assembled
	// in one pass instead of walked. Only a row deferring its verbs earns a read.
	if w.fw == FrameworkSection {
		if len(path) == 0 {
			n.Children = sectionTree(w.binary, help)
			readDeferredVerbs(w, n.Children, help)
		}
		return n
	}

	var kids []child
	if w.fw == FrameworkCobra {
		// __complete is exact about names but does not say what kind of name it
		// is returning: for a leaf carrying ValidArgs it answers with the
		// argument values, so a command accepting one of three fixed keywords
		// offers those three and they parse as three subcommands. Only names
		// the help screen also presents as commands survive.
		completion := w.rootCompletion
		if len(path) > 0 {
			completion = cobraChildren(w.binary, path, w.run)
			// Cobra answers for a command with nothing below it too, so no
			// answer says nothing about what this one holds.
			n.Unread = completion == nil
		}
		kids = keepListed(completion, helpCommandNames(help))
	} else if r, ok := readerFor(w.fw); ok && r.children != nil {
		kids = r.children(w.binary, help)
	}
	real := keepNested(n.Name, kids)
	if len(real) == 0 {
		return n
	}

	// Siblings are read concurrently because the cost of a read is the tool's
	// own startup, not this walk. Each goroutine writes one distinct element of
	// a pre-sized slice, which needs no lock and keeps the children in the order
	// the help screen listed them; Wait is what publishes those writes.
	n.Children = make([]*Node, len(real))
	var wg sync.WaitGroup
	for i, k := range real {
		wg.Add(1)
		go func() {
			defer wg.Done()
			childPath := append(append([]string{}, path...), k.name)
			n.Children[i] = build(w, childPath, k.desc, depth+1, help, "")
		}()
	}
	wg.Wait()
	return n
}

// nodeFromHelp is one command as its own help screen describes it, with no
// children. raw is the screen as the tool printed it, and empty for a command
// that was named but not read.
func nodeFromHelp(binary string, path []string, short, raw string, opts Options) *Node {
	help := StripANSI(raw)
	n := &Node{Path: append([]string{}, path...), Short: short, Flags: uniqueFlags(help)}
	if opts.WithBody {
		n.Body = raw
	}
	if len(path) > 0 {
		n.Name = path[len(path)-1]
	} else {
		n.Name = binary
	}
	if m := usageRe.FindStringSubmatch(help); m != nil {
		n.Usage = strings.TrimSpace(m[1])
	}
	return n
}

type child struct{ name, desc string }

// keepNested is the rows on parent's screen that name a command below it.
func keepNested(parent string, kids []child) []child {
	var nested []child
	for _, k := range kids {
		if nestsUnder(parent, k.name) {
			nested = append(nested, k)
		}
	}
	return nested
}

// nestsUnder reports whether a row on parent's screen names a command below
// parent. A row echoing its own parent is a parse artifact, not a command.
//
// oclif namespaces with a colon rather than nesting: the command is `netlify
// agents:create`, and `netlify agents` is the whole of its parent. Reading the
// row as a child builds `netlify agents agents:create`, which does not run —
// and handing over a command that does not run is worse than stopping a level
// higher. Measured across a corpus of popular npm CLIs: 200 such nodes over
// five tools.
func nestsUnder(parent, name string) bool {
	return name != parent && !strings.HasPrefix(name, parent+":")
}

// helpCommandNames is the first word of every indented row in a help screen.
//
// Deliberately not keyed off an "Available Commands:" heading. A cobra tool may
// replace the default help template with one that groups commands under its own
// titles, so the heading would have to be enumerated per tool. Flag rows start
// with a dash and drop out; example rows start with the binary name and fail the
// intersection.
func helpCommandNames(help string) map[string]bool {
	names := map[string]bool{}
	for _, line := range strings.Split(help, "\n") {
		if line == "" || !strings.HasPrefix(line, " ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		// gh punctuates its rows as `auth:  Authenticate ...` while __complete
		// answers `auth`, so an unstripped colon empties the intersection.
		if name := strings.TrimSuffix(fields[0], ":"); isCommandName(name) {
			names[name] = true
		}
	}
	return names
}

func keepListed(kids []child, listed map[string]bool) []child {
	out := make([]child, 0, len(kids))
	for _, k := range kids {
		if listed[k.name] {
			out = append(out, k)
		}
	}
	return out
}

// cobraChildren asks cobra's own completion callback. Returns nil when the tool
// is not cobra, which is also how the framework is detected.
//
// The root call is gated on [listsCommands]. Detecting by probe means running
// every tool with an argument it may not implement, and a tool that takes free
// text acts on that argument instead of rejecting it.
func cobraChildren(binary string, path []string, run Runner) []child {
	args := append([]string{"__complete"}, path...)
	args = append(args, "")
	out := StripANSI(run(binary, args...))
	if !strings.Contains(out, ":") || !strings.Contains(out, "Completion ended") {
		return nil
	}
	var kids []child
	for _, line := range strings.Split(out, "\n") {
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "Completion") {
			continue
		}
		name, desc, _ := strings.Cut(line, "\t")
		name = strings.TrimSpace(name)
		if !isOwnCommand(name) {
			continue
		}
		kids = append(kids, child{name, strings.TrimSpace(desc)})
	}
	if kids == nil {
		return []child{} // cobra answered, this node simply has no subcommands
	}
	return kids
}

func richChildren(help string) []child {
	var kids []child
	inPanel := false
	for _, line := range strings.Split(help, "\n") {
		if m := panelOpenRe.FindStringSubmatch(line); m != nil {
			inPanel = !titleIsNotCommands(m[1])
			continue
		}
		if strings.HasPrefix(line, "╰") {
			inPanel = false
			continue
		}
		if !inPanel {
			continue
		}
		if m := panelRowRe.FindStringSubmatch(line); len(m) == 3 && isOwnCommand(m[1]) {
			kids = append(kids, child{m[1], strings.TrimSpace(m[2])})
		}
	}
	return kids
}

// commaRun reads a row that lists several commands separated by commas, which
// is how a tool with too many to describe individually prints them.
//
// All or nothing per row, and every token has to be a command name. That is
// what keeps the wrapped continuation of a long description out: prose wraps
// without commas, and the moment one token is not a name the row is refused
// whole rather than contributing the tokens that happened to look right.
//
// Descriptions are genuinely absent here rather than dropped. A tool printing
// its commands this way has none to give at this level; each one still
// describes itself in its own help.
func commaRun(row string) []child {
	parts := strings.Split(row, ",")
	if len(parts) < 2 {
		return nil
	}
	out := make([]child, 0, len(parts))
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			continue // the trailing comma before the list wraps
		}
		if !isCommandName(name) {
			return nil
		}
		if isOwnCommand(name) {
			out = append(out, child{name: name})
		}
	}
	return out
}

// listsCommands reports whether a help screen names a command section at all.
//
// It gates the __complete probe, and an argument is the reason it has to. A
// token handed to a tool that does not implement it is not inert: wl-copy takes
// free text, so probing it wrote "__complete" to the clipboard and left a
// daemon holding the pipe. A tool that lists no commands has nothing the probe
// could tell us, and is exactly the tool the probe can damage.
//
// Broader than [isCommandHeading] in the one direction cobra needs: indentation
// is allowed, because sesh centers its "COMMANDS" heading inside a styled box
// and is still cobra. Narrower in one: "The commands are:" is the go command's
// heading and no cobra tool's, so a tool shaped like go is never handed the
// probe.
//
// What replaces the indent test is the gutter, which keeps terraform's
// "metadata  Metadata related commands:" out.
func listsCommands(help string) bool {
	for _, line := range strings.Split(help, "\n") {
		trimmed := strings.TrimSpace(line)
		if !hasGutter(trimmed) && endsInCommands(trimmed) {
			return true
		}
	}
	return false
}

// hasGutter reports whether a trimmed line is split into columns by two spaces
// or a tab. A row carries its description after one, while a heading is the
// whole line.
func hasGutter(trimmed string) bool {
	return strings.Contains(trimmed, "  ") || strings.Contains(trimmed, "\t")
}

// endsInCommands reports whether a title ends in "commands", in any case and
// with or without a colon. gh writes "CORE COMMANDS" and cobra's own template
// writes "Available Commands:".
func endsInCommands(title string) bool {
	return strings.HasSuffix(strings.TrimSuffix(strings.ToLower(title), ":"), "commands")
}

// isCommandHeading reports whether a line opens a block of commands.
//
// The suffix is matched rather than the whole line, because what precedes it
// varies: "Commands:", "SUBCOMMANDS:", and a tool that splits its list into
// "Main commands:" and "All other commands:". A tool may open several such
// blocks and every one of them is read.
//
// The colon is optional. oclif writes "COMMANDS" in caps with none, as eas,
// netlify, ntl, nypm and ipx do, and a required colon reads each as flat.
//
// The go command writes "The commands are:", and there the colon is required.
// Without it, a wrapped sentence ending in "the commands are" would open a
// block.
//
// The heading must be unindented, and must be the whole line. Without the first
// a description ending in "commands:" opens a block; without the second so does
// terraform's row "metadata  Metadata related commands:", which is why the
// gutter is what separates a heading from a row.
func isCommandHeading(line, trimmed string) bool {
	if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
		return false
	}
	if hasGutter(trimmed) {
		return false
	}
	return endsInCommands(trimmed) || strings.HasSuffix(strings.ToLower(trimmed), "commands are:")
}

// argparseChildren reads Python argparse's subparser block.
//
// The block is an unindented "positional arguments:", then the choices wrapped
// in braces, then one indented row per subcommand.
//
// The brace line is what makes it a subcommand list rather than an ordinary
// argument, and requiring it is the whole guard. `pre-commit --help` and
// `pre-commit run --help` both write "positional arguments:"; only the first
// follows it with choices, and the second names a single argument called hook.
// A subparser given metavar="<command>" prints that word in place of the braces,
// and it stands for a verb as the braces do.
func argparseChildren(help string) []child {
	lines := strings.Split(help, "\n")
	for i, line := range lines {
		if line != "positional arguments:" {
			continue
		}
		choices := i + 1
		for choices < len(lines) && strings.TrimSpace(lines[choices]) == "" {
			choices++
		}
		if choices >= len(lines) {
			return nil
		}
		first := strings.TrimSpace(lines[choices])
		if !strings.HasPrefix(first, "{") && !verbPlaceholders[first] {
			return nil
		}

		var kids []child
		for _, row := range lines[choices+1:] {
			if strings.TrimSpace(row) == "" {
				continue
			}
			if !strings.HasPrefix(row, "    ") {
				break // "options:" and every other section is unindented
			}
			// A wrapped continuation of the choices carries no gutter, which is
			// what keeps "gc,hazmat,migrate-config}" out.
			name, desc, found := strings.Cut(strings.TrimSpace(row), "  ")
			if !found {
				continue
			}
			name = strings.TrimSpace(name)
			if !isOwnCommand(name) {
				continue
			}
			kids = append(kids, child{name, strings.TrimSpace(desc)})
		}
		return kids
	}
	return nil
}

// traitletsChildren reads IPython's application framework, which every jupyter
// binary is built on.
//
//	Subcommands
//	===========
//	Subcommands are launched as `lab cmd [args]`. For information on using
//	subcommand 'cmd', do: `lab cmd -h`.
//
//	build
//	clean
//	  Delete the build files.
//
// A heading is a line the next line underlines. That is what opens the block
// and what closes it — "Options" over its own rule ends the commands.
//
// Inside, a command is an unindented line of exactly one word. The prose above
// them is unindented too, and every line of it carries spaces, which is the
// whole of the distinction. Descriptions are indented and optional: jupyter-lab
// writes none at all while ipython writes one under each.
func traitletsChildren(help string) []child {
	lines := strings.Split(help, "\n")
	var kids []child
	inSection := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		underlined := i+1 < len(lines) && trimmed != "" && isRule(strings.TrimSpace(lines[i+1]))

		if underlined {
			inSection = strings.EqualFold(trimmed, "subcommands")
			continue
		}
		if !inSection || trimmed == "" || isRule(trimmed) {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			// The description of the command above it, which several tools omit.
			if len(kids) > 0 && kids[len(kids)-1].desc == "" {
				kids[len(kids)-1].desc = trimmed
			}
			continue
		}
		if strings.ContainsAny(trimmed, " \t") || !isOwnCommand(trimmed) {
			continue // the prose above the list, every line of which has spaces
		}
		kids = append(kids, child{name: trimmed})
	}
	return kids
}

// headingChildren reads a heading ending in "commands:", then the indented rows
// under it, until an unindented heading ends the block.
//
// Unlike the section format this is walked rather than assembled in one pass,
// because a tool writing this shape gives every group its own help screen
// carrying its own heading.
//
// Nothing about the rows is pinned, because the tools writing this shape
// disagree about all of it. The indent is two spaces in some, four in others,
// and a tab in the go command. The block is not always first — it can sit
// below "Options:", and a tool may open several under headings of its own. A
// row may carry aliases after the name, as `build, b`, of which only the first
// is a command. And a row may carry no description at all, listing several
// commands separated by commas instead.
func headingChildren(binary, help string) []child {
	var kids []child
	inSection := false
	for _, line := range strings.Split(help, "\n") {
		trimmed := strings.TrimSpace(line)
		if isCommandHeading(line, trimmed) {
			inSection = true
			continue
		}
		if !inSection {
			continue
		}
		if trimmed == "" {
			continue
		}
		// The go command indents every row with a tab.
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			// Only a heading ends the block, and the colon is what marks one.
			// zk groups its commands under bare unindented labels, NOTEBOOK and
			// NOTES, which sit inside the block. "Flags:" closes it.
			if strings.HasSuffix(trimmed, ":") {
				inSection = false
			}
			continue
		}
		// The two-space gutter is required rather than optional: it is what
		// separates a command row from the wrapped continuation of a long
		// description, which is indented and would otherwise read as a command
		// named after its own last word.
		name, desc, found := strings.Cut(trimmed, "  ")
		if !found {
			// No gutter, so there is no description to the right. Either the
			// row is a comma-separated run of names, or it is the wrapped
			// continuation of the description above it.
			kids = append(kids, commaRun(trimmed)...)
			continue
		}
		name, _, _ = strings.Cut(name, ",")
		name, _ = commandFromRow(name, binary)
		if first, _, _ := strings.Cut(name, " "); !isOwnCommand(first) {
			continue
		}
		kids = append(kids, child{name, strings.TrimSpace(desc)})
	}
	return kids
}

// groupedChildren reads a screen filing its commands under titles of its own.
//
//	Planning:
//	  ideas list                     List every idea
//	  ideas promote <idea> --summary <text> [flags]
//	                                 Create the initiative an idea becomes
//	Doing:
//	  next                           The order to take the work in
//
// A row naming a noun and its verb yields the noun once, because the noun's own
// screen lists the verb. That verb's description says nothing about the noun, so
// the noun takes none.
//
// A title can head anything, so a row must show it is a command. It sits at the
// two-space indent, which keeps a wrapped description out. It carries a gutter,
// or overflows with its description on the deeper line below, which keeps an
// indented sentence out. Any other unindented line closes the block.
func groupedChildren(help string) []child {
	var kids []child
	seen := map[string]bool{}
	inGroup := false
	lines := strings.Split(help, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inGroup = isGroupTitle(trimmed)
			continue
		}
		if !inGroup || !strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "   ") {
			continue
		}
		left, desc, found := strings.Cut(trimmed, "  ")
		if !found && !overflows(lines, i) {
			continue
		}
		words := strings.Fields(left)
		if !isOwnCommand(words[0]) || seen[words[0]] {
			continue
		}
		seen[words[0]] = true
		if len(words) > 1 && isCommandName(words[1]) {
			desc = ""
		}
		kids = append(kids, child{words[0], strings.TrimSpace(desc)})
	}
	return kids
}

// isGroupTitle says whether an unindented line is a short title that could head
// a block of commands.
func isGroupTitle(trimmed string) bool {
	if !strings.HasSuffix(trimmed, ":") || len(strings.Fields(trimmed)) > maxGroupTitleWords {
		return false
	}
	lower := strings.ToLower(trimmed)
	for _, word := range notCommandGroup {
		if strings.Contains(lower, word) {
			return false
		}
	}
	return !titleIsNotCommands(trimmed)
}

// overflows says whether the next line continues this row at a deeper indent.
func overflows(lines []string, i int) bool {
	return i+1 < len(lines) && strings.HasPrefix(lines[i+1], "   ") && strings.TrimSpace(lines[i+1]) != ""
}

// commandFromRow reads the command out of the left half of a row, which carries
// more than the name in three real shapes.
//
// yargs repeats the whole invocation — "nyc instrument <input> [output]" — and
// oclif's netlify decorates each row with a shell prompt, "$ blobs". Neither
// is a name as written, and refusing them reads nyc, metro, newman, cdk and
// netlify as flat tools.
//
// The argument spec is dropped by keeping leading command words and stopping at
// the first word that is not one: "sync push" stays two words while
// "run [options] <collection>" becomes one. That word is returned as argument,
// empty when the row has none, because a verb placeholder there says that the
// command's verbs are on its own screen.
func commandFromRow(left, binary string) (name, argument string) {
	left = strings.TrimSpace(left)
	left = strings.TrimPrefix(left, "$ ")
	left = strings.TrimPrefix(left, binary+" ")

	var words []string
	for _, w := range strings.Fields(left) {
		if !isCommandName(w) {
			argument = w
			break
		}
		words = append(words, w)
	}
	return strings.Join(words, " "), argument
}

// sectionTree assembles the whole tree from the root screen's rows. A row may
// name more than one word, as when a screen lists `sync setup`, `sync status`
// and `sync push` rather than a `sync` parent — so the leading command words
// become a path and the shared prefix becomes a parent node that the help never
// lists on its own.
func sectionTree(binary, help string) []*Node {
	var roots []*Node
	byName := map[string]*Node{}

	for _, c := range sectionRows(binary, help) {
		words := strings.Fields(c.name)
		parent := &roots
		var path []string
		lookup := byName
		for i, w := range words {
			path = append(path, w)
			node, ok := lookup[w]
			if !ok {
				node = &Node{Path: append([]string{}, path...), Name: w}
				lookup[w] = node
				*parent = append(*parent, node)
			}
			if i == len(words)-1 {
				// First row wins. A screen may list `install` and
				// `install --check` as separate rows; both reduce to the same
				// command, and the second would otherwise overwrite the real
				// description with the flag's.
				if node.Short == "" {
					node.Short = c.desc
				}
				node.verbsElsewhere = node.verbsElsewhere || c.verbsElsewhere
			} else {
				if node.childIndex == nil {
					node.childIndex = map[string]*Node{}
				}
				lookup = node.childIndex
				parent = &node.Children
			}
		}
	}
	return roots
}

// readDeferredVerbs gives each command whose row deferred its verbs the
// children its own screen lists, then does the same below them.
//
// Nothing else under a section-format root is read. A hand-rolled command may
// take --help as an argument rather than a request, so a leaf the root screen
// shows as complete is never handed one.
func readDeferredVerbs(w walk, nodes []*Node, rootHelp string) {
	var wg sync.WaitGroup
	for _, node := range nodes {
		if !node.verbsElsewhere || len(node.Children) > 0 {
			continue
		}
		if len(node.Path) >= w.opts.maxDepth() {
			node.Bounded = true
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			args := append(append([]string{}, node.Path...), "--help")
			help := StripANSI(w.run(w.binary, args...))
			if unanswered(help) {
				node.Unread = true
				return
			}
			if help == rootHelp {
				return
			}
			if own := nodeAt(sectionTree(w.binary, help), node.Path); own != nil {
				node.Children = own.Children
			}
		}()
	}
	wg.Wait()
	for _, node := range nodes {
		readDeferredVerbs(w, node.Children, rootHelp)
	}
}

// nodeAt follows path down a tree by name, or returns nil where it leaves it.
func nodeAt(nodes []*Node, path []string) *Node {
	var found *Node
	for _, name := range path {
		found = nil
		for _, n := range nodes {
			if n.Name == name {
				found = n
				break
			}
		}
		if found == nil {
			return nil
		}
		nodes = found.Children
	}
	return found
}

// verbPlaceholders are the argument spellings that stand for a verb. A row
// whose command words end in one names a namespace whose verbs its own screen
// lists, though the root screen shows nothing below it.
var verbPlaceholders = map[string]bool{"<verb>": true, "<command>": true, "<subcommand>": true}

// sectionRow is one command row of a section-format screen.
type sectionRow struct {
	name, desc     string
	verbsElsewhere bool
}

// sectionRows reads the hand-rolled shape: a "Commands" heading, an underline
// rule, then indented rows. Some such screens prefix each row with the tool's
// own name and some do not, and [commandFromRow] reads both.
func sectionRows(binary, help string) []sectionRow {
	var kids []sectionRow
	inSection := false
	for _, line := range strings.Split(help, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "Commands" {
			inSection = true
			continue
		}
		if inSection && trimmed != "" && isRule(trimmed) {
			continue
		}
		if inSection && trimmed == "" {
			continue
		}
		if inSection && !strings.HasPrefix(line, " ") {
			inSection = false // a new unindented heading ends the block
			continue
		}
		if !inSection {
			continue
		}
		// Split on the two-space gutter rather than pattern-matching the row:
		// the left side is "name [args]" in every variant of this format, and
		// the arg spellings vary too much to enumerate ([--tag <name>],
		// <verb>, --to <path>).
		left, desc, found := strings.Cut(strings.TrimLeft(line, " "), "  ")
		if !found {
			continue
		}
		name, argument := commandFromRow(left, binary)
		first, _, _ := strings.Cut(name, " ")
		if !isOwnCommand(first) || !nestsUnder(binary, name) {
			continue
		}
		kids = append(kids, sectionRow{
			name:           name,
			desc:           strings.TrimSpace(desc),
			verbsElsewhere: verbPlaceholders[strings.ToLower(argument)],
		})
	}
	return kids
}

func isRule(s string) bool {
	for _, r := range s {
		if r != '─' && r != '-' && r != '━' && r != '=' {
			return false
		}
	}
	return len(s) > 0
}

func titleIsNotCommands(title string) bool {
	t := strings.ToLower(title)
	for _, w := range notCommandPanel {
		if strings.Contains(t, w) {
			return true
		}
	}
	return false
}

// isOwnCommand reports whether a word names a command of the tool's own: a
// command name, and not one of those every framework generates. Each reader asks
// it of every row, because a reader is recognized by how many commands it reads.
func isOwnCommand(word string) bool {
	return isCommandName(word) && !skip[word]
}

func isCommandName(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false // a leading dash is a flag, not a command
	}
	for _, r := range s {
		lower := r >= 'a' && r <= 'z'
		digit := r >= '0' && r <= '9'
		punct := r == '-' || r == '_' || r == ':'
		if !lower && !digit && !punct {
			return false
		}
	}
	return true
}

func uniqueFlags(help string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range flagRe.FindAllStringSubmatch(help, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

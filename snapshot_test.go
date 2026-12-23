package clisurface

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// node and tool build surfaces by hand, so a diff test states the shape it is
// about rather than the help screens that would have produced it.
func node(path ...string) *Node {
	return &Node{Path: path, Name: path[len(path)-1]}
}

func tool(binary string, children ...*Node) *Tool {
	return &Tool{
		Binary:    binary,
		Framework: FrameworkCobra,
		Root:      &Node{Name: binary, Children: children},
	}
}

var testTime = time.Date(2026, 8, 12, 9, 0, 0, 0, time.UTC)

func snap(version int, tools ...*Tool) *Snapshot {
	return &Snapshot{Version: version, Taken: testTime, Tools: tools}
}

func flagged(name string, flags ...string) *Node {
	n := node(name)
	n.Flags = flags
	return n
}

func hasEntry(entries []Entry, want string) bool {
	for _, e := range entries {
		if e.String() == want {
			return true
		}
	}
	return false
}

func TestRemovedCommandIsReported(t *testing.T) {
	before := snap(1, tool("demo", node("list"), node("prune")))
	after := snap(2, tool("demo", node("list")))

	d := Compare(before, after)

	if !hasEntry(d.Removed, "demo prune") {
		t.Errorf("`demo prune` should be reported removed, got %v", strung(d.Removed))
	}
	if len(d.Added) != 0 {
		t.Errorf("nothing was added, got %v", strung(d.Added))
	}
}

func TestAddedCommandIsReported(t *testing.T) {
	before := snap(1, tool("demo", node("list")))
	after := snap(2, tool("demo", node("list"), node("show")))

	d := Compare(before, after)

	if !hasEntry(d.Added, "demo show") {
		t.Errorf("`demo show` should be reported added, got %v", strung(d.Added))
	}
	if len(d.Removed) != 0 {
		t.Errorf("nothing was removed, got %v", strung(d.Removed))
	}
}

// A rename has no dedicated shape: it is the removal and the addition together,
// which is what makes it findable at all from the outside.
func TestRenameIsOneRemovalAndOneAddition(t *testing.T) {
	before := snap(1, tool("demo", node("view")))
	after := snap(2, tool("demo", node("show")))

	d := Compare(before, after)

	if !hasEntry(d.Removed, "demo view") || !hasEntry(d.Added, "demo show") {
		t.Errorf("a rename should be view removed and show added, got removed=%v added=%v",
			strung(d.Removed), strung(d.Added))
	}
}

func TestRemovedFlagIsReported(t *testing.T) {
	before := snap(1, tool("demo", flagged("list", "--json", "--all")))
	after := snap(2, tool("demo", flagged("list", "--json")))

	d := Compare(before, after)

	if !hasEntry(d.Removed, "demo list --all") {
		t.Errorf("`--all` should be reported removed from `demo list`, got %v", strung(d.Removed))
	}
	if hasEntry(d.Removed, "demo list") {
		t.Error("the command itself survived; only its flag went")
	}
}

// The load-bearing case. A tool that was simply not installed when one side was
// read would otherwise contribute its whole tree, burying the single change a
// diff is run to find.
func TestAToolMissingOnOneSideIsReportedWholeNotPerCommand(t *testing.T) {
	before := snap(1,
		tool("demo", node("list")),
		tool("gone", node("alpha"), node("beta"), node("gamma")),
	)
	after := snap(2, tool("demo", node("list")))

	d := Compare(before, after)

	if len(d.ToolsRemoved) != 1 || d.ToolsRemoved[0] != "gone" {
		t.Errorf("`gone` should be reported as a whole tool, got %v", d.ToolsRemoved)
	}
	for _, e := range d.Removed {
		if e.Tool == "gone" {
			t.Errorf("commands of an absent tool must not be listed individually, got %q", e.String())
		}
	}
}

// A help run or a completion call that gave no answer says nothing about what
// the command holds, so a diff against that reading lists the command as unread
// and none of its flags or verbs as removed.
func TestACommandThatGaveNoAnswerIsUnreadRatherThanEmptied(t *testing.T) {
	answers := map[string]string{
		"--help":            cobraRoot,
		"__complete ":       "books\tWork with books\n:4\nCompletion ended with directive: x",
		"books --help":      "Usage:\n  demo books [command]\n\nAvailable Commands:\n  add    Add\n\nFlags:\n  --json\n",
		"__complete books ": "add\tAdd\n:4\nCompletion ended with directive: x",
		"books add --help":  "Usage:\n  demo books add [flags]\n",

		"__complete books add ": ":4\nCompletion ended with directive: x",
	}
	whole := snap(1, extract(t, fakeRunner(answers)))

	for _, silent := range []string{"books --help", "__complete books "} {
		t.Run(silent, func(t *testing.T) {
			partial := maps.Clone(answers)
			delete(partial, silent)

			d := Compare(whole, snap(2, extract(t, fakeRunner(partial))))

			if len(d.Removed) != 0 || d.Empty() {
				t.Errorf("removed = %v and Empty = %v, want nothing removed and a diff that is not empty", strung(d.Removed), d.Empty())
			}
			if got := strings.Join(strung(d.Unread), ","); got != "demo books" {
				t.Errorf("unread = %q, want only `demo books`", got)
			}
		})
	}
}

func TestIdenticalSurfacesAreEmpty(t *testing.T) {
	tools := []*Tool{tool("demo", flagged("list", "--json"), node("show"))}
	d := Compare(snap(1, tools...), snap(2, tools...))

	if !d.Empty() {
		t.Errorf("identical surfaces should diff to nothing, got removed=%v added=%v tools=%v/%v",
			strung(d.Removed), strung(d.Added), d.ToolsRemoved, d.ToolsAdded)
	}
}

func TestSaveAssignsTheNextVersion(t *testing.T) {
	dir := t.TempDir()

	first, err := Save(dir, []*Tool{tool("demo")}, testTime)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	second, err := Save(dir, []*Tool{tool("demo")}, testTime)
	if err != nil {
		t.Fatalf("save: %v", err)
	}

	if first.Version != 1 || second.Version != 2 {
		t.Errorf("versions should increment from 1, got %d then %d", first.Version, second.Version)
	}
}

func TestSavedSurfaceLoadsBackTheSame(t *testing.T) {
	dir := t.TempDir()
	tools := []*Tool{tool("demo", flagged("list", "--json"))}

	saved, err := Save(dir, tools, testTime)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err := Load(dir, saved.Version)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if !Compare(saved, loaded).Empty() {
		t.Error("a surface should survive the round trip through disk unchanged")
	}
	if !loaded.Taken.Equal(testTime) {
		t.Errorf("taken time should round trip, got %v", loaded.Taken)
	}
}

func TestVersionsIgnoresWhatIsNotAVersion(t *testing.T) {
	dir := t.TempDir()
	if _, err := Save(dir, []*Tool{tool("demo")}, testTime); err != nil {
		t.Fatalf("save: %v", err)
	}
	for _, name := range []string{"notes.json", "3.txt", "README.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	versions, err := Versions(dir)
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	if len(versions) != 1 || versions[0] != 1 {
		t.Errorf("only the numbered file is a version, got %v", versions)
	}
}

func TestVersionsOnAnUnwrittenDirectoryIsEmptyNotAnError(t *testing.T) {
	versions, err := Versions(filepath.Join(t.TempDir(), "never-written"))
	if err != nil {
		t.Fatalf("a missing snapshot directory is the state before the first save, not a failure: %v", err)
	}
	if len(versions) != 0 {
		t.Errorf("expected no versions, got %v", versions)
	}
}

func TestLiveSurfaceLabelsItselfLive(t *testing.T) {
	d := Compare(snap(3, tool("demo")), &Snapshot{Tools: []*Tool{tool("demo")}})
	if d.From != "v3 (2026-08-12)" || d.To != "live" {
		t.Errorf("header should name both sides, got %q -> %q", d.From, d.To)
	}
}

// A file copied out of the data directory keeps the version it was written
// with, so labeling by that integer printed `v1 -> v1` for a diff that had
// real findings in it.
func TestASurfaceNamedByPathLabelsItselfByPath(t *testing.T) {
	dir := t.TempDir()
	if _, err := Save(dir, []*Tool{tool("demo")}, testTime); err != nil {
		t.Fatalf("save: %v", err)
	}
	copied := filepath.Join(dir, "baseline-copy.json")
	original, err := os.ReadFile(filepath.Join(dir, "1.json"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := os.WriteFile(copied, original, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	byPath, err := LoadFile(copied)
	if err != nil {
		t.Fatalf("load file: %v", err)
	}
	byVersion, err := Load(dir, 1)
	if err != nil {
		t.Fatalf("load version: %v", err)
	}

	if byPath.Label() != copied {
		t.Errorf("a surface read by path should label itself by that path, got %q", byPath.Label())
	}
	if byVersion.Label() == byPath.Label() {
		t.Error("two sides of a diff must not print the same label")
	}
}

func TestWriteDiffListsEachChange(t *testing.T) {
	var b strings.Builder
	before := snap(1, tool("demo", node("prune")), tool("gone", node("alpha")))
	after := snap(2, tool("demo", node("show")))
	if err := WriteDiff(&b, Compare(before, after)); err != nil {
		t.Fatalf("write: %v", err)
	}

	out := b.String()
	for _, want := range []string{"demo prune", "demo show", "gone"} {
		if !strings.Contains(out, want) {
			t.Errorf("diff output should name %q, got:\n%s", want, out)
		}
	}
}

func TestALoadedNameKeepsItsTextAndLosesEveryTerminalControl(t *testing.T) {
	name := "a\x1b]52;c;cHduZWQ=\x07b\x1b]0;title\x1b\\c\x1b[2Jd\u009be\r\x7f\x1b\nf\tg\x9bé"

	if got, want := withoutControls(name), "abcdefg\ufffdé"; got != want {
		t.Errorf("withoutControls(%q) = %q, want %q", name, got, want)
	}
}

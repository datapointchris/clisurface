package clisurface

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Snapshot is one reading of a set of command surfaces, kept so a later reading
// can be subtracted from it.
//
// Where the snapshots live is the caller's to decide: every function here takes
// the directory rather than resolving one, so a consumer's data directory never
// becomes this package's business.
//
// Version is a plain incrementing integer rather than a hash or a timestamp,
// because it is what a person types when asking for the difference between two
// readings. Taken carries the timestamp the version number deliberately does
// not.
type Snapshot struct {
	Version int       `json:"version"`
	Taken   time.Time `json:"taken"`
	Tools   []*Tool   `json:"tools"`

	// source is the path a surface was read from, when it was named by path
	// rather than by version. A file copied out of the data directory keeps the
	// version integer it was written with, so labeling it by that integer
	// prints `v1 -> v1` for a diff with real findings in it.
	source string
}

// Label is how a snapshot names itself in a diff header.
func (s *Snapshot) Label() string {
	switch {
	case s.source != "":
		return s.source
	case s.Version == 0:
		return "live"
	default:
		return fmt.Sprintf("v%d (%s)", s.Version, s.Taken.Format(time.DateOnly))
	}
}

// Save writes the surfaces as the next version and returns what it wrote.
//
// The timestamp is passed in rather than read from the clock, so a caller can
// write a snapshot with a time it controls and a test does not have to freeze
// anything.
//
// A version file appears whole or not at all. Save writes the snapshot to a
// temp file of its own in dir, then hard-links it to N.json. A link never
// replaces an existing file, so two writers that both chose N cannot overwrite
// each other: the one that loses takes the next number. An interrupted write
// leaves at most a temp file, which [Versions] does not list.
func Save(dir string, tools []*Tool, taken time.Time) (*Snapshot, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create snapshot directory: %w", err)
	}
	versions, err := Versions(dir)
	if err != nil {
		return nil, err
	}
	next := 1
	if len(versions) > 0 {
		next = versions[len(versions)-1] + 1
	}

	for {
		snap := &Snapshot{Version: next, Taken: taken, Tools: tools}
		claimed, err := claimVersion(dir, snap)
		if err != nil {
			return nil, err
		}
		if claimed {
			return snap, nil
		}
		next++
	}
}

// claimVersion publishes snap as its version's file, and reports false when
// another writer already holds that version.
func claimVersion(dir string, snap *Snapshot) (bool, error) {
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return false, fmt.Errorf("marshal snapshot: %w", err)
	}
	// The temp name starts with a dot and has no .json suffix, so a reader
	// listing versions never sees a half-written one.
	temp, err := os.CreateTemp(dir, ".snapshot-*.tmp")
	if err != nil {
		return false, fmt.Errorf("write snapshot: %w", err)
	}
	// The temp goes whether or not the link succeeds. A leftover one is hidden
	// from Versions, so failing to remove it costs disk and nothing else.
	defer func() { _ = os.Remove(temp.Name()) }()
	_, err = temp.Write(append(data, '\n'))
	if err == nil {
		// CreateTemp opens at 0600. A snapshot is read by whoever reads the
		// directory, so it takes the mode an ordinary file would.
		err = temp.Chmod(0o644)
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, fmt.Errorf("write snapshot: %w", err)
	}
	if err := os.Link(temp.Name(), snapshotPath(dir, snap.Version)); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("write snapshot: %w", err)
	}
	return true, nil
}

// Load reads one saved version, which labels itself by that version.
func Load(dir string, version int) (*Snapshot, error) {
	snap, err := read(snapshotPath(dir, version))
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// LoadFile reads a snapshot from an explicit path, which is how a surface kept
// outside the data directory — in a repo, in CI — is compared.
func LoadFile(path string) (*Snapshot, error) {
	snap, err := read(path)
	if err != nil {
		return nil, err
	}
	snap.source = path
	return snap, nil
}

func read(path string) (*Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read snapshot: %w", err)
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("parse snapshot %s: %w", path, err)
	}
	return &snap, nil
}

// Versions lists the saved versions in ascending order.
func Versions(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read snapshot directory: %w", err)
	}
	var out []int
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil {
			continue // a file that is not a version is not this package's business
		}
		out = append(out, n)
	}
	sort.Ints(out)
	return out, nil
}

func snapshotPath(dir string, version int) string {
	return filepath.Join(dir, strconv.Itoa(version)+".json")
}

// Entry is one addressable thing in a surface: a command, or a flag on one.
type Entry struct {
	Tool    string `json:"tool"`
	Command string `json:"command,omitempty"`
	Flag    string `json:"flag,omitempty"`
}

func (e Entry) String() string {
	s := e.Tool
	if e.Command != "" {
		s += " " + e.Command
	}
	if e.Flag != "" {
		s += " " + e.Flag
	}
	return s
}

// Diff is what changed between two surfaces.
//
// Tools present on only one side are reported as whole tools rather than as
// every command they carry. A tool that was not installed when a snapshot was
// taken would otherwise contribute its entire tree as a change, burying the
// single renamed flag the diff exists to surface.
//
// Unread lists each command that either side names but did not read, by
// [Node].Unread. What the other side holds at or below one is in neither
// Removed nor Added, because nothing says whether it changed.
type Diff struct {
	From         string   `json:"from"`
	To           string   `json:"to"`
	ToolsRemoved []string `json:"tools_removed,omitempty"`
	ToolsAdded   []string `json:"tools_added,omitempty"`
	Removed      []Entry  `json:"removed,omitempty"`
	Added        []Entry  `json:"added,omitempty"`
	Unread       []Entry  `json:"unread,omitempty"`
}

// Empty reports whether the two surfaces are known to be the same, so a diff
// with an unread command is not empty.
func (d *Diff) Empty() bool {
	return len(d.ToolsRemoved) == 0 && len(d.ToolsAdded) == 0 &&
		len(d.Removed) == 0 && len(d.Added) == 0 && len(d.Unread) == 0
}

// Compare subtracts one surface from another.
func Compare(from, to *Snapshot) *Diff {
	d := &Diff{From: from.Label(), To: to.Label()}

	fromTools := byBinary(from.Tools)
	toTools := byBinary(to.Tools)

	for name := range fromTools {
		if _, ok := toTools[name]; !ok {
			d.ToolsRemoved = append(d.ToolsRemoved, name)
		}
	}
	for name := range toTools {
		if _, ok := fromTools[name]; !ok {
			d.ToolsAdded = append(d.ToolsAdded, name)
		}
	}
	sort.Strings(d.ToolsRemoved)
	sort.Strings(d.ToolsAdded)

	shared := make([]string, 0, len(fromTools))
	for name := range fromTools {
		if _, ok := toTools[name]; ok {
			shared = append(shared, name)
		}
	}
	sort.Strings(shared)

	for _, name := range shared {
		before := entries(fromTools[name])
		after := entries(toTools[name])
		unread := unreadCommands(fromTools[name])
		unreadAfter := unreadCommands(toTools[name])
		d.Removed = append(d.Removed, missing(before, after, unreadAfter)...)
		d.Added = append(d.Added, missing(after, before, unread)...)
		maps.Copy(unread, unreadAfter)
		d.Unread = append(d.Unread, sorted(unread)...)
	}
	return d
}

func byBinary(tools []*Tool) map[string]*Tool {
	out := make(map[string]*Tool, len(tools))
	for _, t := range tools {
		if t != nil {
			out[t.Binary] = t
		}
	}
	return out
}

// entries flattens a tool into every command it presents and every flag on each,
// keyed so the two sides can be subtracted.
func entries(t *Tool) map[Entry]bool {
	out := map[Entry]bool{}
	if t == nil || t.Root == nil {
		return out
	}
	record := func(path []string, flags []string) {
		cmd := strings.Join(path, " ")
		if cmd != "" {
			out[Entry{Tool: t.Binary, Command: cmd}] = true
		}
		for _, f := range flags {
			out[Entry{Tool: t.Binary, Command: cmd, Flag: f}] = true
		}
	}
	record(nil, t.Root.Flags)
	t.Walk(func(n *Node) { record(n.Path, n.Flags) })
	return out
}

// unreadCommands is each command that a tool names but whose own reading gave no
// answer or was never asked for.
func unreadCommands(t *Tool) map[Entry]bool {
	out := map[Entry]bool{}
	t.Walk(func(n *Node) {
		if n.Unread {
			out[Entry{Tool: t.Binary, Command: strings.Join(n.Path, " ")}] = true
		}
	})
	return out
}

// missing is each entry of from that in lacks. unread is the commands in did not
// read, and an entry at or below one of them is unknown there rather than
// missing.
func missing(from, in, unread map[Entry]bool) []Entry {
	out := map[Entry]bool{}
	for e := range from {
		if !in[e] && !atOrBelow(e, unread) {
			out[e] = true
		}
	}
	return sorted(out)
}

// atOrBelow reports whether e is one of commands, a flag on one, or anything
// below one.
func atOrBelow(e Entry, commands map[Entry]bool) bool {
	for c := range commands {
		if e.Tool == c.Tool && strings.HasPrefix(e.Command+" ", c.Command+" ") {
			return true
		}
	}
	return false
}

func sorted(entries map[Entry]bool) []Entry {
	return slices.SortedFunc(maps.Keys(entries), func(a, b Entry) int {
		return strings.Compare(a.String(), b.String())
	})
}

// WriteDiff renders a diff for a human.
//
// A snapshot file can come from someone else, so escape sequences and control
// characters in its names are left out of what is written. The Diff keeps them.
func WriteDiff(w io.Writer, d *Diff) error {
	if _, err := fmt.Fprintf(w, "%s -> %s\n", withoutControls(d.From), withoutControls(d.To)); err != nil {
		return err
	}
	if d.Empty() {
		_, err := fmt.Fprintln(w, "\nno change")
		return err
	}
	sections := []struct {
		title string
		lines []string
	}{
		{"tools gone", d.ToolsRemoved},
		{"tools new", d.ToolsAdded},
		{"removed", strung(d.Removed)},
		{"added", strung(d.Added)},
		{"not read, so not compared", strung(d.Unread)},
	}
	for _, s := range sections {
		if len(s.lines) == 0 {
			continue
		}
		if _, err := fmt.Fprintf(w, "\n%s  %d\n", s.title, len(s.lines)); err != nil {
			return err
		}
		for _, line := range s.lines {
			if _, err := fmt.Fprintf(w, "  %s\n", withoutControls(line)); err != nil {
				return err
			}
		}
	}
	return nil
}

// withoutControls is s with nothing left in it that a terminal acts on: no
// escape sequence, and no C0 or C1 control. A newline goes too, because s fills
// one line of a diff and a second line would read as another entry.
func withoutControls(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, stripANSI(s))
}

func strung(entries []Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.String())
	}
	return out
}

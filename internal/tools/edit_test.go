// edit and multi_edit tool tests (ARCHITECTURE §5.3/§5.4 / §9 matrix rows
// 1, 4, 7, 8).

package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// editAckJSON mirrors editAck for decoding a success text block (the ack
// JSON): the Warning payload contains characters JSON escapes, so raw-text
// substring matching cannot assert it.
type editAckJSON struct {
	Matches int    `json:"matches"`
	Warning string `json:"warning"`
}

func TestEditBasicAndRepeat(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "edit.txt")
	writeDisk(t, path, "alpha\nbeta\n", 0o644)

	wantOK(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "beta", "new_string": "gamma",
	})
	if got := diskFile(t, path); got != "alpha\ngamma\n" {
		t.Errorf("disk = %q, want %q", got, "alpha\ngamma\n")
	}
	if residue := tempResidue(t, dir); len(residue) != 0 {
		t.Errorf("temp residue after edit: %v", residue)
	}

	// A second edit right away: no read is ever required.
	wantOK(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "gamma", "new_string": "delta",
	})
	if got := diskFile(t, path); got != "alpha\ndelta\n" {
		t.Errorf("disk after second edit = %q", got)
	}
}

// TestEditNotExistDistinctFromNoMatch: §9 matrix row 4 — a missing file and
// a present file without the anchor are two different errors.
func TestEditNotExistDistinctFromNoMatch(t *testing.T) {
	cs, _, dir := startTestServer(t)
	missing := filepath.Join(dir, "missing.txt")
	present := filepath.Join(dir, "present.txt")
	writeDisk(t, present, "content\n", 0o644)

	missingMsg := wantErr(t, cs, "edit", map[string]any{
		"file_path": missing, "old_string": "x", "new_string": "y",
	}, "file does not exist: "+missing)
	nomatchMsg := wantErr(t, cs, "edit", map[string]any{
		"file_path": present, "old_string": "absent-anchor", "new_string": "y",
	}, "old_string not found")

	if missingMsg == nomatchMsg {
		t.Errorf("ENotExist and ENoMatch render identically: %q", missingMsg)
	}
	if !strings.Contains(missingMsg, "file does not exist") {
		t.Errorf("ENotExist message %q lacks its catalog text", missingMsg)
	}
	if !strings.Contains(nomatchMsg, present) {
		t.Errorf("ENoMatch message %q lacks the path context", nomatchMsg)
	}
}

// TestEditWithoutRead: edit needs no prior read — not of this file ever,
// and not after the file changed on disk out of band. The edit always runs
// against the file's current bytes.
func TestEditWithoutRead(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "unread.txt")
	writeDisk(t, path, "data\n", 0o644)

	wantOK(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "data", "new_string": "x",
	})
	if got := diskFile(t, path); got != "x\n" {
		t.Errorf("disk = %q, want %q", got, "x\n")
	}
}

func TestEditAfterOutOfBandChange(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "changed.txt")
	writeDisk(t, path, "short\n", 0o644)

	readTool(t, cs, path, nil)

	// The file changes after the read (different size, and an explicit
	// mtime bump so coarse-grained clocks cannot mask it). The edit still
	// applies, against the new content.
	writeDisk(t, path, "much longer now\n", 0o644)
	if err := os.Chtimes(path, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}

	wantOK(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "longer", "new_string": "shorter",
	})
	if got := diskFile(t, path); got != "much shorter now\n" {
		t.Errorf("disk = %q, want %q", got, "much shorter now\n")
	}
}

// TestEditMidFlightChange: the pre-write stat guard (§5.3) — a change
// landing between the handler's own read and its write is rejected with
// EFileChanged, not silently overwritten (a lost update). The apply callback runs exactly in that window, so
// driving editFlow directly lets the test change the file mid-flight.
func TestEditMidFlightChange(t *testing.T) {
	_, s, dir := startTestServer(t)
	path := filepath.Join(dir, "midflight.txt")
	writeDisk(t, path, "v1\n", 0o644)

	err := s.editFlow(path, func(content []byte) ([]byte, error) {
		// Concurrent external writer lands mid-edit.
		writeDisk(t, path, "external rewrite\n", 0o644)
		return append(content, 'X'), nil
	})
	if err == nil || !strings.Contains(err.Error(), "file changed while being edited") {
		t.Fatalf("editFlow err = %v, want EFileChanged", err)
	}
	if got := diskFile(t, path); got != "external rewrite\n" {
		t.Errorf("disk = %q, want the external writer's content", got)
	}
}

func TestEditAmbiguous(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "dup.txt")
	writeDisk(t, path, "dup\ndup\ndup\n", 0o644)
	readTool(t, cs, path, nil)

	// §9 matrix row 1: match count plus first line numbers.
	wantErr(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "dup", "new_string": "x",
	}, "matches 3 times", "line(s) 1, 2, 3")
	if got := diskFile(t, path); got != "dup\ndup\ndup\n" {
		t.Errorf("disk changed on ambiguous edit: %q", got)
	}
}

func TestEditNoMatchByteExact(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "indent.txt")
	writeDisk(t, path, "\tindented\n", 0o644) // tab indent
	readTool(t, cs, path, nil)

	// §5.3: no trim, no whitespace normalization — a visually identical
	// anchor using spaces instead of the tab does not match.
	wantErr(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "    indented", "new_string": "x",
	}, "old_string not found", path)
}

func TestEditReplaceAll(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "many.txt")
	writeDisk(t, path, "v\nv\nv\n", 0o644)
	readTool(t, cs, path, nil)

	wantOK(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "v", "new_string": "w", "replace_all": true,
	})
	if got := diskFile(t, path); got != "w\nw\nw\n" {
		t.Errorf("disk = %q, want %q", got, "w\nw\nw\n")
	}
}

func TestEditNoopAndEmptyOld(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "noop.txt")
	writeDisk(t, path, "same\n", 0o644)
	readTool(t, cs, path, nil)

	wantErr(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "same", "new_string": "same",
	}, "old_string is identical to new_string")

	wantErr(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "", "new_string": "x",
	}, "old_string is empty")
}

// --- multi_edit ------------------------------------------------------------

func TestMultiEditSequentialAnchors(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "multi.txt")
	writeDisk(t, path, "a\nb\n", 0o644)
	readTool(t, cs, path, nil)

	// The second edit anchors on text only the first edit produced (§5.4).
	wantOK(t, cs, "multi_edit", map[string]any{
		"file_path": path,
		"edits": []map[string]any{
			{"old_string": "a", "new_string": "A"},
			{"old_string": "A\nb", "new_string": "X"},
		},
	})
	if got := diskFile(t, path); got != "X\n" {
		t.Errorf("disk = %q, want %q", got, "X\n")
	}
}

func TestMultiEditFailureIsAtomic(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "atomic.txt")
	writeDisk(t, path, "keep\n", 0o644)
	readTool(t, cs, path, nil)

	// §9 matrix row 7: edit #2 fails → nothing lands, content unchanged.
	wantErr(t, cs, "multi_edit", map[string]any{
		"file_path": path,
		"edits": []map[string]any{
			{"old_string": "keep", "new_string": "KEEP"},
			{"old_string": "no-such-anchor", "new_string": "x"},
		},
	}, "edit #2 failed", "old_string not found")

	if got := diskFile(t, path); got != "keep\n" {
		t.Errorf("disk = %q, want %q (no partial application)", got, "keep\n")
	}
	if residue := tempResidue(t, dir); len(residue) != 0 {
		t.Errorf("temp residue after failed multi_edit: %v", residue)
	}
}

func TestMultiEditUnreadAndEmpty(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "mu.txt")
	writeDisk(t, path, "x\n", 0o644)

	// No prior read needed.
	wantOK(t, cs, "multi_edit", map[string]any{
		"file_path": path,
		"edits":     []map[string]any{{"old_string": "x", "new_string": "y"}},
	})
	if got := diskFile(t, path); got != "y\n" {
		t.Errorf("disk = %q, want %q", got, "y\n")
	}

	wantErr(t, cs, "multi_edit", map[string]any{
		"file_path": path, "edits": []map[string]any{},
	}, "at least one edit")
}

// --- concurrency -----------------------------------------------------------

// TestConcurrentEditsSameFile: two concurrent edits on one file are
// serialized by the per-path session lock (§7): both succeed (each handler
// reads the current bytes under the lock) and both replacements land. Run under -race.
func TestConcurrentEditsSameFile(t *testing.T) {
	cs, _, dir := startTestServer(t)
	path := filepath.Join(dir, "race.txt")
	writeDisk(t, path, "l1\nl2\nl3\nl4\n", 0o644)
	readTool(t, cs, path, nil)

	anchors := []struct{ old, new string }{
		{"l1", "E1"},
		{"l3", "E3"},
	}
	var wg sync.WaitGroup
	errs := make([]string, len(anchors))
	for i, a := range anchors {
		wg.Add(1)
		go func(i int, old, new string) {
			defer wg.Done()
			text, isErr := callTool(t, cs, "edit", map[string]any{
				"file_path": path, "old_string": old, "new_string": new,
			})
			if isErr {
				errs[i] = text
			}
		}(i, a.old, a.new)
	}
	wg.Wait()

	for i, msg := range errs {
		if msg != "" {
			t.Errorf("concurrent edit %d failed: %s", i, msg)
		}
	}
	final := diskFile(t, path)
	for _, want := range []string{"E1", "E3"} {
		if !strings.Contains(final, want) {
			t.Errorf("final content %q missing %q (lost update)", final, want)
		}
	}
	if residue := tempResidue(t, dir); len(residue) != 0 {
		t.Errorf("temp residue after concurrent edits: %v", residue)
	}
}

// TestEditNewStringWarning (§5.7): a corrupted new_string is flagged in the
// success ack while the replacement lands byte-exact; a control character
// riding in old_string (scan scope is new_string only) is never reported.
func TestEditNewStringWarning(t *testing.T) {
	cs, _, dir := startTestServer(t)

	// Corrupted insertion: "corrupted " is 10 runes, so U+0008 sits at
	// line 1 col 11 of new_string.
	path := filepath.Join(dir, "edit-warn.txt")
	writeDisk(t, path, "x\n", 0o644)
	readTool(t, cs, path, nil)
	text := wantOK(t, cs, "edit", map[string]any{
		"file_path": path, "old_string": "x", "new_string": "corrupted \x08eta",
	})
	var ack editAckJSON
	if err := json.Unmarshal([]byte(text), &ack); err != nil {
		t.Fatalf("edit result is not editAck JSON: %v (%s)", err, text)
	}
	if !strings.HasPrefix(ack.Warning, "content warning: new_string contains") {
		t.Errorf("Warning = %q, want prefix %q", ack.Warning, "content warning: new_string contains")
	}
	if !strings.Contains(ack.Warning, "U+0008 (BACKSPACE) at line 1 col 11") {
		t.Errorf("Warning %q missing the U+0008 position", ack.Warning)
	}
	if got, want := diskFile(t, path), "corrupted \x08eta\n"; got != want {
		t.Errorf("disk = %q, want %q (edit semantics unchanged)", got, want)
	}

	// old_string scope: the file's tab is matched by an old_string that
	// contains it; the clean new_string means no warning may appear.
	tab := filepath.Join(dir, "edit-oldstr-tab.txt")
	writeDisk(t, tab, "a\tb\n", 0o644)
	readTool(t, cs, tab, nil)
	text = wantOK(t, cs, "edit", map[string]any{
		"file_path": tab, "old_string": "a\tb", "new_string": "ab",
	})
	if strings.Contains(text, "warning") {
		t.Errorf("old_string control character reported a warning: %s", text)
	}
	if got := diskFile(t, tab); got != "ab\n" {
		t.Errorf("disk = %q, want %q", got, "ab\n")
	}
}

// TestMultiEditWarningAttribution (§5.7): each edit's new_string is scanned
// and attributed by 1-based edit index; clean edits contribute nothing and
// corrupted ones join into the single ack warning with "; ".
func TestMultiEditWarningAttribution(t *testing.T) {
	cs, _, dir := startTestServer(t)

	t.Run("only second corrupted", func(t *testing.T) {
		path := filepath.Join(dir, "multi-warn-2.txt")
		writeDisk(t, path, "a\nb\n", 0o644)
		readTool(t, cs, path, nil)
		text := wantOK(t, cs, "multi_edit", map[string]any{
			"file_path": path,
			"edits": []map[string]any{
				{"old_string": "a", "new_string": "A"},
				{"old_string": "A\nb", "new_string": "X\x08Y"},
			},
		})
		var ack editAckJSON
		if err := json.Unmarshal([]byte(text), &ack); err != nil {
			t.Fatalf("multi_edit result is not editAck JSON: %v (%s)", err, text)
		}
		if ack.Matches != 2 {
			t.Errorf("Matches = %d, want 2", ack.Matches)
		}
		if !strings.Contains(ack.Warning, "content warning: edit #2 new_string contains") {
			t.Errorf("Warning %q missing the edit #2 attribution", ack.Warning)
		}
		if strings.Contains(ack.Warning, "edit #1") {
			t.Errorf("Warning %q mentions the clean edit #1", ack.Warning)
		}
		if !strings.Contains(ack.Warning, "U+0008 (BACKSPACE) at line 1 col 2") {
			t.Errorf("Warning %q missing the U+0008 position", ack.Warning)
		}
		if got, want := diskFile(t, path), "X\x08Y\n"; got != want {
			t.Errorf("disk = %q, want %q (fully applied)", got, want)
		}
	})

	t.Run("both corrupted joined", func(t *testing.T) {
		path := filepath.Join(dir, "multi-warn-both.txt")
		writeDisk(t, path, "a\nb\n", 0o644)
		readTool(t, cs, path, nil)
		text := wantOK(t, cs, "multi_edit", map[string]any{
			"file_path": path,
			"edits": []map[string]any{
				{"old_string": "a", "new_string": "\x08one"},
				{"old_string": "b", "new_string": "\x0btwo"},
			},
		})
		var ack editAckJSON
		if err := json.Unmarshal([]byte(text), &ack); err != nil {
			t.Fatalf("multi_edit result is not editAck JSON: %v (%s)", err, text)
		}
		if ack.Matches != 2 {
			t.Errorf("Matches = %d, want 2", ack.Matches)
		}
		first := strings.Index(ack.Warning, "content warning: edit #1 new_string contains")
		second := strings.Index(ack.Warning, "content warning: edit #2 new_string contains")
		if first < 0 || second < 0 {
			t.Fatalf("Warning %q missing an edit attribution", ack.Warning)
		}
		if first > second {
			t.Errorf("Warning %q attributes edit #2 before edit #1", ack.Warning)
		}
		// The two sentences are joined by "; " (the first ends with "…escapes"
		// and the second begins right after "; ").
		if got := ack.Warning[first:second]; !strings.HasSuffix(got, "corrected escapes; ") {
			t.Errorf("Warning parts joined by %q, want a trailing %q", "; ", "; ")
		}
		if got, want := diskFile(t, path), "\x08one\n\x0btwo\n"; got != want {
			t.Errorf("disk = %q, want %q (fully applied)", got, want)
		}
	})
}

package inspect

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A tail must be exact for a log that fits in the bounded window.
func TestTailLogReturnsTheLastLinesOfASmallFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "small.log")
	body := "one\ntwo\nthree\nfour\nfive\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := TailLog(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "earlier lines omitted") {
		t.Fatalf("a truncated tail must say so: %q", got)
	}
	if !strings.Contains(got, "four\nfive") || strings.Contains(got, "one") {
		t.Fatalf("tail = %q, want only the last two lines", got)
	}

	// n larger than the file returns the whole content, unchanged.
	all, err := TailLog(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if all != body {
		t.Fatalf("TailLog(all) = %q, want %q", all, body)
	}
}

// A file larger than the read window must still return exactly the last N
// lines — this is the behaviour that was previously implemented by reading the
// whole file.
func TestTailLogReadsTheEndOfALargeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.log")
	const total = 400000 // ~16 MiB, comfortably above the 8 MiB window
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 64*1024)
	for i := 0; i < total; i++ {
		if _, err := fmt.Fprintf(w, "line-%06d %s\n", i, strings.Repeat("x", 24)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() <= followTailBytes {
		t.Fatalf("the fixture must exceed the window (size=%v err=%v)", fi, err)
	}

	got, err := TailLog(path, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "earlier lines omitted") {
		t.Fatalf("a large log's tail must carry the omitted marker: %q", got)
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	// First line is the marker.
	kept := lines[1:]
	if len(kept) != 5 {
		t.Fatalf("got %d lines after the marker: %q", len(kept), got)
	}
	for i, line := range kept {
		want := fmt.Sprintf("line-%06d ", total-5+i)
		if !strings.HasPrefix(line, want) {
			t.Fatalf("line %d = %q, want prefix %q", i, line, want)
		}
	}
}

// The bound is the point of the helper: memory use must not scale with the log
// size. A 96 MiB sparse file with a tail is read through an 8 MiB window, so the
// allocation for one call stays far below the file size.
func TestTailLogAllocationDoesNotScaleWithFileSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "huge.log")
	const size = 96 << 20
	tail := []byte("last-1\nlast-2\nlast-3\n")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(tail, size-int64(len(tail))); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := TailLog(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)

	if !strings.Contains(got, "last-2") || !strings.Contains(got, "last-3") {
		t.Fatalf("tail = %q", got)
	}
	// Reading the whole file would allocate at least `size` bytes (plus the
	// string copy). The bounded reader allocates a small multiple of the 8 MiB
	// window; 48 MiB separates the two cleanly without being timing-sensitive.
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 48<<20 {
		t.Fatalf("TailLog allocated %d bytes for a %d-byte file; the read is not bounded", alloc, size)
	}
}

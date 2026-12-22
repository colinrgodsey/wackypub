package cmd

import (
	"io"
	"strings"
	"testing"
)

// TestPrintChunkStream_ByteExactAcrossMidWordSplits pins the contiguous-print
// contract on the garbled-streamed-output fix: a long streamed answer split
// across transport chunks at arbitrary (often mid-word) boundaries must be
// delivered byte-exact, with no separator newline inserted between chunks and
// exactly one trailing newline.
func TestPrintChunkStream_ByteExactAcrossMidWordSplits(t *testing.T) {
	// A known long answer: several sentences, no trailing newline.
	want := "The quick brown fox jumps over the lazy dog. " +
		"The five boxing wizards jump quickly. " +
		"Pack my box with five dozen liquor jugs. " +
		"Wow, the quick brown fox jumped over the fence, " +
		"and thereby won a marvellous prize for the cat! " +
		"Meanwhile the duplicitous giraffe quietly observed " +
		"every tumbling acrobat from behind the curtain."

	chunks := splitArbitrary(want, []int{7, 3, 13, 1, 9, 24, 2, 17, 5, 11, 6, 19, 4, 22, 8})
	stream := func(yield func(string, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
	}

	var sb strings.Builder
	if err := printChunkStream(&sb, stream); err != nil {
		t.Fatalf("printChunkStream: %v", err)
	}
	if got := sb.String(); got != want+"\n" {
		t.Fatalf("streamed output not byte-exact\ngot  %q\nwant %q", got, want+"\n")
	}
}

// TestPrintChunkStream_PreservesInternalNewlines: when the model itself emits
// newlines inside a chunk, they are preserved verbatim; the helper only adds
// the single trailing newline.
func TestPrintChunkStream_PreservesInternalNewlines(t *testing.T) {
	want := "line one\nline two\nline three"
	chunks := []string{"line o", "ne\nline ", "two\nline three"}
	stream := func(yield func(string, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
	}
	var sb strings.Builder
	if err := printChunkStream(&sb, stream); err != nil {
		t.Fatalf("printChunkStream: %v", err)
	}
	if got := sb.String(); got != want+"\n" {
		t.Fatalf("output = %q, want %q", got, want+"\n")
	}
}

// TestPrintChunkStream_SurfacesError: a stream error ends the write with the
// error and no trailing newline after the error point.
func TestPrintChunkStream_SurfacesError(t *testing.T) {
	stream := func(yield func(string, error) bool) {
		if !yield("some text", nil) {
			return
		}
		yield("", io.ErrUnexpectedEOF)
	}
	var sb strings.Builder
	if err := printChunkStream(&sb, stream); err != io.ErrUnexpectedEOF {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
	}
	if got := sb.String(); got != "some text" {
		t.Fatalf("output = %q, want %q", got, "some text")
	}
}

// splitArbitrary partitions s into chunks of the given lengths. Empty lengths
// are skipped so the caller can express irregular boundaries.
func splitArbitrary(s string, lengths []int) []string {
	var out []string
	pos := 0
	for _, n := range lengths {
		if n <= 0 {
			continue
		}
		if pos >= len(s) {
			break
		}
		end := pos + n
		if end > len(s) {
			end = len(s)
		}
		out = append(out, s[pos:end])
		pos = end
	}
	if pos < len(s) {
		out = append(out, s[pos:])
	}
	return out
}

// TestPrintChunkStreamNoTrailing_LeavesNewlineToCaller pins the REPL variant:
// chunks stay contiguous and byte-exact with NO trailing newline, so the REPL's
// own fmt.Println() owns the line break between turns.
func TestPrintChunkStreamNoTrailing_LeavesNewlineToCaller(t *testing.T) {
	want := "The quick brown fox jumps over the lazy dog. " +
		"The five boxing wizards jump quickly. " +
		"Pack my box with five dozen liquor jugs."
	chunks := []string{"The quick bro", "wn fox jumps over the l", "azy dog. The five box", "ing wizards jump quickly. Pack my box with five dozen liquor jugs."}
	stream := func(yield func(string, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
	}
	var sb strings.Builder
	if err := printChunkStreamNoTrailing(&sb, stream); err != nil {
		t.Fatalf("printChunkStreamNoTrailing: %v", err)
	}
	if got := sb.String(); got != want {
		t.Fatalf("output = %q, want %q (no trailing newline)", got, want)
	}
}

// TestPrintChunkStream_PreservesPartSeparator pins the boundary-logic contract
// for tool-using turns: the part separator "\n\n" arrives from the source
// (wackyacp emits it at the start of the text run after a tool call) and the
// CLI must pass it through byte-exactly - standalone separator chunk included -
// without inserting or stripping any newlines of its own.
func TestPrintChunkStream_PreservesPartSeparator(t *testing.T) {
	want := "I will check the logs.\n\nDone, 3 errors found."
	// The source sends the separator as its own chunk, between the two parts.
	chunks := []string{"I will check the ", "logs.", "\n\n", "Done, 3 errors ", "found."}
	stream := func(yield func(string, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
	}
	var sb strings.Builder
	if err := printChunkStream(&sb, stream); err != nil {
		t.Fatalf("printChunkStream: %v", err)
	}
	if got := sb.String(); got != want+"\n" {
		t.Fatalf("output = %q, want %q", got, want+"\n")
	}
}

// TestPrintChunkStreamNoTrailing_PreservesPartSeparator: the REPL variant keeps
// the same separator semantics with no trailing newline.
func TestPrintChunkStreamNoTrailing_PreservesPartSeparator(t *testing.T) {
	want := "I will check the logs.\n\nDone, 3 errors found."
	chunks := []string{"I will check ", "the logs.", "\n\n", "Done, ", "3 errors found."}
	stream := func(yield func(string, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
	}
	var sb strings.Builder
	if err := printChunkStreamNoTrailing(&sb, stream); err != nil {
		t.Fatalf("printChunkStreamNoTrailing: %v", err)
	}
	if got := sb.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

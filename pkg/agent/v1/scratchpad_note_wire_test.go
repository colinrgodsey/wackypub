package agentv1

import (
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestSearchScratchpadResponseNoteOnTheWire(t *testing.T) {
	in := &SearchScratchpadResponse{EntryId: "abcd", Query: "q", TotalMatches: 0, Note: "0 matches; 3 ignoring case"}
	b, err := proto.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out := &SearchScratchpadResponse{}
	if err := proto.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
	if out.GetNote() != in.Note {
		t.Fatalf("note did not survive the wire: %q", out.GetNote())
	}
}

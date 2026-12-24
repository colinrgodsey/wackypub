package agent

import (
	"bytes"
	"image"
	"image/gif"
	"image/png"
	"strings"
	"testing"
)

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testGIFBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// testBMPBytes is a minimal BMP: the BM signature, header bytes full of zeroes, and pixel data.
func testBMPBytes() []byte {
	bmp := []byte("BM")
	bmp = append(bmp, make([]byte, 54)...)
	return append(bmp, 0xFF, 0x00, 0x00, 0x00)
}

// testPDFBytes is a real PDF layout that starts with a long run of plain text (header plus a
// comment) and only later carries a binary stream, so the binary bytes sit past the media header.
func testPDFBytes() []byte {
	pdf := []byte("%PDF-1.4\n% ")
	pdf = append(pdf, bytes.Repeat([]byte("plain text comment "), 30)...)
	pdf = append(pdf, []byte("\n1 0 obj << /Length 4 >> stream\n")...)
	pdf = append(pdf, 0x00, 0x01, 0x02, 0x03)
	pdf = append(pdf, []byte("\nendstream\nendobj\ntrailer <<>>\n%%EOF\n")...)
	return pdf
}

// The six texts from the review must stay text through create, read, search and get_scratchpad.
func TestSignatureLookalikeTextsStayText(t *testing.T) {
	texts := []string{
		"BMW is a car brand",
		"BM: notes for today",
		"MZ is short for something",
		"ID3 tags explained",
		"%PDF is the header of a PDF",
		"GIF89a is a header",
	}
	for _, text := range texts {
		dir := t.TempDir()
		entry, err := CreateScratchpad(dir, text, "test")
		if err != nil {
			t.Fatalf("create %q: %v", text, err)
		}
		if entry.IsBinary {
			t.Fatalf("%q stored as a binary entry: %+v", text, entry)
		}
		out, err := GetScratchpad(dir, entry.ID, nil, nil)
		if err != nil || out != text {
			t.Fatalf("read %q = %q, %v", text, out, err)
		}
		res, err := SearchScratchpad(dir, entry.ID, text, nil, false, 0)
		if err != nil || len(res.Matches) == 0 {
			t.Fatalf("search %q = %+v, %v", text, res, err)
		}
		// get_scratchpad's binary decision, over the complete entry.
		filePath, _, namedBinary, err := findScratchpadFile(dir, entry.ID)
		if err != nil {
			t.Fatal(err)
		}
		isBin, _, _, err := sniffScratchpadEntry(filePath, namedBinary)
		if err != nil || isBin {
			t.Fatalf("get_scratchpad sniff says binary for %q (isBin=%v, err=%v)", text, isBin, err)
		}
	}
}

// Real JPEG, PNG, GIF, BMP and PDF files must still be binary, and a real PDF that starts with
// plain text must still be caught.
func TestRealFormatsStillBinary(t *testing.T) {
	cases := []struct {
		name     string
		data     []byte
		wantMime string
	}{
		{"jpeg", testJPEGBytes(t), "image/jpeg"},
		{"png", testPNGBytes(t), "image/png"},
		{"gif", testGIFBytes(t), "image/gif"},
		{"bmp", testBMPBytes(), ""},
		{"pdf", testPDFBytes(), "application/pdf"},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		entry, err := CreateScratchpad(dir, string(tc.data), "test")
		if err != nil {
			t.Fatalf("%s create: %v", tc.name, err)
		}
		if !entry.IsBinary {
			t.Fatalf("%s stored as text: %+v", tc.name, entry)
		}
		if tc.wantMime != "" && entry.MIMEType != tc.wantMime {
			t.Fatalf("%s mime = %q, want %q", tc.name, entry.MIMEType, tc.wantMime)
		}
		if _, err := GetScratchpad(dir, entry.ID, nil, nil); err == nil ||
			!strings.Contains(err.Error(), "cannot be read as text") {
			t.Fatalf("%s text read = %v", tc.name, err)
		}
		filePath, _, namedBinary, err := findScratchpadFile(dir, entry.ID)
		if err != nil {
			t.Fatal(err)
		}
		isBin, _, _, err := sniffScratchpadEntry(filePath, namedBinary)
		if err != nil || !isBin {
			t.Fatalf("%s sniff not binary (isBin=%v, err=%v)", tc.name, isBin, err)
		}
	}
}

// A PDF whose binary stream sits past the 262-byte media header must still be caught: the sniff
// has to look at the complete entry, not just the header.
func TestPDFBinaryPastHeaderStillCaught(t *testing.T) {
	pdf := testPDFBytes()
	if len(pdf) < 300 {
		t.Fatalf("test PDF too short: %d", len(pdf))
	}
	dir := t.TempDir()
	entry, err := CreateScratchpad(dir, string(pdf), "test")
	if err != nil {
		t.Fatal(err)
	}
	if !entry.IsBinary || entry.MIMEType != "application/pdf" {
		t.Fatalf("pdf entry = %+v", entry)
	}
	filePath, _, namedBinary, err := findScratchpadFile(dir, entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	isBin, mime, _, err := sniffScratchpadEntry(filePath, namedBinary)
	if err != nil || !isBin || mime != "application/pdf" {
		t.Fatalf("pdf sniff = %v %q, %v", isBin, mime, err)
	}
}

package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/colinrgodsey/wackypub/pkg/slug"
	"github.com/h2non/filetype"
	"github.com/pmezard/go-difflib/difflib"
)

func validToken(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if !ok {
			return false
		}
	}
	return true
}

const (
	ScratchpadDirName         = "scratchpad"
	MaxScratchpadEntries      = 300
	MaxExpandedArgBytes       = 500000
	ScratchpadOutputThreshold = 4000
	MediaDetectionHeaderBytes = 262
	BinaryCheckPrefixBytes    = 24
)

type ScratchpadEntry struct {
	ID        string   `json:"id"`
	Size      int      `json:"size"`
	Lines     int      `json:"lines"`
	CreatedBy string   `json:"created_by"`
	Text      string   `json:"text,omitempty"`
	IsBinary  bool     `json:"is_binary,omitempty"`
	MIMEType  string   `json:"mime_type,omitempty"`
	Warning   string   `json:"warning,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
}

type ScratchpadItem struct {
	ID        string `json:"id"`
	Size      int    `json:"size"`
	Lines     int    `json:"lines"`
	CreatedBy string `json:"created_by"`
	IsBinary  bool   `json:"is_binary,omitempty"`
	MIMEType  string `json:"mime_type,omitempty"`
}

// ReadMediaHeader reads up to MediaDetectionHeaderBytes from filePath.
// Closes file properly and verifies errors from both read and close without swallowing.
func ReadMediaHeader(filePath string) ([]byte, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open media file: %w", err)
	}
	header := make([]byte, MediaDetectionHeaderBytes)
	n, readErr := f.Read(header)
	closeErr := f.Close()
	if readErr != nil && readErr != io.EOF {
		return nil, fmt.Errorf("failed to read media header: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("failed to close media file: %w", closeErr)
	}
	return header[:n], nil
}

// IsBinaryContent checks the first min(BinaryCheckPrefixBytes, len(data)) bytes for any byte <= 8 (NUL, etc.) according to D48.
func IsBinaryContent(data []byte) bool {
	checkLen := len(data)
	if checkLen > BinaryCheckPrefixBytes {
		checkLen = BinaryCheckPrefixBytes
	}
	for i := 0; i < checkLen; i++ {
		if data[i] <= 8 {
			return true
		}
	}
	return false
}

// DetectMediaType returns whether data is binary and its MIME type using a 2-stage heuristic per D48.
func DetectMediaType(data []byte) (bool, string) {
	if IsBinaryContent(data) {
		kind, err := filetype.Match(data)
		if err == nil && kind != filetype.Unknown {
			return true, kind.MIME.Value
		}
		return true, "application/octet-stream"
	}
	return false, "text/plain"
}

// DetectBinaryData reports whether data is binary by its bytes, and the MIME type to use.
// It extends the D48 heuristic with a filetype signature check so a known binary format is
// caught even when its first bytes contain no control characters. Text returns text/plain.
func DetectBinaryData(data []byte) (bool, string) {
	// Binary is decided by the bytes themselves: a control byte anywhere in the payload, or
	// invalid UTF-8. Valid UTF-8 without control bytes is text, whatever it starts with - an
	// ordinary note that begins with "BM", "MZ", "ID3", "%PDF" or "GIF89a" is still a note.
	isBinary := !utf8.Valid(data)
	if !isBinary {
		for i := 0; i < len(data); i++ {
			if data[i] <= 8 {
				isBinary = true
				break
			}
		}
	}
	if !isBinary {
		return false, "text/plain"
	}
	// Once the bytes say binary, the signature only names the type.
	if kind, err := filetype.Match(data); err == nil && kind != filetype.Unknown {
		return true, kind.MIME.Value
	}
	return true, "application/octet-stream"
}

// sniffScratchpadEntry reports whether a scratchpad entry's complete content is binary, the MIME
// type to use, and the entry size in bytes. A .dat entry is binary by name; a .txt entry is
// sniffed over its complete content so binary bytes appearing after a text prefix are still
// caught before any text is returned.
func sniffScratchpadEntry(filePath string, namedBinary bool) (bool, string, int64, error) {
	// Decide on the complete content only, exactly as CreateScratchpad and readScratchpadRaw do.
	// A header-only check saves nothing here - text entries are read in full anyway - and it is
	// actively wrong: a multi-byte character cut by the 262-byte header edge makes valid UTF-8
	// text look like invalid UTF-8 and reports an ordinary note as binary.
	data, err := os.ReadFile(filePath)
	if err != nil {
		return false, "", 0, err
	}
	isBinary, mimeType := DetectBinaryData(data)
	var size int64
	if info, err := os.Stat(filePath); err == nil {
		size = info.Size()
	}
	return namedBinary || isBinary, mimeType, size, nil
}

// binaryReadError describes why a scratchpad entry cannot be returned as text. Images are
// named so callers can route them through the normal image path; other binary data reports
// its type and size. The raw bytes are only available through the read-data path.
func binaryReadError(id string, mimeType string, size int) error {
	if strings.HasPrefix(mimeType, "image/") {
		return fmt.Errorf("scratchpad entry %q is image data (%s, %d bytes) and cannot be read as text; use read-data or get_scratchpad's image path", id, mimeType, size)
	}
	return fmt.Errorf("scratchpad entry %q is binary data (%s, %d bytes) and cannot be read as text; use read-data to fetch the raw bytes", id, mimeType, size)
}

// CountLines counts the number of lines in text according to D39.
// Matches TailFile's convention: splits on \n, drops trailing empty segment if text ends in \n.
func CountLines(text string) int {
	if text == "" {
		return 0
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return len(lines)
}

func generateRandomID() string {
	// New IDs are 8-char pronounceable slugs (pkg/slug). The function name is retained
	// for minimal diff; it now delegates to the shared scheme.
	return slug.New()
}

// scratchpadIDRegex accepts BOTH the legacy 4-char [0-9a-z] token (D81) and the new
// 8-char lowercase pronounceable slug (pkg/slug). Old IDs stay valid - nothing parses
// the format, so no migration is needed.
var scratchpadIDRegex = regexp.MustCompile(`^(?:[0-9a-z]{4}|[a-z]{8})$`)

// validateScratchpadID validates that id conforms to the legacy 4-character [0-9a-z]
// token shape (D81) or the 8-character lowercase slug shape.
func validateScratchpadID(id string) error {
	if !scratchpadIDRegex.MatchString(id) {
		return fmt.Errorf("invalid scratchpad entry ID %q: must be exactly 4 lowercase alphanumeric characters ([0-9a-z]) or an 8-character slug ([a-z])", id)
	}
	return nil
}

// listScratchpadMatches resolves all entry files matching id in <agentDir>/scratchpad/ per D81.
func listScratchpadMatches(agentDir string, id string) ([]string, error) {
	if err := validateScratchpadID(id); err != nil {
		return nil, err
	}
	spDir := filepath.Join(agentDir, ScratchpadDirName)
	pattern := filepath.Join(spDir, id+"-*")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return nil, fmt.Errorf("scratchpad entry %q not found", id)
	}
	return matches, nil
}

func findScratchpadFile(agentDir string, id string) (string, string, bool, error) {
	matches, err := listScratchpadMatches(agentDir, id)
	if err != nil {
		return "", "", false, err
	}
	for _, m := range matches {
		base := filepath.Base(m)
		if strings.HasSuffix(base, ".txt") {
			return m, base, false, nil
		}
		if strings.HasSuffix(base, ".dat") {
			return m, base, true, nil
		}
	}
	return "", "", false, fmt.Errorf("scratchpad entry %q not found", id)
}

func parseFilenameParts(baseName string) (id string, lines int, createdBy string, isBinary bool) {
	isBinary = strings.HasSuffix(baseName, ".dat")
	baseNoExt := strings.TrimSuffix(strings.TrimSuffix(baseName, ".txt"), ".dat")
	parts := strings.SplitN(baseNoExt, "-", 3)
	if len(parts) == 3 {
		id = parts[0]
		n, err := strconv.Atoi(parts[1])
		if err == nil {
			lines = n
		}
		createdBy = parts[2]
		return id, lines, createdBy, isBinary
	}
	if len(parts) == 2 {
		id = parts[0]
		createdBy = parts[1]
		return id, 0, createdBy, isBinary
	}
	return baseNoExt, 0, "", isBinary
}

func EvictOldestScratchpad(spDir string, maxCap int) {
	entries, err := os.ReadDir(spDir)
	if err != nil || len(entries) <= maxCap {
		return
	}

	type fileInfo struct {
		name    string
		modTime time.Time
	}
	var files []fileInfo
	for _, entry := range entries {
		if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".txt") && !strings.HasSuffix(entry.Name(), ".dat")) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, fileInfo{
			name:    entry.Name(),
			modTime: info.ModTime(),
		})
	}

	if len(files) <= maxCap {
		return
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})

	toRemove := len(files) - maxCap
	for i := 0; i < toRemove; i++ {
		_ = os.Remove(filepath.Join(spDir, files[i].name))
	}
}

// createScratchpadRaw stores text verbatim in <agentDir>/scratchpad/<id>-<lines>-<createdBy>.txt
// without macro expansion per D80. Used internally for machine-captured output (stdout, stderr).
func createScratchpadRaw(agentDir string, text string, createdBy string) (*ScratchpadEntry, error) {
	if createdBy == "" {
		createdBy = "run_command"
	}
	if !validToken(createdBy) {
		return nil, fmt.Errorf("invalid created_by token %q", createdBy)
	}

	spDir := filepath.Join(agentDir, ScratchpadDirName)
	if err := os.MkdirAll(spDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create scratchpad directory: %w", err)
	}

	lineCount := CountLines(text)
	var id string
	var filePath string
	var file *os.File

	for i := 0; i < 100; i++ {
		candidateID := generateRandomID()
		// Check if any entry (.txt or .dat) already exists with this ID
		// a glob error can only mean no match, which the len() test already handles.
		if matches, _ := filepath.Glob(filepath.Join(spDir, candidateID+"-*")); len(matches) > 0 {
			continue
		}
		candidatePath := filepath.Join(spDir, fmt.Sprintf("%s-%d-%s.txt", candidateID, lineCount, createdBy))
		f, err := os.OpenFile(candidatePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err == nil {
			id = candidateID
			filePath = candidatePath
			file = f
			break
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("failed to create scratchpad entry file: %w", err)
		}
	}
	if file == nil {
		return nil, fmt.Errorf("failed to generate unique scratchpad ID after retries")
	}

	if _, err := file.WriteString(text); err != nil {
		_ = file.Close()
		_ = os.Remove(filePath)
		return nil, fmt.Errorf("failed to write scratchpad content: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(filePath)
		return nil, fmt.Errorf("failed to close scratchpad file: %w", err)
	}

	EvictOldestScratchpad(spDir, MaxScratchpadEntries)

	return &ScratchpadEntry{
		ID:        id,
		Size:      len(text),
		Lines:     lineCount,
		CreatedBy: createdBy,
		Text:      text,
		IsBinary:  false,
		MIMEType:  "text/plain",
	}, nil
}

// CreateScratchpad creates a new text scratchpad entry in <agentDir>/scratchpad/<id>-<lines>-<createdBy>.txt
// according to D30/D39.
// expandMacros decides whether inline <SCRATCHPAD_DATA id="X" ... /> macros are filled in
// before storing (D28/D90). It is a required argument rather than a default so that every
// caller decides: the create_scratchpad tool joins entries and passes true; a caller that
// stores text as it was written passes false.
// Atomic and collision-safe across separate OS processes via O_CREATE|O_EXCL.
// Automatically evicts the entry with the oldest mtime when live entries exceed cap (300).
func CreateScratchpad(agentDir string, text string, createdBy string, expandMacros bool) (*ScratchpadEntry, error) {
	if createdBy == "" {
		createdBy = "create_scratchpad"
	}
	// Binary input is detected by its bytes, not by the entry extension, so a JPEG piped to
	// `agent scratchpad create` is stored as a binary entry with the right type instead of a
	// .txt file full of raw bytes. Macros are a text feature and are not expanded here.
	if isBinary, mimeType := DetectBinaryData([]byte(text)); isBinary {
		return CreateBinaryScratchpad(agentDir, []byte(text), createdBy, mimeType)
	}
	storedText := text
	var warnings []string
	if expandMacros {
		expandedText, expandWarnings, err := ExpandScratchpadMacros(agentDir, text)
		if err != nil {
			return nil, fmt.Errorf("failed to expand scratchpad macros: %w", err)
		}
		storedText, warnings = expandedText, expandWarnings
	}

	entry, err := createScratchpadRaw(agentDir, storedText, createdBy)
	if err != nil {
		return nil, err
	}
	if len(warnings) > 0 {
		entry.Warnings = warnings
		entry.Warning = strings.Join(warnings, "\n")
	}
	return entry, nil
}

// CreateBinaryScratchpad creates a new binary scratchpad entry in <agentDir>/scratchpad/<id>-0-<createdBy>.dat per D48.
func CreateBinaryScratchpad(agentDir string, data []byte, createdBy string, mimeType string) (*ScratchpadEntry, error) {
	if createdBy == "" {
		createdBy = "run_command"
	}
	if !validToken(createdBy) {
		return nil, fmt.Errorf("invalid created_by token %q", createdBy)
	}
	if mimeType == "" {
		_, mimeType = DetectMediaType(data)
	}

	spDir := filepath.Join(agentDir, ScratchpadDirName)
	if err := os.MkdirAll(spDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create scratchpad directory: %w", err)
	}

	var id string
	var filePath string
	var file *os.File

	for i := 0; i < 100; i++ {
		candidateID := generateRandomID()
		// Check if any entry (.txt or .dat) already exists with this ID
		// a glob error can only mean no match, which the len() test already handles.
		if matches, _ := filepath.Glob(filepath.Join(spDir, candidateID+"-*")); len(matches) > 0 {
			continue
		}
		candidatePath := filepath.Join(spDir, fmt.Sprintf("%s-0-%s.dat", candidateID, createdBy))
		f, err := os.OpenFile(candidatePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err == nil {
			id = candidateID
			filePath = candidatePath
			file = f
			break
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("failed to create binary scratchpad entry file: %w", err)
		}
	}
	if file == nil {
		return nil, fmt.Errorf("failed to generate unique scratchpad ID after retries")
	}

	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(filePath)
		return nil, fmt.Errorf("failed to write binary scratchpad content: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(filePath)
		return nil, fmt.Errorf("failed to close binary scratchpad file: %w", err)
	}

	EvictOldestScratchpad(spDir, MaxScratchpadEntries)

	return &ScratchpadEntry{
		ID:        id,
		Size:      len(data),
		Lines:     0,
		CreatedBy: createdBy,
		IsBinary:  true,
		MIMEType:  mimeType,
	}, nil
}

// DeleteScratchpad removes a scratchpad entry (.txt or .dat) by ID per D48/D81.
func DeleteScratchpad(agentDir string, id string) error {
	matches, err := listScratchpadMatches(agentDir, id)
	if err != nil {
		return err
	}
	deleted := false
	for _, m := range matches {
		if strings.HasSuffix(m, ".txt") || strings.HasSuffix(m, ".dat") {
			if err := os.Remove(m); err != nil {
				return fmt.Errorf("failed to delete scratchpad entry %q: %w", id, err)
			}
			deleted = true
		}
	}
	if !deleted {
		return fmt.Errorf("scratchpad entry %q not found", id)
	}
	return nil
}

// MaxScratchpadReadSizeBytes is the fallback maximum byte size for a single scratchpad read (200KB)
// when runtime.json contextWindow is unset or <= 0.
const MaxScratchpadReadSizeBytes = 200 * 1024

// MaxScratchpadContextWindowFraction is the maximum fraction of contextWindow a single scratchpad read can consume (10%).
const MaxScratchpadContextWindowFraction = 0.10

// readScratchpadRaw retrieves raw stored text by entry ID, optionally paginated by line range,
// without enforcing LLM contextWindow output size caps (used internally for zero-token macro expansion).
func readScratchpadRaw(agentDir string, id string, skipLines *int, numLines *int) (string, error) {
	filePath, _, isBinary, err := findScratchpadFile(agentDir, id)
	if err != nil {
		return "", err
	}

	if isBinary {
		mimeType := "application/octet-stream"
		header, err := ReadMediaHeader(filePath)
		if err == nil {
			_, mimeType = DetectMediaType(header)
		}
		return "", fmt.Errorf("scratchpad entry %q is binary data (%s) and cannot be read as text", id, mimeType)
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read scratchpad entry %q: %w", id, err)
	}

	// An entry stored as .txt can still hold binary bytes (an older bug stored piped images
	// that way). Sniff the content so binary never leaves this function as text.
	if isBinary, mimeType := DetectBinaryData(data); isBinary {
		return "", binaryReadError(id, mimeType, len(data))
	}

	lines := strings.Split(string(data), "\n")
	start := 0
	if skipLines != nil && *skipLines > 0 {
		start = *skipLines
		if start > len(lines) {
			start = len(lines)
		}
	}

	end := len(lines)
	if numLines != nil && *numLines >= 0 {
		end = start + *numLines
		if end > len(lines) {
			end = len(lines)
		}
	}

	if start >= len(lines) {
		return "", nil
	}

	return strings.Join(lines[start:end], "\n"), nil
}

// GetScratchpad retrieves stored text by entry ID, optionally paginated by line range.
// Rejects binary (.dat) entries outright per D48.
// Enforces a hard output size cap per D63: refuses output exceeding 10% of runtime.json contextWindow
// (or 200KB fallback when unset), suggesting line-based pagination or search.
func GetScratchpad(agentDir string, id string, skipLines *int, numLines *int) (string, error) {
	out, err := readScratchpadRaw(agentDir, id, skipLines, numLines)
	if err != nil {
		return "", err
	}

	// an unreadable runtime.json falls through to the default budget below.
	runtimeCfg, _ := LoadRuntimeConfig(agentDir)
	if runtimeCfg != nil && runtimeCfg.ContextWindow > 0 {
		maxTokens := int(float64(runtimeCfg.ContextWindow) * MaxScratchpadContextWindowFraction)
		if maxTokens < 1 {
			maxTokens = 1
		}
		estTokens := len(out) / 4
		if estTokens > maxTokens {
			return "", fmt.Errorf("scratchpad entry %q output is %d bytes (~%d estimated tokens), which exceeds the single-read limit of %d tokens (10%% of %d contextWindow) - use skip_lines and num_lines or search_scratchpad for pagination", id, len(out), estTokens, maxTokens, runtimeCfg.ContextWindow)
		}
	} else {
		if len(out) > MaxScratchpadReadSizeBytes {
			return "", fmt.Errorf("scratchpad entry %q output is %d bytes, which exceeds the %d byte read limit - use skip_lines and num_lines or search_scratchpad for pagination", id, len(out), MaxScratchpadReadSizeBytes)
		}
	}

	return out, nil
}

// MaxScratchpadDataReadBytes caps a single GetScratchpadData response (D125).
// Entries above the cap are refused rather than streamed: the protocol stays
// unary, and the cap keeps one response under the gRPC message ceiling.
// Operators may raise it for deployments that store larger files.
var MaxScratchpadDataReadBytes = 25 * 1024 * 1024

// ScratchpadEntryTooLargeError reports that an entry exceeds the GetScratchpadData
// size cap (D125).
type ScratchpadEntryTooLargeError struct {
	ID   string
	Size int64
	Cap  int64
}

func (e *ScratchpadEntryTooLargeError) Error() string {
	return fmt.Sprintf("scratchpad entry %q is %d bytes, over the GetScratchpadData cap of %d bytes", e.ID, e.Size, e.Cap)
}

// GetScratchpadData returns the full raw bytes of a scratchpad entry, binary or text,
// with the same mime derivation as ListScratchpads. Entries above
// MaxScratchpadDataReadBytes are refused with ScratchpadEntryTooLargeError; a missing
// or invalid entry ID is reported with ScratchpadEntryNotFoundError so the caller can
// map it to NotFound (D125).
func GetScratchpadData(agentDir, agentID, id string) ([]byte, string, error) {
	path, _, isBinary, err := findScratchpadFile(agentDir, id)
	if err != nil {
		if verr := validateScratchpadID(id); verr != nil {
			return nil, "", &ScratchpadEntryNotFoundError{AgentID: agentID, ID: id, Reason: verr.Error()}
		}
		return nil, "", &ScratchpadEntryNotFoundError{AgentID: agentID, ID: id}
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", fmt.Errorf("failed to stat scratchpad entry: %w", err)
	}
	if info.Size() > int64(MaxScratchpadDataReadBytes) {
		return nil, "", &ScratchpadEntryTooLargeError{ID: id, Size: info.Size(), Cap: int64(MaxScratchpadDataReadBytes)}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("failed to read scratchpad entry: %w", err)
	}
	mimeType := "text/plain"
	if isBinary {
		// Name the type from the complete entry: a PDF that starts with a long text comment has
		// no binary bytes or signature in its first 262 bytes, so a header-only sniff cannot
		// tell it apart from text.
		if isBinData, detected := DetectBinaryData(data); isBinData {
			mimeType = detected
		} else {
			mimeType = "application/octet-stream"
		}
	} else if isBinaryContent, detected := DetectBinaryData(data); isBinaryContent {
		// The entry was stored as .txt but holds binary bytes; read-data is the binary path,
		// so report the detected type instead of claiming text/plain.
		mimeType = detected
	}
	return data, mimeType, nil
}

// ListScratchpads returns metadata items for all live entries in <agentDir>/scratchpad/ ordered by mtime ascending.
func ListScratchpads(agentDir string) ([]ScratchpadItem, int, int, error) {
	spDir := filepath.Join(agentDir, ScratchpadDirName)
	entries, err := os.ReadDir(spDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []ScratchpadItem{}, 0, MaxScratchpadEntries, nil
		}
		return nil, 0, MaxScratchpadEntries, fmt.Errorf("failed to read scratchpad directory: %w", err)
	}

	type itemWithTime struct {
		item    ScratchpadItem
		modTime time.Time
	}

	var list []itemWithTime
	for _, entry := range entries {
		if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".txt") && !strings.HasSuffix(entry.Name(), ".dat")) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}

		baseName := entry.Name()
		id, lineCount, createdBy, isBinary := parseFilenameParts(baseName)

		mimeType := "text/plain"
		if isBinary {
			if _, detected, _, err := sniffScratchpadEntry(filepath.Join(spDir, baseName), true); err == nil {
				mimeType = detected
			} else {
				mimeType = "application/octet-stream"
			}
		}

		list = append(list, itemWithTime{
			item: ScratchpadItem{
				ID:        id,
				Size:      int(info.Size()),
				Lines:     lineCount,
				CreatedBy: createdBy,
				IsBinary:  isBinary,
				MIMEType:  mimeType,
			},
			modTime: info.ModTime(),
		})
	}

	sort.Slice(list, func(i, j int) bool {
		return list[i].modTime.Before(list[j].modTime)
	})

	items := make([]ScratchpadItem, len(list))
	for i, l := range list {
		items[i] = l.item
	}

	return items, len(items), MaxScratchpadEntries, nil
}

var (
	scratchpadMacroRegex = regexp.MustCompile(`(?:<<SCRATCHPAD_DATA\s+([^>]+?)\s*/>>|<SCRATCHPAD_DATA\s+([^>]+?)\s*/>)`)
	macroIDRegex         = regexp.MustCompile(`id=\\?"([^"\\]+)\\?"`)
	macroSkipLinesRegex  = regexp.MustCompile(`skip_lines=\\?"(\d+)\\?"`)
	macroNumLinesRegex   = regexp.MustCompile(`num_lines=\\?"(\d+)\\?"`)
	macroJsonEscapeRegex = regexp.MustCompile(`json_escape=\\?"?(true|1|false|0)\\?"?`)
)

// ExpandScratchpadMacros replaces any inline <SCRATCHPAD_DATA id="X" skip_lines="N" num_lines="M" json_escape="true" /> macros
// in text with the corresponding scratchpad text content according to D18/D28/D30/D37/D90.
// Non-escaped macros whose IDs do not exist pass through literally and emit warnings.
// Additionally, a doubled-token form <<...>> is recognized and emitted as
// a single <...> tag (one pair stripped) for readability.
func ExpandScratchpadMacros(agentDir string, text string) (string, []string, error) {
	if !strings.Contains(text, "<SCRATCHPAD_DATA") {
		return text, nil, nil
	}

	var firstErr error
	var warnings []string
	expanded := scratchpadMacroRegex.ReplaceAllStringFunc(text, func(match string) string {
		if firstErr != nil {
			return match
		}

		if strings.HasPrefix(match, "<<") && strings.HasSuffix(match, ">>") {
			return match[1 : len(match)-1]
		}

		idMatch := macroIDRegex.FindStringSubmatch(match)
		if len(idMatch) < 2 {
			firstErr = fmt.Errorf("invalid <SCRATCHPAD_DATA /> macro syntax: missing id attribute")
			return match
		}
		id := idMatch[1]

		var skipLines *int
		if skipMatch := macroSkipLinesRegex.FindStringSubmatch(match); len(skipMatch) >= 2 {
			// a malformed slice hint reads as unset (0), which is the safe default.
			val, _ := strconv.Atoi(skipMatch[1])
			skipLines = &val
		}

		var numLines *int
		if numMatch := macroNumLinesRegex.FindStringSubmatch(match); len(numMatch) >= 2 {
			// a malformed slice hint reads as unset (0), which is the safe default.
			val, _ := strconv.Atoi(numMatch[1])
			numLines = &val
		}

		jsonEscape := false
		if jsonMatch := macroJsonEscapeRegex.FindStringSubmatch(match); len(jsonMatch) >= 2 {
			val := strings.ToLower(jsonMatch[1])
			if val == "true" || val == "1" {
				jsonEscape = true
			}
		}

		_, _, isBinary, err := findScratchpadFile(agentDir, id)
		if err != nil {
			warnMsg := fmt.Sprintf("warning: scratchpad entry %q not found; macro passed through literally", id)
			found := false
			for _, w := range warnings {
				if w == warnMsg {
					found = true
					break
				}
			}
			if !found {
				warnings = append(warnings, warnMsg)
			}
			return match
		}

		if isBinary {
			firstErr = fmt.Errorf("scratchpad entry %q is binary data and cannot be expanded as text", id)
			return match
		}

		content, err := readScratchpadRaw(agentDir, id, skipLines, numLines)
		if err != nil {
			firstErr = err
			return match
		}

		if jsonEscape {
			b, err := json.Marshal(content)
			if err == nil && len(b) >= 2 {
				content = string(b[1 : len(b)-1])
			}
		}

		return content
	})

	if firstErr != nil {
		return "", nil, firstErr
	}
	return expanded, warnings, nil
}

type ScratchpadMatch struct {
	Line      int    `json:"line"`
	SkipLines int    `json:"skip_lines"`
	Text      string `json:"text"`
}

type SearchScratchpadResult struct {
	ID           string            `json:"id"`
	Query        string            `json:"query"`
	TotalMatches int               `json:"total_matches"`
	MaxResults   int               `json:"max_results"`
	Matches      []ScratchpadMatch `json:"matches"`
	Note         string            `json:"note,omitempty"`
}

// SearchScratchpad searches a specific scratchpad entry (by ID) for query according to D25/D30.
// Rejects binary (.dat) entries outright per D48.
func SearchScratchpad(agentDir string, id string, query string, caseSensitive *bool, useRegex bool, maxResults int) (*SearchScratchpadResult, error) {
	if id == "" {
		return nil, fmt.Errorf("id is required")
	}
	if query == "" {
		return nil, fmt.Errorf("query must not be empty")
	}
	if maxResults <= 0 {
		maxResults = 50
	}
	isCaseSensitive := hasUpperLetter(query)
	if caseSensitive != nil {
		isCaseSensitive = *caseSensitive
	}

	filePath, _, isBinary, err := findScratchpadFile(agentDir, id)
	if err != nil {
		return nil, err
	}

	if isBinary {
		return nil, fmt.Errorf("scratchpad entry %q is binary data and cannot be searched as text", id)
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read scratchpad entry %q: %w", id, err)
	}

	if isBinary, mimeType := DetectBinaryData(data); isBinary {
		return nil, binaryReadError(id, mimeType, len(data))
	}

	lines := strings.Split(string(data), "\n")

	var reg *regexp.Regexp
	if useRegex {
		pattern := query
		if !isCaseSensitive {
			pattern = "(?i)" + pattern
		}
		r, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid regex query %q: %w", query, err)
		}
		reg = r
	}

	var matches []ScratchpadMatch
	note := ""
	totalMatches := 0

	queryLower := ""
	if !useRegex && !isCaseSensitive {
		queryLower = strings.ToLower(query)
	}

	for i, lineText := range lines {
		matched := false
		if useRegex {
			matched = reg.MatchString(lineText)
		} else {
			if isCaseSensitive {
				matched = strings.Contains(lineText, query)
			} else {
				matched = strings.Contains(strings.ToLower(lineText), queryLower)
			}
		}

		if matched {
			totalMatches++
			if len(matches) < maxResults {
				truncatedText := truncateRunesSafe(lineText, 200)
				matches = append(matches, ScratchpadMatch{
					Line:      i + 1,
					SkipLines: i,
					Text:      truncatedText,
				})
			}
		}
	}

	if matches == nil {
		matches = []ScratchpadMatch{}
	}

	if totalMatches == 0 && isCaseSensitive {
		ci := strings.ToLower(query)

		n := 0
		if useRegex {
			ri, rerr := regexp.Compile("(?i)" + query)
			if rerr == nil {
				for _, lt := range lines {
					if ri.MatchString(lt) {
						n++
					}
				}
			}
		} else {
			for _, lt := range lines {
				if strings.Contains(strings.ToLower(lt), ci) {
					n++
				}
			}
		}

		if n > 0 {
			note = "0 matches; " + strconv.Itoa(n) + " ignoring case"
		}
	}
	return &SearchScratchpadResult{
		Note:         note,
		ID:           id,
		Query:        query,
		TotalMatches: totalMatches,
		MaxResults:   maxResults,
		Matches:      matches,
	}, nil
}

// ScratchpadDiffContextLines is the number of unchanged lines difflib keeps around each
// hunk, matching diff -u so agents can grep and patch with familiar output.
const ScratchpadDiffContextLines = 3

// ScratchpadEntryNotFoundError reports that one of the entries a caller named does not
// exist. It is typed so `wackypub agent <id> scratchpad diff` can exit 2 on a bad entry ID
// while every other failure keeps the CLI's ordinary exit 1.
type ScratchpadEntryNotFoundError struct {
	AgentID string
	ID      string
	// Reason explains an ID that can never match, such as the wrong length, instead of an
	// ID that is merely absent right now.
	Reason string
}

func (e *ScratchpadEntryNotFoundError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("scratchpad entry %q not found for agent %q: %s", e.ID, e.AgentID, e.Reason)
	}
	return fmt.Sprintf("scratchpad entry %q not found for agent %q", e.ID, e.AgentID)
}

// DiffScratchpadEntries renders a unified diff between two text entries of one agent,
// reading both in full. An empty result means the entries are byte-identical.
//
// Unlike GetScratchpad this takes the workspace and agent rather than the agent directory,
// because a diff has two entry IDs and one owner, and the A2A tool surface holds the former
// pair. Binary (.dat) entries are rejected outright the way `scratchpad read` rejects them
// (D48), and both sides obey the single-read size cap (D63).
//
// Diffing is read-only, so this function performs no authorization; callers reached through
// the SDK or CLI must gate with AuthorizeAgentTarget first, the same split as GetScratchpad.
func DiffScratchpadEntries(wsDir, agentID, beforeID, afterID string) (string, error) {
	if wsDir == "" {
		return "", fmt.Errorf("wsDir cannot be empty")
	}
	if agentID == "" {
		return "", errAgentIDRequired
	}

	return diffScratchpadEntriesInDir(filepath.Join(wsDir, agentID), agentID, beforeID, afterID)
}

// diffScratchpadEntriesInDir is the one implementation, reachable both from the workspace-shaped
// entry point above and from the agent tool, which only ever holds an agent directory.
func diffScratchpadEntriesInDir(agentDir, agentID, beforeID, afterID string) (string, error) {
	before, err := readScratchpadForDiff(agentDir, agentID, beforeID)
	if err != nil {
		return "", err
	}
	after, err := readScratchpadForDiff(agentDir, agentID, afterID)
	if err != nil {
		return "", err
	}

	// Identical entries come back as an empty string from difflib, so no short-circuit is
	// needed for the "nothing changed" case.
	return difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(before),
		B:        difflib.SplitLines(after),
		FromFile: beforeID + " (before)",
		ToFile:   afterID + " (after)",
		Context:  ScratchpadDiffContextLines,
	})
}

// readScratchpadForDiff reads one side of a diff, turning an unusable entry ID into the typed
// error so callers can tell "you named the wrong ID" from a read failure without matching on
// message text.
func readScratchpadForDiff(agentDir, agentID, id string) (string, error) {
	if err := validateScratchpadID(id); err != nil {
		return "", &ScratchpadEntryNotFoundError{AgentID: agentID, ID: id, Reason: err.Error()}
	}
	matches, err := filepath.Glob(filepath.Join(agentDir, ScratchpadDirName, id+"-*"))
	if err != nil {
		return "", fmt.Errorf("failed to look up scratchpad entry %q for agent %q: %w", id, agentID, err)
	}
	if len(matches) == 0 {
		return "", &ScratchpadEntryNotFoundError{AgentID: agentID, ID: id}
	}

	// The real read still does the work, so binary entries stay rejected (D48) and the
	// single-read size cap stays enforced (D63).
	return GetScratchpad(agentDir, id, nil, nil)
}

// hasUpperLetter reports whether a query carries an uppercase letter outside regex escapes.
func hasUpperLetter(query string) bool {
	esc := false
	for _, r := range query {
		if esc {
			esc = false
			continue
		}
		if r == 92 {
			esc = true
			continue
		}
		if r >= 65 && r <= 90 {
			return true
		}
	}
	return false
}

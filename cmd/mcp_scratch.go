package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"path/filepath"
	"strings"
	"unicode/utf8"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpScratchTextCap           = 32 << 10
	mcpScratchImageMaxDimension = 1568
	mcpScratchImageMaxBytes     = 700 * 1024
	mcpMaxRequestBodyBytes      = 16 << 20
)

type readScratchpadArgs struct {
	ID        string  `json:"id"`
	SkipLines *int    `json:"skip_lines,omitempty"`
	NumLines  *int    `json:"num_lines,omitempty"`
	Offset    int     `json:"offset,omitempty"`
	Agent     *string `json:"agent,omitempty"`
}

type searchScratchpadArgs struct {
	ID    string  `json:"id"`
	Query string  `json:"query"`
	Agent *string `json:"agent,omitempty"`
}

type createScratchpadArgs struct {
	Text        *string `json:"text,omitempty"`
	ImageBase64 *string `json:"image_base64,omitempty"`
	Agent       *string `json:"agent,omitempty"`
}

func (m *mcpMount) scratchAgentDir(scope mcpScope, valid []string, arg *string) (string, string, error) {
	agentID, err := resolveMCPAgent(scope, valid, arg)
	if err != nil {
		return "", "", err
	}
	return agentID, filepath.Join(m.sdk.WorkspaceDir, agentID), nil
}

func (m *mcpMount) readScratchpad(scope mcpScope, valid []string) func(context.Context, *mcp.CallToolRequest, readScratchpadArgs) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, args readScratchpadArgs) (*mcp.CallToolResult, any, error) {
		_, agentDir, err := m.scratchAgentDir(scope, valid, args.Agent)
		if err != nil {
			return nil, nil, err
		}
		if args.ID == "" {
			return nil, nil, fmt.Errorf("id is required")
		}
		if args.Offset < 0 {
			return nil, nil, fmt.Errorf("offset must be >= 0")
		}
		raw, err := adkAgent.ReadScratchpadRawData(agentDir, args.ID)
		if err != nil {
			return nil, nil, err
		}
		if raw.IsBinary {
			result, err := m.scratchpadBinaryResult(args.ID, raw)
			if err != nil {
				return nil, nil, err
			}
			return result, nil, nil
		}

		lines := strings.Split(string(raw.Data), "\n")
		start := 0
		if args.SkipLines != nil && *args.SkipLines > 0 {
			start = *args.SkipLines
			if start > len(lines) {
				start = len(lines)
			}
		}
		end := len(lines)
		if args.NumLines != nil && *args.NumLines >= 0 {
			end = start + *args.NumLines
			if end > len(lines) {
				end = len(lines)
			}
		}
		selected := ""
		if start < end {
			selected = strings.Join(lines[start:end], "\n")
		}
		offset := args.Offset
		if offset > len(selected) {
			offset = len(selected)
		}
		chunk := selected[offset:]
		truncated := false
		nextOffset := 0
		if len(chunk) > mcpScratchTextCap {
			cut := mcpScratchTextCap
			for cut > 0 && !utf8.ValidString(chunk[:cut]) {
				cut--
			}
			chunk = chunk[:cut]
			truncated = true
			nextOffset = offset + len(chunk)
		}
		body, err := json.Marshal(map[string]any{
			"id": args.ID, "type": raw.MIMEType, "size": raw.Size,
			"text": chunk, "offset": offset, "next_offset": nextOffset, "truncated": truncated,
		})
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(body)), nil, nil
	}
}

func (m *mcpMount) scratchpadBinaryResult(id string, raw *adkAgent.ScratchpadRawData) (*mcp.CallToolResult, error) {
	if strings.HasPrefix(raw.MIMEType, "image/") {
		scaled, mimeType, size, err := mcpScaleImage(raw.Data)
		if err != nil {
			return nil, err
		}
		meta, _ := json.Marshal(map[string]any{
			"id": id, "original_type": raw.MIMEType, "original_size": raw.Size,
			"returned_type": mimeType, "returned_size": size,
			"max_dimension": mcpScratchImageMaxDimension,
		})
		return &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.ImageContent{Data: scaled, MIMEType: mimeType},
			&mcp.TextContent{Text: string(meta)},
		}}, nil
	}
	meta, _ := json.Marshal(map[string]any{
		"id": id, "type": raw.MIMEType, "size": raw.Size, "binary": true,
	})
	return textResult(string(meta)), nil
}

func mcpScaleImage(data []byte) ([]byte, string, int, error) {
	for _, dimension := range []int{mcpScratchImageMaxDimension, 1024, 768, 512, 256} {
		normalized, mimeType, err := adkAgent.NormalizeAndResizeImage(bytes.NewReader(data), dimension)
		if err != nil {
			return nil, "", 0, err
		}
		if len(normalized) <= mcpScratchImageMaxBytes {
			return normalized, mimeType, len(normalized), nil
		}
		img, _, err := image.Decode(bytes.NewReader(normalized))
		if err != nil {
			return nil, "", 0, err
		}
		for _, quality := range []int{60, 40, 25} {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
				return nil, "", 0, err
			}
			if buf.Len() <= mcpScratchImageMaxBytes {
				return buf.Bytes(), "image/jpeg", buf.Len(), nil
			}
		}
	}
	return nil, "", 0, fmt.Errorf("image exceeds %d bytes after scaling", mcpScratchImageMaxBytes)
}

func (m *mcpMount) searchScratchpad(scope mcpScope, valid []string) func(context.Context, *mcp.CallToolRequest, searchScratchpadArgs) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, args searchScratchpadArgs) (*mcp.CallToolResult, any, error) {
		_, agentDir, err := m.scratchAgentDir(scope, valid, args.Agent)
		if err != nil {
			return nil, nil, err
		}
		if args.ID == "" || args.Query == "" {
			return nil, nil, fmt.Errorf("id and query are required")
		}
		res, err := adkAgent.SearchScratchpad(agentDir, args.ID, args.Query, nil, false, 20)
		if err != nil {
			return nil, nil, err
		}
		matches := res.Matches
		truncated := res.TotalMatches > len(matches)
		body, err := json.Marshal(map[string]any{
			"id": res.ID, "query": res.Query, "total_matches": res.TotalMatches,
			"returned": len(matches), "truncated": truncated, "note": res.Note, "matches": matches,
		})
		if err != nil {
			return nil, nil, err
		}
		for len(body) > mcpScratchTextCap && len(matches) > 0 {
			matches = matches[:len(matches)-1]
			truncated = true
			body, err = json.Marshal(map[string]any{
				"id": res.ID, "query": res.Query, "total_matches": res.TotalMatches,
				"returned": len(matches), "truncated": truncated, "note": res.Note, "matches": matches,
			})
			if err != nil {
				return nil, nil, err
			}
		}
		return textResult(string(body)), nil, nil
	}
}

func (m *mcpMount) createScratchpad(scope mcpScope, valid []string) func(context.Context, *mcp.CallToolRequest, createScratchpadArgs) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, args createScratchpadArgs) (*mcp.CallToolResult, any, error) {
		_, agentDir, err := m.scratchAgentDir(scope, valid, args.Agent)
		if err != nil {
			return nil, nil, err
		}
		if (args.Text == nil) == (args.ImageBase64 == nil) {
			return nil, nil, fmt.Errorf("exactly one of text or image_base64 is required")
		}
		var entry *adkAgent.ScratchpadEntry
		if args.Text != nil {
			entry, err = adkAgent.CreateScratchpadExact(agentDir, *args.Text, "mcp")
		} else {
			data, decodeErr := base64.StdEncoding.DecodeString(*args.ImageBase64)
			if decodeErr != nil {
				return nil, nil, fmt.Errorf("image_base64 is not valid base64: %w", decodeErr)
			}
			if len(data) > adkAgent.MaxMediaPayloadBytes {
				return nil, nil, fmt.Errorf("image exceeds the %d byte media cap", adkAgent.MaxMediaPayloadBytes)
			}
			if _, _, decodeErr = image.Decode(bytes.NewReader(data)); decodeErr != nil {
				return nil, nil, fmt.Errorf("image_base64 is not a supported image: %w", decodeErr)
			}
			entry, err = adkAgent.CreateBinaryScratchpad(agentDir, data, "mcp", http.DetectContentType(data))
		}
		if err != nil {
			return nil, nil, err
		}
		body, err := json.Marshal(map[string]any{
			"id": entry.ID, "type": entry.MIMEType, "size": entry.Size,
		})
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(body)), nil, nil
	}
}

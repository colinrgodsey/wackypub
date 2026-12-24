package cmd

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
)

type mcpScratchEnvelope struct {
	Result struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MIMEType string `json:"mimeType"`
			Data     string `json:"data"`
		} `json:"content"`
		IsError bool `json:"isError"`
	} `json:"result"`
}

func mcpScratchCall(t *testing.T, client *http.Client, base, tool string, args map[string]any) mcpScratchEnvelope {
	t.Helper()
	status, body := callTool(t, client, base, "_all_", "mcp-secret", tool, args, 1)
	if status != 200 {
		t.Fatalf("%s status %d body %s", tool, status, body)
	}
	var env mcpScratchEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("%s unmarshal: %v body %s", tool, err, body)
	}
	return env
}

func mcpScratchText(t *testing.T, env mcpScratchEnvelope) string {
	t.Helper()
	if env.Result.IsError || len(env.Result.Content) != 1 || env.Result.Content[0].Type != "text" {
		t.Fatalf("expected one text result, got %+v", env.Result)
	}
	return env.Result.Content[0].Text
}

func mcpCreateText(t *testing.T, client *http.Client, base, text string) map[string]any {
	t.Helper()
	env := mcpScratchCall(t, client, base, "create_scratchpad", map[string]any{"agent": "dranbo", "text": text})
	var out map[string]any
	if err := json.Unmarshal([]byte(mcpScratchText(t, env)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mcpCreateImage(t *testing.T, client *http.Client, base string, data []byte) map[string]any {
	t.Helper()
	env := mcpScratchCall(t, client, base, "create_scratchpad", map[string]any{
		"agent": "dranbo", "image_base64": base64.StdEncoding.EncodeToString(data),
	})
	var out map[string]any
	if err := json.Unmarshal([]byte(mcpScratchText(t, env)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMCPScratchpadTextExactAndPaging(t *testing.T) {
	_, srv, logBuf, ws := mcpToolsServer(t, nil)
	client := srv.Client()
	macroText := "before <SCRATCHPAD_DATA id=\"nope\" /> after"
	created := mcpCreateText(t, client, srv.URL, macroText)
	id := created["id"].(string)
	raw, err := adkAgent.ReadScratchpadRawData(filepath.Join(ws, "dranbo"), id)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw.Data) != macroText {
		t.Fatalf("macro text was expanded: %q", raw.Data)
	}
	if strings.Contains(logBuf.String(), "before <SCRATCHPAD_DATA") {
		t.Fatal("scratchpad content appeared in the server log")
	}

	long := strings.Repeat("x", 100000)
	created = mcpCreateText(t, client, srv.URL, long)
	id = created["id"].(string)
	env := mcpScratchCall(t, client, srv.URL, "read_scratchpad", map[string]any{"agent": "dranbo", "id": id})
	var first map[string]any
	if err := json.Unmarshal([]byte(mcpScratchText(t, env)), &first); err != nil {
		t.Fatal(err)
	}
	if first["truncated"] != true || int(first["next_offset"].(float64)) != mcpScratchTextCap {
		t.Fatalf("first page did not make progress: %+v", first)
	}
	if len(first["text"].(string)) != mcpScratchTextCap {
		t.Fatalf("first page length = %d", len(first["text"].(string)))
	}
	env = mcpScratchCall(t, client, srv.URL, "read_scratchpad", map[string]any{
		"agent": "dranbo", "id": id, "offset": int(first["next_offset"].(float64)),
	})
	var second map[string]any
	if err := json.Unmarshal([]byte(mcpScratchText(t, env)), &second); err != nil {
		t.Fatal(err)
	}
	if second["offset"].(float64) != float64(mcpScratchTextCap) {
		t.Fatalf("second page offset = %+v", second["offset"])
	}

	created = mcpCreateText(t, client, srv.URL, "a\nb\nc\n")
	id = created["id"].(string)
	skip, num := 1, 1
	env = mcpScratchCall(t, client, srv.URL, "read_scratchpad", map[string]any{
		"agent": "dranbo", "id": id, "skip_lines": skip, "num_lines": num,
	})
	var paged map[string]any
	if err := json.Unmarshal([]byte(mcpScratchText(t, env)), &paged); err != nil {
		t.Fatal(err)
	}
	if paged["text"] != "b" {
		t.Fatalf("line paging returned %q", paged["text"])
	}
}

func TestMCPScratchpadSearchCapped(t *testing.T) {
	_, srv, _, _ := mcpToolsServer(t, nil)
	client := srv.Client()
	var b strings.Builder
	for i := 0; i < 30; i++ {
		b.WriteString("needle line\n")
	}
	created := mcpCreateText(t, client, srv.URL, b.String())
	id := created["id"].(string)
	env := mcpScratchCall(t, client, srv.URL, "search_scratchpad", map[string]any{"agent": "dranbo", "id": id, "query": "needle"})
	var out map[string]any
	if err := json.Unmarshal([]byte(mcpScratchText(t, env)), &out); err != nil {
		t.Fatal(err)
	}
	if out["total_matches"].(float64) != 30 || out["returned"].(float64) != 20 || out["truncated"] != true {
		t.Fatalf("search cap not reported: %+v", out)
	}
}

func TestMCPScratchpadImages(t *testing.T) {
	_, srv, _, ws := mcpToolsServer(t, nil)
	client := srv.Client()
	img := image.NewRGBA(image.Rect(0, 0, 2000, 1000))
	for y := 0; y < 1000; y++ {
		for x := 0; x < 2000; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	created := mcpCreateImage(t, client, srv.URL, buf.Bytes())
	id := created["id"].(string)
	if created["type"] != "image/png" {
		t.Fatalf("created type = %v", created["type"])
	}

	env := mcpScratchCall(t, client, srv.URL, "read_scratchpad", map[string]any{"agent": "dranbo", "id": id})
	if len(env.Result.Content) != 2 || env.Result.Content[0].Type != "image" {
		t.Fatalf("expected image plus metadata, got %+v", env.Result.Content)
	}
	if env.Result.Content[0].MIMEType != "image/jpeg" {
		t.Fatalf("image mime = %q", env.Result.Content[0].MIMEType)
	}
	decoded, err := base64.StdEncoding.DecodeString(env.Result.Content[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) > mcpScratchImageMaxBytes {
		t.Fatalf("encoded image too large: %d", len(decoded))
	}
	scaled, _, err := image.Decode(bytes.NewReader(decoded))
	if err != nil {
		t.Fatal(err)
	}
	if max(scaled.Bounds().Dx(), scaled.Bounds().Dy()) > mcpScratchImageMaxDimension {
		t.Fatalf("image not scaled: %v", scaled.Bounds())
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(env.Result.Content[1].Text), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["original_type"] != "image/png" || meta["original_size"].(float64) != float64(buf.Len()) {
		t.Fatalf("original metadata wrong: %+v", meta)
	}

	agentDir := filepath.Join(ws, "dranbo")
	other, err := adkAgent.CreateBinaryScratchpad(agentDir, []byte{0, 1, 2, 3}, "test", "application/octet-stream")
	if err != nil {
		t.Fatal(err)
	}
	env = mcpScratchCall(t, client, srv.URL, "read_scratchpad", map[string]any{"agent": "dranbo", "id": other.ID})
	var otherMeta map[string]any
	if err := json.Unmarshal([]byte(mcpScratchText(t, env)), &otherMeta); err != nil {
		t.Fatal(err)
	}
	if otherMeta["type"] != "application/octet-stream" || otherMeta["size"].(float64) != 4 {
		t.Fatalf("binary metadata wrong: %+v", otherMeta)
	}
}

func TestMCPScratchpadCreateValidation(t *testing.T) {
	_, srv, _, _ := mcpToolsServer(t, nil)
	client := srv.Client()
	status, body := callTool(t, client, srv.URL, "_all_", "mcp-secret", "create_scratchpad", map[string]any{
		"agent": "dranbo", "image_base64": base64.StdEncoding.EncodeToString([]byte("not an image")),
	}, 1)
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	if !strings.Contains(string(body), "not a supported image") {
		t.Fatalf("invalid image accepted: %s", body)
	}

	status, body = callTool(t, client, srv.URL, "_all_", "mcp-secret", "create_scratchpad", map[string]any{
		"agent": "dranbo", "text": "x", "image_base64": "eA==",
	}, 1)
	if status != 200 || !strings.Contains(string(body), "exactly one") {
		t.Fatalf("both inputs accepted: %s", body)
	}

	status, body = callTool(t, client, srv.URL, "_all_", "mcp-secret", "create_scratchpad", map[string]any{
		"agent": "dranbo",
	}, 1)
	if status != 200 || !strings.Contains(string(body), "exactly one") {
		t.Fatalf("missing input accepted: %s", body)
	}

	tooBig := make([]byte, adkAgent.MaxMediaPayloadBytes+1)
	status, body = callTool(t, client, srv.URL, "_all_", "mcp-secret", "create_scratchpad", map[string]any{
		"agent": "dranbo", "image_base64": base64.StdEncoding.EncodeToString(tooBig),
	}, 1)
	if status != 200 || !strings.Contains(string(body), "media cap") {
		t.Fatalf("oversize image accepted: status %d body %s", status, body)
	}

	if mcpMaxRequestBodyBytes < int64(base64.StdEncoding.EncodedLen(adkAgent.MaxMediaPayloadBytes))+1024 {
		t.Fatalf("HTTP body limit cannot fit a 10 MB image")
	}
}

package agent

import (
	"encoding/base64"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/genai"
)

func turnsWithText(text string) []*genai.Content {
	return []*genai.Content{{Role: "user", Parts: []*genai.Part{{Text: text}}}}
}

// oldEstimate is the formula EstimateTokens used before PR 2.
func oldEstimate(text string) int {
	return (len(text) + 3) / 4
}

func TestEstimateTokensNormalProseUnchanged(t *testing.T) {
	prose := strings.Repeat("The quick brown fox jumps over the lazy dog. Pack my box with five dozen liquor jugs. ", 40)
	got := EstimateTokens(turnsWithText(prose), false)
	want := oldEstimate(prose)
	if got != want {
		t.Fatalf("prose tokens = %d, want %d (old formula)", got, want)
	}
}

func TestEstimateTokensNormalCodeUnchanged(t *testing.T) {
	code := "func main() {\n\tfmt.Println(\"hello, world\")\n\tfor i := 0; i < 10; i++ {\n\t\tprintln(i)\n\t}\n}\n"
	code = strings.Repeat(code, 20)
	got := EstimateTokens(turnsWithText(code), false)
	want := oldEstimate(code)
	if got != want {
		t.Fatalf("code tokens = %d, want %d (old formula)", got, want)
	}
}

func TestEstimateTokensInvalidUTF8AboutOnePerChar(t *testing.T) {
	// Raw non-UTF-8 junk the way a binary tool result used to arrive as text.
	junk := make([]byte, 4000)
	for i := range junk {
		junk[i] = byte(0x80 + (i % 0x70))
	}
	got := EstimateTokens(turnsWithText(string(junk)), false)
	want := len(junk)
	if got < want*9/10 || got > want*11/10 {
		t.Fatalf("junk tokens = %d, want about %d (one per char)", got, want)
	}
}

func TestEstimateTokensLongBase64AboutOnePerChar(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	raw := make([]byte, 3000)
	rng.Read(raw)
	b64 := base64.StdEncoding.EncodeToString(raw)
	got := EstimateTokens(turnsWithText(b64), false)
	want := len(b64)
	if got < want*9/10 || got > want*11/10 {
		t.Fatalf("base64 tokens = %d, want about %d (one per char)", got, want)
	}
}

func TestEstimateTokensReplacementCharacters(t *testing.T) {
	// Replacement characters from a botched binary-to-text conversion. 2000 U+FFFD runes are
	// 6000 bytes but must price at about 2000 tokens: one per rune, not one per byte.
	junk := strings.Repeat("�", 2000)
	got := EstimateTokens(turnsWithText(junk), false)
	want := utf8.RuneCountInString(junk)
	if want != 2000 {
		t.Fatalf("test setup: rune count = %d", want)
	}
	if got < want*9/10 || got > want*11/10 {
		t.Fatalf("replacement-char tokens = %d, want about %d (one per rune)", got, want)
	}
}

func TestEstimateTokensMixedTurn(t *testing.T) {
	prose := strings.Repeat("ordinary prose here. ", 20)
	junk := strings.Repeat("�", 500)
	turns := []*genai.Content{{Role: "user", Parts: []*genai.Part{{Text: prose}, {Text: junk}}}}
	got := EstimateTokens(turns, false)
	want := oldEstimate(prose) + utf8.RuneCountInString(junk)
	if got != want {
		t.Fatalf("mixed tokens = %d, want %d", got, want)
	}
}

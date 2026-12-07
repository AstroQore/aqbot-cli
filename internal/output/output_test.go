package output

import (
	"bytes"
	"strings"
	"testing"

	"github.com/AstroQore/aqbot-cli/internal/catalog"
)

func TestWriteJSONNoHTMLEscapeAndCompact(t *testing.T) {
	var buf bytes.Buffer
	err := WriteJSONSuccess(&buf, map[string]any{
		"title": "群<测试>&中文",
	}, "req-1")
	if err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	if strings.Count(got, "\n") != 1 {
		t.Fatalf("expected single line JSON, got %q", got)
	}
	if !strings.Contains(got, `"群<测试>&中文"`) {
		t.Fatalf("HTML or Chinese was escaped: %s", got)
	}
	if !strings.Contains(got, `"request_id":"req-1"`) {
		t.Fatalf("missing request_id: %s", got)
	}
}

func TestSanitizeTextStripsControlANSIAndBidi(t *testing.T) {
	dirty := "\x1b[31m红字\x1b[0m\x1b]8;;https://evil.test\x07点我\x1b]8;;\x07" +
		"\x00\x07\x1f\x7f\u0085\u009b32m" +
		"hello\u202eEVIL\u202c\u2066LRI\u2069\u200fworld\nline2"
	clean := SanitizeText(dirty)
	if strings.ContainsAny(clean, "\x1b\x00\x07\x1f\x7f\n\r") {
		t.Fatalf("control chars remained: %q", clean)
	}
	for _, r := range clean {
		if r <= 0x1F || r == 0x7F || (r >= 0x80 && r <= 0x9F) || isBidiControl(r) {
			t.Fatalf("unsafe rune %U remained in %q", r, clean)
		}
	}
	if !strings.Contains(clean, "红字") || !strings.Contains(clean, "点我") || !strings.Contains(clean, "helloEVILLRIworld line2") {
		t.Fatalf("unexpected sanitized output: %q", clean)
	}
}

func TestWriteTableAlignmentAndHints(t *testing.T) {
	var buf bytes.Buffer
	data := map[string]any{
		"items": []map[string]any{
			{"id": -1001234567890, "title": "\x1b[31m测试群\x1b[0m", "owner": map[string]any{"name": "小明"}},
			{"id": 42, "title": "English", "owner": map[string]any{"name": "Bob"}},
		},
	}
	cols := catalog.ColumnList{
		{Key: "id", Label: "ID"},
		{Key: "title", Label: "TITLE"},
		{Key: "owner.name", Label: "OWNER"},
	}
	if err := WriteTable(&buf, data, "items", cols); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "\x1b") {
		t.Fatalf("ANSI escape leaked into table: %q", out)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 lines (header, sep, 2 rows), got %d:\n%s", len(lines), out)
	}
	// Check East Asian display width alignment of columns:
	// "测试群" has display width 6, "English" has display width 7; column 2 starts at same visual offset.
	idx1 := strings.Index(lines[2], "小明")
	idx2 := strings.Index(lines[3], "Bob")
	w1 := DisplayWidth(lines[2][:idx1])
	w2 := DisplayWidth(lines[3][:idx2])
	if w1 != w2 {
		t.Fatalf("East Asian column misaligned: row1 visual prefix=%d, row2 visual prefix=%d\n%s", w1, w2, out)
	}
}

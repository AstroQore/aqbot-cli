package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/AstroQore/aqbot-cli/internal/catalog"
)

// Format controls stdout rendering.
type Format string

const (
	FormatJSON  Format = "json"
	FormatTable Format = "table"
)

type jsonSuccessEnvelope struct {
	OK        bool   `json:"ok"`
	Data      any    `json:"data"`
	RequestID string `json:"request_id,omitempty"`
}

type jsonErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type jsonErrorEnvelope struct {
	OK        bool            `json:"ok"`
	Data      any             `json:"data,omitempty"`
	Error     jsonErrorDetail `json:"error"`
	RequestID string          `json:"request_id,omitempty"`
}

// WriteJSONSuccess writes a compact single-line JSON success envelope without HTML escaping.
func WriteJSONSuccess(w io.Writer, data any, requestID string) error {
	if data == nil {
		data = map[string]any{}
	}
	data = decodeRawIfNeeded(data)
	return encodeCompactJSON(w, jsonSuccessEnvelope{
		OK:        true,
		Data:      data,
		RequestID: requestID,
	})
}

// WriteJSONError writes a compact single-line JSON error envelope without HTML escaping.
func WriteJSONError(w io.Writer, code, message, requestID string, data any) error {
	data = decodeRawIfNeeded(data)
	return encodeCompactJSON(w, jsonErrorEnvelope{
		OK:   false,
		Data: data,
		Error: jsonErrorDetail{
			Code:    code,
			Message: message,
		},
		RequestID: requestID,
	})
}

func decodeRawIfNeeded(data any) any {
	raw, ok := data.(json.RawMessage)
	if !ok || len(bytes.TrimSpace(raw)) == 0 {
		return data
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return data
	}
	return parsed
}

func encodeCompactJSON(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// Regexes to strip ANSI/VT escape sequences before character-level filtering.
var (
	reOSC    = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	reDCS    = regexp.MustCompile(`\x1b[PX^_][^\x1b]*\x1b\\`)
	reCSI    = regexp.MustCompile(`(?:\x1b\[|\x{009b})[0-9;?]*[ -/]*[@-~]`)
	reEsc2   = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

// SanitizeText strips ANSI escape sequences, C0/C1 control characters, DEL,
// and Unicode bidirectional control characters from text before terminal display.
func SanitizeText(s string) string {
	if s == "" {
		return ""
	}
	s = reOSC.ReplaceAllString(s, "")
	s = reDCS.ReplaceAllString(s, "")
	s = reCSI.ReplaceAllString(s, "")
	s = reEsc2.ReplaceAllString(s, "")

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r == '\u2028' || r == '\u2029' {
			b.WriteByte(' ')
			continue
		}
		// Strip C0 (0x00-0x1F), DEL (0x7F), and C1 (0x80-0x9F).
		if r <= 0x1F || r == 0x7F || (r >= 0x80 && r <= 0x9F) {
			continue
		}
		// Strip Unicode bidirectional control characters.
		if isBidiControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isBidiControl(r rune) bool {
	if r == 0x061C || r == 0x200E || r == 0x200F {
		return true
	}
	if r >= 0x202A && r <= 0x202E {
		return true
	}
	if r >= 0x2066 && r <= 0x2069 {
		return true
	}
	return false
}

// DisplayWidth estimates terminal cell width for a string, counting East Asian
// Wide/Fullwidth characters and common emoji as 2 cells.
func DisplayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeWidth(r)
	}
	return w
}

func runeWidth(r rune) int {
	if r == 0 {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if isEastAsianWide(r) {
		return 2
	}
	return 1
}

func isEastAsianWide(r rune) bool {
	return (r >= 0x1100 && r <= 0x115F) || // Hangul Jamo init
		r == 0x2329 || r == 0x232A ||
		(r >= 0x2600 && r <= 0x27BF) || // Misc symbols / Dingbats
		(r >= 0x2E80 && r <= 0x303E) || // CJK radicals, Kangxi, punctuation
		(r >= 0x3040 && r <= 0x33FF) || // Hiragana, Katakana, Bopomofo, CJK compat
		(r >= 0x3400 && r <= 0x4DBF) || // CJK Unified Ideographs Ext A
		(r >= 0x4E00 && r <= 0x9FFF) || // CJK Unified Ideographs
		(r >= 0xA000 && r <= 0xA4CF) || // Yi
		(r >= 0xAC00 && r <= 0xD7A3) || // Hangul Syllables
		(r >= 0xF900 && r <= 0xFAFF) || // CJK Compatibility Ideographs
		(r >= 0xFE10 && r <= 0xFE19) || // Vertical forms
		(r >= 0xFE30 && r <= 0xFE6F) || // CJK Compatibility Forms
		(r >= 0xFF01 && r <= 0xFF60) || // Fullwidth ASCII variants
		(r >= 0xFFE0 && r <= 0xFFE6) || // Fullwidth symbol variants
		(r >= 0x1F300 && r <= 0x1FAFF) || // Emoji
		(r >= 0x20000 && r <= 0x3FFFD) // CJK Ext B-G
}

// WriteTable renders arbitrary JSON-compatible data as a sanitized, East-Asian-aligned table.
func WriteTable(w io.Writer, data any, rowsPath string, columns catalog.ColumnList) error {
	val, err := normalizeForTable(data)
	if err != nil {
		return err
	}

	// 1. Explicit rows hint from catalog.
	if rowsPath != "" {
		if target, ok := lookupDotPath(val, rowsPath); ok {
			if arr, ok := target.([]any); ok {
				return renderArrayTable(w, arr, columns)
			}
		}
	}

	// 2. Top-level array.
	if arr, ok := val.([]any); ok {
		return renderArrayTable(w, arr, columns)
	}

	// 3. Top-level object: check for explicit columns or first-level array, else key-value pairs.
	if obj, ok := val.(map[string]any); ok {
		if len(columns) > 0 && rowsPath == "" {
			return renderObjectListTable(w, []map[string]any{obj}, columns)
		}
		if arr := findFirstLevelArray(obj); arr != nil {
			return renderArrayTable(w, arr, columns)
		}
		return renderKeyValueTable(w, obj)
	}

	// 4. Scalar fallback.
	_, err = fmt.Fprintln(w, formatCell(val))
	return err
}

func normalizeForTable(data any) (any, error) {
	if data == nil {
		return map[string]any{}, nil
	}
	var raw []byte
	switch v := data.(type) {
	case json.RawMessage:
		raw = v
	default:
		var err error
		raw, err = json.Marshal(v)
		if err != nil {
			return nil, err
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func lookupDotPath(val any, path string) (any, bool) {
	cur := val
	for _, part := range strings.Split(path, ".") {
		if part == "" {
			continue
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[part]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func findFirstLevelArray(obj map[string]any) []any {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var fallback []any
	for _, k := range keys {
		arr, ok := obj[k].([]any)
		if !ok {
			continue
		}
		if len(arr) > 0 {
			if _, isObj := arr[0].(map[string]any); isObj {
				return arr
			}
		}
		if fallback == nil {
			fallback = arr
		}
	}
	return fallback
}

func renderArrayTable(w io.Writer, arr []any, columns catalog.ColumnList) error {
	if len(arr) == 0 {
		if len(columns) > 0 {
			headers := make([]string, len(columns))
			for i, c := range columns {
				headers[i] = SanitizeText(c.Label)
			}
			return writeAlignedTable(w, headers, nil)
		}
		_, err := fmt.Fprintln(w, "(空)")
		return err
	}

	objs := make([]map[string]any, 0, len(arr))
	allObjects := true
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			allObjects = false
			break
		}
		objs = append(objs, m)
	}
	if allObjects {
		return renderObjectListTable(w, objs, columns)
	}

	rows := make([][]string, 0, len(arr))
	for _, item := range arr {
		rows = append(rows, []string{formatCell(item)})
	}
	return writeAlignedTable(w, []string{"VALUE"}, rows)
}

func renderObjectListTable(w io.Writer, objs []map[string]any, columns catalog.ColumnList) error {
	cols := columns
	if len(cols) == 0 {
		keySet := map[string]bool{}
		for _, obj := range objs {
			for k := range obj {
				keySet[k] = true
			}
		}
		keys := make([]string, 0, len(keySet))
		for k := range keySet {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		cols = make(catalog.ColumnList, len(keys))
		for i, k := range keys {
			cols[i] = catalog.ColumnSpec{Key: k, Label: k}
		}
	}

	headers := make([]string, len(cols))
	for i, c := range cols {
		label := c.Label
		if label == "" {
			label = c.Key
		}
		headers[i] = SanitizeText(label)
	}

	rows := make([][]string, 0, len(objs))
	for _, obj := range objs {
		row := make([]string, len(cols))
		for i, c := range cols {
			v, _ := lookupDotPath(obj, c.Key)
			row[i] = formatCell(v)
		}
		rows = append(rows, row)
	}
	return writeAlignedTable(w, headers, rows)
}

func renderKeyValueTable(w io.Writer, obj map[string]any) error {
	if len(obj) == 0 {
		_, err := fmt.Fprintln(w, "(空)")
		return err
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	rows := make([][]string, 0, len(keys))
	for _, k := range keys {
		rows = append(rows, []string{SanitizeText(k), formatCell(obj[k])})
	}
	return writeAlignedTable(w, []string{"KEY", "VALUE"}, rows)
}

func formatCell(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return SanitizeText(x)
	case json.Number:
		return SanitizeText(x.String())
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(x); err != nil {
			return SanitizeText(fmt.Sprint(x))
		}
		return SanitizeText(strings.TrimSuffix(buf.String(), "\n"))
	}
}

func writeAlignedTable(w io.Writer, headers []string, rows [][]string) error {
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = DisplayWidth(h)
	}
	for _, row := range rows {
		for i := 0; i < len(headers) && i < len(row); i++ {
			if cw := DisplayWidth(row[i]); cw > widths[i] {
				widths[i] = cw
			}
		}
	}

	var buf bytes.Buffer
	writeRow := func(cells []string) {
		for i := range headers {
			cell := ""
			if i < len(cells) {
				cell = cells[i]
			}
			buf.WriteString(cell)
			if i < len(headers)-1 {
				pad := widths[i] - DisplayWidth(cell)
				if pad < 0 {
					pad = 0
				}
				buf.WriteString(strings.Repeat(" ", pad+2))
			}
		}
		buf.WriteByte('\n')
	}

	writeRow(headers)
	sep := make([]string, len(headers))
	for i, width := range widths {
		if width < 1 {
			width = 1
		}
		sep[i] = strings.Repeat("-", width)
	}
	writeRow(sep)
	for _, row := range rows {
		writeRow(row)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

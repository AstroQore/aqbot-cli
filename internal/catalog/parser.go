package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// UsageError indicates a local CLI usage/validation error (exit code 2).
type UsageError struct {
	Message string
	Usage   string
}

func (e *UsageError) Error() string {
	return e.Message
}

// ParsedInvocation holds parsed command parameters and special directive values.
type ParsedInvocation struct {
	Params  map[string]any
	OutPath string // set when cli.generate == "api_key"
}

type jsonSchema struct {
	Ref         string                 `json:"$ref,omitempty"`
	Defs        map[string]*jsonSchema `json:"$defs,omitempty"`
	Definitions map[string]*jsonSchema `json:"definitions,omitempty"`
	Type        json.RawMessage        `json:"type,omitempty"`
	Properties  map[string]*jsonSchema `json:"properties,omitempty"`
	Required    []string               `json:"required,omitempty"`
	Items       *jsonSchema            `json:"items,omitempty"`
	AnyOf       []*jsonSchema          `json:"anyOf,omitempty"`
	OneOf       []*jsonSchema          `json:"oneOf,omitempty"`
	Enum        []any                  `json:"enum,omitempty"`
	Description string                 `json:"description,omitempty"`
	Title       string                 `json:"title,omitempty"`
	Default     json.RawMessage        `json:"default,omitempty"`
}

func parseRootSchema(raw json.RawMessage) (*jsonSchema, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return &jsonSchema{Properties: map[string]*jsonSchema{}}, nil
	}
	var root jsonSchema
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("解析命令参数 Schema 失败: %w", err)
	}
	if root.Properties == nil {
		root.Properties = map[string]*jsonSchema{}
	}
	return &root, nil
}

func resolveSchema(root, s *jsonSchema, seen map[string]bool) *jsonSchema {
	if s == nil {
		return nil
	}
	if s.Ref != "" {
		if seen == nil {
			seen = map[string]bool{}
		}
		if seen[s.Ref] {
			return s
		}
		seen[s.Ref] = true
		if target := lookupRef(root, s.Ref); target != nil {
			resolved := resolveSchema(root, target, seen)
			// Preserve description on referring property if target lacks one.
			if s.Description != "" && resolved != nil && resolved.Description == "" {
				cp := *resolved
				cp.Description = s.Description
				return &cp
			}
			return resolved
		}
	}
	return s
}

func lookupRef(root *jsonSchema, ref string) *jsonSchema {
	if root == nil {
		return nil
	}
	if name, ok := strings.CutPrefix(ref, "#/$defs/"); ok {
		if root.Defs != nil {
			return root.Defs[name]
		}
	}
	if name, ok := strings.CutPrefix(ref, "#/definitions/"); ok {
		if root.Definitions != nil {
			return root.Definitions[name]
		}
	}
	return nil
}

// schemaTypes extracts non-null JSON Schema types, unwrapping $ref and anyOf/oneOf.
func effectiveSchemaVariants(root, s *jsonSchema) ([]*jsonSchema, []string) {
	s = resolveSchema(root, s, nil)
	if s == nil {
		return nil, nil
	}
	var variants []*jsonSchema
	var types []string
	addType := func(t string) {
		if t == "" || t == "null" {
			return
		}
		for _, existing := range types {
			if existing == t {
				return
			}
		}
		types = append(types, t)
	}

	var collect func(cur *jsonSchema, depth int)
	collect = func(cur *jsonSchema, depth int) {
		if cur == nil || depth > 16 {
			return
		}
		cur = resolveSchema(root, cur, nil)
		if cur == nil {
			return
		}
		if len(cur.AnyOf) > 0 {
			for _, sub := range cur.AnyOf {
				collect(sub, depth+1)
			}
			return
		}
		if len(cur.OneOf) > 0 {
			for _, sub := range cur.OneOf {
				collect(sub, depth+1)
			}
			return
		}
		ts := parseSchemaTypeField(cur.Type)
		if len(ts) == 0 {
			if cur.Properties != nil {
				addType("object")
				variants = append(variants, cur)
			} else if cur.Items != nil {
				addType("array")
				variants = append(variants, cur)
			} else if len(cur.Enum) > 0 {
				variants = append(variants, cur)
			}
			return
		}
		hasNonNull := false
		for _, t := range ts {
			if t != "null" {
				addType(t)
				hasNonNull = true
			}
		}
		if hasNonNull {
			variants = append(variants, cur)
		}
	}
	collect(s, 0)
	return variants, types
}

func parseSchemaTypeField(raw json.RawMessage) []string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var t string
		if err := json.Unmarshal(raw, &t); err == nil && t != "" {
			return []string{t}
		}
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var ts []string
		if err := json.Unmarshal(raw, &ts); err == nil {
			return ts
		}
	}
	return nil
}

func isSchemaType(root, s *jsonSchema, want string) bool {
	_, types := effectiveSchemaVariants(root, s)
	for _, t := range types {
		if t == want {
			return true
		}
	}
	return false
}

func schemaArrayItems(root, s *jsonSchema) *jsonSchema {
	variants, _ := effectiveSchemaVariants(root, s)
	for _, v := range variants {
		if v.Items != nil {
			return resolveSchema(root, v.Items, nil)
		}
	}
	return nil
}

func schemaEnums(root, s *jsonSchema) []any {
	s = resolveSchema(root, s, nil)
	if s == nil {
		return nil
	}
	if len(s.Enum) > 0 {
		return s.Enum
	}
	variants, _ := effectiveSchemaVariants(root, s)
	var out []any
	for _, v := range variants {
		out = append(out, v.Enum...)
	}
	return out
}

// ToKebabCase converts snake_case or camelCase property names to kebab-case CLI flag names.
func ToKebabCase(name string) string {
	var b strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		if r == '_' {
			b.WriteByte('-')
			continue
		}
		if unicode.IsUpper(r) {
			if i > 0 && runes[i-1] != '_' && runes[i-1] != '-' && !unicode.IsUpper(runes[i-1]) {
				b.WriteByte('-')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ParseCommandArgs parses command-specific CLI arguments against cmd's JSON Schema and cli hints.
func ParseCommandArgs(cmd *CommandSpec, args []string, stdin io.Reader, groupID *int64) (*ParsedInvocation, error) {
	usage := FormatUsage(cmd)
	root, err := parseRootSchema(cmd.Params)
	if err != nil {
		return nil, &UsageError{Message: err.Error(), Usage: usage}
	}

	if cmd.Group == "required" && groupID == nil {
		return nil, &UsageError{
			Message: fmt.Sprintf("命令 %q 需要指定群号（--group <群ID> 或环境变量 AQBOT_GROUP）", cmd.Name),
			Usage:   usage,
		}
	}

	hints := cmd.CLI
	if hints == nil {
		hints = &CLIHints{}
	}

	secretSet := make(map[string]bool, len(hints.Secret))
	secretFileFlagToProp := make(map[string]string, len(hints.Secret))
	for _, s := range hints.Secret {
		secretSet[s] = true
		secretFileFlagToProp[ToKebabCase(s)+"-file"] = s
	}

	autoGenSet := map[string]bool{}
	if hints.Generate == "api_key" {
		autoGenSet["key_id"] = true
		autoGenSet["token_hash"] = true
		autoGenSet["token_hint"] = true
	}

	flagToProp := make(map[string]string, len(root.Properties))
	for prop := range root.Properties {
		flagToProp[ToKebabCase(prop)] = prop
	}

	params := map[string]any{}
	var positionals []string
	var outPath string
	stdinUsed := false

	readSource := func(path string) ([]byte, error) {
		if path == "-" {
			if stdinUsed {
				return nil, errors.New("标准输入（-）在同一次调用中只能读取一次")
			}
			stdinUsed = true
			if stdin == nil {
				return nil, errors.New("标准输入不可用")
			}
			return io.ReadAll(stdin)
		}
		return os.ReadFile(path)
	}

	// Parse flags & collect positional arguments.
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if !endOfFlags && tok == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && strings.HasPrefix(tok, "--") && len(tok) > 2 {
			body := tok[2:]
			name := body
			hasEq := false
			eqVal := ""
			if idx := strings.IndexByte(body, '='); idx >= 0 {
				name = body[:idx]
				eqVal = body[idx+1:]
				hasEq = true
			}

			consumeVal := func() (string, error) {
				if hasEq {
					return eqVal, nil
				}
				if i+1 >= len(args) {
					return "", fmt.Errorf("参数 --%s 缺少取值", name)
				}
				i++
				return args[i], nil
			}

			// 1. --file hint
			if name == "file" && hints.File != "" {
				src, err := consumeVal()
				if err != nil {
					return nil, &UsageError{Message: err.Error(), Usage: usage}
				}
				raw, err := readSource(src)
				if err != nil {
					return nil, &UsageError{Message: fmt.Sprintf("读取 --file 失败: %v", err), Usage: usage}
				}
				val, err := decodeJSONValue(raw)
				if err != nil {
					return nil, &UsageError{Message: fmt.Sprintf("--file 内容不是合法 JSON: %v", err), Usage: usage}
				}
				params[hints.File] = val
				continue
			}

			// 2. --out hint for generate:"api_key"
			if name == "out" && hints.Generate == "api_key" {
				p, err := consumeVal()
				if err != nil {
					return nil, &UsageError{Message: err.Error(), Usage: usage}
				}
				if strings.TrimSpace(p) == "" {
					return nil, &UsageError{Message: "--out 路径不能为空", Usage: usage}
				}
				outPath = p
				continue
			}

			// 3. --<secret>-file hint
			if secretProp, ok := secretFileFlagToProp[name]; ok {
				src, err := consumeVal()
				if err != nil {
					return nil, &UsageError{Message: err.Error(), Usage: usage}
				}
				raw, err := readSource(src)
				if err != nil {
					return nil, &UsageError{Message: fmt.Sprintf("读取 --%s 失败: %v", name, err), Usage: usage}
				}
				propSchema := root.Properties[secretProp]
				val, err := parseSecretContent(root, propSchema, raw)
				if err != nil {
					return nil, &UsageError{Message: fmt.Sprintf("解析 --%s 失败: %v", name, err), Usage: usage}
				}
				params[secretProp] = val
				continue
			}

			// 4. Schema property flag
			prop, ok := flagToProp[name]
			if !ok {
				return nil, &UsageError{Message: fmt.Sprintf("未知参数: --%s", name), Usage: usage}
			}

			// Refuse secret parameters passed directly on the command line.
			if secretSet[prop] {
				return nil, &UsageError{
					Message: fmt.Sprintf("敏感参数 --%s 不允许直接传入命令行，请改用 --%s-file <文件路径|->", name, name),
					Usage:   usage,
				}
			}

			propSchema := root.Properties[prop]
			_, types := effectiveSchemaVariants(root, propSchema)

			// Pure boolean flag (or optional boolean)
			if len(types) == 1 && types[0] == "boolean" {
				if hasEq {
					b, err := parseBoolStrict(eqVal)
					if err != nil {
						return nil, &UsageError{Message: fmt.Sprintf("参数 --%s 需为布尔值: %v", name, err), Usage: usage}
					}
					params[prop] = b
				} else {
					params[prop] = true
				}
				continue
			}

			rawVal, err := consumeVal()
			if err != nil {
				return nil, &UsageError{Message: err.Error(), Usage: usage}
			}

			if isSchemaType(root, propSchema, "array") && len(types) == 1 {
				items, err := parseArrayFlagValue(root, propSchema, rawVal)
				if err != nil {
					return nil, &UsageError{Message: fmt.Sprintf("参数 --%s 类型错误: %v", name, err), Usage: usage}
				}
				if existing, ok := params[prop].([]any); ok {
					params[prop] = append(existing, items...)
				} else {
					params[prop] = items
				}
				continue
			}

			val, err := parseScalarOrObject(root, propSchema, rawVal, readSource)
			if err != nil {
				return nil, &UsageError{Message: fmt.Sprintf("参数 --%s 类型错误: %v", name, err), Usage: usage}
			}
			params[prop] = val
			continue
		}

		if !endOfFlags && strings.HasPrefix(tok, "-") && len(tok) > 1 {
			// A bare token starting with "-" that is NOT a known flag:
			// could be a negative number positional argument (e.g. -100123) or an unknown short flag.
			if _, err := strconv.ParseFloat(tok, 64); err == nil {
				positionals = append(positionals, tok)
				continue
			}
			return nil, &UsageError{Message: fmt.Sprintf("未知参数: %s", tok), Usage: usage}
		}

		positionals = append(positionals, tok)
	}

	// Bind positionals according to cli.positionals.
	posIdx := 0
	for _, spec := range hints.Positionals {
		if posIdx >= len(positionals) {
			break
		}
		if strings.HasSuffix(spec, "...") {
			prop := strings.TrimSuffix(spec, "...")
			if secretSet[prop] {
				return nil, &UsageError{
					Message: fmt.Sprintf("敏感参数 %s 不允许作为位置参数传入，请改用 --%s-file <文件路径|->", prop, ToKebabCase(prop)),
					Usage:   usage,
				}
			}
			propSchema := root.Properties[prop]
			itemSchema := schemaArrayItems(root, propSchema)
			collected := make([]any, 0, len(positionals)-posIdx)
			for ; posIdx < len(positionals); posIdx++ {
				v, err := parseItemValue(root, itemSchema, positionals[posIdx])
				if err != nil {
					return nil, &UsageError{Message: fmt.Sprintf("位置参数 %s 类型错误: %v", prop, err), Usage: usage}
				}
				collected = append(collected, v)
			}
			if existing, ok := params[prop].([]any); ok {
				params[prop] = append(existing, collected...)
			} else {
				params[prop] = collected
			}
			break
		}

		prop := spec
		if secretSet[prop] {
			return nil, &UsageError{
				Message: fmt.Sprintf("敏感参数 %s 不允许作为位置参数传入，请改用 --%s-file <文件路径|->", prop, ToKebabCase(prop)),
				Usage:   usage,
			}
		}
		if _, alreadySet := params[prop]; alreadySet {
			continue
		}
		propSchema := root.Properties[prop]
		v, err := parseScalarOrObject(root, propSchema, positionals[posIdx], readSource)
		if err != nil {
			return nil, &UsageError{Message: fmt.Sprintf("位置参数 %s 类型错误: %v", prop, err), Usage: usage}
		}
		params[prop] = v
		posIdx++
	}

	// Bind remaining positionals to cli.kv if declared.
	if posIdx < len(positionals) {
		if hints.KV != "" {
			kvMap := map[string]any{}
			if existing, ok := params[hints.KV].(map[string]any); ok {
				for k, v := range existing {
					kvMap[k] = v
				}
			}
			for ; posIdx < len(positionals); posIdx++ {
				tok := positionals[posIdx]
				eq := strings.IndexByte(tok, '=')
				if eq <= 0 {
					return nil, &UsageError{
						Message: fmt.Sprintf("参数 %q 必须为 键=值 形式", tok),
						Usage:   usage,
					}
				}
				k := tok[:eq]
				rawV := tok[eq+1:]
				kvMap[k] = parseKVValue(rawV)
			}
			params[hints.KV] = kvMap
		} else {
			return nil, &UsageError{
				Message: fmt.Sprintf("多余的位置参数: %s", strings.Join(positionals[posIdx:], " ")),
				Usage:   usage,
			}
		}
	}

	// Check generate:"api_key" requires --out.
	if hints.Generate == "api_key" && outPath == "" {
		return nil, &UsageError{
			Message: "此命令会自动生成群 API key，必须通过 --out <文件路径> 指定明文输出文件",
			Usage:   usage,
		}
	}

	// Validate required properties.
	var missing []string
	for _, req := range root.Required {
		if autoGenSet[req] {
			continue
		}
		if _, ok := params[req]; !ok {
			if secretSet[req] {
				missing = append(missing, fmt.Sprintf("--%s-file", ToKebabCase(req)))
			} else if hints.File == req {
				missing = append(missing, "--file")
			} else {
				missing = append(missing, "--"+ToKebabCase(req))
			}
		}
	}
	if len(missing) > 0 {
		return nil, &UsageError{
			Message: fmt.Sprintf("缺少必填参数: %s", strings.Join(missing, ", ")),
			Usage:   usage,
		}
	}

	return &ParsedInvocation{
		Params:  params,
		OutPath: outPath,
	}, nil
}

func parseSecretContent(root, propSchema *jsonSchema, raw []byte) (any, error) {
	if isSchemaType(root, propSchema, "array") {
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		text = strings.TrimRight(text, "\n")
		itemSchema := schemaArrayItems(root, propSchema)
		var out []any
		if text == "" {
			return out, nil
		}
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line == "" {
				continue
			}
			v, err := parseItemValue(root, itemSchema, line)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	if isSchemaType(root, propSchema, "object") {
		val, err := decodeJSONValue(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := val.(map[string]any); !ok {
			return nil, errors.New("内容必须是 JSON 对象")
		}
		return val, nil
	}
	val := strings.TrimRight(string(raw), "\r\n")
	return val, nil
}

func parseKVValue(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	val, err := decodeJSONValue([]byte(trimmed))
	if err != nil {
		return raw
	}
	return val
}

func decodeJSONValue(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	// Ensure no trailing non-whitespace tokens.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("JSON 包含多余尾随内容")
	}
	return normalizeJSONNumbers(val), nil
}

func normalizeJSONNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case []any:
		for i := range x {
			x[i] = normalizeJSONNumbers(x[i])
		}
		return x
	case map[string]any:
		for k, val := range x {
			x[k] = normalizeJSONNumbers(val)
		}
		return x
	default:
		return v
	}
}

func parseArrayFlagValue(root, propSchema *jsonSchema, raw string) ([]any, error) {
	trimmed := strings.TrimSpace(raw)
	itemSchema := schemaArrayItems(root, propSchema)
	if strings.HasPrefix(trimmed, "[") {
		val, err := decodeJSONValue([]byte(trimmed))
		if err != nil {
			return nil, fmt.Errorf("JSON 数组解析失败: %w", err)
		}
		arr, ok := val.([]any)
		if !ok {
			return nil, errors.New("期望数组")
		}
		// Validate items against itemSchema if present.
		out := make([]any, 0, len(arr))
		for _, elem := range arr {
			coerced, err := validateDecodedItem(root, itemSchema, elem)
			if err != nil {
				return nil, err
			}
			out = append(out, coerced)
		}
		return out, nil
	}

	if raw == "" {
		return []any{}, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		v, err := parseItemValue(root, itemSchema, strings.TrimSpace(p))
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func validateDecodedItem(root, itemSchema *jsonSchema, elem any) (any, error) {
	if itemSchema == nil {
		return elem, nil
	}
	_, types := effectiveSchemaVariants(root, itemSchema)
	if len(types) == 0 {
		return elem, nil
	}
	for _, t := range types {
		switch t {
		case "integer":
			switch v := elem.(type) {
			case int64:
				return v, validateEnum(root, itemSchema, v)
			case float64:
				if math.Trunc(v) == v {
					i := int64(v)
					return i, validateEnum(root, itemSchema, i)
				}
			}
		case "number":
			switch v := elem.(type) {
			case int64:
				return float64(v), validateEnum(root, itemSchema, float64(v))
			case float64:
				return v, validateEnum(root, itemSchema, v)
			}
		case "boolean":
			if v, ok := elem.(bool); ok {
				return v, validateEnum(root, itemSchema, v)
			}
		case "string":
			if v, ok := elem.(string); ok {
				return v, validateEnum(root, itemSchema, v)
			}
		case "object":
			if v, ok := elem.(map[string]any); ok {
				return v, nil
			}
		case "array":
			if v, ok := elem.([]any); ok {
				return v, nil
			}
		}
	}
	return nil, fmt.Errorf("元素值 %v 与期望类型 %s 不匹配", elem, strings.Join(types, "|"))
}

func parseItemValue(root, itemSchema *jsonSchema, raw string) (any, error) {
	return parseScalarOrObject(root, itemSchema, raw, nil)
}

func parseScalarOrObject(root, propSchema *jsonSchema, raw string, readSource func(string) ([]byte, error)) (any, error) {
	if propSchema == nil {
		return raw, nil
	}
	_, types := effectiveSchemaVariants(root, propSchema)
	if len(types) == 0 {
		// Untyped schema accepts any JSON; plain words stay strings.
		val := parseKVValue(raw)
		if err := validateEnum(root, propSchema, val); err != nil {
			return nil, err
		}
		return val, nil
	}

	// Single type: strict conversion.
	if len(types) == 1 {
		v, err := convertByType(root, propSchema, types[0], raw, readSource)
		if err != nil {
			return nil, err
		}
		if err := validateEnum(root, propSchema, v); err != nil {
			return nil, err
		}
		return v, nil
	}

	// Multiple non-null union types (e.g. anyOf: [integer, string]):
	// Try more specific types first before falling back to string.
	order := []string{"integer", "number", "boolean", "array", "object", "string"}
	typeSet := make(map[string]bool, len(types))
	for _, t := range types {
		typeSet[t] = true
	}
	for _, t := range order {
		if !typeSet[t] {
			continue
		}
		v, err := convertByType(root, propSchema, t, raw, readSource)
		if err == nil {
			if enumErr := validateEnum(root, propSchema, v); enumErr == nil {
				return v, nil
			}
		}
	}
	return nil, fmt.Errorf("无法将 %q 解析为 %s", raw, strings.Join(types, "|"))
}

func convertByType(root, propSchema *jsonSchema, typ, raw string, readSource func(string) ([]byte, error)) (any, error) {
	switch typ {
	case "string":
		return raw, nil
	case "integer":
		v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("需要整数，收到 %q", raw)
		}
		return v, nil
	case "number":
		v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("需要数字，收到 %q", raw)
		}
		return v, nil
	case "boolean":
		return parseBoolStrict(raw)
	case "array":
		return parseArrayFlagValue(root, propSchema, raw)
	case "object":
		var data []byte
		if strings.HasPrefix(raw, "@") && len(raw) > 1 {
			path := raw[1:]
			var err error
			if readSource != nil {
				data, err = readSource(path)
			} else {
				data, err = os.ReadFile(path)
			}
			if err != nil {
				return nil, fmt.Errorf("读取对象文件 %s 失败: %w", path, err)
			}
		} else {
			data = []byte(raw)
		}
		val, err := decodeJSONValue(data)
		if err != nil {
			return nil, fmt.Errorf("需要 JSON 对象或 @文件: %w", err)
		}
		obj, ok := val.(map[string]any)
		if !ok {
			return nil, errors.New("需要 JSON 对象")
		}
		return obj, nil
	default:
		return raw, nil
	}
}

func parseBoolStrict(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no":
		return false, nil
	default:
		return false, fmt.Errorf("非法布尔值 %q（可选 true/false）", raw)
	}
}

func validateEnum(root, propSchema *jsonSchema, val any) error {
	enums := schemaEnums(root, propSchema)
	if len(enums) == 0 {
		return nil
	}
	for _, allowed := range enums {
		if enumEqual(val, allowed) {
			return nil
		}
	}
	strs := make([]string, 0, len(enums))
	for _, e := range enums {
		strs = append(strs, fmt.Sprint(e))
	}
	return fmt.Errorf("值 %v 不在允许范围内 [%s]", val, strings.Join(strs, ", "))
}

func enumEqual(a, b any) bool {
	if a == b {
		return true
	}
	// JSON unmarshals numbers in enum into float64.
	switch av := a.(type) {
	case int64:
		if bf, ok := b.(float64); ok {
			return float64(av) == bf
		}
	case float64:
		if bi, ok := b.(int64); ok {
			return av == float64(bi)
		}
	}
	return false
}

// FormatUsage generates human-readable usage help for a catalog command.
func FormatUsage(cmd *CommandSpec) string {
	if cmd == nil {
		return ""
	}
	var b strings.Builder
	words := strings.ReplaceAll(cmd.Name, ".", " ")
	fmt.Fprintf(&b, "用法: aqbot-cli %s", words)

	hints := cmd.CLI
	if hints == nil {
		hints = &CLIHints{}
	}
	for _, p := range hints.Positionals {
		fmt.Fprintf(&b, " <%s>", p)
	}
	if hints.KV != "" {
		b.WriteString(" [键=值 ...]")
	}
	if cmd.Group == "required" {
		b.WriteString(" --group <群ID>")
	} else if cmd.Group == "optional" {
		b.WriteString(" [--group <群ID>]")
	}
	if hints.File != "" {
		b.WriteString(" [--file <路径|->]")
	}
	if hints.Generate == "api_key" {
		b.WriteString(" --out <密钥输出文件>")
	}
	if cmd.Write {
		b.WriteString(" [--yes | --dry-run]")
	}
	b.WriteByte('\n')

	if cmd.Summary != "" {
		fmt.Fprintf(&b, "说明: %s\n", cmd.Summary)
	}
	if cmd.Description != "" && cmd.Description != cmd.Summary {
		fmt.Fprintf(&b, "      %s\n", cmd.Description)
	}
	if cmd.Write {
		if cmd.Irreversible {
			b.WriteString("类型: 写操作（不可逆；不带 --yes 仅预演，退出码 2）\n")
		} else {
			b.WriteString("类型: 写操作（不带 --yes 仅预演，退出码 2）\n")
		}
	}

	root, err := parseRootSchema(cmd.Params)
	if err == nil && root != nil && len(root.Properties) > 0 {
		reqSet := make(map[string]bool, len(root.Required))
		for _, r := range root.Required {
			reqSet[r] = true
		}
		secretSet := make(map[string]bool, len(hints.Secret))
		for _, s := range hints.Secret {
			secretSet[s] = true
		}
		autoGenSet := map[string]bool{}
		if hints.Generate == "api_key" {
			autoGenSet["key_id"] = true
			autoGenSet["token_hash"] = true
			autoGenSet["token_hint"] = true
		}

		positionalSet := make(map[string]bool, len(hints.Positionals))
		names := make([]string, 0, len(root.Properties))
		for _, p := range hints.Positionals {
			p = strings.TrimSuffix(p, "...")
			if _, ok := root.Properties[p]; ok && !positionalSet[p] {
				positionalSet[p] = true
				names = append(names, p)
			}
		}
		flags := make([]string, 0, len(root.Properties))
		for k := range root.Properties {
			if autoGenSet[k] || positionalSet[k] {
				continue
			}
			flags = append(flags, k)
		}
		sort.Strings(flags)
		names = append(names, flags...)

		if len(names) > 0 {
			b.WriteString("参数:\n")
			for _, name := range names {
				ps := resolveSchema(root, root.Properties[name], nil)
				_, types := effectiveSchemaVariants(root, ps)
				typeDesc := strings.Join(types, "|")
				if typeDesc == "" {
					typeDesc = "any"
				}
				flagName := "--" + ToKebabCase(name)
				if secretSet[name] {
					flagName += "-file <路径|->"
				}
				var tags []string
				if positionalSet[name] {
					flagName = "<" + name + ">"
					tags = append(tags, "位置参数")
				} else if name == hints.KV {
					flagName = "键=值 ..."
				} else if name == hints.File {
					flagName = "--file <路径|->"
				}
				if reqSet[name] {
					tags = append(tags, "必填")
				}
				if secretSet[name] {
					tags = append(tags, "敏感，仅文件/stdin")
				}
				if enums := schemaEnums(root, ps); len(enums) > 0 {
					es := make([]string, 0, len(enums))
					for _, e := range enums {
						es = append(es, fmt.Sprint(e))
					}
					tags = append(tags, "可选: "+strings.Join(es, "/"))
				}
				desc := ""
				if ps != nil {
					desc = ps.Description
				}
				tagStr := ""
				if len(tags) > 0 {
					tagStr = " [" + strings.Join(tags, "; ") + "]"
				}
				if desc != "" {
					fmt.Fprintf(&b, "  %-24s (%s)%s  %s\n", flagName, typeDesc, tagStr, desc)
				} else {
					fmt.Fprintf(&b, "  %-24s (%s)%s\n", flagName, typeDesc, tagStr)
				}
			}
		}
	}
	return b.String()
}

// FormatGroupUsage lists the commands under one first word (e.g. "guard"), or "" when there are none.
func FormatGroupUsage(c *Catalog, group string) string {
	if c == nil || group == "" {
		return ""
	}
	var b strings.Builder
	for i := range c.Commands {
		cmd := &c.Commands[i]
		if !strings.HasPrefix(cmd.Name, group+".") {
			continue
		}
		if b.Len() == 0 {
			fmt.Fprintf(&b, "%s 下的命令（详细参数用 aqbot-cli <命令> --help）:\n", group)
		}
		mark := ""
		if cmd.Irreversible {
			mark = " [写，不可逆]"
		} else if cmd.Write {
			mark = " [写]"
		}
		fmt.Fprintf(&b, "  %-32s %s%s\n", strings.ReplaceAll(cmd.Name, ".", " "), cmd.Summary, mark)
	}
	return b.String()
}

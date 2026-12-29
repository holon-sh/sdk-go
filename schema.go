package holon

import (
	"bytes"
	"cmp"
	"context"
	"encoding"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	strictschema "github.com/santhosh-tekuri/jsonschema/v6"
)

const maxExactJSONInt = 1 << 53

var (
	// structTagPairRe matches the key:"value" pair a struct tag starts with, by the grammar of [reflect.StructTag].
	structTagPairRe = regexp.MustCompile(`(?s)^ *([^\x00-\x20\x7f:"]+):"(?:[^"\\]|\\.)*"`)
	constraintTags  = []string{"min", "max", "minLength", "maxLength", "pattern", "format", "minItems", "maxItems", "enum", "accept", "maxSize"}
	// knownTags adds names from JSON Schema and other libraries. A tag that is like one of these but is not a constraint tag
	// would do nothing, so it is refused.
	knownTags = append(slices.Clone(constraintTags), "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum",
		"multipleOf", "regex", "regexp", "uniqueItems", "minProperties", "maxProperties", "default", "const")
	validFormats = []string{
		"date-time", "date", "time", "duration", "email",
		"hostname", "ipv4", "ipv6", "uri", "uri-reference", "uuid",
	}
	defaultForOptions = &jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[time.Time]():       {Type: "string", Format: "date-time"},
			reflect.TypeFor[json.RawMessage](): {},
		},
	}
)

func deref(rt reflect.Type) reflect.Type {
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	return rt
}

func inputSchema[In any](toolName string) (*jsonschema.Schema, func(json.RawMessage) error, error) {
	where := toolName + " input"
	schema := &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{}, AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}}}
	if rt := reflect.TypeFor[In](); rt != reflect.TypeFor[struct{}]() {
		notStruct := fmt.Errorf("holon: %s must be a concrete struct type (got %v)", where, rt)
		if rt.Kind() != reflect.Struct {
			return nil, nil, notStruct
		}
		var err error
		if schema, err = buildSchema[In](where, false); err != nil {
			return nil, nil, err
		}
		if schema.Type != "object" {
			return nil, nil, notStruct
		}
	}
	validate, err := compileSchema(schema, where, "holon://"+toolName+"/in.json")
	return schema, validate, err
}

// outputOptions write nil values as {}, [] or "" rather than null, because output schemas declare maps as objects and
// non-pointer slices as arrays (or strings for []byte).
var outputOptions = jsonv2.JoinOptions(json.DefaultOptionsV1(), jsonv2.FormatNilMapAsNull(false), jsonv2.FormatNilSliceAsNull(false))

// output is how callers get a value that a function returns.
type output struct {
	schema any
	pack   func(context.Context, any) (*mcp.CallToolResult, error)
}

func outputOf[Out any](toolName string) (output, error) {
	switch reflect.TypeFor[Out]() {
	case reflect.TypeFor[struct{}]():
		return output{
			schema: json.RawMessage(`{"type":"object","properties":{"result":{"type":"null"}},"required":["result"]}`),
			pack: func(context.Context, any) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: map[string]any{"result": nil}}, nil
			},
		}, nil
	case reflect.TypeFor[file.File]():
		return output{pack: func(ctx context.Context, out any) (*mcp.CallToolResult, error) {
			return embedFile(ctx, out.(file.File))
		}}, nil
	}
	where := toolName + " output"
	schema, err := buildSchema[Out](where, true)
	if err != nil {
		return output{}, err
	}
	wrap := schema.Type != "object"
	if wrap {
		schema = &jsonschema.Schema{
			Type:                 "object",
			Properties:           map[string]*jsonschema.Schema{"result": schema},
			Required:             []string{"result"},
			AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
		}
	}
	validate, err := compileSchema(schema, where, "holon://"+toolName+"/out.json")
	return output{schema: schema, pack: func(_ context.Context, out any) (*mcp.CallToolResult, error) {
		encoded, err := jsonv2.Marshal(out, outputOptions)
		if err != nil {
			return nil, err
		}
		text := string(encoded)
		if wrap {
			encoded = []byte(`{"result":` + text + `}`)
		}
		if err := validate(encoded); err != nil {
			return nil, fmt.Errorf("output validation error: %w", err)
		}
		if bare, ok := out.(string); ok {
			text = bare
		}
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: text}},
			StructuredContent: json.RawMessage(encoded),
		}, nil
	}}, err
}

func buildSchema[T any](where string, isOutput bool) (*jsonschema.Schema, error) {
	rt := reflect.TypeFor[T]()
	schema, err := jsonschema.For[T](defaultForOptions)
	if err != nil {
		return nil, fmt.Errorf("holon: %s schema error: %w", where, err)
	}
	if err := enrichType(rt, schema, where, isOutput); err != nil {
		return nil, err
	}
	if _, own := reflect.New(deref(rt)).Interface().(describer); !own && deref(rt).Kind() == reflect.Struct && (schema.Type == "object" || slices.Contains(schema.Types, "object")) && len(schema.Properties) == 0 {
		return nil, fmt.Errorf("holon: %s struct %v has no exported JSON fields; use struct{} for empty shapes", where, rt)
	}
	return schema, nil
}

type describer interface{ JSONSchema() *jsonschema.Schema }

func enrichType(rt reflect.Type, schema *jsonschema.Schema, where string, isOutput bool) error {
	pointer := rt.Kind() == reflect.Pointer
	rt = deref(rt)
	if own, ok := reflect.New(rt).Interface().(describer); ok {
		described := own.JSONSchema().CloneSchemas()
		if pointer {
			described = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{described, {Type: "null"}}}
		}
		described.Description = cmp.Or(schema.Description, described.Description)
		*schema = *described
		return nil
	}
	switch {
	case defaultForOptions.TypeSchemas[rt] != nil:
		if slices.Equal(schema.Types, []string{"null"}) {
			schema.Types = nil
		}
		return nil
	case isText(rt):
		text := jsonschema.Schema{Type: "string", Description: schema.Description}
		if pointer || !isOutput && schema.Type == "" {
			text.Type, text.Types = "", []string{"null", "string"}
		}
		*schema = text
		return nil
	case rt == reflect.TypeFor[file.File]():
		if isOutput {
			return fmt.Errorf("holon: %s holds a file; a function returns one only as its whole result, a files.File", where)
		}
		description := schema.Description
		*schema = fileSchema()
		schema.Description = description
		return nil
	case reflect.PointerTo(rt).Implements(reflect.TypeFor[json.Marshaler]()), rt == reflect.TypeFor[json.Number]():
		return fmt.Errorf("holon: %s: %v writes its own JSON, which its schema can't describe; give it a JSONSchema method, or use a plain type or json.RawMessage", where, rt)
	}
	switch rt.Kind() {
	case reflect.Int, reflect.Int64:
		schema.Minimum, schema.Maximum = new(float64(math.MinInt64)), new(float64(math.MaxInt64))
	case reflect.Uint, reflect.Uint64, reflect.Uintptr:
		schema.Maximum = new(float64(math.MaxUint64))
	case reflect.Interface:
		return fmt.Errorf("holon: %s uses untyped interface %v; name a concrete type or json.RawMessage", where, rt)
	case reflect.Map:
		if rt.Key().Kind() != reflect.String {
			return fmt.Errorf("holon: %s uses map key type %v; use string keys", where, rt.Key())
		}
		return enrichType(rt.Elem(), schema.AdditionalProperties, where+"[*]", isOutput)
	case reflect.Slice, reflect.Array:
		if isOutput && !pointer && rt.Kind() == reflect.Slice {
			schema.Type, schema.Types = "array", nil
		}
		return enrichType(rt.Elem(), schema.Items, where+"[]", isOutput)
	case reflect.Struct:
		for _, sf := range reflect.VisibleFields(rt) {
			name := jsonName(sf)
			_, opts, _ := strings.Cut(sf.Tag.Get("json"), ",")
			prop := schema.Properties[name]
			if prop == nil || !sf.IsExported() {
				continue
			}
			if slices.Contains(strings.Split(opts, ","), "string") {
				return fmt.Errorf("holon: %s.%s uses json \",string\" tag, which is unsupported", where, name)
			}
			fieldWhere := where + "." + name
			if err := enrichType(sf.Type, prop, fieldWhere, isOutput); err != nil {
				return err
			}
			if err := applyFieldTags(sf, prop, fieldWhere, isOutput); err != nil {
				return err
			}
		}
	}
	return nil
}

func jsonName(sf reflect.StructField) string {
	name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
	return cmp.Or(name, sf.Name)
}

func isText(rt reflect.Type) bool {
	pointer := reflect.PointerTo(rt)
	return rt.Kind() == reflect.String && rt != reflect.TypeFor[json.Number]() ||
		rt.Kind() == reflect.Slice && rt.Elem() == reflect.TypeFor[byte]() ||
		pointer.Implements(reflect.TypeFor[encoding.TextMarshaler]()) && !pointer.Implements(reflect.TypeFor[json.Marshaler]())
}

func applyFieldTags(sf reflect.StructField, prop *jsonschema.Schema, where string, isOutput bool) error {
	rest := string(sf.Tag)
	for pair := structTagPairRe.FindStringSubmatch(rest); pair != nil; pair = structTagPairRe.FindStringSubmatch(rest) {
		isTag := func(tag string) bool { return strings.EqualFold(tag, pair[1]) }
		if !slices.Contains(constraintTags, pair[1]) && slices.ContainsFunc(knownTags, isTag) {
			return fmt.Errorf("holon: %s uses unknown constraint tag %q (supported: %s)", where, pair[1], strings.Join(constraintTags, ", "))
		}
		rest = rest[len(pair[0]):]
	}
	if err := applyFileTags(sf, prop, where); err != nil {
		return err
	}
	ft := deref(sf.Type)
	isStr := isText(ft) || ft == reflect.TypeFor[time.Time]()
	var kind reflect.Kind
	if !isStr {
		kind = ft.Kind()
	}
	isInt := kind >= reflect.Int && kind <= reflect.Uint64
	isNum := isInt || kind == reflect.Float32 || kind == reflect.Float64
	isSlice := (kind == reflect.Slice || kind == reflect.Array) && ft != reflect.TypeFor[json.RawMessage]()

	least, most := prop.Minimum, prop.Maximum
	number := func(key, v string) (float64, error) {
		n, err := strconv.ParseFloat(v, 64)
		switch {
		case err != nil || math.IsNaN(n) || math.IsInf(n, 0):
			return 0, fmt.Errorf("invalid `%s` %q", key, v)
		case isInt && !withinExactIntRange(v, n):
			return 0, fmt.Errorf("`%s` %q exceeds exact integer range [-%d, %d]", key, v, maxExactJSONInt, maxExactJSONInt)
		case least != nil && n < *least:
			return 0, fmt.Errorf("`%s` (%v) is below type minimum (%v)", key, n, *least)
		case most != nil && n > *most:
			return 0, fmt.Errorf("`%s` (%v) exceeds type maximum (%v)", key, n, *most)
		}
		return n, nil
	}
	if err := cmp.Or(
		applyBounds(sf, "min", "max", "numbers", where, isNum, number, &prop.Minimum, &prop.Maximum),
		applyBounds(sf, "minLength", "maxLength", "strings", where, isStr, parseLength, &prop.MinLength, &prop.MaxLength),
		applyBounds(sf, "minItems", "maxItems", "slices", where, isSlice, parseLength, &prop.MinItems, &prop.MaxItems),
	); err != nil {
		return err
	}
	if prop.MinItems != nil && *prop.MinItems > 0 {
		prop.Type, prop.Types = "array", nil
	}

	if v, ok := sf.Tag.Lookup("pattern"); ok {
		if !isStr {
			return fmt.Errorf("holon: %s tag `pattern` applies only to strings", where)
		}
		if v == "" {
			return fmt.Errorf("holon: %s empty `pattern`", where)
		}
		if _, err := regexp.Compile(v); err != nil {
			return fmt.Errorf("holon: %s invalid `pattern` %q: %w", where, v, err)
		}
		prop.Pattern = v
	}
	if v, ok := sf.Tag.Lookup("format"); ok {
		if !isStr {
			return fmt.Errorf("holon: %s tag `format` applies only to strings", where)
		}
		if !slices.Contains(validFormats, v) {
			return fmt.Errorf("holon: %s unsupported `format` %q", where, v)
		}
		prop.Format = v
	}
	return applyEnumTag(sf, ft, isInt, isOutput, prop, where)
}

func withinExactIntRange(raw string, parsed float64) bool {
	if abs := math.Abs(parsed); abs != maxExactJSONInt {
		return abs < maxExactJSONInt
	}
	r, ok := new(big.Rat).SetString(raw)
	return ok && r.Abs(r).Cmp(big.NewRat(maxExactJSONInt, 1)) <= 0
}

func parseLength(key, v string) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid `%s` %q", key, v)
	}
	return n, nil
}

func applyBounds[N int | float64](
	sf reflect.StructField, minKey, maxKey, kind, where string, allowed bool,
	parse func(key, v string) (N, error), minDst, maxDst **N,
) error {
	for _, b := range []struct {
		key string
		dst **N
	}{{minKey, minDst}, {maxKey, maxDst}} {
		v, ok := sf.Tag.Lookup(b.key)
		if !ok {
			continue
		}
		if !allowed {
			return fmt.Errorf("holon: %s tag `%s` applies only to %s", where, b.key, kind)
		}
		n, err := parse(b.key, v)
		if err != nil {
			return fmt.Errorf("holon: %s %w", where, err)
		}
		*b.dst = &n
	}
	if *minDst != nil && *maxDst != nil && **minDst > **maxDst {
		return fmt.Errorf("holon: %s contradictory bounds %s (%v) > %s (%v)", where, minKey, **minDst, maxKey, **maxDst)
	}
	return nil
}

func compileSchema(schema any, where, uri string) (func(json.RawMessage) error, error) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("holon: %s marshal schema: %w", where, err)
	}
	doc, err := strictschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("holon: %s compile schema: %w", where, err)
	}
	c := strictschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource(uri, doc); err != nil {
		return nil, fmt.Errorf("holon: %s compile schema: %w", where, err)
	}
	compiled, err := c.Compile(uri)
	if err != nil {
		return nil, fmt.Errorf("holon: %s compile schema: %w", where, err)
	}
	return func(raw json.RawMessage) error {
		val, err := strictschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return err
		}
		return compiled.Validate(val)
	}, nil
}

func applyEnumTag(sf reflect.StructField, ft reflect.Type, isInt, isOutput bool, prop *jsonschema.Schema, where string) error {
	v, ok := sf.Tag.Lookup("enum")
	if !ok {
		return nil
	}
	isString := ft.Kind() == reflect.String
	if !isString && !isInt {
		return fmt.Errorf("holon: %s tag `enum` applies only to strings and integers", where)
	}
	if v == "" {
		return fmt.Errorf("holon: %s empty `enum`", where)
	}
	var values []any
	for part := range strings.SplitSeq(v, ",") {
		if part == "" {
			return fmt.Errorf("holon: %s empty value in `enum` %q", where, v)
		}
		var val any = part
		var err error
		switch {
		case isString:
		case ft.Kind() <= reflect.Int64:
			val, err = strconv.ParseInt(part, 10, ft.Bits())
		default:
			val, err = strconv.ParseUint(part, 10, ft.Bits())
		}
		if err != nil {
			return fmt.Errorf("holon: %s invalid `enum` value %q", where, part)
		}
		if slices.Contains(values, val) {
			return fmt.Errorf("holon: %s duplicate `enum` value %q", where, part)
		}
		values = append(values, val)
	}
	// A nil pointer in a result is written as null, which its enum must list too.
	if isOutput && sf.Type.Kind() == reflect.Pointer {
		values = append(values, nil)
	}
	prop.Enum = values
	return nil
}

// inputUnmarshalers decode input that its schema has accepted.
var inputUnmarshalers = jsonv2.JoinUnmarshalers(
	jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, dst *time.Time) error {
		tok, err := d.ReadToken()
		if err != nil {
			return err
		}
		t, err := time.Parse(time.RFC3339Nano, strings.ToUpper(tok.String()))
		if err != nil {
			return errors.New("invalid RFC 3339 date-time")
		}
		*dst = t
		return nil
	}),
	jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, dst any) error {
		if d.PeekKind() != '0' {
			return errors.ErrUnsupported
		}
		elem := reflect.ValueOf(dst).Elem()
		if !elem.CanInt() && !elem.CanUint() {
			return errors.ErrUnsupported
		}
		tok, err := d.ReadToken()
		if err != nil {
			return err
		}
		return unmarshalJSONInteger(tok.String(), elem)
	}),
)

func unmarshalJSONInteger(s string, elem reflect.Value) error {
	r, ok := new(big.Rat).SetString(s)
	if !ok || !r.IsInt() {
		return errors.New("expected an integer")
	}
	n := r.Num()
	if elem.CanInt() {
		if !n.IsInt64() || elem.OverflowInt(n.Int64()) {
			return strconv.ErrRange
		}
		elem.SetInt(n.Int64())
		return nil
	}
	if !n.IsUint64() || elem.OverflowUint(n.Uint64()) {
		return strconv.ErrRange
	}
	elem.SetUint(n.Uint64())
	return nil
}

func unmarshalInput(raw json.RawMessage, dst any, unmarshalers *jsonv2.Unmarshalers) error {
	err := jsonv2.Unmarshal(
		raw, dst,
		json.DefaultOptionsV1(),
		json.ReportErrorsWithLegacySemantics(false),
		jsontext.AllowDuplicateNames(false),
		jsontext.AllowInvalidUTF8(false),
		jsonv2.WithUnmarshalers(unmarshalers),
	)
	if err == nil {
		return nil
	}
	if se, ok := errors.AsType[*jsonv2.SemanticError](err); ok {
		reason := "invalid value"
		if errors.Is(se.Err, strconv.ErrRange) {
			reason = "value out of range"
		} else if _, nested := errors.AsType[*jsonv2.SemanticError](se.Err); se.Err != nil && !nested {
			reason = se.Err.Error()
		}
		return fmt.Errorf("at %s: %s", cmp.Or(string(se.JSONPointer), "/"), reason)
	}
	if syn, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		return fmt.Errorf("at %s: %v", syn.JSONPointer, syn.Err)
	}
	return errors.New("invalid JSON input")
}

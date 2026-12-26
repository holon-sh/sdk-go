package holon

import (
	"bytes"
	"cmp"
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
	strictschema "github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	supportedConstraintTags = "min, max, minLength, maxLength, pattern, format, minItems, maxItems, enum, accept, maxSize"
	maxExactJSONInt         = 1 << 53
)

var (
	// structTagPairRe matches the key:"value" pair a struct tag starts with, by the grammar of [reflect.StructTag].
	structTagPairRe = regexp.MustCompile(`(?s)^ *([^\x00-\x20\x7f:"]+):"(?:[^"\\]|\\.)*"`)
	// constraintTags maps lowercase constraint tag names to their exact casing, or "" if unsupported.
	constraintTags = map[string]string{
		"min": "min", "max": "max", "minlength": "minLength", "maxlength": "maxLength",
		"pattern": "pattern", "format": "format", "minitems": "minItems", "maxitems": "maxItems",
		"enum": "enum", "accept": "accept", "maxsize": "maxSize",
		"minimum": "", "maximum": "", "exclusiveminimum": "", "exclusivemaximum": "",
		"multipleof": "", "regex": "", "regexp": "", "uniqueitems": "",
		"minproperties": "", "maxproperties": "", "default": "", "const": "",
	}
	validFormats = []string{
		"date-time", "date", "time", "duration", "email",
		"hostname", "ipv4", "ipv6", "uri", "uri-reference", "uuid",
	}
	noInputSchemaJSON = json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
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

func inputSchema[In any](toolName string) (any, func(json.RawMessage) error, error) {
	where := toolName + " input"
	var schema any = noInputSchemaJSON
	if rt := reflect.TypeFor[In](); rt != reflect.TypeFor[NoInput]() {
		if rt.Kind() != reflect.Struct {
			return nil, nil, fmt.Errorf("holon: %s must be a concrete struct type (got %v)", where, rt)
		}
		s, err := buildSchema[In](where, false)
		if err != nil {
			return nil, nil, err
		}
		if s.Type != "object" {
			return nil, nil, fmt.Errorf("holon: %s must be a concrete struct type (got %v)", where, rt)
		}
		schema = s
	}
	validate, err := compileSchema(schema, where, "holon://"+toolName+"/in.json")
	return schema, validate, err
}

func outputOf[Out any](toolName string, cfg config) (output, error) {
	if cfg.contentType != nil && cfg.contentType != reflect.TypeFor[Out]() {
		return output{}, fmt.Errorf("holon: %s WithContent expects %v, got %v", toolName, reflect.TypeFor[Out](), cfg.contentType)
	}
	switch reflect.TypeFor[Out]() {
	case reflect.TypeFor[NoOutput]():
		return output{kind: "void", content: cfg.contentFn}, nil
	case reflect.TypeFor[file.File]():
		return output{kind: "file", content: cfg.contentFn}, nil
	}
	where, kind := toolName+" output", "object"
	schema, err := buildSchema[Out](where, true)
	if err != nil {
		return output{}, err
	}
	if schema.Type != "object" {
		kind, schema = "value", &jsonschema.Schema{
			Type:                 "object",
			Properties:           map[string]*jsonschema.Schema{"result": schema},
			Required:             []string{"result"},
			AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
		}
	}
	validate, err := compileSchema(schema, where, "holon://"+toolName+"/out.json")
	return output{kind, schema, validate, cfg.contentFn}, err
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
	if deref(rt).Kind() == reflect.Struct && (schema.Type == "object" || slices.Contains(schema.Types, "object")) && len(schema.Properties) == 0 {
		return nil, fmt.Errorf("holon: %s struct %v has no exported JSON fields; use holon.NoInput or holon.NoOutput for empty shapes", where, rt)
	}
	return schema, nil
}

func enrichType(rt reflect.Type, schema *jsonschema.Schema, where string, isOutput bool) error {
	pointer := rt.Kind() == reflect.Pointer
	rt = deref(rt)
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
		return fmt.Errorf("holon: %s: %v writes its own JSON, which its schema can't describe; use a plain type or json.RawMessage", where, rt)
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
			name, opts, _ := strings.Cut(sf.Tag.Get("json"), ",")
			name = cmp.Or(name, sf.Name)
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

func isText(rt reflect.Type) bool {
	pointer := reflect.PointerTo(rt)
	return rt.Kind() == reflect.String && rt != reflect.TypeFor[json.Number]() ||
		rt.Kind() == reflect.Slice && rt.Elem() == reflect.TypeFor[byte]() ||
		pointer.Implements(reflect.TypeFor[encoding.TextMarshaler]()) && !pointer.Implements(reflect.TypeFor[json.Marshaler]())
}

func applyFieldTags(sf reflect.StructField, prop *jsonschema.Schema, where string, isOutput bool) error {
	rest := string(sf.Tag)
	for pair := structTagPairRe.FindStringSubmatch(rest); pair != nil; pair = structTagPairRe.FindStringSubmatch(rest) {
		if canonical, known := constraintTags[strings.ToLower(pair[1])]; known && pair[1] != canonical {
			return fmt.Errorf("holon: %s uses unknown constraint tag %q (supported: %s)", where, pair[1], supportedConstraintTags)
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

	if err := applyNumBounds(sf, prop, where, isNum, isInt); err != nil {
		return err
	}
	if err := applyIntBounds(sf, "minLength", "maxLength", "strings", where, isStr, &prop.MinLength, &prop.MaxLength); err != nil {
		return err
	}
	if err := applyIntBounds(sf, "minItems", "maxItems", "slices", where, isSlice, &prop.MinItems, &prop.MaxItems); err != nil {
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

func applyNumBounds(sf reflect.StructField, prop *jsonschema.Schema, where string, isNum, isInt bool) error {
	for _, b := range []struct {
		key  string
		dst  **float64
		bad  int
		verb string
	}{
		{"min", &prop.Minimum, -1, "is below type minimum"},
		{"max", &prop.Maximum, 1, "exceeds type maximum"},
	} {
		v, ok := sf.Tag.Lookup(b.key)
		if !ok {
			continue
		}
		if !isNum {
			return fmt.Errorf("holon: %s tag `%s` applies only to numbers", where, b.key)
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("holon: %s invalid `%s` %q", where, b.key, v)
		}
		if isInt && !withinExactIntRange(v, n) {
			return fmt.Errorf("holon: %s `%s` %q exceeds exact integer range [-%d, %d]", where, b.key, v, maxExactJSONInt, maxExactJSONInt)
		}
		if *b.dst != nil && cmp.Compare(n, **b.dst) == b.bad {
			return fmt.Errorf("holon: %s `%s` (%v) %s (%v)", where, b.key, n, b.verb, **b.dst)
		}
		*b.dst = &n
	}
	if prop.Minimum != nil && prop.Maximum != nil && *prop.Minimum > *prop.Maximum {
		return fmt.Errorf("holon: %s contradictory bounds min (%v) > max (%v)", where, *prop.Minimum, *prop.Maximum)
	}
	return nil
}

func withinExactIntRange(raw string, parsed float64) bool {
	if abs := math.Abs(parsed); abs != maxExactJSONInt {
		return abs < maxExactJSONInt
	}
	r, ok := new(big.Rat).SetString(raw)
	return ok && r.Abs(r).Cmp(big.NewRat(maxExactJSONInt, 1)) <= 0
}

func applyIntBounds(sf reflect.StructField, minKey, maxKey, kind, where string, allowed bool, minDst, maxDst **int) error {
	for _, pair := range []struct {
		key string
		dst **int
	}{{minKey, minDst}, {maxKey, maxDst}} {
		v, ok := sf.Tag.Lookup(pair.key)
		if !ok {
			continue
		}
		if !allowed {
			return fmt.Errorf("holon: %s tag `%s` applies only to %s", where, pair.key, kind)
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("holon: %s invalid `%s` %q", where, pair.key, v)
		}
		*pair.dst = &n
	}
	if *minDst != nil && *maxDst != nil && **minDst > **maxDst {
		return fmt.Errorf("holon: %s contradictory bounds %s (%d) > %s (%d)", where, minKey, **minDst, maxKey, **maxDst)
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
	if isOutput && slices.Contains(prop.Types, "null") {
		values = append(values, nil)
	}
	prop.Enum = values
	return nil
}

var (
	errNotAnInteger = errors.New("expected an integer")

	inputUnmarshalers = jsonv2.JoinUnmarshalers(
		jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, dst *time.Time) error {
			if d.PeekKind() != '"' {
				return errors.ErrUnsupported
			}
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
)

func unmarshalJSONInteger(s string, elem reflect.Value) error {
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.ParseInt(s[i+1:], 10, 64)
		if err != nil || exp < -int64(len(s)) || exp > int64(len(s))+20 {
			switch {
			case strings.Trim(s[:i], "-0.") == "":
				s = "0"
			case strings.HasPrefix(s[i+1:], "-"):
				return errNotAnInteger
			default:
				return strconv.ErrRange
			}
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || !r.IsInt() {
		return errNotAnInteger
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
		if syn.JSONPointer != "" {
			return fmt.Errorf("at %s: %v", syn.JSONPointer, syn.Err)
		}
		return syn.Err
	}
	return errors.New("invalid JSON input")
}

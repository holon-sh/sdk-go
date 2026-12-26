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

var (
	// structTagPairRe matches the key:"value" pair a struct tag starts with, by the grammar of [reflect.StructTag].
	structTagPairRe           = regexp.MustCompile(`(?s)^ *([^\x00-\x20\x7f:"]+):"(?:[^"\\]|\\.)*"`)
	supportedConstraintTags   = []string{"min", "max", "minLength", "maxLength", "pattern", "format", "minItems", "maxItems", "enum", "accept", "maxSize"}
	unsupportedConstraintTags = map[string]bool{
		"minimum":          true,
		"maximum":          true,
		"exclusiveminimum": true,
		"exclusivemaximum": true,
		"multipleof":       true,
		"regex":            true,
		"regexp":           true,
		"uniqueitems":      true,
		"minproperties":    true,
		"maxproperties":    true,
		"default":          true,
		"const":            true,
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

func inputSchema[In any](toolName string) (any, func(json.RawMessage) error, error) {
	where := toolName + " input"
	var schema any = noInputSchemaJSON
	if reflect.TypeFor[In]() != reflect.TypeFor[NoInput]() {
		var err error
		if schema, err = buildStructSchema[In](where, false); err != nil {
			return nil, nil, err
		}
	}
	validate, err := compileSchema(schema, where, "holon://"+toolName+"/in.json")
	return schema, validate, err
}

func outputSchema[Out any](toolName string) (string, any, func(json.RawMessage) error, error) {
	switch reflect.TypeFor[Out]() {
	case reflect.TypeFor[NoOutput]():
		return "void", nil, nil, nil
	case reflect.TypeFor[file.File]():
		return "file", nil, nil, nil
	}
	where := toolName + " output"
	kind := "object"
	schema, err := buildSchema[Out](where, true)
	if err != nil {
		return "", nil, nil, err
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
	return kind, schema, validate, err
}

func buildStructSchema[T any](where string, isOutput bool) (*jsonschema.Schema, error) {
	rt := reflect.TypeFor[T]()
	if rt.Kind() != reflect.Struct {
		return nil, fmt.Errorf("holon: %s must be a concrete struct type (got %v)", where, rt)
	}
	schema, err := buildSchema[T](where, isOutput)
	if err != nil {
		return nil, err
	}
	if schema.Type != "object" {
		return nil, fmt.Errorf("holon: %s must be a concrete struct type (got %v)", where, rt)
	}
	return schema, nil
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
	if schema.Type == "object" {
		schema.Title = "" // a generated client names this type after the function
	}
	elem := rt
	for elem.Kind() == reflect.Pointer {
		elem = elem.Elem()
	}
	if elem.Kind() == reflect.Struct && (schema.Type == "object" || slices.Contains(schema.Types, "object")) && len(schema.Properties) == 0 {
		return nil, fmt.Errorf("holon: %s struct %v has no exported JSON fields; use holon.NoInput or holon.NoOutput for empty shapes", where, rt)
	}
	return schema, nil
}

func enrichType(rt reflect.Type, schema *jsonschema.Schema, where string, isOutput bool) error {
	pointer := rt.Kind() == reflect.Pointer
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt == reflect.TypeFor[Cursor]() && schema.Description == "" {
		schema.Description = "The id of the last row the caller has"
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
		return fmt.Errorf("holon: %s: %v writes its own JSON, which its schema can't describe; use a plain type or json.RawMessage", where, rt)
	}
	switch rt.Kind() {
	case reflect.Int:
		schema.Minimum, schema.Maximum = new(float64(math.MinInt)), new(float64(math.MaxInt))
	case reflect.Int64:
		schema.Minimum, schema.Maximum = new(float64(math.MinInt64)), new(float64(math.MaxInt64))
	case reflect.Uint:
		schema.Maximum = new(float64(math.MaxUint))
	case reflect.Uint64:
		schema.Maximum = new(float64(math.MaxUint64))
	case reflect.Uintptr:
		schema.Maximum = new(float64(^uintptr(0)))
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
		schema.Title = rt.Name() // generated clients name the type after it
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
			if err := enrichType(sf.Type, prop, where+"."+name, isOutput); err != nil {
				return err
			}
			if err := applyFieldTags(sf, prop, where+"."+name); err != nil {
				return err
			}
			// A nil pointer in a result is written as null, which its enum must list too.
			if isOutput && prop.Enum != nil && slices.Contains(prop.Types, "null") {
				prop.Enum = append(prop.Enum, nil)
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

func applyFieldTags(sf reflect.StructField, prop *jsonschema.Schema, where string) error {
	for _, key := range structTagKeys(sf.Tag) {
		if isUnsupportedConstraintTag(key) {
			return fmt.Errorf("holon: %s uses unknown constraint tag %q (supported: %s)", where, key, strings.Join(supportedConstraintTags, ", "))
		}
	}
	if err := applyFileTags(sf, prop, where); err != nil {
		return err
	}
	ft := sf.Type
	for ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	isStr := isText(ft) || ft == reflect.TypeFor[time.Time]()
	isInt := !isStr && ft.Kind() >= reflect.Int && ft.Kind() <= reflect.Uint64
	isNum := isInt || !isStr && (ft.Kind() == reflect.Float32 || ft.Kind() == reflect.Float64)
	isSlice := !isStr && (ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array) && ft != reflect.TypeFor[json.RawMessage]()

	if n, ok, err := parseFloatTag(sf, "min", where, isNum, isInt); err != nil {
		return err
	} else if ok {
		if prop.Minimum != nil && n < *prop.Minimum {
			return fmt.Errorf("holon: %s `min` (%v) is below type minimum (%v)", where, n, *prop.Minimum)
		}
		prop.Minimum = &n
	}
	if n, ok, err := parseFloatTag(sf, "max", where, isNum, isInt); err != nil {
		return err
	} else if ok {
		if prop.Maximum != nil && n > *prop.Maximum {
			return fmt.Errorf("holon: %s `max` (%v) exceeds type maximum (%v)", where, n, *prop.Maximum)
		}
		prop.Maximum = &n
	}
	if prop.Minimum != nil && prop.Maximum != nil && *prop.Minimum > *prop.Maximum {
		return fmt.Errorf("holon: %s contradictory bounds min (%v) > max (%v)", where, *prop.Minimum, *prop.Maximum)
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
	if err := applyEnumTag(sf, ft, prop, where); err != nil {
		return err
	}
	return nil
}

const maxExactJSONInt = 1 << 53

func parseFloatTag(sf reflect.StructField, key, where string, allowed, isInt bool) (float64, bool, error) {
	v, ok := sf.Tag.Lookup(key)
	if !ok {
		return 0, false, nil
	}
	if !allowed {
		return 0, false, fmt.Errorf("holon: %s tag `%s` applies only to numbers", where, key)
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false, fmt.Errorf("holon: %s invalid `%s` %q", where, key, v)
	}
	if isInt && !withinExactIntRange(v, n) {
		return 0, false, fmt.Errorf("holon: %s `%s` %q exceeds exact integer range [-%d, %d]", where, key, v, maxExactJSONInt, maxExactJSONInt)
	}
	return n, true, nil
}

func withinExactIntRange(raw string, parsed float64) bool {
	abs := math.Abs(parsed)
	if abs < maxExactJSONInt {
		return true
	}
	if abs > maxExactJSONInt {
		return false
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok {
		return false
	}
	return r.Cmp(big.NewRat(-maxExactJSONInt, 1)) >= 0 && r.Cmp(big.NewRat(maxExactJSONInt, 1)) <= 0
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

func applyEnumTag(sf reflect.StructField, ft reflect.Type, prop *jsonschema.Schema, where string) error {
	v, ok := sf.Tag.Lookup("enum")
	if !ok {
		return nil
	}
	isString := ft.Kind() == reflect.String && ft != reflect.TypeFor[json.Number]()
	isInt := !isText(ft) && ft.Kind() >= reflect.Int && ft.Kind() <= reflect.Uint64
	if !isString && !isInt {
		return fmt.Errorf("holon: %s tag `enum` applies only to strings and integers", where)
	}
	if v == "" {
		return fmt.Errorf("holon: %s empty `enum`", where)
	}
	parts := strings.Split(v, ",")
	values := make([]any, 0, len(parts))
	seen := make(map[any]bool, len(parts))
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("holon: %s empty value in `enum` %q", where, v)
		}
		var val any
		switch {
		case isString:
			val = part
		case ft.Kind() <= reflect.Int64:
			n, err := strconv.ParseInt(part, 10, ft.Bits())
			if err != nil {
				return fmt.Errorf("holon: %s invalid `enum` value %q", where, part)
			}
			val = n
		default:
			n, err := strconv.ParseUint(part, 10, ft.Bits())
			if err != nil {
				return fmt.Errorf("holon: %s invalid `enum` value %q", where, part)
			}
			val = n
		}
		if seen[val] {
			return fmt.Errorf("holon: %s duplicate `enum` value %q", where, part)
		}
		seen[val] = true
		values = append(values, val)
	}
	prop.Enum = values
	return nil
}

func isUnsupportedConstraintTag(key string) bool {
	if slices.Contains(supportedConstraintTags, key) {
		return false
	}
	if unsupportedConstraintTags[strings.ToLower(key)] {
		return true
	}
	return slices.ContainsFunc(supportedConstraintTags, func(s string) bool {
		return strings.EqualFold(s, key)
	})
}

func structTagKeys(tag reflect.StructTag) []string {
	var keys []string
	rest := string(tag)
	for {
		pair := structTagPairRe.FindStringSubmatch(rest)
		if pair == nil {
			return keys
		}
		keys = append(keys, pair[1])
		rest = rest[len(pair[0]):]
	}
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
			case err == nil && exp < 0 || strings.HasPrefix(s[i+1:], "-"):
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
		switch {
		case errors.Is(se.Err, strconv.ErrRange):
			reason = "value out of range"
		case se.Err != nil:
			if _, nested := errors.AsType[*jsonv2.SemanticError](se.Err); !nested {
				reason = se.Err.Error()
			}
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

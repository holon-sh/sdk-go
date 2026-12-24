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
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	strictschema "github.com/santhosh-tekuri/jsonschema/v6"
)

var (
	misspelledTags = []string{"minimum", "maximum", "minlength", "maxlength", "regex", "regexp", "minitems", "maxitems"}
	validFormats   = []string{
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
		derived, err := buildStructSchema[In](where)
		if err != nil {
			return nil, nil, err
		}
		schema = derived
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, nil, fmt.Errorf("holon: %s marshal schema: %w", where, err)
	}
	validate, err := compileStrictValidator(raw, "holon://"+toolName+"/in.json")
	if err != nil {
		return nil, nil, fmt.Errorf("holon: %s compile schema: %w", where, err)
	}
	return schema, validate, nil
}

func outputSchema[Out any](toolName string) (kind string, schema any, err error) {
	switch reflect.TypeFor[Out]() {
	case reflect.TypeFor[NoOutput]():
		return "void", nil, nil
	case reflect.TypeFor[string]():
		return "text", nil, nil
	}
	derived, err := buildStructSchema[Out](toolName + " output")
	return "object", derived, err
}

func buildStructSchema[T any](where string) (*jsonschema.Schema, error) {
	rt := reflect.TypeFor[T]()
	if rt.Kind() != reflect.Struct {
		return nil, fmt.Errorf("holon: %s must be a concrete struct type (got %v)", where, rt)
	}
	schema, err := jsonschema.For[T](defaultForOptions)
	if err != nil {
		return nil, fmt.Errorf("holon: %s schema error: %w", where, err)
	}
	if len(schema.Properties) == 0 {
		return nil, fmt.Errorf("holon: %s struct %v has no exported JSON fields; use holon.NoInput or holon.NoOutput for empty shapes", where, rt)
	}
	if err := enrichType(rt, schema, where); err != nil {
		return nil, err
	}
	return schema, nil
}

func enrichType(rt reflect.Type, schema *jsonschema.Schema, where string) error {
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	switch {
	case defaultForOptions.TypeSchemas[rt] != nil:
		if schema != nil && slices.Equal(schema.Types, []string{"null"}) {
			schema.Types = nil
		}
		return nil
	case isText(rt):
		text := jsonschema.Schema{Type: "string", Description: schema.Description}
		if schema.Type == "" {
			text.Type, text.Types = "", []string{"null", "string"}
		}
		*schema = text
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
		schema.Minimum, schema.Maximum = new(float64(0)), new(float64(math.MaxUint))
	case reflect.Uint64:
		schema.Minimum, schema.Maximum = new(float64(0)), new(float64(math.MaxUint64))
	case reflect.Uintptr:
		schema.Minimum, schema.Maximum = new(float64(0)), new(float64(^uintptr(0)))
	case reflect.Interface:
		return fmt.Errorf("holon: %s uses untyped interface %v; name a concrete type or json.RawMessage", where, rt)
	case reflect.Map:
		if rt.Key().Kind() != reflect.String {
			return fmt.Errorf("holon: %s uses map key type %v; use string keys", where, rt.Key())
		}
		return enrichType(rt.Elem(), schema.AdditionalProperties, where+"[*]")
	case reflect.Slice, reflect.Array:
		return enrichType(rt.Elem(), schema.Items, where+"[]")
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
			if err := enrichType(sf.Type, prop, where+"."+name); err != nil {
				return err
			}
			if err := applyFieldTags(sf, prop, where+"."+name); err != nil {
				return err
			}
		}
	}
	return nil
}

func isText(rt reflect.Type) bool {
	pointer := reflect.PointerTo(rt)
	return rt.Kind() == reflect.String && rt != reflect.TypeFor[json.Number]() ||
		rt == reflect.TypeFor[[]byte]() ||
		pointer.Implements(reflect.TypeFor[encoding.TextMarshaler]()) && !pointer.Implements(reflect.TypeFor[json.Marshaler]())
}

func applyFieldTags(sf reflect.StructField, prop *jsonschema.Schema, where string) error {
	for _, bad := range misspelledTags {
		if _, ok := sf.Tag.Lookup(bad); ok {
			return fmt.Errorf("holon: %s uses unknown constraint tag %q (supported: min, max, minLength, maxLength, pattern, format, minItems, maxItems)", where, bad)
		}
	}
	ft := sf.Type
	for ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	isStr := isText(ft) || ft == reflect.TypeFor[time.Time]()
	isNum := !isStr && ((ft.Kind() >= reflect.Int && ft.Kind() <= reflect.Uint64) || ft.Kind() == reflect.Float32 || ft.Kind() == reflect.Float64)
	isSlice := !isStr && (ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array) && ft != reflect.TypeFor[json.RawMessage]()

	if n, ok, err := parseFloatTag(sf, "min", where, isNum); err != nil {
		return err
	} else if ok {
		if prop.Minimum != nil && n < *prop.Minimum {
			return fmt.Errorf("holon: %s `min` (%v) is below type minimum (%v)", where, n, *prop.Minimum)
		}
		prop.Minimum = &n
	}
	if n, ok, err := parseFloatTag(sf, "max", where, isNum); err != nil {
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
	return nil
}

func parseFloatTag(sf reflect.StructField, key, where string, allowed bool) (float64, bool, error) {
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
	return n, true, nil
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

func compileStrictValidator(schemaJSON []byte, uri string) (func(json.RawMessage) error, error) {
	doc, err := strictschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, err
	}
	c := strictschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource(uri, doc); err != nil {
		return nil, err
	}
	compiled, err := c.Compile(uri)
	if err != nil {
		return nil, err
	}
	return func(raw json.RawMessage) error {
		val, err := strictschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return err
		}
		return compiled.Validate(val)
	}, nil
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
			rv := reflect.ValueOf(dst)
			if rv.Kind() != reflect.Pointer || rv.IsNil() {
				return errors.ErrUnsupported
			}
			elem := rv.Elem()
			kind := elem.Kind()
			signed := kind >= reflect.Int && kind <= reflect.Int64
			unsigned := kind >= reflect.Uint && kind <= reflect.Uintptr
			if !signed && !unsigned {
				return errors.ErrUnsupported
			}
			tok, err := d.ReadToken()
			if err != nil {
				return err
			}
			bits := elem.Type().Bits()
			if signed {
				n, err := parseJSONInt(tok.String(), bits)
				if err != nil {
					return err
				}
				elem.SetInt(n)
				return nil
			}
			u, err := parseJSONUint(tok.String(), bits)
			if err != nil {
				return err
			}
			elem.SetUint(u)
			return nil
		}),
	)
)

func unmarshalInput(raw json.RawMessage, dst any) error {
	err := jsonv2.Unmarshal(
		raw, dst,
		json.DefaultOptionsV1(),
		json.ReportErrorsWithLegacySemantics(false),
		jsontext.AllowDuplicateNames(false),
		jsonv2.WithUnmarshalers(inputUnmarshalers),
	)
	if err != nil {
		return errors.New(formatUnmarshalError(err))
	}
	return nil
}

func formatUnmarshalError(err error) string {
	if se, ok := errors.AsType[*jsonv2.SemanticError](err); ok {
		where := cmp.Or(string(se.JSONPointer), "/")
		reason := "invalid value"
		switch {
		case errors.Is(se.Err, strconv.ErrRange):
			reason = "value out of range"
		case errors.Is(se.Err, errNotAnInteger):
			reason = errNotAnInteger.Error()
		case se.Err != nil:
			if _, nested := errors.AsType[*jsonv2.SemanticError](se.Err); !nested {
				reason = se.Err.Error()
			}
		}
		return fmt.Sprintf("at %s: %s", where, reason)
	}
	if syn, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		if syn.JSONPointer != "" {
			return fmt.Sprintf("at %s: %v", syn.JSONPointer, syn.Err)
		}
		return syn.Err.Error()
	}
	return "invalid JSON input"
}

func parseJSONInt(raw string, bits int) (int64, error) {
	dec, err := normalizeJSONInteger(raw)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(dec, 10, bits)
}

func parseJSONUint(raw string, bits int) (uint64, error) {
	dec, err := normalizeJSONInteger(raw)
	if err != nil {
		return 0, err
	}
	if strings.HasPrefix(dec, "-") {
		return 0, strconv.ErrRange
	}
	return strconv.ParseUint(dec, 10, bits)
}

func normalizeJSONInteger(raw string) (string, error) {
	if !strings.ContainsAny(raw, ".eE") {
		if raw == "-0" {
			return "0", nil
		}
		return raw, nil
	}
	s := raw
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	mantissa := s
	expStr := ""
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissa, expStr = s[:i], s[i+1:]
	}
	intPart, fracPart, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(intPart+fracPart, "0")
	if digits == "" {
		return "0", nil
	}
	var exp int64
	if expStr != "" {
		parsed, err := strconv.ParseInt(expStr, 10, 64)
		if err != nil {
			if strings.HasPrefix(expStr, "-") {
				return "", errNotAnInteger
			}
			return "", strconv.ErrRange
		}
		exp = parsed
	}
	maxShift := int64(len(raw))
	if exp < -maxShift {
		return "", errNotAnInteger
	}
	if exp > maxShift+20 {
		return "", strconv.ErrRange
	}
	trimmed := strings.TrimRight(digits, "0")
	exp += int64(len(digits)-len(trimmed)) - int64(len(fracPart))
	if exp < 0 {
		return "", errNotAnInteger
	}
	if int64(len(trimmed))+exp > 20 {
		return "", strconv.ErrRange
	}
	var buf [21]byte
	n := 0
	if neg {
		buf[n] = '-'
		n++
	}
	n += copy(buf[n:], trimmed)
	for range exp {
		buf[n] = '0'
		n++
	}
	return string(buf[:n]), nil
}

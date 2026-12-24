package holon

import (
	"bytes"
	"cmp"
	"encoding"
	"encoding/json"
	jsonv2 "encoding/json/v2"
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
	jsonWriters       = []reflect.Type{reflect.TypeFor[jsonv2.Marshaler](), reflect.TypeFor[jsonv2.MarshalerTo]()}
	jsonReaders       = []reflect.Type{reflect.TypeFor[jsonv2.Unmarshaler](), reflect.TypeFor[jsonv2.UnmarshalerFrom]()}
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
		derived, err := buildStructSchema[In](where, slices.Concat(jsonWriters, jsonReaders))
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
	derived, err := buildStructSchema[Out](toolName+" output", jsonWriters)
	return "object", derived, err
}

// buildStructSchema derives the schema of T. It refuses types that implement any of ownJSON, whose methods replace the
// JSON that the schema describes. An output is only written, so it may hold types that check what they read, as
// [Binding] does.
func buildStructSchema[T any](where string, ownJSON []reflect.Type) (*jsonschema.Schema, error) {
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
	if err := enrichType(rt, schema, where, ownJSON); err != nil {
		return nil, err
	}
	return schema, nil
}

func enrichType(rt reflect.Type, schema *jsonschema.Schema, where string, ownJSON []reflect.Type) error {
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	switch {
	case defaultForOptions.TypeSchemas[rt] != nil:
		if schema != nil && slices.Equal(schema.Types, []string{"null"}) {
			schema.Types = nil
		}
		return nil
	case implementsAny(rt, ownJSON):
		return fmt.Errorf("holon: %s: %v reads or writes its own JSON, which its schema can't describe; use a plain type or json.RawMessage", where, rt)
	case isText(rt):
		text := jsonschema.Schema{Type: "string", Description: schema.Description}
		if schema.Type == "" {
			text.Type, text.Types = "", []string{"null", "string"}
		}
		*schema = text
		return nil
	}
	switch rt.Kind() {
	case reflect.Interface:
		return fmt.Errorf("holon: %s uses untyped interface %v; name a concrete type or json.RawMessage", where, rt)
	case reflect.Map:
		return enrichType(rt.Elem(), schema.AdditionalProperties, where+"[*]", ownJSON)
	case reflect.Slice, reflect.Array:
		return enrichType(rt.Elem(), schema.Items, where+"[]", ownJSON)
	case reflect.Struct:
		for _, sf := range reflect.VisibleFields(rt) {
			name, options, _ := strings.Cut(sf.Tag.Get("json"), ",")
			name = cmp.Or(name, sf.Name)
			prop := schema.Properties[name]
			if prop == nil || !sf.IsExported() {
				continue
			}
			if slices.Contains(strings.Split(options, ","), "string") {
				return fmt.Errorf("holon: %s uses the `string` JSON option, which its schema can't describe; remove it or use a string type", where+"."+name)
			}
			if err := enrichType(sf.Type, prop, where+"."+name, ownJSON); err != nil {
				return err
			}
			if err := applyFieldTags(sf, prop, where+"."+name); err != nil {
				return err
			}
		}
	}
	return nil
}

func implementsAny(rt reflect.Type, interfaces []reflect.Type) bool {
	return slices.ContainsFunc(interfaces, reflect.PointerTo(rt).Implements)
}

// isText reports whether rt is written as a JSON string. JSON methods take precedence over text methods, and a slice of
// bytes is base64 unless the bytes have methods of their own.
func isText(rt reflect.Type) bool {
	return !implementsAny(rt, jsonWriters) && (rt.Kind() == reflect.String ||
		rt.Kind() == reflect.Slice && rt.Elem().Kind() == reflect.Uint8 &&
			!implementsAny(rt.Elem(), jsonWriters) && !isText(rt.Elem()) ||
		reflect.PointerTo(rt).Implements(reflect.TypeFor[encoding.TextMarshaler]()))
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

	low, ok, err := parseFloatTag(sf, "min", where, isNum)
	if err != nil {
		return err
	}
	if ok {
		if prop.Minimum != nil && low < *prop.Minimum {
			return fmt.Errorf("holon: %s `min` (%v) is below type minimum (%v)", where, low, *prop.Minimum)
		}
		prop.Minimum = &low
	}
	high, ok, err := parseFloatTag(sf, "max", where, isNum)
	if err != nil {
		return err
	}
	if ok {
		if prop.Maximum != nil && high > *prop.Maximum {
			return fmt.Errorf("holon: %s `max` (%v) exceeds type maximum (%v)", where, high, *prop.Maximum)
		}
		prop.Maximum = &high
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

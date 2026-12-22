package holon

import (
	"bytes"
	"encoding/json"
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
	knownConstraintTags = []string{"min", "max", "minLength", "maxLength", "pattern", "format", "minItems", "maxItems"}
	misspelledTags      = []string{"minimum", "maximum", "minlength", "maxlength", "regex", "regexp", "minitems", "maxitems"}
	validFormats        = []string{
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

// BuildInputSchema derives a strict JSON Schema 2020-12 for In and returns the schema alongside
// a compiled wire validator with format assertion enabled.
func BuildInputSchema[In any](toolName string) (any, func(json.RawMessage) error, error) {
	where := toolName + " input"
	var (
		schema any = noInputSchemaJSON
		raw    []byte
	)
	if reflect.TypeFor[In]() == reflect.TypeFor[NoInput]() {
		raw = noInputSchemaJSON
	} else {
		s, err := buildStructSchema[In](where)
		if err != nil {
			return nil, nil, err
		}
		if raw, err = json.Marshal(s); err != nil {
			return nil, nil, fmt.Errorf("holon: %s marshal schema: %w", where, err)
		}
		schema = s
	}
	validate, err := compileStrictValidator(raw, "holon://"+toolName+"/in.json")
	if err != nil {
		return nil, nil, fmt.Errorf("holon: %s compile schema: %w", where, err)
	}
	return schema, validate, nil
}

// BuildOutputSchema determines the output kind ("object", "text", or "void") and optional JSON Schema for Out.
func BuildOutputSchema[Out any](toolName string) (kind string, schema any, err error) {
	switch reflect.TypeFor[Out]() {
	case reflect.TypeFor[NoOutput](), reflect.TypeFor[struct{}]():
		return "void", nil, nil
	case reflect.TypeFor[string]():
		return "text", nil, nil
	default:
		s, err := buildStructSchema[Out](toolName + " output")
		if err != nil {
			return "", nil, err
		}
		return "object", s, nil
	}
}

func buildStructSchema[T any](where string) (*jsonschema.Schema, error) {
	rt := reflect.TypeFor[T]()
	if rt == nil || rt.Kind() != reflect.Struct {
		return nil, fmt.Errorf("holon: %s must be a concrete struct type (got %v)", where, rt)
	}
	if rt == reflect.TypeFor[time.Time]() {
		return nil, fmt.Errorf("holon: %s must be an object struct, not time.Time", where)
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
	if rt == reflect.TypeFor[json.RawMessage]() || rt == reflect.TypeFor[time.Time]() {
		return nil
	}
	switch rt.Kind() {
	case reflect.Interface:
		return fmt.Errorf("holon: %s uses untyped interface %v; name a concrete type or json.RawMessage", where, rt)
	case reflect.Map:
		var sub *jsonschema.Schema
		if schema != nil {
			sub = schema.AdditionalProperties
		}
		return enrichType(rt.Elem(), sub, where+"[*]")
	case reflect.Slice, reflect.Array:
		var sub *jsonschema.Schema
		if schema != nil {
			sub = schema.Items
		}
		return enrichType(rt.Elem(), sub, where+"[]")
	case reflect.Struct:
		if schema == nil {
			return nil
		}
		for _, sf := range reflect.VisibleFields(rt) {
			if sf.Anonymous || !sf.IsExported() {
				continue
			}
			jsonName := sf.Name
			if tag := sf.Tag.Get("json"); tag != "" {
				if tag == "-" {
					continue
				}
				if name, _, _ := strings.Cut(tag, ","); name != "" {
					jsonName = name
				}
			}
			prop := schema.Properties[jsonName]
			if prop == nil {
				continue
			}
			fieldWhere := where + "." + jsonName
			if err := applyFieldTags(sf, prop, fieldWhere); err != nil {
				return err
			}
			if err := enrichType(sf.Type, prop, fieldWhere); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyFieldTags(sf reflect.StructField, prop *jsonschema.Schema, where string) error {
	for _, bad := range misspelledTags {
		if _, ok := sf.Tag.Lookup(bad); ok {
			return fmt.Errorf("holon: %s uses unknown constraint tag %q (supported: %s)", where, bad, strings.Join(knownConstraintTags, ", "))
		}
	}
	ft := sf.Type
	for ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	isNum := (ft.Kind() >= reflect.Int && ft.Kind() <= reflect.Uint64) || ft.Kind() == reflect.Float32 || ft.Kind() == reflect.Float64
	isStr := ft.Kind() == reflect.String || ft == reflect.TypeFor[time.Time]()
	isSlice := (ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array) && ft != reflect.TypeFor[json.RawMessage]()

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
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			trimmed = []byte("{}")
		}
		val, err := strictschema.UnmarshalJSON(bytes.NewReader(trimmed))
		if err != nil {
			return err
		}
		return compiled.Validate(val)
	}, nil
}

package schema

import (
	"encoding"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// schemaCache stores fully-built FieldSchemas keyed by reflect.Type.
// Because types and their struct tags are immutable in Go, the schema for a
// given reflect.Type is always identical — we only need to build it once.
var schemaCache sync.Map

// timeType is the reflect.Type for time.Time, used for automatic format detection.
var timeType = reflect.TypeOf(time.Time{})

// parseObjectSchema builds an ObjectSchema by inspecting the reflect.Type of a
// struct. It is called recursively for nested struct fields.
func parseObjectSchema(t reflect.Type, visiting map[reflect.Type]bool) (*ObjectSchema, error) {
	// Dereference pointer types.
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("goschema: expected struct, got %s", t.Kind())
	}

	obj := &ObjectSchema{Fields: make(map[string]FieldSchema)}

	// The blank identifier field `_ any` is a sentinel for struct-level metadata
	// (title, description). It is not a real field and must not be validated.
	for i := range t.NumField() {
		if f := t.Field(i); f.Name == "_" {
			if err := parseStructMetadata(obj, t, f); err != nil {
				return nil, err
			}
		}
	}

	layout := layoutOf(t)
	for _, f := range layout.fields {
		fs, err := buildFieldSchema(f.StructField, f.jsonName, visiting)
		if err != nil {
			return nil, fmt.Errorf("goschema: field %q: %w", f.Name, err)
		}
		obj.Fields[f.jsonName] = fs
	}

	for _, f := range layout.embedded {
		if _, err := parseTagOptions(f.Tag.Get("schema"), isKnownFieldKey); err != nil {
			return nil, fmt.Errorf("goschema: field %q: %w", f.Name, err)
		}
		if err := inheritDependentRequired(obj, f.Type); err != nil {
			return nil, err
		}
	}

	return obj, nil
}

// parseStructMetadata reads the tag of a sentinel field of struct t into obj.
func parseStructMetadata(obj *ObjectSchema, t reflect.Type, sentinel reflect.StructField) error {
	opts, err := parseTagOptions(sentinel.Tag.Get("schema"), isKnownStructKey)
	if err != nil {
		return fmt.Errorf("goschema: struct metadata of %s: %w", t, err)
	}
	for k, v := range opts {
		switch {
		case k == "title":
			obj.Title = v
		case k == "description":
			obj.Description = v
		case k == "additionalProperties":
			b := v == "true"
			obj.AdditionalProperties = &b
		case strings.HasPrefix(k, "dependentRequired:"):
			// dependentRequired:fieldA=fieldB|fieldC
			if obj.DependentRequired == nil {
				obj.DependentRequired = make(map[string][]string)
			}
			obj.DependentRequired[strings.TrimPrefix(k, "dependentRequired:")] = strings.Split(v, "|")
		case strings.HasPrefix(k, "x-"):
			if obj.Extensions == nil {
				obj.Extensions = make(map[string]string)
			}
			obj.Extensions[k] = v
		}
	}
	return nil
}

// inheritDependentRequired copies the dependentRequired rules of an embedded
// struct into obj, whose own rules take precedence. The other metadata (title,
// additionalProperties, …) describes the embedded type and is not inherited.
func inheritDependentRequired(obj *ObjectSchema, embedded reflect.Type) error {
	if embedded.Kind() == reflect.Ptr {
		embedded = embedded.Elem()
	}
	meta := &ObjectSchema{}
	for i := range embedded.NumField() {
		if f := embedded.Field(i); f.Name == "_" {
			if err := parseStructMetadata(meta, embedded, f); err != nil {
				return err
			}
		}
	}
	for source, dependents := range meta.DependentRequired {
		if _, exists := obj.DependentRequired[source]; exists {
			continue
		}
		if obj.DependentRequired == nil {
			obj.DependentRequired = make(map[string][]string)
		}
		obj.DependentRequired[source] = dependents
	}
	return nil
}

// hasJSONStringOption reports whether the field uses the `json:",string"`
// option, on a type for which encoding/json honours it.
func hasJSONStringOption(f reflect.StructField) bool {
	_, rest, _ := strings.Cut(f.Tag.Get("json"), ",")
	quoted := false
	for _, opt := range strings.Split(rest, ",") {
		quoted = quoted || opt == "string"
	}
	if !quoted {
		return false
	}
	t := f.Type
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t.Kind() == reflect.String || t.Kind() == reflect.Bool || isNumericKind(t.Kind())
}

func isIntKind(k reflect.Kind) bool   { return k >= reflect.Int && k <= reflect.Int64 }
func isUintKind(k reflect.Kind) bool  { return k >= reflect.Uint && k <= reflect.Uintptr }
func isFloatKind(k reflect.Kind) bool { return k == reflect.Float32 || k == reflect.Float64 }
func isNumericKind(k reflect.Kind) bool {
	return isIntKind(k) || isUintKind(k) || isFloatKind(k)
}

// wireFormat describes how a value appears in JSON when that differs from what
// its Go kind suggests. It only affects schema emission, never validation.
type wireFormat int

const (
	wireDefault wireFormat = iota
	wireBase64             // []byte: base64-encoded string
	wireText               // byte slice with MarshalText: string
	wireRaw                // byte slice with MarshalJSON (json.RawMessage): anything
	wireQuoted             // `json:",string"`: value wrapped in a string
)

var (
	jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	textMarshalerType = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
)

// byteSliceWire returns the wire format of a slice of bytes, mirroring
// encoding/json. It returns wireDefault for any other type.
func byteSliceWire(t reflect.Type) wireFormat {
	if t.Kind() != reflect.Slice || t.Elem().Kind() != reflect.Uint8 {
		return wireDefault
	}
	implements := func(t, iface reflect.Type) bool {
		return t.Implements(iface) || reflect.PointerTo(t).Implements(iface)
	}
	switch {
	case implements(t, jsonMarshalerType):
		return wireRaw
	case implements(t, textMarshalerType):
		return wireText
	case implements(t.Elem(), jsonMarshalerType), implements(t.Elem(), textMarshalerType):
		return wireDefault
	}
	return wireBase64
}

// reflectTypeToSchema converts a reflect.Type to a base FieldSchema without
// applying any tag-based constraints (other than recursion into structs/slices).
// Primitive types (string, int, float, bool, time.Time) are cached by reflect.Type
// since their schemas are immutable. Slices, maps, and structs are NOT cached because
// buildFieldSchema mutates their constraint pointers with tag-derived values.
//
// Recursive types are rejected with an error: they cannot be represented
// without $ref, and expanding them would never terminate.
func reflectTypeToSchema(t reflect.Type) (FieldSchema, error) {
	return resolveType(t, make(map[reflect.Type]bool))
}

// resolveType implements reflectTypeToSchema. visiting holds the named or
// struct types currently being expanded, to detect cycles.
func resolveType(t reflect.Type, visiting map[reflect.Type]bool) (FieldSchema, error) {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	fs := FieldSchema{}

	// time.Time is the most common non-primitive Go type. Map it directly to
	// JSON Schema { "type": "string", "format": "date-time" } without forcing
	// the caller to add a format tag. Cache it since StringConstraints is never mutated.
	if t == timeType {
		if cached, ok := schemaCache.Load(t); ok {
			return cached.(FieldSchema), nil
		}
		format := "date-time"
		fs.Type = "string"
		fs.String = &StringConstraints{Format: &format}
		schemaCache.Store(t, fs)
		return fs, nil
	}

	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map, reflect.Struct:
		if visiting[t] {
			return fs, fmt.Errorf("goschema: recursive type %s is not supported", t)
		}
		visiting[t] = true
		defer delete(visiting, t)
	}

	switch t.Kind() {
	case reflect.String:
		// Cache hit for primitive types whose schemas are never mutated by buildFieldSchema.
		if cached, ok := schemaCache.Load(t); ok {
			return cached.(FieldSchema), nil
		}
		fs.Type = "string"
		fs.String = &StringConstraints{}
		schemaCache.Store(t, fs)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if cached, ok := schemaCache.Load(t); ok {
			return cached.(FieldSchema), nil
		}
		fs.Type = "integer"
		fs.Number = &NumberConstraints{}
		schemaCache.Store(t, fs)
	case reflect.Float32, reflect.Float64:
		if cached, ok := schemaCache.Load(t); ok {
			return cached.(FieldSchema), nil
		}
		fs.Type = "number"
		fs.Number = &NumberConstraints{}
		schemaCache.Store(t, fs)
	case reflect.Bool:
		if cached, ok := schemaCache.Load(t); ok {
			return cached.(FieldSchema), nil
		}
		fs.Type = "boolean"
		fs.Bool = &BoolConstraints{}
		schemaCache.Store(t, fs)
	case reflect.Slice, reflect.Array:
		// NOT cached — buildFieldSchema overwrites Array.Items with tag-derived values.
		fs.Type = "array"
		if fs.wire = byteSliceWire(t); fs.wire != wireDefault {
			fs.Array = &ArrayConstraints{}
			return fs, nil
		}
		itemSchema, err := resolveType(t.Elem(), visiting)
		if err != nil {
			return fs, err
		}
		fs.Array = &ArrayConstraints{Items: &itemSchema}
	case reflect.Map:
		// NOT cached — buildFieldSchema overwrites Map.Values.
		fs.Type = "object"
		valueSchema, err := resolveType(t.Elem(), visiting)
		if err != nil {
			return fs, err
		}
		fs.Map = &MapConstraints{Values: &valueSchema}
	case reflect.Struct:
		// NOT cached — buildFieldSchema may alter nested field pointers.
		fs.Type = "object"
		obj, err := parseObjectSchema(t, visiting)
		if err != nil {
			return fs, err
		}
		fs.Nested = obj
	case reflect.Interface:
		fs.Type = "any"
	default:
		fs.Type = "any"
	}

	return fs, nil
}

// buildFieldSchema maps a reflect.StructField to a FieldSchema by combining
// the Go type information with the `schema` struct tag.
func buildFieldSchema(f reflect.StructField, jsonName string, visiting map[reflect.Type]bool) (FieldSchema, error) {
	fs, err := resolveType(f.Type, visiting)
	if err != nil {
		return fs, err
	}
	fs.JSONName = jsonName

	opts, err := parseTagOptions(f.Tag.Get("schema"), isKnownFieldKey)
	if err != nil {
		return fs, err
	}
	if err := applyTagOptions(&fs, f.Type, opts); err != nil {
		return fs, err
	}
	if hasJSONStringOption(f) {
		fs.wire = wireQuoted
	}
	return fs, nil
}

// applyTagOptions merges parsed tag options into fs, the base schema of Go
// type t. It is used for struct fields and, through `items:`, array elements.
func applyTagOptions(fs *FieldSchema, t reflect.Type, opts map[string]string) error {
	isPtr := t.Kind() == reflect.Ptr
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	fs.Required = opts["required"] == "true"
	fs.Nullable = opts["nullable"] == "true"
	fs.Title = opts["title"]
	fs.Description = opts["description"]

	// Parse default value (raw string — applied during ParseJSON).
	if v, ok := opts["default"]; ok {
		if err := checkDefault(v, t); err != nil {
			return err
		}
		fs.Default = &v
	}

	// Override/augment base schema with tag constraints.
	switch fs.Type {
	case "string":
		baseFormat := fs.String.Format // may be set by resolveType (e.g. time.Time → "date-time")
		sc, err := buildStringConstraints(opts, fs.Required)
		if err != nil {
			return err
		}
		// Restore the base format if the tag didn't specify one explicitly.
		if sc.Format == nil {
			sc.Format = baseFormat
		}
		fs.String = sc
	case "integer", "number":
		nc, err := buildNumberConstraints(opts, fs.Required)
		if err != nil {
			return err
		}
		nc.zeroIsPresent = isPtr // nil means absent, so 0 is a value
		fs.Number = nc
	case "boolean":
		bc, err := buildBoolConstraints(opts, fs.Required)
		if err != nil {
			return err
		}
		fs.Bool = bc
	case "array":
		ac, err := buildArrayConstraints(opts, fs.Required)
		if err != nil {
			return err
		}
		ac.Items = fs.Array.Items
		if itemOpts := itemOptions(opts); len(itemOpts) > 0 && ac.Items != nil {
			// Refine the element schema derived from the Go type.
			items := *ac.Items
			if err := applyTagOptions(&items, t.Elem(), itemOpts); err != nil {
				return fmt.Errorf("items: %w", err)
			}
			if items.Number != nil {
				items.Number.zeroIsPresent = true
			}
			ac.Items = &items
		}
		fs.Array = ac
	case "object":
		if fs.Map != nil {
			mc, err := buildMapConstraints(opts, fs.Required)
			if err != nil {
				return err
			}
			mc.Values = fs.Map.Values
			fs.Map = mc
		}
	case "any":
		if t.Kind() == reflect.Interface {
			if err := buildAnyConstraints(fs, opts, fs.Required); err != nil {
				return err
			}
		}
	}

	// Composition (one rule per sub-schema).
	if v, ok := opts["not"]; ok {
		sub, err := buildSubSchema(v, *fs)
		if err != nil {
			return fmt.Errorf("not: %w", err)
		}
		fs.Not = sub
	}

	// For multiple sub-schemas (anyOf/oneOf/allOf), we look for semi-colon separated lists
	// e.g. anyOf="minLength=5;pattern=^[0-9]+$"
	for key, dst := range map[string]*[]FieldSchema{"anyOf": &fs.AnyOf, "oneOf": &fs.OneOf, "allOf": &fs.AllOf} {
		v, ok := opts[key]
		if !ok {
			continue
		}
		var subs []FieldSchema
		for _, raw := range strings.Split(v, ";") {
			sub, err := buildSubSchema(raw, *fs)
			if err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			subs = append(subs, *sub)
		}
		*dst = subs
	}

	// Collect x- extension fields.
	for k, v := range opts {
		if strings.HasPrefix(k, "x-") {
			if fs.Extensions == nil {
				fs.Extensions = make(map[string]string)
			}
			fs.Extensions[k] = v
		}
	}

	return nil
}

// buildSubSchema builds a composition sub-schema for a value described by
// parent. Its Type is "any" because the parent already states the type; only
// constraints meaningful for that type are built, so that for example
// `not=const=root` on a string is not parsed as a number.
func buildSubSchema(raw string, parent FieldSchema) (*FieldSchema, error) {
	opts, err := parseTagOptions(raw, isKnownFieldKey)
	if err != nil {
		return nil, err
	}
	fs := &FieldSchema{Type: "any"}

	switch parent.Type {
	case "string":
		fs.String, err = buildStringConstraints(opts, false)
	case "integer", "number":
		if fs.Number, err = buildNumberConstraints(opts, false); err == nil {
			// Composition is already skipped for absent values.
			fs.Number.zeroIsPresent = true
		}
	case "boolean":
		fs.Bool, err = buildBoolConstraints(opts, false)
	case "array":
		fs.Array, err = buildArrayConstraints(opts, false)
	case "object":
		if parent.Map != nil {
			fs.Map, err = buildMapConstraints(opts, false)
		}
	default:
		err = buildAnyConstraints(fs, opts, false)
	}
	if err != nil {
		return nil, err
	}
	return fs, nil
}

// buildAnyConstraints fills fs with the constraints of every type, for values
// whose type is only known at run time. The validator picks the matching set.
func buildAnyConstraints(fs *FieldSchema, opts map[string]string, required bool) error {
	// const and enum are type-independent here: keep them as JSON literals.
	typed := make(map[string]string, len(opts))
	for k, v := range opts {
		switch k {
		case "const":
			fs.anyConst = []any{parseLiteral(v)}
		case "enum":
			for _, s := range strings.Split(v, "|") {
				fs.anyEnum = append(fs.anyEnum, parseLiteral(s))
			}
		default:
			typed[k] = v
		}
	}

	var err error
	if fs.String, err = buildStringConstraints(typed, required); err != nil {
		return err
	}
	if fs.Number, err = buildNumberConstraints(typed, required); err != nil {
		return err
	}
	if fs.Array, err = buildArrayConstraints(typed, required); err != nil {
		return err
	}
	if itemOpts := itemOptions(typed); len(itemOpts) > 0 {
		items := FieldSchema{Type: "any"}
		if err := applyTagOptions(&items, anyType, itemOpts); err != nil {
			return fmt.Errorf("items: %w", err)
		}
		fs.Array.Items = &items
	}
	fs.Map, err = buildMapConstraints(typed, required)
	return err
}

var anyType = reflect.TypeOf((*any)(nil)).Elem()

// parseLiteral interprets a tag value as a JSON number or boolean when it is
// one, and as a plain string otherwise.
func parseLiteral(s string) any {
	var v any
	if json.Unmarshal([]byte(s), &v) == nil {
		switch v.(type) {
		case float64, bool:
			return v
		}
	}
	return s
}

// itemOptions extracts the `items:`-prefixed options, without the prefix.
func itemOptions(opts map[string]string) map[string]string {
	items := make(map[string]string)
	for k, v := range opts {
		if rule, ok := strings.CutPrefix(k, "items:"); ok {
			items[rule] = v
		}
	}
	return items
}

// checkDefault verifies that a default value is representable in Go type t.
// Types for which defaults are not applied are not checked.
func checkDefault(raw string, t reflect.Type) error {
	var err error
	switch k := t.Kind(); {
	case isIntKind(k):
		_, err = strconv.ParseInt(raw, 10, t.Bits())
	case isUintKind(k):
		_, err = strconv.ParseUint(raw, 10, t.Bits())
	case isFloatKind(k):
		_, err = parseFinite(raw, t.Bits())
	case k == reflect.Bool:
		_, err = parseBool(raw)
	}
	if err != nil {
		return fmt.Errorf("default is not a valid %s: %w", t, err)
	}
	return nil
}

func parseBool(raw string) (bool, error) {
	if raw != "true" && raw != "false" {
		return false, fmt.Errorf("%q must be true or false", raw)
	}
	return raw == "true", nil
}

func parseFinite(raw string, bits int) (float64, error) {
	f, err := strconv.ParseFloat(raw, bits)
	if err == nil && (math.IsNaN(f) || math.IsInf(f, 0)) {
		err = fmt.Errorf("%q is not a finite number", raw)
	}
	return f, err
}

// knownFieldKeys lists the tag keys accepted on struct fields, besides the
// "items:" and "x-" prefixes.
var knownFieldKeys = map[string]bool{
	"required": true, "nullable": true, "default": true, "title": true, "description": true,
	"minLength": true, "maxLength": true, "pattern": true, "format": true, "enum": true, "const": true,
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true, "multipleOf": true,
	"minItems": true, "maxItems": true, "uniqueItems": true, "minProperties": true, "maxProperties": true,
	"anyOf": true, "oneOf": true, "allOf": true, "not": true,
}

func isKnownFieldKey(key string) bool {
	key = baseKey(key)
	return knownFieldKeys[key] || strings.HasPrefix(key, "x-")
}

func isKnownStructKey(key string) bool {
	return key == "title" || key == "description" || key == "additionalProperties" ||
		strings.HasPrefix(key, "dependentRequired:") || strings.HasPrefix(key, "x-")
}

// tagKeyRe matches what looks like an intended tag key.
var tagKeyRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9:_-]*$`)

// baseKey strips the "items:" prefixes from a tag key.
func baseKey(key string) string {
	for strings.HasPrefix(key, "items:") {
		key = strings.TrimPrefix(key, "items:")
	}
	return key
}

func isCompositionKey(key string) bool {
	switch baseKey(key) {
	case "anyOf", "oneOf", "allOf", "not":
		return true
	}
	return false
}

// isTextKey reports whether the value of key is arbitrary text, in which a
// comma can be meaningful.
func isTextKey(key string) bool {
	switch baseKey(key) {
	case "title", "description", "pattern", "enum", "const", "default":
		return true
	}
	return isCompositionKey(key) || strings.HasPrefix(baseKey(key), "x-")
}

// isFlagKey reports whether key can be used without a value.
func isFlagKey(key string) bool {
	switch baseKey(key) {
	case "required", "nullable", "uniqueItems", "additionalProperties":
		return true
	}
	return strings.HasPrefix(baseKey(key), "x-")
}

// parseTagOptions parses a `schema` tag value into a key→value map.
//
// Tag grammar:
//
//	schema:"minLength=2,maxLength=50,pattern=^[a-z]{2,4}$,required"
//
// Boolean flags (like `required` and `uniqueItems`) are represented as
// key→"true" when present.
//
// A comma inside a text value (see isTextKey) belongs to the value unless a
// known key follows it. `\,` is always a literal comma. Anything else that is
// not a known key is reported as an error, including key=value segments inside
// text, which are more likely to be misspelled keys.
func parseTagOptions(tag string, known func(string) bool) (map[string]string, error) {
	opts := make(map[string]string)
	textKey := "" // key of the text value being read, if any
	blanks := ""  // commas and spaces to restore if that value continues

	for _, part := range splitTagParts(tag) {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			blanks += "," + part
			continue
		}
		key, value, hasValue := strings.Cut(trimmed, "=")
		key = strings.TrimSpace(key)

		isKey := known(key) && tagKeyRe.MatchString(key)
		if isKey && (hasValue || textKey == "" || isFlagKey(key)) {
			textKey, blanks = "", ""
			if !hasValue {
				opts[key] = "true"
				continue
			}
			// Keep the untrimmed end of the value, in case it continues.
			_, value, _ = strings.Cut(part, "=")
			opts[key] = value
			if isTextKey(key) {
				textKey = key
			}
			continue
		}

		if textKey == "" {
			return nil, fmt.Errorf("unknown schema tag key %q", key)
		}
		if hasValue && tagKeyRe.MatchString(key) {
			return nil, fmt.Errorf("unknown schema tag key %q (if it is part of the %s value, escape the comma before it as \\\\,)", key, textKey)
		}
		opts[textKey] += blanks + "," + part
		blanks = ""
	}

	for key, value := range opts {
		value = strings.TrimSpace(value)
		if !isCompositionKey(key) { // sub-schemas are parsed again, later
			value = unescapeCommas(value)
		}
		opts[key] = value
	}
	return opts, nil
}

// splitTagParts splits the raw tag string on commas not escaped by a backslash.
// Escape sequences are left untouched.
func splitTagParts(tag string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(tag); i++ {
		switch tag[i] {
		case '\\':
			i++ // skip the escaped character
		case ',':
			parts = append(parts, tag[start:i])
			start = i + 1
		}
	}
	return append(parts, tag[start:])
}

// unescapeCommas replaces `\,` with a comma, leaving other escapes (such as
// those of regular expressions) untouched.
func unescapeCommas(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] != ',' {
				b.WriteByte('\\')
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ---- per-type constraint builders ----

func buildStringConstraints(opts map[string]string, required bool) (*StringConstraints, error) {
	sc := &StringConstraints{Required: required}

	if v, ok := opts["minLength"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("minLength must be an integer: %w", err)
		}
		sc.MinLength = &n
	}
	if v, ok := opts["maxLength"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("maxLength must be an integer: %w", err)
		}
		sc.MaxLength = &n
	}
	if v, ok := opts["pattern"]; ok {
		if _, err := compilePattern(v); err != nil {
			return nil, fmt.Errorf("invalid pattern %q: %w", v, err)
		}
		sc.Pattern = &v
	}
	if v, ok := opts["format"]; ok {
		sc.Format = &v
	}
	if v, ok := opts["enum"]; ok {
		sc.Enum = strings.Split(v, "|")
	}
	if v, ok := opts["const"]; ok {
		sc.Const = &v
	}

	return sc, nil
}

func buildNumberConstraints(opts map[string]string, required bool) (*NumberConstraints, error) {
	nc := &NumberConstraints{Required: required}

	parseF := func(key string) (*float64, error) {
		v, ok := opts[key]
		if !ok {
			return nil, nil
		}
		f, err := parseFinite(v, 64)
		if err != nil {
			return nil, fmt.Errorf("%s must be a number: %w", key, err)
		}
		return &f, nil
	}

	var err error
	if nc.Minimum, err = parseF("minimum"); err != nil {
		return nil, err
	}
	if nc.Maximum, err = parseF("maximum"); err != nil {
		return nil, err
	}
	if nc.ExclusiveMin, err = parseF("exclusiveMinimum"); err != nil {
		return nil, err
	}
	if nc.ExclusiveMax, err = parseF("exclusiveMaximum"); err != nil {
		return nil, err
	}
	if nc.MultipleOf, err = parseF("multipleOf"); err != nil {
		return nil, err
	}
	if nc.Const, err = parseF("const"); err != nil {
		return nil, err
	}

	if v, ok := opts["enum"]; ok {
		for _, raw := range strings.Split(v, "|") {
			f, err := parseFinite(raw, 64)
			if err != nil {
				return nil, fmt.Errorf("enum values must be numbers: %w", err)
			}
			nc.Enum = append(nc.Enum, f)
		}
	}

	return nc, nil
}

func buildBoolConstraints(opts map[string]string, required bool) (*BoolConstraints, error) {
	bc := &BoolConstraints{Required: required}
	if v, ok := opts["const"]; ok {
		b, err := parseBool(v)
		if err != nil {
			return nil, fmt.Errorf("const: %w", err)
		}
		bc.Const = &b
	}
	return bc, nil
}

func buildArrayConstraints(opts map[string]string, required bool) (*ArrayConstraints, error) {
	ac := &ArrayConstraints{Required: required}

	if v, ok := opts["minItems"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("minItems must be an integer: %w", err)
		}
		ac.MinItems = &n
	}
	if v, ok := opts["maxItems"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("maxItems must be an integer: %w", err)
		}
		ac.MaxItems = &n
	}
	if opts["uniqueItems"] == "true" {
		ac.UniqueItems = true
	}

	return ac, nil
}

func buildMapConstraints(opts map[string]string, required bool) (*MapConstraints, error) {
	mc := &MapConstraints{Required: required}

	if v, ok := opts["minProperties"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("minProperties must be an integer: %w", err)
		}
		mc.MinProperties = &n
	}
	if v, ok := opts["maxProperties"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("maxProperties must be an integer: %w", err)
		}
		mc.MaxProperties = &n
	}

	return mc, nil
}

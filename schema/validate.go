package schema

import (
	"encoding"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/netip"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	emailRe    = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)
	uriRe      = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+\-.]*://[^\s]*$`)
	timeRe     = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d:([0-5]\d|60)(\.\d+)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)?$`)
	uuidRe     = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	timeZoneRe = regexp.MustCompile(`(Z|[+-]\d{2}:\d{2})$`)
)

// builtinFormats maps format names to validators — no external dependencies.
var builtinFormats = map[string]func(string) bool{
	"email": emailRe.MatchString,
	"uri":   uriRe.MatchString,
	"date":  isDate,
	"time":  timeRe.MatchString,
	"date-time": func(s string) bool {
		date, clock, ok := strings.Cut(s, "T")
		return ok && isDate(date) && timeRe.MatchString(clock) && timeZoneRe.MatchString(clock)
	},
	"uuid": uuidRe.MatchString,
	"ipv4": func(s string) bool {
		addr, err := netip.ParseAddr(s)
		return err == nil && addr.Is4()
	},
	"ipv6": func(s string) bool {
		addr, err := netip.ParseAddr(s)
		return err == nil && addr.Is6() && addr.Zone() == ""
	},
}

func isDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// patternCache stores compiled patterns. It only ever holds patterns found in
// struct tags, so its size is bounded by the program's types.
var patternCache sync.Map // string → *regexp.Regexp

func compilePattern(pattern string) (*regexp.Regexp, error) {
	if re, ok := patternCache.Load(pattern); ok {
		return re.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	patternCache.Store(pattern, re)
	return re, nil
}

// validateObject is the core recursive validation engine for structs.
// path is the dot-separated JSON field path for error messages.
func validateObject(v reflect.Value, schema *ObjectSchema, path string) ValidationErrors {
	var errs ValidationErrors

	// Dereference pointers.
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			errs = append(errs, checkNilPointerRequired(schema, path)...)
			return errs
		}
		v = v.Elem()
	}

	if v.Kind() != reflect.Struct {
		return errs
	}

	// DependentRequired check
	if schema.DependentRequired != nil {
		for _, sourceField := range sortedKeys(schema.DependentRequired) {
			dependents := schema.DependentRequired[sourceField]
			if isPresent(v, schema, sourceField) {
				for _, dep := range dependents {
					if !isPresent(v, schema, dep) {
						errs = append(errs, ValidationError{
							Field:   path,
							Message: fmt.Sprintf("field %q is required because %q is present", dep, sourceField),
							Value:   nil,
						})
					}
				}
			}
		}
	}

	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}

		jsonName, skip := jsonFieldName(f)
		if skip {
			continue
		}

		fs, ok := schema.Fields[jsonName]
		if !ok {
			continue
		}

		fv := v.Field(i)
		fp := fieldPath(path, jsonName)
		errs = append(errs, validateField(fv, fs, fp)...)
	}

	return errs
}

// isPresent checks if a field is "present" (non-zero or non-nil pointer) in a struct.
func isPresent(v reflect.Value, schema *ObjectSchema, jsonName string) bool {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if name, skip := jsonFieldName(f); !skip && name == jsonName {
			fv := v.Field(i)
			return !fv.IsZero()
		}
	}
	return false
}

// sortedKeys returns the keys of m in order, for deterministic output.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// fieldPath builds a dot-separated path.
func fieldPath(parent, child string) string {
	if parent == "" {
		return child
	}
	return parent + "." + child
}

// checkNilPointerRequired returns errors for all required fields in a schema
// when the parent pointer is nil.
func checkNilPointerRequired(schema *ObjectSchema, path string) ValidationErrors {
	var errs ValidationErrors
	for _, name := range sortedKeys(schema.Fields) {
		if schema.Fields[name].Required {
			errs = append(errs, ValidationError{
				Field:   fieldPath(path, name),
				Message: "field is required",
				Value:   nil,
			})
		}
	}
	return errs
}

// validateField validates a single field value against its FieldSchema.
func validateField(v reflect.Value, fs FieldSchema, path string) ValidationErrors {
	var errs ValidationErrors

	// Unwrap pointers and interfaces, at any depth.
	for v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface {
		if v.IsNil() {
			if fs.Nullable {
				return nil
			}
			if fs.Required {
				errs = append(errs, ValidationError{
					Field:   path,
					Message: "field is required",
					Value:   nil,
				})
			}
			return errs
		}
		v = v.Elem()
	}

	// Composition Keywords (skipped if empty and not required)
	if !(v.IsZero() && !fs.Required) {
		if fs.Not != nil {
			notErrs := validateField(v, *fs.Not, path)
			if len(notErrs) == 0 {
				errs = append(errs, ValidationError{
					Field:   path,
					Message: "value must NOT match the 'not' schema",
					Value:   v.Interface(),
				})
			}
		}

		if len(fs.AllOf) > 0 {
			for _, sub := range fs.AllOf {
				errs = append(errs, validateField(v, sub, path)...)
			}
		}

		if len(fs.AnyOf) > 0 {
			anyPassed := false
			for _, sub := range fs.AnyOf {
				subErrs := validateField(v, sub, path)
				if len(subErrs) == 0 {
					anyPassed = true
					break
				}
			}
			if !anyPassed {
				errs = append(errs, ValidationError{
					Field:   path,
					Message: "value must match at least one schema in 'anyOf'",
					Value:   v.Interface(),
				})
			}
		}

		if len(fs.OneOf) > 0 {
			passCount := 0
			for _, sub := range fs.OneOf {
				subErrs := validateField(v, sub, path)
				if len(subErrs) == 0 {
					passCount++
				}
			}
			if passCount != 1 {
				errs = append(errs, ValidationError{
					Field:   path,
					Message: fmt.Sprintf("value must match exactly one schema in 'oneOf' (matched %d)", passCount),
					Value:   v.Interface(),
				})
			}
		}
	}

	switch fs.Type {
	case "string":
		// time.Time fields are emitted as `type: string, format: date-time` in the schema
		// but are represented as a struct in Go after json.Unmarshal. Skip string
		// validation for them — encoding/json already guarantees RFC3339 compliance.
		if v.Type() != timeType {
			errs = append(errs, validateString(v, fs.String, path)...)
		}
	case "integer", "number":
		errs = append(errs, validateNumber(v, fs.Number, path)...)
	case "boolean":
		errs = append(errs, validateBool(v, fs.Bool, path)...)
	case "array":
		errs = append(errs, validateArray(v, fs.Array, path)...)
	case "object":
		if fs.Map != nil {
			errs = append(errs, validateMap(v, fs.Map, path)...)
		} else if fs.Nested != nil {
			errs = append(errs, validateObject(v, fs.Nested, path)...)
		}
	case "any":
		errs = append(errs, validateLiterals(v, fs, path)...)
		// Dispatch based on value kind for sub-schemas/composition.
		switch k := v.Kind(); {
		case k == reflect.String:
			errs = append(errs, validateString(v, fs.String, path)...)
		case isNumericKind(k):
			errs = append(errs, validateNumber(v, fs.Number, path)...)
		case k == reflect.Bool:
			errs = append(errs, validateBool(v, fs.Bool, path)...)
		case k == reflect.Slice || k == reflect.Array:
			errs = append(errs, validateArray(v, fs.Array, path)...)
		case k == reflect.Map:
			errs = append(errs, validateMap(v, fs.Map, path)...)
		}
	}

	return errs
}

// validateLiterals checks const and enum on a value of dynamic type.
func validateLiterals(v reflect.Value, fs FieldSchema, path string) ValidationErrors {
	matches := func(literals []any) bool {
		for _, lit := range literals {
			switch lit := lit.(type) {
			case string:
				if v.Kind() == reflect.String && v.String() == lit {
					return true
				}
			case bool:
				if v.Kind() == reflect.Bool && v.Bool() == lit {
					return true
				}
			case float64:
				if isNumericKind(v.Kind()) && compareNumber(v, lit) == 0 {
					return true
				}
			}
		}
		return false
	}

	var errs ValidationErrors
	if len(fs.anyConst) > 0 && !matches(fs.anyConst) {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must equal %v", fs.anyConst[0]),
			Value:   v.Interface(),
		})
	}
	if len(fs.anyEnum) > 0 && !matches(fs.anyEnum) {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must be one of %v", fs.anyEnum),
			Value:   v.Interface(),
		})
	}
	return errs
}

func validateString(v reflect.Value, c *StringConstraints, path string) ValidationErrors {
	var errs ValidationErrors
	if c == nil {
		return errs
	}

	s := v.String()

	if c.Required && s == "" {
		errs = append(errs, ValidationError{Field: path, Message: "field is required", Value: s})
		return errs
	}

	// For optional fields, skip presence-dependent constraints when empty.
	if s == "" {
		return errs
	}

	runes := []rune(s)
	runeLen := len(runes)

	if c.MinLength != nil && runeLen < *c.MinLength {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must be at least %d characters long (got %d)", *c.MinLength, runeLen),
			Value:   s,
		})
	}
	if c.MaxLength != nil && runeLen > *c.MaxLength {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must be at most %d characters long (got %d)", *c.MaxLength, runeLen),
			Value:   s,
		})
	}
	if c.Pattern != nil {
		re, err := compilePattern(*c.Pattern)
		if err != nil {
			errs = append(errs, ValidationError{
				Field:   path,
				Message: fmt.Sprintf("invalid pattern %q: %v", *c.Pattern, err),
				Value:   s,
			})
		} else if !re.MatchString(s) {
			errs = append(errs, ValidationError{
				Field:   path,
				Message: fmt.Sprintf("must match pattern %q", *c.Pattern),
				Value:   s,
			})
		}
	}
	if c.Format != nil {
		if valid, ok := builtinFormats[*c.Format]; ok {
			if !valid(s) {
				errs = append(errs, ValidationError{
					Field:   path,
					Message: fmt.Sprintf("must be a valid %s", *c.Format),
					Value:   s,
				})
			}
		} else if fn, ok := customFormats.Load(*c.Format); ok {
			if !fn.(func(string) bool)(s) {
				errs = append(errs, ValidationError{
					Field:   path,
					Message: fmt.Sprintf("must be a valid %s", *c.Format),
					Value:   s,
				})
			}
		}
	}
	if len(c.Enum) > 0 {
		found := false
		for _, allowed := range c.Enum {
			if s == allowed {
				found = true
				break
			}
		}
		if !found {
			errs = append(errs, ValidationError{
				Field:   path,
				Message: fmt.Sprintf("must be one of %v", c.Enum),
				Value:   s,
			})
		}
	}
	if c.Const != nil && s != *c.Const {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must equal %q", *c.Const),
			Value:   s,
		})
	}

	return errs
}

func validateNumber(v reflect.Value, c *NumberConstraints, path string) ValidationErrors {
	var errs ValidationErrors
	if c == nil {
		return errs
	}

	n, ok := toFloat(v)
	if !ok {
		return errs
	}

	if math.IsNaN(n) {
		// Every comparison with NaN is false: it would satisfy any bound.
		if c.Minimum != nil || c.Maximum != nil || c.ExclusiveMin != nil || c.ExclusiveMax != nil ||
			c.MultipleOf != nil || c.Const != nil || len(c.Enum) > 0 {
			errs = append(errs, ValidationError{Field: path, Message: "must be a number (got NaN)", Value: n})
		}
		return errs
	}

	if c.Minimum != nil && compareNumber(v, *c.Minimum) < 0 {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must be >= %g (got %g)", *c.Minimum, n),
			Value:   n,
		})
	}
	if c.Maximum != nil && compareNumber(v, *c.Maximum) > 0 {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must be <= %g (got %g)", *c.Maximum, n),
			Value:   n,
		})
	}
	if c.ExclusiveMin != nil && compareNumber(v, *c.ExclusiveMin) <= 0 {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must be > %g (got %g)", *c.ExclusiveMin, n),
			Value:   n,
		})
	}
	if c.ExclusiveMax != nil && compareNumber(v, *c.ExclusiveMax) >= 0 {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must be < %g (got %g)", *c.ExclusiveMax, n),
			Value:   n,
		})
	}
	if c.MultipleOf != nil && *c.MultipleOf != 0 && !isMultipleOf(v, *c.MultipleOf) {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must be a multiple of %g (got %g)", *c.MultipleOf, n),
			Value:   n,
		})
	}
	if c.Const != nil && compareNumber(v, *c.Const) != 0 {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must equal %g", *c.Const),
			Value:   n,
		})
	}
	// As for strings, an optional zero value is treated as absent.
	if len(c.Enum) > 0 && (n != 0 || c.Required || c.zeroIsPresent) {
		found := false
		for _, allowed := range c.Enum {
			if compareNumber(v, allowed) == 0 {
				found = true
				break
			}
		}
		if !found {
			errs = append(errs, ValidationError{
				Field:   path,
				Message: fmt.Sprintf("must be one of %v", c.Enum),
				Value:   n,
			})
		}
	}

	return errs
}

func toFloat(v reflect.Value) (f float64, ok bool) {
	switch k := v.Kind(); {
	case isIntKind(k):
		return float64(v.Int()), true
	case isUintKind(k):
		return float64(v.Uint()), true
	case isFloatKind(k):
		return v.Float(), true
	}
	return 0, false
}

// maxExactInt is the largest magnitude below which every integer is exactly
// representable as a float64.
const maxExactInt = 1 << 53

// compareNumber compares a numeric value with bound, returning -1, 0 or 1.
// Large integers are compared exactly rather than being rounded to float64.
// Neither operand may be NaN.
func compareNumber(v reflect.Value, bound float64) int {
	n, _ := toFloat(v)
	if !isFloatKind(v.Kind()) && math.Abs(n) >= maxExactInt {
		exact := new(big.Float)
		if isIntKind(v.Kind()) {
			exact.SetInt64(v.Int())
		} else {
			exact.SetUint64(v.Uint())
		}
		return exact.Cmp(big.NewFloat(bound))
	}
	switch {
	case n < bound:
		return -1
	case n > bound:
		return 1
	}
	return 0
}

// isMultipleOf reports whether v is a multiple of factor (which is not 0).
func isMultipleOf(v reflect.Value, factor float64) bool {
	n, _ := toFloat(v)
	if n == 0 {
		return true
	}
	if math.IsInf(n, 0) {
		return false
	}

	// Compare the decimal representations exactly: 0.3 is a multiple of 0.1
	// even though their float64 ratio is not an integer.
	value := new(big.Rat)
	switch k := v.Kind(); {
	case isIntKind(k):
		value.SetInt64(v.Int())
	case isUintKind(k):
		value.SetUint64(v.Uint())
	default:
		value.SetString(strconv.FormatFloat(n, 'g', -1, v.Type().Bits()))
	}
	divisor, _ := new(big.Rat).SetString(strconv.FormatFloat(factor, 'g', -1, 64))
	if value.Quo(value, divisor).IsInt() {
		return true
	}
	if !isFloatKind(v.Kind()) {
		return false
	}

	// Tolerate rounding errors in computed floats, such as 0.1+0.2.
	quotient := n / factor
	nearest := math.Round(quotient)
	return nearest != 0 && math.Abs(quotient) < maxExactInt/8 && math.Abs(quotient-nearest) <= 1e-9
}

func validateBool(v reflect.Value, c *BoolConstraints, path string) ValidationErrors {
	var errs ValidationErrors
	if c == nil || v.Kind() != reflect.Bool {
		return errs
	}
	if c.Const != nil && v.Bool() != *c.Const {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must equal %v", *c.Const),
			Value:   v.Bool(),
		})
	}
	return errs
}

func validateArray(v reflect.Value, c *ArrayConstraints, path string) ValidationErrors {
	var errs ValidationErrors
	if c == nil {
		return errs
	}

	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return errs
	}

	n := v.Len()

	if c.Required && n == 0 {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: "field is required (empty slice)",
			Value:   n,
		})
		return errs
	}
	if c.MinItems != nil && n < *c.MinItems {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must have at least %d items (got %d)", *c.MinItems, n),
			Value:   n,
		})
	}
	if c.MaxItems != nil && n > *c.MaxItems {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must have at most %d items (got %d)", *c.MaxItems, n),
			Value:   n,
		})
	}
	if c.UniqueItems {
		if i := firstDuplicate(v); i >= 0 {
			item := v.Index(i).Interface()
			errs = append(errs, ValidationError{
				Field:   path,
				Message: fmt.Sprintf("items must be unique (duplicate: %v)", item),
				Value:   item,
			})
		}
	}

	// Per-element validation (items)
	if c.Items != nil {
		for i := 0; i < n; i++ {
			itemPath := fmt.Sprintf("%s[%d]", path, i)
			errs = append(errs, validateField(v.Index(i), *c.Items, itemPath)...)
		}
	}

	return errs
}

// firstDuplicate returns the index of the first element of v equal to an
// earlier one, or -1. Scalars are compared directly; anything else is compared
// by its JSON encoding, which also covers unhashable types and pointers.
func firstDuplicate(v reflect.Value) int {
	k := v.Type().Elem().Kind()
	scalar := k == reflect.String || k == reflect.Bool || isNumericKind(k)

	type jsonKey string
	seen := make(map[any]struct{}, v.Len())
	var unencodable []any
	for i := range v.Len() {
		item := v.Index(i).Interface()
		key := item
		if !scalar {
			b, err := json.Marshal(item)
			if err != nil {
				for _, other := range unencodable {
					if reflect.DeepEqual(item, other) {
						return i
					}
				}
				unencodable = append(unencodable, item)
				continue
			}
			key = jsonKey(b)
		}
		if _, dup := seen[key]; dup {
			return i
		}
		seen[key] = struct{}{}
	}
	return -1
}

// mapKeyName returns the JSON object key for a map key, like encoding/json.
func mapKeyName(key reflect.Value) string {
	if key.Kind() == reflect.String {
		return key.String()
	}
	if tm, ok := key.Interface().(encoding.TextMarshaler); ok {
		if key.Kind() == reflect.Ptr && key.IsNil() {
			return ""
		}
		if b, err := tm.MarshalText(); err == nil {
			return string(b)
		}
	}
	return fmt.Sprint(key.Interface())
}

func validateMap(v reflect.Value, c *MapConstraints, path string) ValidationErrors {
	var errs ValidationErrors
	if c == nil {
		return errs
	}

	if v.Kind() != reflect.Map {
		return errs
	}

	n := v.Len()

	if c.Required && n == 0 {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: "field is required (empty map)",
			Value:   n,
		})
		return errs
	}
	if c.MinProperties != nil && n < *c.MinProperties {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must have at least %d properties (got %d)", *c.MinProperties, n),
			Value:   n,
		})
	}
	if c.MaxProperties != nil && n > *c.MaxProperties {
		errs = append(errs, ValidationError{
			Field:   path,
			Message: fmt.Sprintf("must have at most %d properties (got %d)", *c.MaxProperties, n),
			Value:   n,
		})
	}

	// Recursive validation for map values.
	if c.Values != nil {
		type entry struct {
			name  string
			value reflect.Value
		}
		entries := make([]entry, 0, n)
		for iter := v.MapRange(); iter.Next(); {
			entries = append(entries, entry{mapKeyName(iter.Key()), iter.Value()})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
		for _, e := range entries {
			errs = append(errs, validateField(e.value, *c.Values, fieldPath(path, e.name))...)
		}
	}

	return errs
}

// applyFieldDefaults is the recursive entry-point for default-value filling.
func applyFieldDefaults(v reflect.Value, fs FieldSchema) {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}

	// Apply immediate default if value is zero.
	if fs.Default != nil && v.CanSet() && v.IsZero() {
		raw := *fs.Default
		// Defaults were checked by checkDefault when the schema was built.
		switch k := v.Kind(); {
		case k == reflect.String:
			v.SetString(raw)
		case isIntKind(k):
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
				v.SetInt(n)
			}
		case isUintKind(k):
			if n, err := strconv.ParseUint(raw, 10, 64); err == nil {
				v.SetUint(n)
			}
		case isFloatKind(k):
			if f, err := strconv.ParseFloat(raw, 64); err == nil {
				v.SetFloat(f)
			}
		case k == reflect.Bool:
			v.SetBool(raw == "true")
		}
	}

	// Recurse based on type.
	switch fs.Type {
	case "array":
		if fs.Array != nil && fs.Array.Items != nil {
			for i := 0; i < v.Len(); i++ {
				applyFieldDefaults(v.Index(i), *fs.Array.Items)
			}
		}
	case "object":
		if fs.Map != nil && fs.Map.Values != nil {
			for _, key := range v.MapKeys() {
				applyFieldDefaults(v.MapIndex(key), *fs.Map.Values)
			}
		} else if fs.Nested != nil {
			applyObjectDefaults(v, fs.Nested)
		}
	}
}

// applyObjectDefaults walks a settable struct value and sets zero-value fields to
// their declared default (from `schema:"default=..."`) before validation runs.
// It must be called with reflect.ValueOf(&v).Elem() so fields are settable.
func applyObjectDefaults(v reflect.Value, obj *ObjectSchema) {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return
	}

	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		jsonName, skip := jsonFieldName(f)
		if skip {
			continue
		}
		fs, ok := obj.Fields[jsonName]
		if !ok {
			continue
		}

		fv := v.Field(i)
		if !fv.CanSet() {
			continue
		}

		applyFieldDefaults(fv, fs)
	}
}

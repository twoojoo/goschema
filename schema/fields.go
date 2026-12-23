package schema

import (
	"reflect"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// jsonField is a struct field as encoding/json sees it: possibly promoted from
// an embedded struct, under its JSON name.
type jsonField struct {
	reflect.StructField
	jsonName string
	tagged   bool  // the name comes from the json tag
	path     []int // index sequence from the outer struct
}

// structLayout is the JSON layout of a struct type.
type structLayout struct {
	fields []jsonField // in declaration order
	// embedded holds the embedded structs whose fields were promoted,
	// shallowest first.
	embedded []reflect.StructField
}

// layoutCache stores structLayouts, which are never modified once built.
var layoutCache sync.Map // reflect.Type → *structLayout

// layoutOf returns the fields encoding/json would use for struct type t.
//
// It follows the same rules: untagged embedded structs are flattened, the
// shallowest field with a given name wins, then the one named by a json tag,
// and remaining conflicts drop all the fields involved.
func layoutOf(t reflect.Type) *structLayout {
	if cached, ok := layoutCache.Load(t); ok {
		return cached.(*structLayout)
	}

	type pending struct {
		typ  reflect.Type
		path []int
	}
	layout := &structLayout{}
	var all []jsonField
	visited := map[reflect.Type]bool{}

	// Breadth-first, one embedding level at a time. A type embedded several
	// times at the same level is expanded each time, so that its fields
	// conflict with each other; one already seen at a shallower level is
	// entirely shadowed.
	for level := []pending{{typ: t}}; len(level) > 0; {
		var next []pending
		for _, p := range level {
			visited[p.typ] = true
		}
		for _, p := range level {
			for i := range p.typ.NumField() {
				f := p.typ.Field(i)
				ft := f.Type
				if ft.Name() == "" && ft.Kind() == reflect.Ptr {
					ft = ft.Elem()
				}
				// Exported fields of unexported embedded structs are promoted.
				if !f.IsExported() && !(f.Anonymous && ft.Kind() == reflect.Struct) {
					continue
				}
				tag := f.Tag.Get("json")
				if tag == "-" { // but `json:"-,"` names the field "-"
					continue
				}
				name, _, _ := strings.Cut(tag, ",")
				if !isValidJSONName(name) {
					name = ""
				}

				path := append(append([]int(nil), p.path...), i)
				if name == "" && f.Anonymous && ft.Kind() == reflect.Struct {
					layout.embedded = append(layout.embedded, f)
					if !visited[ft] {
						next = append(next, pending{ft, path})
					}
					continue
				}
				field := jsonField{StructField: f, jsonName: name, tagged: name != "", path: path}
				if name == "" {
					field.jsonName = f.Name
				}
				all = append(all, field)
			}
		}
		level = next
	}

	byName := map[string][]jsonField{}
	for _, f := range all {
		byName[f.jsonName] = append(byName[f.jsonName], f)
	}
	for _, candidates := range byName {
		if f, ok := dominantField(candidates); ok {
			layout.fields = append(layout.fields, f)
		}
	}
	sort.Slice(layout.fields, func(i, j int) bool {
		return lessPath(layout.fields[i].path, layout.fields[j].path)
	})

	actual, _ := layoutCache.LoadOrStore(t, layout)
	return actual.(*structLayout)
}

// dominantField picks the field that wins among those sharing a JSON name. ok
// is false when they conflict.
func dominantField(fields []jsonField) (best jsonField, ok bool) {
	for _, f := range fields {
		switch {
		case best.path == nil,
			len(f.path) < len(best.path),
			len(f.path) == len(best.path) && f.tagged && !best.tagged:
			best, ok = f, true
		case len(f.path) == len(best.path) && f.tagged == best.tagged:
			ok = false
		}
	}
	return best, ok
}

func lessPath(a, b []int) bool {
	for i := range a {
		if i >= len(b) {
			return false
		}
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// isValidJSONName reports whether encoding/json accepts name in a json tag.
func isValidJSONName(name string) bool {
	for _, c := range name {
		if !strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c) && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
			return false
		}
	}
	return name != ""
}

// valueIn returns the field's value in struct v. ok is false when the field
// belongs to a nil embedded pointer, and is therefore absent.
func (f jsonField) valueIn(v reflect.Value) (fv reflect.Value, ok bool) {
	for i, index := range f.path {
		if i > 0 && v.Kind() == reflect.Ptr {
			if v.IsNil() {
				return reflect.Value{}, false
			}
			v = v.Elem()
		}
		v = v.Field(index)
	}
	return v, true
}

package schema_test

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/twoojoo/goschema/schema"
)

type embBase struct {
	ID    string `json:"id" schema:"required"`
	Count int    `json:"count" schema:"minimum=1,default=1"`
}
type EmbBase struct {
	ID    string `json:"id" schema:"required"`
	Count int    `json:"count" schema:"minimum=1,default=1"`
}
type EmbDeep struct {
	EmbBase
	Mid string `json:"mid"`
}
type EmbOther struct {
	Other int
	Extra string
}
type EmbDeepShadow struct{ EmbShadow }
type EmbShadow struct {
	Extra string `schema:"required"`
}
type EmbTagged struct {
	Name string `json:"Extra"`
}
type EmbString string
type EmbSelf struct {
	*EmbSelf
	X int
}

// assertSameKeys checks that the emitted properties are exactly the keys that
// encoding/json writes for v.
func assertSameKeys[T any](t *testing.T, v T) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var encoded map[string]any
	if err := json.Unmarshal(b, &encoded); err != nil {
		t.Fatal(err)
	}
	m, err := schema.ToJSONSchema[T]()
	if err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		out := []string{}
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	got, want := keys(m["properties"].(map[string]any)), keys(encoded)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%T: schema has %v, encoding/json has %v", v, got, want)
	}
}

func TestEmbedded_SameKeysAsEncodingJSON(t *testing.T) {
	type Plain struct {
		EmbBase
		Name string `json:"name"`
	}
	type Pointer struct{ *EmbBase }
	type Unexported struct{ embBase }
	type Named struct {
		EmbBase `json:"base"`
	}
	type Skipped struct {
		EmbBase `json:"-"`
		X       int
	}
	type OnlyOptions struct {
		EmbBase `json:",omitempty"`
	}
	type NonStruct struct {
		EmbString
		any
	}
	type Shadowed struct {
		EmbShadow
		Extra int
	}
	type Conflict struct {
		EmbShadow
		EmbOther
	}
	type TagWins struct {
		EmbOther
		EmbTagged
	}
	type ShallowWins struct {
		EmbDeepShadow
		EmbOther
	}
	type InvalidName struct {
		A int `json:"a\"b"`
		B int `json:"b c"`
		C int `json:"è"`
	}

	assertSameKeys(t, Plain{})
	assertSameKeys(t, Pointer{&EmbBase{}})
	assertSameKeys(t, Unexported{})
	assertSameKeys(t, Named{})
	assertSameKeys(t, Skipped{})
	assertSameKeys(t, OnlyOptions{})
	assertSameKeys(t, NonStruct{})
	assertSameKeys(t, Shadowed{})
	assertSameKeys(t, Conflict{})
	assertSameKeys(t, TagWins{})
	assertSameKeys(t, ShallowWins{})
	assertSameKeys(t, InvalidName{})
	assertSameKeys(t, EmbSelf{})
}

func TestEmbedded_Validation(t *testing.T) {
	type S struct {
		EmbDeep
		Name string `json:"name" schema:"required"`
	}
	type Outer struct {
		S S `json:"s"`
	}
	bad := S{EmbDeep: EmbDeep{EmbBase: EmbBase{Count: -1}}}
	assertInvalid(t, bad, "id")
	assertInvalid(t, bad, "count")
	assertInvalid(t, bad, "name")
	assertInvalid(t, Outer{bad}, "s.id")

	v, err := schema.ParseJSON[S]([]byte(`{"id":"a","name":"n"}`))
	if err != nil || v.ID != "a" || v.Count != 1 {
		t.Errorf("got %+v, %v", v, err)
	}

	type Unexported struct{ embBase }
	assertInvalid(t, Unexported{}, "id")
}

func TestEmbedded_ShadowedFieldIsNotValidated(t *testing.T) {
	type S struct {
		EmbShadow
		Extra string
	}
	assertInvalid(t, EmbShadow{}, "Extra")
	assertValid(t, S{})
}

func TestEmbedded_NilPointer(t *testing.T) {
	type S struct {
		*EmbBase
		Name string `json:"name"`
	}
	// The required key is missing from the JSON, as the emitted schema says.
	ve, _ := schema.Validate(S{Name: "n"}).(schema.ValidationErrors)
	if len(ve) != 1 || !ve.Has("id") {
		t.Errorf("expected a single error on id, got %v", ve)
	}
	if _, err := schema.ParseJSON[S]([]byte(`{"id":"a"}`)); err != nil {
		t.Error(err)
	}
}

func TestEmbedded_StrictAndMetadata(t *testing.T) {
	type Meta struct {
		_ any    `schema:"title=Meta,additionalProperties=false,dependentRequired:a=b"`
		A string `json:"a"`
		B string `json:"b"`
	}
	type Strict struct {
		_ any `schema:"additionalProperties=false"`
		Meta
	}
	type Loose struct {
		Meta
		C string `json:"c"`
	}
	type Override struct {
		_ any `schema:"dependentRequired:a=c"`
		Meta
		C string `json:"c"`
	}
	if _, err := schema.ParseJSON[Strict]([]byte(`{"a":"1","b":"2"}`)); err != nil {
		t.Error(err)
	}
	if _, err := schema.ParseJSON[Strict]([]byte(`{"zzz":1}`)); err == nil {
		t.Error("expected an unknown field error")
	}
	assertInvalid(t, Loose{Meta: Meta{A: "1"}}, "")
	assertValid(t, Override{Meta: Meta{A: "1"}, C: "3"})
	assertEq(t, emit[Loose](t),
		`{"dependentRequired":{"a":["b"]},"properties":{"a":{"type":"string"},"b":{"type":"string"},"c":{"type":"string"}},"type":"object"}`)

	type Typo struct {
		EmbBase `schema:"requird"`
	}
	assertSchemaError[Typo](t, `unknown schema tag key "requird"`)
}

func TestCommasInTagValues(t *testing.T) {
	type S struct {
		_ any      `schema:"description=Red, green, or blue,title=S"`
		P string   `json:"p" schema:"required,pattern=^[a-z]{2,4}$,maxLength=3"`
		O string   `json:"o" schema:"pattern=^[0-9]{2,}$"`
		C string   `json:"c" schema:"anyOf=pattern=^[a-z]{2,4}$;minLength=6,description=a,  b"`
		I []string `json:"i" schema:"items:pattern=^x{1,2}$,maxItems=2"`
		E string   `json:"e" schema:"pattern=^a\\,required$"`
		N string   `json:"n" schema:"not=const=a\\,required"`
	}
	assertEq(t, emitField[S](t, "p"), `{"maxLength":3,"pattern":"^[a-z]{2,4}$","type":"string"}`)
	assertEq(t, emitField[S](t, "c"), `{"anyOf":[{"pattern":"^[a-z]{2,4}$"},{"minLength":6}],"description":"a,  b","type":"string"}`)
	assertEq(t, emitField[S](t, "i"), `{"items":{"pattern":"^x{1,2}$","type":"string"},"maxItems":2,"type":"array"}`)
	assertEq(t, emitField[S](t, "e"), `{"pattern":"^a,required$","type":"string"}`)
	assertEq(t, emitField[S](t, "n"), `{"not":{"const":"a,required"},"type":"string"}`)

	assertValid(t, S{P: "abc", O: "1234", C: "ab", I: []string{"xx"}, E: "a,required"})
	assertInvalid(t, S{}, "p")
	assertInvalid(t, S{P: "abcd"}, "p")
	assertInvalid(t, S{P: "a"}, "p")
	assertInvalid(t, S{P: "abc", O: "1"}, "o")
	assertInvalid(t, S{P: "abc", C: "abcde"}, "c")
	assertInvalid(t, S{P: "abc", I: []string{"xxx"}}, "i[0]")
	assertInvalid(t, S{P: "abc", N: "a,required"}, "n")

	m, err := schema.ToJSONSchema[S]()
	if err != nil {
		t.Fatal(err)
	}
	if m["description"] != "Red, green, or blue" || m["title"] != "S" {
		t.Errorf("got %v / %v", m["description"], m["title"])
	}

	type Typo struct {
		S string `schema:"pattern=^a,minLenght=4"`
	}
	assertSchemaError[Typo](t, "escape the comma")
	type Junk struct {
		S string `schema:"minLength=2,4}$"`
	}
	assertSchemaError[Junk](t, "unknown schema tag key")
}

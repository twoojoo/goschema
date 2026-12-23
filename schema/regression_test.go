package schema_test

import (
	"encoding/json"
	"math"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/goschema/schema"
)

// ---- helpers ----

func emit[T any](t *testing.T) string {
	t.Helper()
	m, err := schema.ToJSONSchema[T]()
	if err != nil {
		t.Fatalf("ToJSONSchema: %v", err)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	return string(b)
}

// emitField returns the emitted schema of property name of struct T.
func emitField[T any](t *testing.T, name string) string {
	t.Helper()
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal([]byte(emit[T](t)), &s); err != nil {
		t.Fatal(err)
	}
	return string(s.Properties[name])
}

func assertEq(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("\n got: %s\nwant: %s", got, want)
	}
}

func assertValid(t *testing.T, v any) {
	t.Helper()
	if err := schema.Validate(v); err != nil {
		t.Errorf("%+v: unexpected error: %v", v, err)
	}
}

func assertInvalid(t *testing.T, v any, field string) {
	t.Helper()
	ve, ok := schema.Validate(v).(schema.ValidationErrors)
	if !ok || !ve.Has(field) {
		t.Errorf("%+v: expected a ValidationErrors on %q, got %v", v, field, schema.Validate(v))
	}
}

func assertSchemaError[T any](t *testing.T, substr string) {
	t.Helper()
	var zero T
	_, emitErr := schema.ToJSONSchema[T]()
	for name, err := range map[string]error{"ToJSONSchema": emitErr, "Validate": schema.Validate(zero)} {
		if err == nil || !strings.Contains(err.Error(), substr) {
			t.Errorf("%s: expected error containing %q, got %v", name, substr, err)
		}
	}
}

// ---- crashes ----

func TestUniqueItems_NonScalar(t *testing.T) {
	type Slices struct {
		V [][]int `json:"v" schema:"uniqueItems"`
	}
	assertInvalid(t, Slices{[][]int{{1}, {2}, {1}}}, "v")
	assertValid(t, Slices{[][]int{{1}, {2}}})

	type Pointers struct {
		V []*int `json:"v" schema:"uniqueItems"`
	}
	a, b, c := 1, 1, 2
	assertInvalid(t, Pointers{[]*int{&a, &b}}, "v")
	assertValid(t, Pointers{[]*int{&a, &c}})

	type Dynamic struct {
		V []any `json:"v" schema:"uniqueItems"`
	}
	assertInvalid(t, Dynamic{[]any{map[string]any{"a": 1}, map[string]any{"a": 1}}}, "v")
	assertValid(t, Dynamic{[]any{1, "1", true, nil}})
	// Values that cannot be encoded must not panic either.
	assertInvalid(t, Dynamic{[]any{math.Inf(1), math.Inf(1)}}, "v")
	assertValid(t, Dynamic{[]any{math.Inf(1), math.Inf(-1)}})
}

type recNode struct {
	Next *recNode `json:"next"`
}
type recSlice []recSlice
type recMap map[string]recMap
type recA struct{ B []recB }
type recB struct{ A map[string]recA }

func TestRecursiveTypes_ReturnError(t *testing.T) {
	assertSchemaError[recNode](t, "recursive type")
	assertSchemaError[recSlice](t, "recursive type")
	assertSchemaError[recMap](t, "recursive type")
	assertSchemaError[recA](t, "recursive type")

	// The same type used twice without a cycle is fine.
	type Leaf struct{ X int }
	type Twice struct {
		A, B Leaf
		C    []Leaf
	}
	assertValid(t, Twice{})
}

func TestParseJSON_InterfaceType(t *testing.T) {
	v, err := schema.ParseJSON[any]([]byte(`{"a":[1]}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"a": []any{1.0}}; !reflect.DeepEqual(v, want) {
		t.Errorf("got %v", v)
	}
	if _, err := schema.ParseJSON[any]([]byte(`null`)); err == nil {
		t.Error("expected an error for null")
	}
}

func TestMultiLevelPointers(t *testing.T) {
	type S struct {
		B **bool   `json:"b" schema:"const=true"`
		S **string `json:"s" schema:"required,minLength=5"`
	}
	f, str := false, "ab"
	pf, ps := &f, &str
	assertInvalid(t, S{B: &pf, S: &ps}, "b")
	assertInvalid(t, S{B: &pf, S: &ps}, "s")
	ps = nil // non-nil pointer to a nil pointer
	assertInvalid(t, S{S: &ps}, "s")
}

// ---- numbers ----

func TestUnsignedIntegers(t *testing.T) {
	type S struct {
		N uint8  `json:"n" schema:"minimum=5,maximum=200,default=7"`
		B uint64 `json:"b" schema:"maximum=9007199254740992"`
	}
	assertInvalid(t, S{N: 1}, "n")
	assertInvalid(t, S{N: 201}, "n")
	assertValid(t, S{N: 5})
	assertInvalid(t, S{N: 5, B: 1<<53 + 1}, "b")
	assertInvalid(t, S{N: 5, B: math.MaxUint64}, "b")
	assertEq(t, emitField[S](t, "n"), `{"default":7,"maximum":200,"minimum":5,"type":"integer"}`)

	v, err := schema.ParseJSON[S]([]byte(`{}`))
	if err != nil || v.N != 7 {
		t.Errorf("got %+v, %v", v, err)
	}
}

func TestLargeIntegersComparedExactly(t *testing.T) {
	type S struct {
		Max int64 `json:"max" schema:"maximum=9007199254740992"`
		Min int64 `json:"min" schema:"minimum=-9007199254740992"`
	}
	assertValid(t, S{Max: 1 << 53, Min: -(1 << 53)})
	assertInvalid(t, S{Max: 1<<53 + 1}, "max")
	assertInvalid(t, S{Min: -(1<<53 + 1)}, "min")
}

func TestNaNFailsNumericConstraints(t *testing.T) {
	type S struct {
		Bounded float64 `json:"bounded" schema:"minimum=0,maximum=10"`
		Free    float64 `json:"free"`
	}
	assertInvalid(t, S{Bounded: math.NaN()}, "bounded")
	assertValid(t, S{Free: math.NaN()})
}

func TestMultipleOf_Precision(t *testing.T) {
	type I struct {
		N int64 `json:"n" schema:"multipleOf=10000000000"`
	}
	assertInvalid(t, I{1}, "n")
	assertValid(t, I{0})
	assertValid(t, I{-30000000000})

	type Odd struct {
		N int64 `json:"n" schema:"multipleOf=2"`
	}
	assertInvalid(t, Odd{math.MaxInt64}, "n")

	type F struct {
		N float64 `json:"n" schema:"multipleOf=0.1"`
	}
	for _, n := range []float64{0, 0.3, -0.7, 1e15, 123456789.1} {
		assertValid(t, F{n})
	}
	x, y := 0.1, 0.2
	assertValid(t, F{x + y}) // 0.30000000000000004
	for _, n := range []float64{0.05, 0.31, 1e-12, 123456789.15, math.Inf(1)} {
		assertInvalid(t, F{n}, "n")
	}

	type F32 struct {
		N float32 `json:"n" schema:"multipleOf=0.1"`
	}
	assertValid(t, F32{0.3})
	assertInvalid(t, F32{0.35}, "n")
}

func TestNumericEnum(t *testing.T) {
	type S struct {
		Opt int     `json:"opt" schema:"enum=1|2"`
		Req int     `json:"req" schema:"required,enum=0|5"`
		Ptr *int    `json:"ptr" schema:"enum=1|2"`
		F   float64 `json:"f" schema:"enum=0.5|1"`
		L   []int   `json:"l" schema:"items:enum=1|2"`
	}
	zero := 0
	assertValid(t, S{})
	assertValid(t, S{Opt: 2, Req: 5, F: 0.5, L: []int{1, 2}})
	assertInvalid(t, S{Opt: 3}, "opt")
	assertInvalid(t, S{Req: 1}, "req")
	assertInvalid(t, S{Ptr: &zero}, "ptr")
	assertInvalid(t, S{F: 0.6}, "f")
	assertInvalid(t, S{L: []int{1, 0}}, "l[1]")
	assertEq(t, emitField[S](t, "opt"), `{"enum":[1,2],"type":"integer"}`)

	type Bad struct {
		N int `json:"n" schema:"enum=1|two"`
	}
	assertSchemaError[Bad](t, "enum values must be numbers")
}

// ---- composition and items ----

func TestCompositionIsEmitted(t *testing.T) {
	type S struct {
		Any string `json:"any" schema:"anyOf=minLength=5;pattern=^x"`
		Not string `json:"not" schema:"not=const=root"`
		One int    `json:"one" schema:"oneOf=minimum=10;const=3"`
		All []int  `json:"all" schema:"allOf=minItems=1;maxItems=2"`
		B   bool   `json:"b" schema:"not=const=true"`
	}
	assertEq(t, emitField[S](t, "any"), `{"anyOf":[{"minLength":5},{"pattern":"^x"}],"type":"string"}`)
	assertEq(t, emitField[S](t, "not"), `{"not":{"const":"root"},"type":"string"}`)
	assertEq(t, emitField[S](t, "one"), `{"oneOf":[{"minimum":10},{"const":3}],"type":"integer"}`)
	assertEq(t, emitField[S](t, "all"), `{"allOf":[{"minItems":1},{"maxItems":2}],"items":{"type":"integer"},"type":"array"}`)
	assertEq(t, emitField[S](t, "b"), `{"not":{"const":true},"type":"boolean"}`)

	assertValid(t, S{Not: "alice", One: 3, All: []int{1}})
	assertInvalid(t, S{Not: "root"}, "not")
	assertInvalid(t, S{One: 4}, "one")
	assertInvalid(t, S{All: []int{1, 2, 3}}, "all")
	assertInvalid(t, S{B: true}, "b")
}

func TestItemsRefineElementSchema(t *testing.T) {
	type Item struct {
		K string `json:"k" schema:"required"`
	}
	type S struct {
		Objs []Item     `json:"objs" schema:"items:description=an item"`
		Strs []string   `json:"strs" schema:"items:minLength=3"`
		Deep [][]string `json:"deep" schema:"items:items:minLength=3"`
	}
	assertInvalid(t, S{Objs: []Item{{}}}, "objs[0].k")
	assertInvalid(t, S{Strs: []string{"abc", "a"}}, "strs[1]")
	assertInvalid(t, S{Deep: [][]string{{"abc"}, {"abc", "a"}}}, "deep[1][1]")
	assertEq(t, emitField[S](t, "strs"), `{"items":{"minLength":3,"type":"string"},"type":"array"}`)
	assertEq(t, emitField[S](t, "objs"),
		`{"items":{"description":"an item","properties":{"k":{"type":"string"}},"required":["k"],"type":"object"},"type":"array"}`)
}

func TestInterfaceFieldConstraints(t *testing.T) {
	type S struct {
		A any `json:"a" schema:"required,minLength=3,minimum=10"`
		E any `json:"e" schema:"enum=1|x|true"`
		L any `json:"l" schema:"maxItems=2,uniqueItems,items:minLength=2"`
		M any `json:"m" schema:"maxProperties=1"`
	}
	for _, a := range []any{"abc", 10, 10.5, uint(11), true} {
		assertValid(t, S{A: a})
	}
	for _, a := range []any{nil, "ab", 9, uint(9)} {
		assertInvalid(t, S{A: a}, "a")
	}
	for _, e := range []any{1, 1.0, "x", true} {
		assertValid(t, S{A: 10, E: e})
	}
	for _, e := range []any{2, "1", false, []any{1}} {
		assertInvalid(t, S{A: 10, E: e}, "e")
	}
	assertInvalid(t, S{A: 10, L: []any{"aa", "aa"}}, "l")
	assertInvalid(t, S{A: 10, L: []any{"aa", "b"}}, "l[1]")
	assertInvalid(t, S{A: 10, M: map[string]any{"a": 1, "b": 2}}, "m")
	assertEq(t, emitField[S](t, "a"), `{"minLength":3,"minimum":10}`)
	assertEq(t, emitField[S](t, "e"), `{"enum":[1,"x",true]}`)
}

// ---- emission ----

func TestAnnotationsAndDefaultsAreEmitted(t *testing.T) {
	type S struct {
		B bool    `json:"b" schema:"const=true,default=true"`
		D string  `json:"d" schema:"default=x,title=T,description=hello"`
		I *int    `json:"i" schema:"default=-3"`
		F float64 `json:"f" schema:"default=1.5"`
	}
	assertEq(t, emitField[S](t, "b"), `{"const":true,"default":true,"type":"boolean"}`)
	assertEq(t, emitField[S](t, "d"), `{"default":"x","description":"hello","title":"T","type":"string"}`)
	assertEq(t, emitField[S](t, "i"), `{"default":-3,"type":"integer"}`)
	assertEq(t, emitField[S](t, "f"), `{"default":1.5,"type":"number"}`)
}

func TestWireFormatIsEmitted(t *testing.T) {
	type S struct {
		B  []byte          `json:"b" schema:"minItems=1,maxItems=4"`
		R  json.RawMessage `json:"r"`
		IP net.IP          `json:"ip"`
		A  [2]byte         `json:"a"`
		N  int             `json:"n,string" schema:"minimum=1,enum=1|2,default=1"`
		Q  string          `json:"q,string" schema:"const=x"`
		L  []int           `json:"l,string"` // option ignored by encoding/json
	}
	assertEq(t, emitField[S](t, "b"), `{"contentEncoding":"base64","maxLength":8,"minLength":4,"type":"string"}`)
	assertEq(t, emitField[S](t, "r"), `{}`)
	assertEq(t, emitField[S](t, "ip"), `{"type":"string"}`)
	assertEq(t, emitField[S](t, "a"), `{"items":{"type":"integer"},"type":"array"}`)
	assertEq(t, emitField[S](t, "n"), `{"default":"1","enum":["1","2"],"type":"string"}`)
	assertEq(t, emitField[S](t, "q"), `{"const":"\"x\"","type":"string"}`)
	assertEq(t, emitField[S](t, "l"), `{"items":{"type":"integer"},"type":"array"}`)

	assertInvalid(t, S{N: 1, Q: "x"}, "b") // minItems still counts bytes
	assertInvalid(t, S{B: []byte("x"), Q: "x"}, "n")
}

func TestRequiredOrderIsDeterministic(t *testing.T) {
	type S struct {
		C string `json:"c" schema:"required"`
		A string `json:"a" schema:"required"`
		B string `json:"b" schema:"required"`
	}
	for range 50 {
		m, err := schema.ToJSONSchema[S]()
		if err != nil {
			t.Fatal(err)
		}
		if got := m["required"]; !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
			t.Fatalf("got %v", got)
		}
	}
}

func TestDashFieldName(t *testing.T) {
	type S struct {
		Dash    string `json:"-," schema:"required"`
		Skipped string `json:"-" schema:"required"`
	}
	assertInvalid(t, S{}, "-")
	assertValid(t, S{Dash: "x"})
	assertEq(t, emit[S](t), `{"properties":{"-":{"type":"string"}},"required":["-"],"type":"object"}`)
}

// ---- parsing and errors ----

func TestParseJSON_TrailingData(t *testing.T) {
	type S struct {
		K string `json:"k"`
	}
	for _, data := range []string{`{"k":"a"} garbage`, `{"k":"a"}{"k":"b"}`, `{"k":"a"}]`} {
		_, err := schema.ParseJSON[S]([]byte(data))
		if _, ok := err.(schema.ValidationErrors); !ok {
			t.Errorf("%s: expected ValidationErrors, got %v", data, err)
		}
	}
	if _, err := schema.ParseJSON[S]([]byte(" {\"k\":\"a\"} \n\t")); err != nil {
		t.Errorf("trailing whitespace: %v", err)
	}
}

func TestParseJSON_CustomUnmarshalError(t *testing.T) {
	type S struct {
		T time.Time `json:"t"`
	}
	_, err := schema.ParseJSON[S]([]byte(`{"t":"nope"}`))
	if _, ok := err.(schema.ValidationErrors); !ok {
		t.Errorf("expected ValidationErrors, got %T: %v", err, err)
	}
}

func TestInvalidTagsAreReported(t *testing.T) {
	type Overflow struct {
		N int8 `schema:"default=300"`
	}
	type NotInt struct {
		N int `schema:"default=abc"`
	}
	type Negative struct {
		N uint `schema:"default=-1"`
	}
	type NotBool struct {
		B bool `schema:"default=yes"`
	}
	type BadConst struct {
		B bool `schema:"const=yes"`
	}
	type BadNumber struct {
		F float64 `schema:"minimum=NaN"`
	}
	type BadPattern struct {
		P string `schema:"pattern=["`
	}
	type BadSubPattern struct {
		P string `schema:"anyOf=minLength=1;pattern=["`
	}
	type Typo struct {
		S string `schema:"minLenght=4"`
	}
	type FlagTypo struct {
		S string `schema:"minLength=4,requird"`
	}
	type SubTypo struct {
		S string `schema:"not=minLenght=4"`
	}
	type StructTypo struct {
		_ any `schema:"additionalPropertie=false"`
	}
	assertSchemaError[Overflow](t, "default is not a valid int8")
	assertSchemaError[NotInt](t, "default is not a valid int")
	assertSchemaError[Negative](t, "default is not a valid uint")
	assertSchemaError[NotBool](t, "default is not a valid bool")
	assertSchemaError[BadConst](t, "must be true or false")
	assertSchemaError[BadNumber](t, "not a finite number")
	assertSchemaError[BadPattern](t, "invalid pattern")
	assertSchemaError[BadSubPattern](t, "invalid pattern")
	assertSchemaError[Typo](t, `unknown schema tag key "minLenght"`)
	assertSchemaError[FlagTypo](t, `unknown schema tag key "requird"`)
	assertSchemaError[SubTypo](t, `unknown schema tag key "minLenght"`)
	assertSchemaError[StructTypo](t, `unknown schema tag key "additionalPropertie"`)

	// Commas inside free text are not mistaken for misspelled keys.
	type Text struct {
		_ any    `schema:"description=Hello, world, again"`
		S string `schema:"description=red, green or blue,required"`
	}
	assertInvalid(t, Text{}, "S")
}

func TestFormats_RejectImpossibleValues(t *testing.T) {
	type S struct {
		D  string `json:"date" schema:"format=date"`
		T  string `json:"time" schema:"format=time"`
		DT string `json:"date-time" schema:"format=date-time"`
		V4 string `json:"ipv4" schema:"format=ipv4"`
		V6 string `json:"ipv6" schema:"format=ipv6"`
	}
	check := func(field, value string) error {
		b, _ := json.Marshal(map[string]string{field: value})
		return schema.ValidateJSON[S](b)
	}
	valid := map[string][]string{
		"date":      {"2024-02-29"},
		"time":      {"23:59:60Z", "10:00:00", "10:00:00.5+02:00"},
		"date-time": {"2024-02-29T10:00:00Z", "2024-01-01T00:00:00.123-05:00"},
		"ipv4":      {"0.0.0.0", "255.255.255.255"},
		"ipv6":      {"::", "::1", "2001:db8::1", "::ffff:1.2.3.4"},
	}
	invalid := map[string][]string{
		"date":      {"2024-99-99", "2023-02-29", "2024-1-1"},
		"time":      {"24:00:00", "10:60:00", "10:00:00+25:00"},
		"date-time": {"2023-02-29T10:00:00Z", "2024-01-01T25:00:00Z", "2024-01-01T10:00:00", "2024-01-01"},
		"ipv4":      {"999.999.999.999", "1.2.3", "::1"},
		"ipv6":      {":::::", "abc", "1.2.3.4", "fe80::1%eth0"},
	}
	for field, values := range valid {
		for _, v := range values {
			if err := check(field, v); err != nil {
				t.Errorf("%s %q: %v", field, v, err)
			}
		}
	}
	for field, values := range invalid {
		for _, v := range values {
			if check(field, v) == nil {
				t.Errorf("%s %q: expected an error", field, v)
			}
		}
	}
}

func TestNonStringMapKeysInPath(t *testing.T) {
	type Item struct {
		K string `json:"k" schema:"required"`
	}
	type S struct {
		I map[int]Item        `json:"i"`
		T map[time.Month]Item `json:"t"`
	}
	assertInvalid(t, S{I: map[int]Item{-1: {}}}, "i.-1.k")
}

func TestValidationErrors_MarshalNonFiniteValue(t *testing.T) {
	type S struct {
		F float64 `json:"f" schema:"maximum=1"`
	}
	b, err := json.Marshal(schema.Validate(S{math.Inf(1)}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"value":"+Inf"`) {
		t.Errorf("got %s", b)
	}
}

// ---- fuzzing ----

type fuzzTarget struct {
	S string            `json:"s" schema:"minLength=2,pattern=^[a-z]+$,not=const=root"`
	U uint8             `json:"u" schema:"maximum=100,multipleOf=5"`
	F float64           `json:"f" schema:"multipleOf=0.01"`
	A any               `json:"a" schema:"enum=1|x,uniqueItems"`
	L [][]int           `json:"l" schema:"uniqueItems,items:maxItems=3"`
	M map[int]fuzzInner `json:"m"`
	B []byte            `json:"b" schema:"maxItems=8"`
}
type fuzzInner struct {
	D string `json:"d" schema:"format=date"`
	I string `json:"i" schema:"format=ipv6,default=::1"`
}

// FuzzParseJSON checks that no input panics, that every failure is a
// serialisable ValidationErrors, and that accepted values stay valid.
func FuzzParseJSON(f *testing.F) {
	f.Add([]byte(`{"s":"ab","u":5,"f":0.3,"a":1,"l":[[1],[1]],"m":{"1":{"d":"2024-01-01"}},"b":"AAA="}`))
	f.Add([]byte(`{"a":[{},{}],"f":1e308} x`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := schema.ParseJSON[fuzzTarget](data)
		if err == nil {
			if err := schema.Validate(v); err != nil {
				t.Fatalf("accepted value is invalid: %v", err)
			}
			return
		}
		ve, ok := err.(schema.ValidationErrors)
		if !ok {
			t.Fatalf("got %T: %v", err, err)
		}
		if _, err := json.Marshal(ve); err != nil {
			t.Fatalf("cannot marshal errors: %v", err)
		}
	})
}

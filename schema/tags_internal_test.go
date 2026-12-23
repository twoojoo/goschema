package schema

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseTagOptions(t *testing.T) {
	for tag, want := range map[string]map[string]string{
		``:                                 {},
		` required , minLength = 2 ,`:      {"required": "true", "minLength": "2"},
		`pattern=a,,b`:                     {"pattern": "a,,b"},
		`pattern=a,`:                       {"pattern": "a"},
		`pattern=a\,`:                      {"pattern": "a,"},
		`pattern=\d{1,2},required`:         {"pattern": `\d{1,2}`, "required": "true"},
		`pattern=a\\,required`:             {"pattern": `a\\`, "required": "true"},
		`pattern=[a,x-z],x-k=v, w`:         {"pattern": "[a,x-z]", "x-k": "v, w"},
		`description=the format, title, x`: {"description": "the format, title, x"},
		`not=const=a\,b,nullable`:          {"not": `const=a\,b`, "nullable": "true"},
	} {
		got, err := parseTagOptions(tag, isKnownFieldKey)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v, %v; want %v", tag, got, err, want)
		}
	}
}

// FuzzTagText checks that any text survives a round trip once its commas are
// escaped, without affecting the keys around it.
func FuzzTagText(f *testing.F) {
	f.Add("a,required")
	f.Add("^[a-z]{2,4}$,minLenght=4")
	f.Fuzz(func(t *testing.T, text string) {
		if strings.Contains(text, `\`) {
			t.Skip()
		}
		tag := "minLength=1,description=" + strings.ReplaceAll(text, ",", `\,`) + ",required"
		got, err := parseTagOptions(tag, isKnownFieldKey)
		want := map[string]string{"minLength": "1", "description": strings.TrimSpace(text), "required": "true"}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
}

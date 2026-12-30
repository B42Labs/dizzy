package strictyaml

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type block struct {
	Count int    `yaml:"count"`
	Kind  string `yaml:"kind"`
}

type document struct {
	Name  string   `yaml:"name"`
	Block block    `yaml:"block"`
	Ptr   *block   `yaml:"ptr"`
	Names []string `yaml:"names"`
	Items []block  `yaml:"items"`
}

// defaults is what every test decodes into, so a case shows which values a
// document leaves alone.
func defaults() document {
	return document{Name: "default", Block: block{Count: 7, Kind: "default"}}
}

// TestUnmarshal asserts a document sets the keys it gives a value and leaves
// every other default alone.
func TestUnmarshal(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want func(d *document)
	}{
		{"empty document", "", func(*document) {}},
		{"comment only", "# name: x\n", func(*document) {}},
		{"key", "name: x\n", func(d *document) { d.Name = "x" }},
		{"empty string", "name: \"\"\n", func(d *document) { d.Name = "" }},
		{"zero", "block:\n  count: 0\n", func(d *document) { d.Block.Count = 0 }},
		{"key without a value", "name:\n", func(*document) {}},
		{"block without children", "block:\n  # count: 1\n", func(*document) {}},
		{"empty block", "block: {}\n", func(*document) {}},
		{"pointer without a value", "ptr:\n", func(*document) {}},
		{"pointer to an empty block", "ptr: {}\n", func(d *document) { d.Ptr = &block{} }},
		{"list", "names: [a, \"\"]\n", func(d *document) { d.Names = []string{"a", ""} }},
		{"list of blocks", "items:\n  - count: 1\n  - {}\n", func(d *document) { d.Items = []block{{Count: 1}, {}} }},
		{"first of two documents", "name: x\n---\nname: y\n", func(d *document) { d.Name = "x" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, want := defaults(), defaults()
			tc.want(&want)
			if err := Unmarshal([]byte(tc.data), &got); err != nil {
				t.Fatalf("Unmarshal(%q) = %v, want nil", tc.data, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Unmarshal(%q) decoded %+v, want %+v", tc.data, got, want)
			}
		})
	}
}

// TestUnmarshalRejects asserts each mistake fails with an error that names it
// and its line.
func TestUnmarshalRejects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    string
		wantErr string
	}{
		{"unknown key", "name: x\nnmae: y\n", "line 2: field nmae not found in type strictyaml.document"},
		{"unknown key in a block", "block:\n  size: 1\n", "line 2: field size not found in type strictyaml.block"},
		{"unknown key in a list item", "items:\n  - size: 1\n", "line 2: field size not found in type strictyaml.block"},
		{"key given twice", "name: x\nname: y\n", `line 2: mapping key "name" already defined at line 1`},
		{"list item without a value", "names:\n  - a\n  -\n", "line 3: list item has no value"},
		{"null list item", "names: [a, ~]\n", "line 1: list item has no value"},
		{"null item in a list of blocks", "items:\n  - count: 1\n  - null\n", "line 3: list item has no value"},
		{"alias of a null as a list item", "name: &none\nnames: [*none]\n", "line 2: list item has no value"},
		{"null key", "name: x\n~: y\n", "line 2: mapping key is null"},
		{"wrong type", "block:\n  count: many\n", "line 2: cannot unmarshal !!str `many` into int"},
		{"not YAML", "name: 'x\n", "found unexpected end of stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := defaults()
			err := Unmarshal([]byte(tc.data), &got)
			if err == nil || !strings.HasPrefix(err.Error(), "yaml: ") || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Unmarshal(%q) = %v, want a yaml error containing %q", tc.data, err, tc.wantErr)
			}
		})
	}
}

// TestUnmarshalReportsEveryTypeError asserts a caller can still tell a decoding
// error by its type and gets every unknown key at once.
func TestUnmarshalReportsEveryTypeError(t *testing.T) {
	var got document
	err := Unmarshal([]byte("one: 1\ntwo: 2\n"), &got)
	var typeErr *yaml.TypeError
	if !errors.As(err, &typeErr) || len(typeErr.Errors) != 2 {
		t.Errorf("Unmarshal() = %v, want a *yaml.TypeError with 2 errors", err)
	}
}

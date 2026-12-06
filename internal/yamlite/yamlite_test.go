package yamlite

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

type sample struct {
	Name    string            `yaml:"name"`
	Port    int               `yaml:"port"`
	Enabled bool              `yaml:"enabled"`
	Timeout time.Duration     `yaml:"timeout"`
	Tags    []string          `yaml:"tags"`
	Labels  map[string]string `yaml:"labels"`
	Items   []item            `yaml:"items"`
	PEM     string            `yaml:"pem"`
	Folded  string            `yaml:"folded"`
	Ptr     *bool             `yaml:"ptr"`
	Any     any               `yaml:"any"`
}

type item struct {
	ID   string   `yaml:"id"`
	URL  string   `yaml:"url"`
	Subs []string `yaml:"subs"`
}

const doc = `---
# комментарий
name: "demo # not a comment"
port: 8080   # comment
enabled: true
timeout: 1m30s
tags: [a, 'b c', "d"]
labels:
  env: prod
  "quoted key": yes
items:
- id: one
  url: http://localhost:5000
  subs:
    - x
    - y
- id: two
  url: 'it''s'
pem: |
  -----BEGIN-----
  line # not a comment

  tail
folded: >-
  hello
  world
ptr: false
any: {a: 1, b: [true, "2"], c: ~}
`

func TestUnmarshalFull(t *testing.T) {
	var s sample
	if err := Unmarshal([]byte(doc), &s, Options{KnownFieldsOnly: true}); err != nil {
		t.Fatal(err)
	}
	if s.Name != "demo # not a comment" || s.Port != 8080 || !s.Enabled || s.Timeout != 90*time.Second {
		t.Fatalf("scalars: %+v", s)
	}
	if !reflect.DeepEqual(s.Tags, []string{"a", "b c", "d"}) {
		t.Fatalf("tags: %#v", s.Tags)
	}
	if s.Labels["env"] != "prod" || s.Labels["quoted key"] != "yes" {
		t.Fatalf("labels: %#v", s.Labels)
	}
	if len(s.Items) != 2 || s.Items[0].URL != "http://localhost:5000" || !reflect.DeepEqual(s.Items[0].Subs, []string{"x", "y"}) || s.Items[1].URL != "it's" {
		t.Fatalf("items: %#v", s.Items)
	}
	if s.PEM != "-----BEGIN-----\nline # not a comment\n\ntail\n" {
		t.Fatalf("pem: %q", s.PEM)
	}
	if s.Folded != "hello world" {
		t.Fatalf("folded: %q", s.Folded)
	}
	if s.Ptr == nil || *s.Ptr {
		t.Fatalf("ptr: %v", s.Ptr)
	}
	m := s.Any.(map[string]any)
	if m["a"] != int64(1) || m["c"] != nil || !reflect.DeepEqual(m["b"], []any{true, "2"}) {
		t.Fatalf("any: %#v", s.Any)
	}
}

func TestErrors(t *testing.T) {
	cases := map[string]string{
		"dup":      "a: 1\na: 2\n",
		"tab":      "a:\n\tb: 1\n",
		"anchor":   "a: &x 1\n",
		"unknown":  "nope: 1\n",
		"type":     "port: abc\n",
		"bool":     "enabled: yes\n",
		"indent":   "name: a\n   port: 1\n",
		"multidoc": "name: a\n---\nname: b\n",
		"unterm":   "name: \"abc\n",
		"dur":      "timeout: 10\n",
		"seqtype":  "tags: abc\n",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			var s sample
			if err := Unmarshal([]byte(in), &s, Options{KnownFieldsOnly: true}); err == nil {
				t.Fatalf("expected error for %q", in)
			}
		})
	}
}

func TestEmptyAndNull(t *testing.T) {
	var s sample
	s.Port = 7
	for _, in := range []string{"", "# only comment\n", "---\n", "port: ~\n", "port:\n"} {
		if err := Unmarshal([]byte(in), &s, Options{KnownFieldsOnly: true}); err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if s.Port != 7 {
			t.Fatalf("null must keep default, got %d", s.Port)
		}
	}
}

func TestExpand(t *testing.T) {
	var s sample
	err := Unmarshal([]byte("name: ${X}\n"), &s, Options{Expand: func(v string) (string, error) {
		return strings.ReplaceAll(v, "${X}", "expanded"), nil
	}})
	if err != nil || s.Name != "expanded" {
		t.Fatalf("got %q, %v", s.Name, err)
	}
}

func TestMerge(t *testing.T) {
	a, _ := Parse([]byte("name: a\nport: 1\ntags: [x]\nitems:\n- id: one\nlabels: {k: v}\n"))
	b, _ := Parse([]byte("port: 2\ntags: [y]\nitems:\n- id: two\nlabels: {k2: v2}\n"))
	var s sample
	if err := Decode(Merge(a, b, map[string]bool{"items": true}), &s, Options{KnownFieldsOnly: true}); err != nil {
		t.Fatal(err)
	}
	if s.Name != "a" || s.Port != 2 || !reflect.DeepEqual(s.Tags, []string{"y"}) || len(s.Items) != 2 || len(s.Labels) != 2 {
		t.Fatalf("merge: %+v", s)
	}
}

func TestNestedSeqAndCRLF(t *testing.T) {
	var v any
	if err := Unmarshal([]byte("a:\r\n  - - 1\r\n    - 2\r\n  - b: c\r\n"), &v, Options{}); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"a": []any{[]any{int64(1), int64(2)}, map[string]any{"b": "c"}}}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("got %#v", v)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(doc))
	f.Add([]byte("a: [1, {b: c}]\n- x\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = Parse(data) // не должно паниковать
	})
}

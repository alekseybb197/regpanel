package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseMessage(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr int
	}{
		{"ok request", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, 0},
		{"ok string id", `{"jsonrpc":"2.0","id":"abc","method":"ping"}`, 0},
		{"ok notification", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 0},
		{"empty", ``, CodeParseError},
		{"whitespace", "  \n\t", CodeParseError},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, CodeInvalidRequest},
		{"not object", `"hello"`, CodeParseError},
		{"bad json", `{"jsonrpc":`, CodeParseError},
		{"wrong version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, CodeInvalidRequest},
		{"no method", `{"jsonrpc":"2.0","id":1}`, CodeInvalidRequest},
		{"array id", `{"jsonrpc":"2.0","id":[1],"method":"ping"}`, CodeInvalidRequest},
		{"object id", `{"jsonrpc":"2.0","id":{},"method":"ping"}`, CodeInvalidRequest},
		{"null id", `{"jsonrpc":"2.0","id":null,"method":"ping"}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseMessage([]byte(tc.in), 0)
			if tc.wantErr == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Code != tc.wantErr {
				t.Fatalf("want code %d, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestParseMessageTooLarge(t *testing.T) {
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", 100) + `"}}`
	_, err := ParseMessage([]byte(big), 50)
	if err == nil || err.Code != CodeInvalidRequest || !strings.Contains(err.Message, "too large") {
		t.Fatalf("want too-large error, got %v", err)
	}
}

func TestDecodeParams(t *testing.T) {
	var out struct {
		A string `json:"a"`
	}
	if e := DecodeParams(nil, &out); e != nil {
		t.Fatalf("empty params: %v", e)
	}
	if e := DecodeParams(json.RawMessage(`null`), &out); e != nil {
		t.Fatalf("null params: %v", e)
	}
	if e := DecodeParams(json.RawMessage(`[]`), &out); e == nil || e.Code != CodeInvalidParams {
		t.Fatalf("array params: %v", e)
	}
	if e := DecodeParams(json.RawMessage(`{"a":1}`), &out); e == nil || e.Code != CodeInvalidParams {
		t.Fatalf("bad type: %v", e)
	}
}

func FuzzParseMessage(f *testing.F) {
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	f.Add([]byte(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"x","arguments":{}}}`))
	f.Add([]byte(`[]`))
	f.Add([]byte(``))
	f.Add([]byte("\xff\xfe"))
	f.Add([]byte(strings.Repeat("[", 1000)))
	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := ParseMessage(data, 1<<20)
		if err == nil && req == nil {
			t.Fatal("nil request without error")
		}
		if err != nil && req != nil {
			t.Fatal("request returned with error")
		}
	})
}

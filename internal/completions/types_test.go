package completions

import (
	"encoding/json"
	"testing"
)

// A replayed tool call must always serialize its "arguments" key, even when
// empty: the gateway's provider deserializer rejects a tool_call without the
// key with HTTP 422 "missing field `arguments`".
func TestFuncCallAlwaysSerializesArguments(t *testing.T) {
	got, err := json.Marshal(ToolCall{ID: "c1", Type: "function", Function: FuncCall{Name: "heartbeat"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"c1","type":"function","function":{"name":"heartbeat","arguments":""}}`
	if string(got) != want {
		t.Fatalf("FuncCall JSON = %s, want %s", got, want)
	}
}

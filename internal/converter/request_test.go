package converter

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dncore/synapse-protocol-adapter/internal/completions"
	"github.com/dncore/synapse-protocol-adapter/internal/responses"
)

func TestConvertRequest_StringInput(t *testing.T) {
	req := &responses.Request{Model: "m1", Input: responses.Input{String: "hello"}}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 1 || out.Messages[0].Role != "user" || out.Messages[0].Content.String != "hello" {
		t.Fatalf("unexpected messages: %+v", out.Messages)
	}
	if out.Model != "m1" {
		t.Fatalf("model not forwarded")
	}
}

func TestConvertRequest_InstructionsBecomeSystem(t *testing.T) {
	req := &responses.Request{
		Model:        "m",
		Instructions: "be terse",
		Input:        responses.Input{String: "hi"},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 2 {
		t.Fatalf("want 2 messages, got %d", len(out.Messages))
	}
	if out.Messages[0].Role != "system" || out.Messages[0].Content.String != "be terse" {
		t.Fatalf("instructions not prepended as system: %+v", out.Messages[0])
	}
}

func TestConvertRequest_InstructionsDuplicatedWhenSystemPresent(t *testing.T) {
	req := &responses.Request{
		Model:        "m",
		Instructions: "be terse",
		Input: responses.Input{Items: []responses.Item{
			{Type: "message", Role: "system", Content: &responses.ItemContent{String: "existing"}},
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "hi"}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 2 {
		t.Fatalf("instructions must not duplicate when system message exists; got %d messages", len(out.Messages))
	}
}

func TestConvertRequest_RolesAndParts(t *testing.T) {
	req := &responses.Request{
		Model: "m",
		Input: responses.Input{Items: []responses.Item{
			{Type: "message", Role: "developer", Content: &responses.ItemContent{String: "dev rules"}},
			{Type: "message", Role: "user", Content: &responses.ItemContent{Parts: []responses.ContentPart{
				{Type: "input_text", Text: "look"},
				{Type: "input_image", ImageURL: "data:image/png;base64,AAA"},
			}}},
			{Type: "message", Role: "assistant", Content: &responses.ItemContent{String: "sure"}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 3 {
		t.Fatalf("want 3 messages, got %d", len(out.Messages))
	}
	if out.Messages[0].Role != "system" {
		t.Fatalf("developer must normalize to system for provider compatibility: %+v", out.Messages[0])
	}
	parts := out.Messages[1].Content.Parts
	if len(parts) != 2 || parts[0].Type != "text" || parts[1].Type != "image_url" || parts[1].ImageURL.URL != "data:image/png;base64,AAA" {
		t.Fatalf("content parts misconverted: %+v", parts)
	}
}

// An empty input_text part must keep its "text" field on the chat wire. The
// Codex app turns a hook's empty additionalContext into a developer message
// whose only part is input_text "" (measured 2026-12-22), and the shared
// gateway's deepseek channel rejects a text part without the field with
// HTTP 422 "missing field `text`" — which streaming clients see only as
// "Provider returned 422".
func TestConvertRequest_EmptyTextPartKeepsTextField(t *testing.T) {
	req := &responses.Request{
		Model: "deepseek-v4.1-flash",
		Input: responses.Input{Items: []responses.Item{
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "hi"}},
			{Type: "message", Role: "developer", Content: &responses.ItemContent{Parts: []responses.ContentPart{
				{Type: "input_text", Text: ""},
			}}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"role":"system","content":[{"type":"text","text":""}]}`
	if !strings.Contains(string(body), want) {
		t.Fatalf("empty text part lost its text field:\n%s", body)
	}
}

// A replayed function_call whose arguments are empty, blank, or missing must
// still carry a JSON arguments value on the chat wire. Codex records a call
// whose arguments never arrived as "" (a heartbeat call in the stuck thread,
// 2026-12-25), and the gateway's provider deserializer rejects a tool_call
// without the key with HTTP 422 "missing field `arguments`" — which the
// gateway streams as the bare "Provider returned 422", so every later
// request replaying that history failed identically. "{}" is the canonical
// empty-argument object.
func TestConvertRequest_EmptyFunctionCallArgumentsNormalized(t *testing.T) {
	req := &responses.Request{
		Model: "deepseek-v4.1-flash",
		Input: responses.Input{Items: []responses.Item{
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "hi"}},
			{Type: "function_call", CallID: "call_empty", Name: "heartbeat", Arguments: strPtr("")},
			{Type: "function_call", CallID: "call_missing", Name: "heartbeat"},
			{Type: "function_call", CallID: "call_blank", Name: "heartbeat", Arguments: strPtr("   ")},
			{Type: "function_call", CallID: "call_ok", Name: "get_weather", Arguments: strPtr(`{"city":"SF"}`)},
			{Type: "function_call_output", CallID: "call_empty", Output: &responses.OutputContent{String: "unsupported call: heartbeat"}},
			{Type: "function_call_output", CallID: "call_missing", Output: &responses.OutputContent{String: "unsupported call: heartbeat"}},
			{Type: "function_call_output", CallID: "call_blank", Output: &responses.OutputContent{String: "unsupported call: heartbeat"}},
			{Type: "function_call_output", CallID: "call_ok", Output: &responses.OutputContent{String: "{}"}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 6 {
		t.Fatalf("want 6 messages (user, assistant, 4 tool), got %d: %+v", len(out.Messages), out.Messages)
	}
	calls := out.Messages[1].ToolCalls
	if len(calls) != 4 {
		t.Fatalf("want 4 merged tool calls, got %d", len(calls))
	}
	for i := 0; i < 3; i++ {
		if calls[i].Function.Arguments != "{}" {
			t.Fatalf("call %d (%s): arguments = %q, want {}", i, calls[i].ID, calls[i].Function.Arguments)
		}
	}
	if calls[3].Function.Arguments != `{"city":"SF"}` {
		t.Fatalf("non-empty arguments altered: %q", calls[3].Function.Arguments)
	}
	body, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(body), `"arguments":"{}"`); n != 3 {
		t.Fatalf("want 3 normalized arguments on the chat wire, got %d:\n%s", n, body)
	}
	if strings.Contains(string(body), `"function":{"name":"heartbeat"}`) {
		t.Fatalf("a heartbeat tool_call reached the chat wire without arguments:\n%s", body)
	}
}

func TestConvertRequest_ToolLoop(t *testing.T) {
	req := &responses.Request{
		Model: "m",
		Input: responses.Input{Items: []responses.Item{
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "weather?"}},
			{Type: "function_call", CallID: "call_1", Name: "get_weather", Arguments: strPtr(`{"city":"SF"}`)},
			{Type: "function_call_output", CallID: "call_1", Output: &responses.OutputContent{String: `{"temp":21}`}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 3 {
		t.Fatalf("want 3 messages, got %d", len(out.Messages))
	}
	assistant := out.Messages[1]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("function_call item misconverted: %+v", assistant)
	}
	tc := assistant.ToolCalls[0]
	if tc.ID != "call_1" || tc.Type != "function" || tc.Function.Name != "get_weather" || tc.Function.Arguments != `{"city":"SF"}` {
		t.Fatalf("tool call fields wrong: %+v", tc)
	}
	toolMsg := out.Messages[2]
	if toolMsg.Role != "tool" || toolMsg.ToolCallID != "call_1" || toolMsg.Content.String != `{"temp":21}` {
		t.Fatalf("function_call_output misconverted: %+v", toolMsg)
	}
}

// The Codex app can inject a user message (a goal edit) between an
// assistant's tool_calls and the function_call_output items answering them
// (measured 2026-12-15 on the deployed relay). Chat providers reject tool
// messages that do not directly follow the assistant tool_calls message, so
// conversion moves the matching tool messages next to the call and keeps the
// interrupted messages behind them.
func TestConvertRequest_InterleavedMessageBetweenToolCallsAndOutputs(t *testing.T) {
	req := &responses.Request{
		Model: "deepseek-v4.1-flash",
		Input: responses.Input{Items: []responses.Item{
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "run two commands"}},
			{Type: "function_call", CallID: "call_1", Name: "exec_command", Arguments: strPtr(`{"cmd":"a"}`)},
			{Type: "function_call", CallID: "call_2", Name: "exec_command", Arguments: strPtr(`{"cmd":"b"}`)},
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "goal edited"}},
			{Type: "function_call_output", CallID: "call_1", Output: &responses.OutputContent{String: "out-a"}},
			{Type: "function_call_output", CallID: "call_2", Output: &responses.OutputContent{String: "out-b"}},
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "goal context"}},
			{Type: "message", Role: "developer", Content: &responses.ItemContent{String: "<command_sessions>running 1</command_sessions>"}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	wantRoles := []string{"user", "assistant", "tool", "tool", "user", "user", "system"}
	if len(out.Messages) != len(wantRoles) {
		t.Fatalf("want %d messages, got %d: %+v", len(wantRoles), len(out.Messages), out.Messages)
	}
	for i, want := range wantRoles {
		if out.Messages[i].Role != want {
			t.Fatalf("message %d: want role %q, got %q (%+v)", i, want, out.Messages[i].Role, out.Messages)
		}
	}
	if len(out.Messages[1].ToolCalls) != 2 ||
		out.Messages[1].ToolCalls[0].ID != "call_1" || out.Messages[1].ToolCalls[1].ID != "call_2" {
		t.Fatalf("assistant tool_calls lost: %+v", out.Messages[1])
	}
	if out.Messages[2].ToolCallID != "call_1" || out.Messages[2].Content.String != "out-a" ||
		out.Messages[3].ToolCallID != "call_2" || out.Messages[3].Content.String != "out-b" {
		t.Fatalf("tool messages not moved directly after the tool_calls: %+v / %+v", out.Messages[2], out.Messages[3])
	}
	if out.Messages[4].Content.String != "goal edited" ||
		out.Messages[5].Content.String != "goal context" ||
		out.Messages[6].Content.String != "<command_sessions>running 1</command_sessions>" {
		t.Fatalf("interrupted messages lost or reordered: %+v", out.Messages[4:])
	}
}

// A block whose tool outputs are missing cannot be made valid by reordering,
// and dropping messages would lose history; the order is left untouched.
func TestConvertRequest_InterleavedIncompleteToolBlockUntouched(t *testing.T) {
	req := &responses.Request{
		Model: "m",
		Input: responses.Input{Items: []responses.Item{
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "run"}},
			{Type: "function_call", CallID: "call_1", Name: "exec_command", Arguments: strPtr(`{"cmd":"a"}`)},
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "mid"}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	wantRoles := []string{"user", "assistant", "user"}
	if len(out.Messages) != len(wantRoles) {
		t.Fatalf("want %d messages, got %d", len(wantRoles), len(out.Messages))
	}
	for i, want := range wantRoles {
		if out.Messages[i].Role != want {
			t.Fatalf("message %d: want role %q, got %q", i, want, out.Messages[i].Role)
		}
	}
}

func TestConvertRequest_ToolsAndChoice(t *testing.T) {
	strict := true
	req := &responses.Request{
		Model: "m",
		Input: responses.Input{String: "hi"},
		Tools: []responses.Tool{{
			Type: "function", Name: "get_weather", Description: "d",
			Parameters: json.RawMessage(`{"type":"object"}`), Strict: &strict,
		}},
		ToolChoice: json.RawMessage(`{"type":"function","name":"get_weather"}`),
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Tools) != 1 {
		t.Fatalf("tools lost")
	}
	tool := out.Tools[0]
	if tool.Type != "function" || tool.Function.Name != "get_weather" ||
		tool.Function.Description != "d" || string(tool.Function.Parameters) != `{"type":"object"}` || tool.Function.Strict != &strict {
		t.Fatalf("tool def misconverted: %+v", tool)
	}
	var choice struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(out.ToolChoice, &choice); err != nil {
		t.Fatal(err)
	}
	if choice.Type != "function" || choice.Function.Name != "get_weather" {
		t.Fatalf("tool_choice misconverted: %s", out.ToolChoice)
	}
}

func TestConvertRequest_ParametersPassthrough(t *testing.T) {
	maxTok := 100
	temp := 0.5
	req := &responses.Request{
		Model:           "m",
		Input:           responses.Input{String: "hi"},
		MaxOutputTokens: &maxTok,
		Temperature:     &temp,
		Stream:          true,
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if *out.MaxTokens != 100 || *out.Temperature != 0.5 {
		t.Fatalf("scalar params lost: %+v", out)
	}
	if !out.Stream || out.StreamOptions == nil || !out.StreamOptions.IncludeUsage {
		t.Fatalf("streaming must request usage: %+v", out.StreamOptions)
	}
}

// gpt-6 ids once made function tools and reasoning_effort mutually exclusive,
// so every tool-bearing turn had to carry an explicit "none" — Codex sends
// tools on every turn, so that override decided the shape of all its traffic.
// Re-measured 2026-10-13: luna accepts every value in its set with tools
// present, so the override is gone and only the fallback remains.
func TestConvertRequest_GPT6ToolTurnEffort(t *testing.T) {
	tool := []responses.Tool{{Type: "function", Name: "get_time"}}
	mk := func(model, effort string, withTools bool) *completions.Request {
		req := &responses.Request{Model: model, Input: responses.Input{String: "hi"}}
		if withTools {
			req.Tools = tool
		}
		if effort != "" {
			req.Reasoning = &responses.Reasoning{Effort: effort}
		}
		out, err := ConvertRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := mk("gpt-6-luna", "high", true); got.ReasoningEffort != "high" {
		t.Fatalf("gpt-6-luna with tools must keep the requested effort, got %q", got.ReasoningEffort)
	}
	if got := mk("gpt-6-luna", "", true); got.ReasoningEffort != "none" {
		t.Fatalf("gpt-6-luna with tools and no effort must fall back to none, got %q", got.ReasoningEffort)
	}
	// Without tools the model reasons normally; the fallback is tools-only.
	if got := mk("gpt-6-luna", "high", false); got.ReasoningEffort != "high" {
		t.Fatalf("gpt-6-luna without tools must keep the requested effort, got %q", got.ReasoningEffort)
	}
	// The rule must not leak onto sibling families that accept both.
	if got := mk("gpt-5.6-luna", "high", true); got.ReasoningEffort != "high" {
		t.Fatalf("gpt-5.6 with tools must keep the requested effort, got %q", got.ReasoningEffort)
	}
}

// gpt-6 rejects `max_tokens` outright ("Use 'max_completion_tokens'
// instead"); other models keep the classic field name.
func TestConvertRequest_MaxTokensFieldByModel(t *testing.T) {
	maxTok := 1000
	mk := func(model string) map[string]json.RawMessage {
		req := &responses.Request{Model: model, Input: responses.Input{String: "hi"}, MaxOutputTokens: &maxTok}
		out, err := ConvertRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	gpt6 := mk("gpt-6-luna")
	if string(gpt6["max_completion_tokens"]) != "1000" || gpt6["max_tokens"] != nil {
		t.Fatalf("gpt-6 must send max_completion_tokens only, got %v", gpt6)
	}
	other := mk("kimi-k2.8")
	if string(other["max_tokens"]) != "1000" || other["max_completion_tokens"] != nil {
		t.Fatalf("non-gpt-6 must keep max_tokens only, got %v", other)
	}
}

// gpt-6 refuses temperature/top_p while reasoning is ON, and accepts them
// once the effort is "none" — so the converter keeps them in the shapes that
// turn reasoning off (tools present, or an explicit "none") and drops them
// everywhere else. Measured against the gateway on 2026-09-30.
func TestConvertRequest_GPT6SamplingParams(t *testing.T) {
	temp, topP := 0.7, 0.9
	tool := []responses.Tool{{Type: "function", Name: "get_time"}}
	tests := []struct {
		name        string
		model       string
		effort      string
		withTools   bool
		wantDropped bool
	}{
		{name: "reasoning on via explicit effort", model: "gpt-6-luna", effort: "high", wantDropped: true},
		{name: "reasoning on by default when effort is omitted", model: "gpt-6-luna", wantDropped: true},
		{name: "tools keep the client effort, sampling is dropped while reasoning is on", model: "gpt-6-luna", effort: "high", withTools: true, wantDropped: true},
		{name: "explicit none without tools keeps sampling", model: "gpt-6-luna", effort: "none"},
		{name: "other families keep sampling untouched", model: "glm-5.3", effort: "high"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &responses.Request{
				Model:       tc.model,
				Input:       responses.Input{String: "hi"},
				Temperature: &temp,
				TopP:        &topP,
			}
			if tc.effort != "" {
				req.Reasoning = &responses.Reasoning{Effort: tc.effort}
			}
			if tc.withTools {
				req.Tools = tool
			}
			out, err := ConvertRequest(req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantDropped {
				if out.Temperature != nil || out.TopP != nil {
					t.Fatalf("sampling params must be dropped while reasoning is on, got temp=%v top_p=%v", out.Temperature, out.TopP)
				}
				return
			}
			if out.Temperature == nil || out.TopP == nil {
				t.Fatalf("sampling params must survive, got temp=%v top_p=%v", out.Temperature, out.TopP)
			}
		})
	}
}

func TestConvertRequest_ResponseFormatJSONSchema(t *testing.T) {
	req := &responses.Request{
		Model:           "m",
		Input:           responses.Input{String: "hi"},
		ResponseFormat:  json.RawMessage(`{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object"},"strict":true}}`),
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
			Strict bool            `json:"strict"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(out.ResponseFormat, &rf); err != nil {
		t.Fatal(err)
	}
	if rf.Type != "json_schema" || rf.JSONSchema.Name != "out" || !rf.JSONSchema.Strict || string(rf.JSONSchema.Schema) != `{"type":"object"}` {
		t.Fatalf("json_schema misconverted: %s", out.ResponseFormat)
	}
}

// Codex (Guardian auto-review) sends the official Responses text.format
// shape, which flattens name/schema/strict onto the format object itself
// instead of nesting them under "json_schema".
func TestConvertRequest_ResponseFormatJSONSchemaFlatTextFormat(t *testing.T) {
	req := &responses.Request{
		Model: "m",
		Input: responses.Input{String: "hi"},
		Text: &responses.TextFormat{
			Format: json.RawMessage(`{"type":"json_schema","name":"codex_output_schema","schema":{"type":"object","properties":{"outcome":{"type":"string"}},"required":["outcome"]},"strict":true}`),
		},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
			Strict bool            `json:"strict"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(out.ResponseFormat, &rf); err != nil {
		t.Fatal(err)
	}
	if rf.Type != "json_schema" || rf.JSONSchema.Name != "codex_output_schema" || !rf.JSONSchema.Strict {
		t.Fatalf("flat text.format misconverted: %s", out.ResponseFormat)
	}
	var schema map[string]any
	if err := json.Unmarshal(rf.JSONSchema.Schema, &schema); err != nil || schema["type"] != "object" {
		t.Fatalf("schema lost: %s (%v)", rf.JSONSchema.Schema, err)
	}
}

// Codex's guardian approval reviewer sends a flat text.format without a
// name. Chat completions validates name to be non-empty, so an empty one
// turns every review into an upstream 400; the converter must synthesize
// a default while preserving explicit names.
func TestConvertRequest_JSONSchemaNameDefault(t *testing.T) {
	convert := func(format string) string {
		t.Helper()
		req := &responses.Request{
			Model: "m",
			Input: responses.Input{String: "hi"},
			Text:  &responses.TextFormat{Format: json.RawMessage(format)},
		}
		out, err := ConvertRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		var rf struct {
			JSONSchema struct {
				Name string `json:"name"`
			} `json:"json_schema"`
		}
		if err := json.Unmarshal(out.ResponseFormat, &rf); err != nil {
			t.Fatal(err)
		}
		return rf.JSONSchema.Name
	}

	got := convert(`{"type":"json_schema","strict":false,"schema":{"type":"object","properties":{"outcome":{"type":"string"}},"required":["outcome"]}}`)
	if got != "final_output" {
		t.Fatalf("nameless text.format must get a default name, got %q", got)
	}
	got = convert(`{"type":"json_schema","name":"keep","schema":{"type":"object"}}`)
	if got != "keep" {
		t.Fatalf("explicit name must be preserved, got %q", got)
	}
}

func TestConvertRequest_Errors(t *testing.T) {
	prev := "resp_1"
	cases := []struct {
		name string
		req  *responses.Request
	}{
		{"previous_response_id", &responses.Request{Model: "m", Input: responses.Input{String: "x"}, PreviousResponseID: &prev}},
		{"empty input", &responses.Request{Model: "m"}},
		{"only unknown items", &responses.Request{Model: "m", Input: responses.Input{Items: []responses.Item{{Type: "web_search_call"}}}}},
		{"json_schema without schema", &responses.Request{Model: "m", Input: responses.Input{String: "x"}, Text: &responses.TextFormat{Format: json.RawMessage(`{"type":"json_schema","name":"n"}`)}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ConvertRequest(tc.req); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

// Unknown item types and roles in replayed history must not kill the
// session: they are dropped while the rest of the conversation converts.
func TestConvertRequest_LenientHistory(t *testing.T) {
	req := &responses.Request{
		Model: "m",
		Input: responses.Input{Items: []responses.Item{
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "hi"}},
			{Type: "custom_tool_call", Name: "patch"},
			{Type: "local_shell_call"},
			{Type: "message", Role: "wizard", Content: &responses.ItemContent{String: "??"}},
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "there"}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 2 {
		t.Fatalf("want 2 messages after lenient dropping, got %d: %+v", len(out.Messages), out.Messages)
	}
}

func TestConvertRequest_ReasoningItemDropped(t *testing.T) {
	req := &responses.Request{
		Model: "m",
		Input: responses.Input{Items: []responses.Item{
			{Type: "reasoning"},
			{Type: "message", Role: "user", Content: &responses.ItemContent{String: "hi"}},
		}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 1 {
		t.Fatalf("reasoning item should be dropped; got %d messages", len(out.Messages))
	}
}

// roundTrip marshals a chat request and asserts the JSON shape compiles.
func TestConvertRequest_Marshalable(t *testing.T) {
	req := &responses.Request{
		Model: "m",
		Input: responses.Input{String: "hi"},
		Tools: []responses.Tool{{Type: "function", Name: "f"}},
	}
	out, err := ConvertRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(out); err != nil {
		t.Fatal(err)
	}
	_ = completions.Request{} // keep the package anchored for future tests
}

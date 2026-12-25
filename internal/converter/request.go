// Package converter implements the pure protocol translation between the
// Responses API (client side) and Chat Completions (upstream side). All
// functions are pure or hold only per-request state, so the package is
// safe for arbitrary concurrent use.
package converter

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/dncore/synapse-protocol-adapter/internal/completions"
	"github.com/dncore/synapse-protocol-adapter/internal/responses"
)

// IsGPT6 reports whether the model id names a gpt-6-family model
// (case-insensitive substring, so dated and aliased ids match). Exported
// so the passthrough rewriter (internal/server) applies the same family
// rule as the converter.
func IsGPT6(model string) bool {
	return strings.Contains(strings.ToLower(model), "gpt-6")
}

// ConvertRequest translates a Responses API request into a Chat Completions
// request. It returns an error suitable for surfacing to the client as 400
// when the request cannot be represented losslessly (e.g. it relies on
// server-side session state).
func ConvertRequest(req *responses.Request) (*completions.Request, error) {
	if req.PreviousResponseID != nil && *req.PreviousResponseID != "" {
		return nil, errors.New("previous_response_id is not supported: this proxy is stateless and does not store responses; send the full conversation in input")
	}

	msgs, err := convertMessages(req)
	if err != nil {
		return nil, err
	}

	out := &completions.Request{
		Model:             req.Model,
		Messages:          msgs,
		Tools:             convertTools(req.Tools),
		ToolChoice:        convertToolChoice(req.ToolChoice),
		Temperature:       req.Temperature,
		TopP:               req.TopP,
		Stream:             req.Stream,
		ParallelToolCalls:  req.ParallelToolCalls,
		User:               req.User,
	}
	// max_output_tokens maps to chat's max_tokens; the family dialect below
	// renames it for models whose API renamed the field.
	if req.MaxOutputTokens != nil {
		out.MaxTokens = req.MaxOutputTokens
	}
	// Responses reasoning effort has a direct chat equivalent on providers
	// that support it (OpenAI reasoning_effort, Gemini thinking budget
	// bridges); providers without it ignore unknown fields.
	if req.Reasoning != nil && req.Reasoning.Effort != "" {
		out.ReasoningEffort = req.Reasoning.Effort
	}
	ApplyChatDialect(req.Model, out)
	if req.Stream {
		out.StreamOptions = &completions.StreamOptions{IncludeUsage: true}
	}
	if rf, err := convertResponseFormat(req); err != nil {
		return nil, err
	} else if rf != nil {
		out.ResponseFormat = rf
	}
	return out, nil
}

// ApplyChatDialect applies the per-model-family chat request rules that every
// conversion route must honor (Responses→Chat and Anthropic→Chat alike).
// Rules are measured facts about the shared gateway, dated in the comments;
// see modelcaps.go for the per-model measurements and the README's
// "Model-family constraints" for the family-level ones.
//
//	gpt-6: max_tokens → max_completion_tokens   (only the latter is accepted)
//	       tools present → an explicit reasoning_effort from the model's own
//	       set (see NormalizeGPT6Effort) and no temperature/top_p
//	       no tools → sampling stays on the ids that accept it
//
// Call it after the request is assembled: it only moves/replaces/removes
// fields the caller set, never invents one beyond the effort the shape needs.
func ApplyChatDialect(model string, out *completions.Request) {
	if !IsGPT6(model) {
		return
	}
	if out.MaxTokens != nil && out.MaxCompletionTokens == nil {
		out.MaxCompletionTokens = out.MaxTokens
		out.MaxTokens = nil
	}
	hasTools := len(out.Tools) > 0
	out.ReasoningEffort = NormalizeGPT6Effort(model, out.ReasoningEffort, hasTools)
	if GPT6StripsSampling(model, hasTools, out.ReasoningEffort) {
		out.Temperature = nil
		out.TopP = nil
	}
}

// convertMessages builds the chat message list from instructions + input.
// The legacy `prompt` field is honored as a fallback when `input` is empty.
func convertMessages(req *responses.Request) ([]completions.Message, error) {
	input := req.Input
	if input.String == "" && len(input.Items) == 0 {
		input = req.Prompt
	}

	// Replayed calls name their tool the way the client stores it; the model
	// only knows the flattened spelling (see namespace.go).
	namespaces := namespaceIndex(req.Tools)

	var msgs []completions.Message

	hasSystem := false
	if input.String != "" {
		msgs = append(msgs, completions.Message{
			Role:    "user",
			Content: completions.MessageContent{String: input.String},
		})
	} else {
		for i := range input.Items {
			item := &input.Items[i]
			switch item.Type {
			case "message":
				m, err := convertMessageItem(item)
				if err != nil {
					return nil, err
				}
				if m == nil {
					continue // unknown role in replayed history; skip
				}
				if m.Role == "system" {
					hasSystem = true
				}
				msgs = append(msgs, *m)
			case "function_call":
				// A replayed call with no arguments must still carry
				// "arguments" on the chat wire. The gateway's provider
				// deserializer rejects a tool_call without the key with
				// HTTP 422 "missing field `arguments`" (measured
				// 2026-12-25), and the gateway's streamed wrapper hides
				// that text behind "Provider returned 422". Codex records
				// a function_call whose arguments never arrived as "",
				// replays it on every later request of the thread, and so
				// one such item wedges the whole session. "{}" is the
				// canonical empty-argument JSON (the same value the
				// Anthropic route sends for tool_use with no input).
				arguments := "{}"
				if item.Arguments != nil && strings.TrimSpace(*item.Arguments) != "" {
					arguments = *item.Arguments
				}
				call := completions.ToolCall{
					// Some clients put the id only in `id` when replaying
					// history; accept either key.
					ID:   orEmpty(item.CallID, item.ID),
					Type: "function",
					Function: completions.FuncCall{
						Name:      historyCallName(namespaces, item),
						Arguments: arguments,
					},
				}
				// Merge into the previous assistant message when the client
				// replayed parallel calls as consecutive items: chat
				// semantics are ONE assistant message with N tool_calls,
				// and several providers reject back-to-back assistant turns.
				if n := len(msgs); n > 0 && msgs[n-1].Role == "assistant" {
					msgs[n-1].ToolCalls = append(msgs[n-1].ToolCalls, call)
				} else {
					msgs = append(msgs, completions.Message{
						Role:      "assistant",
						ToolCalls: []completions.ToolCall{call},
					})
				}
			case "function_call_output":
				msgs = append(msgs, completions.Message{
					Role:       "tool",
					ToolCallID: item.CallID,
					Content:    toolOutputContent(item.Output),
				})
			case "reasoning":
				// Reasoning items carry no chat-completions equivalent and
				// no forward-relevant payload; drop them.
			default:
				// Unknown item types (e.g. custom_tool_call, local_shell_call
				// produced by a native Responses endpoint in an earlier turn)
				// are dropped rather than rejected: replayed history must not
				// kill the session over items this route cannot represent.
				continue
			}
		}
	}

	if req.Instructions != "" && !hasSystem {
		sys := completions.Message{
			Role:    "system",
			Content: completions.MessageContent{String: req.Instructions},
		}
		msgs = append([]completions.Message{sys}, msgs...)
	}

	msgs = normalizeToolMessageOrder(msgs)

	if len(msgs) == 0 {
		return nil, errors.New("input must not be empty")
	}
	return msgs, nil
}

// normalizeToolMessageOrder enforces the chat-completions contract that the
// tool messages answering an assistant message directly follow it.
//
// The Responses input pairs function_call and function_call_output items by
// call_id, not by adjacency, and some clients exploit that: the Codex app
// injected a goal-edit user message between an assistant's two function_calls
// and the function_call_outputs answering them (measured 2026-12-15), which
// converted into assistant(tool_calls) → user → tool → tool. Providers reject
// that shape ("Messages with role 'tool' must be a response to a preceding
// message with 'tool_calls'"), and because the client replays the same
// history every following request fails identically.
//
// The interrupted block is therefore put back into chat order: all tool
// messages answering the assistant's calls move directly after it, and the
// messages that sat between them follow in their original order. A block
// whose calls cannot all be matched ahead (another assistant tool turn in
// the way, or a missing output) is left untouched — reordering cannot make
// it valid, and silently dropping anything would lose history.
func normalizeToolMessageOrder(msgs []completions.Message) []completions.Message {
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role != "assistant" || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		pending := make(map[string]struct{}, len(msgs[i].ToolCalls))
		for _, c := range msgs[i].ToolCalls {
			if c.ID != "" {
				pending[c.ID] = struct{}{}
			}
		}
		if len(pending) == 0 {
			continue
		}

		var tools, deferred []completions.Message
		j := i + 1
		for ; j < len(msgs) && len(pending) > 0; j++ {
			m := msgs[j]
			if m.Role == "tool" {
				if _, ok := pending[m.ToolCallID]; ok {
					delete(pending, m.ToolCallID)
					tools = append(tools, m)
					continue
				}
			} else if m.Role == "assistant" && len(m.ToolCalls) > 0 {
				break // another tool turn before these are answered
			}
			deferred = append(deferred, m)
		}
		if len(pending) > 0 {
			continue // incomplete block: keep the original order
		}
		if len(deferred) == 0 {
			continue // already contiguous
		}

		reordered := make([]completions.Message, 0, len(msgs))
		reordered = append(reordered, msgs[:i+1]...)
		reordered = append(reordered, tools...)
		reordered = append(reordered, deferred...)
		reordered = append(reordered, msgs[j:]...)
		msgs = reordered
		i += len(tools) // next iteration visits the first deferred message
	}
	return msgs
}

// convertMessageItem translates a Responses message item into a chat
// message, mapping content part types. A nil return means "skip": the item
// carries no chat representation (unknown role in replayed history).
func convertMessageItem(item *responses.Item) (*completions.Message, error) {
	role := item.Role
	switch role {
	case "developer":
		// OpenAI chat treats developer≈system; many OpenAI-compatible
		// backends only accept "system", and nothing is lost by unifying.
		role = "system"
	case "system", "user", "assistant", "tool":
	default:
		return nil, nil
	}

	m := completions.Message{Role: role}
	content := item.Content
	if content == nil {
		content = &responses.ItemContent{}
	}
	if content.String != "" {
		m.Content = completions.MessageContent{String: content.String}
	} else {
		parts := make([]completions.ContentPart, 0, len(content.Parts))
		for _, p := range content.Parts {
			switch p.Type {
			case "input_text", "output_text", "summary_text":
				parts = append(parts, completions.ContentPart{Type: "text", Text: p.Text})
			case "refusal":
				// Prior refusals replayed as conversation history: surface
				// the refusal text as plain text for chat backends.
				parts = append(parts, completions.ContentPart{Type: "text", Text: p.Refusal})
			case "input_image":
				parts = append(parts, completions.ContentPart{
					Type:     "image_url",
					ImageURL: &completions.ImageURL{URL: p.ImageURL},
				})
			default:
				// Unknown part types (input_file, guarded_text, ...) are
				// dropped rather than rejected.
				continue
			}
		}
		m.Content = completions.MessageContent{Parts: parts}
	}
	return &m, nil
}

// toolOutputContent flattens a tool output (string or typed parts) into a
// chat tool-message content. String outputs pass through verbatim; part
// arrays are joined as their text/image-url parts.
func toolOutputContent(out *responses.OutputContent) completions.MessageContent {
	if out == nil {
		return completions.MessageContent{}
	}
	if out.Parts == nil {
		return completions.MessageContent{String: out.String}
	}
	parts := make([]completions.ContentPart, 0, len(out.Parts))
	for _, p := range out.Parts {
		switch p.Type {
		case "input_image", "output_image", "image_url":
			parts = append(parts, completions.ContentPart{
				Type:     "image_url",
				ImageURL: &completions.ImageURL{URL: p.ImageURL},
			})
		default: // output_text and anything text-like
			parts = append(parts, completions.ContentPart{Type: "text", Text: p.Text})
		}
	}
	if len(parts) == 0 {
		return completions.MessageContent{String: ""}
	}
	return completions.MessageContent{Parts: parts}
}

// convertTools maps flattened Responses tool definitions to the nested chat
// completions shape.
//
// A "namespace" wrapper has no chat equivalent, but its members do: they are
// flattened under their qualified name so the model can call them at all (see
// namespace.go for the round trip). Built-in tool types with no function shape
// (web_search, image_generation, …) are still dropped — chat completions has
// no representation for them.
func convertTools(tools []responses.Tool) []completions.Tool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]completions.Tool, 0, len(tools))
	add := func(name, description string, params json.RawMessage, strict *bool) {
		out = append(out, completions.Tool{
			Type: "function",
			Function: completions.Function{
				Name:        name,
				Description: description,
				Parameters:  withObjectType(params),
				Strict:      strict,
			},
		})
	}
	for _, t := range tools {
		switch t.Type {
		case "", "function":
			add(t.Name, t.Description, t.Parameters, t.Strict)
		case "namespace":
			for _, nt := range t.Tools {
				if nt.Type != "" && nt.Type != "function" {
					continue
				}
				add(flatToolName(t.Name, nt.Name), nt.Description, nt.Parameters, nt.Strict)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// withObjectType ensures a JSON-schema parameters blob carries the
// top-level "type":"object" several providers require; a missing or empty
// schema gets a minimal one.
func withObjectType(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage(`{"type":"object"}`)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw // not an object schema; pass through untouched
	}
	if _, ok := m["type"]; !ok {
		m["type"] = json.RawMessage(`"object"`)
		if out, err := json.Marshal(m); err == nil {
			return out
		}
	}
	return raw
}

func orEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// convertToolChoice normalizes tool_choice between the two shapes.
// String forms ("auto", "none", "required") pass through. Object forms
// seen in the wild:
//   - {"type":"function","name":...}             (Responses flattened)
//   - {"type":"function","function":{"name":…}}  (chat shape echoed back)
//   - {"type":"auto"|"none"|"required"|"tool"}    (Cursor IDE style)
//
// Notably {"type":"none"} must NOT degrade to "auto": that would re-enable
// the tools the client explicitly disabled.
func convertToolChoice(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "auto", "none", "required":
			return raw
		}
		return json.RawMessage(`"auto"`)
	}

	var obj struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return json.RawMessage(`"auto"`)
	}

	switch obj.Type {
	case "auto", "none":
		return json.RawMessage(`"` + obj.Type + `"`)
	case "required", "tool", "any":
		// "tool"/"any" without a function name mean "use some tool".
		return json.RawMessage(`"required"`)
	case "function":
		name := obj.Name
		if obj.Function != nil {
			name = obj.Function.Name
		}
		if name == "" {
			return json.RawMessage(`"required"`)
		}
		out, err := json.Marshal(map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": name,
			},
		})
		if err != nil {
			return json.RawMessage(`"auto"`)
		}
		return out
	}
	return json.RawMessage(`"auto"`)
}

// convertResponseFormat resolves the effective response format from either
// response_format or the legacy text.format field and, when it is a
// json_schema variant, rewrites it into chat completions shape. The chat and
// responses shapes are identical for json_object and text, and differ only
// in nesting for json_schema, so only that branch rewrites the payload.
func convertResponseFormat(req *responses.Request) (json.RawMessage, error) {
	raw := req.ResponseFormat
	if len(raw) == 0 && req.Text != nil {
		raw = req.Text.Format
	}
	if len(raw) == 0 {
		return nil, nil
	}

	var probe struct {
		Type       string          `json:"type"`
		JSONSchema json.RawMessage `json:"json_schema"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("invalid response_format: %w", err)
	}

	switch probe.Type {
	case "json_schema":
		// Two nestings carry name/schema/strict in the wild: the official
		// Responses text.format shape flattens them onto the format object
		// itself (Codex/Guardian structured output sends this), while the
		// chat completions shape nests them under "json_schema". Accept
		// both; the nested form wins when both are present.
		payload := probe.JSONSchema
		if len(payload) == 0 {
			payload = raw
		}
		var schema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
			Strict *bool           `json:"strict"`
		}
		if err := json.Unmarshal(payload, &schema); err != nil {
			return nil, fmt.Errorf("invalid json_schema in response_format: %w", err)
		}
		if len(schema.Schema) == 0 {
			return nil, errors.New("invalid json_schema in response_format: missing schema")
		}
		name := schema.Name
		if name == "" {
			// Codex's guardian approval reviewer sends text.format without
			// a name; chat completions validates name to be non-empty, so
			// an empty one turns every review into an upstream 400. The
			// name is cosmetic for enforcement — supply a default.
			name = "final_output"
		}
		type chatSchema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
			Strict *bool           `json:"strict,omitempty"`
		}
		out, err := json.Marshal(struct {
			Type       string     `json:"type"`
			JSONSchema chatSchema `json:"json_schema"`
		}{"json_schema", chatSchema{Name: name, Schema: schema.Schema, Strict: schema.Strict}})
		if err != nil {
			return nil, err
		}
		return out, nil
	case "json_object", "text", "":
		return raw, nil
	default:
		return nil, fmt.Errorf("unsupported response_format type %q", probe.Type)
	}
}

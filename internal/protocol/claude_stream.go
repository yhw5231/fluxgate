package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
)

// A whitespace-only delta is still a token. Trimming it corrupts both text and
// JSON strings, especially when a stream travels through the Responses bridge.
func streamText(content any) string {
	if text, ok := content.(string); ok {
		return text
	}
	parts, _ := array(content)
	var text strings.Builder
	for _, raw := range parts {
		part, _ := object(raw)
		text.WriteString(rawString(part["text"]))
	}
	return text.String()
}

type claudeToChatTranslator struct {
	chat      responsesToChatTranslator
	tools     map[int]int
	arguments map[int]bool
	usage     map[string]any
}

func (t *claudeToChatTranslator) handle(event sseEvent) ([]byte, bool) {
	if strings.TrimSpace(event.data) == "[DONE]" {
		return t.finish(), true
	}
	var payload map[string]any
	if json.Unmarshal([]byte(event.data), &payload) != nil || payload == nil {
		return nil, false
	}
	kind := stringField(payload, "type")
	if kind == "" {
		kind = event.name
	}
	index := intField(payload, "index")
	switch kind {
	case "message_start":
		message, _ := object(payload["message"])
		t.chat.id = stringField(message, "id")
		t.chat.model = stringField(message, "model")
		t.captureUsage(message["usage"])
		return t.chat.ensureRole(), false
	case "content_block_start":
		block, _ := object(payload["content_block"])
		switch stringField(block, "type") {
		case "text":
			return t.delta(map[string]any{"content": rawString(block["text"])}), false
		case "thinking":
			return t.delta(map[string]any{"reasoning_content": rawString(block["thinking"])}), false
		case "tool_use":
			chatIndex := len(t.tools)
			t.tools[index] = chatIndex
			t.chat.hasTools = true
			arguments := ""
			if input, ok := object(block["input"]); ok && len(input) > 0 {
				arguments = string(compactJSON(input))
				t.arguments[index] = true
			}
			return t.delta(map[string]any{"tool_calls": []any{map[string]any{"index": chatIndex, "id": block["id"], "type": "function", "function": map[string]any{"name": block["name"], "arguments": arguments}}}}), false
		}
	case "content_block_delta":
		delta, _ := object(payload["delta"])
		switch stringField(delta, "type") {
		case "text_delta":
			return t.delta(map[string]any{"content": rawString(delta["text"])}), false
		case "thinking_delta":
			return t.delta(map[string]any{"reasoning_content": rawString(delta["thinking"])}), false
		case "input_json_delta":
			if toolIndex, ok := t.tools[index]; ok {
				fragment := rawString(delta["partial_json"])
				if fragment == "" {
					return nil, false
				}
				t.arguments[index] = true
				return t.delta(map[string]any{"tool_calls": []any{map[string]any{"index": toolIndex, "function": map[string]any{"arguments": fragment}}}}), false
			}
		}
	case "content_block_stop":
		if toolIndex, ok := t.tools[index]; ok && !t.arguments[index] {
			t.arguments[index] = true
			return t.delta(map[string]any{"tool_calls": []any{map[string]any{"index": toolIndex, "function": map[string]any{"arguments": "{}"}}}}), false
		}
	case "message_delta":
		delta, _ := object(payload["delta"])
		if reason := stringField(delta, "stop_reason"); reason != "" {
			t.chat.finishReason = claudeFinishToChat(reason)
		}
		t.captureUsage(payload["usage"])
	case "message_stop":
		return t.finish(), true
	case "error":
		return t.chat.fail(eventErrorMessage(payload)), true
	}
	return nil, false
}

func (t *claudeToChatTranslator) delta(delta map[string]any) []byte {
	out := t.chat.ensureRole()
	return append(out, chatDataFrame(t.chat.chunk(delta, nil, nil))...)
}

func (t *claudeToChatTranslator) captureUsage(raw any) {
	if usage, ok := object(raw); ok {
		for name, value := range usage {
			t.usage[name] = value
		}
		t.chat.usage = claudeUsageToChat(t.usage)
	}
}

func (t *claudeToChatTranslator) finish() []byte { return t.chat.complete() }

type chatToClaudeTranslator struct {
	started   bool
	finished  bool
	model     string
	id        string
	textIndex int
	textOpen  bool
	nextIndex int
	tools     map[int]int
	reason    string
	usage     map[string]any
}

func claudeFrame(kind string, payload map[string]any) []byte {
	return responsesEventFrame(kind, payload)
}

func (t *chatToClaudeTranslator) start(payload map[string]any) []byte {
	if t.started {
		return nil
	}
	t.started = true
	t.id = stringField(payload, "id")
	if t.id == "" {
		t.id = "msg_fluxgate"
	}
	t.model = stringField(payload, "model")
	return claudeFrame("message_start", map[string]any{"message": map[string]any{
		"id": t.id, "type": "message", "role": "assistant", "model": t.model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
	}})
}

func (t *chatToClaudeTranslator) handle(event sseEvent) ([]byte, bool) {
	if strings.TrimSpace(event.data) == "[DONE]" {
		return t.finish(), true
	}
	var payload map[string]any
	if json.Unmarshal([]byte(event.data), &payload) != nil || payload == nil {
		return nil, false
	}
	if _, failed := payload["error"]; failed {
		t.finished = true
		return claudeFrame("error", map[string]any{"error": map[string]any{"type": "api_error", "message": eventErrorMessage(payload)}}), true
	}
	out := t.start(payload)
	if usage, ok := object(payload["usage"]); ok {
		t.usage = usage
	}
	choices, _ := array(payload["choices"])
	for _, rawChoice := range choices {
		choice, _ := object(rawChoice)
		// Anthropic serves one answer, so ignore alternative OpenAI choices.
		if intField(choice, "index") != 0 {
			continue
		}
		delta, _ := object(choice["delta"])
		if text := streamText(delta["content"]); text != "" {
			if !t.textOpen {
				t.textOpen = true
				t.textIndex = t.nextIndex
				t.nextIndex++
				out = append(out, claudeFrame("content_block_start", map[string]any{"index": t.textIndex, "content_block": map[string]any{"type": "text", "text": ""}})...)
			}
			out = append(out, claudeFrame("content_block_delta", map[string]any{"index": t.textIndex, "delta": map[string]any{"type": "text_delta", "text": text}})...)
		}
		calls, _ := array(delta["tool_calls"])
		for _, rawCall := range calls {
			call, _ := object(rawCall)
			chatIndex := intField(call, "index")
			index, opened := t.tools[chatIndex]
			function, _ := object(call["function"])
			if !opened {
				index = t.nextIndex
				t.nextIndex++
				t.tools[chatIndex] = index
				id := stringField(call, "id")
				if id == "" {
					id = fmt.Sprintf("toolu_%s_%d", shortID(t.id), chatIndex)
				}
				out = append(out, claudeFrame("content_block_start", map[string]any{"index": index, "content_block": map[string]any{"type": "tool_use", "id": id, "name": function["name"], "input": map[string]any{}}})...)
			}
			if arguments := rawString(function["arguments"]); arguments != "" {
				out = append(out, claudeFrame("content_block_delta", map[string]any{"index": index, "delta": map[string]any{"type": "input_json_delta", "partial_json": arguments}})...)
			}
		}
		if reason := stringField(choice, "finish_reason"); reason != "" {
			t.reason = chatFinishToClaude(reason)
		}
	}
	return out, false
}

func (t *chatToClaudeTranslator) finish() []byte {
	if t.finished {
		return nil
	}
	t.finished = true
	out := t.start(nil)
	// Every opened block has a unique index, in opening order.
	for index := 0; index < t.nextIndex; index++ {
		out = append(out, claudeFrame("content_block_stop", map[string]any{"index": index})...)
	}
	reason := t.reason
	if reason == "" {
		reason = "end_turn"
		if len(t.tools) > 0 {
			reason = "tool_use"
		}
	}
	out = append(out, claudeFrame("message_delta", map[string]any{"delta": map[string]any{"stop_reason": reason, "stop_sequence": nil}, "usage": chatUsageToClaude(t.usage)})...)
	return append(out, claudeFrame("message_stop", map[string]any{})...)
}

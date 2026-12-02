package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

func claudeFinishToChat(reason string) string {
	switch reason {
	case "tool_use":
		return "tool_calls"
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}

func chatFinishToClaude(reason string) string {
	switch reason {
	case "tool_calls", "function_call":
		return "tool_use"
	case "length":
		return "max_tokens"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

// Anthropic's input_tokens excludes cache reads and writes. OpenAI's prompt
// count includes them, with cache reads also stated in the details object.
func claudeUsageToChat(usage map[string]any) map[string]any {
	if usage == nil {
		return nil
	}
	input, _ := usageNumber(usage, "input_tokens")
	output, _ := usageNumber(usage, "output_tokens")
	read, _ := usageNumber(usage, "cache_read_input_tokens")
	write, _ := usageNumber(usage, "cache_creation_input_tokens")
	prompt := input + read + write
	converted := map[string]any{"prompt_tokens": prompt, "completion_tokens": output, "total_tokens": prompt + output}
	if read > 0 {
		converted["prompt_tokens_details"] = map[string]any{"cached_tokens": read}
	}
	return converted
}

func chatUsageToClaude(usage map[string]any) map[string]any {
	input, _ := usageNumber(usage, "prompt_tokens")
	output, _ := usageNumber(usage, "completion_tokens")
	converted := map[string]any{"input_tokens": input, "output_tokens": output}
	if details, ok := object(usage["prompt_tokens_details"]); ok {
		if cached, ok := usageNumber(details, "cached_tokens"); ok && cached >= 0 && cached <= input {
			converted["input_tokens"] = input - cached
			converted["cache_read_input_tokens"] = cached
		}
	}
	return converted
}

func claudeAnswerToChat(raw []byte) ([]byte, error) {
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil || answer == nil {
		return nil, errors.New("invalid Claude answer")
	}
	blocks, ok := array(answer["content"])
	if !ok || answer["type"] != "message" {
		return nil, errors.New("the upstream answer is not a Claude message")
	}
	text, reasoning := "", ""
	calls := make([]any, 0)
	for _, rawBlock := range blocks {
		block, _ := object(rawBlock)
		switch stringField(block, "type") {
		case "text":
			text += rawString(block["text"])
		case "thinking":
			reasoning += rawString(block["thinking"])
		case "tool_use":
			calls = append(calls, map[string]any{"id": block["id"], "type": "function", "function": map[string]any{"name": block["name"], "arguments": string(compactJSON(block["input"]))}})
		}
	}
	message := map[string]any{"role": "assistant", "content": text}
	if len(calls) > 0 {
		message["tool_calls"] = calls
		if text == "" {
			message["content"] = nil
		}
	}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	converted := map[string]any{
		"id": answer["id"], "object": "chat.completion", "created": time.Now().Unix(), "model": answer["model"],
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": claudeFinishToChat(stringField(answer, "stop_reason"))}},
	}
	if usage, ok := object(answer["usage"]); ok {
		converted["usage"] = claudeUsageToChat(usage)
	}
	return json.Marshal(converted)
}

func chatAnswerToClaude(raw []byte) ([]byte, error) {
	var answer chatAnswer
	if err := json.Unmarshal(raw, &answer); err != nil || len(answer.Choices) == 0 {
		return nil, errors.New("the upstream answer carries no chat choices")
	}
	choice := answer.Choices[0]
	content := make([]any, 0, 1+len(choice.Message.ToolCalls))
	if text := anyText(decodeContent(choice.Message.Content)); text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for index, call := range choice.Message.ToolCalls {
		input := map[string]any{}
		if call.Function.Arguments != "" {
			if err := json.Unmarshal([]byte(call.Function.Arguments), &input); err != nil || input == nil {
				return nil, errors.New("the tool answer carries invalid JSON arguments")
			}
		}
		id := call.ID
		if id == "" {
			id = fmt.Sprintf("toolu_%s_%d", shortID(answer.ID), index)
		}
		content = append(content, map[string]any{"type": "tool_use", "id": id, "name": call.Function.Name, "input": input})
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	reason := "end_turn"
	if choice.FinishReason != nil {
		reason = chatFinishToClaude(*choice.FinishReason)
	} else if len(choice.Message.ToolCalls) > 0 {
		reason = "tool_use"
	}
	id := answer.ID
	if id == "" {
		id = fmt.Sprintf("msg_fluxgate_%d", time.Now().UnixNano())
	}
	usage, _ := decodeObject(answer.Usage)
	return json.Marshal(map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": answer.Model,
		"content": content, "stop_reason": reason, "stop_sequence": nil, "usage": chatUsageToClaude(usage),
	})
}

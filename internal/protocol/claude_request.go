package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Claude requires an output budget even when an OpenAI caller omitted one.
const defaultClaudeMaxTokens = 4096

// rawString preserves whitespace in content and incremental JSON arguments.
func rawString(value any) string {
	text, _ := value.(string)
	return text
}

func chatRequestToClaude(request map[string]any) (map[string]any, error) {
	if n, ok := request["n"].(float64); ok && n > 1 {
		return nil, errors.New("Claude Messages cannot return several choices")
	}
	messages, ok := array(request["messages"])
	if !ok || len(messages) == 0 {
		return nil, errors.New("the request carries no messages")
	}
	system := make([]any, 0)
	conversation := make([]any, 0, len(messages))
	for index, raw := range messages {
		message, ok := object(raw)
		if !ok {
			return nil, fmt.Errorf("message %d is not an object", index)
		}
		role := stringField(message, "role")
		parts, err := chatContentToClaude(message["content"])
		if err != nil {
			return nil, fmt.Errorf("message %d: %w", index, err)
		}
		switch role {
		case "system", "developer":
			for _, rawPart := range parts {
				part, _ := object(rawPart)
				if part["type"] != "text" {
					return nil, errors.New("Claude system instructions must be text")
				}
			}
			system = append(system, parts...)
			continue
		case "tool", "function":
			id := stringField(message, "tool_call_id")
			if id == "" {
				return nil, fmt.Errorf("message %d has no tool_call_id", index)
			}
			parts = []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": parts}}
			role = "user"
		case "assistant":
			calls, _ := array(message["tool_calls"])
			for _, rawCall := range calls {
				call, _ := object(rawCall)
				function, _ := object(call["function"])
				if stringField(call, "id") == "" || stringField(function, "name") == "" {
					return nil, errors.New("a tool call requires an identifier and a name")
				}
				input := map[string]any{}
				if arguments := rawString(function["arguments"]); arguments != "" {
					if err := json.Unmarshal([]byte(arguments), &input); err != nil || input == nil {
						return nil, errors.New("tool call arguments must be a JSON object")
					}
				}
				parts = append(parts, map[string]any{"type": "tool_use", "id": call["id"], "name": function["name"], "input": input})
			}
		case "user":
		default:
			return nil, fmt.Errorf("Claude cannot represent role %q", role)
		}
		if len(parts) == 0 {
			return nil, fmt.Errorf("message %d has no convertible content", index)
		}
		conversation = appendClaudeMessage(conversation, role, parts)
	}
	if len(conversation) == 0 {
		return nil, errors.New("Claude requires a conversation in addition to system instructions")
	}
	converted := map[string]any{"messages": conversation, "max_tokens": defaultClaudeMaxTokens}
	copyModel(request, converted)
	copyField(request, converted, "stream", "temperature", "top_p")
	if budget, ok := numberFrom(request, "max_completion_tokens", "max_tokens"); ok {
		converted["max_tokens"] = budget
	}
	if len(system) > 0 {
		converted["system"] = system
	}
	if stop, ok := request["stop"].(string); ok {
		converted["stop_sequences"] = []any{stop}
	} else if stop, ok := array(request["stop"]); ok {
		converted["stop_sequences"] = stop
	}
	if user := stringField(request, "user"); user != "" {
		converted["metadata"] = map[string]any{"user_id": user}
	}
	tools, err := chatToolsForClaude(request["tools"])
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		converted["tools"] = tools
		choice := map[string]any{"type": "auto"}
		switch raw := request["tool_choice"].(type) {
		case string:
			switch raw {
			case "required":
				choice["type"] = "any"
			case "auto", "none":
				choice["type"] = raw
			default:
				return nil, errors.New("unsupported tool_choice")
			}
		case map[string]any:
			function, _ := object(raw["function"])
			if raw["type"] != "function" || stringField(function, "name") == "" {
				return nil, errors.New("unsupported tool_choice")
			}
			choice = map[string]any{"type": "tool", "name": function["name"]}
		}
		if parallel, ok := boolField(request, "parallel_tool_calls"); ok {
			choice["disable_parallel_tool_use"] = !parallel
		}
		converted["tool_choice"] = choice
	}
	if format, ok := object(request["response_format"]); ok {
		switch stringField(format, "type") {
		case "json_schema":
			schema, _ := object(format["json_schema"])
			converted["output_config"] = map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema["schema"]}}
		case "json_object":
			return nil, errors.New("Claude requires an explicit JSON schema for structured output")
		}
	}
	return converted, nil
}

// Consecutive messages of one role become one Messages turn, including parallel
// tool results which Claude expects together in the following user message.
func appendClaudeMessage(messages []any, role string, content []any) []any {
	if len(messages) > 0 {
		previous, _ := object(messages[len(messages)-1])
		if previous["role"] == role {
			parts, _ := array(previous["content"])
			previous["content"] = append(parts, content...)
			return messages
		}
	}
	return append(messages, map[string]any{"role": role, "content": content})
}

func chatContentToClaude(content any) ([]any, error) {
	if text, ok := content.(string); ok {
		if text == "" {
			return nil, nil
		}
		return []any{map[string]any{"type": "text", "text": text}}, nil
	}
	if content == nil {
		return nil, nil
	}
	parts, ok := array(content)
	if !ok {
		return nil, errors.New("content must be text or a list")
	}
	converted := make([]any, 0, len(parts))
	for _, raw := range parts {
		part, ok := object(raw)
		if !ok {
			return nil, errors.New("content block must be an object")
		}
		switch stringField(part, "type") {
		case "text":
			converted = append(converted, map[string]any{"type": "text", "text": rawString(part["text"])})
		case "image_url":
			url, _ := chatImage(part["image_url"])
			source := map[string]any{"type": "url", "url": url}
			if strings.HasPrefix(url, "data:") {
				header, data, found := strings.Cut(strings.TrimPrefix(url, "data:"), ",")
				if !found || !strings.HasSuffix(header, ";base64") || data == "" {
					return nil, errors.New("Claude requires base64 image data")
				}
				source = map[string]any{"type": "base64", "media_type": strings.TrimSuffix(header, ";base64"), "data": data}
			}
			if url == "" {
				return nil, errors.New("image has no URL")
			}
			converted = append(converted, map[string]any{"type": "image", "source": source})
		default:
			return nil, fmt.Errorf("Claude cannot represent content block %q", stringField(part, "type"))
		}
	}
	return converted, nil
}

func chatToolsForClaude(raw any) ([]any, error) {
	if raw == nil {
		return nil, nil
	}
	tools, ok := array(raw)
	if !ok {
		return nil, errors.New("tools must be a list")
	}
	converted := make([]any, 0, len(tools))
	for _, rawTool := range tools {
		tool, _ := object(rawTool)
		function, _ := object(tool["function"])
		if tool["type"] != "function" || stringField(function, "name") == "" {
			return nil, errors.New("Claude conversion supports named function tools only")
		}
		schema := function["parameters"]
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		item := map[string]any{"name": function["name"], "input_schema": schema}
		copyField(function, item, "description", "strict")
		converted = append(converted, item)
	}
	return converted, nil
}

func claudeRequestToChat(request map[string]any) (map[string]any, error) {
	conversation, ok := array(request["messages"])
	if !ok || len(conversation) == 0 {
		return nil, errors.New("the Messages request carries no messages")
	}
	messages := make([]any, 0, len(conversation)+1)
	if request["system"] != nil {
		parts, err := claudeContentToChat(request["system"])
		if err != nil {
			return nil, err
		}
		messages = append(messages, map[string]any{"role": "system", "content": parts})
	}
	for index, raw := range conversation {
		message, ok := object(raw)
		if !ok || (message["role"] != "user" && message["role"] != "assistant") {
			return nil, fmt.Errorf("Messages turn %d has an invalid role", index)
		}
		role := stringField(message, "role")
		if text, ok := message["content"].(string); ok {
			messages = append(messages, map[string]any{"role": role, "content": text})
			continue
		}
		blocks, ok := array(message["content"])
		if !ok {
			return nil, errors.New("Messages content must be text or a list")
		}
		parts, calls := make([]any, 0), make([]any, 0)
		flush := func() {
			if len(parts) == 0 && len(calls) == 0 {
				return
			}
			item := map[string]any{"role": role, "content": parts}
			if len(calls) > 0 {
				item["tool_calls"] = calls
			}
			messages = append(messages, item)
			parts, calls = make([]any, 0), make([]any, 0)
		}
		for _, rawBlock := range blocks {
			block, _ := object(rawBlock)
			switch stringField(block, "type") {
			case "tool_use":
				if role != "assistant" || stringField(block, "id") == "" || stringField(block, "name") == "" {
					return nil, errors.New("invalid tool_use block")
				}
				input, ok := object(block["input"])
				if !ok {
					return nil, errors.New("tool_use input must be an object")
				}
				calls = append(calls, map[string]any{"id": block["id"], "type": "function", "function": map[string]any{"name": block["name"], "arguments": string(compactJSON(input))}})
			case "tool_result":
				if role != "user" || stringField(block, "tool_use_id") == "" {
					return nil, errors.New("invalid tool_result block")
				}
				flush()
				content, err := claudeContentToChat(block["content"])
				if err != nil {
					return nil, err
				}
				messages = append(messages, map[string]any{"role": "tool", "tool_call_id": block["tool_use_id"], "content": content})
			case "thinking", "redacted_thinking":
				// Signed thinking has no portable OpenAI input representation.
			default:
				content, err := claudeContentToChat([]any{rawBlock})
				if err != nil {
					return nil, err
				}
				converted, _ := array(content)
				parts = append(parts, converted...)
			}
		}
		flush()
	}
	converted := map[string]any{"messages": messages}
	copyModel(request, converted)
	copyField(request, converted, "stream", "temperature", "top_p", "max_tokens")
	if stream, _ := boolField(request, "stream"); stream {
		converted["stream_options"] = map[string]any{"include_usage": true}
	}
	if stop := request["stop_sequences"]; stop != nil {
		converted["stop"] = stop
	}
	if metadata, ok := object(request["metadata"]); ok {
		if user := stringField(metadata, "user_id"); user != "" {
			converted["user"] = user
		}
	}
	if rawTools := request["tools"]; rawTools != nil {
		tools, ok := array(rawTools)
		if !ok {
			return nil, errors.New("tools must be a list")
		}
		convertedTools := make([]any, 0, len(tools))
		for _, rawTool := range tools {
			tool, _ := object(rawTool)
			if kind := stringField(tool, "type"); (kind != "" && kind != "custom") || stringField(tool, "name") == "" {
				return nil, errors.New("Claude built-in tools cannot be converted to function tools")
			}
			function := map[string]any{"name": tool["name"], "parameters": tool["input_schema"]}
			copyField(tool, function, "description", "strict")
			convertedTools = append(convertedTools, map[string]any{"type": "function", "function": function})
		}
		converted["tools"] = convertedTools
	}
	if choice, ok := object(request["tool_choice"]); ok {
		switch stringField(choice, "type") {
		case "auto", "none":
			converted["tool_choice"] = choice["type"]
		case "any":
			converted["tool_choice"] = "required"
		case "tool":
			converted["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": choice["name"]}}
		}
		if disabled, ok := boolField(choice, "disable_parallel_tool_use"); ok {
			converted["parallel_tool_calls"] = !disabled
		}
	}
	if config, ok := object(request["output_config"]); ok {
		if format, ok := object(config["format"]); ok && format["type"] == "json_schema" {
			converted["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "response", "schema": format["schema"], "strict": true}}
		}
	}
	return converted, nil
}

func claudeContentToChat(content any) (any, error) {
	if content == nil {
		return "", nil
	}
	if text, ok := content.(string); ok {
		return text, nil
	}
	blocks, ok := array(content)
	if !ok {
		return nil, errors.New("Claude content must be text or a list")
	}
	parts := make([]any, 0, len(blocks))
	for _, rawBlock := range blocks {
		block, _ := object(rawBlock)
		switch stringField(block, "type") {
		case "text":
			parts = append(parts, map[string]any{"type": "text", "text": rawString(block["text"])})
		case "image":
			source, _ := object(block["source"])
			url := stringField(source, "url")
			if source["type"] == "base64" {
				url = "data:" + stringField(source, "media_type") + ";base64," + rawString(source["data"])
			}
			if url == "" {
				return nil, errors.New("Claude image has no convertible source")
			}
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		default:
			return nil, fmt.Errorf("content block %q cannot be converted to OpenAI", stringField(block, "type"))
		}
	}
	return parts, nil
}

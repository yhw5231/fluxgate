package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ConversationTurnCount counts user-originated turns in a conversational
// request. It returns applicable=false for non-conversational routes and the
// stateless Responses compact endpoint. A Responses continuation counts only
// the new input here; the proxy adds the stored count from previous_response_id.
//
// A turn is counted from the user's side of the conversation. Assistant
// messages, system/developer instructions, and tool call/result bookkeeping do
// not add turns. This matches the useful client-facing meaning of "100 rounds":
// the request contains 100 user prompts worth of history.
func ConversationTurnCount(path string, raw []byte) (turns int, applicable bool, err error) {
	if IsResponsesCompactPath(path) {
		return 0, false, nil
	}
	api := APIForPath(path)
	if api == "" {
		return 0, false, nil
	}

	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		return 0, false, fmt.Errorf("decode conversational request: %w", err)
	}
	if document == nil {
		return 0, false, nil
	}

	switch api {
	case APIChatCompletions, APIClaude:
		return countMessageTurns(document["messages"]), hasArray(document["messages"]), nil
	case APIResponses:
		return countResponseTurns(document)
	default:
		return 0, false, nil
	}
}

func hasArray(value any) bool {
	_, ok := value.([]any)
	return ok
}

func countMessageTurns(value any) int {
	messages, ok := value.([]any)
	if !ok {
		return 0
	}
	turns := 0
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch strings.ToLower(stringValue(message["role"])) {
		case "user":
			// Claude represents tool results as user content. They belong to
			// the preceding assistant turn and must not create a new round.
			if !allClaudeToolResults(message["content"]) {
				turns++
			}
		}
	}
	return turns
}

func allClaudeToolResults(value any) bool {
	parts, ok := value.([]any)
	if !ok || len(parts) == 0 {
		return false
	}
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok || stringValue(part["type"]) != "tool_result" {
			return false
		}
	}
	return true
}

func countResponseTurns(document map[string]any) (int, bool, error) {
	switch input := document["input"].(type) {
	case string:
		return boolToInt(strings.TrimSpace(input) != ""), true, nil
	case []any:
		turns := 0
		for _, raw := range input {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			kind := strings.ToLower(stringValue(item["type"]))
			if kind != "" && kind != "message" {
				continue
			}
			role := strings.ToLower(stringValue(item["role"]))
			if role == "" {
				role = "user"
			}
			if role == "user" {
				turns++
			}
		}
		return turns, true, nil
	case nil:
		return 0, false, nil
	default:
		// Leave provider-specific or malformed input to the normal request path;
		// this helper only enforces a limit when it can count unambiguously.
		return 0, false, nil
	}
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

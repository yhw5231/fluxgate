package probe

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// matchAnswer only considers assistant text. Transport metadata, reasoning and
// error messages must never supply a number that makes a failed request pass.
func matchAnswer(body []byte, want int64) (string, bool) {
	answer, found, err := readAnswer(body)
	if err != nil {
		return err.Error(), false
	}
	if !found {
		return "the upstream returned no assistant answer", false
	}
	for _, number := range numbersIn(answer) {
		if number == want {
			return "", true
		}
	}
	return fmt.Sprintf("the assistant answer %q does not match the expected value %d", answer, want), false
}

func extractAnswer(body []byte) (string, bool) {
	answer, found, err := readAnswer(body)
	return answer, found && err == nil
}

func readAnswer(body []byte) (string, bool, error) {
	return readAnswerFor(body, false)
}

// readHealthAnswer accepts normal model termination (including output limits).
// Account health only depends on upstream/protocol errors, not answer quality.
func readHealthAnswer(body []byte) (string, bool, error) {
	return readAnswerFor(body, true)
}

func readAnswerFor(body []byte, healthCheck bool) (string, bool, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", false, nil
	}
	if isAnswerStream(trimmed) {
		return answerInStream(string(trimmed), healthCheck)
	}
	if !json.Valid(trimmed) {
		// A malformed JSON document is not a provider's plain-text answer.
		if trimmed[0] == '{' || trimmed[0] == '[' {
			return "", false, errors.New("the upstream returned invalid JSON")
		}
		return string(trimmed), true, nil
	}
	return readJSONAnswer(trimmed, 0, healthCheck)
}

func answerInJSON(raw []byte) (string, bool) {
	answer, found, err := readJSONAnswer(raw, 0, false)
	return answer, found && err == nil
}

func readJSONAnswer(raw []byte, depth int, healthCheck bool) (string, bool, error) {
	if depth > 8 {
		return "", false, errors.New("the upstream answer has too many data envelopes")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false, nil
	}
	var scalar string
	if trimmed[0] == '"' && json.Unmarshal(trimmed, &scalar) == nil {
		return nonemptyAnswer(scalar)
	}
	// A plain number is valid JSON, as well as a useful plain-text answer.
	if trimmed[0] == '-' || trimmed[0] >= '0' && trimmed[0] <= '9' {
		var number json.Number
		if json.Unmarshal(trimmed, &number) == nil {
			return string(trimmed), true, nil
		}
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(trimmed, &object) != nil || object == nil {
		return "", false, nil
	}
	if err := answerError(object, healthCheck); err != nil {
		return "", false, err
	}
	if status := rawString(object["status"]); !healthCheck && (status == "in_progress" || status == "queued") {
		return "", false, fmt.Errorf("the upstream response is still %s", status)
	}
	if !healthCheck && rawString(object["stop_reason"]) == "max_tokens" {
		return "", false, errors.New("the upstream answer reached its output limit")
	}
	var choices []struct {
		Message struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		Text         string `json:"text"`
		FinishReason string `json:"finish_reason"`
	}
	if json.Unmarshal(object["choices"], &choices) == nil && len(choices) > 0 {
		choice := choices[0]
		switch choice.FinishReason {
		case "error", "failed", "cancelled", "canceled":
			return "", false, fmt.Errorf("the upstream answer ended with %s", choice.FinishReason)
		}
		if !healthCheck && (choice.FinishReason == "length" || choice.FinishReason == "content_filter") {
			return "", false, fmt.Errorf("the upstream answer ended with %s", choice.FinishReason)
		}
		if choice.Message.Role == "" || choice.Message.Role == "assistant" {
			if text := answerContent(choice.Message.Content); text != "" {
				return text, true, nil
			}
			if strings.TrimSpace(choice.Text) != "" {
				return strings.TrimSpace(choice.Text), true, nil
			}
		}
	}
	if text := rawString(object["output_text"]); strings.TrimSpace(text) != "" {
		return strings.TrimSpace(text), true, nil
	}
	var output []struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Status  string          `json:"status"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(object["output"], &output) == nil {
		var texts []string
		for _, item := range output {
			if (item.Type == "" || item.Type == "message") && (item.Role == "" || item.Role == "assistant") {
				if item.Status != "" && item.Status != "completed" && !(healthCheck && (item.Status == "incomplete" || item.Status == "in_progress" || item.Status == "queued")) {
					return "", false, fmt.Errorf("the upstream assistant message is %s", item.Status)
				}
				if text := answerContent(item.Content); text != "" {
					texts = append(texts, text)
				}
			}
		}
		if len(texts) > 0 {
			return strings.Join(texts, "\n"), true, nil
		}
	}
	if role := rawString(object["role"]); role == "" || role == "assistant" {
		if text := answerContent(object["content"]); text != "" {
			return text, true, nil
		}
	}
	if data := object["data"]; len(data) > 0 && !bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return readJSONAnswer(data, depth+1, healthCheck)
	}
	return "", false, nil
}

func nonemptyAnswer(text string) (string, bool, error) {
	text = strings.TrimSpace(text)
	return text, text != "", nil
}

func rawString(raw json.RawMessage) string {
	var text string
	_ = json.Unmarshal(raw, &text)
	return text
}

// answerContent handles both Chat's string/array content and text blocks from
// Responses and Claude. Block boundaries stay separate from token boundaries.
func answerContent(raw json.RawMessage) string {
	if text := rawString(raw); text != "" {
		return strings.TrimSpace(text)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var texts []string
	for _, block := range blocks {
		if block.Type == "" || block.Type == "text" || block.Type == "output_text" {
			if text := strings.TrimSpace(block.Text); text != "" {
				texts = append(texts, text)
			}
		}
	}
	return strings.Join(texts, "\n")
}

func answerError(object map[string]json.RawMessage, healthCheck bool) error {
	if raw := bytes.TrimSpace(object["error"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		message := rawString(raw)
		if message == "" {
			var detail struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(raw, &detail)
			message = detail.Message
		}
		if strings.TrimSpace(message) == "" {
			message = string(raw)
		}
		return fmt.Errorf("the upstream returned an error: %s", strings.TrimSpace(message))
	}
	for _, field := range []string{"status", "type"} {
		switch value := rawString(object[field]); value {
		case "incomplete", "response.incomplete":
			if !healthCheck {
				return fmt.Errorf("the upstream response ended with %s", value)
			}
		case "failed", "cancelled", "canceled", "error", "response.failed", "response.error", "response.cancelled", "response.canceled":
			return fmt.Errorf("the upstream response ended with %s", value)
		}
	}
	return nil
}

func isAnswerStream(body []byte) bool {
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, ":") || strings.HasPrefix(line, "data:") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:") {
			return true
		}
	}
	return false
}

// answerInStream assembles text deltas before checking arithmetic. A text block
// finishing does not mean the request succeeded: the protocol's final event is
// required, and a later error overrides any text already received.
func answerInStream(body string, healthCheck bool) (string, bool, error) {
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	type textBlock struct{ key, text string }
	var blocks []textBlock
	addText := func(key, text string, replace bool) {
		for i := range blocks {
			if blocks[i].key == key {
				if replace {
					blocks[i].text = text
				} else {
					blocks[i].text += text
				}
				return
			}
		}
		blocks = append(blocks, textBlock{key: key, text: text})
	}
	protocol, completedProtocol, finalText := "", "", ""
	var eventName string
	var data []string
	consume := func() error {
		name, payload := eventName, strings.Join(data, "\n")
		eventName, data = "", nil
		if name == "error" || name == "response.failed" || (!healthCheck && name == "response.incomplete") {
			return fmt.Errorf("the upstream stream ended with %s: %s", name, payload)
		}
		if payload == "" {
			return nil
		}
		if payload == "[DONE]" {
			if protocol == "" || protocol == "chat" {
				protocol, completedProtocol = "chat", "chat"
			}
			return nil
		}
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(payload), &object) != nil || object == nil {
			return errors.New("the upstream sent invalid JSON in its event stream")
		}
		if err := answerError(object, healthCheck); err != nil {
			return err
		}
		typeName := rawString(object["type"])
		if typeName == "" {
			typeName = name
		}
		if strings.HasPrefix(typeName, "response.") {
			protocol = "responses"
		}
		if nested := object["response"]; len(nested) > 0 {
			var response map[string]json.RawMessage
			if json.Unmarshal(nested, &response) == nil {
				if err := answerError(response, healthCheck); err != nil {
					return err
				}
			}
		}
		switch typeName {
		case "response.output_text.delta":
			key := "responses/" + string(object["output_index"]) + "/" + string(object["content_index"])
			addText(key, rawString(object["delta"]), false)
		case "response.output_text.done":
			key := "responses/" + string(object["output_index"]) + "/" + string(object["content_index"])
			addText(key, rawString(object["text"]), true)
		case "response.completed", "response.incomplete":
			completedProtocol = "responses"
			if text, found, err := readJSONAnswer(object["response"], 0, healthCheck); err != nil {
				return err
			} else if found {
				finalText = text
			}
		case "message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop":
			protocol = "claude"
			key := "claude/" + string(object["index"])
			if typeName == "content_block_start" {
				var block struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				_ = json.Unmarshal(object["content_block"], &block)
				if block.Type == "text" {
					addText(key, block.Text, false)
				}
			}
			if typeName == "content_block_delta" {
				var delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				_ = json.Unmarshal(object["delta"], &delta)
				if delta.Type == "text_delta" {
					addText(key, delta.Text, false)
				}
			}
			if typeName == "message_delta" {
				var delta struct {
					StopReason string `json:"stop_reason"`
				}
				_ = json.Unmarshal(object["delta"], &delta)
				if !healthCheck && delta.StopReason == "max_tokens" {
					return errors.New("the upstream answer reached its output limit")
				}
			}
			if typeName == "message_stop" {
				completedProtocol = "claude"
			}
		}
		var choices []struct {
			Index int `json:"index"`
			Delta struct {
				Content json.RawMessage `json:"content"`
			} `json:"delta"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		}
		if json.Unmarshal(object["choices"], &choices) == nil && len(choices) > 0 {
			protocol = "chat"
			for _, choice := range choices {
				if choice.Index != 0 {
					continue
				}
				// Preserve spaces inside deltas: trimming each token can join numbers.
				var delta string
				if json.Unmarshal(choice.Delta.Content, &delta) != nil {
					delta = answerContent(choice.Delta.Content)
				}
				addText("chat/0", delta, false)
				if text := answerContent(choice.Message.Content); text != "" {
					addText("chat/0", text, true)
				}
				if choice.FinishReason != "" {
					if !healthCheck && (choice.FinishReason == "length" || choice.FinishReason == "content_filter") {
						return fmt.Errorf("the upstream answer ended with %s", choice.FinishReason)
					}
					switch choice.FinishReason {
					case "stop", "tool_calls", "function_call", "length", "content_filter":
						completedProtocol = "chat"
					case "error", "failed", "cancelled", "canceled":
						return fmt.Errorf("the upstream answer ended with %s", choice.FinishReason)
					default:
						if !healthCheck {
							return fmt.Errorf("the upstream answer ended with unknown finish reason %q", choice.FinishReason)
						}
						completedProtocol = "chat"
					}
				}
			}
		}
		return nil
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			if err := consume(); err != nil {
				return "", false, err
			}
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			eventName = value
		case "data":
			data = append(data, value)
		}
	}
	if err := consume(); err != nil {
		return "", false, err
	}
	if completedProtocol == "" || completedProtocol != protocol {
		return "", false, errors.New("the upstream event stream ended before its completion event")
	}
	if finalText != "" {
		return finalText, true, nil
	}
	var texts []string
	for _, block := range blocks {
		if text := strings.TrimSpace(block.text); text != "" {
			texts = append(texts, text)
		}
	}
	return nonemptyAnswer(strings.Join(texts, "\n"))
}

var answerNumberPattern = regexp.MustCompile(`[+-]?(?:\d+(?:[,，]\d+)*(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?`)

// numbersIn parses complete numeric tokens, so 42.5 and -42 cannot satisfy a
// question whose answer is 42. Rational arithmetic avoids floating-point rounds.
func numbersIn(text string) []int64 {
	text = strings.NewReplacer("−", "-", "－", "-").Replace(text)
	var numbers []int64
	for _, bounds := range answerNumberPattern.FindAllStringIndex(text, -1) {
		start, end := bounds[0], bounds[1]
		token := text[start:end]
		if !numericBoundary(text, start, end) {
			continue
		}
		// Bounds keep a malformed exponent from allocating a huge integer.
		if len(token) > 128 {
			continue
		}
		if parts := strings.FieldsFunc(token, func(r rune) bool { return r == 'e' || r == 'E' }); len(parts) > 1 {
			exponent, err := strconv.Atoi(parts[1])
			if err != nil || exponent < -128 || exponent > 128 {
				continue
			}
		}
		if strings.ContainsAny(token, ",，") {
			integer := strings.SplitN(strings.SplitN(strings.ToLower(token), "e", 2)[0], ".", 2)[0]
			groups := strings.FieldsFunc(strings.TrimLeft(integer, "+-"), func(r rune) bool { return r == ',' || r == '，' })
			valid := len(groups) > 1 && len(groups[0]) >= 1 && len(groups[0]) <= 3
			for _, group := range groups[1:] {
				valid = valid && len(group) == 3
			}
			if !valid {
				continue
			}
		}
		token = strings.NewReplacer(",", "", "，", "").Replace(token)
		if number, ok := new(big.Rat).SetString(token); ok && number.IsInt() && number.Num().IsInt64() {
			numbers = append(numbers, number.Num().Int64())
		}
	}
	return numbers
}

func numericBoundary(text string, start, end int) bool {
	if start > 0 {
		previous, _ := utf8.DecodeLastRuneInString(text[:start])
		if asciiIdentifierRune(previous) || previous == '-' || previous == '+' || previous == '.' {
			return false
		}
	}
	if end < len(text) {
		next, _ := utf8.DecodeRuneInString(text[end:])
		if asciiIdentifierRune(next) || next == '-' || next == '.' {
			return false
		}
	}
	return true
}

func asciiIdentifierRune(value rune) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' || value == '_'
}

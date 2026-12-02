package protocol

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestClaudeStructuredOutputAndFinishReasons(t *testing.T) {
	raw := []byte("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"response_format\":{\"type\":\"json_schema\",\"json_schema\":{\"name\":\"answer\",\"schema\":{\"type\":\"object\"},\"strict\":true}}}")
	converted, err := ConvertRequest(Conversion{From: APIChatCompletions, To: APIClaude}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if nested(t, document(t, converted), "output_config", "format", "schema", "type") != "object" {
		t.Fatalf("schema lost: %s", converted)
	}
	back, err := ConvertRequest(Conversion{From: APIClaude, To: APIResponses}, converted)
	if err != nil {
		t.Fatal(err)
	}
	if nested(t, document(t, back), "text", "format", "schema", "type") != "object" {
		t.Fatalf("schema lost: %s", back)
	}
	for reason, expected := range map[string]string{"max_tokens": "length", "model_context_window_exceeded": "length", "end_turn": "stop", "stop_sequence": "stop", "refusal": "content_filter"} {
		body := compactJSON(map[string]any{"id": "msg_test", "type": "message", "content": []any{map[string]any{"type": "text", "text": "done"}}, "stop_reason": reason})
		chat, err := convertAnswer(Conversion{From: APIClaude, To: APIChatCompletions}, body)
		if err != nil {
			t.Fatal(err)
		}
		choices, _ := array(document(t, chat)["choices"])
		if got := nested(t, choices[0], "finish_reason"); got != expected {
			t.Errorf("%s became %v, want %s", reason, got, expected)
		}
	}
}

type claudeClosingBody struct {
	io.Reader
	closed bool
}

func (b *claudeClosingBody) Close() error { b.closed = true; return nil }

func TestClaudeResponseWrappersPreserveErrorsLengthsAndClosure(t *testing.T) {
	for _, target := range []string{APIChatCompletions, APIResponses} {
		body := &claudeClosingBody{Reader: strings.NewReader(claudeToolAnswer)}
		response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}
		converted := ConvertResponse(Conversion{From: target, To: APIClaude}, response)
		content, err := io.ReadAll(converted.Body)
		if err != nil || !body.closed || converted.ContentLength != int64(len(content)) || converted.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("incorrect converted response: %s (%v)", content, err)
		}
		stream := &claudeClosingBody{Reader: strings.NewReader(claudeToolStream())}
		response = &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}, "Content-Length": []string{"999"}}, ContentLength: 999, Body: stream}
		converted = ConvertResponse(Conversion{From: target, To: APIClaude}, response)
		if converted.ContentLength != -1 || converted.Header.Get("Content-Length") != "" {
			t.Fatal("stream retained stale content length")
		}
		if err := converted.Body.Close(); err != nil || !stream.closed {
			t.Fatal("stream converter did not close upstream")
		}
		failure := "{\"type\":\"error\",\"error\":{\"message\":\"busy\"}}"
		for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
			response = &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(failure))}
			converted = ConvertResponse(Conversion{From: target, To: APIClaude}, response)
			content, err = io.ReadAll(converted.Body)
			if err != nil || string(content) != failure {
				t.Fatalf("error response changed: %s (%v)", content, err)
			}
		}
	}
}

func TestClaudeProtocolResolution(t *testing.T) {
	for _, alias := range []string{APIClaude, " CLAUDE ", "anthropic", "messages", "anthropic_messages", PathMessages} {
		if got := NormalizeAPI(alias); got != APIClaude {
			t.Errorf("NormalizeAPI(%q) = %q", alias, got)
		}
	}
	for _, from := range []string{APIChatCompletions, APIResponses, APIClaude} {
		for _, to := range []string{APIChatCompletions, APIResponses, APIClaude} {
			c := Resolve(PathForAPI(from), to)
			if c.Active() != (from != to) || c.UpstreamPath(PathForAPI(from)) != PathForAPI(to) {
				t.Fatalf("Resolve(%s, %s) = %+v", from, to, c)
			}
		}
	}
	if APIForPath("/messages/") != APIClaude || Resolve("/v1/images/generations", APIClaude).Active() {
		t.Fatal("Messages aliases or unrelated route resolution changed")
	}
}

func TestChatClaudeRequestRoundTrip(t *testing.T) {
	raw := compactJSON(map[string]any{
		"model": "claude-test", "max_completion_tokens": 700,
		"messages": []any{
			map[string]any{"role": "system", "content": "  instructions\n"},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": " look "},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,YWJj"}},
			}},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{\"q\":\"x\"}"}},
				map[string]any{"id": "call_2", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": " first "},
			map[string]any{"role": "tool", "tool_call_id": "call_2", "content": "second"},
		},
		"tools":               []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}}}},
		"tool_choice":         map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}},
		"parallel_tool_calls": false, "stop": "END", "stream": true,
	})
	converted, err := ConvertRequest(Conversion{From: APIChatCompletions, To: APIClaude}, raw)
	if err != nil {
		t.Fatal(err)
	}
	body := document(t, converted)
	messages, _ := array(body["messages"])
	if len(messages) != 3 || body["max_tokens"] != float64(700) {
		t.Fatalf("budget or parallel tool result grouping lost: %s", converted)
	}
	user, _ := object(messages[0])
	parts, _ := array(user["content"])
	if nested(t, parts[1], "source", "media_type") != "image/png" || nested(t, body, "tool_choice", "disable_parallel_tool_use") != true {
		t.Fatalf("image or tool choice lost: %s", converted)
	}
	back, err := ConvertRequest(Conversion{From: APIClaude, To: APIChatCompletions}, converted)
	if err != nil {
		t.Fatal(err)
	}
	chat := document(t, back)
	turns, _ := array(chat["messages"])
	if len(turns) != 5 || nested(t, turns[4], "tool_call_id") != "call_2" || nested(t, chat, "stream_options", "include_usage") != true {
		t.Fatalf("tool correlation or streaming usage lost: %s", back)
	}
	if !strings.Contains(string(back), "data:image/png;base64,YWJj") || !strings.Contains(string(back), "\"text\":\" look \"") {
		t.Fatalf("image or whitespace lost: %s", back)
	}
}

func TestResponsesClaudeRequestRoundTrip(t *testing.T) {
	raw := []byte("{\"model\":\"m\",\"instructions\":\"be brief\",\"input\":\"hi\",\"max_output_tokens\":100,\"tools\":[{\"type\":\"function\",\"name\":\"lookup\",\"parameters\":{\"type\":\"object\"}}],\"tool_choice\":\"required\"}")
	converted, err := ConvertRequest(Conversion{From: APIResponses, To: APIClaude}, raw)
	if err != nil {
		t.Fatal(err)
	}
	body := document(t, converted)
	if body["max_tokens"] != float64(100) || nested(t, body, "tool_choice", "type") != "any" {
		t.Fatalf("Responses parameters lost: %s", converted)
	}
	back, err := ConvertRequest(Conversion{From: APIClaude, To: APIResponses}, converted)
	if err != nil || document(t, back)["instructions"] != "be brief" {
		t.Fatalf("Responses round trip = %s (%v)", back, err)
	}
}

func TestClaudeRequestConversionBounds(t *testing.T) {
	for _, tc := range []struct{ from, to, body string }{
		{APIChatCompletions, APIClaude, "{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"n\":2}"},
		{APIChatCompletions, APIClaude, "{\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"input_audio\"}]}]}"},
		{APIResponses, APIClaude, "{\"input\":\"hi\",\"previous_response_id\":\"resp_previous\"}"},
		{APIClaude, APIChatCompletions, "{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"tools\":[{\"type\":\"web_search_20250305\",\"name\":\"web_search\"}]}"},
		{APIClaude, APIResponses, "{\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"tool_result\",\"content\":\"oops\"}]}]}"},
	} {
		if _, err := ConvertRequest(Conversion{From: tc.from, To: tc.to}, []byte(tc.body)); !errors.Is(err, ErrRequestConversion) {
			t.Errorf("conversion of %s = %v, want request error", tc.body, err)
		}
	}
	converted, err := ConvertRequest(Conversion{From: APIChatCompletions, To: APIClaude}, []byte("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"))
	if err != nil || document(t, converted)["max_tokens"] != float64(defaultClaudeMaxTokens) {
		t.Fatalf("required default budget missing: %s (%v)", converted, err)
	}
	native := []byte("{\"messages\":[],\"thinking\":{\"type\":\"adaptive\"},\"vendor_extension\":true}")
	untouched, err := ConvertRequest(Resolve(PathMessages, APIClaude), native)
	if err != nil || string(untouched) != string(native) {
		t.Fatal("native Messages body was changed")
	}
}

const claudeToolAnswer = "{\"id\":\"msg_test\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"content\":[{\"type\":\"text\",\"text\":\" hello \"},{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"lookup\",\"input\":{\"q\":\"x\"}}],\"stop_reason\":\"tool_use\",\"usage\":{\"input_tokens\":3,\"output_tokens\":4,\"cache_read_input_tokens\":5,\"cache_creation_input_tokens\":2}}"

func TestClaudeAnswersRoundTripThroughBothOpenAIProtocols(t *testing.T) {
	for _, target := range []string{APIChatCompletions, APIResponses} {
		converted, err := convertAnswer(Conversion{From: APIClaude, To: target}, []byte(claudeToolAnswer))
		if err != nil {
			t.Fatal(err)
		}
		body := document(t, converted)
		if target == APIChatCompletions {
			choices, _ := array(body["choices"])
			if nested(t, choices[0], "message", "content") != " hello " || nested(t, choices[0], "finish_reason") != "tool_calls" || nested(t, body, "usage", "prompt_tokens") != float64(10) {
				t.Fatalf("chat answer = %s", converted)
			}
		} else if body["output_text"] != " hello " || nested(t, body, "usage", "input_tokens") != float64(10) {
			t.Fatalf("Responses answer = %s", converted)
		}
		back, err := convertAnswer(Conversion{From: target, To: APIClaude}, converted)
		if err != nil {
			t.Fatal(err)
		}
		answer := document(t, back)
		blocks, _ := array(answer["content"])
		if answer["type"] != "message" || answer["stop_reason"] != "tool_use" || len(blocks) != 2 || nested(t, blocks[1], "id") != "toolu_1" {
			t.Fatalf("Claude round trip = %s", back)
		}
	}
}

func claudeToolStream() string {
	frames := []struct {
		kind    string
		payload map[string]any
	}{
		{"message_start", map[string]any{"message": map[string]any{"id": "msg_test", "model": "m", "usage": map[string]any{"input_tokens": 3, "cache_read_input_tokens": 5}}}},
		{"content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}}},
		{"content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": " hello "}}},
		{"content_block_stop", map[string]any{"index": 0}},
		{"content_block_start", map[string]any{"index": 1, "content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "lookup", "input": map[string]any{}}}},
		{"content_block_delta", map[string]any{"index": 1, "delta": map[string]any{"type": "input_json_delta", "partial_json": "{\"q\":\"x"}}},
		{"content_block_delta", map[string]any{"index": 1, "delta": map[string]any{"type": "input_json_delta", "partial_json": " "}}},
		{"content_block_delta", map[string]any{"index": 1, "delta": map[string]any{"type": "input_json_delta", "partial_json": "y\"}"}}},
		{"content_block_stop", map[string]any{"index": 1}},
		{"message_delta", map[string]any{"delta": map[string]any{"stop_reason": "tool_use"}, "usage": map[string]any{"output_tokens": 4}}},
		{"message_stop", map[string]any{}},
	}
	var stream strings.Builder
	for _, frame := range frames {
		stream.Write(claudeFrame(frame.kind, frame.payload))
	}
	return stream.String()
}

func TestClaudeStreamsRoundTripThroughBothOpenAIProtocols(t *testing.T) {
	for _, target := range []string{APIChatCompletions, APIResponses} {
		t.Run(target, func(t *testing.T) {
			converted := readConvertedStream(t, Conversion{From: APIClaude, To: target}, claudeToolStream())
			back := readConvertedStream(t, Conversion{From: target, To: APIClaude}, converted)
			text, arguments, reason := "", "", ""
			starts, stops, messages := 0, 0, 0
			var usage map[string]any
			for _, frame := range sseFrames(back) {
				payload := frameData(t, frame)
				switch eventName(frame) {
				case "content_block_start":
					starts++
				case "content_block_stop":
					stops++
				case "content_block_delta":
					delta, _ := object(payload["delta"])
					text += rawString(delta["text"])
					arguments += rawString(delta["partial_json"])
				case "message_delta":
					reason, _ = nested(t, payload, "delta", "stop_reason").(string)
					usage, _ = object(payload["usage"])
				case "message_stop":
					messages++
				}
			}
			if text != " hello " || arguments != "{\"q\":\"x y\"}" || reason != "tool_use" || starts != stops || starts != 2 || messages != 1 {
				t.Fatalf("stream lost content or lifecycle: %s", back)
			}
			if usage["input_tokens"] != float64(3) || usage["cache_read_input_tokens"] != float64(5) || usage["output_tokens"] != float64(4) {
				t.Fatalf("stream usage = %#v", usage)
			}
		})
	}
}

func TestClaudeStreamErrorsDoNotBecomeSuccessfulCompletion(t *testing.T) {
	input := string(claudeFrame("error", map[string]any{"error": map[string]any{"type": "overloaded_error", "message": "busy"}}))
	for _, target := range []string{APIChatCompletions, APIResponses} {
		converted := readConvertedStream(t, Conversion{From: APIClaude, To: target}, input)
		if !strings.Contains(converted, "busy") || strings.Contains(converted, "\"finish_reason\":\"stop\"") || strings.Contains(converted, "response.completed") {
			t.Fatalf("error became success: %s", converted)
		}
		back := readConvertedStream(t, Conversion{From: target, To: APIClaude}, converted)
		if !strings.Contains(back, "event: error") || strings.Contains(back, "event: message_stop") {
			t.Fatalf("Claude stream error became success: %s", back)
		}
	}
}

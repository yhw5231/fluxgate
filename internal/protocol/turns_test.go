package protocol

import "testing"

func TestConversationTurnCountForChatAndClaude(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"system","content":"system"},
		{"role":"user","content":"one"},
		{"role":"assistant","content":"answer"},
		{"role":"user","content":"two"},
		{"role":"tool","tool_call_id":"call_1","content":"result"}
	]}`)
	for _, path := range []string{PathChatCompletions, PathMessages} {
		turns, applicable, err := ConversationTurnCount(path, body)
		if err != nil || !applicable || turns != 2 {
			t.Fatalf("path %s: turns=%d applicable=%v err=%v, want 2/true", path, turns, applicable, err)
		}
	}
}

func TestConversationTurnCountIgnoresClaudeToolResultUserMessage(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":"question"},
		{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"result"}]}
	]}`)
	turns, applicable, err := ConversationTurnCount(PathMessages, body)
	if err != nil || !applicable || turns != 1 {
		t.Fatalf("turns=%d applicable=%v err=%v, want 1/true", turns, applicable, err)
	}
}

func TestConversationTurnCountForResponses(t *testing.T) {
	body := []byte(`{"input":[
		{"type":"message","role":"user","content":"one"},
		{"type":"message","role":"assistant","content":"answer"},
		{"type":"function_call","call_id":"call_1"},
		{"type":"function_call_output","call_id":"call_1","output":"result"},
		{"role":"user","content":"two"}
	]}`)
	turns, applicable, err := ConversationTurnCount(PathResponses, body)
	if err != nil || !applicable || turns != 2 {
		t.Fatalf("turns=%d applicable=%v err=%v, want 2/true", turns, applicable, err)
	}

	continued := []byte(`{"previous_response_id":"resp_1","input":"new question"}`)
	turns, applicable, err = ConversationTurnCount(PathResponses, continued)
	if err != nil || !applicable || turns != 1 {
		t.Fatalf("continued turns=%d applicable=%v err=%v, want 1/true", turns, applicable, err)
	}
}

func TestConversationTurnCountSkipsResponsesCompactEndpoint(t *testing.T) {
	turns, applicable, err := ConversationTurnCount(PathResponsesCompact, []byte("{\"input\":[{\"role\":\"user\",\"content\":\"old prompt\"}] }"))
	if err != nil || applicable || turns != 0 {
		t.Fatalf("compact turns=%d applicable=%v err=%v, want 0/false", turns, applicable, err)
	}
}

func TestConversationTurnCountSkipsNonConversationalPaths(t *testing.T) {
	turns, applicable, err := ConversationTurnCount("/v1/embeddings", []byte(`{"input":"x"}`))
	if err != nil || applicable || turns != 0 {
		t.Fatalf("turns=%d applicable=%v err=%v, want 0/false", turns, applicable, err)
	}
}

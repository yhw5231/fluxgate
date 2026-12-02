package usage

import "testing"

func TestClaudeUsageCountsCacheAndMergesStreamEvents(t *testing.T) {
	body := "{\"usage\":{\"input_tokens\":3,\"output_tokens\":7,\"cache_read_input_tokens\":5,\"cache_creation_input_tokens\":2}}"
	if prompt, completion, ok := ParseBody([]byte(body)); !ok || prompt != 10 || completion != 7 {
		t.Fatalf("Claude body usage = %d, %d, %v", prompt, completion, ok)
	}
	stream := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"cache_read_input_tokens\":5,\"cache_creation_input_tokens\":2}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":4}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, chunk := range []int{1, 7, 4096} {
		if prompt, completion, ok := readTap(t, stream, true, chunk); !ok || prompt != 10 || completion != 7 {
			t.Fatalf("chunk %d: Claude stream usage = %d, %d, %v", chunk, prompt, completion, ok)
		}
	}
	// Newer Messages streams may update cache counts independently, and may
	// restate input_tokens without repeating the cache fields.
	stream += "data: {\"type\":\"message_delta\",\"usage\":{\"cache_read_input_tokens\":9}}\n\n" +
		"data: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":4,\"output_tokens\":8}}\n\n"
	if prompt, completion, ok := readTap(t, stream, true, 3); !ok || prompt != 15 || completion != 8 {
		t.Fatalf("updated Claude usage = %d, %d, %v", prompt, completion, ok)
	}
}

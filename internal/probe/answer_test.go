package probe

import (
	"fmt"
	"testing"
)

func TestMatchAnswerRequiresReadableCorrectAssistantAnswer(t *testing.T) {
	cases := []struct {
		name, body string
		want       int64
		ok         bool
	}{
		{"correct", "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"The answer is 12345.\"}}]}", 12345, true},
		{"wrong", "{\"choices\":[{\"message\":{\"content\":\"12346\"}}]}", 12345, false},
		{"provider error", "{\"error\":{\"message\":\"failed with code 12345\"}}", 12345, false},
		{"empty assistant", "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"\"}}]}", 12345, false},
		{"fraction", "{\"choices\":[{\"message\":{\"content\":\"12345.5\"}}]}", 12345, false},
		{"negative", "{\"choices\":[{\"message\":{\"content\":\"-12345\"}}]}", 12345, false},
		{"chat content blocks", "{\"choices\":[{\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"The answer \"},{\"type\":\"text\",\"text\":\"is 12345.\"}]}}]}", 12345, true},
		{"multiple Responses blocks", "{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Answer: \"},{\"type\":\"output_text\",\"text\":\"12345\"}]}]}", 12345, true},
		{"Claude text", "{\"type\":\"message\",\"content\":[{\"type\":\"text\",\"text\":\"12345\"}]}", 12345, true},
		{"data envelope", "{\"data\":{\"choices\":[{\"message\":{\"content\":\"12345\"}}]}}", 12345, true},
		{"plain text", "The answer is 12,345.", 12345, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			detail, ok := matchAnswer([]byte(tc.body), tc.want)
			if ok != tc.ok {
				t.Fatalf("matchAnswer = %q, %v; want %v", detail, ok, tc.ok)
			}
		})
	}
}

func answerTestEvent(name, payload string) string {
	if name != "" {
		return "event: " + name + "\ndata: " + payload + "\n\n"
	}
	return "data: " + payload + "\n\n"
}

func TestMatchAnswerRequiresCompletedStreams(t *testing.T) {
	chat := answerTestEvent("", "{\"id\":\"12345\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"12\"}}]}")
	chatEnd := answerTestEvent("", "{\"choices\":[{\"index\":0,\"delta\":{\"content\":\"345\"},\"finish_reason\":\"stop\"}]}")
	response := answerTestEvent("response.output_text.delta", "{\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"12\"}") + answerTestEvent("response.output_text.delta", "{\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"345\"}")
	responseTextDone := answerTestEvent("response.output_text.done", "{\"type\":\"response.output_text.done\",\"output_index\":0,\"content_index\":0,\"text\":\"12345\"}")
	responseDone := answerTestEvent("response.completed", "{\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output_text\":\"12345\"}}")
	claude := answerTestEvent("content_block_delta", "{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"12\"}}") + answerTestEvent("content_block_delta", "{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"345\"}}")
	cases := []struct {
		name, body string
		want       int64
		ok         bool
	}{
		{"chat split correct delta", chat + chatEnd + answerTestEvent("", "[DONE]"), 12345, true},
		{"chat wrong ignores id", chat + answerTestEvent("", "{\"choices\":[{\"index\":0,\"delta\":{\"content\":\"346\"},\"finish_reason\":\"stop\"}]}"), 12345, false},
		{"chat no completion", chat, 12, false},
		{"Responses split correct", response + responseTextDone + responseDone, 12345, true},
		{"Responses failed after answer", response + answerTestEvent("response.failed", "{\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"message\":\"late failure\"}}}"), 12345, false},
		{"Responses incomplete", response + answerTestEvent("response.incomplete", "{\"type\":\"response.incomplete\"}"), 12345, false},
		{"Responses text done insufficient", response + responseTextDone, 12345, false},
		{"Responses DONE insufficient", response + answerTestEvent("", "[DONE]"), 12345, false},
		{"Claude completed", claude + answerTestEvent("message_stop", "{\"type\":\"message_stop\"}"), 12345, true},
		{"Claude missing completion", claude, 12345, false},
		{"Claude error after answer", claude + answerTestEvent("error", "{\"type\":\"error\",\"error\":{\"message\":\"stream failed\"}}"), 12345, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			detail, ok := matchAnswer([]byte(tc.body), tc.want)
			if ok != tc.ok {
				t.Fatalf("matchAnswer = %q, %v; want %v", detail, ok, tc.ok)
			}
		})
	}
}

func TestNumbersInRejectsPartialFractionMatches(t *testing.T) {
	cases := []struct {
		text string
		want []int64
	}{{"-12345", []int64{-12345}}, {"12345.5", nil}, {"1.2345e4", []int64{12345}}, {"12,345", []int64{12345}}, {"12,34", nil}}
	for _, tc := range cases {
		t.Run(tc.text, func(t *testing.T) {
			got := numbersIn(tc.text)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("numbersIn = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExtractAnswerRejectsProviderError(t *testing.T) {
	if answer, ok := extractAnswer([]byte("{\"error\":{\"message\":\"12345\"}}")); ok || answer != "" {
		t.Fatalf("extractAnswer returned %q, %v for an error", answer, ok)
	}
	if _, ok := extractAnswer(nil); ok {
		t.Fatal("empty answer was accepted")
	}
}

func TestReadAnswerRejectsIncompleteJSONResponses(t *testing.T) {
	cases := []string{
		"{\"choices\":[{\"message\":{\"content\":\"12345\"},\"finish_reason\":\"length\"}]}",
		"{\"choices\":[{\"message\":{\"content\":\"12345\"},\"finish_reason\":\"content_filter\"}]}",
		"{\"type\":\"message\",\"stop_reason\":\"max_tokens\",\"content\":[{\"type\":\"text\",\"text\":\"12345\"}]}",
		"{\"status\":\"in_progress\",\"output_text\":\"12345\"}",
		"{\"status\":\"queued\",\"output_text\":\"12345\"}",
		"{\"status\":\"incomplete\",\"output_text\":\"12345\"}",
	}
	for _, body := range cases {
		if _, _, err := readAnswer([]byte(body)); err == nil {
			t.Fatalf("accepted incomplete JSON: %s", body)
		}
	}
}

func TestNumbersInBoundsUntrustedExponents(t *testing.T) {
	for _, text := range []string{"1e999999999", "1e-999999999", ".12345", "-.12345"} {
		if got := numbersIn(text); len(got) != 0 {
			t.Fatalf("numbersIn(%q) = %v", text, got)
		}
	}
}

func TestNumbersInAcceptsProseAndPunctuation(t *testing.T) {
	for _, text := range []string{"答案是42。", "42, thanks", "答案42，正确。", "The answer is 42.", "42.0"} {
		if got := numbersIn(text); len(got) != 1 || got[0] != 42 {
			t.Fatalf("numbersIn(%q) = %v", text, got)
		}
	}
	for _, text := range []string{"model42", "42tokens", "42.5", "-42", "−42", "1.42"} {
		for _, got := range numbersIn(text) {
			if got == 42 {
				t.Fatalf("numbersIn(%q) incorrectly matched 42", text)
			}
		}
	}
}

func TestMatchAnswerDoesNotAcceptStreamMetadata(t *testing.T) {
	for _, body := range []string{": ping 12345\n\n", "id: 12345\n\n", "retry: 12345\n\n", "data: [DONE]\n\n"} {
		if detail, ok := matchAnswer([]byte(body), 12345); ok {
			t.Fatalf("accepted metadata: %q (%s)", body, detail)
		}
	}
}

package protocol

import "bytes"

// SanitizeJSONText replaces NUL characters in a JSON request body with U+FFFD.
//
// A client can resend conversation history whose tool output contained NUL
// characters, either as a raw byte or as a \u0000 escape. Both decode to U+0000
// in the upstream prompt, which strict upstreams reject with HTTP 400. The
// replacement is made on the JSON source so every other byte, including escaped
// backslashes such as \\u0000, keeps its exact representation.
func SanitizeJSONText(raw []byte) []byte {
	if bytes.IndexByte(raw, 0) < 0 && !bytes.Contains(raw, []byte(`\u0000`)) {
		return raw
	}
	out := make([]byte, 0, len(raw))
	inString := false
	for index := 0; index < len(raw); {
		char := raw[index]
		if char == 0 {
			out = append(out, "\uFFFD"...)
			index++
			continue
		}
		if !inString {
			out = append(out, char)
			if char == '"' {
				inString = true
			}
			index++
			continue
		}
		if char == '"' {
			inString = false
			out = append(out, char)
			index++
			continue
		}
		if char != '\\' {
			out = append(out, char)
			index++
			continue
		}
		if index+1 >= len(raw) {
			out = append(out, char)
			index++
			continue
		}
		if raw[index+1] == 0 {
			// A raw NUL after a backslash is not a valid escape; emit the
			// backslash and let the NUL be replaced on the next step.
			out = append(out, char)
			index++
			continue
		}
		if raw[index+1] == 'u' && index+6 <= len(raw) && bytes.Equal(raw[index:index+6], []byte(`\u0000`)) {
			out = append(out, `\ufffd`...)
			index += 6
			continue
		}
		// Copy any other escape whole so an escaped quote or backslash cannot
		// change the string state; its remaining characters are ordinary.
		out = append(out, char, raw[index+1])
		index += 2
	}
	return out
}

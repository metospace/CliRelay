package executor

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// foldAntigravitySystemInstruction moves instruction text out of the upstream
// system field, where client-specific text can trigger a false 429. Only the
// leading turn is touched so appending more turns never shifts the prefix.
func foldAntigravitySystemInstruction(payload string) string {
	var texts []string
	var hasText bool
	appendText := func(text gjson.Result) {
		if text.Type == gjson.String {
			texts = append(texts, text.Str)
			hasText = hasText || text.Str != ""
		}
	}
	for _, path := range []string{"request.systemInstruction", "request.system_instruction"} {
		instruction := gjson.Get(payload, path)
		if !instruction.Exists() {
			continue
		}
		if instruction.Type == gjson.String {
			appendText(instruction)
		} else if parts := instruction.Get("parts"); parts.IsArray() {
			parts.ForEach(func(_, part gjson.Result) bool {
				appendText(part.Get("text"))
				return true
			})
		}
		payload, _ = sjson.Delete(payload, path)
	}
	if !hasText {
		return payload
	}

	text := "<system_instructions>\n" + strings.Join(texts, "\n") + "\n</system_instructions>"
	part, _ := sjson.Set(`{}`, "text", text)
	contents := gjson.Get(payload, "request.contents")
	if contents.Exists() && !contents.IsArray() && contents.Type != gjson.Null {
		return payload // Do not overwrite a malformed history.
	}
	first := contents.Get("0")
	parts := first.Get("parts")
	if first.Get("role").String() == "user" && (parts.IsArray() || parts.Type == gjson.Null) {
		parts := prependAntigravityArrayItem(parts, part)
		payload, _ = sjson.SetRaw(payload, "request.contents.0.parts", parts)
	} else {
		// Never attach the prefix to a later turn (possibly a tool response)
		// when the supplied history already starts with a non-user turn.
		user := `{"role":"user","parts":[` + part + `]}`
		payload, _ = sjson.SetRaw(payload, "request.contents", prependAntigravityArrayItem(contents, user))
	}
	return payload
}

// Preserve the original parts/turns as raw JSON, including large inline data
// and arguments that must not be parsed and re-encoded.
func prependAntigravityArrayItem(array gjson.Result, item string) string {
	if array.IsArray() && array.Get("0").Exists() {
		return "[" + item + "," + array.Raw[1:]
	}
	return "[" + item + "]"
}

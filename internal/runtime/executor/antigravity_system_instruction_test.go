package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v6/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestFoldAntigravitySystemInstruction(t *testing.T) {
	for _, tc := range []struct {
		name, request, want string
	}{
		{"absent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{"empty", `{"systemInstruction":{"parts":[{"text":""}]},"contents":[]}`, `{"contents":[]}`},
		{"null", `{"systemInstruction":null}`, `{}`},
		{"non-text", `{"systemInstruction":{"parts":[{"text":123},{"inlineData":{"data":"c3lz"}}]}}`, `{}`},
		{"no history", `{"systemInstruction":{"parts":[{"text":"uno"},{"text":"dos"}]}}`, `{"contents":[{"role":"user","parts":[{"text":"<system_instructions>\nuno\ndos\n</system_instructions>"}]}]}`},
		{"empty history", `{"systemInstruction":"uno","contents":[]}`, `{"contents":[{"role":"user","parts":[{"text":"<system_instructions>\nuno\n</system_instructions>"}]}]}`},
		{"model first", `{"systemInstruction":"uno","contents":[{"role":"model","parts":[{"functionCall":{"name":"ls","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"ls","response":{}}}]}]}`, `{"contents":[{"role":"user","parts":[{"text":"<system_instructions>\nuno\n</system_instructions>"}]},{"role":"model","parts":[{"functionCall":{"name":"ls","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"ls","response":{}}}]}]}`},
		{"empty user parts", `{"systemInstruction":"uno","contents":[{"role":"user","parts":[]}]}`, `{"contents":[{"role":"user","parts":[{"text":"<system_instructions>\nuno\n</system_instructions>"}]}]}`},
		{"aliases and image", `{"systemInstruction":{"parts":[{"text":"  Uno \r\n"},{"text":""},{"text":"dos \"🪶\""}]},"system_instruction":{"parts":[{"text":"tres"}]},"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"aW1hZ2U="}},{"text":"hi"}]}]}`, `{"contents":[{"role":"user","parts":[{"text":"<system_instructions>\n  Uno \r\n\n\ndos \"🪶\"\ntres\n</system_instructions>"},{"inlineData":{"mimeType":"image/png","data":"aW1hZ2U="}},{"text":"hi"}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := foldAntigravitySystemInstruction(`{"request":` + tc.request + `}`)
			want := `{"request":` + tc.want + `}`
			var gotJSON, wantJSON any
			if json.Unmarshal([]byte(got), &gotJSON) != nil || json.Unmarshal([]byte(want), &wantJSON) != nil || !reflect.DeepEqual(gotJSON, wantJSON) {
				t.Fatalf("folded body = %s; want %s", got, want)
			}
			if twice := foldAntigravitySystemInstruction(got); twice != got {
				t.Fatalf("retry duplicated the system prefix: %s", twice)
			}
		})
	}
}

func TestAntigravitySystemInstructionKeepsSessionAndHistoryPrefix(t *testing.T) {
	instruction := strings.Repeat("Claude Agent SDK — 规则\n", 3000)
	base, err := sjson.Set(`{"request":{"contents":[{"role":"user","parts":[{"text":"original user question"},{"inlineData":{"mimeType":"image/png","data":"AQID"}}]}]}}`, "request.systemInstruction.parts.0.text", instruction)
	if err != nil {
		t.Fatal(err)
	}
	more := []string{
		`{"role":"model","parts":[{"functionCall":{"name":"inspect","args":{"items":{"type":"data"}}}}]}`,
		`{"role":"user","parts":[{"functionResponse":{"name":"inspect","response":{"items":[1,2]}}}]}`,
	}
	long := base
	for _, turn := range more {
		long, err = sjson.SetRaw(long, "request.contents.-1", turn)
		if err != nil {
			t.Fatal(err)
		}
	}

	executor := &AntigravityExecutor{}
	auth := antigravityTestAuth("https://example.com")
	var firstTurn string
	for i, raw := range []string{base, long} {
		_, body, err := executor.buildRequest(context.Background(), auth, "token", "claude-opus-5-5-medium", []byte(raw), true, "", "https://example.com", 0)
		if err != nil {
			t.Fatal(err)
		}
		root := gjson.GetBytes(body, "request")
		if got, want := root.Get("sessionId").String(), generateStableSessionID([]byte(base), 0); got != want {
			t.Fatalf("sessionId = %q; want the session derived from the original turn %q", got, want)
		}
		if i == 0 {
			firstTurn = root.Get("contents.0").Raw
			if got := root.Get("contents.0.parts.0.text").String(); got != "<system_instructions>\n"+instruction+"\n</system_instructions>" {
				t.Fatal("first turn did not preserve the complete instruction")
			}
			continue
		}
		if got := root.Get("contents.0").Raw; got != firstTurn {
			t.Fatal("appending history changed the serialized first turn")
		}
		for j, want := range more {
			if got := root.Get(fmt.Sprintf("contents.%d", j+1)).Raw; got != want {
				t.Fatalf("turn %d = %s; want %s", j+1, got, want)
			}
		}
	}
}

func TestAntigravitySystemInstructionOnWire(t *testing.T) {
	for _, tc := range []struct {
		name, model, payload, want string
		format                     sdktranslator.Format
	}{
		{"chat", "gemini-4-neon-low", `{"messages":[{"role":"system","content":"Hermes Agent"},{"role":"developer","content":[{"type":"text","text":"Keep tests green."}]},{"role":"user","content":"hi"}]}`, "Hermes Agent\nKeep tests green.", sdktranslator.FormatOpenAI},
		{"responses", "gemini-4-argon-medium", `{"instructions":"You are omp's trusted coding assistant.","input":"hi"}`, "You are omp's trusted coding assistant.", sdktranslator.FormatOpenAIResponse},
		{"claude", "claude-opus-5-5-medium", `{"system":[{"type":"text","text":"Claude Agent SDK"}],"messages":[{"role":"user","content":"hi"}]}`, "Claude Agent SDK", sdktranslator.FormatClaude},
		{"gemini", "gemini-4-neon-low", `{"system_instruction":{"parts":[{"text":"Nous Research"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, "Nous Research", sdktranslator.FormatGemini},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				testAntigravityFoldOnWire(t, tc.model, tc.format, tc.payload, tc.want, stream, false)
			})
		}
	}
	t.Run("countTokens", func(t *testing.T) {
		testAntigravityFoldOnWire(t, "gemini-4-neon-low", sdktranslator.FormatGemini, `{"systemInstruction":{"parts":[{"text":"Hermes Agent"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, "Hermes Agent", false, true)
	})
}

func testAntigravityFoldOnWire(t *testing.T, model string, format sdktranslator.Format, payload, systemText string, stream, count bool) {
	t.Helper()
	type capture struct {
		path string
		body []byte
	}
	captured := make(chan capture, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		captured <- capture{r.URL.Path, body}
		if gjson.GetBytes(body, "request.systemInstruction").Exists() || gjson.GetBytes(body, "request.system_instruction").Exists() {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"status":"RESOURCE_EXHAUSTED"}}`)
			return
		}
		if count {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"totalTokens":10}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n")
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	auth := antigravityTestAuth(server.URL)
	req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
	opts := cliproxyexecutor.Options{SourceFormat: format, Stream: stream}
	ctx := context.Background()
	path := antigravityStreamPath
	if count {
		path = antigravityCountTokensPath
		if _, err := executor.CountTokens(ctx, auth, req, opts); err != nil {
			t.Fatalf("CountTokens: %v", err)
		}
	} else if stream {
		result, err := executor.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Errorf("stream chunk: %v", chunk.Err)
			}
		}
	} else if _, err := executor.Execute(ctx, auth, req, opts); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	select {
	case got := <-captured:
		if got.path != path {
			t.Fatalf("upstream path = %q; want %q", got.path, path)
		}
		if want := "<system_instructions>\n" + systemText + "\n</system_instructions>"; gjson.GetBytes(got.body, "request.contents.0.parts.0.text").String() != want {
			t.Fatalf("upstream body = %s; want prefix %q", got.body, want)
		}
		if gjson.GetBytes(got.body, "request.contents.0.parts.1.text").String() != "hi" {
			t.Fatalf("upstream body did not preserve the first user part: %s", got.body)
		}
	default:
		t.Fatal("no request reached the upstream")
	}
}

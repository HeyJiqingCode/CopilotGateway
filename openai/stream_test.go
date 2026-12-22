package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/HeyJiqingCode/CopilotGateway/copilot"
	"github.com/HeyJiqingCode/CopilotGateway/testutil"
)

func TestIsStreamingRequest(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		expected bool
	}{
		{
			name:     "streaming request with stream true",
			body:     `{"model": "gpt-4", "messages": [], "stream": true}`,
			expected: true,
		},
		{
			name:     "streaming request with stream true and spaces",
			body:     `{"model": "gpt-4", "messages": [], "stream": true }`,
			expected: true,
		},
		{
			name:     "non-streaming request with stream false",
			body:     `{"model": "gpt-4", "messages": [], "stream": false}`,
			expected: false,
		},
		{
			name:     "non-streaming request without stream parameter",
			body:     `{"model": "gpt-4", "messages": []}`,
			expected: false,
		},
		{
			name:     "empty body",
			body:     "",
			expected: false,
		},
		{
			name:     "malformed JSON",
			body:     `{"model": "gpt-4", "messages": [], "stream":`,
			expected: false,
		},
		{
			name:     "stream true in message content should not match",
			body:     `{"model": "gpt-4", "messages": [{"role": "user", "content": "set \"stream\": true in the body"}], "stream": false}`,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isStreamingRequest([]byte(tt.body))
			if result != tt.expected {
				t.Errorf("isStreamingRequest() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestIsResponsesTerminationEvent(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{name: "completed exact", line: "event: response.completed", want: true},
		{name: "completed with whitespace", line: "  event: response.completed\r\n", want: true},
		{name: "error exact", line: "event: error", want: true},
		{name: "non termination", line: "event: response.output_text.delta", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isResponsesTerminationEvent(tt.line); got != tt.want {
				t.Fatalf("isResponsesTerminationEvent(%q) = %v, want %v", tt.line, got, tt.want)
			}
		})
	}
}

// streamResponseHelper calls streamResponse on a zero-value Handler to keep tests simple.
func streamResponseHelper(t *testing.T, ssePayload string, endpoint string) string {
	t.Helper()
	h := &Handler{}
	rec := httptest.NewRecorder()
	body := io.NopCloser(strings.NewReader(ssePayload))
	if err := h.streamResponse(rec, body, endpoint); err != nil {
		t.Fatalf("streamResponse returned error: %v", err)
	}
	return rec.Body.String()
}

func TestStreamResponse_ChatCompletions_DataDone(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	got := streamResponseHelper(t, sse, "/chat/completions")
	if got != sse {
		t.Fatalf("got %q, want %q with trailing blank line preserved", got, sse)
	}

	sseNoTrail := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n"
	gotNoTrail := streamResponseHelper(t, sseNoTrail, "/chat/completions")
	if !strings.HasSuffix(gotNoTrail, "data: [DONE]\n\n") {
		t.Fatalf("got %q, want trailing blank line after [DONE]", gotNoTrail)
	}
}

func TestStreamResponse_ChatCompletions_DoneDoesNotWaitForUpstream(t *testing.T) {
	upstream, w := io.Pipe()
	defer w.Close()
	go io.WriteString(w, "data: [DONE]\r\n") // no blank line, and the stream stays open
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- (&Handler{}).streamResponse(rec, upstream, "/chat/completions") }()
	select {
	case err := <-done:
		if err != nil || rec.Body.String() != "data: [DONE]\r\n\r\n" {
			t.Fatalf("got %q, %v; want a complete [DONE] event", rec.Body.String(), err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream waited for the upstream after [DONE]")
	}
}

// An upstream that breaks off mid-stream must not look like a normal end.
func TestServeHTTP_InterruptedStreamFailsForClient(t *testing.T) {
	const sent = "data: {\"partial\":true}\n\n"
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sent)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer fake.Close()
	uc := copilot.NewClient(testutil.TokenProvider{BaseURL: fake.URL})
	gateway := httptest.NewServer(NewHandler(uc, copilot.NewModels(uc, time.Minute)))
	defer gateway.Close()

	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/images/generations"} {
		resp, err := http.Post(gateway.URL+path, "application/json", strings.NewReader(`{"stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil || string(body) != sent {
			t.Errorf("%s: body = %q, read error = %v; want the partial stream and an error", path, body, err)
		}
	}
}

func TestStreamResponse_ChatCompletions_LineOverOneMiB(t *testing.T) {
	big := strings.Repeat("x", 1536*1024)
	sse := "data: {\"choices\":[{\"delta\":{\"reasoning_opaque\":\"" + big + "\"}}]}\n\ndata: [DONE]\n\n"
	got := streamResponseHelper(t, sse, "/chat/completions")
	if got != sse {
		t.Fatalf("got %d bytes, want %d bytes unchanged", len(got), len(sse))
	}
}

package anthropic

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/HeyJiqingCode/CopilotGateway/copilot"
	"github.com/HeyJiqingCode/CopilotGateway/testutil"
)

// TestServeHTTP_UnreachableUpstreamReturns502 checks that a transport failure
// is a JSON bad gateway for streaming and non-streaming requests alike: the
// SDK parses a non-2xx body as JSON, so an SSE body would surface as raw text.
func TestServeHTTP_UnreachableUpstreamReturns502(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	uc := copilot.NewClient(testutil.TokenProvider{BaseURL: "http://" + addr})
	h := NewHandler(uc, copilot.NewModels(uc, time.Minute))

	for _, stream := range []string{"false", "true"} {
		body := `{"model":"claude-opus-5.5","max_tokens":16,"stream":` + stream + `,"messages":[{"role":"user","content":"hi"}]}`
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body)))

		var resp errorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("stream=%s: body is not JSON: %v (%q)", stream, err, rec.Body.String())
		}
		if rec.Code != http.StatusBadGateway || resp.Error.Type != errTypeAPI {
			t.Errorf("stream=%s: status = %d, error = %+v; want 502 api_error", stream, rec.Code, resp.Error)
		}
	}
}

func TestServeHTTP_SkipsModelsLookupWithoutReasoningFields(t *testing.T) {
	modelsCalled := 0
	fakeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/models" {
			modelsCalled++
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"id":"msg_1","type":"message","content":[{"type":"text","text":"ok"}]}`))
	}))
	defer fakeUpstream.Close()

	uc := copilot.NewClient(testutil.TokenProvider{BaseURL: fakeUpstream.URL})
	h := NewHandler(uc, copilot.NewModels(uc, time.Minute))

	body := `{"model":"claude-opus-5.5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s; want 200", rec.Code, rec.Body.String())
	}
	if modelsCalled != 0 {
		t.Fatalf("/models called %d times, want 0 when request has no thinking/output_config", modelsCalled)
	}
}

// An upstream that breaks off mid-stream must not look like a normal end.
func TestServeHTTP_InterruptedStreamFailsForClient(t *testing.T) {
	const sent = "event: ping\ndata: {}\n\n"
	fakeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sent)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer fakeUpstream.Close()
	uc := copilot.NewClient(testutil.TokenProvider{BaseURL: fakeUpstream.URL})
	gateway := httptest.NewServer(NewHandler(uc, copilot.NewModels(uc, time.Minute)))
	defer gateway.Close()

	resp, err := http.Post(gateway.URL+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"claude-opus-5.5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err == nil || string(body) != sent {
		t.Fatalf("body = %q, read error = %v; want the partial stream and an error", body, err)
	}
}

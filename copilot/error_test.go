package copilot

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUpstreamError(t *testing.T) {
	err := &UpstreamError{
		StatusCode: 429,
		Body:       []byte(`{"error": "rate limited"}`),
		RetryAfter: "30",
	}

	expected := "upstream error: status 429, body: {\"error\": \"rate limited\"}"
	if err.Error() != expected {
		t.Errorf("Expected %q, got %q", expected, err.Error())
	}

	rec := httptest.NewRecorder()
	err.WriteRawError(rec)
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q, want 30", got)
	}
}

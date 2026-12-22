package openai

import (
	"bytes"
	"net/http"
	"testing"
)

func TestDecisions_PassThrough(t *testing.T) {
	var got upstreamCall
	result := `{"model":"gpt-6-luna-decisions","answers":[{"type":"predicate","name":"damaged","probability":0.95}]}`
	h := imageUpstream(t, &got, http.StatusOK, "application/json", result)

	body := []byte(`{"model":"gpt-6-luna-decisions", "input":"The package arrived with a broken screen.",` +
		`"questions":[{"type":"predicate","name":"damaged","instructions":"Does the customer report a damaged item?"}]}`)
	rec := serve(h, "/v1/decisions", "application/json", body)

	if got.path != "/v1/decisions" || !bytes.Equal(got.body, body) {
		t.Fatalf("upstream got %s %s, want /v1/decisions with the original body", got.path, got.body)
	}
	if rec.Code != http.StatusOK || rec.Body.String() != result {
		t.Fatalf("client got %d %s, want 200 with the upstream body", rec.Code, rec.Body.String())
	}
}

func TestSystemOne_PassThrough(t *testing.T) {
	var got upstreamCall
	result := `{"model":"microsoft-decision-1.1","answers":{"route":{"type":"choice","value":"continue","probabilities":{"continue":0.97,"review":0.03}}}}`
	h := imageUpstream(t, &got, http.StatusOK, "application/json", result)

	body := []byte(`{"model":"microsoft-decision-1-1","state":"A customer request needs a safe next step.",` +
		`"questions":{"route":{"type":"choice","instructions":"Choose the next step.","criteria":{"continue":"Proceed","review":"Escalate"}}}}`)
	rec := serve(h, "/v1/systemone", "application/json", body)

	if got.path != "/v1/systemone" || !bytes.Equal(got.body, body) {
		t.Fatalf("upstream got %s %s, want /v1/systemone with the original body", got.path, got.body)
	}
	if rec.Code != http.StatusOK || rec.Body.String() != result {
		t.Fatalf("client got %d %s, want 200 with the upstream body", rec.Code, rec.Body.String())
	}
}

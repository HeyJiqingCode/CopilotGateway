package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/HeyJiqingCode/CopilotGateway/copilot"
)

// headersSentError wraps an error that occurred after response headers were
// already written to the client. The caller must not attempt to write an HTTP
// error response because the status line has already been flushed.
type headersSentError struct{ err error }

func (e *headersSentError) Error() string { return e.err.Error() }
func (e *headersSentError) Unwrap() error { return e.err }

// handleStreamingRequest forwards a streaming request and relays its SSE stream.
func (h *Handler) handleStreamingRequest(w http.ResponseWriter, r *http.Request, req copilot.Request) error {
	resp, _, err := h.upstream.Do(r.Context(), req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Set up streaming response headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Flush headers
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	// Stream the response — headers are already sent at this point.
	if err := h.streamResponse(w, resp.Body, req.Endpoint); err != nil {
		return &headersSentError{err: err}
	}
	return nil
}

var (
	sseDoneMarker  = []byte("data: [DONE]")
	streamKeyBytes = []byte(`"stream"`)
	trueLitBytes   = []byte("true")
)

// streamResponse streams the SSE response line by line.
// endpoint is used to select the correct termination strategy.
func (h *Handler) streamResponse(w http.ResponseWriter, body io.ReadCloser, endpoint string) error {
	if endpoint == "/responses" && !h.DisableResponsesIDCompat {
		return streamResponses(w, body)
	}
	if strings.HasPrefix(endpoint, "/v1/images/") {
		return copilot.RelaySSE(w, body)
	}

	flusher, canFlush := w.(http.Flusher)
	isResponses := endpoint == "/responses"
	reader := bufio.NewReaderSize(body, 64*1024)

	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if _, writeErr := w.Write(line); writeErr != nil {
				return writeErr
			}

			trimmed := bytes.TrimRight(line, "\r\n")
			// SSE events are delimited by blank lines; flush at event boundaries.
			if canFlush && len(trimmed) == 0 {
				flusher.Flush()
			}

			// Chat Completions: terminate on data: [DONE].
			// Skip this check for the Responses API — it uses event-based
			// termination and may send data: [DONE] before response.completed.
			if !isResponses && bytes.Equal(bytes.TrimSpace(trimmed), sseDoneMarker) {
				slog.Debug("stream done", "endpoint", endpoint)
				// Preserve or supply the trailing blank line so standard SSE parsers emit [DONE].
				if !bytes.HasSuffix(line, []byte("\n")) {
					if _, writeErr := w.Write([]byte("\n")); writeErr != nil {
						return writeErr
					}
				}
				nextLine, nextErr := reader.ReadBytes('\n')
				if len(nextLine) > 0 && len(bytes.TrimRight(nextLine, "\r\n")) == 0 {
					if _, writeErr := w.Write(nextLine); writeErr != nil {
						return writeErr
					}
				} else if nextErr == nil || errors.Is(nextErr, io.EOF) {
					if _, writeErr := w.Write([]byte("\n")); writeErr != nil {
						return writeErr
					}
				}
				if canFlush {
					flusher.Flush()
				}
				return nil
			}

			// Responses API termination events.
			if isResponses && isResponsesTerminationEvent(string(trimmed)) {
				slog.Debug("stream termination event", "endpoint", endpoint, "event", strings.TrimSpace(string(trimmed)))
				// Write remaining data lines for this event, then stop.
				for {
					remaining, remErr := reader.ReadBytes('\n')
					if len(remaining) > 0 {
						if _, writeErr := w.Write(remaining); writeErr != nil {
							return writeErr
						}
						if len(bytes.TrimRight(remaining, "\r\n")) == 0 {
							break
						}
					}
					if errors.Is(remErr, io.EOF) {
						break
					}
					if remErr != nil {
						return remErr
					}
				}
				if canFlush {
					flusher.Flush()
				}
				return nil
			}
		}

		if errors.Is(err, io.EOF) {
			if canFlush {
				flusher.Flush()
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// isResponsesTerminationEvent checks if an SSE event line indicates
// stream termination for the Responses API.
func isResponsesTerminationEvent(line string) bool {
	line = strings.TrimSpace(line)
	return line == "event: response.completed" ||
		line == "event: response.incomplete" ||
		line == "event: response.failed" ||
		line == "event: error"
}

// isStreamingRequest checks if a JSON request body asks for streaming.
func isStreamingRequest(body []byte) bool {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	if !bytes.Contains(trimmed, streamKeyBytes) || !bytes.Contains(trimmed, trueLitBytes) {
		return false
	}
	var top struct {
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return false
	}
	return top.Stream
}

// isStreamingPayload detects streaming for both JSON and multipart/form-data
// payloads (such as /v1/images/edits with stream=true).
func isStreamingPayload(body []byte, contentType string) bool {
	if isStreamingRequest(body) {
		return true
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		return false
	}
	if !bytes.Contains(body, []byte(`name="stream"`)) {
		return false
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			return false
		}
		if part.FormName() == "stream" {
			val, _ := io.ReadAll(io.LimitReader(part, 16))
			part.Close()
			return strings.EqualFold(strings.TrimSpace(string(val)), "true")
		}
		part.Close()
	}
}

package tokencount

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
)

// Usage represents token usage information from inference responses.
// Supports both Chat Completions (prompt_tokens/completion_tokens) and
// Responses API (input_tokens/output_tokens) field names.
type Usage struct {
	PromptTokens        int                  `json:"prompt_tokens"`
	CompletionTokens    int                  `json:"completion_tokens"`
	TotalTokens         int                  `json:"total_tokens"`
	InputTokens         int                  `json:"input_tokens"`
	OutputTokens        int                  `json:"output_tokens"`
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
	InputTokensDetails  *PromptTokensDetails `json:"input_tokens_details,omitempty"`
}

type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// Normalize maps Responses API fields (input_tokens/output_tokens) into
// Chat Completions fields (prompt_tokens/completion_tokens) so billing
// works uniformly regardless of which API produced the usage data.
func (u *Usage) Normalize() {
	if u.PromptTokens == 0 && u.InputTokens > 0 {
		u.PromptTokens = u.InputTokens
	}
	if u.CompletionTokens == 0 && u.OutputTokens > 0 {
		u.CompletionTokens = u.OutputTokens
	}
	if u.PromptTokensDetails == nil && u.InputTokensDetails != nil {
		u.PromptTokensDetails = u.InputTokensDetails
	}
}

func (u *Usage) CachedPromptTokens() (int, bool) {
	if u == nil || u.PromptTokensDetails == nil {
		return 0, false
	}

	cached := min(u.PromptTokens, max(0, u.PromptTokensDetails.CachedTokens))
	return cached, true
}

// OpenAIResponse represents a standard OpenAI-compatible response
type OpenAIResponse struct {
	Usage *Usage `json:"usage,omitempty"`
}

// JSONTokenExtractor accumulates JSON response data and extracts tokens
type JSONTokenExtractor struct {
	buffer bytes.Buffer
	model  string
	usage  *Usage
	mu     sync.Mutex
}

// Write implements io.Writer, accumulating data
func (j *JSONTokenExtractor) Write(p []byte) (n int, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.buffer.Write(p)
}

// ExtractUsage parses the accumulated JSON and extracts token usage
func (j *JSONTokenExtractor) ExtractUsage() {
	j.mu.Lock()
	defer j.mu.Unlock()

	var resp OpenAIResponse
	if err := json.Unmarshal(j.buffer.Bytes(), &resp); err == nil && resp.Usage != nil {
		resp.Usage.Normalize()
		j.usage = resp.Usage
	}
}

// teeReaderCloser wraps a TeeReader and extracts tokens on close
type teeReaderCloser struct {
	io.Reader
	origBody     io.ReadCloser
	extractor    *JSONTokenExtractor
	usageHandler func(*Usage)
}

// Close extracts tokens and closes the original body
func (t *teeReaderCloser) Close() error {
	// Extract usage from accumulated data
	t.extractor.ExtractUsage()

	// Call usage handler if provided
	if t.usageHandler != nil && t.extractor.usage != nil {
		t.usageHandler(t.extractor.usage)
	}

	// Close original body
	return t.origBody.Close()
}

// ExtractTokensFromResponse extracts token counts from HTTP response using TeeReader
// It doesn't buffer the response, allowing streaming to work properly
func ExtractTokensFromResponse(resp *http.Response, model string) (io.ReadCloser, *Usage, error) {
	return ExtractTokensFromResponseWithHandler(resp, model, nil, false, nil)
}

// ExtractTokensFromResponseWithHandler extracts token counts with an optional usage handler for streaming
// clientRequestedUsage indicates if the client explicitly requested usage stats in their request
// streamWithoutUsageHandler, when set, is called once for a streaming response that ends without reporting usage or an error
func ExtractTokensFromResponseWithHandler(resp *http.Response, model string, usageHandler func(*Usage), clientRequestedUsage bool, streamWithoutUsageHandler func()) (io.ReadCloser, *Usage, error) {
	contentType := resp.Header.Get("Content-Type")

	// For streaming responses, use the streaming extractor
	if strings.Contains(contentType, "text/event-stream") {
		pr, pw := io.Pipe()
		extractor := NewStreamingTokenExtractor(resp.Body, pw, model)
		extractor.usageHandler = usageHandler
		extractor.clientRequestedUsage = clientRequestedUsage
		extractor.withoutUsageHandler = streamWithoutUsageHandler
		go extractor.processStream()
		return pr, nil, nil
	}

	// For non-JSON or non-200 responses, pass through unchanged
	if resp.StatusCode != http.StatusOK || !strings.Contains(contentType, "application/json") {
		return resp.Body, nil, nil
	}

	// For JSON responses, use TeeReader to avoid buffering
	extractor := &JSONTokenExtractor{
		model: model,
	}

	// TeeReader copies data to extractor while passing it through
	teeReader := io.TeeReader(resp.Body, extractor)

	// Return a custom closer that logs tokens when closed
	return &teeReaderCloser{
		Reader:       teeReader,
		origBody:     resp.Body,
		extractor:    extractor,
		usageHandler: usageHandler,
	}, nil, nil
}

// maxSSELineBytes bounds a single SSE line; mirrors the tool runtime's
// sseReader limit so large frames survive both parsers.
const maxSSELineBytes = 1 << 22 // 4 MiB

// StreamingTokenExtractor handles token extraction for streaming responses
type StreamingTokenExtractor struct {
	reader               io.ReadCloser
	writer               io.WriteCloser
	model                string
	usage                *Usage
	buffer               bytes.Buffer
	scanner              *bufio.Scanner
	completed            bool
	usageHandler         func(*Usage) // Callback for when usage is extracted
	clientRequestedUsage bool         // Whether client explicitly requested usage stats
	withoutUsageHandler  func()       // Callback for a stream that ends without usage
	failed               bool         // Whether the stream reported an error
	// With continuous usage stats the engine counts each choice on its own
	// chunks and sums the choices only on its final usage chunk.
	choiceCompletionTokens map[int]int
	totalUsageSeen         bool
}

// NewStreamingTokenExtractor creates a new streaming token extractor that intercepts SSE chunks
func NewStreamingTokenExtractor(reader io.ReadCloser, writer io.WriteCloser, model string) *StreamingTokenExtractor {
	s := &StreamingTokenExtractor{
		reader: reader,
		writer: writer,
		model:  model,
		usage:  &Usage{},
	}
	s.scanner = bufio.NewScanner(reader)
	// Single SSE lines can exceed bufio's 64KiB default (for example a large
	// tool-call argument blob in one chunk), which would abort the stream
	// with ErrTooLong and surface as a silent truncation to the client.
	s.scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)
	return s
}

// processStream processes the SSE stream, extracting token usage.
//
// An upstream read failure (connection reset, TLS close, oversized line)
// must not end the client's response as a clean EOF: the reverse proxy
// would then terminate a 200 body mid-stream with no error frame, which
// clients cannot distinguish from a short but complete answer. The
// failure is propagated through the pipe so the proxy aborts the
// connection and the client observes a real error.
func (s *StreamingTokenExtractor) processStream() {
	defer s.reader.Close()
	defer func() {
		if err := s.scanner.Err(); err != nil {
			if cw, ok := s.writer.(interface{ CloseWithError(error) error }); ok {
				kind := fmt.Sprintf("%T", err)
				if errors.Is(err, bufio.ErrTooLong) {
					kind = "bufio.ErrTooLong"
				}
				log.WithField("model", s.model).WithField("error_type", kind).
					Warn("upstream stream read failed; aborting client stream")
				cw.CloseWithError(err)
				return
			}
		}
		s.writer.Close()
	}()

	lastLineWasFiltered := false
	terminalEventPending := false
	terminalResponseEvent := false
	eventHasData := false

	for s.scanner.Scan() {
		line := s.scanner.Text()
		shouldWrite := true
		if strings.HasPrefix(line, "event:") {
			eventType := strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			terminalResponseEvent = isTerminalResponseEvent(eventType)
			if isFailedResponseEvent(eventType) {
				s.failed = true
			}
		}

		// If the previous line was filtered and this is an empty line, skip it
		// to avoid consecutive empty lines in the output
		if lastLineWasFiltered && line == "" {
			lastLineWasFiltered = false
			terminalEventPending = false
			terminalResponseEvent = false
			eventHasData = false
			continue
		}

		lastLineWasFiltered = false

		// Parse SSE data lines
		if strings.HasPrefix(line, "data:") {
			eventHasData = true
			data := strings.TrimPrefix(line, "data:")
			data = strings.TrimPrefix(data, " ")
			if data == "[DONE]" {
				terminalEventPending = true
			} else {
				// Try to parse the chunk
				var chunk map[string]interface{}
				if err := json.Unmarshal([]byte(data), &chunk); err == nil {
					if eventType, ok := chunk["type"].(string); ok && isTerminalResponseEvent(eventType) {
						terminalEventPending = true
					}
					if eventType, _ := chunk["type"].(string); chunk["error"] != nil || isFailedResponseEvent(eventType) {
						s.failed = true
					}
					// Check for usage in the chunk (Chat Completions API)
					// or nested under "response" (Responses API streaming)
					usageData, ok := chunk["usage"]
					if !ok || usageData == nil {
						if respObj, rOk := chunk["response"].(map[string]interface{}); rOk {
							usageData, ok = respObj["usage"]
						}
					}
					if ok && usageData != nil {
						usageBytes, _ := json.Marshal(usageData)
						var usage Usage
						if err := json.Unmarshal(usageBytes, &usage); err == nil {
							usage.Normalize()
							// Update usage data (continuous stats may send incremental updates)
							if usage.PromptTokens > 0 {
								s.usage.PromptTokens = usage.PromptTokens
							}
							if usage.CompletionTokens > 0 {
								s.usage.CompletionTokens = usage.CompletionTokens
							}
							if usage.TotalTokens > 0 {
								s.usage.TotalTokens = usage.TotalTokens
							}
							if usage.PromptTokensDetails != nil {
								s.usage.PromptTokensDetails = usage.PromptTokensDetails
							}
							s.recordChoiceUsage(chunk, usage.CompletionTokens)
						}

						// Check if this is a usage-only chunk that should be filtered
						if !s.clientRequestedUsage {
							// Check if choices array exists and is empty
							if choices, hasChoices := chunk["choices"].([]interface{}); hasChoices && len(choices) == 0 {
								// This is a usage-only chunk with empty choices array
								// Filter it out since client didn't request usage
								shouldWrite = false
								lastLineWasFiltered = true
							}
						}
					}
				}
			}
		}

		// Write the line to output if we should
		if shouldWrite {
			if line == "" {
				s.writer.Write([]byte("\n"))
			} else {
				s.writer.Write([]byte(line + "\n"))
			}
		}

		if line == "" {
			if (terminalEventPending || terminalResponseEvent) && eventHasData {
				break
			}
			terminalEventPending = false
			terminalResponseEvent = false
			eventHasData = false
		}
	}

	// A multi-choice stream that ended before the engine's final usage chunk
	// has only seen per-choice counts, so its usage is their sum rather than
	// the count of whichever choice was streamed last.
	if !s.totalUsageSeen && len(s.choiceCompletionTokens) > 1 {
		completionTokens := 0
		for _, tokens := range s.choiceCompletionTokens {
			completionTokens += tokens
		}
		s.usage.CompletionTokens = completionTokens
		s.usage.TotalTokens = s.usage.PromptTokens + completionTokens
	}

	// Log final usage if we collected any
	if s.usage != nil && (s.usage.TotalTokens > 0 || s.usage.CompletionTokens > 0) {
		// If we only have completion tokens, estimate total
		if s.usage.TotalTokens == 0 && s.usage.CompletionTokens > 0 {
			s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
		}

		// Call usage handler if provided
		if s.usageHandler != nil {
			s.usageHandler(s.usage)
		}
	} else if s.withoutUsageHandler != nil && !s.failed {
		s.withoutUsageHandler()
	}

	s.completed = true
}

// recordChoiceUsage notes whether a usage report covers the whole response
// or a single choice, and keeps the latest count of each choice.
func (s *StreamingTokenExtractor) recordChoiceUsage(chunk map[string]interface{}, completionTokens int) {
	choices, _ := chunk["choices"].([]interface{})
	if len(choices) == 0 {
		s.totalUsageSeen = true
		return
	}
	if len(choices) != 1 {
		return
	}
	choice, _ := choices[0].(map[string]interface{})
	index, ok := choice["index"].(float64)
	if !ok {
		return
	}
	if s.choiceCompletionTokens == nil {
		s.choiceCompletionTokens = make(map[int]int)
	}
	s.choiceCompletionTokens[int(index)] = max(s.choiceCompletionTokens[int(index)], completionTokens)
}

// isFailedResponseEvent reports whether an event says the response failed.
func isFailedResponseEvent(eventType string) bool {
	return eventType == "response.failed" || eventType == "error"
}

func isTerminalResponseEvent(eventType string) bool {
	switch eventType {
	case "response.completed", "response.failed", "response.incomplete", "error":
		return true
	default:
		return false
	}
}

// Read implements io.Reader for compatibility
func (s *StreamingTokenExtractor) Read(p []byte) (n int, err error) {
	// This is mainly for compatibility - actual processing happens in processStream
	return s.buffer.Read(p)
}

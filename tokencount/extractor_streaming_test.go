package tokencount

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

func TestStreamingTokenExtractor_ClientRequestedUsage(t *testing.T) {
	tests := []struct {
		name                 string
		clientRequestedUsage bool
		input                string
		expectedOutput       string
		description          string
	}{
		{
			name:                 "client_requested_usage_includes_usage_chunk",
			clientRequestedUsage: true,
			input: `data: {"id":"test","choices":[{"delta":{"content":"Hello"},"index":0}]}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}]}
data: {"id":"test","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}
data: [DONE]
`,
			expectedOutput: `data: {"id":"test","choices":[{"delta":{"content":"Hello"},"index":0}]}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}]}
data: {"id":"test","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}
data: [DONE]
`,
			description: "When client requests usage, all chunks including usage-only chunk should be passed through",
		},
		{
			name:                 "client_did_not_request_usage_filters_usage_chunk",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[{"delta":{"content":"Hello"},"index":0}]}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}]}
data: {"id":"test","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}
data: [DONE]
`,
			expectedOutput: `data: {"id":"test","choices":[{"delta":{"content":"Hello"},"index":0}]}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}]}
data: [DONE]
`,
			description: "When client didn't request usage, usage-only chunk (empty choices) should be filtered out",
		},
		{
			name:                 "usage_in_regular_chunk_always_passed",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[{"delta":{"content":"Hi"},"index":0}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}]}
data: [DONE]
`,
			expectedOutput: `data: {"id":"test","choices":[{"delta":{"content":"Hi"},"index":0}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}]}
data: [DONE]
`,
			description: "Usage data in chunks with non-empty choices should always be passed through",
		},
		{
			name:                 "multiple_usage_chunks_filtered",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[{"delta":{"content":"Test"},"index":0}]}
data: {"id":"test","choices":[],"usage":{"prompt_tokens":5}}
data: {"id":"test","choices":[{"delta":{"content":" response"},"index":0}]}
data: {"id":"test","choices":[],"usage":{"completion_tokens":10}}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}]}
data: {"id":"test","choices":[],"usage":{"total_tokens":15}}
data: [DONE]
`,
			expectedOutput: `data: {"id":"test","choices":[{"delta":{"content":"Test"},"index":0}]}
data: {"id":"test","choices":[{"delta":{"content":" response"},"index":0}]}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}]}
data: [DONE]
`,
			description: "Multiple usage-only chunks should all be filtered when client didn't request usage",
		},
		{
			name:                 "non_sse_lines_passed_through",
			clientRequestedUsage: false,
			input: `event: ping
data: {"id":"test","choices":[{"delta":{"content":"Hello"},"index":0}]}

data: {"id":"test","choices":[],"usage":{"total_tokens":15}}
: comment line
data: [DONE]
`,
			expectedOutput: `event: ping
data: {"id":"test","choices":[{"delta":{"content":"Hello"},"index":0}]}

: comment line
data: [DONE]
`,
			description: "Non-data lines and empty lines should be passed through unchanged",
		},
		{
			name:                 "malformed_json_passed_through",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[{"delta":{"content":"OK"},"index":0}]}
data: {malformed json here
data: {"id":"test","choices":[],"usage":{"total_tokens":10}}
data: [DONE]
`,
			expectedOutput: `data: {"id":"test","choices":[{"delta":{"content":"OK"},"index":0}]}
data: {malformed json here
data: [DONE]
`,
			description: "Malformed JSON should be passed through, well-formed usage-only chunks filtered",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create input reader and output buffer
			inputReader := io.NopCloser(strings.NewReader(tt.input))
			outputBuffer := &bytes.Buffer{}

			// Create pipe for output
			pr, pw := io.Pipe()

			// Create extractor
			extractor := NewStreamingTokenExtractor(inputReader, pw, "test-model")
			extractor.clientRequestedUsage = tt.clientRequestedUsage

			// Start processing in background
			processingDone := make(chan bool)
			go func() {
				extractor.processStream()
				processingDone <- true
			}()

			// Read output in background
			readDone := make(chan bool)
			go func() {
				io.Copy(outputBuffer, pr)
				readDone <- true
			}()

			// Wait for processing to complete
			<-processingDone

			// Wait for reading to complete
			<-readDone

			// Compare output
			actualOutput := outputBuffer.String()
			if actualOutput != tt.expectedOutput {
				t.Errorf("%s\nExpected output:\n%s\nActual output:\n%s",
					tt.description, tt.expectedOutput, actualOutput)
			}

			// Verify usage was still extracted for billing
			if extractor.usage == nil || extractor.usage.TotalTokens == 0 {
				t.Errorf("%s: Usage data should still be extracted for billing even when filtered from output", tt.name)
			}
		})
	}
}

func TestExtractTokensFromResponseWithHandler_Parameters(t *testing.T) {
	// Test that the function properly accepts and uses the clientRequestedUsage parameter
	makeResponse := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			Body: io.NopCloser(strings.NewReader("data: test\n")),
		}
	}

	usageHandler := func(usage *Usage) {
		// Handler for testing
	}

	// Call with clientRequestedUsage = true
	body, usage, err := ExtractTokensFromResponseWithHandler(makeResponse(), "test-model", usageHandler, true, nil)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if body == nil {
		t.Error("Expected non-nil body")
	}
	if usage != nil {
		t.Error("Expected nil usage for streaming response")
	}

	// Test backward compatibility
	body2, usage2, err2 := ExtractTokensFromResponse(makeResponse(), "test-model")
	if err2 != nil {
		t.Errorf("Unexpected error in backward compatible function: %v", err2)
	}
	if body2 == nil {
		t.Error("Expected non-nil body from backward compatible function")
	}
	if usage2 != nil {
		t.Error("Expected nil usage for streaming response from backward compatible function")
	}
}

func TestStreamingWithContinuousUsageStats(t *testing.T) {
	// Test case that mimics vLLM's continuous usage stats behavior
	tests := []struct {
		name                 string
		clientRequestedUsage bool
		input                string
		expectedChunks       int
		expectedEmptyChoices int
		description          string
	}{
		{
			name:                 "vllm_continuous_stats_no_client_request",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[{"delta":{"content":"1"},"index":0}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}
data: {"id":"test","choices":[{"delta":{"content":" "},"index":0}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}
data: {"id":"test","choices":[{"delta":{"content":"2"},"index":0}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}
data: {"id":"test","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}
data: [DONE]
`,
			expectedChunks:       4, // Last empty choices chunk should be filtered
			expectedEmptyChoices: 0,
			description:          "vLLM continuous stats with final empty choices chunk - should filter when not requested",
		},
		{
			name:                 "vllm_continuous_stats_with_client_request",
			clientRequestedUsage: true,
			input: `data: {"id":"test","choices":[{"delta":{"content":"Hi"},"index":0}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}
data: {"id":"test","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}
data: [DONE]
`,
			expectedChunks:       3, // All chunks including empty choices should pass through
			expectedEmptyChoices: 1,
			description:          "vLLM continuous stats with final empty choices chunk - should pass through when requested",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputReader := io.NopCloser(strings.NewReader(tt.input))
			outputBuffer := &bytes.Buffer{}
			pr, pw := io.Pipe()

			extractor := NewStreamingTokenExtractor(inputReader, pw, "test-model")
			extractor.clientRequestedUsage = tt.clientRequestedUsage

			processingDone := make(chan bool)
			go func() {
				extractor.processStream()
				processingDone <- true
			}()

			readDone := make(chan bool)
			go func() {
				io.Copy(outputBuffer, pr)
				readDone <- true
			}()

			<-processingDone
			<-readDone

			// Count chunks in output
			output := outputBuffer.String()
			lines := strings.Split(output, "\n")
			dataChunks := 0
			emptyChoicesChunks := 0

			for _, line := range lines {
				if strings.HasPrefix(line, "data: ") && line != "data: [DONE]" {
					dataChunks++
					if strings.Contains(line, `"choices":[]`) {
						emptyChoicesChunks++
					}
				}
			}

			if dataChunks != tt.expectedChunks {
				t.Errorf("%s: Expected %d chunks, got %d", tt.description, tt.expectedChunks, dataChunks)
			}
			if emptyChoicesChunks != tt.expectedEmptyChoices {
				t.Errorf("%s: Expected %d empty choices chunks, got %d", tt.description, tt.expectedEmptyChoices, emptyChoicesChunks)
			}
		})
	}
}

func TestUsageExtraction_NotAffectedByFiltering(t *testing.T) {
	// Ensure that usage extraction for billing works regardless of filtering
	input := `data: {"id":"test","choices":[{"delta":{"content":"Hello"},"index":0}]}
data: {"id":"test","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}
data: [DONE]
`

	// Test with client not requesting usage (should filter)
	inputReader := io.NopCloser(strings.NewReader(input))
	outputBuffer := &bytes.Buffer{}
	pr, pw := io.Pipe()

	var capturedUsage *Usage
	usageHandlerCalled := make(chan bool, 1)
	extractor := NewStreamingTokenExtractor(inputReader, pw, "test-model")
	extractor.clientRequestedUsage = false
	extractor.usageHandler = func(usage *Usage) {
		capturedUsage = usage
		usageHandlerCalled <- true
	}

	// Start processing
	processingDone := make(chan bool)
	go func() {
		extractor.processStream()
		processingDone <- true
	}()

	// Read output
	readDone := make(chan bool)
	go func() {
		io.Copy(outputBuffer, pr)
		readDone <- true
	}()

	// Wait for processing to complete
	<-processingDone
	<-readDone

	// Wait for usage handler to be called
	select {
	case <-usageHandlerCalled:
		// Handler was called
	case <-time.After(100 * time.Millisecond):
		t.Error("Usage handler should have been called")
		return
	}

	// Verify usage was captured for billing
	if capturedUsage == nil {
		t.Error("Usage handler should have been called with non-nil usage")
	} else {
		if capturedUsage.PromptTokens != 10 {
			t.Errorf("Expected prompt tokens 10, got %d", capturedUsage.PromptTokens)
		}
		if capturedUsage.CompletionTokens != 5 {
			t.Errorf("Expected completion tokens 5, got %d", capturedUsage.CompletionTokens)
		}
		if capturedUsage.TotalTokens != 15 {
			t.Errorf("Expected total tokens 15, got %d", capturedUsage.TotalTokens)
		}
	}

	// Verify the usage chunk was filtered from output
	output := outputBuffer.String()
	if strings.Contains(output, `"usage":`) {
		t.Error("Usage chunk should have been filtered from output when client didn't request it")
	}
}

func TestFilteredChunkMustNotLeaveEmptySSEEvent(t *testing.T) {
	// When a usage-only chunk is filtered, its trailing blank line must also be
	// suppressed. Otherwise the client receives an empty SSE event (blank data)
	// which causes "unexpected end of JSON input" when parsed.
	input := "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\ndata: {\"id\":\"1\",\"choices\":[],\"usage\":{\"total_tokens\":5}}\n\ndata: [DONE]\n\n"

	inputReader := io.NopCloser(strings.NewReader(input))
	pr, pw := io.Pipe()

	extractor := NewStreamingTokenExtractor(inputReader, pw, "test-model")
	extractor.clientRequestedUsage = false // should filter usage-only chunk

	go extractor.processStream()

	output, _ := io.ReadAll(pr)

	// The output must NOT contain two consecutive newlines that form an empty event.
	// Valid: "data: ...\n\ndata: ...\n\n"
	// Invalid: "data: ...\n\n\ndata: ..." (triple newline = empty event in between)
	if bytes.Contains(output, []byte("\n\n\n")) {
		t.Errorf("Output contains empty SSE event (consecutive blank lines):\n%q", output)
	}

	// Also verify expected structure: two data lines separated by blank lines
	expected := "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\ndata: [DONE]\n\n"
	if string(output) != expected {
		t.Errorf("Expected:\n%q\nGot:\n%q", expected, output)
	}
}

func TestDoneEventEndsOpenUpstreamStream(t *testing.T) {
	upstreamReader, upstreamWriter := io.Pipe()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: upstreamReader,
	}
	body, _, err := ExtractTokensFromResponse(resp, "test-model")
	if err != nil {
		t.Fatalf("ExtractTokensFromResponse() error = %v", err)
	}
	defer body.Close()
	defer upstreamWriter.Close()

	go func() {
		_, _ = io.WriteString(upstreamWriter, "data: {\"choices\":[{\"delta\":{\"content\":\"complete\"}}]}\n\ndata:[DONE]\n\n")
	}()

	readDone := make(chan []byte, 1)
	go func() {
		output, _ := io.ReadAll(body)
		readDone <- output
	}()

	select {
	case output := <-readDone:
		expected := "data: {\"choices\":[{\"delta\":{\"content\":\"complete\"}}]}\n\ndata:[DONE]\n\n"
		if string(output) != expected {
			t.Fatalf("Expected:\n%q\nGot:\n%q", expected, output)
		}
	case <-time.After(time.Second):
		t.Fatal("stream remained open after the done event")
	}
}

func TestResponseCompletedEventEndsOpenUpstreamStream(t *testing.T) {
	upstreamReader, upstreamWriter := io.Pipe()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: upstreamReader,
	}
	body, _, err := ExtractTokensFromResponse(resp, "test-model")
	if err != nil {
		t.Fatalf("ExtractTokensFromResponse() error = %v", err)
	}
	defer body.Close()
	defer upstreamWriter.Close()

	input := "data: {\"response\":{\"status\":\"completed\"},\"type\":\"response.completed\"}\n\n"
	go func() {
		_, _ = io.WriteString(upstreamWriter, input)
	}()

	readDone := make(chan []byte, 1)
	go func() {
		output, _ := io.ReadAll(body)
		readDone <- output
	}()

	select {
	case output := <-readDone:
		if string(output) != input {
			t.Fatalf("Expected:\n%q\nGot:\n%q", input, output)
		}
	case <-time.After(time.Second):
		t.Fatal("stream remained open after the response completed event")
	}
}

func TestTerminalEventLineAfterDataLineEndsOpenUpstreamStream(t *testing.T) {
	upstreamReader, upstreamWriter := io.Pipe()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: upstreamReader,
	}
	body, _, err := ExtractTokensFromResponse(resp, "test-model")
	if err != nil {
		t.Fatalf("ExtractTokensFromResponse() error = %v", err)
	}
	defer body.Close()
	defer upstreamWriter.Close()

	input := "data: {\"response\":{\"status\":\"completed\"}}\nevent: response.completed\n\n"
	go func() {
		_, _ = io.WriteString(upstreamWriter, input)
	}()

	readDone := make(chan []byte, 1)
	go func() {
		output, _ := io.ReadAll(body)
		readDone <- output
	}()

	select {
	case output := <-readDone:
		if string(output) != input {
			t.Fatalf("Expected:\n%q\nGot:\n%q", input, output)
		}
	case <-time.After(time.Second):
		t.Fatal("stream remained open when the event line followed the data line")
	}
}

func TestResponsesErrorEventEndsOpenUpstreamStream(t *testing.T) {
	upstreamReader, upstreamWriter := io.Pipe()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: upstreamReader,
	}
	body, _, err := ExtractTokensFromResponse(resp, "test-model")
	if err != nil {
		t.Fatalf("ExtractTokensFromResponse() error = %v", err)
	}
	defer body.Close()
	defer upstreamWriter.Close()

	input := "event: error\ndata: {\"type\":\"error\",\"message\":\"upstream failure\"}\n\n"
	go func() {
		_, _ = io.WriteString(upstreamWriter, input)
	}()

	readDone := make(chan []byte, 1)
	go func() {
		output, _ := io.ReadAll(body)
		readDone <- output
	}()

	select {
	case output := <-readDone:
		if string(output) != input {
			t.Fatalf("Expected:\n%q\nGot:\n%q", input, output)
		}
	case <-time.After(time.Second):
		t.Fatal("stream remained open after the error event")
	}
}

func TestLargeSSELineSurvivesScannerBuffer(t *testing.T) {
	largeContent := strings.Repeat("a", 128*1024)
	input := "data: {\"choices\":[{\"delta\":{\"content\":\"" + largeContent + "\"}}]}\n\ndata: [DONE]\n\n"
	inputReader := io.NopCloser(strings.NewReader(input))
	pr, pw := io.Pipe()
	extractor := NewStreamingTokenExtractor(inputReader, pw, "test-model")

	go extractor.processStream()
	output, err := io.ReadAll(pr)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if string(output) != input {
		t.Fatalf("large SSE line was truncated: got %d bytes, want %d", len(output), len(input))
	}
}

// failingReader yields its prefix and then fails with err, standing in for
// an upstream connection that drops mid-stream before [DONE].
type failingReader struct {
	prefix io.Reader
	err    error
}

func (r *failingReader) Read(p []byte) (int, error) {
	n, err := r.prefix.Read(p)
	if err == io.EOF {
		return n, r.err
	}
	return n, err
}

func (r *failingReader) Close() error { return nil }

func TestUpstreamReadErrorAbortsClientStream(t *testing.T) {
	prefix := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
	upstreamErr := errors.New("connection reset by peer")
	pr, pw := io.Pipe()
	extractor := NewStreamingTokenExtractor(
		&failingReader{prefix: strings.NewReader(prefix), err: upstreamErr},
		pw,
		"test-model",
	)

	go extractor.processStream()
	output, err := io.ReadAll(pr)
	if !errors.Is(err, upstreamErr) {
		t.Fatalf("ReadAll() error = %v, want upstream error to propagate", err)
	}
	if string(output) != prefix {
		t.Fatalf("bytes received before the failure were altered:\n%q\nwant:\n%q", output, prefix)
	}
}

func TestOversizedSSELineAbortsClientStream(t *testing.T) {
	var logs bytes.Buffer
	previous := log.StandardLogger().Out
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	input := "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("a", maxSSELineBytes+1) + "\"}}]}\n\n"
	pr, pw := io.Pipe()
	extractor := NewStreamingTokenExtractor(io.NopCloser(strings.NewReader(input)), pw, "test-model")

	go extractor.processStream()
	_, err := io.ReadAll(pr)
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("ReadAll() error = %v, want bufio.ErrTooLong", err)
	}
	if !strings.Contains(logs.String(), "error_type=bufio.ErrTooLong") || strings.Contains(logs.String(), err.Error()) {
		t.Fatalf("unexpected scanner log: %s", logs.String())
	}
}

func TestResponseTerminalEventWithoutDataDoesNotEndStream(t *testing.T) {
	input := "event: response.completed\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"later\"}\n\ndata: [DONE]\n\n"
	inputReader := io.NopCloser(strings.NewReader(input))
	pr, pw := io.Pipe()
	extractor := NewStreamingTokenExtractor(inputReader, pw, "test-model")

	go extractor.processStream()
	output, err := io.ReadAll(pr)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if string(output) != input {
		t.Fatalf("Expected:\n%q\nGot:\n%q", input, output)
	}
}

func TestEdgeCases(t *testing.T) {
	tests := []struct {
		name                 string
		clientRequestedUsage bool
		input                string
		description          string
		expectFiltered       bool
	}{
		{
			name:                 "empty_choices_without_usage",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[]}
data: {"id":"test","choices":[{"delta":{"content":"Hi"},"index":0}]}
data: [DONE]
`,
			description:    "Empty choices without usage data should pass through",
			expectFiltered: false,
		},
		{
			name:                 "null_usage_field",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[],"usage":null}
data: {"id":"test","choices":[{"delta":{"content":"Hi"},"index":0}]}
data: [DONE]
`,
			description:    "Empty choices with null usage should pass through",
			expectFiltered: false,
		},
		{
			name:                 "partial_usage_data",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[],"usage":{"prompt_tokens":10}}
data: {"id":"test","choices":[{"delta":{"content":"Hi"},"index":0}]}
data: [DONE]
`,
			description:    "Empty choices with partial usage data should be filtered",
			expectFiltered: true,
		},
		{
			name:                 "usage_in_finish_chunk",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[{"delta":{"content":"Hi"},"index":0}]}
data: {"id":"test","choices":[{"delta":{},"finish_reason":"stop","index":0}],"usage":{"total_tokens":10}}
data: [DONE]
`,
			description:    "Usage in finish_reason chunk (non-empty choices) should pass through",
			expectFiltered: false,
		},
		{
			name:                 "nested_arrays_in_choices",
			clientRequestedUsage: false,
			input: `data: {"id":"test","choices":[[]],"usage":{"total_tokens":10}}
data: [DONE]
`,
			description:    "Malformed choices (nested array) should pass through unchanged",
			expectFiltered: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputReader := io.NopCloser(strings.NewReader(tt.input))
			outputBuffer := &bytes.Buffer{}
			pr, pw := io.Pipe()

			extractor := NewStreamingTokenExtractor(inputReader, pw, "test-model")
			extractor.clientRequestedUsage = tt.clientRequestedUsage

			processingDone := make(chan bool)
			go func() {
				extractor.processStream()
				processingDone <- true
			}()

			readDone := make(chan bool)
			go func() {
				io.Copy(outputBuffer, pr)
				readDone <- true
			}()

			<-processingDone
			<-readDone

			output := outputBuffer.String()

			// Check if the specific line was filtered
			lines := strings.Split(tt.input, "\n")
			firstLine := lines[0]

			if tt.expectFiltered {
				if strings.Contains(output, firstLine) {
					t.Errorf("%s: Expected first line to be filtered but it was present", tt.description)
				}
			} else {
				if !strings.Contains(output, firstLine) {
					t.Errorf("%s: Expected first line to be present but it was filtered", tt.description)
				}
			}
		})
	}
}

func TestConcurrentStreaming(t *testing.T) {
	// Test that multiple concurrent streams don't interfere with each other
	input1 := `data: {"id":"test1","choices":[{"delta":{"content":"Stream1"},"index":0}]}
data: {"id":"test1","choices":[],"usage":{"total_tokens":10}}
data: [DONE]
`
	input2 := `data: {"id":"test2","choices":[{"delta":{"content":"Stream2"},"index":0}]}
data: {"id":"test2","choices":[],"usage":{"total_tokens":20}}
data: [DONE]
`

	// Run two extractors concurrently
	output1 := &bytes.Buffer{}
	output2 := &bytes.Buffer{}

	pr1, pw1 := io.Pipe()
	pr2, pw2 := io.Pipe()

	extractor1 := NewStreamingTokenExtractor(io.NopCloser(strings.NewReader(input1)), pw1, "model1")
	extractor1.clientRequestedUsage = false // Should filter

	extractor2 := NewStreamingTokenExtractor(io.NopCloser(strings.NewReader(input2)), pw2, "model2")
	extractor2.clientRequestedUsage = true // Should NOT filter

	done := make(chan bool, 4)

	// Process both streams
	go func() {
		extractor1.processStream()
		done <- true
	}()
	go func() {
		extractor2.processStream()
		done <- true
	}()

	// Read outputs
	go func() {
		io.Copy(output1, pr1)
		done <- true
	}()
	go func() {
		io.Copy(output2, pr2)
		done <- true
	}()

	// Wait for all to complete
	for i := 0; i < 4; i++ {
		<-done
	}

	// Verify stream 1 filtered the usage chunk
	if strings.Contains(output1.String(), `"choices":[]`) {
		t.Error("Stream 1 should have filtered empty choices chunk")
	}

	// Verify stream 2 did NOT filter the usage chunk
	if !strings.Contains(output2.String(), `"choices":[]`) {
		t.Error("Stream 2 should NOT have filtered empty choices chunk")
	}
}

func TestResponsesAPIStreamingUsageExtraction(t *testing.T) {
	// Responses API puts usage inside response.completed event at chunk["response"]["usage"],
	// not at the top-level chunk["usage"] like Chat Completions.
	input := `event: response.created
data: {"response":{"id":"resp_abc123","status":"in_progress","usage":null},"type":"response.created"}

event: response.output_item.added
data: {"item":{"id":"msg_001","type":"reasoning"},"output_index":0,"type":"response.output_item.added"}

event: response.reasoning_text.delta
data: {"content_index":0,"delta":"Hello","item_id":"msg_001","output_index":0,"type":"response.reasoning_text.delta"}

event: response.completed
data: {"response":{"id":"resp_abc123","status":"completed","output":[{"id":"msg_001","type":"reasoning","content":[{"text":"Hello","type":"reasoning_text"}]}],"usage":{"input_tokens":69,"input_tokens_details":{"cached_tokens":64},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":18},"total_tokens":89}},"type":"response.completed"}

`

	inputReader := io.NopCloser(strings.NewReader(input))
	pr, pw := io.Pipe()

	var capturedUsage *Usage
	extractor := NewStreamingTokenExtractor(inputReader, pw, "gpt-oss-120b")
	extractor.usageHandler = func(usage *Usage) {
		capturedUsage = usage
	}

	go extractor.processStream()
	io.ReadAll(pr)

	if capturedUsage == nil {
		t.Fatal("Usage handler was not called — Responses API streaming usage was not extracted")
	}
	if capturedUsage.TotalTokens != 89 {
		t.Errorf("Expected total_tokens=89, got %d", capturedUsage.TotalTokens)
	}
	// Responses API uses input_tokens/output_tokens; Normalize() should map them
	if capturedUsage.PromptTokens != 69 {
		t.Errorf("Expected prompt_tokens=69 (from input_tokens), got %d", capturedUsage.PromptTokens)
	}
	if capturedUsage.CompletionTokens != 20 {
		t.Errorf("Expected completion_tokens=20 (from output_tokens), got %d", capturedUsage.CompletionTokens)
	}
}

func TestRealWorldScenarios(t *testing.T) {
	// Test scenarios based on actual vLLM and OpenAI responses
	tests := []struct {
		name                   string
		clientRequestedUsage   bool
		scenario               string
		input                  string
		shouldHaveEmptyChoices bool
	}{
		{
			name:                 "openai_style_streaming_without_usage",
			clientRequestedUsage: false,
			scenario:             "Standard OpenAI streaming (no usage in stream)",
			input: `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}
data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}
data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}
data: [DONE]
`,
			shouldHaveEmptyChoices: false,
		},
		{
			name:                 "openai_style_streaming_with_usage",
			clientRequestedUsage: true,
			scenario:             "OpenAI streaming with include_usage=true",
			input: `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}],"usage":null}
data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}],"usage":null}
data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}
data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}
data: [DONE]
`,
			shouldHaveEmptyChoices: true,
		},
		{
			name:                 "vllm_continuous_usage_stats",
			clientRequestedUsage: false,
			scenario:             "vLLM with continuous_usage_stats=true (always added by proxy)",
			input: `data: {"id":"cmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"llama","choices":[{"index":0,"delta":{"content":"Test"},"finish_reason":null}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}
data: {"id":"cmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"llama","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}
data: {"id":"cmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"llama","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}
data: [DONE]
`,
			shouldHaveEmptyChoices: false, // Should be filtered since client didn't request
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputReader := io.NopCloser(strings.NewReader(tt.input))
			outputBuffer := &bytes.Buffer{}
			pr, pw := io.Pipe()

			extractor := NewStreamingTokenExtractor(inputReader, pw, "test-model")
			extractor.clientRequestedUsage = tt.clientRequestedUsage

			processingDone := make(chan bool)
			go func() {
				extractor.processStream()
				processingDone <- true
			}()

			readDone := make(chan bool)
			go func() {
				io.Copy(outputBuffer, pr)
				readDone <- true
			}()

			<-processingDone
			<-readDone

			output := outputBuffer.String()
			hasEmptyChoices := strings.Contains(output, `"choices":[]`)

			if hasEmptyChoices != tt.shouldHaveEmptyChoices {
				t.Errorf("%s: Expected empty choices=%v, got %v\nScenario: %s",
					tt.name, tt.shouldHaveEmptyChoices, hasEmptyChoices, tt.scenario)
			}
		})
	}
}

// A stream reports its outcome at most once: usage when the engine sent any,
// otherwise the fallback that bills per-request models, even when the
// upstream connection fails before the stream ends. A stream that reports an
// error and no usage has nothing to bill.
func TestStreamReportsUsageOrItsAbsenceOnce(t *testing.T) {
	const transcript = "data: {\"type\":\"transcription.chunk\",\"text\":\"hello\"}\n\n"
	const usageChunk = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\n"
	cases := []struct {
		name             string
		upstream         io.ReadCloser
		wantUsageCalls   int
		wantNoUsageCalls int
	}{
		{
			name:             "stream without usage",
			upstream:         io.NopCloser(strings.NewReader(transcript + "data: [DONE]\n\n")),
			wantNoUsageCalls: 1,
		},
		{
			name:           "stream with usage",
			upstream:       io.NopCloser(strings.NewReader(transcript + usageChunk + "data: [DONE]\n\n")),
			wantUsageCalls: 1,
		},
		{
			name:             "upstream fails before any usage",
			upstream:         &failingReader{prefix: strings.NewReader(transcript), err: errors.New("connection reset by peer")},
			wantNoUsageCalls: 1,
		},
		{
			name:           "upstream fails after usage",
			upstream:       &failingReader{prefix: strings.NewReader(usageChunk), err: errors.New("connection reset by peer")},
			wantUsageCalls: 1,
		},
		{
			name:     "stream reports an error",
			upstream: io.NopCloser(strings.NewReader(transcript + "data: {\"error\":{\"message\":\"engine failed\"}}\n\ndata: [DONE]\n\n")),
		},
		{
			name:     "response fails",
			upstream: io.NopCloser(strings.NewReader("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\"}}\n\n")),
		},
		{
			name:           "stream reports an error after usage",
			upstream:       io.NopCloser(strings.NewReader(usageChunk + "data: {\"error\":{\"message\":\"engine failed\"}}\n\ndata: [DONE]\n\n")),
			wantUsageCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       tc.upstream,
			}
			var usageCalls, noUsageCalls int
			body, _, err := ExtractTokensFromResponseWithHandler(resp, "test-model",
				func(*Usage) { usageCalls++ }, true, func() { noUsageCalls++ })
			if err != nil {
				t.Fatalf("ExtractTokensFromResponseWithHandler() error = %v", err)
			}
			// The stream reports before it closes the pipe, so the counters
			// are settled once the body has been drained.
			_, _ = io.Copy(io.Discard, body)

			if usageCalls != tc.wantUsageCalls || noUsageCalls != tc.wantNoUsageCalls {
				t.Fatalf("usage calls = %d, no-usage calls = %d, want %d and %d",
					usageCalls, noUsageCalls, tc.wantUsageCalls, tc.wantNoUsageCalls)
			}
		})
	}
}

// With continuous usage stats each chunk counts only its own choice and the
// final usage chunk carries the sum, so a stream cut short before that chunk
// must still report every choice it streamed.
func TestMultiChoiceStreamUsage(t *testing.T) {
	choiceChunk := func(index, completionTokens int) string {
		return fmt.Sprintf("data: {\"choices\":[{\"index\":%d,\"delta\":{\"content\":\"x\"}}],\"usage\":{\"prompt_tokens\":32,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\n",
			index, completionTokens, 32+completionTokens)
	}
	twoChoices := choiceChunk(0, 0) + choiceChunk(1, 0) + choiceChunk(0, 1) + choiceChunk(1, 4) +
		choiceChunk(0, 2) + choiceChunk(1, 5) + choiceChunk(0, 6) + choiceChunk(1, 8) + choiceChunk(0, 8)
	const finalUsage = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":32,\"completion_tokens\":16,\"total_tokens\":48}}\n\n"
	cutShort := errors.New("client went away")

	cases := []struct {
		name           string
		upstream       io.ReadCloser
		wantCompletion int
		wantTotal      int
	}{
		{
			name:           "two choices cut short before the final usage chunk",
			upstream:       &failingReader{prefix: strings.NewReader(twoChoices), err: cutShort},
			wantCompletion: 16,
			wantTotal:      48,
		},
		{
			name:           "two choices with the final usage chunk",
			upstream:       io.NopCloser(strings.NewReader(twoChoices + finalUsage + "data: [DONE]\n\n")),
			wantCompletion: 16,
			wantTotal:      48,
		},
		{
			name:           "one choice cut short",
			upstream:       &failingReader{prefix: strings.NewReader(choiceChunk(0, 3) + choiceChunk(0, 7)), err: cutShort},
			wantCompletion: 7,
			wantTotal:      39,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			extractor := NewStreamingTokenExtractor(tc.upstream, pw, "test-model")
			var got *Usage
			extractor.usageHandler = func(usage *Usage) { got = usage }

			go extractor.processStream()
			_, _ = io.Copy(io.Discard, pr)

			if got == nil {
				t.Fatal("no usage reported")
			}
			if got.PromptTokens != 32 || got.CompletionTokens != tc.wantCompletion || got.TotalTokens != tc.wantTotal {
				t.Fatalf("usage = prompt %d, completion %d, total %d; want prompt 32, completion %d, total %d",
					got.PromptTokens, got.CompletionTokens, got.TotalTokens, tc.wantCompletion, tc.wantTotal)
			}
		})
	}
}

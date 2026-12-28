package manager

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEscapeMultipartFilename(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "plain",
			input:    "report.pdf",
			expected: "report.pdf",
		},
		{
			name:     "quotes and backslashes",
			input:    `folder\"quoted".pdf`,
			expected: `folder\\\"quoted\".pdf`,
		},
		{
			name:     "crlf injection",
			input:    "evil\r\nX-Injected: yes\r\n\r\nbody.pdf",
			expected: "evil__X-Injected: yes____body.pdf",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := escapeMultipartFilename(tt.input); got != tt.expected {
				t.Fatalf("escapeMultipartFilename(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestSanitizeMultipartContentType(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "empty",
			input:    "",
			expected: "",
		},
		{
			name:     "valid_with_charset",
			input:    "application/json;charset=utf-8",
			expected: "application/json; charset=utf-8",
		},
		{
			name:     "invalid",
			input:    "application/json; charset",
			expected: "",
		},
		{
			name:     "crlf_injection",
			input:    "application/pdf\r\nX-Injected: yes",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitizeMultipartContentType(tt.input); got != tt.expected {
				t.Fatalf("sanitizeMultipartContentType(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

type fileInputClient struct {
	*stubClient
}

func (c fileInputClient) RoundTrip(req *http.Request) (*http.Response, error) {
	query := req.URL.Query()
	if query.Get("mode") != "text" || query.Get("page_labels") != "true" {
		return nil, fmt.Errorf("unexpected document conversion query: %v", query)
	}
	const response = `{"document":{"page_count":2,"md_content":"[PDF page 1 of 2]\n\nA\n\n---\n\n[PDF page 2 of 2]\n\nB"}}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
}

func TestConvertFileRequestsNumberedPDFText(t *testing.T) {
	const host = "converter.example"
	model := newTestModel(host)
	model.Enclaves[host].client = fileInputClient{&stubClient{}}
	em := newTestManager(map[string]*Model{"doc-upload": model})
	got, err := em.ConvertFile(t.Context(), "", "doc.pdf", "application/pdf", []byte("%PDF"), FileConversionModeText)
	if err != nil {
		t.Fatal(err)
	}
	if got.MDContent != "[PDF page 1 of 2]\n\nA\n\n---\n\n[PDF page 2 of 2]\n\nB" {
		t.Fatalf("unexpected numbered attachment: %q", got.MDContent)
	}
}

func TestParseDocUploadResponseImagesMode(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		expectedMD    string
		expectedPages int
		expectedError string
	}{
		{
			name:          "valid_with_text_and_pages",
			body:          `{"document":{"md_content":"page text","pages":[{"page":1,"image":"data:image/png;base64,AAA","is_scanned":false}]}}`,
			expectedMD:    "page text",
			expectedPages: 1,
		},
		{
			name:          "valid_with_pages_only",
			body:          `{"document":{"md_content":"","pages":[{"page":1,"image":"data:image/png;base64,AAA","is_scanned":true}]}}`,
			expectedMD:    "",
			expectedPages: 1,
		},
		{
			name:          "missing_pages_in_images_mode",
			body:          `{"document":{"md_content":"only text"}}`,
			expectedError: errMsgDocumentNoPages,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDocUploadResponse([]byte(tt.body), FileConversionModeImages)
			if tt.expectedError != "" {
				if err == nil || err.Error() != tt.expectedError {
					t.Fatalf("expected %q, got %v", tt.expectedError, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.MDContent != tt.expectedMD {
				t.Fatalf("MDContent=%q, want %q", got.MDContent, tt.expectedMD)
			}
			if len(got.Pages) != tt.expectedPages {
				t.Fatalf("len(Pages)=%d, want %d", len(got.Pages), tt.expectedPages)
			}
		})
	}
}

func TestFileConversionModeIsValid(t *testing.T) {
	for _, mode := range []FileConversionMode{
		"",
		FileConversionModeText,
		FileConversionModeVision,
		FileConversionModeImages,
		FileConversionModeRaw,
		FileConversionModeVLM,
	} {
		if !mode.IsValid() {
			t.Errorf("expected %q to be a valid mode", mode)
		}
	}
	for _, mode := range []FileConversionMode{
		"text-mode",
		"AUTO",
		"unknown",
	} {
		if mode.IsValid() {
			t.Errorf("expected %q to be invalid", mode)
		}
	}
}

func TestParseDocUploadResponseTextMode(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		expected      string
		expectedError string
		expectedCode  int
	}{
		{
			name:     "valid_markdown",
			body:     `{"document":{"md_content":"# heading\nbody"}}`,
			expected: "# heading\nbody",
		},
		{
			name:          "invalid_json",
			body:          `{`,
			expectedError: errMsgDocumentInvalidResponse,
			expectedCode:  http.StatusBadGateway,
		},
		{
			name:          "empty_markdown",
			body:          `{"document":{"md_content":""}}`,
			expectedError: errMsgDocumentEmpty,
			expectedCode:  http.StatusBadGateway,
		},
		{
			name:          "whitespace_only_markdown",
			body:          `{"document":{"md_content":" \n\t "}}`,
			expectedError: errMsgDocumentEmpty,
			expectedCode:  http.StatusBadGateway,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDocUploadResponse([]byte(tt.body), FileConversionModeText)
			if tt.expectedError == "" {
				if err != nil {
					t.Fatalf("parseDocUploadResponse returned unexpected error: %v", err)
				}
				if got.MDContent != tt.expected {
					t.Fatalf("MDContent = %q, want %q", got.MDContent, tt.expected)
				}
				return
			}

			if err == nil {
				t.Fatal("expected an error")
			}
			if err.Error() != tt.expectedError {
				t.Fatalf("unexpected error: %v", err)
			}

			var conversionErr *APIError
			if !errors.As(err, &conversionErr) {
				t.Fatalf("expected APIError, got %T", err)
			}
			if conversionErr.Status != tt.expectedCode {
				t.Fatalf("expected status %d, got %d", tt.expectedCode, conversionErr.Status)
			}
		})
	}
}

func TestUpstreamDocumentErrorBoundsAndClassifiesEnclaveBody(t *testing.T) {
	long := strings.Repeat("x", maxDocumentErrorDetailBytes+100)
	cases := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantType   string
		wantMsg    string
	}{
		{"client fault keeps status and body", http.StatusUnprocessableEntity, "unsupported file type\n", http.StatusUnprocessableEntity, ErrTypeInvalidRequest, "Document processing failed: unsupported file type"},
		{"enclave 5xx keeps status", http.StatusInternalServerError, "boom", http.StatusInternalServerError, ErrTypeServer, errMsgDocumentFailed},
		{"unavailable keeps status", http.StatusServiceUnavailable, "", http.StatusServiceUnavailable, ErrTypeServiceUnavailable, errMsgDocumentFailed},
		{"timeout keeps status", http.StatusGatewayTimeout, "", http.StatusGatewayTimeout, ErrTypeServer, errMsgDocumentFailed},
		{"unexpected redirect is not an error status", http.StatusTemporaryRedirect, "", http.StatusBadGateway, ErrTypeServer, errMsgDocumentFailed},
		{"empty body uses fixed message", http.StatusBadRequest, "  ", http.StatusBadRequest, ErrTypeInvalidRequest, errMsgDocumentFailed},
		{"oversized body is truncated", http.StatusBadRequest, long, http.StatusBadRequest, ErrTypeInvalidRequest, "Document processing failed: " + long[:maxDocumentErrorDetailBytes] + "..."},
		{"rate limit is a rate_limit_error", http.StatusTooManyRequests, "slow down", http.StatusTooManyRequests, ErrTypeRateLimit, errMsgDocumentRateLimited},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := upstreamDocumentError(tc.status, nil, []byte(tc.body))
			wantCode := ErrCodeDocumentProcessing
			if tc.wantType == ErrTypeRateLimit {
				wantCode = ErrCodeRateLimitExceeded
			}
			if got.Status != tc.wantStatus || got.Type != tc.wantType || got.Code != wantCode {
				t.Fatalf("status/type/code = %d/%s/%s", got.Status, got.Type, got.Code)
			}
			if got.Message != tc.wantMsg {
				t.Fatalf("message = %q, want %q", got.Message, tc.wantMsg)
			}
		})
	}
}

func TestDocumentErrorRetryHeaders(t *testing.T) {
	for _, tc := range []struct {
		retry []string
		want  string
	}{
		{nil, ""}, {[]string{"42"}, "42"}, {[]string{"-1"}, ""}, {[]string{"10", "20"}, ""},
	} {
		for _, body := range []string{"", "plain error", `{"error":{"type":"service_unavailable_error","message":"unavailable"}}`} {
			got := upstreamDocumentError(http.StatusServiceUnavailable, http.Header{"Retry-After": tc.retry}, []byte(body))
			if got.Status != http.StatusServiceUnavailable || got.RetryAfter != tc.want {
				t.Fatalf("document error lost status/retry metadata: %+v", got)
			}
		}
	}
}

func TestDocumentServerErrorsHideInternalMessages(t *testing.T) {
	const privateDetail = "/srv/private/document.py:42: internal traceback"
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		for _, tc := range []struct {
			name     string
			body     string
			wantType string
			wantCode string
		}{
			{"plain", privateDetail, errTypeForStatus(status), ErrCodeDocumentProcessing},
			{"html", "<html>" + privateDetail + "</html>", errTypeForStatus(status), ErrCodeDocumentProcessing},
			{"unrecognized json", `{"detail":"` + privateDetail + `"}`, errTypeForStatus(status), ErrCodeDocumentProcessing},
			{"nested error", `{"error":{"type":"server_error","code":"fixture_error","message":"` + privateDetail + `"}}`, ErrTypeServer, "fixture_error"},
			{"flat error", `{"object":"error","type":"ServiceUnavailableError","code":"fixture_error","message":"` + privateDetail + `"}`, ErrTypeServiceUnavailable, "fixture_error"},
		} {
			t.Run(fmt.Sprintf("%d/%s", status, tc.name), func(t *testing.T) {
				got := upstreamDocumentError(status, http.Header{"Retry-After": {"30"}}, []byte(tc.body))
				if got.Message != errMsgDocumentFailed || got.Type != tc.wantType || got.Code != tc.wantCode {
					t.Errorf("document error = %+v", got)
				}
				rec := httptest.NewRecorder()
				WriteAPIError(rec, got)
				if rec.Code != status || rec.Header().Get("Retry-After") != "30" {
					t.Errorf("status/retry changed: %d/%q", rec.Code, rec.Header().Get("Retry-After"))
				}
				if strings.Contains(rec.Body.String(), privateDetail) {
					t.Fatal("internal document error leaked to the client")
				}
			})
		}
	}
}

func TestUpstreamDocumentErrorTruncatesOnUTF8Boundary(t *testing.T) {
	// Fill to one byte short of the limit, then a 3-byte rune that straddles it.
	body := strings.Repeat("a", maxDocumentErrorDetailBytes-1) + "€" + "tail"
	got := upstreamDocumentError(http.StatusBadRequest, nil, []byte(body))
	if !utf8.ValidString(got.Message) {
		t.Fatalf("message is not valid UTF-8: %q", got.Message)
	}
	if !strings.HasSuffix(got.Message, "...") {
		t.Fatalf("message not truncated: %q", got.Message)
	}
}

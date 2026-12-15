package toolruntime

import (
	"fmt"

	"github.com/tinfoilsh/confidential-model-router/manager"
)

// Router-only body fields. Each is an OpenAI-compatible-but-Tinfoil-specific
// options blob: the model router reads and acts on them, then strips them
// from the body before forwarding to the model enclave. The data flows back
// in via RouterOptions at the MCP boundary, so the upstream model never sees
// these fields but the MCP servers still get the caller's preferences.
const (
	fieldWebSearchOptions            = "web_search_options"
	fieldPIICheckOptions             = "pii_check_options"
	fieldPromptInjectionCheckOptions = "prompt_injection_check_options"
	fieldFailClosed                  = "fail_closed"
	fieldMaxFetchChars               = "max_fetch_chars"
	noFetchCharsLimit                = -1
)

// WebSearchOptions wraps the caller's web_search_options block so it
// survives the strip-from-body step at the router edge. Raw is the
// inner object exactly as the caller sent it; field-level parsing
// (search_context_size, user_location, filters, advanced knobs)
// happens in parseChatWebSearchOptions at the MCP boundary.
type WebSearchOptions struct {
	Raw map[string]any
}

// PIICheckOptions is intentionally empty today. The presence of a
// non-nil pointer is the signal that the caller opted in; the block's
// contents are reserved for future per-request tuning.
type PIICheckOptions struct{}

// PromptInjectionCheckOptions carries caller-supplied tuning for
// prompt-injection screening on web search and fetch calls.
type PromptInjectionCheckOptions struct {
	FailClosed *bool
}

type RouterOptions struct {
	WebSearch            *WebSearchOptions
	PIICheck             *PIICheckOptions
	PromptInjectionCheck *PromptInjectionCheckOptions
}

// ExtractRouterOptions pulls every router-only options field off the
// request body in place. The body afterwards is the plain OpenAI-spec
// shape that gets forwarded to the model enclave.
//
// web_search_options, pii_check_options and prompt_injection_check_options
// are lifted into typed wrappers and the body field is stripped. The web
// search settings validated here are external_web_access and
// max_fetch_chars, on web_search_options and on Responses web_search
// tools, and prompt_injection_check_options.fail_closed, so a malformed
// opt-out of live web access or of screening is rejected rather than
// ignored.
func ExtractRouterOptions(body map[string]any) (*RouterOptions, error) {
	opts := &RouterOptions{}

	if raw, ok := body[fieldWebSearchOptions]; ok {
		ws, _ := raw.(map[string]any)
		if err := validateExternalWebAccess(ws, fieldWebSearchOptions); err != nil {
			return nil, err
		}
		if err := validateMaxFetchChars(ws, fieldWebSearchOptions); err != nil {
			return nil, err
		}
		opts.WebSearch = &WebSearchOptions{Raw: ws}
		delete(body, fieldWebSearchOptions)
	}

	if err := validateWebSearchTools(body); err != nil {
		return nil, err
	}

	if _, ok := body[fieldPIICheckOptions]; ok {
		opts.PIICheck = &PIICheckOptions{}
		delete(body, fieldPIICheckOptions)
	}

	if raw, ok := body[fieldPromptInjectionCheckOptions]; ok {
		piOpts, err := parsePromptInjectionCheckOptions(raw)
		if err != nil {
			return nil, err
		}
		opts.PromptInjectionCheck = piOpts
		delete(body, fieldPromptInjectionCheckOptions)
	}

	return opts, nil
}

// parsePromptInjectionCheckOptions reads prompt_injection_check_options.
// Any non-null value opts in to screening, as it always has; only an
// object's fail_closed is validated.
func parsePromptInjectionCheckOptions(raw any) (*PromptInjectionCheckOptions, error) {
	if raw == nil {
		return nil, nil
	}
	parsed := &PromptInjectionCheckOptions{}
	block, ok := raw.(map[string]any)
	if !ok {
		return parsed, nil
	}
	if fcRaw, present := block[fieldFailClosed]; present && fcRaw != nil {
		fc, ok := fcRaw.(bool)
		if !ok {
			return nil, optionsParamError(fieldPromptInjectionCheckOptions+"."+fieldFailClosed, "must be a boolean")
		}
		parsed.FailClosed = &fc
	}
	return parsed, nil
}

// optionsParamError returns a 400 invalid_request_error for a router-only
// options field, with param set to the field's JSON path.
func optionsParamError(param string, detail string) *manager.APIError {
	return manager.ErrInvalidRequest.WithParam(param).WithMessage(manager.ErrMsgInvalidParam, param, detail)
}

// validateExternalWebAccess rejects a non-boolean external_web_access on the
// web search settings found at param. Absent and null both mean the default.
func validateExternalWebAccess(settings map[string]any, param string) error {
	raw := settings[fieldExternalWebAccess]
	if raw == nil {
		return nil
	}
	if _, ok := raw.(bool); !ok {
		return optionsParamError(param+"."+fieldExternalWebAccess, "must be a boolean")
	}
	return nil
}

func validateMaxFetchChars(settings map[string]any, param string) error {
	raw := settings[fieldMaxFetchChars]
	if raw == nil {
		return nil
	}
	const detail = "must be a positive integer or -1 for no limit"
	switch raw.(type) {
	case string, bool:
		return optionsParamError(param+"."+fieldMaxFetchChars, detail)
	}
	n, ok := intValue(raw)
	if !ok || (n < 1 && n != noFetchCharsLimit) {
		return optionsParamError(param+"."+fieldMaxFetchChars, detail)
	}
	return nil
}

// validateWebSearchTools applies validateExternalWebAccess to every
// Responses web_search tool entry.
func validateWebSearchTools(body map[string]any) error {
	toolType := descriptorForProfile(WebSearch.Name).ResponsesToolType
	tools, _ := body["tools"].([]any)
	for i, rawTool := range tools {
		tool, _ := rawTool.(map[string]any)
		if stringValue(tool["type"]) != toolType {
			continue
		}
		param := fmt.Sprintf("tools[%d]", i)
		if err := validateExternalWebAccess(tool, param); err != nil {
			return err
		}
		if err := validateMaxFetchChars(tool, param); err != nil {
			return err
		}
	}
	return nil
}

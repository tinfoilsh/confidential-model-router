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
	fieldEnabled                     = "enabled"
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

// CheckOptions is a caller's pii_check_options or
// prompt_injection_check_options block. The check runs unless the block
// sets enabled to false.
type CheckOptions struct {
	Enabled *bool
}

// on reports whether the check runs. A caller who sent no block leaves it on.
func (o *CheckOptions) on() bool {
	return o == nil || o.Enabled == nil || *o.Enabled
}

type RouterOptions struct {
	WebSearch            *WebSearchOptions
	PIICheck             *CheckOptions
	PromptInjectionCheck *CheckOptions
}

// ExtractRouterOptions pulls every router-only options field off the
// request body in place. The body afterwards is the plain OpenAI-spec
// shape that gets forwarded to the model enclave.
//
// web_search_options, pii_check_options and prompt_injection_check_options
// are lifted into typed wrappers and the body field is stripped. The web
// search settings validated here are external_web_access and
// max_fetch_chars, on web_search_options and on Responses web_search
// tools, and the enabled switch of pii_check_options and
// prompt_injection_check_options, so a malformed opt-out of live web
// access or of a check is rejected rather than ignored.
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

	if raw, ok := body[fieldPIICheckOptions]; ok {
		piiOpts, err := parseCheckOptions(fieldPIICheckOptions, raw)
		if err != nil {
			return nil, err
		}
		opts.PIICheck = piiOpts
		delete(body, fieldPIICheckOptions)
	}

	if raw, ok := body[fieldPromptInjectionCheckOptions]; ok {
		piOpts, err := parseCheckOptions(fieldPromptInjectionCheckOptions, raw)
		if err != nil {
			return nil, err
		}
		opts.PromptInjectionCheck = piOpts
		delete(body, fieldPromptInjectionCheckOptions)
	}

	return opts, nil
}

// parseCheckOptions reads a pii_check_options or
// prompt_injection_check_options block found at field. A value that is not
// an object leaves the check on, as such a value always has; only an
// object's enabled switch is validated.
func parseCheckOptions(field string, raw any) (*CheckOptions, error) {
	if raw == nil {
		return nil, nil
	}
	parsed := &CheckOptions{}
	block, ok := raw.(map[string]any)
	if !ok {
		return parsed, nil
	}
	if enabledRaw, present := block[fieldEnabled]; present && enabledRaw != nil {
		enabled, ok := enabledRaw.(bool)
		if !ok {
			return nil, optionsParamError(field+"."+fieldEnabled, "must be a boolean")
		}
		parsed.Enabled = &enabled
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

package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Hosted endpoints stay fixed; only LM Studio takes an operator-configured URL.
const (
	openAIBaseURL     = "https://api.openai.com"
	xaiBaseURL        = "https://api.x.ai"
	openRouterBaseURL = "https://openrouter.ai"
)

// openAIDone is the sentinel payload that terminates a stream. Both OpenAI and
// xAI document it.
const openAIDone = "[DONE]"

// finishContentFilter is the finish_reason for a completion the provider
// withheld. It's a declined request like a refusal, not a broken response.
const finishContentFilter = "content_filter"

// finishStop is the finish_reason for a completion the model finished on its
// own, and the only one a schema-constrained response may carry. "length" means
// truncation, and a truncated instance of a schema is invalid JSON.
const finishStop = "stop"

// finishError is the finish_reason OpenRouter emits when an upstream provider
// fails after HTTP 200 headers were already sent.
const finishError = "error"

// openAICompatible speaks the Chat Completions wire format shared by OpenAI,
// xAI, OpenRouter, and LM Studio.
//
// Why chat/completions and not OpenAI's newer Responses API: OpenAI now
// recommends /v1/responses for new projects and calls chat/completions
// "legacy", but it's supported with no announced shutdown, and it's the common
// denominator that lets these providers share a transport. If OpenAI ever
// sunsets it, that's a one-place fix here that every app picks up with
// `go get -u` - which is the argument for this package living in the module.
type openAICompatible struct {
	id         ProviderID
	baseURL    string
	apiKey     string
	ttlSeconds int
	http       *http.Client
}

func newOpenAI(cfg ProviderConfig, h *http.Client) provider {
	return &openAICompatible{id: OpenAI, baseURL: openAIBaseURL, apiKey: strings.TrimSpace(cfg.APIKey), http: h}
}

func newXAI(cfg ProviderConfig, h *http.Client) provider {
	return &openAICompatible{id: XAI, baseURL: xaiBaseURL, apiKey: strings.TrimSpace(cfg.APIKey), http: h}
}

func newOpenRouter(cfg ProviderConfig, h *http.Client) provider {
	return &openAICompatible{id: OpenRouter, baseURL: openRouterBaseURL, apiKey: strings.TrimSpace(cfg.APIKey), http: h}
}

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIRequest struct {
	Model    string          `json:"model"`
	Messages []openAIMessage `json:"messages"`
	// MaxCompletionTokens is the current field name for both providers:
	// OpenAI's reasoning models require it over the older max_tokens, and xAI's
	// docs mark max_tokens deprecated in its favor.
	MaxCompletionTokens int `json:"max_completion_tokens,omitempty"`
	// MaxTokens is used by LM Studio (which documents max_tokens rather than
	// max_completion_tokens) and OpenRouter (most OpenRouter endpoints advertise
	// max_tokens rather than max_completion_tokens in supported_parameters).
	MaxTokens int `json:"max_tokens,omitempty"`
	TTL       int `json:"ttl,omitempty"`
	// Temperature is omitted when the caller didn't set one, which is
	// load-bearing rather than cosmetic: OpenAI's reasoning models reject a
	// non-default temperature with a 400, so a request that never asked for
	// one must not carry the field. A pointer to 0 still marshals.
	Temperature *float64 `json:"temperature,omitempty"`
	// Stream is omitted on the blocking path, so that request body is
	// byte-for-byte what it was before streaming existed.
	Stream bool `json:"stream,omitempty"`
	// ResponseFormat carries a Request.Schema, and is omitted otherwise so an
	// unconstrained request is byte-for-byte what it was before schemas
	// existed.
	ResponseFormat *openAIResponseFormat `json:"response_format,omitempty"`
	// Provider carries OpenRouter routing preferences. Only set when OpenRouter
	// runs a schema-constrained call, so OpenRouter routes exclusively to
	// endpoints that enforce structured outputs.
	Provider *openAIProviderPrefs `json:"provider,omitempty"`
}

type openAIProviderPrefs struct {
	RequireParameters bool `json:"require_parameters,omitempty"`
}

// openAIResponseFormat asks for a schema-constrained reply. Both providers
// document this shape; xAI implements OpenAI's, as it does for the rest of this
// transport.
type openAIResponseFormat struct {
	Type       string           `json:"type"`
	JSONSchema openAIJSONSchema `json:"json_schema"`
}

type openAIJSONSchema struct {
	Name string `json:"name"`
	// Description is documented as steering the model toward the right shape.
	// It's sent for the same reason Anthropic's tool gets one: Schema is one
	// exported field, so it can't mean something different per provider.
	Description string `json:"description,omitempty"`
	// Strict turns on constrained decoding. It's what makes the "required
	// lists every property" and "additionalProperties: false" rules in
	// validateSchema load-bearing rather than stylistic - without it the schema
	// is a suggestion.
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

// openAIWireError carries a provider error delivered inside an HTTP 200 JSON
// or SSE payload (OpenAI/xAI mid-stream errors, and OpenRouter errors on both
// non-streaming and streaming calls).
type openAIWireError struct {
	Code     json.RawMessage `json:"code"`
	Type     string          `json:"type"`
	Message  string          `json:"message"`
	Metadata struct {
		ErrorType string `json:"error_type"`
	} `json:"metadata"`
}

func (e *openAIWireError) format(apiKey string) string {
	var parts []string
	if len(e.Code) > 0 && !isJSONNull(e.Code) {
		if s, ok := jsonString(e.Code); ok {
			if s = strings.TrimSpace(s); s != "" {
				parts = append(parts, s)
			}
		} else if raw := strings.TrimSpace(string(e.Code)); raw != "" {
			parts = append(parts, raw)
		}
	}
	kind := strings.TrimSpace(e.Metadata.ErrorType)
	if kind == "" {
		kind = strings.TrimSpace(e.Type)
	}
	if kind != "" && (len(parts) == 0 || parts[0] != kind) {
		parts = append(parts, kind)
	}
	if msg := strings.TrimSpace(e.Message); msg != "" {
		parts = append(parts, msg)
	}
	if len(parts) == 0 {
		return "unknown error"
	}
	return errorSnippet(strings.NewReader(strings.Join(parts, ": ")), apiKey)
}

type openAIResponse struct {
	Model   string           `json:"model"`
	Error   *openAIWireError `json:"error"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
			// Refusal is populated instead of Content when the model declines.
			// It's a distinct outcome from a broken response, so it gets a
			// distinct error rather than collapsing into "no text".
			Refusal string `json:"refusal"`
		} `json:"message"`
		FinishReason string           `json:"finish_reason"`
		Error        *openAIWireError `json:"error"`
	} `json:"choices"`
}

// openAIStreamChunk is one `data:` payload of a streaming response. It mirrors
// openAIResponse except that text arrives in delta rather than message, and an
// error can be delivered inside an already-200 stream.
type openAIStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
			Refusal string `json:"refusal"`
		} `json:"delta"`
		FinishReason string           `json:"finish_reason"`
		Error        *openAIWireError `json:"error"`
	} `json:"choices"`
	// Error carries a failure that happened after the 200 headers - a
	// mid-stream capacity problem, say. postJSON can't see those, so the status
	// seam doesn't apply and it's handled here.
	Error *openAIWireError `json:"error"`
}

func (p *openAICompatible) setAuth(h http.Header) {
	if p.apiKey != "" {
		h.Set("Authorization", "Bearer "+p.apiKey)
	}
}

func (p *openAICompatible) url() string {
	if p.id == OpenRouter {
		return p.baseURL + "/api/v1/chat/completions"
	}
	return p.baseURL + "/v1/chat/completions"
}

func (p *openAICompatible) requestBody(req Request, model string) openAIRequest {
	// These providers accept a system role in the messages array, so the
	// conversation maps across one-for-one.
	msgs := make([]openAIMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		msgs = append(msgs, openAIMessage{Role: string(m.Role), Content: m.Content})
	}
	body := openAIRequest{
		Model:               model,
		Messages:            msgs,
		MaxCompletionTokens: req.MaxTokens,
		Temperature:         req.Temperature,
		ResponseFormat:      openAIResponseFormatFor(req.Schema),
	}
	if p.id == LMStudio || p.id == OpenRouter {
		body.MaxTokens = req.MaxTokens
		body.MaxCompletionTokens = 0
	}
	if p.id == LMStudio {
		body.TTL = p.ttlSeconds
	}
	if p.id == OpenRouter && req.Schema != nil {
		body.Provider = &openAIProviderPrefs{RequireParameters: true}
	}
	return body
}

func openAIResponseFormatFor(s *Schema) *openAIResponseFormat {
	if s == nil {
		return nil
	}
	return &openAIResponseFormat{
		Type: "json_schema",
		JSONSchema: openAIJSONSchema{
			Name:        s.Name,
			Description: s.Description,
			Strict:      true,
			Schema:      s.JSON,
		},
	}
}

func (p *openAICompatible) complete(ctx context.Context, req Request, model string) (Response, error) {
	var out openAIResponse
	err := doJSON(ctx, p.http, p.id, p.url(), p.apiKey, p.setAuth, p.requestBody(req, model), &out)
	if err != nil {
		return Response{}, schemaRequestError(p.id, model, req.Schema, err)
	}

	if out.Error != nil {
		return Response{}, fmt.Errorf("llm: %s: provider error: %s", p.id, out.Error.format(p.apiKey))
	}
	if len(out.Choices) == 0 {
		// A 200 carrying no choices is a parser or provider-shape problem, not
		// a model with nothing to say. Returning an empty Response would hide
		// the difference from the caller.
		return Response{}, fmt.Errorf("llm: %s: response contained no text", p.id)
	}
	choice := out.Choices[0]

	if choice.Error != nil {
		return Response{}, fmt.Errorf("llm: %s: provider error: %s", p.id, choice.Error.format(p.apiKey))
	}
	if choice.FinishReason == finishError {
		return Response{}, fmt.Errorf("llm: %s: provider returned finish_reason %q", p.id, finishError)
	}

	// A refusal or a filtered completion is a real answer from the model, just
	// not a usable one - so name which it was instead of reporting the generic
	// shape error. Both are checked before the text because either can arrive
	// alongside partial content, and returning that as a successful completion
	// would hand the caller content the provider declined to give.
	if choice.Message.Refusal != "" {
		return Response{}, fmt.Errorf("llm: %s: model refused the request: %s", p.id, choice.Message.Refusal)
	}
	if choice.FinishReason == finishContentFilter {
		return Response{}, fmt.Errorf("llm: %s: response was withheld by the provider's content filter", p.id)
	}
	// A schema-constrained answer is only usable if the model ran to its own
	// stopping point. Anything else - "length", "tool_calls", or a reason
	// added after this was written - means it stopped mid-object, and the
	// caller would get invalid JSON reported as success. Named rather than
	// matched against a list of known-bad reasons so an unfamiliar one is loud.
	if req.Schema != nil && choice.FinishReason != finishStop {
		return Response{}, fmt.Errorf("llm: %s: structured response did not complete: finish_reason %q, want %q", p.id, choice.FinishReason, finishStop)
	}
	if choice.Message.Content == "" {
		return Response{}, fmt.Errorf("llm: %s: response contained no text", p.id)
	}
	if req.Schema != nil {
		if _, ok := decodeJSONObject(json.RawMessage(choice.Message.Content)); !ok {
			return Response{}, fmt.Errorf("llm: %s: structured response was not a JSON object", p.id)
		}
	}

	respModel := out.Model
	if respModel == "" {
		respModel = model
	}
	return Response{
		Provider: p.id,
		Model:    respModel,
		Text:     choice.Message.Content,
	}, nil
}

func (p *openAICompatible) stream(ctx context.Context, req Request, model string, onText func(string) error) (Response, error) {
	body := p.requestBody(req, model)
	body.Stream = true

	var (
		text      strings.Builder
		refusal   strings.Builder
		respModel string
		filtered  bool
	)

	err := doStream(ctx, p.http, p.id, p.url(), p.apiKey, p.setAuth, body, func(data string) error {
		// This wire format doesn't name its events; the stream ends with a
		// sentinel payload instead.
		if data == openAIDone {
			return errStreamDone
		}

		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("llm: %s: decode stream chunk: %w", p.id, err)
		}
		if chunk.Error != nil {
			return fmt.Errorf("llm: %s: stream failed: %s", p.id, chunk.Error.format(p.apiKey))
		}
		if chunk.Model != "" {
			respModel = chunk.Model
		}

		// Only the first choice, exactly like complete. This package never
		// sends "n", so there is only ever one - and concatenating alternate
		// completions into a single answer would be worse than ignoring them.
		if len(chunk.Choices) == 0 {
			return nil
		}
		c := chunk.Choices[0]
		if c.Error != nil {
			return fmt.Errorf("llm: %s: stream failed: %s", p.id, c.Error.format(p.apiKey))
		}
		if c.FinishReason == finishError {
			return fmt.Errorf("llm: %s: stream failed: finish_reason %q", p.id, finishError)
		}
		if c.FinishReason == finishContentFilter {
			filtered = true
		}
		refusal.WriteString(c.Delta.Refusal)
		// Role-only and finish-only chunks carry no content. Those are
		// ordinary, not malformed.
		if c.Delta.Content == "" {
			return nil
		}
		text.WriteString(c.Delta.Content)
		return onText(c.Delta.Content)
	})
	if err != nil {
		return Response{}, err
	}

	// Same precedence as complete: a declined request is named as one, and only
	// then is a textless stream reported as a shape problem.
	if refusal.Len() > 0 {
		return Response{}, fmt.Errorf("llm: %s: model refused the request: %s", p.id, refusal.String())
	}
	if filtered {
		return Response{}, fmt.Errorf("llm: %s: response was withheld by the provider's content filter", p.id)
	}
	if text.Len() == 0 {
		return Response{}, fmt.Errorf("llm: %s: response contained no text", p.id)
	}

	if respModel == "" {
		respModel = model
	}
	return Response{Provider: p.id, Model: respModel, Text: text.String()}, nil
}

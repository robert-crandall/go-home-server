package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestOpenRouterRequests(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "complete"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var got map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/chat/completions" {
					t.Errorf("request = %s %s, want POST /api/v1/chat/completions", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer sk-or-v1-test" {
					t.Errorf("Authorization = %q, want Bearer sk-or-v1-test", r.Header.Get("Authorization"))
				}
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("decode request: %v", err)
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, e := range openAIStream("hello ", "world") {
						_, _ = w.Write([]byte(e))
					}
					return
				}
				_, _ = w.Write([]byte(`{"model":"anthropic/claude-sonnet-4.5","choices":[{"finish_reason":"stop","message":{"content":"hello world"}}]}`))
			}))
			defer srv.Close()

			c := testClient(t, Config{
				OpenRouter: ProviderConfig{APIKey: "  sk-or-v1-test  ", Model: " anthropic/claude-sonnet-4.5 "},
			}, srv)
			req := Request{
				Messages:    []Message{{Role: System, Content: "be terse"}, {Role: User, Content: "hi"}},
				MaxTokens:   64,
				Temperature: Temp(0),
			}

			var resp Response
			if stream {
				chunks, streamed := mustStream(t, c, req)
				resp = streamed
				if !reflect.DeepEqual(chunks, []string{"hello ", "world"}) {
					t.Errorf("chunks = %q", chunks)
				}
			} else {
				resp = mustComplete(t, c, req)
			}

			wantResp := Response{Provider: OpenRouter, Model: "anthropic/claude-sonnet-4.5", Text: "hello world"}
			if resp != wantResp {
				t.Errorf("response = %+v, want %+v", resp, wantResp)
			}

			wantBody := map[string]any{
				"model":       "anthropic/claude-sonnet-4.5",
				"max_tokens":  float64(64),
				"temperature": float64(0),
				"messages": []any{
					map[string]any{"role": "system", "content": "be terse"},
					map[string]any{"role": "user", "content": "hi"},
				},
			}
			if stream {
				wantBody["stream"] = true
			}
			if !reflect.DeepEqual(got, wantBody) {
				t.Errorf("body = %#v, want %#v", got, wantBody)
			}
		})
	}
}

func TestOpenRouterRoutingAndConfigErrors(t *testing.T) {
	if _, err := New(Config{}); err == nil || !strings.Contains(err.Error(), "OPENROUTER_API_KEY") {
		t.Fatalf("empty config error = %v, want OPENROUTER_API_KEY mentioned", err)
	}

	c, err := New(Config{OpenRouter: ProviderConfig{APIKey: "sk-or-v1-test"}})
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Messages: []Message{{Role: User, Content: "hi"}}, MaxTokens: 16}
	if _, err := c.Complete(context.Background(), req); err == nil || !strings.Contains(err.Error(), "OPENROUTER_MODEL") {
		t.Fatalf("missing model error = %v, want OPENROUTER_MODEL", err)
	}

	c, err = New(Config{
		OpenAI:     ProviderConfig{APIKey: "sk-oai"},
		OpenRouter: ProviderConfig{APIKey: "sk-or-v1-test"},
		LMStudio:   LMStudioConfig{BaseURL: "http://localhost:1234"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(context.Background(), req); err == nil || !strings.Contains(err.Error(), "openai, openrouter, lmstudio") {
		t.Fatalf("ambiguous provider error = %v, want openai, openrouter, lmstudio", err)
	}
}

func TestOpenRouterCompleteInBandErrors(t *testing.T) {
	const secret = "sk-or-v1-supersecret"
	longPad := strings.Repeat("a", maxErrorBodyBytes-len(secret)/2)

	for _, tc := range []struct {
		name     string
		body     string
		schema   bool
		wantSubs []string
		noSubs   []string
	}{
		{
			name:     "top-level error after keep-alive whitespace",
			body:     strings.Repeat(" ", maxErrorBodyBytes+1024) + `{"error":{"code":502,"message":"Provider returned error","metadata":{"error_type":"provider_unavailable"}}}`,
			wantSubs: []string{"502", "provider_unavailable", "Provider returned error"},
			noSubs:   []string{"no text"},
		},
		{
			name:     "choice error beats finish_reason and partial content",
			body:     `{"choices":[{"finish_reason":"error","message":{"content":"partial"},"error":{"code":"upstream_timeout","message":"timed out"}}]}`,
			wantSubs: []string{"upstream_timeout", "timed out"},
			noSubs:   []string{"finish_reason"},
		},
		{
			name:     "choice error beats schema finish_reason check",
			body:     `{"choices":[{"finish_reason":"error","message":{"content":"{}"},"error":{"code":502,"message":"upstream crashed"}}]}`,
			schema:   true,
			wantSubs: []string{"502", "upstream crashed"},
			noSubs:   []string{"did not complete"},
		},
		{
			name:     "finish_reason error without choice error",
			body:     `{"choices":[{"finish_reason":"error","message":{"content":"partial"}}]}`,
			wantSubs: []string{"finish_reason", "error"},
		},
		{
			name:     "null code is omitted",
			body:     `{"error":{"code":null,"message":"upstream failed"}}`,
			wantSubs: []string{"upstream failed"},
			noSubs:   []string{"null"},
		},
		{
			name:     "empty error object falls back cleanly",
			body:     `{"error":{}}`,
			wantSubs: []string{"unknown error"},
		},
		{
			name:     "error message redacts key across truncation cap",
			body:     `{"error":{"message":"` + longPad + secret + ` trailing"}}`,
			wantSubs: []string{"provider error"},
			noSubs:   []string{secret, secret[:8]},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := testClient(t, Config{OpenRouter: ProviderConfig{APIKey: secret, Model: "openai/gpt-4o-mini"}}, srv)
			req := Request{Messages: []Message{{Role: User, Content: "hi"}}, MaxTokens: 32}
			if tc.schema {
				req = schemaRequest(OpenRouter)
			}
			resp, err := c.Complete(context.Background(), req)
			if err == nil {
				t.Fatalf("Complete succeeded with %+v, want error", resp)
			}
			if resp != (Response{}) {
				t.Errorf("Response = %+v, want zero value", resp)
			}
			var apiErr *Error
			if errors.As(err, &apiErr) {
				t.Errorf("got *Error %+v for HTTP 200 payload error, want plain error", apiErr)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("err = %q, want substring %q", err.Error(), sub)
				}
			}
			for _, sub := range tc.noSubs {
				if strings.Contains(err.Error(), sub) {
					t.Errorf("err = %q, must not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestOpenRouterStreamInBandErrors(t *testing.T) {
	const secret = "sk-or-v1-streamsecret"

	for _, tc := range []struct {
		name       string
		chunks     []string
		wantChunks []string
		wantSubs   []string
		noSubs     []string
	}{
		{
			name: "top-level chunk error without DONE",
			chunks: []string{
				openAIChunk(`{"choices":[{"delta":{"content":"part"}}]}`),
				openAIChunk(`{"error":{"code":502,"message":"Provider returned error","metadata":{"error_type":"provider_unavailable"}}}`),
			},
			wantChunks: []string{"part"},
			wantSubs:   []string{"502", "provider_unavailable", "Provider returned error"},
			noSubs:     []string{"before completion"},
		},
		{
			name: "choice error aborts before emitting delta content",
			chunks: []string{
				openAIChunk(`{"choices":[{"delta":{"content":"part"}}]}`),
				openAIChunk(`{"choices":[{"finish_reason":"error","delta":{"content":"bad"},"error":{"code":503,"message":"overloaded"}}]}`),
			},
			wantChunks: []string{"part"},
			wantSubs:   []string{"503", "overloaded"},
			noSubs:     []string{"before completion", "finish_reason"},
		},
		{
			name: "finish_reason error aborts before emitting delta content",
			chunks: []string{
				openAIChunk(`{"choices":[{"delta":{"content":"part"}}]}`),
				openAIChunk(`{"choices":[{"finish_reason":"error","delta":{"content":"bad"}}]}`),
			},
			wantChunks: []string{"part"},
			wantSubs:   []string{"finish_reason", "error"},
			noSubs:     []string{"before completion"},
		},
		{
			name: "stream error redacts API key",
			chunks: []string{
				openAIChunk(`{"error":{"code":401,"message":"bad key ` + secret + `"}}`),
			},
			wantChunks: nil,
			wantSubs:   []string{"401", redacted},
			noSubs:     []string{secret},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := sseServer(t, nil, tc.chunks...)
			defer srv.Close()

			c := testClient(t, Config{OpenRouter: ProviderConfig{APIKey: secret, Model: "openai/gpt-4o-mini"}}, srv)
			gotChunks, resp, err := collect(t, c, Request{Messages: []Message{{Role: User, Content: "hi"}}, MaxTokens: 32})
			if err == nil {
				t.Fatalf("Stream succeeded with %+v, want error", resp)
			}
			if resp != (Response{}) {
				t.Errorf("Response = %+v, want zero value", resp)
			}
			var apiErr *Error
			if errors.As(err, &apiErr) {
				t.Errorf("got *Error %+v for HTTP 200 stream error, want plain error", apiErr)
			}
			if !reflect.DeepEqual(gotChunks, tc.wantChunks) {
				t.Errorf("emitted chunks = %q, want %q", gotChunks, tc.wantChunks)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("err = %q, want substring %q", err.Error(), sub)
				}
			}
			for _, sub := range tc.noSubs {
				if strings.Contains(err.Error(), sub) {
					t.Errorf("err = %q, must not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

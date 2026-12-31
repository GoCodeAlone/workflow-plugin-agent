package genkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-agent/provider"
	"github.com/firebase/genkit/go/core/api"
	ollamaPlugin "github.com/firebase/genkit/go/plugins/ollama"
)

func TestOllamaDiscoveredCapabilitiesAndWireConfig(t *testing.T) {
	// The existing provider declares auth mode none. Upstream must not
	// forward a process-level ambient credential to a configured endpoint.
	t.Setenv("OLLAMA_API_KEY", "fixture-ambient-key-must-not-leave-process")
	for _, tc := range []struct {
		name         string
		capabilities []string
		wantTools    bool
	}{
		{"tools", []string{"completion", "tools", "vision"}, true},
		{"no_tools", []string{"completion"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const model = "fixture-model:latest"
			var shows, chats atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Errorf("unexpected authorization forwarded to %s", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/tags":
					if r.Method != http.MethodGet {
						t.Errorf("tags method = %s", r.Method)
					}
					fmt.Fprintf(w, `{"models":[{"name":%q,"model":%q,"digest":"fixture"}]}`, model, model)
				case "/api/show":
					shows.Add(1)
					var req struct {
						Model string `json:"model"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Method != http.MethodPost || req.Model != model {
						t.Errorf("show request = %s %q, err %v", r.Method, req.Model, err)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"capabilities": tc.capabilities})
				case "/api/chat":
					chats.Add(1)
					var req struct {
						Model   string `json:"model"`
						Think   *bool  `json:"think"`
						Stream  bool   `json:"stream"`
						Options struct {
							NumCtx     int `json:"num_ctx"`
							NumPredict int `json:"num_predict"`
						} `json:"options"`
						Tools []json.RawMessage `json:"tools"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode chat: %v", err)
						http.Error(w, "invalid request", http.StatusBadRequest)
						return
					}
					if r.Method != http.MethodPost || req.Model != model || req.Think == nil || *req.Think || req.Options.NumCtx != 4096 || req.Options.NumPredict != 321 {
						t.Errorf("Ollama wire config = %#v", req)
					}
					if req.Stream {
						fmt.Fprintln(w, `{"model":"fixture-model:latest","message":{"role":"assistant","content":"po"},"done":false}`)
						fmt.Fprintln(w, `{"model":"fixture-model:latest","message":{"role":"assistant","content":"ng"},"done":true,"prompt_eval_count":2,"eval_count":3}`)
						return
					}
					if len(req.Tools) != 1 {
						t.Errorf("tools in chat = %d, want 1", len(req.Tools))
					}
					fmt.Fprintln(w, `{"model":"fixture-model:latest","message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"fixture_tool","arguments":{"value":"ok"}}}]},"done":true}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			p, err := NewOllamaProvider(t.Context(), model, server.URL, 321, 4096)
			if err != nil {
				t.Fatal(err)
			}
			gp, ok := p.(*genkitProvider)
			if !ok {
				t.Fatalf("provider type = %T", p)
			}
			action, ok := ollamaPlugin.Model(gp.g, model).(api.Action)
			if !ok {
				t.Fatal("Ollama model is not a registered action")
			}
			metadata, ok := action.Desc().Metadata["model"].(map[string]any)
			if !ok {
				t.Fatal("model metadata not present")
			}
			supports, ok := metadata["supports"].(map[string]any)
			if !ok || supports["tools"] != tc.wantTools || supports["media"] != tc.wantTools {
				t.Errorf("registered capabilities = %#v; wanted tools and vision %t", supports, tc.wantTools)
			}
			tools := []provider.ToolDef{{Name: "fixture_tool", Description: "Fixture only", Parameters: map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}}}
			msgs := []provider.Message{{Role: provider.RoleUser, Content: "ping"}}
			if tc.wantTools {
				resp, err := p.Chat(t.Context(), msgs, tools)
				if err != nil || resp == nil || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "fixture_tool" {
					t.Fatalf("tool response = %#v, error = %v", resp, err)
				}
			} else {
				if _, err := p.Chat(t.Context(), msgs, tools); err == nil {
					t.Error("server-reported no-tools model accepted tools")
				}
				if got := chats.Load(); got != 0 {
					t.Errorf("tool request reached no-tools endpoint %d times", got)
				}
			}
			if shows.Load() != 1 {
				t.Errorf("capability requests = %d; want one discovered model", shows.Load())
			}

			stream, err := p.Stream(t.Context(), msgs, nil)
			if err != nil {
				t.Fatal(err)
			}
			var text string
			var done int
			for e := range stream {
				switch e.Type {
				case "text":
					text += e.Text
				case "done":
					done++
				case "error":
					t.Fatalf("stream: %s", e.Error)
				}
			}
			if text != "pong" || done != 1 {
				t.Fatalf("stream text = %q, done = %d", text, done)
			}
		})
	}
}

func TestOllamaDiscoveryHonorsCallerCancellation(t *testing.T) {
	t.Setenv("OLLAMA_API_KEY", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			fmt.Fprintln(w, `{"models":[{"name":"fixture-model","model":"fixture-model","digest":"fixture"}]}`)
		case "/api/show":
			// Consume the POST body so server cancellation is not obstructed by
			// unread request bytes. Teardown also independently releases this
			// owned handler even when the assertion fails.
			_, _ = io.Copy(io.Discard, r.Body)
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() { cancel(); close(release); server.Close() }()
	result := make(chan error, 1)
	go func() { _, err := NewOllamaProvider(ctx, "fixture-model", server.URL, 0, 0); result <- err }()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("provider returned without starting discovery: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled discovery returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled discovery did not return")
	}
}

func TestOllamaUnknownCapabilitiesRemainConservative(t *testing.T) {
	t.Setenv("OLLAMA_API_KEY", "")
	var chats atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			fmt.Fprintln(w, `{"models":[{"name":"unknown-fixture","model":"unknown-fixture","digest":"fixture"}]}`)
		case "/api/show":
			http.NotFound(w, r)
		case "/api/chat":
			chats.Add(1)
			http.Error(w, "unexpected tool use", http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p, err := NewOllamaProvider(t.Context(), "unknown-fixture", server.URL, 0, 0)
	if err != nil {
		t.Fatalf("older server factory: %v", err)
	}
	gp := p.(*genkitProvider)
	action, ok := ollamaPlugin.Model(gp.g, "unknown-fixture").(api.Action)
	if !ok {
		t.Fatal("missing fallback model")
	}
	metadata, ok := action.Desc().Metadata["model"].(map[string]any)
	if !ok {
		t.Fatal("missing model metadata")
	}
	supports, ok := metadata["supports"].(map[string]any)
	if !ok || supports["tools"] != false || supports["media"] != false {
		t.Fatalf("unknown fallback claims unsupported capabilities: %#v", supports)
	}
	if _, err := p.Chat(t.Context(), []provider.Message{{Role: provider.RoleUser, Content: "ping"}}, []provider.ToolDef{{Name: "fixture", Parameters: map[string]any{"type": "object"}}}); err == nil {
		t.Fatal("unknown capability accepted tools")
	}
	if chats.Load() != 0 {
		t.Fatal("unknown capability dispatched tool request")
	}
}

type ollamaRoundTripFunc func(*http.Request) (*http.Response, error)

func (f ollamaRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAnonymousOllamaTransportDoesNotMutateRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://fixture.invalid/api/chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer fixture-only")
	req.Header.Set("X-Fixture", "preserved")
	want := &http.Response{StatusCode: http.StatusOK}
	transport := anonymousOllamaTransport{base: ollamaRoundTripFunc(func(out *http.Request) (*http.Response, error) {
		if out == req || out.Context() != ctx || out.Method != req.Method || out.URL.String() != req.URL.String() || out.Header.Get("Authorization") != "" || out.Header.Get("X-Fixture") != "preserved" {
			t.Fatal("unexpected delegated request identity, metadata, or authorization")
		}
		out.Header.Set("X-Fixture", "changed by delegate")
		return want, nil
	})}
	resp, err := transport.RoundTrip(req)
	if err != nil || resp != want {
		t.Fatalf("delegate result = %v, error %v", resp, err)
	}
	if req.Header.Get("Authorization") != "Bearer fixture-only" || req.Header.Get("X-Fixture") != "preserved" {
		t.Fatal("transport mutated original request headers")
	}
}

package console

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/everyapi-ai/everyapi-edge/internal/protocol"
	edgeruntime "github.com/everyapi-ai/everyapi-edge/internal/runtime"
)

func openAIConsole(t *testing.T) http.Handler {
	t.Helper()
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected %s %s on an OpenAI-compatible runtime", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"qwen4-35b-a3b"}]}`)
	}))
	t.Cleanup(runtime.Close)
	return NewHandlers(Config{
		OllamaURL:            runtime.URL,
		TextRuntimeVRAMBytes: 20 << 30,
		// main passes the configured URL as-is; a stray space or slash from an env file must not break the console.
		TextRuntime:             edgeruntime.TextRuntime{URL: " " + runtime.URL + "/ ", API: edgeruntime.TextAPIOpenAI, APIKey: "k"},
		TextRuntimeCapabilities: []protocol.CapabilityID{protocol.CapabilityTextChat, protocol.CapabilityTextVision},
	}, NewStore(16)).Control
}

func TestConsoleListsAnOpenAICompatibleRuntime(t *testing.T) {
	h := openAIConsole(t)
	for path, want := range map[string]string{
		"/api/models":  `"name":"qwen4-35b-a3b"`,
		"/api/runtime": `"version":"openai-compatible"`,
		"/api/models/capabilities?name=qwen4-35b-a3b": `"capabilities":["completion","vision"]`,
		"/api/capabilities":                           `"text.vision"`,
	} {
		response := httptest.NewRecorder()
		h.ServeHTTP(response, consoleHTTPRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), want) {
			t.Errorf("GET %s = %d %s, want %s", path, response.Code, response.Body.String(), want)
		}
	}
}

func TestConsoleRefusesOllamaOnlyActionsOnAnOpenAICompatibleRuntime(t *testing.T) {
	h := openAIConsole(t)
	for _, request := range []*http.Request{
		consoleHTTPRequest(http.MethodPost, "/api/models/pull", strings.NewReader(`{"name":"qwen3:8b"}`)),
		consoleHTTPRequest(http.MethodDelete, "/api/models?name=qwen4-35b-a3b", nil),
		consoleHTTPRequest(http.MethodPost, "/api/models/benchmark", strings.NewReader(`{"model":"qwen4-35b-a3b"}`)),
		consoleHTTPRequest(http.MethodPost, "/api/runtime/unload", strings.NewReader(`{"model":"qwen4-35b-a3b"}`)),
		consoleHTTPRequest(http.MethodPost, "/api/runtime/unload-all", nil),
		consoleHTTPRequest(http.MethodPost, "/api/playground/chat", strings.NewReader(`{"model":"qwen4-35b-a3b","messages":[{"role":"user","content":"hi"}]}`)),
	} {
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "need Ollama") {
			t.Errorf("%s %s = %d %s", request.Method, request.URL.Path, response.Code, response.Body.String())
		}
	}
}

func TestConsoleOnlyDescribesModelsTheOpenAIRuntimeLists(t *testing.T) {
	h := openAIConsole(t)
	response := httptest.NewRecorder()
	h.ServeHTTP(response, consoleHTTPRequest(http.MethodGet, "/api/models/capabilities?name=not-served", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("capabilities of an unlisted model = %d %s", response.Code, response.Body.String())
	}
}

func TestConsoleOverviewCountsTheDeclaredTextRuntimeMemory(t *testing.T) {
	h := openAIConsole(t)
	response := httptest.NewRecorder()
	h.ServeHTTP(response, consoleHTTPRequest(http.MethodGet, "/api/overview", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"loaded_vram_bytes":21474836480`) {
		t.Fatalf("overview = %d %s", response.Code, response.Body.String())
	}
}

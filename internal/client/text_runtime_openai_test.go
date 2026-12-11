package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	edgeruntime "github.com/everyapi-ai/everyapi-edge/internal/runtime"
)

// openAIRuntimeServer serves only the OpenAI surface, failing the test on any Ollama-native route.
func openAIRuntimeServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenAIRuntimeFingerprintMatchesTheSessionBaseline(t *testing.T) {
	srv := openAIRuntimeServer(t)
	c := &Client{cfg: Config{
		OllamaURL:              srv.URL,
		TextRuntime:            edgeruntime.TextRuntime{API: edgeruntime.TextAPIOpenAI, APIKey: "k"},
		HTTPClient:             srv.Client(),
		TextModels:             []string{"qwen4-35b-a3b"},
		TextResponsesSupported: true,
	}}
	got := c.probeTextRuntimeFingerprint(context.Background())
	if want := textRuntimeFingerprint(c.cfg.TextModels, c.cfg.TextResponsesSupported); got != want {
		t.Fatalf("fingerprint = %q, want the baseline %q; a mismatch re-registers the session on every heartbeat", got, want)
	}

	c.cfg.TextRuntime.APIKey = "wrong"
	if got := c.probeTextRuntimeFingerprint(context.Background()); got != "unavailable" {
		t.Fatalf("fingerprint with a rejected key = %q", got)
	}
}

func TestOpenAIRuntimeSkipsOllamaOnlyProbesAndPulls(t *testing.T) {
	srv := openAIRuntimeServer(t)
	c := &Client{cfg: Config{
		OllamaURL:   srv.URL,
		TextRuntime: edgeruntime.TextRuntime{API: edgeruntime.TextAPIOpenAI, APIKey: "k"},
		HTTPClient:  srv.Client(),
		Log:         func(string, string) {},
	}}
	if got := c.ollamaVRAMBytes(context.Background()); got != 0 {
		t.Fatalf("VRAM = %d", got)
	}
	c.cfg.TextRuntimeVRAMBytes = 20 << 30
	if got := c.ollamaVRAMBytes(context.Background()); got != 20<<30 {
		t.Fatalf("VRAM = %d, want the declared reservation so image admission sees the GPU as occupied", got)
	}
	c.pullRecommendedModels(context.Background(), []string{"qwen3:8b"})
}

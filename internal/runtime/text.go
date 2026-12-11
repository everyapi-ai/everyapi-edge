package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

const maxDiscoveryResponseBytes = 4 << 20

// ErrTextAPIUnsupported is returned for an operation the configured text runtime has no route for: model inspection and management exist only on Ollama.
var ErrTextAPIUnsupported = errors.New("not supported by an OpenAI-compatible text runtime")

// TextAPI names the HTTP surface of the local text runtime.
type TextAPI string

const (
	// TextAPIOllama is Ollama: model inventory, capabilities and management through its native /api/* routes, inference through its OpenAI-compatible /v1/* routes.
	TextAPIOllama TextAPI = "ollama"
	// TextAPIOpenAI is any server that speaks only the OpenAI /v1/* surface (seppia, vLLM, llama.cpp server, LM Studio). It lists models through /v1/models and has no way to report per-model capabilities or to pull, delete or unload models.
	TextAPIOpenAI TextAPI = "openai"
)

// TextRuntime is how the agent reaches the local text runtime.
type TextRuntime struct {
	URL    string
	API    TextAPI
	APIKey string
}

// IsOpenAI reports whether the runtime is a plain OpenAI-compatible server rather than Ollama.
func (r TextRuntime) IsOpenAI() bool { return r.API == TextAPIOpenAI }

type TextClient struct {
	target *Target
	api    TextAPI
}

// NewTextClient talks to an Ollama runtime at baseURL.
func NewTextClient(baseURL string, client HTTPDoer) *TextClient {
	return NewTextClientForRuntime(TextRuntime{URL: baseURL, API: TextAPIOllama}, client)
}

// NewTextClientForRuntime talks to the runtime described by rt, in its own dialect.
func NewTextClientForRuntime(rt TextRuntime, client HTTPDoer) *TextClient {
	target := newTarget(KindText, rt.URL, client)
	target.apiKey = strings.TrimSpace(rt.APIKey)
	api := rt.API
	if api == "" {
		api = TextAPIOllama
	}
	return &TextClient{target: target, api: api}
}

// API reports the dialect this client speaks.
func (c *TextClient) API() TextAPI { return c.api }

func (c *TextClient) Do(ctx context.Context, method, path string, headers http.Header, body io.Reader) (*http.Response, error) {
	return c.target.Do(ctx, method, path, headers, body)
}

// InstalledModel names one model the local text runtime has on disk together with the marker that changes when the same tag is re-pulled. Callers that cache anything derived from a model's contents key on both: the name alone cannot tell `qwen3:8b` from the `qwen3:8b` that replaced it.
type InstalledModel struct {
	Name    string
	Version string
}

// InstalledModels reads the native tag list, or /v1/models on an OpenAI-compatible runtime. Version carries Ollama's `modified_at` and is empty when the runtime does not report one, which callers must read as "cannot tell whether this changed".
func (c *TextClient) InstalledModels(ctx context.Context) ([]InstalledModel, error) {
	if c.api == TextAPIOpenAI {
		return c.openAIModels(ctx)
	}
	response, err := c.target.Do(ctx, http.MethodGet, "/api/tags", nil, nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return nil, err
	}

	var payload struct {
		Models []struct {
			Name       string `json:"name"`
			ModifiedAt string `json:"modified_at"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxDiscoveryResponseBytes)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode local text runtime models: %w", err)
	}
	models := make([]InstalledModel, 0, len(payload.Models))
	seen := make(map[string]struct{}, len(payload.Models))
	for _, model := range payload.Models {
		name := strings.TrimSpace(model.Name)
		if name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, InstalledModel{Name: name, Version: strings.TrimSpace(model.ModifiedAt)})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Name < models[j].Name })
	return models, nil
}

// openAIModels reads GET /v1/models. The OpenAI shape carries no content marker comparable to Ollama's modified_at, so Version stays empty.
func (c *TextClient) openAIModels(ctx context.Context) ([]InstalledModel, error) {
	response, err := c.target.Do(ctx, http.MethodGet, "/v1/models", nil, nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxDiscoveryResponseBytes)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode local text runtime models: %w", err)
	}
	models := make([]InstalledModel, 0, len(payload.Data))
	seen := make(map[string]struct{}, len(payload.Data))
	for _, model := range payload.Data {
		name := strings.TrimSpace(model.ID)
		if name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, InstalledModel{Name: name})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Name < models[j].Name })
	return models, nil
}

func (c *TextClient) Models(ctx context.Context) ([]string, error) {
	installed, err := c.InstalledModels(ctx)
	if err != nil {
		return nil, err
	}
	models := make([]string, 0, len(installed))
	for _, model := range installed {
		models = append(models, model.Name)
	}
	return models, nil
}

// SupportsResponses reports whether Ollama is new enough to serve /v1/responses. An OpenAI-compatible runtime has no version to read; whether it serves /v1/responses is declared by the operator instead (see config.TextRuntimeCapabilities), so this answers false for it.
func (c *TextClient) SupportsResponses(ctx context.Context) (bool, error) {
	if c.api == TextAPIOpenAI {
		return false, nil
	}
	response, err := c.target.Do(ctx, http.MethodGet, "/api/version", nil, nil)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return false, err
	}
	var payload struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxDiscoveryResponseBytes)).Decode(&payload); err != nil {
		return false, fmt.Errorf("decode local text runtime version: %w", err)
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(strings.TrimSpace(payload.Version), "%d.%d.%d", &major, &minor, &patch); err != nil {
		return false, fmt.Errorf("decode local text runtime version: %w", err)
	}
	return major > 0 || minor > 13 || minor == 13 && patch >= 3, nil
}

// ModelCapabilities asks the local text runtime for the concrete operations one installed model supports. Model tags alone are not enough: an embedding-only model and a chat model can both be present in /api/tags but cannot serve the same endpoint.
//
// An OpenAI-compatible runtime has no equivalent, so this returns ErrTextAPIUnsupported for it.
func (c *TextClient) ModelCapabilities(ctx context.Context, model string) ([]string, error) {
	if c.api == TextAPIOpenAI {
		return nil, ErrTextAPIUnsupported
	}
	payload, err := json.Marshal(struct {
		Model string `json:"model"`
	}{Model: strings.TrimSpace(model)})
	if err != nil {
		return nil, err
	}
	response, err := c.target.Do(ctx, http.MethodPost, "/api/show", http.Header{"Content-Type": []string{"application/json"}}, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return nil, err
	}
	var result struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxDiscoveryResponseBytes)).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode local text runtime model capabilities: %w", err)
	}
	return normalizedStrings(result.Capabilities), nil
}

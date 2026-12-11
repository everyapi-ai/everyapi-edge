// Package config gathers the agent's startup configuration from environment variables. Env (not flags / config file) because the canonical packaging is docker-compose, where env vars are the supplier's only interface to the running container.
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/everyapi-ai/everyapi-edge/internal/protocol"
	edgeruntime "github.com/everyapi-ai/everyapi-edge/internal/runtime"
)

// Config is what main.go assembles before constructing the client.
type Config struct {
	// LocalPreview runs the local control room without registering or reconnecting to a gateway. It exists for LAN UI evaluation only.
	LocalPreview bool
	// GatewayURL — base URL of the EveryAPI gateway. Required.
	GatewayURL string
	// NodeID — the EdgeNode primary key the seller created via the dashboard. Required, positive int.
	NodeID int64
	// RegistrationToken — the one-time secret the dashboard handed over. Required on first run, OPTIONAL on subsequent runs (the Ed25519 identity in IdentityPath takes over).
	RegistrationToken string
	// IdentityPath — where the Ed25519 keypair is persisted. The docker-compose default mounts $HOST_VOL into the container at this path so the key survives container restarts.
	IdentityPath string
	// OllamaURL — where to forward inbound buyer requests: the local text runtime's base URL, without /v1. It names Ollama for history; with TextRuntimeAPI=openai it points at any OpenAI-compatible server. EVERYAPI_TEXT_RUNTIME_URL takes precedence over OLLAMA_URL, because the shipped Compose files set OLLAMA_URL to their bundled Ollama themselves.
	OllamaURL string
	// TextRuntimeAPI is the HTTP surface of the text runtime at OllamaURL (EVERYAPI_TEXT_RUNTIME_API): "ollama" (default) or "openai" for a server that only speaks the OpenAI /v1/* routes.
	TextRuntimeAPI edgeruntime.TextAPI
	// TextRuntimeAPIKey is sent as a bearer token to an OpenAI-compatible text runtime started with an API key (EVERYAPI_TEXT_RUNTIME_API_KEY). It is never sent to any other runtime.
	TextRuntimeAPIKey string
	// TextRuntimeCapabilities is what an OpenAI-compatible text runtime offers for every model it lists (EVERYAPI_TEXT_RUNTIME_CAPABILITIES, comma-separated: chat, completion, responses, embedding, vision; default chat). Such a server cannot report per-model capabilities the way Ollama's /api/show does, so the operator declares them; advertising one the server lacks would route buyers to a failing endpoint.
	TextRuntimeCapabilities []protocol.CapabilityID
	// TextRuntimeVRAMMB is the GPU memory an OpenAI-compatible text runtime holds (EVERYAPI_TEXT_RUNTIME_VRAM_MB). Ollama reports this through /api/ps; vLLM, llama.cpp and seppia reserve their memory at startup and report nothing, so without it the node would count that memory as free and admit image or video work that cannot fit.
	TextRuntimeVRAMMB int
	// DiffusersURL is an optional local image-generation/editing runtime. It is intentionally separate from Ollama because diffusion pipelines use a different model format and API surface.
	DiffusersURL string
	// SpeechURL is an optional local text-to-speech runtime, separate again because Kokoro synthesis returns audio bytes rather than the token stream Ollama produces.
	SpeechURL string
	// TranscriptionURL is an optional local speech-to-text runtime serving transcription and translation independently from synthesis.
	TranscriptionURL string
	VideoURL         string
	RenderURL        string
	RerankURL        string
	// NodeName / Hardware / Location — supplier-declared metadata reported on every connect. Picked up from env so the docker-compose .env is the single config seam.
	NodeName    string
	GPUModel    string
	VRAMTotalGB int
	CountryISO2 string
	// ResourcePolicy controls admission independently for each local runtime. Separate limits prevent a long image or video job from consuming the text pool and let the operator reserve enough VRAM for the selected workload before a local request starts.
	ResourcePolicy protocol.ResourcePolicy
	// Workloads — capability declaration (EVERYAPI_WORKLOADS, comma- separated; see protocol.KnownWorkloads). Optional: the gateway only uses this to backfill nodes whose seller never declared workloads in the dashboard — the dashboard value wins otherwise.
	Workloads []string
	// ConsoleAddr is the local HTTP listener for the embedded supplier console. A direct binary defaults to loopback; Compose deliberately overrides it to 0.0.0.0 inside the container while Compose publishes the port on the supplier's trusted LAN. A direct binary remains loopback-only by default.
	ConsoleAddr string
	// ConsoleToken pairs a browser with a non-loopback Control Room. Installers generate and persist it; direct loopback-only binaries may leave it empty.
	ConsoleToken string
	// ConsoleAllowedHosts names the extra Host headers the console answers to (EVERYAPI_CONSOLE_ALLOWED_HOSTS, comma-separated). The console rejects any other name so DNS rebinding cannot reach it; IP literals, localhost, and the hostname in ConsoleAddr are always accepted. Set this when a wildcard bind is reached through an mDNS or LAN name (studio.local, edge.internal).
	ConsoleAllowedHosts []string
	// OllamaStoragePath is the model root visible to the agent process. It is used by the local console for storage inspection and migration planning.
	OllamaStoragePath string
	// MaxConcurrentRequests bounds accepted gateway work before the agent reports node_busy. GPU-backed requests are serialized separately, so this is the total queue plus CPU TTS capacity.
	MaxConcurrentRequests int
}

// Validate returns the first config defect, or nil if the agent can start. main.go calls this before doing anything expensive (keypair generation, network dials) so misconfiguration fails in <100ms.
func (c Config) Validate() error {
	if !c.LocalPreview {
		if strings.TrimSpace(c.GatewayURL) == "" {
			return errors.New("EVERYAPI_GATEWAY is required (e.g. https://api.everyapi.ai)")
		}
		if c.NodeID <= 0 {
			return errors.New("EVERYAPI_NODE_ID is required and must be a positive integer")
		}
	}
	if strings.TrimSpace(c.OllamaURL) == "" {
		return errors.New("OLLAMA_URL is required (e.g. http://ollama:11434)")
	}
	switch c.TextRuntimeAPI {
	case "", edgeruntime.TextAPIOllama, edgeruntime.TextAPIOpenAI:
	default:
		return fmt.Errorf("EVERYAPI_TEXT_RUNTIME_API must be %q or %q, got %q", edgeruntime.TextAPIOllama, edgeruntime.TextAPIOpenAI, c.TextRuntimeAPI)
	}
	if c.TextRuntimeAPI == edgeruntime.TextAPIOpenAI {
		if trimmed := strings.TrimRight(strings.TrimSpace(c.OllamaURL), "/"); strings.HasSuffix(trimmed, "/v1") {
			return fmt.Errorf("the text runtime URL must not end in /v1 (got %q): the agent appends /v1/... itself, so use %q", c.OllamaURL, strings.TrimSuffix(trimmed, "/v1"))
		}
		if c.TextRuntimeVRAMMB < 0 {
			return errors.New("EVERYAPI_TEXT_RUNTIME_VRAM_MB must not be negative")
		}
		if len(c.TextRuntimeCapabilities) == 0 {
			return errors.New("EVERYAPI_TEXT_RUNTIME_CAPABILITIES must name at least one of " + strings.Join(textRuntimeCapabilityNames(), ", "))
		}
		for _, id := range c.TextRuntimeCapabilities {
			if _, ok := textRuntimeCapabilityPaths[id]; !ok {
				return fmt.Errorf("EVERYAPI_TEXT_RUNTIME_CAPABILITIES: unknown capability %q (known: %s)", strings.TrimPrefix(string(id), "text."), strings.Join(textRuntimeCapabilityNames(), ", "))
			}
		}
	} else if strings.TrimSpace(c.TextRuntimeAPIKey) != "" {
		return errors.New("EVERYAPI_TEXT_RUNTIME_API_KEY applies only to EVERYAPI_TEXT_RUNTIME_API=openai")
	} else if c.TextRuntimeVRAMMB != 0 {
		return errors.New("EVERYAPI_TEXT_RUNTIME_VRAM_MB applies only to EVERYAPI_TEXT_RUNTIME_API=openai; Ollama reports its own memory")
	}
	if c.IdentityPath == "" {
		return errors.New("EVERYAPI_IDENTITY_PATH must be set or the agent will not persist its keypair")
	}
	host, _, err := net.SplitHostPort(c.ConsoleAddr)
	if err != nil {
		return fmt.Errorf("EVERYAPI_CONSOLE_ADDR must be host:port: %w", err)
	}
	consoleToken := strings.TrimSpace(c.ConsoleToken)
	if consoleToken != "" && len(consoleToken) < 32 {
		return errors.New("EVERYAPI_CONSOLE_TOKEN must be at least 32 characters")
	}
	if !isLoopbackConsoleHost(host) && consoleToken == "" {
		return errors.New("EVERYAPI_CONSOLE_TOKEN is required when EVERYAPI_CONSOLE_ADDR is not loopback")
	}
	if c.VRAMTotalGB < 0 {
		return errors.New("EVERYAPI_VRAM_GB must not be negative")
	}
	if err := validateResourcePolicy(c.ResourcePolicy, c.VRAMTotalGB); err != nil {
		return err
	}
	if c.MaxConcurrentRequests <= 0 || c.MaxConcurrentRequests > 64 {
		return errors.New("EVERYAPI_MAX_CONCURRENT_REQUESTS must be between 1 and 64")
	}
	for _, w := range c.Workloads {
		if !knownWorkload(w) {
			return fmt.Errorf("EVERYAPI_WORKLOADS contains unknown value %q (allowed: %s)",
				w, strings.Join(protocol.KnownWorkloads, ", "))
		}
	}
	return nil
}

func validateResourcePolicy(policy protocol.ResourcePolicy, totalVRAMGB int) error {
	policies := []struct {
		name   string
		policy protocol.RuntimeResourcePolicy
	}{
		{name: "text", policy: policy.Text},
		{name: "image", policy: policy.Image},
		{name: "speech", policy: policy.Speech},
		{name: "video", policy: policy.Video},
		{name: "render", policy: policy.Render},
		{name: "rerank", policy: policy.Rerank},
	}
	for _, item := range policies {
		if item.policy.MaxConcurrent < 1 || item.policy.MaxConcurrent > 64 {
			return fmt.Errorf("%s max concurrency must be between 1 and 64", item.name)
		}
		if item.policy.ReserveVRAMMB < 0 {
			return fmt.Errorf("%s VRAM reserve must not be negative", item.name)
		}
		if totalVRAMGB > 0 && item.policy.ReserveVRAMMB > int64(totalVRAMGB)*1024 {
			return fmt.Errorf("%s VRAM reserve exceeds the detected device total", item.name)
		}
	}
	return nil
}

func defaultResourcePolicy() protocol.ResourcePolicy {
	return protocol.ResourcePolicy{
		Text:   protocol.RuntimeResourcePolicy{MaxConcurrent: 4},
		Image:  protocol.RuntimeResourcePolicy{MaxConcurrent: 1},
		Speech: protocol.RuntimeResourcePolicy{MaxConcurrent: 2},
		Video:  protocol.RuntimeResourcePolicy{MaxConcurrent: 1},
		Render: protocol.RuntimeResourcePolicy{MaxConcurrent: 1},
		Rerank: protocol.RuntimeResourcePolicy{MaxConcurrent: 2},
	}
}

func resourcePolicyFromEnv() protocol.ResourcePolicy {
	policy := defaultResourcePolicy()
	globalRaw := os.Getenv("EVERYAPI_MAX_CONCURRENT_REQUESTS")
	if strings.TrimSpace(globalRaw) != "" {
		if global := parseConcurrentRequests(globalRaw); global > 0 {
			policy.Text.MaxConcurrent = global
			policy.Image.MaxConcurrent = global
			policy.Speech.MaxConcurrent = global
			policy.Video.MaxConcurrent = global
			policy.Render.MaxConcurrent = global
			policy.Rerank.MaxConcurrent = global
		}
	}
	policy.Text = resourceRuntimePolicyFromEnv("TEXT", policy.Text.MaxConcurrent)
	policy.Image = resourceRuntimePolicyFromEnv("IMAGE", policy.Image.MaxConcurrent)
	policy.Speech = resourceRuntimePolicyFromEnv("SPEECH", policy.Speech.MaxConcurrent)
	policy.Video = resourceRuntimePolicyFromEnv("VIDEO", policy.Video.MaxConcurrent)
	policy.Render = resourceRuntimePolicyFromEnv("RENDER", policy.Render.MaxConcurrent)
	policy.Rerank = resourceRuntimePolicyFromEnv("RERANK", policy.Rerank.MaxConcurrent)
	return policy
}

func resourceRuntimePolicyFromEnv(name string, defaultMax int) protocol.RuntimeResourcePolicy {
	return protocol.RuntimeResourcePolicy{
		MaxConcurrent: int(parseInt64(defaultStr(os.Getenv("EVERYAPI_MAX_CONCURRENT_"+name), strconv.Itoa(defaultMax)))),
		ReserveVRAMMB: parseInt64(os.Getenv("EVERYAPI_RESERVE_VRAM_MB_" + name)),
	}
}

func knownWorkload(w string) bool {
	for _, k := range protocol.KnownWorkloads {
		if w == k {
			return true
		}
	}
	return false
}

// FromEnv reads every recognised variable. Missing optional fields stay zero-valued; required-field defects surface from Validate().
func FromEnv() Config {
	return Config{
		LocalPreview:            parseBool(os.Getenv("EVERYAPI_LOCAL_PREVIEW")),
		GatewayURL:              os.Getenv("EVERYAPI_GATEWAY"),
		NodeID:                  parseInt64(os.Getenv("EVERYAPI_NODE_ID")),
		RegistrationToken:       strings.TrimSpace(os.Getenv("EVERYAPI_REGISTRATION_TOKEN")),
		IdentityPath:            defaultStr(os.Getenv("EVERYAPI_IDENTITY_PATH"), "/var/lib/everyapi-edge/identity.json"),
		OllamaURL:               defaultStr(strings.TrimSpace(os.Getenv("EVERYAPI_TEXT_RUNTIME_URL")), defaultStr(os.Getenv("OLLAMA_URL"), "http://ollama:11434")),
		TextRuntimeAPI:          edgeruntime.TextAPI(strings.ToLower(defaultStr(strings.TrimSpace(os.Getenv("EVERYAPI_TEXT_RUNTIME_API")), string(edgeruntime.TextAPIOllama)))),
		TextRuntimeAPIKey:       strings.TrimSpace(os.Getenv("EVERYAPI_TEXT_RUNTIME_API_KEY")),
		TextRuntimeVRAMMB:       int(parseInt64(os.Getenv("EVERYAPI_TEXT_RUNTIME_VRAM_MB"))),
		TextRuntimeCapabilities: parseTextRuntimeCapabilities(defaultStr(strings.TrimSpace(os.Getenv("EVERYAPI_TEXT_RUNTIME_CAPABILITIES")), "chat")),
		DiffusersURL:            strings.TrimSpace(os.Getenv("EVERYAPI_DIFFUSERS_URL")),
		SpeechURL:               strings.TrimSpace(os.Getenv("EVERYAPI_SPEECH_URL")),
		TranscriptionURL:        strings.TrimSpace(os.Getenv("EVERYAPI_TRANSCRIPTION_URL")),
		VideoURL:                strings.TrimSpace(os.Getenv("EVERYAPI_VIDEO_URL")),
		RenderURL:               strings.TrimSpace(os.Getenv("EVERYAPI_RENDER_URL")),
		RerankURL:               strings.TrimSpace(os.Getenv("EVERYAPI_RERANK_URL")),
		NodeName:                os.Getenv("EVERYAPI_NODE_NAME"),
		GPUModel:                os.Getenv("EVERYAPI_GPU_MODEL"),
		VRAMTotalGB:             int(parseInt64(os.Getenv("EVERYAPI_VRAM_GB"))),
		CountryISO2:             strings.ToUpper(os.Getenv("EVERYAPI_COUNTRY")),
		ResourcePolicy:          resourcePolicyFromEnv(),
		Workloads:               parseWorkloads(os.Getenv("EVERYAPI_WORKLOADS")),
		ConsoleAddr:             defaultStr(os.Getenv("EVERYAPI_CONSOLE_ADDR"), "127.0.0.1:8421"),
		ConsoleToken:            strings.TrimSpace(os.Getenv("EVERYAPI_CONSOLE_TOKEN")),
		ConsoleAllowedHosts:     parseHostList(os.Getenv("EVERYAPI_CONSOLE_ALLOWED_HOSTS")),
		OllamaStoragePath:       defaultOllamaStoragePath(),
		MaxConcurrentRequests:   parseConcurrentRequests(os.Getenv("EVERYAPI_MAX_CONCURRENT_REQUESTS")),
	}
}

// TextRuntime is how the rest of the agent reaches the text runtime.
func (c Config) TextRuntime() edgeruntime.TextRuntime {
	return edgeruntime.TextRuntime{URL: c.OllamaURL, API: c.TextRuntimeAPI, APIKey: c.TextRuntimeAPIKey}
}

// textRuntimeCapabilityPaths is what an OpenAI-compatible text runtime may declare, with the route each one is served on.
var textRuntimeCapabilityPaths = map[protocol.CapabilityID]string{
	protocol.CapabilityTextChat:       "/v1/chat/completions",
	protocol.CapabilityTextCompletion: "/v1/completions",
	protocol.CapabilityTextResponses:  "/v1/responses",
	protocol.CapabilityTextEmbedding:  "/v1/embeddings",
	protocol.CapabilityTextVision:     "/v1/chat/completions",
}

// textCapabilityOrder is the order text capabilities are reported in, whichever runtime they come from.
var textCapabilityOrder = []protocol.CapabilityID{
	protocol.CapabilityTextChat,
	protocol.CapabilityTextCompletion,
	protocol.CapabilityTextResponses,
	protocol.CapabilityTextEmbedding,
	protocol.CapabilityTextVision,
}

// DeclaredTextCapabilities reports an OpenAI-compatible runtime's capabilities as the operator declared them, for every model it lists: such a server cannot be asked what each model supports. The bool says whether /v1/responses is among them.
func DeclaredTextCapabilities(declared []protocol.CapabilityID, models []string) ([]protocol.Capability, bool) {
	unique := map[string]bool{}
	var names []string
	for _, model := range models {
		name := strings.TrimSpace(model)
		if name != "" && !unique[name] {
			unique[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	wanted := make(map[protocol.CapabilityID]bool, len(declared))
	for _, id := range declared {
		wanted[id] = true
	}
	if len(names) == 0 {
		return nil, wanted[protocol.CapabilityTextResponses]
	}
	var result []protocol.Capability
	for _, id := range textCapabilityOrder {
		if wanted[id] {
			result = append(result, protocol.Capability{ID: id, Runtime: protocol.RuntimeText, Status: protocol.CapabilityReady, Models: names, Paths: []string{textRuntimeCapabilityPaths[id]}})
		}
	}
	return result, wanted[protocol.CapabilityTextResponses]
}

func textRuntimeCapabilityNames() []string {
	names := make([]string, 0, len(textRuntimeCapabilityPaths))
	for id := range textRuntimeCapabilityPaths {
		names = append(names, strings.TrimPrefix(string(id), "text."))
	}
	sort.Strings(names)
	return names
}

// parseTextRuntimeCapabilities reads "chat, responses" into text capability ids. Unknown names are kept so Validate can name the typo.
func parseTextRuntimeCapabilities(raw string) []protocol.CapabilityID {
	var ids []protocol.CapabilityID
	seen := map[protocol.CapabilityID]bool{}
	for _, part := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		id := protocol.CapabilityID("text." + name)
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

func isLoopbackConsoleHost(host string) bool {
	trimmed := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

func parseBool(raw string) bool {
	value, err := strconv.ParseBool(strings.TrimSpace(raw))
	return err == nil && value
}

func defaultOllamaStoragePath() string {
	if configured := strings.TrimSpace(os.Getenv("EVERYAPI_OLLAMA_STORAGE_PATH")); configured != "" {
		return configured
	}
	if configured := strings.TrimSpace(os.Getenv("OLLAMA_MODELS")); configured != "" {
		return configured
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".everyapi", "edge")
}

// parseWorkloads splits the comma-separated declaration, trimming whitespace and lowercasing so ".env hand-edits" like "Chat, CODING" still parse. Unknown values survive parsing and fail Validate() — dropping them here would hide the typo from the supplier.
func parseWorkloads(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if w := strings.ToLower(strings.TrimSpace(part)); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// parseHostList splits a comma-separated Host allowlist. Ports are meaningless here — the console compares
// hostnames only — but an operator who pastes "studio.local:8421" should still get a working console, so the
// port is stripped rather than rejected.
func parseHostList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		host := strings.TrimSpace(part)
		if parsed, _, err := net.SplitHostPort(host); err == nil {
			host = parsed
		}
		if host = strings.ToLower(strings.Trim(host, "[]")); host != "" {
			out = append(out, host)
		}
	}
	return out
}

func parseInt64(s string) int64 {
	if s == "" {
		return 0
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseConcurrentRequests(raw string) int {
	if strings.TrimSpace(raw) == "" {
		return 4
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return -1
	}
	return value
}

func defaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// String renders a config for logging WITHOUT the registration token — printing that to logs is exactly the leak we hashed it for on the server side.
func (c Config) String() string {
	hadToken := "no"
	if c.RegistrationToken != "" {
		hadToken = "yes (length=" + strconv.Itoa(len(c.RegistrationToken)) + ")"
	}
	return fmt.Sprintf(
		"Config{LocalPreview=%t Gateway=%s NodeID=%d Ollama=%s OllamaStorage=%s Identity=%s ConsoleAddr=%s ConsoleToken=%t MaxConcurrentRequests=%d NodeName=%q Country=%s RegistrationToken=%s}",
		c.LocalPreview, c.GatewayURL, c.NodeID, c.OllamaURL, c.OllamaStoragePath, c.IdentityPath, c.ConsoleAddr, c.ConsoleToken != "", c.MaxConcurrentRequests, c.NodeName, c.CountryISO2, hadToken,
	)
}

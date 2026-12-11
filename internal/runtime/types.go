// Package runtime owns the wire boundary between Edge and local inference engines. Callers work with typed health, discovery, and routing contracts instead of constructing engine-specific URLs throughout the application.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type Kind string

const (
	KindText   Kind = "text"
	KindImage  Kind = "image"
	KindSpeech Kind = "speech"
	KindVideo  Kind = "video"
	KindRender Kind = "render"
	KindRerank Kind = "rerank"
)

var (
	ErrPathNotAllowed     = errors.New("runtime path is not allowed")
	ErrRuntimeUnavailable = errors.New("runtime is not configured")
)

// UnavailableError names which runtime was missing. Callers report the reason to the gateway, and with three runtimes a single untyped sentinel would tell an operator whose speech service is down that their image runtime is misconfigured.
type UnavailableError struct {
	Kind Kind
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("the local %s runtime is not configured", e.Kind)
}

func (e *UnavailableError) Unwrap() error { return ErrRuntimeUnavailable }

type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type UpstreamError struct {
	StatusCode int
	Retryable  bool
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("local runtime returned HTTP %d", e.StatusCode)
}

type RequestError struct {
	Op  string
	Err error
}

func (e *RequestError) Error() string { return e.Err.Error() }
func (e *RequestError) Unwrap() error { return e.Err }

type Target struct {
	kind    Kind
	baseURL string
	client  HTTPDoer
	// apiKey is sent as a bearer token on every request to this target. Only an OpenAI-compatible text runtime started with an API key uses it; it is per target so the key never reaches another local runtime.
	apiKey string
}

func newTarget(kind Kind, baseURL string, client HTTPDoer) *Target {
	if client == nil {
		client = http.DefaultClient
	}
	return &Target{kind: kind, baseURL: strings.TrimRight(baseURL, "/"), client: client}
}

func (t *Target) Kind() Kind { return t.kind }

func (t *Target) Do(ctx context.Context, method, path string, headers http.Header, body io.Reader) (*http.Response, error) {
	endpoint, err := joinURL(t.baseURL, path)
	if err != nil {
		return nil, fmt.Errorf("build local runtime endpoint: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, &RequestError{Op: "build", Err: err}
	}
	request.Header = headers.Clone()
	if request.Header == nil {
		request.Header = http.Header{}
	}
	if t.apiKey != "" {
		// Set, not Add: whatever Authorization the gateway forwarded belongs to the buyer's call to EveryAPI, never to the local runtime.
		request.Header.Set("Authorization", "Bearer "+t.apiKey)
	}
	response, err := t.client.Do(request)
	if err != nil {
		return nil, &RequestError{Op: "send", Err: err}
	}
	return response, nil
}

func joinURL(baseURL, path string) (string, error) {
	endpoint, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	if endpoint.Scheme == "" || endpoint.Host == "" {
		return "", errors.New("runtime URL must be absolute")
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/" + strings.TrimLeft(path, "/")
	endpoint.RawQuery = ""
	endpoint.Fragment = ""
	return endpoint.String(), nil
}

type Router struct {
	text          *Target
	image         *Target
	speech        *Target
	transcription *Target
	video         *Target
	render        *Target
	rerank        *Target
}

func NewRouter(textURL, imageURL, speechURL string, client HTTPDoer) *Router {
	return NewRouterWithTranscription(textURL, imageURL, speechURL, "", client)
}

func NewRouterWithTranscription(textURL, imageURL, speechURL, transcriptionURL string, client HTTPDoer) *Router {
	return NewRouterWithMedia(textURL, imageURL, speechURL, transcriptionURL, "", client)
}

func NewRouterWithMedia(textURL, imageURL, speechURL, transcriptionURL, videoURL string, client HTTPDoer) *Router {
	return NewRouterWithWorkflows(textURL, imageURL, speechURL, transcriptionURL, videoURL, "", client)
}

func NewRouterWithWorkflows(textURL, imageURL, speechURL, transcriptionURL, videoURL, renderURL string, client HTTPDoer) *Router {
	return NewRouterWithAdvanced(textURL, imageURL, speechURL, transcriptionURL, videoURL, renderURL, "", client)
}

func NewRouterWithAdvanced(textURL, imageURL, speechURL, transcriptionURL, videoURL, renderURL, rerankURL string, client HTTPDoer) *Router {
	if strings.TrimSpace(transcriptionURL) == "" {
		transcriptionURL = speechURL
	}
	return &Router{
		text:          newTarget(KindText, textURL, client),
		image:         newTarget(KindImage, imageURL, client),
		speech:        newTarget(KindSpeech, speechURL, client),
		transcription: newTarget(KindSpeech, transcriptionURL, client),
		video:         newTarget(KindVideo, videoURL, client),
		render:        newTarget(KindRender, renderURL, client),
		rerank:        newTarget(KindRerank, rerankURL, client),
	}
}

// SetTextAPIKey makes every request routed to the text runtime carry the key; see Target.apiKey.
func (r *Router) SetTextAPIKey(key string) {
	r.text.apiKey = strings.TrimSpace(key)
}

func (r *Router) Resolve(path string) (*Target, error) {
	switch path {
	case "/v1/chat/completions", "/v1/completions", "/v1/responses", "/v1/embeddings", "/v1/models":
		return configured(r.text)
	case "/v1/images/generations", "/v1/images/edits":
		return configured(r.image)
	case "/v1/audio/speech":
		return configured(r.speech)
	case "/v1/audio/transcriptions", "/v1/audio/translations":
		return configured(r.transcription)
	case "/v1/videos", "/v1/video/generations":
		return configured(r.video)
	case "/v1/render/jobs":
		return configured(r.render)
	case "/v1/rerank":
		return configured(r.rerank)
	default:
		if strings.HasPrefix(path, "/v1/videos/") {
			return configured(r.video)
		}
		if strings.HasPrefix(path, "/v1/render/jobs/") {
			return configured(r.render)
		}
		return nil, ErrPathNotAllowed
	}
}

func configured(target *Target) (*Target, error) {
	if target.baseURL == "" {
		return nil, &UnavailableError{Kind: target.kind}
	}
	return target, nil
}

func checkResponse(response *http.Response) error {
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return nil
	}
	return &UpstreamError{
		StatusCode: response.StatusCode,
		Retryable:  response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500,
	}
}

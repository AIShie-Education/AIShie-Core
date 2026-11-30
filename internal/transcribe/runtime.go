package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AIShie-Education/AIShie-Core/internal/auth"
)

const (
	probePath            = "/api/v1/services/core/transcribe/probe"
	transcribePath       = "/api/v1/services/core/transcribe"
	probeHTTPTimeout     = 35 * time.Second
	maxRuntimeRespBytes  = 8 << 20
	defaultRuntimeErrMsg = "the transcription call failed"
)

// RunnerModel matches AIShie-Agent-Runtime internal/runner.Model byte-for-byte.
type RunnerModel struct {
	Adapter         string            `json:"adapter"`
	Provider        string            `json:"provider"`
	ModelID         string            `json:"model_id"`
	BaseURL         *string           `json:"base_url"`
	APIKey          string            `json:"api_key"`
	Region          string            `json:"region"`
	Headers         map[string]string `json:"headers"`
	OpenRouter      any               `json:"openrouter"`
	MaxOutputTokens int               `json:"max_output_tokens"`
	Temperature     *float64          `json:"temperature"`
	TopP            *float64          `json:"top_p"`
	ReasoningEffort string            `json:"reasoning_effort"`
	Hosted          bool              `json:"hosted"`
}

// TranscribeRequest matches POST /runtime/api/v1/services/core/transcribe.
type TranscribeRequest struct {
	SystemPrompt string      `json:"system_prompt"`
	UserPrompt   string      `json:"user_prompt"`
	PDFBase64    string      `json:"pdf_base64"`
	Filename     string      `json:"filename,omitempty"`
	Model        RunnerModel `json:"model"`
	TimeoutMS    int64       `json:"timeout_ms,omitempty"`
}

// Usage matches AR's token accounting object.
type Usage struct {
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
	Reasoning  int64 `json:"reasoning"`
}

// TranscribeResult is returned by POST /runtime/api/v1/services/core/transcribe.
type TranscribeResult struct {
	Text         string `json:"text"`
	FinishReason string `json:"finish_reason"`
	Usage        Usage  `json:"usage"`
	CostPUSD     int64  `json:"cost_pusd"`
	Priced       bool   `json:"priced"`
	PriceVersion string `json:"price_version,omitempty"`
}

// ProbeResult is returned by POST /runtime/api/v1/services/core/transcribe/probe.
type ProbeResult struct {
	Result       string  `json:"result"`
	HTTPStatus   *int    `json:"http_status"`
	ProviderCode *string `json:"provider_code"`
	LatencyMS    int64   `json:"latency_ms"`
}

// RuntimeError describes a structured failure returned by AR without secrets.
type RuntimeError struct {
	Status    int
	Code      string
	Reason    string
	Kind      string
	Retryable bool
	Message   string
}

func (e *RuntimeError) Error() string {
	if e.Kind != "" && e.Message != "" {
		return fmt.Sprintf("runtime transcribe (%s): %s", e.Kind, e.Message)
	}
	if e.Message != "" {
		return e.Message
	}
	return defaultRuntimeErrMsg
}

// RuntimeClient calls AR's core service transcription endpoints with short-lived
// Ed25519 service assertions.
type RuntimeClient struct {
	baseURL  string
	audience string
	asserter *auth.Asserter
	http     *http.Client
}

// NewRuntimeClient creates a RuntimeClient targeting baseURL (for example
// http://runtime:9091/runtime) and signing assertions for audience (which equals
// the runtime's configured API audience).
func NewRuntimeClient(baseURL, audience string, asserter *auth.Asserter) (*RuntimeClient, error) {
	cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if cleanBase == "" {
		return nil, errors.New("transcribe: runtime URL is empty")
	}
	cleanAud := strings.TrimRight(strings.TrimSpace(audience), "/")
	if cleanAud == "" {
		cleanAud = cleanBase
	}
	if asserter == nil {
		return nil, errors.New("transcribe: service assertion signer is nil")
	}
	return &RuntimeClient{
		baseURL:  cleanBase,
		audience: cleanAud,
		asserter: asserter,
		http:     &http.Client{},
	}, nil
}

// Probe tests provider connectivity and model availability via AR.
func (c *RuntimeClient) Probe(ctx context.Context, model RunnerModel) (ProbeResult, error) {
	pctx, cancel := context.WithTimeout(ctx, probeHTTPTimeout)
	defer cancel()
	var out ProbeResult
	if err := c.postJSON(pctx, probePath, struct {
		Model RunnerModel `json:"model"`
	}{Model: model}, &out); err != nil {
		return ProbeResult{}, err
	}
	return out, nil
}

// Transcribe transcribes one PDF slice via AR.
func (c *RuntimeClient) Transcribe(ctx context.Context, req TranscribeRequest) (*TranscribeResult, error) {
	var out TranscribeResult
	if err := c.postJSON(ctx, transcribePath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type runtimeErrorBody struct {
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details *struct {
			Reason    string `json:"reason"`
			Kind      string `json:"kind"`
			Retryable bool   `json:"retryable"`
		} `json:"details"`
	} `json:"error"`
}

func (c *RuntimeClient) postJSON(ctx context.Context, path string, reqBody any, out any) error {
	assertion, err := c.asserter.AssertService(c.audience)
	if err != nil {
		return &RuntimeError{Kind: "auth", Message: "failed to sign service assertion"}
	}
	rawReq, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("transcribe: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(rawReq))
	if err != nil {
		return fmt.Errorf("transcribe: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+assertion.Token)

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &RuntimeError{Kind: "network", Retryable: true, Message: "could not reach agent runtime"}
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxRuntimeRespBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &RuntimeError{Status: resp.StatusCode, Kind: "network", Retryable: true, Message: "could not read agent runtime response"}
	}
	if len(rawResp) > maxRuntimeRespBytes {
		return &RuntimeError{Status: resp.StatusCode, Kind: "bad_response", Message: "agent runtime response exceeded size limit"}
	}
	if resp.StatusCode != http.StatusOK {
		return parseRuntimeError(resp.StatusCode, rawResp)
	}
	if err := json.Unmarshal(rawResp, out); err != nil {
		return &RuntimeError{Status: resp.StatusCode, Kind: "bad_response", Message: "invalid agent runtime response JSON"}
	}
	return nil
}

func parseRuntimeError(status int, raw []byte) error {
	re := &RuntimeError{
		Status:    status,
		Kind:      "server",
		Retryable: status >= 500 || status == http.StatusTooManyRequests,
		Message:   defaultRuntimeErrMsg,
	}
	var body runtimeErrorBody
	if json.Unmarshal(raw, &body) != nil || body.Error == nil {
		return re
	}
	re.Code = body.Error.Code
	if body.Error.Message != "" {
		re.Message = ClipRunes(body.Error.Message, 300)
	}
	if body.Error.Details != nil {
		re.Reason = body.Error.Details.Reason
		if body.Error.Details.Kind != "" {
			re.Kind = body.Error.Details.Kind
		}
		re.Retryable = body.Error.Details.Retryable
	}
	return re
}

// The upstream side of the Files and Batches APIs: a plain authenticated
// pass-through to an OpenAI-compatible provider. The FitGuard logic
// (ownership, budget, settlement) is in batch.go.

package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
)

// BatchProvider is implemented by providers that serve the OpenAI Files
// and Batches APIs. It is not part of Provider because most providers have
// no equivalent, and Anthropic's Message Batches would need translating.
type BatchProvider interface {
	// Forward sends one request to path under the base URL, e.g.
	// "/batches/batch_1", and returns the raw reply. The reply is cut at
	// maxUpstreamResponseBytes without an error.
	Forward(ctx context.Context, method, path, contentType string, body []byte) (status int, respContentType string, respBody []byte, err error)
}

// supportsBatch is true for OpenAI and Groq. Together's batch API differs.
func (p *OpenAICompatProvider) supportsBatch() bool { return p.Kind != "together" }

// Forward implements BatchProvider with the provider's own API key.
func (p *OpenAICompatProvider) Forward(ctx context.Context, method, path, contentType string, body []byte) (int, string, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.BaseURL+path, rd)
	if err != nil {
		return 0, "", nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Authorization", "Bearer "+p.APIKey)
	resp, err := p.Client.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	out, err := readUpstreamBody(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), out, err
}

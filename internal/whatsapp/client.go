package whatsapp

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
)

// defaultBaseURL is the Graph API endpoint. Overridable in Client for tests.
//
// v27.0 is the version shown in Meta's current send-message documentation
// (checked 2026-12-10). The version is configurable so a future upgrade does
// not require a code change.
const defaultBaseURL = "https://graph.facebook.com/v27.0"

// maxMediaBytes caps a downloaded audio file. WhatsApp voice notes are tiny,
// so anything larger means something is wrong or hostile.
const maxMediaBytes = 25 << 20 // 25 MiB

// ErrMediaTooLarge means the downloaded media exceeded maxMediaBytes. The
// reader reads one byte past the limit so truncation is detectable instead of
// silently handing a partial voice note to the transcriber.
var ErrMediaTooLarge = errors.New("whatsapp: media exceeds size limit")

// Client talks to the WhatsApp Cloud API.
//
// There is no official Go SDK for this API. It is a small JSON-over-HTTP
// surface, so a hand-written client is less code than the SDK would pull in,
// and it keeps Meta specifics inside this package.
type Client struct {
	baseURL       string
	phoneNumberID string
	accessToken   string
	http          *http.Client
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithBaseURL overrides the API endpoint. Used by tests to point at an
// httptest server.
func WithBaseURL(u string) ClientOption {
	return func(c *Client) { c.baseURL = u }
}

// WithHTTPClient overrides the underlying HTTP client.
func WithHTTPClient(h *http.Client) ClientOption {
	return func(c *Client) { c.http = h }
}

// WithGraphVersion points the client at a specific Graph API version.
func WithGraphVersion(version string) ClientOption {
	return func(c *Client) {
		if version == "" {
			return
		}
		c.baseURL = "https://graph.facebook.com/" + strings.TrimPrefix(version, "/")
	}
}

// NewClient returns a Client for the given business phone number.
func NewClient(phoneNumberID, accessToken string, opts ...ClientOption) *Client {
	c := &Client{
		baseURL:       defaultBaseURL,
		phoneNumberID: phoneNumberID,
		accessToken:   accessToken,
		http:          &http.Client{Timeout: 30 * time.Second},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// APIError is a structured error returned by the Graph API.
type APIError struct {
	StatusCode int
	Code       int
	Type       string
	Message    string
	Subcode    int
	UserTitle  string
	Details    string
}

// IsWindowClosed reports whether Meta rejected a free-form message because the
// 24-hour customer service window is closed.
//
// Meta documents error code 131047 for exactly this condition and recommends
// sending a template message instead. Checking the code, not the HTTP status or
// message text, follows Meta's own error-handling guidance.
func IsWindowClosed(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == 131047
}

func (e *APIError) Error() string {
	parts := []string{fmt.Sprintf("whatsapp api: status %d", e.StatusCode)}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if e.Code != 0 {
		parts = append(parts, fmt.Sprintf("(code %d", e.Code))
		if e.Subcode != 0 {
			parts = append(parts, fmt.Sprintf(", subcode %d", e.Subcode))
		}
		parts = append(parts, ")")
	}
	return strings.Join(parts, " ")
}

// sendRequest is the shared request path for the Graph API.
func (c *Client) sendRequest(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("whatsapp: marshal request: %w", err)
		}
		reader = bytes.NewReader(buf)
	}

	endpoint := fmt.Sprintf("%s/%s",
		strings.TrimRight(c.baseURL, "/"),
		strings.TrimLeft(path, "/"),
	)

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("whatsapp: build request: %w", err)
	}
	// Meta's reference requires the bearer token in the Authorization header.
	// A query parameter would end up in access logs and proxy traces.
	req.Header.Set("Authorization", "Bearer "+c.accessToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("whatsapp: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Cap the response so a misbehaving endpoint cannot exhaust memory.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("whatsapp: read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, raw)
	}

	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("whatsapp: decode response: %w", err)
	}
	return nil
}

func parseAPIError(statusCode int, raw []byte) error {
	apiErr := &APIError{StatusCode: statusCode}

	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    int    `json:"code"`
			Subcode int    `json:"error_subcode"`
			Data    struct {
				Details string `json:"details"`
			} `json:"error_data"`
		} `json:"error"`
	}

	if err := json.Unmarshal(raw, &envelope); err == nil && envelope.Error.Message != "" {
		apiErr.Message = envelope.Error.Message
		apiErr.Type = envelope.Error.Type
		apiErr.Code = envelope.Error.Code
		apiErr.Subcode = envelope.Error.Subcode
		apiErr.UserTitle = envelope.Error.Data.Details
		apiErr.Details = envelope.Error.Data.Details
	} else {
		apiErr.Message = strings.TrimSpace(string(raw))
	}

	return apiErr
}

// textMessageRequest is the body for sending a text reply.
type textMessageRequest struct {
	MessagingProduct string `json:"messaging_product"`
	RecipientType    string `json:"recipient_type"`
	To               string `json:"to"`
	Type             string `json:"type"`
	Text             struct {
		Body string `json:"body"`
	} `json:"text"`
}

// templateRequest is the body for sending an approved template.
type templateRequest struct {
	MessagingProduct string `json:"messaging_product"`
	RecipientType    string `json:"recipient_type"`
	To               string `json:"to"`
	Type             string `json:"type"`
	Template         struct {
		Name     string `json:"name"`
		Language struct {
			Code string `json:"code"`
		} `json:"language"`
		Components []templateComponent `json:"components,omitempty"`
	} `json:"template"`
}

type templateComponent struct {
	Type       string              `json:"type"`
	Parameters []templateParameter `json:"parameters"`
}

type templateParameter struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// messageResponse is the only success shape the send endpoint returns.
type messageResponse struct {
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
}

// SendTextMessage replies to a parent with plain text.
//
// to is the parent's WhatsApp ID in international form with a country code.
// A free-form message is only delivered while the 24-hour customer service
// window is open; the caller must use SendTemplateMessage when Meta reports
// error 131047.
func (c *Client) SendTextMessage(ctx context.Context, to, body string) error {
	if strings.TrimSpace(to) == "" {
		return errors.New("whatsapp: recipient is required")
	}
	if strings.TrimSpace(body) == "" {
		return errors.New("whatsapp: message body is required")
	}

	req := textMessageRequest{
		MessagingProduct: "whatsapp",
		RecipientType:    "individual",
		To:               to,
		Type:             "text",
	}
	req.Text.Body = body

	path := fmt.Sprintf("%s/messages", c.phoneNumberID)
	var resp messageResponse
	if err := c.sendRequest(ctx, http.MethodPost, path, req, &resp); err != nil {
		// The recipient is deliberately omitted from the error: callers log
		// errors and a phone number must never reach the logs.
		return fmt.Errorf("whatsapp: send text: %w", err)
	}
	if len(resp.Messages) == 0 || resp.Messages[0].ID == "" {
		return errors.New("whatsapp: send text: response contained no message id")
	}
	return nil
}

// SendTemplateMessage sends an approved template outside the customer service
// window. bodyParams fill the template's positional body parameters.
func (c *Client) SendTemplateMessage(ctx context.Context, to, name, language string, bodyParams []string) error {
	if strings.TrimSpace(to) == "" {
		return errors.New("whatsapp: recipient is required")
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("whatsapp: template name is required")
	}
	if strings.TrimSpace(language) == "" {
		return errors.New("whatsapp: template language is required")
	}

	req := templateRequest{
		MessagingProduct: "whatsapp",
		RecipientType:    "individual",
		To:               to,
		Type:             "template",
	}
	req.Template.Name = name
	req.Template.Language.Code = language
	if len(bodyParams) > 0 {
		params := make([]templateParameter, 0, len(bodyParams))
		for _, p := range bodyParams {
			params = append(params, templateParameter{Type: "text", Text: p})
		}
		req.Template.Components = []templateComponent{{Type: "body", Parameters: params}}
	}

	path := fmt.Sprintf("%s/messages", c.phoneNumberID)
	var resp messageResponse
	if err := c.sendRequest(ctx, http.MethodPost, path, req, &resp); err != nil {
		return fmt.Errorf("whatsapp: send template: %w", err)
	}
	if len(resp.Messages) == 0 || resp.Messages[0].ID == "" {
		return errors.New("whatsapp: send template: response contained no message id")
	}
	return nil
}

// mediaInfo is the response from GET /{media-id}.
type mediaInfo struct {
	ID       string `json:"id"`
	MimeType string `json:"mime_type"`
	SHA256   string `json:"sha256"`
	FileSize int64  `json:"file_size"`
	URL      string `json:"url"`
}

// GetMediaURL resolves a Meta media ID into a temporary download URL.
//
// The URL is short lived and requires the access token to fetch, so it cannot
// be stored or sent to a worker as-is. Phase 3 uses this inside the worker.
func (c *Client) GetMediaURL(ctx context.Context, mediaID string) (string, error) {
	if strings.TrimSpace(mediaID) == "" {
		return "", errors.New("whatsapp: media id is required")
	}

	var info mediaInfo
	if err := c.sendRequest(ctx, http.MethodGet, mediaID, nil, &info); err != nil {
		return "", fmt.Errorf("get media %s: %w", mediaID, err)
	}

	if info.URL == "" {
		return "", fmt.Errorf("whatsapp: media %s returned no url: %w", mediaID, ErrNoMediaURL)
	}
	return info.URL, nil
}

// ErrNoMediaURL means Meta resolved a media ID but gave no download URL.
var ErrNoMediaURL = errors.New("no media url returned")

// DownloadMedia fetches audio bytes from a URL obtained from GetMediaURL.
//
// Two protections matter here. The size is capped so a hostile or broken
// response cannot exhaust memory, and context cancellation propagates so a
// cancelled job stops reading immediately.
func (c *Client) DownloadMedia(ctx context.Context, mediaURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, fmt.Errorf("whatsapp: build media request: %w", err)
	}
	// The Media Download API requires the access token even though the URL is
	// already short-lived. Meta's media reference says the request fails when
	// the token is omitted (checked 2026-12-13).
	req.Header.Set("Authorization", "Bearer "+c.accessToken)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("whatsapp: download media: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{StatusCode: resp.StatusCode, Message: resp.Status}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMediaBytes+1))
	if err != nil {
		return nil, fmt.Errorf("whatsapp: read media: %w", err)
	}
	if len(data) > maxMediaBytes {
		return nil, fmt.Errorf("%w: limit %d bytes", ErrMediaTooLarge, maxMediaBytes)
	}
	return data, nil
}

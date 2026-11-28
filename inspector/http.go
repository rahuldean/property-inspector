package inspector

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// chatRequest is the OpenAI-compatible request body that LiteLLM expects.
type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type chatMessage struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"` // string or []contentPart
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

// chatResponse is the subset of the OpenAI response we care about.
type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

const maxResponseBytes = 4 << 20 // 4 MiB cap on upstream JSON response

// encodeImageToDataURI reads an image file and returns a base64 data URI.
func encodeImageToDataURI(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading image %s: %w", path, err)
	}
	return encodeBytesToDataURI(data, path), nil
}

// encodeBytesToDataURI encodes raw image bytes into a base64 data URI,
// detecting the MIME type from magic bytes with filename extension fallback.
func encodeBytesToDataURI(data []byte, filename string) string {
	mime := detectImageMIME(data, filename)
	prefix := "data:" + mime + ";base64,"
	encLen := base64.StdEncoding.EncodedLen(len(data))
	buf := make([]byte, len(prefix)+encLen)
	copy(buf, prefix)
	base64.StdEncoding.Encode(buf[len(prefix):], data)
	return string(buf)
}

func detectImageMIME(data []byte, filename string) string {
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if strings.HasPrefix(detected, "image/") {
			return detected
		}
	}
	lower := strings.ToLower(filename)
	switch {
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	default:
		return "image/jpeg"
	}
}

// sendChat sends a request to the LiteLLM proxy and returns the raw
// text content from the model's response. Retries on 5xx/429 with
// exponential backoff.
// TODO: Support streaming
func (c *Client) sendChat(ctx context.Context, systemPrompt string, parts []contentPart) (string, error) {
	messages := []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: parts},
	}

	body := chatRequest{
		Model:          c.model,
		Messages:       messages,
		ResponseFormat: &responseFormat{Type: "json_object"},
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("marshaling request: %w", err)
	}

	var lastErr error
	var nextDelay time.Duration
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(nextDelay):
			}
		}

		req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/v1/chat/completions", bytes.NewReader(payload))
		if err != nil {
			return "", fmt.Errorf("creating request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if c.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
		if c.cfAccessClientID != "" {
			req.Header.Set("CF-Access-Client-Id", c.cfAccessClientID)
		}
		if c.cfAccessClientSecret != "" {
			req.Header.Set("CF-Access-Client-Secret", c.cfAccessClientSecret)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("request failed: %w", err)
			nextDelay = retryDelay(attempt+1, "")
			continue
		}

		respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("reading response: %w", err)
			nextDelay = retryDelay(attempt+1, "")
			continue
		}

		// Retry on rate limit or server errors
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			lastErr = &LiteLLMError{
				StatusCode: resp.StatusCode,
				Model:      c.model,
				Message:    string(respBody),
			}
			nextDelay = retryDelay(attempt+1, resp.Header.Get("Retry-After"))
			continue
		}

		if resp.StatusCode != 200 {
			return "", &LiteLLMError{
				StatusCode: resp.StatusCode,
				Model:      c.model,
				Message:    string(respBody),
			}
		}

		var chatResp chatResponse
		if err := json.Unmarshal(respBody, &chatResp); err != nil {
			return "", fmt.Errorf("parsing response JSON: %w", err)
		}

		if chatResp.Error != nil {
			return "", &LiteLLMError{
				StatusCode: resp.StatusCode,
				Model:      c.model,
				Message:    chatResp.Error.Message,
			}
		}

		if len(chatResp.Choices) == 0 {
			return "", fmt.Errorf("empty response from model %s", c.model)
		}

		return stripCodeFences(chatResp.Choices[0].Message.Content), nil
	}

	return "", fmt.Errorf("all %d retries exhausted: %w", c.maxRetries, lastErr)
}

// retryDelay computes a jittered exponential backoff, honoring Retry-After (seconds) when present.
func retryDelay(attempt int, retryAfter string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > 30*time.Second {
			d = 30 * time.Second
		}
		return d
	}
	base := 500 * time.Millisecond
	capDelay := 10 * time.Second
	maxDelay := base << min(attempt-1, 5)
	if maxDelay > capDelay {
		maxDelay = capDelay
	}
	return time.Duration(rand.Int64N(int64(maxDelay) + 1))
}

// stripCodeFences removes markdown code fences that models sometimes
// wrap around JSON despite being told not to.
func stripCodeFences(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		// Remove opening fence (```json or just ```)
		if idx := strings.Index(s, "\n"); idx != -1 {
			s = s[idx+1:]
		}
		// Remove closing fence
		if idx := strings.LastIndex(s, "```"); idx != -1 {
			s = s[:idx]
		}
		s = strings.TrimSpace(s)
	}
	return s
}

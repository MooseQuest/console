// Package ntfy delivers Console events to an ntfy (https://ntfy.sh) topic,
// either on the public service or a self-hosted server. Each event becomes one
// JSON publish: the event title, the message body, a priority mapped from the
// event severity, and emoji tags that identify the event type.
//
// An access token is optional; when set it is sent as a Bearer credential. The
// token is held only in memory and is never included in an error or log line.
package ntfy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/moosequest/console/internal/core"
)

// ntfy priorities (https://docs.ntfy.sh/publish/#message-priority).
const (
	priorityLow     = 2
	priorityDefault = 3
	priorityHigh    = 4
	priorityMax     = 5
)

// Notifier publishes events to an ntfy topic.
type Notifier struct {
	// Server is the base URL of the ntfy server, e.g. https://ntfy.example.com.
	Server string
	// Topic is the topic to publish to.
	Topic string
	// Token is an optional access token, sent as "Authorization: Bearer".
	Token string
	// HTTP issues the POST. If nil, a client with a sane timeout is used.
	HTTP *http.Client
}

// Option configures a Notifier.
type Option func(*Notifier)

// WithHTTPClient sets the HTTP client.
func WithHTTPClient(c *http.Client) Option { return func(n *Notifier) { n.HTTP = c } }

// WithToken sets the access token.
func WithToken(token string) Option { return func(n *Notifier) { n.Token = token } }

// New builds an ntfy notifier for the given server base URL and topic.
func New(server, topic string, opts ...Option) *Notifier {
	n := &Notifier{Server: strings.TrimRight(server, "/"), Topic: topic}
	for _, o := range opts {
		o(n)
	}
	return n
}

// ReadTokenFile reads an access token from path, trimming surrounding
// whitespace. The error never contains the file contents.
func ReadTokenFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("ntfy: read token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("ntfy: token file %s is empty", path)
	}
	return tok, nil
}

// Name identifies the sink.
func (n *Notifier) Name() string { return "ntfy" }

// priorityFor maps an event type to an ntfy priority (1-5).
func priorityFor(et core.EventType) int {
	switch et {
	case core.EventComponentDown:
		return priorityMax
	case core.EventComponentDegraded:
		return priorityHigh
	case core.EventComponentRecovered:
		return priorityDefault
	default:
		return priorityLow
	}
}

// tagsFor returns the ntfy tags (emoji short codes) for an event type, plus the
// component or flag name when present.
func tagsFor(ev core.Event) []string {
	var tags []string
	switch ev.Type {
	case core.EventComponentDown:
		tags = append(tags, "rotating_light")
	case core.EventComponentDegraded:
		tags = append(tags, "warning")
	case core.EventComponentRecovered:
		tags = append(tags, "white_check_mark")
	default:
		tags = append(tags, "triangular_flag_on_post")
	}
	tags = append(tags, string(ev.Type))
	return tags
}

// Notify publishes ev to the configured topic.
func (n *Notifier) Notify(ctx context.Context, ev core.Event) error {
	if n.Server == "" || n.Topic == "" {
		return fmt.Errorf("ntfy: server and topic are required")
	}
	msg := ev.Message
	if msg == "" {
		msg = ev.Title
	}
	body, err := json.Marshal(map[string]any{
		"topic":    n.Topic,
		"title":    ev.Title,
		"message":  msg,
		"priority": priorityFor(ev.Type),
		"tags":     tagsFor(ev),
	})
	if err != nil {
		return fmt.Errorf("ntfy: marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Server, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("ntfy: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if n.Token != "" {
		req.Header.Set("Authorization", "Bearer "+n.Token)
	}

	client := n.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ntfy: publish failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("ntfy: status %d: %s", resp.StatusCode, bytes.TrimSpace(snippet))
	}
	return nil
}

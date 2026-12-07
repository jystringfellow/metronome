package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const maxResponse = 1 << 20

type Client struct {
	base, token string
	http        http.Client
	now         func() time.Time
	mu          sync.Mutex
	retryUntil  map[string]time.Time
	buttons     atomic.Bool
	modalMu     sync.Mutex
	modals      map[string]answerModal
}

func New(token string) *Client {
	return NewWithTransport(token, nil)
}

func NewWithTransport(token string, transport http.RoundTripper) *Client {
	return &Client{base: "https://slack.com/api", token: token, now: time.Now, retryUntil: make(map[string]time.Time), http: http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

type envelope struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

type rateLimitError struct {
	method string
	until  time.Time
	delay  string
}

func (e rateLimitError) Error() string {
	return fmt.Sprintf("Slack %s: rate limited%s", e.method, e.delay)
}

func (c *Client) call(ctx context.Context, method string, query url.Values, body any, result any) (envelope, error) {
	c.mu.Lock()
	until := c.retryUntil[method]
	c.mu.Unlock()
	if c.now().Before(until) {
		return envelope{}, rateLimitError{method: method, until: until}
	}
	endpoint := c.base + "/" + method
	verb := http.MethodPost
	var requestBody io.Reader
	if query != nil {
		verb = http.MethodGet
		endpoint += "?" + query.Encode()
	} else if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return envelope{}, fmt.Errorf("Slack %s: cannot encode request", method)
		}
		requestBody = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, verb, endpoint, requestBody)
	if err != nil {
		return envelope{}, fmt.Errorf("Slack %s: cannot build request", method)
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return envelope{}, fmt.Errorf("Slack %s: request failed", method)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		var delay string
		if seconds, err := strconv.ParseUint(response.Header.Get("Retry-After"), 10, 32); err == nil {
			until = c.now().Add(time.Duration(seconds) * time.Second)
			delay = fmt.Sprintf(" (retry after %d seconds)", seconds)
		} else if deadline, err := http.ParseTime(response.Header.Get("Retry-After")); err == nil {
			until = deadline
		}
		c.mu.Lock()
		if until.After(c.retryUntil[method]) {
			c.retryUntil[method] = until
		}
		c.mu.Unlock()
		return envelope{}, rateLimitError{method: method, until: until, delay: delay}
	}
	if response.StatusCode != http.StatusOK {
		return envelope{}, fmt.Errorf("Slack %s: HTTP %d", method, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	var status envelope
	if err != nil || len(data) > maxResponse || json.Unmarshal(data, &status) != nil {
		return envelope{}, fmt.Errorf("Slack %s: invalid response", method)
	}
	if !status.OK {
		if method == "users.lookupByEmail" && status.Error == "users_not_found" {
			return status, nil
		}
		return envelope{}, fmt.Errorf("Slack %s: API rejected the request", method)
	}
	if json.Unmarshal(data, result) != nil {
		return envelope{}, fmt.Errorf("Slack %s: invalid response", method)
	}
	return status, nil
}

func (c *Client) workspace(ctx context.Context) (string, error) {
	var result struct {
		TeamID string `json:"team_id"`
	}
	if _, err := c.call(ctx, "auth.test", nil, nil, &result); err != nil {
		return "", err
	}
	if result.TeamID == "" {
		return "", fmt.Errorf("Slack auth.test: workspace team_id missing")
	}
	if !validSlackID(result.TeamID) {
		return "", fmt.Errorf("Slack auth.test: invalid workspace team_id")
	}
	return result.TeamID, nil
}

func (c *Client) lookup(ctx context.Context, email string) (*user, error) {
	var result struct {
		User *user `json:"user"`
	}
	if _, err := c.call(ctx, "users.lookupByEmail", url.Values{"email": {email}}, nil, &result); err != nil {
		return nil, err
	}
	return result.User, nil
}

func (c *Client) userInfo(ctx context.Context, id string) (*user, error) {
	var result struct {
		User *user `json:"user"`
	}
	if _, err := c.call(ctx, "users.info", url.Values{"user": {id}}, nil, &result); err != nil {
		return nil, err
	}
	return result.User, nil
}

func (c *Client) openDM(ctx context.Context, recipient string) (string, error) {
	var dm struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if _, err := c.call(ctx, "conversations.open", nil, map[string]string{"users": recipient}, &dm); err != nil {
		return "", err
	}
	if !validSlackID(dm.Channel.ID) {
		return "", fmt.Errorf("Slack conversations.open: invalid or missing DM channel")
	}
	return dm.Channel.ID, nil
}

type dmButtons struct {
	value       string
	askApproval bool
	askAnswer   bool
}

func (c *Client) writeDM(ctx context.Context, channel, ts, text string, buttons dmButtons) (string, error) {
	method := "chat.postMessage"
	body := map[string]any{"channel": channel, "text": text, "unfurl_links": false, "unfurl_media": false}
	if ts != "" {
		method = "chat.update"
		body["ts"] = ts
		body["blocks"] = []any{}
	} else if buttons.value != "" {
		button := func(id, label string) map[string]any {
			return map[string]any{"type": "button", "action_id": id, "value": buttons.value,
				"text": map[string]string{"type": "plain_text", "text": label}}
		}
		elements := []any{button(confirmButton, "Confirm"), button(declineButton, "Decline")}
		if buttons.askApproval {
			elements = []any{button(askApproveButton, "Approve")}
		}
		if buttons.askAnswer {
			elements = []any{button(askAnswerButton, "Answer")}
		}
		body["blocks"] = []any{
			map[string]any{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": text}},
			map[string]any{"type": "actions", "elements": elements},
		}
	}
	var message struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	if _, err := c.call(ctx, method, nil, body, &message); err != nil {
		return "", err
	}
	if message.Channel != channel || message.TS == "" || (ts != "" && message.TS != ts) {
		return "", fmt.Errorf("Slack %s: invalid DM receipt", method)
	}
	return message.TS, nil
}

func (c *Client) testDM(ctx context.Context, recipient string) error {
	channel, err := c.openDM(ctx, recipient)
	if err != nil {
		return err
	}
	ts, err := c.writeDM(ctx, channel, "", "Metronome Slack test message.", dmButtons{})
	if err != nil {
		return err
	}
	_, err = c.writeDM(ctx, channel, ts, "Metronome Slack test message (updated).", dmButtons{})
	return err
}

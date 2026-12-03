package notion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const Version = "2025-09-03"

type Client struct {
	BaseURL  string
	HTTP     *http.Client
	Token    string
	Wait     func(context.Context, time.Duration) error
	pageSize int
}

func (c Client) size() int {
	if c.pageSize > 0 {
		return c.pageSize
	}
	return 100
}

var notionID = regexp.MustCompile(`(?i)^(?:[0-9a-f]{32}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)

func ID(value string) (string, bool) {
	if !notionID.MatchString(value) {
		return "", false
	}
	compact := strings.ReplaceAll(strings.ToLower(value), "-", "")
	return compact[:8] + "-" + compact[8:12] + "-" + compact[12:16] + "-" + compact[16:20] + "-" + compact[20:], true
}

func RefID(value string) (string, bool) {
	return ID(strings.TrimPrefix(strings.ToLower(value), "notion:"))
}

type StatusError struct {
	Code                     int
	Method, Path, NotionCode string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("Notion %s %s returned HTTP %d", e.Method, e.Path, e.Code)
}

func wait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c Client) request(ctx context.Context, method, path string, query url.Values, body, result any) error {
	if c.Token == "" {
		return errors.New("empty Notion token")
	}
	base := c.BaseURL
	if base == "" {
		base = "https://api.notion.com/v1/"
	}
	endpoint := strings.TrimRight(base, "/") + "/" + path
	if len(query) != 0 {
		endpoint += "?" + query.Encode()
	}
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return errors.New("cannot encode Notion request")
		}
	}
	httpClient := *http.DefaultClient
	if c.HTTP != nil {
		httpClient = *c.HTTP
	}
	httpClient.Jar = nil
	if httpClient.Timeout <= 0 || httpClient.Timeout > 30*time.Second {
		httpClient.Timeout = 30 * time.Second
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	waitFor := c.Wait
	if waitFor == nil {
		waitFor = wait
	}
	const maxBody = 16 << 20
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
		if err != nil {
			return errors.New("cannot construct Notion request")
		}
		req.Header.Set("Notion-Version", Version)
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return errors.New("Notion request failed (transport or timeout)")
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < 3 {
			resp.Body.Close()
			seconds, err := strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 64)
			if err != nil || seconds < 0 {
				seconds = 1
			}
			if err := waitFor(ctx, time.Duration(min(seconds, 60))*time.Second); err != nil {
				return errors.New("Notion retry interrupted")
			}
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		resp.Body.Close()
		mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			var problem struct{ Code string }
			if readErr == nil && len(data) <= maxBody && mediaType == "application/json" {
				_ = json.Unmarshal(data, &problem)
			}
			return &StatusError{Code: resp.StatusCode, Method: method, Path: strings.ReplaceAll(path, c.Token, "[redacted]"), NotionCode: strings.ReplaceAll(problem.Code, c.Token, "[redacted]")}
		}
		if readErr != nil || len(data) > maxBody || mediaType != "application/json" || json.Unmarshal(data, result) != nil {
			return errors.New("invalid Notion JSON response")
		}
		return nil
	}
}

type option struct{ ID, Name string }

type property struct {
	ID, Type       string
	Status, Select struct{ Options []option }
	Relation       struct {
		DataSource string `json:"data_source_id"`
	}
}

func (p property) options() []option {
	if p.Type == "select" {
		return p.Select.Options
	}
	return p.Status.Options
}

type schema struct {
	Object     string
	Properties map[string]property
}

func (s schema) property(name string, types ...string) (property, error) {
	prop := s.Properties[name]
	for _, kind := range types {
		if prop.Type == kind && prop.ID != "" {
			return prop, nil
		}
	}
	return property{}, fmt.Errorf("Notion property %q is missing or is not %s", name, strings.Join(types, " or "))
}

func (c Client) source(ctx context.Context, database string) (string, schema, error) {
	id, ok := ID(database)
	var source schema
	if !ok {
		return "", source, errors.New("invalid Notion database id")
	}
	err := c.request(ctx, http.MethodGet, "data_sources/"+id, nil, nil, &source)
	var status *StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound && (status.NotionCode == "" || status.NotionCode == "object_not_found") {
		var db struct {
			Sources []struct{ ID string } `json:"data_sources"`
		}
		if err := c.request(ctx, http.MethodGet, "databases/"+id, nil, nil, &db); err != nil {
			return "", source, err
		}
		if len(db.Sources) != 1 {
			return "", source, fmt.Errorf("Notion database has %d data sources; expected exactly one", len(db.Sources))
		}
		id, ok = ID(db.Sources[0].ID)
		if !ok {
			return "", source, errors.New("invalid Notion data source id")
		}
		err = c.request(ctx, http.MethodGet, "data_sources/"+id, nil, nil, &source)
	}
	if err == nil && (source.Object != "data_source" || source.Properties == nil) {
		err = errors.New("expected a full Notion data source schema")
	}
	return id, source, err
}

type pagination struct {
	HasMore       *bool           `json:"has_more"`
	Next          string          `json:"next_cursor"`
	RequestStatus json.RawMessage `json:"request_status"`
}

func (p pagination) advance(seen map[string]bool) (string, error) {
	if len(p.RequestStatus) != 0 {
		var marker struct{ Type string }
		if json.Unmarshal(p.RequestStatus, &marker) != nil || marker.Type != "complete" {
			return "", errors.New("incomplete Notion request_status")
		}
	}
	if p.HasMore == nil {
		return "", errors.New("Notion list is missing has_more")
	}
	if !*p.HasMore {
		return "", nil
	}
	if p.Next == "" || seen[p.Next] {
		return "", errors.New("missing or repeated Notion next_cursor")
	}
	seen[p.Next] = true
	return p.Next, nil
}

func propertyID(id string) string {
	if decoded, err := url.PathUnescape(id); err == nil {
		return decoded
	}
	return id
}

type propertyItem struct {
	Object, Type            string
	Title, People, Relation json.RawMessage
	RichText                json.RawMessage `json:"rich_text"`
}

func (c Client) readProperty(ctx context.Context, page string, prop property) ([]json.RawMessage, error) {
	seen := map[string]bool{}
	var values []json.RawMessage
	query := url.Values{"page_size": {strconv.Itoa(c.size())}}
	segment := url.PathEscape(propertyID(prop.ID))
	if segment == ".." || segment == "." {
		return nil, errors.New("invalid Notion property id")
	}
	for {
		var response struct {
			pagination
			Object  string
			Results []propertyItem
		}
		if err := c.request(ctx, http.MethodGet, "pages/"+page+"/properties/"+segment, query, nil, &response); err != nil {
			return nil, err
		}
		if response.Object != "list" || response.Results == nil {
			return nil, errors.New("expected a Notion property item list")
		}
		cursor, err := response.advance(seen)
		if err != nil {
			return nil, err
		}
		for _, item := range response.Results {
			if item.Object != "property_item" || item.Type != prop.Type {
				return nil, errors.New("unexpected Notion property item type")
			}
			var value json.RawMessage
			switch prop.Type {
			case "title":
				value = item.Title
			case "rich_text":
				value = item.RichText
			case "people":
				value = item.People
			case "relation":
				value = item.Relation
			}
			if len(value) == 0 || bytes.Equal(value, []byte("null")) {
				return nil, errors.New("missing Notion property item value")
			}
			values = append(values, value)
		}
		if cursor == "" {
			return values, nil
		}
		query.Set("start_cursor", cursor)
	}
}

package notion

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

type ItemsOptions struct {
	Database, Status, Title, Intent, Criteria, People, Rank, Labels, Owner string
	Ready, Done                                                            []string
	Local                                                                  map[string]flow.ItemStatus
}

type page struct {
	Object, ID string
	Created    time.Time `json:"created_time"`
	InTrash    bool      `json:"in_trash"`
	Parent     struct {
		Type   string
		Source string `json:"data_source_id"`
	}
	Properties map[string]struct {
		ID, Type               string
		Status, Select, Number json.RawMessage
		MultiSelect            json.RawMessage `json:"multi_select"`
	}
}

func (p page) full() (string, bool) {
	id, valid := ID(p.ID)
	return id, valid && p.Object == "page" && p.Properties != nil && !p.Created.IsZero()
}

func (p page) inline(prop property, dest any) error {
	for _, entry := range p.Properties {
		if entry.ID != "" && propertyID(entry.ID) == propertyID(prop.ID) && entry.Type == prop.Type {
			var raw json.RawMessage
			switch prop.Type {
			case "status":
				raw = entry.Status
			case "select":
				raw = entry.Select
			case "number":
				raw = entry.Number
			case "multi_select":
				raw = entry.MultiSelect
			}
			if (prop.Type != "multi_select" || !bytes.Equal(raw, []byte("null"))) && json.Unmarshal(raw, dest) == nil {
				return nil
			}
		}
	}
	return fmt.Errorf("missing or invalid inline Notion %s property", prop.Type)
}

func statusOptions(prop property, names []string) error {
	for _, name := range names {
		if !slices.ContainsFunc(prop.options(), func(opt option) bool { return opt.Name == name && opt.ID != "" }) {
			return fmt.Errorf("Notion status %q is not an option", name)
		}
	}
	return nil
}

func (c Client) Items(ctx context.Context, settings ItemsOptions, notes io.Writer) ([]flow.BacklogItem, error) {
	sourceID, schema, err := c.source(ctx, settings.Database)
	if err != nil {
		return nil, err
	}
	status, err := schema.property(settings.Status, "status", "select")
	if err != nil {
		return nil, err
	}
	props := make(map[string]property)
	for _, spec := range []struct{ key, name, kind string }{
		{"title", settings.Title, "title"}, {"intent", settings.Intent, "rich_text"}, {"criteria", settings.Criteria, "rich_text"},
		{"people", settings.People, "people"}, {"rank", settings.Rank, "number"}, {"labels", settings.Labels, "multi_select"},
	} {
		if spec.name == "" && spec.key != "title" {
			continue
		}
		prop, err := schema.property(spec.name, spec.kind)
		if err != nil {
			return nil, err
		}
		props[spec.key] = prop
	}
	for _, names := range [][]string{settings.Ready, settings.Done} {
		if err := statusOptions(status, names); err != nil {
			return nil, err
		}
	}
	for _, ready := range settings.Ready {
		if slices.Contains(settings.Done, ready) {
			return nil, fmt.Errorf("Notion status %q is both ready and done", ready)
		}
	}
	var open []map[string]any
	for _, opt := range status.options() {
		if !slices.Contains(settings.Done, opt.Name) {
			open = append(open, map[string]any{"property": status.ID, status.Type: map[string]string{"equals": opt.Name}})
		}
	}
	if len(open) > 99 {
		return nil, fmt.Errorf("Notion data source has more than 99 open status options")
	}
	query := url.Values{"filter_properties": {propertyID(status.ID)}}
	for _, key := range []string{"rank", "labels"} {
		if prop, ok := props[key]; ok {
			query.Add("filter_properties", propertyID(prop.ID))
		}
	}
	body := struct {
		PageSize int                         `json:"page_size"`
		Sorts    []map[string]string         `json:"sorts"`
		Filter   map[string][]map[string]any `json:"filter,omitempty"`
		Cursor   string                      `json:"start_cursor,omitempty"`
	}{PageSize: 100, Sorts: []map[string]string{{"timestamp": "created_time", "direction": "ascending"}}}
	if len(settings.Done) > 0 {
		body.Filter = map[string][]map[string]any{"or": append(open, map[string]any{"property": status.ID, status.Type: map[string]bool{"is_empty": true}})}
	}
	type row struct {
		id      string
		created time.Time
		rank    *float64
		status  *option
		labels  []option
	}
	var rows []row
	seen := map[string]bool{}
	for {
		var response struct {
			pagination
			Object  string
			Results []page
		}
		if err := c.request(ctx, http.MethodPost, "data_sources/"+sourceID+"/query", query, body, &response); err != nil {
			return nil, err
		}
		if response.Object != "list" || response.Results == nil {
			return nil, fmt.Errorf("expected a Notion query results list")
		}
		body.Cursor, err = response.advance(seen)
		if err != nil {
			return nil, err
		}
		if len(rows)+len(response.Results) >= 500 {
			return nil, fmt.Errorf("Notion query returned at least 500 rows; cannot prove intake is complete")
		}
		for _, page := range response.Results {
			id, full := page.full()
			if !full || page.InTrash {
				return nil, fmt.Errorf("Notion query returned a partial, non-page or trashed result")
			}
			row := row{id: id, created: page.Created}
			if err := page.inline(status, &row.status); err != nil {
				return nil, err
			}
			if row.status != nil && (row.status.ID == "" || row.status.Name == "") {
				return nil, fmt.Errorf("invalid inline Notion status option")
			}
			if prop, ok := props["rank"]; ok {
				if err := page.inline(prop, &row.rank); err != nil {
					return nil, err
				}
			}
			if prop, ok := props["labels"]; ok {
				if err := page.inline(prop, &row.labels); err != nil {
					return nil, err
				}
			}
			rows = append(rows, row)
		}
		if body.Cursor == "" {
			break
		}
	}
	slices.SortFunc(rows, func(left, right row) int {
		switch {
		case left.rank == nil && right.rank != nil:
			return 1
		case left.rank != nil && right.rank == nil:
			return -1
		case left.rank != nil:
			if byRank := cmp.Compare(*left.rank, *right.rank); byRank != 0 {
				return byRank
			}
		}
		return cmp.Or(left.created.Compare(right.created), strings.Compare(left.id, right.id))
	})
	items := make([]flow.BacklogItem, 0, len(rows))
	for _, row := range rows {
		item := flow.BacklogItem{Ref: "notion:" + row.id}
		if row.status == nil {
			item.ClaimedBy = "status unset"
		} else if !slices.Contains(settings.Ready, row.status.Name) {
			switch settings.Local[item.Ref] {
			case flow.ItemPlanning, flow.ItemExecuting, flow.ItemAwaitingRelease, flow.ItemReleasing:
			default:
				item.ClaimedBy = "status " + row.status.Name
			}
		}
		if err := c.populate(ctx, row.id, props, settings.Owner, row.labels, &item, notes); err != nil {
			return nil, fmt.Errorf("%s: %w", item.Ref, err)
		}
		items = append(items, item)
	}
	return items, nil
}

func (c Client) populate(ctx context.Context, id string, props map[string]property, owner string, labels []option, item *flow.BacklogItem, notes io.Writer) error {
	var names []string
	for _, label := range labels {
		names = append(names, label.Name)
	}
	tier, err := github.TierLabel(names)
	if err != nil {
		return err
	}
	item.PredictedTier = tier
	for _, name := range names {
		key, _, marked := strings.Cut(name, ":")
		if marked && strings.EqualFold(key, "tier") {
			continue
		}
		label, err := flow.NormaliseLabel(name)
		if err != nil {
			fmt.Fprintf(notes, "%s label %q skipped: %v\n", item.Ref, name, err)
		} else if len(item.Labels) < 20 && !slices.Contains(item.Labels, label) {
			item.Labels = append(item.Labels, label)
		}
	}
	for _, field := range []string{"title", "intent", "criteria", "people"} {
		prop, ok := props[field]
		if !ok {
			continue
		}
		values, err := c.readProperty(ctx, id, prop)
		if err != nil {
			return fmt.Errorf("reading %s: %w", field, err)
		}
		if field == "people" {
			item.Owner, err = c.personEmail(ctx, values)
			if err != nil {
				return err
			}
			continue
		}
		var text strings.Builder
		for _, value := range values {
			var part struct {
				Plain *string `json:"plain_text"`
			}
			if json.Unmarshal(value, &part) != nil || part.Plain == nil {
				return fmt.Errorf("invalid Notion %s text item", field)
			}
			text.WriteString(*part.Plain)
		}
		switch field {
		case "title":
			item.Title = strings.TrimSpace(text.String())
		case "intent":
			item.Intent = github.CapIntent(text.String())
		case "criteria":
			for line := range strings.SplitSeq(text.String(), "\n") {
				if line = strings.TrimSpace(line); line != "" {
					item.Criteria = append(item.Criteria, line)
				}
			}
			if len(item.Criteria) > 50 {
				return fmt.Errorf("more than 50 acceptance criteria")
			}
		}
	}
	if item.Title == "" {
		item.Title = "Untitled"
	}
	if item.Owner == "" {
		if owner == "" {
			return fmt.Errorf("no person assigned; pass --owner")
		}
		item.Owner, item.OwnerDefaulted = owner, true
	}
	return nil
}

func (c Client) personEmail(ctx context.Context, values []json.RawMessage) (string, error) {
	type user struct {
		Object, ID, Type string
		Person           struct{ Email string }
	}
	for _, value := range values {
		var person user
		if json.Unmarshal(value, &person) != nil || person.Object != "user" {
			return "", fmt.Errorf("invalid Notion user")
		}
		if person.Type == "" {
			id, ok := ID(person.ID)
			if !ok {
				return "", fmt.Errorf("invalid partial Notion user id")
			}
			person = user{}
			if err := c.request(ctx, http.MethodGet, "users/"+id, nil, nil, &person); err != nil {
				return "", err
			}
		}
		switch person.Type {
		case "bot":
			continue
		case "person":
			if email := strings.TrimSpace(person.Person.Email); email != "" {
				return email, nil
			}
			return "", fmt.Errorf("Notion user has no email; give the integration the read user information including email addresses capability")
		default:
			return "", fmt.Errorf("unknown Notion user type")
		}
	}
	return "", nil
}

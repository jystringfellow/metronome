package notion

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/identity"
)

type ItemsOptions struct {
	Database, Status, Title, Intent, Criteria, People, Rank, Labels, Owner string
	After                                                                  string
	Ready, Done, Context                                                   []string
	Local                                                                  map[string]flow.ItemStatus
	Redact                                                                 func(string) string
}

type contextProperty struct {
	name string
	property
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
	if settings.After != "" {
		prop, err := schema.property(settings.After, "relation")
		if err != nil {
			return nil, err
		}
		if target, ok := ID(prop.Relation.DataSource); !ok || target != sourceID {
			return nil, fmt.Errorf("Notion property %q must relate to this data source", settings.After)
		}
		props["after"] = prop
	}
	var linked []contextProperty
	for _, name := range settings.Context {
		prop, err := schema.property(name, "relation")
		if err != nil {
			return nil, err
		}
		linked = append(linked, contextProperty{name, prop})
	}
	redact := settings.Redact
	if redact == nil {
		redact = func(text string) string { return strings.ReplaceAll(text, c.Token, "[redacted]") }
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
	}{PageSize: c.size(), Sorts: []map[string]string{{"timestamp": "created_time", "direction": "ascending"}}}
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
	inResult := make(map[string]bool, len(rows))
	for _, row := range rows {
		inResult[row.id] = true
	}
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
		if err := c.populate(ctx, row.id, props, settings.Owner, row.labels, &item, inResult, notes); err != nil {
			return nil, fmt.Errorf("%s: %w", item.Ref, err)
		}
		if len(linked) > 0 {
			if err := c.readContext(ctx, row.id, linked, redact, &item, notes); err != nil {
				return nil, fmt.Errorf("%s: reading context: %w", item.Ref, err)
			}
		}
		items = append(items, item)
	}
	return items, nil
}

func (c Client) populate(ctx context.Context, id string, props map[string]property, owner string, labels []option, item *flow.BacklogItem, inResult map[string]bool, notes io.Writer) error {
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
		text, err := plainText(values, field)
		if err != nil {
			return err
		}
		switch field {
		case "title":
			item.Title = strings.TrimSpace(text)
		case "intent":
			item.Intent = github.CapIntent(text)
		case "criteria":
			for line := range strings.SplitSeq(text, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					item.Criteria = append(item.Criteria, line)
				}
			}
			if len(item.Criteria) > 50 {
				return fmt.Errorf("more than 50 acceptance criteria")
			}
		}
	}
	if _, ok := props["intent"]; !ok {
		item.Intent, item.Details, err = c.bodyText(ctx, id)
		if err != nil {
			return fmt.Errorf("reading body: %w", err)
		}
	}
	if prop, ok := props["after"]; ok {
		item.After, err = c.readAfter(ctx, id, prop, inResult, notes)
		if err != nil {
			return fmt.Errorf("reading after: %w", err)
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

type blockText struct {
	RichText []struct {
		Plain *string `json:"plain_text"`
	} `json:"rich_text"`
	Checked *bool `json:"checked"`
}

type bodyBlock struct {
	Object, Type     string
	Paragraph        *blockText `json:"paragraph"`
	Heading1         *blockText `json:"heading_1"`
	Heading2         *blockText `json:"heading_2"`
	Heading3         *blockText `json:"heading_3"`
	BulletedListItem *blockText `json:"bulleted_list_item"`
	NumberedListItem *blockText `json:"numbered_list_item"`
	ToDo             *blockText `json:"to_do"`
}

func (block bodyBlock) text() (text, prefix string, err error) {
	if block.Object != "block" || block.Type == "" {
		return "", "", fmt.Errorf("invalid Notion block")
	}
	var payload *blockText
	switch block.Type {
	case "paragraph":
		payload = block.Paragraph
	case "heading_1":
		payload = block.Heading1
	case "heading_2":
		payload = block.Heading2
	case "heading_3":
		payload = block.Heading3
	case "bulleted_list_item":
		payload, prefix = block.BulletedListItem, "- "
	case "numbered_list_item":
		payload, prefix = block.NumberedListItem, "- "
	case "to_do":
		payload, prefix = block.ToDo, "- [ ] "
		if payload != nil && payload.Checked != nil && *payload.Checked {
			prefix = "- [x] "
		}
	default:
		return "", "", nil
	}
	if payload == nil || payload.RichText == nil || (block.Type == "to_do" && payload.Checked == nil) {
		return "", "", fmt.Errorf("invalid Notion %s block", block.Type)
	}
	var joined strings.Builder
	for _, part := range payload.RichText {
		if part.Plain == nil {
			return "", "", fmt.Errorf("invalid Notion %s text item", block.Type)
		}
		joined.WriteString(*part.Plain)
	}
	return joined.String(), prefix, nil
}

// bodyText keeps the last details block whole so the CLI can redact before capping.
func (c Client) bodyText(ctx context.Context, page string) (string, string, error) {
	const maxBodyBlocks = 200
	const maxIntentRunes = 500
	const maxDetailsRunes = 4000
	query := url.Values{"page_size": {strconv.Itoa(c.size())}}
	seen := map[string]bool{}
	var body, details strings.Builder
	var cleanDetails string
	var intentDone, detailsDone bool
	read := 0
	for {
		var response struct {
			pagination
			Object  string
			Results []bodyBlock
		}
		if err := c.request(ctx, http.MethodGet, "blocks/"+page+"/children", query, nil, &response); err != nil {
			return "", "", err
		}
		if response.Object != "list" || response.Results == nil {
			return "", "", fmt.Errorf("expected a Notion block list")
		}
		cursor, err := response.advance(seen)
		if err != nil {
			return "", "", err
		}
		for index, block := range response.Results {
			read++
			text, prefix, err := block.text()
			if err != nil {
				return "", "", err
			}
			if !intentDone && block.Type == "paragraph" && text != "" {
				if body.Len() > 0 {
					body.WriteString("\n\n")
				}
				body.WriteString(text)
				intentDone = utf8.RuneCountInString(body.String()) > maxIntentRunes
			}
			if !detailsDone && github.CleanDetails(text) != "" {
				if details.Len() > 0 {
					details.WriteString("\n\n")
				}
				details.WriteString(prefix)
				details.WriteString(text)
				cleanDetails = github.CleanDetails(details.String())
				detailsDone = utf8.RuneCountInString(cleanDetails) > maxDetailsRunes
			}
			if intentDone && detailsDone {
				return github.CapIntent(body.String()), cleanDetails, nil
			}
			if read == maxBodyBlocks {
				if cursor != "" || index+1 < len(response.Results) {
					if !intentDone {
						body.WriteString("…")
					}
					if !detailsDone {
						cleanDetails += "…"
					}
				}
				return github.CapIntent(body.String()), cleanDetails, nil
			}
		}
		if cursor == "" {
			return github.CapIntent(body.String()), cleanDetails, nil
		}
		query.Set("start_cursor", cursor)
	}
}

func (c Client) readAfter(ctx context.Context, page string, prop property, inResult map[string]bool, notes io.Writer) ([]string, error) {
	values, err := c.readProperty(ctx, page, prop)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{page: true}
	var after []string
	for _, value := range values {
		var relation struct{ ID string }
		if json.Unmarshal(value, &relation) != nil {
			return nil, fmt.Errorf("invalid Notion relation item")
		}
		id, ok := ID(relation.ID)
		if !ok {
			return nil, fmt.Errorf("invalid Notion relation item")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		if inResult[id] {
			after = append(after, "notion:"+id)
		} else {
			fmt.Fprintf(notes, "notion:%s waits on notion:%s, which is outside the query result\n", page, id)
		}
	}
	return after, nil
}

func plainText(values []json.RawMessage, field string) (string, error) {
	var text strings.Builder
	for _, value := range values {
		var part struct {
			Plain *string `json:"plain_text"`
		}
		if json.Unmarshal(value, &part) != nil || part.Plain == nil {
			return "", fmt.Errorf("invalid Notion %s text item", field)
		}
		text.WriteString(*part.Plain)
	}
	return text.String(), nil
}

func relationIDs(values []json.RawMessage) ([]string, error) {
	ids := make([]string, 0, len(values))
	for _, value := range values {
		var relation struct{ ID string }
		if json.Unmarshal(value, &relation) != nil {
			return nil, fmt.Errorf("invalid Notion relation item")
		}
		id, ok := ID(relation.ID)
		if !ok {
			return nil, fmt.Errorf("invalid Notion relation item")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (c Client) readContext(ctx context.Context, id string, linked []contextProperty, redact func(string) string, item *flow.BacklogItem, notes io.Writer) error {
	const maxLinkedPages = 5
	const maxDetailsRunes = 4000
	type link struct{ property, id string }
	var links []link
	seen := map[string]bool{id: true}
	for _, prop := range linked {
		values, err := c.readProperty(ctx, id, prop.property)
		if err != nil {
			return err
		}
		ids, err := relationIDs(values)
		if err != nil {
			return err
		}
		for _, linkedID := range ids {
			if !seen[linkedID] {
				seen[linkedID] = true
				links = append(links, link{prop.name, linkedID})
			}
		}
	}
	overLimit := max(len(links)-maxLinkedPages, 0)
	links = links[:len(links)-overLimit]
	unread := 0
	for index, link := range links {
		if utf8.RuneCountInString(github.CleanDetails(item.Details)) > maxDetailsRunes {
			unread = len(links) - index
			break
		}
		section, skipped, err := c.linkedSection(ctx, link.property, link.id, redact)
		if err != nil {
			return err
		}
		if skipped != "" {
			fmt.Fprintf(notes, "notion:%s context notion:%s via %q skipped: %s\n", id, link.id, link.property, skipped)
			continue
		}
		if item.Details != "" {
			item.Details += "\n\n"
		}
		item.Details += section
	}
	if overLimit > 0 {
		fmt.Fprintf(notes, "notion:%s context: %d linked pages not read; limit is %d pages\n", id, overLimit, maxLinkedPages)
	}
	if unread > 0 {
		fmt.Fprintf(notes, "notion:%s context: %d linked pages not read; details reached %d runes\n", id, unread, maxDetailsRunes)
	}
	return nil
}

func unreadable(err error) (string, bool) {
	var status *StatusError
	if errors.As(err, &status) && (status.Code == http.StatusForbidden || status.Code == http.StatusNotFound) {
		return "HTTP " + strconv.Itoa(status.Code), true
	}
	return "", false
}

func (c Client) linkedSection(ctx context.Context, name, id string, redact func(string) string) (section, skipped string, err error) {
	defer func() {
		if reason, ok := unreadable(err); ok {
			section, skipped, err = "", reason, nil
		}
	}()
	var linked page
	if err := c.request(ctx, http.MethodGet, "pages/"+id, nil, nil, &linked); err != nil {
		return "", "", err
	}
	if pageID, full := linked.full(); !full || pageID != id {
		return "", "", fmt.Errorf("invalid Notion linked page")
	}
	if linked.InTrash {
		return "", "in trash", nil
	}
	var title property
	for _, entry := range linked.Properties {
		if entry.Type == "title" {
			if title.ID != "" || entry.ID == "" {
				return "", "", fmt.Errorf("invalid Notion linked page title")
			}
			title = property{ID: entry.ID, Type: "title"}
		}
	}
	if title.ID == "" {
		return "", "", fmt.Errorf("invalid Notion linked page title")
	}
	values, err := c.readProperty(ctx, id, title)
	if err != nil {
		return "", "", err
	}
	text, err := plainText(values, "title")
	if err != nil {
		return "", "", err
	}
	text = strings.TrimSpace(strings.ReplaceAll(github.CleanDetails(redact(text)), "\n", " "))
	if text == "" {
		text = "Untitled"
	}
	_, body, err := c.bodyText(ctx, id)
	if err != nil {
		return "", "", err
	}
	section = "[" + name + "] " + text
	if body = capLinkedBody(redact(body)); body != "" {
		section += "\n\n" + body
	}
	return section, "", nil
}

func capLinkedBody(text string) string {
	const maxRunes = 1500
	text = github.CleanDetails(text)
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	const breaks = " \t\n"
	cut := string(runes[:maxRunes-1])
	if !strings.ContainsRune(breaks, runes[maxRunes-2]) && !strings.ContainsRune(breaks, runes[maxRunes-1]) {
		if last := strings.LastIndexAny(cut, breaks); last >= 0 {
			cut = cut[:last]
		}
	}
	return strings.TrimRight(cut, breaks) + "…"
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
				return identity.NormaliseEmailOwner(email), nil
			}
			return "", fmt.Errorf("Notion user has no email; give the integration the read user information including email addresses capability")
		default:
			return "", fmt.Errorf("unknown Notion user type")
		}
	}
	return "", nil
}

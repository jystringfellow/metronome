package notion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

type PublishOptions struct {
	Database, Status, Links, StateFile string
	Skip                               []string
	Mapping                            map[string]string
	AdoptedAway                        map[string]int64
}

func DefaultMapping() map[string]string {
	return map[string]string{"claimed": "In progress", "adopted": "In progress", "submitted": "In progress", "pr_open": "In progress", "rework": "In progress", "in_review": "In progress", "approved": "In progress", "done": "Done"}
}

type publisher struct {
	client        Client
	settings      PublishOptions
	state         publishState
	status, links property
	targets       map[string]option
	out, notes    io.Writer
}

func (c Client) Publish(ctx context.Context, settings PublishOptions, input io.Reader, out, notes io.Writer) error {
	if settings.StateFile == "" {
		fmt.Fprintln(notes, "publisher state is not persisted; use metronome publish")
	}
	source, schema, err := c.source(ctx, settings.Database)
	if err != nil {
		return err
	}
	status, err := schema.property(settings.Status, "status", "select")
	if err != nil {
		return err
	}
	p := publisher{client: c, settings: settings, status: status, targets: map[string]option{}, out: out, notes: notes}
	if settings.Links != "" {
		p.links, err = schema.property(settings.Links, "rich_text")
		if err != nil {
			return err
		}
	}
	if settings.Mapping["planning"] != "" && settings.Mapping["ready"] == "" {
		return fmt.Errorf("planning is mapped without ready; also map ready to a Notion status")
	}
	for transition, target := range settings.Mapping {
		if target == "" {
			continue
		}
		if err := statusOptions(status, []string{target}); err != nil {
			return err
		}
		for _, opt := range status.options() {
			if opt.Name == target {
				p.targets[transition] = opt
				break
			}
		}
	}
	p.state, err = loadState(settings.StateFile, source)
	if err != nil {
		return err
	}
	if err := p.retireDepartedPending(); err != nil {
		return err
	}
	matched := map[string]bool{}
	decoder := json.NewDecoder(input)
	var seq int64
	var count int
	for {
		var record flow.Transition
		if err := decoder.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("invalid Notion publisher transition JSON")
		}
		if record.Seq < seq {
			return fmt.Errorf("Notion publisher transitions are not ordered by sequence")
		}
		if seq != record.Seq {
			seq, count = record.Seq, 0
		}
		count++
		if seq < p.state.Seq || (seq == p.state.Seq && count <= p.state.Done) {
			continue
		}
		if strings.HasPrefix(strings.ToLower(record.Ref), "notion:") {
			id, ok := RefID(record.Ref)
			switch {
			case !ok:
				fmt.Fprintf(notes, "ignored transition %d: invalid Notion ref %.80q\n", seq, record.Ref)
			case slices.Contains(settings.Skip, id):
				matched[id] = true
				p.state.acknowledge(seq, id, "skip")
				fmt.Fprintf(out, "skipped notion:%s\n", id)
			default:
				if err := p.publish(ctx, source, id, record); err != nil {
					return err
				}
			}
		}
		p.state.Seq, p.state.Done = seq, count
		if err := p.state.save(settings.StateFile); err != nil {
			return err
		}
	}
	for _, id := range settings.Skip {
		if !matched[id] {
			fmt.Fprintf(notes, "--skip-page notion:%s did not match any unprocessed transition\n", id)
		}
	}
	return nil
}

func (p *publisher) retireDepartedPending() error {
	for ref, departure := range p.settings.AdoptedAway {
		if !strings.HasPrefix(strings.ToLower(ref), "notion:") {
			continue
		}
		id, ok := RefID(ref)
		if !ok {
			continue
		}
		key := compactID(id)
		if page := p.state.Pages[key]; page.Target != "" && departure > page.Seq {
			delete(p.state.Pages, key)
			if err := p.state.save(p.settings.StateFile); err != nil {
				return err
			}
			fmt.Fprintf(p.notes, "notion:%s pending status write retired after source adoption\n", id)
		}
	}
	return nil
}

func pageError(id string, err error) error {
	return fmt.Errorf("notion:%s: %w; use --skip-page notion:%s to acknowledge and continue", id, err, id)
}

var prRepo = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

func (p *publisher) publish(ctx context.Context, source, id string, record flow.Transition) error {
	if record.Transition == flow.TransitionSliceDropped || record.Transition == "dropped" && record.SliceID != "" {
		return nil
	}
	key := compactID(id)
	target := p.targets[record.Transition]
	link := p.links.ID != "" && record.PR != nil
	if link && (!prRepo.MatchString(record.PR.Repo) || strings.HasSuffix(record.PR.Repo, "/.") || strings.HasSuffix(record.PR.Repo, "/..") || record.PR.Number < 1) {
		return pageError(id, errors.New("invalid PR reference"))
	}
	if target.ID != "" || link || p.state.Pages[key].Target != "" {
		if err := p.update(ctx, source, id, record, target, link); err != nil {
			return pageError(id, err)
		}
	}
	if record.Transition == "done" || record.Transition == "dropped" {
		if p.state.Pages[key].Target == "" {
			delete(p.state.Pages, key)
		}
	}
	return nil
}

func (p *publisher) update(ctx context.Context, source, id string, record flow.Transition, target option, link bool) error {
	var page page
	if err := p.client.request(ctx, http.MethodGet, "pages/"+id, nil, nil, &page); err != nil {
		return err
	}
	actual, full := page.full()
	if !full || actual != id || page.InTrash || page.Parent.Type != "data_source_id" {
		return errors.New("expected a full, untrashed Notion page with a data_source_id parent")
	}
	parent, ok := ID(page.Parent.Source)
	if !ok {
		return errors.New("invalid Notion page data_source_id parent")
	}
	if parent != source {
		p.state.acknowledge(record.Seq, id, "foreign")
		fmt.Fprintf(p.notes, "notion:%s belongs to a different data source; left alone\n", id)
		return nil
	}
	var live *option
	if err := page.inline(p.status, &live); err != nil {
		return err
	}
	current := "none"
	if live != nil {
		if live.ID == "" {
			return errors.New("invalid Notion page status option id")
		}
		current = optionHash(live.ID)
	}
	if err := p.setStatus(ctx, id, record, current, target); err != nil {
		return err
	}
	if link {
		return p.addLink(ctx, id, *record.PR)
	}
	return nil
}

func (p *publisher) setStatus(ctx context.Context, id string, record flow.Transition, live string, target option) error {
	key := compactID(id)
	previous := p.state.Pages[key]
	if record.AdoptedSeq > 0 && record.AdoptedSeq != previous.Adopted {
		if previous.Target != "" {
			return errors.New("unresolved pending Notion status write")
		}
		previous = entry{Adopted: record.AdoptedSeq}
	}
	remember := func(status string) error {
		p.state.put(key, entry{Seq: record.Seq, Status: status, Adopted: previous.Adopted})
		return p.state.save(p.settings.StateFile)
	}
	if previous.Target != "" {
		if live == previous.Target {
			return remember(previous.Target)
		}
		if live != previous.Base {
			fmt.Fprintf(p.notes, "notion:%s status changed after a pending write; left alone\n", id)
			return remember(previous.Target)
		}
		index := slices.IndexFunc(p.status.options(), func(opt option) bool { return optionHash(opt.ID) == previous.Target })
		if index < 0 {
			return errors.New("pending Notion status option no longer exists")
		}
		target = p.status.options()[index]
	} else {
		if target.ID == "" {
			return nil
		}
		if previous.Status != "" && previous.Status != live {
			fmt.Fprintf(p.notes, "notion:%s status changed outside Metronome; left alone\n", id)
			return nil
		}
		if live == optionHash(target.ID) {
			return remember(live)
		}
		for other, page := range p.state.Pages {
			if other != key && page.Target != "" {
				pending, _ := ID(other)
				return pageError(pending, errors.New("unresolved pending Notion status write"))
			}
		}
	}
	hash := optionHash(target.ID)
	p.state.put(key, entry{Seq: record.Seq, Status: previous.Status, Base: live, Target: hash, Adopted: previous.Adopted})
	if err := p.state.save(p.settings.StateFile); err != nil {
		return err
	}
	if err := p.patch(ctx, id, p.status.ID, map[string]any{p.status.Type: map[string]string{"id": target.ID}}); err != nil {
		return err
	}
	if err := remember(hash); err != nil {
		return err
	}
	fmt.Fprintf(p.out, "set notion:%s %s\n", id, target.Name)
	return nil
}

func (p *publisher) patch(ctx context.Context, id, prop string, value any) error {
	var result page
	return p.client.request(ctx, http.MethodPatch, "pages/"+id, nil, map[string]any{"properties": map[string]any{prop: value}}, &result)
}

func (p *publisher) addLink(ctx context.Context, id string, pr flow.TransitionPR) error {
	values, err := p.client.readProperty(ctx, id, p.links)
	if err != nil {
		return fmt.Errorf("reading links: %w", err)
	}
	url := fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repo, pr.Number)
	type richText struct {
		Type        string          `json:"type"`
		Text        json.RawMessage `json:"text"`
		Annotations json.RawMessage `json:"annotations,omitempty"`
	}
	var items []richText
	var unsupported bool
	for _, value := range values {
		var existing struct {
			richText
			Href string `json:"href"`
		}
		if err := json.Unmarshal(value, &existing); err != nil {
			return errors.New("invalid Notion links text item")
		}
		if existing.Href == url {
			return nil
		}
		if existing.Type != "text" {
			unsupported = true
			continue
		}
		var text struct {
			Content *string
			Link    *struct{ URL string }
		}
		if json.Unmarshal(existing.Text, &text) != nil || text.Content == nil {
			return errors.New("invalid Notion links text content")
		}
		if text.Link != nil && text.Link.URL == url {
			return nil
		}
		items = append(items, existing.richText)
	}
	if unsupported {
		fmt.Fprintf(p.notes, "notion:%s links left unchanged: property contains a non-text element\n", id)
		return nil
	}
	if len(items) >= 99 {
		fmt.Fprintf(p.notes, "notion:%s links left unchanged: property already has at least 99 elements\n", id)
		return nil
	}
	if len(items) != 0 {
		items = append(items, richText{Type: "text", Text: json.RawMessage(`{"content":"\n"}`)})
	}
	text, err := json.Marshal(map[string]any{"content": fmt.Sprintf("%s#%d", pr.Repo, pr.Number), "link": map[string]string{"url": url}})
	if err != nil {
		return err
	}
	items = append(items, richText{Type: "text", Text: text})
	if err := p.patch(ctx, id, p.links.ID, map[string]any{"rich_text": items}); err != nil {
		return fmt.Errorf("updating links: %w", err)
	}
	return nil
}

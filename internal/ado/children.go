package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func ValidSliceType(name string) bool {
	return ValidStateMapType(name) && utf8.ValidString(name) && len(name) <= 256 && !strings.HasPrefix(name, "-") && !strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
}

func ValidateBoardURL(value string) error {
	if value == "" {
		return nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(value, "#") || u.Fragment != "" || u.Opaque != "" || strings.ContainsFunc(value, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) || r == '\\' }) {
		return fmt.Errorf("need a safe absolute HTTP(S) URL")
	}
	if strings.ContainsFunc(u.Path, func(r rune) bool { return unicode.IsControl(r) || r == '\\' }) {
		return fmt.Errorf("unsafe URL path")
	}
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return fmt.Errorf("ambiguous URL path")
		}
	}
	return nil
}

func (az AZ) CreateWorkItem(ctx context.Context, org, project, itemType string, ops []patchOp) (WorkItem, error) {
	data, err := az.invoke(ctx, org, project, "workitems", []string{"type=$" + itemType}, nil, "POST", "application/json-patch+json", ops)
	if err != nil {
		return WorkItem{}, err
	}
	var raw rawWorkItem
	if json.Unmarshal(data, &raw) != nil {
		return WorkItem{}, fmt.Errorf("invalid created work item response")
	}
	item, err := raw.workItem()
	if err != nil || item.Rev <= 0 || !strings.EqualFold(item.Project, project) || !strings.EqualFold(item.Type, itemType) {
		return WorkItem{}, fmt.Errorf("inconsistent created work item response")
	}
	return item, nil
}

func (az AZ) findSlice(ctx context.Context, o PublishOptions, work sliceWork) (WorkItem, bool, string, error) {
	active, retired := work.markers(o.Instance)
	literal := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	ids, err := az.Query(ctx, Target{Org: o.Org, Project: o.Project, WIQL: "SELECT [System.Id] FROM WorkItems WHERE [System.TeamProject] = @project AND ([System.Tags] CONTAINS " + literal(active) + " OR [System.Tags] CONTAINS " + literal(retired) + ")"})
	if err != nil {
		return WorkItem{}, false, "", err
	}
	items, err := az.WorkItems(ctx, o.Org, o.Project, ids)
	if err != nil {
		return WorkItem{}, false, "", err
	}
	var matches []WorkItem
	for _, item := range items {
		if includesFold(item.Tags, active) || includesFold(item.Tags, retired) {
			matches = append(matches, item)
		}
	}
	if len(matches) > 1 {
		return WorkItem{}, false, "ambiguous_marker", nil
	}
	if len(matches) == 0 {
		return WorkItem{}, false, "", nil
	}
	item := matches[0]
	if !strings.EqualFold(item.Project, o.Project) || !strings.EqualFold(item.Type, o.SliceType) || item.Parent != workItemID(work.Ref) {
		return WorkItem{}, false, "marker_elsewhere", nil
	}
	return item, includesFold(item.Tags, retired), "", nil
}

func parentURL(o PublishOptions, ref string) string { return workItemURL(o, workItemID(ref)) }

func workItemURL(o PublishOptions, id int) string {
	return strings.TrimRight(o.Org, "/") + "/" + url.PathEscape(o.Project) + "/_apis/wit/workItems/" + strconv.Itoa(id)
}

func (az AZ) childItems(ctx context.Context, o PublishOptions, id int) ([]WorkItem, error) {
	data, err := az.invoke(ctx, o.Org, o.Project, "workitems", []string{"id=" + strconv.Itoa(id)}, []string{"$expand=relations"}, "GET", "", nil)
	if err != nil {
		return nil, err
	}
	var raw rawWorkItem
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	item, err := raw.workItem()
	if err != nil {
		return nil, err
	}
	if item.ID != id || item.Rev <= 0 || item.Project == "" || item.Type == "" {
		return nil, fmt.Errorf("incomplete child response")
	}
	return []WorkItem{item}, nil
}

// transientLinkError reports whether a failed predecessor link PATCH may succeed when retried: a revision
// conflict from the test /rev guard, a timeout, a server error, or a failure without an HTTP status.
func transientLinkError(err error) bool {
	var exit *azExitError
	if !errors.As(err, &exit) {
		return true
	}
	switch exit.StatusCode {
	case 0, 408, 409, 412:
		return true
	}
	return exit.StatusCode >= 500
}

func missingChild(err error) bool {
	var exit *azExitError
	return errors.As(err, &exit) && exit.StatusCode == 404
}

func (p *slicePublisher) createPreflight() string {
	if p.preflightDone {
		return p.preflightCode
	}
	p.preflightDone = true
	info, err := p.az.workItemType(p.ctx, p.o.Org, p.o.Project, p.o.SliceType)
	if err != nil {
		p.preflightCode = preflightFailureCode(err)
		return p.preflightCode
	}
	p.types[workItemTypeKey{p.o.Project, p.o.SliceType}] = info
	data, err := p.az.invoke(p.ctx, p.o.Org, p.o.Project, "workitemtypefields", []string{"type=" + p.o.SliceType}, []string{"$expand=all"}, "GET", "", nil)
	if err != nil {
		p.preflightCode = preflightFailureCode(err)
		return p.preflightCode
	}
	var fields struct {
		Value []struct {
			ReferenceName  string
			AlwaysRequired bool
			DefaultValue   any
		}
	}
	if json.Unmarshal(data, &fields) != nil || fields.Value == nil {
		p.preflightCode = "preflight_failed"
		return p.preflightCode
	}
	for _, f := range fields.Value {
		if f.ReferenceName == "" {
			p.preflightCode = "preflight_failed"
			break
		}
		defaulted := f.DefaultValue != nil
		if value, ok := f.DefaultValue.(string); ok {
			defaulted = strings.TrimSpace(value) != ""
		}
		if !f.AlwaysRequired || defaulted {
			continue
		}
		if !strings.HasPrefix(f.ReferenceName, "System.") {
			p.preflightCode = "create_config"
		}
	}
	return p.preflightCode
}

func rejectedMetadata(err error) bool {
	var exit *azExitError
	return errors.As(err, &exit) && exit.StatusCode >= 400 && exit.StatusCode < 500 && exit.StatusCode != 401 && exit.StatusCode != 407 && exit.StatusCode != 403 && exit.StatusCode != 429 && exit.StatusCode != 408
}

func authRequired(err error) bool {
	var exit *azExitError
	return errors.As(err, &exit) && (exit.StatusCode == 401 || exit.StatusCode == 407)
}

func preflightFailureCode(err error) string {
	if authRequired(err) {
		return "create_auth_required"
	}
	var exit *azExitError
	if errors.As(err, &exit) {
		if exit.StatusCode == 403 {
			return "create_forbidden"
		}
		if exit.StatusCode == 429 {
			return "create_rate_limited"
		}
	}
	if rejectedMetadata(err) {
		return "create_config"
	}
	return "preflight_failed"
}

func roundHoldCode(err error) string {
	var exit *azExitError
	if !errors.As(err, &exit) {
		return ""
	}
	switch exit.StatusCode {
	case 401, 407:
		return "create_auth_required"
	case 403:
		return "create_forbidden"
	case 429:
		return "create_rate_limited"
	}
	return ""
}

func conflictStatus(err error) bool {
	var exit *azExitError
	return errors.As(err, &exit) && (exit.StatusCode == 409 || exit.StatusCode == 412)
}

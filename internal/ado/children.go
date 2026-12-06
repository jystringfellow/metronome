package ado

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidSliceType applies the connector child-type constraints to standalone publishing.
func ValidSliceType(name string) bool {
	return ValidStateMapType(name) && utf8.ValidString(name) && len(name) <= 256 && !strings.HasPrefix(name, "-") && !strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
}

// ValidateBoardURL rejects URLs whose interpretation could change when joined to an item path.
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

// findSlice queries both generations of marker. WIQL CONTAINS is only a candidate filter.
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

func parentURL(o PublishOptions, ref string) string {
	return strings.TrimRight(o.Org, "/") + "/" + url.PathEscape(o.Project) + "/_apis/wit/workItems/" + strconv.Itoa(workItemID(ref))
}

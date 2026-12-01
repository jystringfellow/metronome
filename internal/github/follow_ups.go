package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

type FollowUpOptions struct {
	Repo, Path, Assignee, RankField string
	Project                         Project
}

type FiledFollowUp struct {
	ID, URL      string
	Number, Line int
}

type FollowUpReport struct {
	Filed []FiledFollowUp
	Notes []string
}

type followUp struct {
	id, text, heading string
	line              int
}

var (
	followUpMarker  = regexp.MustCompile(`<!--\s*metronome:follow-up\s+([a-z0-9][a-z0-9._-]{0,63})\s*-->`)
	markerAtStart   = regexp.MustCompile("^" + followUpMarker.String())
	markerStart     = regexp.MustCompile(`<!--\s*metronome:follow-up`)
	openHeading     = regexp.MustCompile(`(?i)^open(?:\s|[(:]|$)`)
	followUpHeading = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?(?:[ \t]+#+)?[ \t]*$`)
	setextUnderline = regexp.MustCompile(`^ {0,3}(?:=+|-+)[ \t]*$`)
	followUpFence   = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	headSHA         = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
	sourceLinkLabel = strings.NewReplacer("[", `\[`, "]", `\]`)
)

func parseFollowUps(path string, source []byte) ([]followUp, []string) {
	var candidates []followUp
	var notes []string
	var ids []string
	occurrences := map[string][]string{}
	location := func(line int) string { return fmt.Sprintf("%s line %d", path, line) }
	section, depth, headingLine := "", 0, 0
	var pending []followUp
	refused := false
	finishSection := func() {
		if !refused {
			candidates = append(candidates, pending...)
		}
		depth, pending, refused = 0, pending[:0], false
	}

	fence := ""
	inComment := false
	previousNonblank := false
	for index, raw := range strings.Split(strings.ReplaceAll(string(source), "\r\n", "\n"), "\n") {
		line := index + 1
		where := location(line)
		commented := inComment
		fenced := fence != ""
		if match := followUpFence.FindStringSubmatch(raw); !commented && match != nil {
			mark, rest := match[1], match[2]
			switch {
			case fence == "" && (mark[0] != '`' || !strings.Contains(rest, "`")):
				fence, fenced = mark, true
			case fence != "" && strings.HasPrefix(mark, fence) && strings.TrimSpace(rest) == "":
				fence = ""
			}
		}
		setext := !fenced && previousNonblank && setextUnderline.MatchString(raw)
		previousNonblank = strings.TrimSpace(raw) != ""

		var markers [][]int
		if !fenced {
			inComment = followUpCommentContinues(raw, inComment)
			if heading := followUpHeading.FindStringSubmatch(raw); !commented && heading != nil {
				level := len(heading[1])
				if depth != 0 && level <= depth {
					finishSection()
				}
				text := strings.Join(strings.Fields(heading[2]), " ")
				if depth == 0 && openHeading.MatchString(text) {
					section, depth, headingLine = text, level, line
				}
			}
			markers = followUpMarker.FindAllStringSubmatchIndex(raw, -1)
			for _, marker := range markers {
				id := raw[marker[2]:marker[3]]
				if len(occurrences[id]) == 0 {
					ids = append(ids, id)
				}
				occurrences[id] = append(occurrences[id], where)
				if depth == 0 {
					notes = append(notes, fmt.Sprintf("%s: follow-up marker %s outside an Open section", where, id))
				}
			}
		}

		if depth == 0 {
			if !fenced && markerStart.MatchString(followUpMarker.ReplaceAllString(raw, " ")) {
				notes = append(notes, where+": malformed follow-up marker")
			}
			continue
		}
		opens, closes := strings.Count(raw, "<!--"), strings.Count(raw, "-->")
		if !commented && len(markers) == 1 && opens == 1 && closes == 1 && (strings.HasPrefix(raw, "- ") || strings.HasPrefix(raw, "* ")) {
			marker := markers[0]
			text := strings.Join(strings.Fields(raw[2:marker[0]]), " ")
			if text != "" && strings.Trim(raw[marker[1]:], " \t") == "" {
				pending = append(pending, followUp{id: raw[marker[2]:marker[3]], text: text, heading: section, line: line})
				continue
			}
		}
		var reason string
		switch {
		case setext:
			reason = "setext heading"
		case opens+closes == 0:
			continue
		case strings.Contains(raw, "metronome:follow-up"):
			reason = "malformed follow-up marker"
		default:
			reason = "HTML comment"
		}
		refused = true
		notes = append(notes, fmt.Sprintf("%s: %s; nothing filed from Open section %q (line %d)", where, reason, section, headingLine))
	}
	finishSection()
	for _, id := range ids {
		if lines := occurrences[id]; len(lines) > 1 {
			notes = append(notes, fmt.Sprintf("duplicate follow-up ID %s: %s", id, strings.Join(lines, ", ")))
		}
	}
	var followUps []followUp
	for _, candidate := range candidates {
		if len(occurrences[candidate.id]) == 1 {
			followUps = append(followUps, candidate)
		}
	}
	return followUps, notes
}

// A raw delimiter guard keeps a comment opened before a heading from starting a section.
func followUpCommentContinues(line string, inComment bool) bool {
	for {
		delimiter := "<!--"
		if inComment {
			delimiter = "-->"
		}
		_, rest, found := strings.Cut(line, delimiter)
		if !found {
			return inComment
		}
		line, inComment = rest, !inComment
	}
}

func followUpTitle(text string) string {
	runes := []rune(text)
	if len(runes) <= 100 {
		return text
	}
	title := string(runes[:99])
	if last := strings.LastIndex(title, " "); last > 0 && runes[99] != ' ' {
		title = title[:last]
	}
	return strings.TrimSpace(title) + "…"
}

const followUpProvenancePrefix = "Follow-up from ["

var followUpProvenance = regexp.MustCompile("^" + regexp.QuoteMeta(followUpProvenancePrefix) +
	`.+ line [1-9][0-9]*\]\(<[^<>\n]+/blob/[0-9a-f]{40}(?:[0-9a-f]{24})?/[^<>\n]+#L[1-9][0-9]*>\) under ".*"\.$`)

func needsFollowUpEscape(text string) bool {
	if strings.HasPrefix(text, `\`) {
		return true
	}
	key, _, colon := strings.Cut(text, ":")
	return colon && (strings.EqualFold(key, "Metronome") || strings.EqualFold(key, "PR") || strings.EqualFold(key, "After")) ||
		bodyList.MatchString(text) || bodyHeading.MatchString(text) ||
		strings.HasPrefix(text, "```") || strings.HasPrefix(text, "~~~") || strings.HasPrefix(text, "<!--")
}

func (f followUp) body(path, link string) string {
	text := f.text
	if needsFollowUpEscape(text) {
		text = `\` + text
	}
	return fmt.Sprintf("%s\n\n"+followUpProvenancePrefix+"%s line %d](<%s>) under %q.\n\n<!-- metronome:follow-up %s -->",
		text, sourceLinkLabel.Replace(path), f.line, link, f.heading, f.id)
}

func filedFollowUpIntent(body string) string {
	parts := strings.SplitN(strings.ReplaceAll(body, "\r\n", "\n"), "\n\n", 3)
	if len(parts) != 3 || strings.Contains(parts[0], "\n") || !followUpProvenance.MatchString(parts[1]) {
		return ""
	}
	marker := strings.TrimSpace(parts[2])
	if marker == "" || markerAtStart.FindString(marker) != marker {
		return ""
	}
	text := parts[0]
	if raw, escaped := strings.CutPrefix(text, `\`); escaped && needsFollowUpEscape(raw) {
		text = raw
	}
	return CapIntent(strings.Join(strings.Fields(text), " "))
}

func escapePath(path string) string {
	parts := strings.Split(path, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func (g GH) followUpSource(ctx context.Context, repo, path string) ([]byte, string, error) {
	endpoint := "repos/" + repo
	data, err := g.call(ctx, repo, "api", endpoint)
	if err != nil {
		return nil, "", err
	}
	var repository struct {
		DefaultBranch string `json:"default_branch"`
		HTMLURL       string `json:"html_url"`
	}
	if err := json.Unmarshal(data, &repository); err != nil {
		return nil, "", err
	}
	if repository.DefaultBranch == "" || repository.HTMLURL == "" {
		return nil, "", fmt.Errorf("repository response lacks a default branch or HTML URL")
	}

	data, err = g.call(ctx, repo, "api", endpoint+"/git/ref/heads/"+escapePath(repository.DefaultBranch))
	if err != nil {
		return nil, "", err
	}
	var ref struct{ Object struct{ SHA string } }
	if err := json.Unmarshal(data, &ref); err != nil {
		return nil, "", err
	}
	if !headSHA.MatchString(ref.Object.SHA) {
		return nil, "", fmt.Errorf("default branch ref lacks a valid SHA")
	}

	path = escapePath(path)
	data, err = g.call(ctx, repo, "api", endpoint+"/contents/"+path+"?ref="+ref.Object.SHA)
	if err != nil {
		return nil, "", err
	}
	var file struct {
		Type, Encoding string
		Content        *string
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, "", err
	}
	if file.Type != "file" || file.Encoding != "base64" || file.Content == nil {
		return nil, "", fmt.Errorf("expected a base64-encoded file")
	}
	content, err := base64.StdEncoding.DecodeString(*file.Content)
	if err != nil {
		return nil, "", fmt.Errorf("decode source: %w", err)
	}
	return content, strings.TrimRight(repository.HTMLURL, "/") + "/blob/" + ref.Object.SHA + "/" + path, nil
}

func (g GH) existingFollowUps(ctx context.Context, repo string) (map[string]bool, error) {
	query := url.Values{"state": {"all"}, "per_page": {"100"}, "sort": {"created"}, "direction": {"asc"}}
	data, err := g.call(ctx, repo, "api", "--paginate", "repos/"+repo+"/issues?"+query.Encode())
	if err != nil {
		return nil, err
	}
	issues, err := ParseIssues(data)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, issue := range issues {
		if issue.Number <= 0 {
			return nil, fmt.Errorf("issue listing contains an entry without a positive issue number")
		}
		for _, marker := range followUpMarker.FindAllStringSubmatch(issue.Body, -1) {
			ids[marker[1]] = true
		}
	}
	return ids, nil
}

func (g GH) FileFollowUps(ctx context.Context, opts FollowUpOptions) (FollowUpReport, error) {
	var report FollowUpReport
	source, link, err := g.followUpSource(ctx, opts.Repo, opts.Path)
	if err != nil {
		return report, fmt.Errorf("read %s from %s default branch: %w", opts.Path, opts.Repo, err)
	}
	candidates, notes := parseFollowUps(opts.Path, source)
	report.Notes = notes
	ids, err := g.existingFollowUps(ctx, opts.Repo)
	if err != nil {
		return report, fmt.Errorf("list issues for %s: %w", opts.Repo, err)
	}
	board, err := g.followUpProject(ctx, opts.Project, opts.RankField)
	if err != nil {
		return report, fmt.Errorf("read project %s/%d field %s: %w", opts.Project.Owner, opts.Project.Number, opts.RankField, err)
	}

	for _, f := range candidates {
		if ids[f.id] {
			continue
		}
		rank := board.max + 1
		if rank <= board.max {
			return report, fmt.Errorf("cannot increase project rank %g by 1", board.max)
		}
		issueLink := fmt.Sprintf("%s#L%d", link, f.line)
		issue, node, err := g.createFollowUp(ctx, opts, f, issueLink)
		if err != nil {
			message := fmt.Sprintf("file follow-up %s from %s line %d", f.id, opts.Path, f.line)
			if len(report.Filed) > 0 {
				var refs []string
				for _, filed := range report.Filed {
					refs = append(refs, fmt.Sprintf("%s#%d", opts.Repo, filed.Number))
				}
				message += " (already filed: " + strings.Join(refs, ", ") + ")"
			}
			return report, fmt.Errorf("%s: %w", message, err)
		}
		report.Filed = append(report.Filed, issue)
		created := fmt.Sprintf("%s#%d (%s) was filed for %s", opts.Repo, issue.Number, issue.URL, f.id)
		item, err := g.addFollowUpToProject(ctx, opts.Project.Owner, board.id, node)
		if err != nil {
			return report, fmt.Errorf("%s but adding it to project %s/%d failed: %w", created, opts.Project.Owner, opts.Project.Number, err)
		}
		if err := g.rankFollowUp(ctx, opts.Project.Owner, board, item, rank); err != nil {
			return report, fmt.Errorf("%s but setting %s failed: %w", created, opts.RankField, err)
		}
		board.max = rank
	}
	return report, nil
}

func (g GH) createFollowUp(ctx context.Context, opts FollowUpOptions, f followUp, link string) (FiledFollowUp, string, error) {
	data, err := g.call(ctx, opts.Repo, "api", "-X", "POST", "repos/"+opts.Repo+"/issues",
		"-f", "title="+followUpTitle(f.text), "-f", "body="+f.body(opts.Path, link),
		"-f", "labels[]=metronome", "-f", "labels[]=follow-up", "-f", "assignees[]="+opts.Assignee)
	if err != nil {
		return FiledFollowUp{}, "", err
	}
	var response struct {
		Number  int
		NodeID  string `json:"node_id"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return FiledFollowUp{}, "", err
	}
	if response.Number <= 0 || response.NodeID == "" || response.HTMLURL == "" {
		return FiledFollowUp{}, "", fmt.Errorf("create response lacks the issue number, node ID or HTML URL")
	}
	return FiledFollowUp{ID: f.id, Line: f.line, Number: response.Number, URL: response.HTMLURL}, response.NodeID, nil
}

const projectMaxRankQuery = `query($owner: String!, $number: Int!, $field: String!, $endCursor: String) {
  repositoryOwner(login: $owner) { ... on ProjectV2Owner { projectV2(number: $number) {
    id
    field(name: $field) { __typename ... on ProjectV2Field { id dataType } }
    items(first: 100, after: $endCursor) { pageInfo { hasNextPage endCursor } nodes {
      fieldValueByName(name: $field) { __typename ... on ProjectV2ItemFieldNumberValue { number } }
    } }
  } } }
}`

type followUpBoard struct {
	id, field string
	max       float64
}

func (g GH) followUpProject(ctx context.Context, project Project, field string) (followUpBoard, error) {
	data, err := g.call(ctx, project.Owner, "api", "graphql", "--paginate", "-f", "query="+projectMaxRankQuery,
		"-f", "owner="+project.Owner, "-F", "number="+strconv.Itoa(project.Number), "-f", "field="+field)
	if err != nil {
		return followUpBoard{}, err
	}
	return parseProjectMaxRank(data)
}

func parseProjectMaxRank(data []byte) (followUpBoard, error) {
	var board followUpBoard
	ranked := false
	decoder := json.NewDecoder(bytes.NewReader(data))
	for {
		var response struct {
			Errors []struct{ Message string }
			Data   struct {
				RepositoryOwner struct {
					ProjectV2 *struct {
						ID    string
						Field *struct {
							Typename     string `json:"__typename"`
							ID, DataType string
						}
						Items struct {
							PageInfo struct {
								HasNextPage *bool
								EndCursor   string
							}
							Nodes []*struct {
								FieldValueByName *struct {
									Typename string `json:"__typename"`
									Number   *float64
								}
							}
						}
					}
				}
			}
		}
		if err := decoder.Decode(&response); err != nil {
			return board, fmt.Errorf("project response: %w", err)
		}
		if len(response.Errors) > 0 {
			return board, fmt.Errorf("project: %s", response.Errors[0].Message)
		}
		p := response.Data.RepositoryOwner.ProjectV2
		if p == nil || p.ID == "" || p.Field == nil || p.Field.ID == "" || p.Field.Typename != "ProjectV2Field" || p.Field.DataType != "NUMBER" {
			return board, fmt.Errorf("project or number field not found")
		}
		if board.id != "" && (board.id != p.ID || board.field != p.Field.ID) {
			return board, fmt.Errorf("project or number field changed between pages")
		}
		board.id, board.field = p.ID, p.Field.ID
		page := p.Items.PageInfo
		if p.Items.Nodes == nil || page.HasNextPage == nil || (*page.HasNextPage && page.EndCursor == "") {
			return board, fmt.Errorf("missing project items or page information")
		}
		for _, node := range p.Items.Nodes {
			if node == nil {
				return board, fmt.Errorf("missing project item")
			}
			value := node.FieldValueByName
			if value == nil {
				continue
			}
			if value.Typename != "ProjectV2ItemFieldNumberValue" || value.Number == nil {
				return board, fmt.Errorf("invalid project item rank")
			}
			if !ranked || *value.Number > board.max {
				board.max, ranked = *value.Number, true
			}
		}
		if !*page.HasNextPage {
			break
		}
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return board, fmt.Errorf("unexpected data after final project page")
	}
	return board, nil
}

const addFollowUpMutation = `mutation($project: ID!, $content: ID!) { addProjectV2ItemById(input: {projectId: $project, contentId: $content}) { item { id } } }`

func (g GH) addFollowUpToProject(ctx context.Context, owner, project, node string) (string, error) {
	data, err := g.call(ctx, owner, "api", "graphql", "-f", "query="+addFollowUpMutation, "-f", "project="+project, "-f", "content="+node)
	if err != nil {
		return "", err
	}
	var response struct {
		Errors []struct{ Message string }
		Data   struct {
			AddProjectV2ItemByID struct{ Item struct{ ID string } }
		}
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", err
	}
	if len(response.Errors) > 0 {
		return "", fmt.Errorf("add project item: %s", response.Errors[0].Message)
	}
	id := response.Data.AddProjectV2ItemByID.Item.ID
	if id == "" {
		return "", fmt.Errorf("missing added project item")
	}
	return id, nil
}

const rankFollowUpMutation = `mutation($project: ID!, $item: ID!, $field: ID!) { updateProjectV2ItemFieldValue(input: {projectId: $project, itemId: $item, fieldId: $field, value: {number: %s}}) { projectV2Item { id } } }`

func (g GH) rankFollowUp(ctx context.Context, owner string, board followUpBoard, item string, rank float64) error {
	// gh -F coerces integers, but sends fractional values as strings. Use a numeric GraphQL literal.
	value := strconv.FormatFloat(rank, 'g', -1, 64)
	if !strings.ContainsAny(value, ".eE") {
		value += ".0"
	}
	query := fmt.Sprintf(rankFollowUpMutation, value)
	data, err := g.call(ctx, owner, "api", "graphql", "-f", "query="+query, "-f", "project="+board.id, "-f", "item="+item, "-f", "field="+board.field)
	if err != nil {
		return err
	}
	var response struct {
		Errors []struct{ Message string }
		Data   struct {
			UpdateProjectV2ItemFieldValue struct{ ProjectV2Item struct{ ID string } }
		}
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return err
	}
	if len(response.Errors) > 0 {
		return fmt.Errorf("set rank: %s", response.Errors[0].Message)
	}
	if response.Data.UpdateProjectV2ItemFieldValue.ProjectV2Item.ID != item {
		return fmt.Errorf("missing updated project item")
	}
	return nil
}

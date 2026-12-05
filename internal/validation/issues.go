package validation

import (
	"fmt"
	"strings"
)

type Issue struct {
	Path string
	Err  error
	Safe string
}

type Issues struct {
	All    bool
	List   []Issue
	parent *Issues
	path   string
	label  string
}

func (issues *Issues) Scope(path, label string) *Issues {
	return &Issues{All: issues.All, parent: issues, path: path, label: label}
}

func (issues *Issues) Stopped() bool { return !issues.All && issues.First() != nil }

func (issues *Issues) Count() int {
	if issues.parent != nil {
		return issues.parent.Count()
	}
	return len(issues.List)
}

func (issues *Issues) Add(path string, err error, safe ...string) bool {
	if err == nil {
		return false
	}
	if issues.parent != nil {
		if issues.label != "" {
			if len(safe) == 0 {
				safe = []string{err.Error()}
			}
			err = fmt.Errorf("%s: %w", issues.label, err)
		}
		if path == "" {
			path = issues.path
		} else {
			path = Path(issues.path, path)
		}
		return issues.parent.Add(path, err, safe...)
	}
	issue := Issue{Path: path, Err: err}
	if len(safe) > 0 {
		issue.Safe = safe[0]
	}
	for _, previous := range issues.List {
		if previous.Path == path && previous.Err.Error() == err.Error() {
			return !issues.All
		}
	}
	issues.List = append(issues.List, issue)
	return !issues.All
}

func (issues *Issues) First() error {
	if issues.parent != nil {
		return issues.parent.First()
	}
	if len(issues.List) != 0 {
		return issues.List[0].Err
	}
	return nil
}

func Path(parent string, fields ...any) string {
	var path strings.Builder
	path.WriteString(parent)
	for _, field := range fields {
		if path.Len() != 0 {
			path.WriteByte('.')
		}
		fmt.Fprint(&path, field)
	}
	return path.String()
}

package flow

import (
	"context"
	"slices"
	"sort"
	"strings"
)

type workstreamGroups struct {
	Workstream string   `json:"workstream"`
	Groups     []string `json:"groups"`
}

func NormaliseGroup(group string) (string, error) {
	normal := strings.ToLower(group)
	if !ValidWorkstreamName(normal) {
		return "", fail(CodeInvalid, "invalid group %q", group)
	}
	return normal, nil
}

func NormaliseGroups(groups []string) ([]string, error) {
	var normal []string
	for _, group := range groups {
		value, err := NormaliseGroup(group)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(normal, value) {
			normal = append(normal, value)
		}
	}
	if len(normal) > 50 {
		return nil, fail(CodeInvalid, "at most 50 groups")
	}
	sort.Strings(normal)
	return normal, nil
}

func (e *Engine) SetWorkstreamGroups(ctx context.Context, actor, requestID, workstream string, groups []string) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		normal, err := NormaliseGroups(groups)
		if err != nil {
			return err
		}
		if !slices.Equal(ws.Groups, normal) {
			d.emit(EvWorkstreamGroupsSet, workstreamGroups{Workstream: workstream, Groups: normal})
		}
		return nil
	})
}

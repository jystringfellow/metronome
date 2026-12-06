package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

type teamDeliveryReport struct {
	delivered     map[string]string // ID to optional first thread
	gaps, retries map[string]string
}

// teamReportObject keeps duplicate keys visible rather than letting Unmarshal
// silently replace them. Report objects use exact, case-sensitive field names.
func teamReportObject(body []byte) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		token, err = dec.Token()
		name, ok := token.(string)
		if err != nil || !ok || fields[name] != nil {
			return nil, false
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return nil, false
		}
		fields[name] = raw
	}
	if token, err = dec.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err = dec.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}

func parseTeamDeliveryReport(body []byte, issued map[string]bool, version int) (teamDeliveryReport, bool) {
	invalid := teamDeliveryReport{}
	if len(body) >= maxNotifyReport || !utf8.Valid(body) || (version != 1 && version != 2) {
		return invalid, false
	}
	fields, ok := teamReportObject(body)
	var entries []json.RawMessage
	if !ok || len(fields) != 1 || json.Unmarshal(fields["delivered"], &entries) != nil || entries == nil {
		return invalid, false
	}
	result := teamDeliveryReport{map[string]string{}, map[string]string{}, map[string]string{}}
	seen := map[string]bool{}
	for _, entry := range entries {
		var id string
		var thread, gap, retry string
		if len(entry) > 0 && entry[0] == '"' {
			if version != 1 || json.Unmarshal(entry, &id) != nil {
				return invalid, false
			}
		} else {
			fields, ok = teamReportObject(entry)
			if !ok || json.Unmarshal(fields["id"], &id) != nil {
				return invalid, false
			}
			if fields["gap"] != nil || fields["retry"] != nil {
				gap, retry, ok = instance.DecodeTeamOutcome(entry, "id")
				if !ok {
					return invalid, false
				}
			} else {
				if version != 2 || len(fields) < 1 || len(fields) > 2 {
					return invalid, false
				}
				if raw := fields["thread"]; raw != nil {
					if thread, ok = flow.DecodeTeamThread(raw); !ok {
						return invalid, false
					}
				} else if len(fields) != 1 {
					return invalid, false
				}
			}
		}
		if !issued[id] || seen[id] {
			return invalid, false
		}
		seen[id] = true
		switch {
		case gap != "":
			result.gaps[id] = gap
		case retry != "":
			result.retries[id] = retry
		default:
			result.delivered[id] = thread
		}
	}
	if len(seen) != len(issued) {
		return invalid, false
	}
	return result, true
}

func runTeamDelivery(ctx context.Context, local *app, base []string, notify *instance.TeamNotify, batch teamNoticeBatch, issued map[string]bool) (teamDeliveryReport, *string, error, error) {
	var report teamDeliveryReport
	var response api.TeamNotifyStateResponse
	if err := local.client.Get(ctx, teamNotifyPath+"/state", &response); err != nil {
		return report, nil, nil, teamDeliveryErrors.input
	}
	state := noticeStateFile{initial: response.State, local: local}
	version := 1
	if notify.ThreadReports() {
		version = 2
	}
	err := runReportWithStart(ctx, base, notify.Command, "METRONOME_TEAM_NOTICES", "notices.json", batch, nil, teamDeliveryErrors, func(body []byte) bool {
		var ok bool
		report, ok = parseTeamDeliveryReport(body, issued, version)
		return ok
	}, nil, &state)
	return report, state.value, state.refusal, err
}

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPrepareDropSliceRefusals(t *testing.T) {
	for _, variant := range []string{"empty", "unknown", "merged", "dropped", "amend"} {
		t.Run(variant, func(t *testing.T) {
			var reads int
			board := api.Board{Items: []flow.Item{{ID: "I1"}}, Slices: []flow.Slice{{ID: "I1.1", ItemID: "I1", Status: flow.SliceQueued}}}
			switch variant {
			case "merged":
				board.Slices[0].Status = flow.SliceMerged
			case "dropped":
				board.Slices[0].Status = flow.SliceDropped
			case "amend":
				board.Slices[0].AmendHold = true
			}
			client := api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
				reads++
				if req.Method != "GET" {
					t.Error("unexpected write")
				}
				data, _ := json.Marshal(board)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})}}
			id := "I1.1"
			if variant == "empty" {
				id = " "
			}
			if variant == "unknown" {
				id = "I2.1"
			}
			if _, err := prepareDropSlice(t.Context(), client, "pat", dropSliceInput{SliceID: id}); err == nil {
				t.Fatal("accepted", variant)
			}
			if variant == "empty" && reads != 0 {
				t.Fatal(reads)
			}
		})
	}
}

func TestRemoteSliceDropUncollected(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{true: "late submit", false: "already closed"}[late], func(t *testing.T) {
			var posts int
			var output bytes.Buffer
			client := &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method == "POST" {
					posts++
					return closedHeartbeatResponse(flow.CloseSliceDropped), nil
				}
				return closedRunResponse(flow.CloseSliceDropped), nil
			})}}
			a := app{client: client, now: time.Now, out: io.Discard, errOut: &output}
			b := serverClosureBrief("execute")
			var result runResult
			var err error
			if late {
				err = a.closeAfterExit(t.Context(), b, "example", "example/branch", "", b.Claim.LeaseUntil, nil, &result, "T1")
			} else {
				err = a.remoteAlreadyClosed(t.Context(), b, "example", "T1", "", renewal{}, nil)
			}
			if err == nil || !strings.Contains(output.String(), `result from remote task "T1" was not collected: run slice_dropped`) || result.action != "" || result.branch != "" || posts != map[bool]int{true: 1, false: 0}[late] {
				t.Fatal(err, output.String(), result, posts)
			}
		})
	}
}

package ado

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestPinnedAZVersions(t *testing.T) {
	if AzureCLIVersion != "2.93.0" || AzureDevOpsExtensionVersion != "1.0.12" {
		t.Fatal(AzureCLIVersion, AzureDevOpsExtensionVersion)
	}
}

func TestWorkItemRouteSelectsByIDLocation(t *testing.T) {
	got := strings.Join(workItemRoute(101), " ")
	if got != "id=101 type=/../101" {
		t.Fatal(got)
	}
}

func TestPatchReportsAZErrorWhenAZFailsBeforeAnyRequest(t *testing.T) {
	stderr := "DEBUG: cli.knack.cli: Command arguments\nTraceback (most recent call last):\nKeyError: 'type'\nERROR: The command failed with an unexpected error. Here is the traceback:\nKeyError: 'type'\n"
	az := AZ{}
	// A raw ExitError carries no Detail; the classified error runAZ returns does.
	az.Run = func(context.Context, ...string) ([]byte, error) {
		status, kind := classifyAZFailure([]byte(stderr))
		return nil, newAZFailureDetail(1, status, kind, []byte(stderr))
	}
	_, err := az.patch(t.Context(), PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}, WorkItem{ID: 101, Rev: 3}, []patchOp{{"add", "/fields/System.State", "Done"}}, "")
	var exit *azExitError
	if !errors.As(err, &exit) || exit.StatusCode != 0 || !strings.Contains(err.Error(), "KeyError: 'type'") ||
		!strings.Contains(err.Error(), "before the update reached Azure DevOps") ||
		strings.Contains(err.Error(), "may have changed") || strings.Contains(err.Error(), "may not be valid") || conflictStatus(err) {
		t.Fatalf("%#v %v", exit, err)
	}
}

func TestPatchKeepsStaleRevisionWordingAndConflictForHTTPFailures(t *testing.T) {
	for status, conflict := range map[string]bool{"412": true, "409": true, "400": false} {
		stderr := "DEBUG: urllib3.connectionpool: https://dev.azure.com:443 \"PATCH /example/acme/_apis/wit/workItems/101 HTTP/1.1\" " + status + " 117\nERROR: Revision mismatch\n"
		az := AZ{Run: func(context.Context, ...string) ([]byte, error) {
			code, kind := classifyAZFailure([]byte(stderr))
			return nil, newAZFailureDetail(1, code, kind, []byte(stderr))
		}}
		_, err := az.patch(t.Context(), PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}, WorkItem{ID: 101, Rev: 3}, []patchOp{{"add", "/fields/System.State", "Done"}}, "")
		if err == nil || conflictStatus(err) != conflict || !strings.Contains(err.Error(), "may have changed since it was read") || strings.Contains(err.Error(), "before the update reached") {
			t.Fatal(status, conflict, err)
		}
	}
}

func TestAZErrorDetailIsBoundedAndRedacted(t *testing.T) {
	t.Setenv("AZURE_DEVOPS_EXT_PAT", "pat-sentinel")
	got := azErrorDetail([]byte("ERROR: bad pat-sentinel value\n"))
	if got != "ERROR: bad *** value" {
		t.Fatal(got)
	}
	if got := azErrorDetail([]byte("ERROR: " + strings.Repeat("x", 1000))); len(got) > 310 {
		t.Fatal(len(got))
	}
}

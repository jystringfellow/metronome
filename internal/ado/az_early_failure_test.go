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

func TestPatchReportsAZErrorWithoutClaimingWhenUnclassified(t *testing.T) {
	stderr := "DEBUG: cli.knack.cli: Command arguments\nTraceback (most recent call last):\nKeyError: 'type'\nERROR: The command failed with an unexpected error. Here is the traceback:\nKeyError: 'type'\n"
	az := AZ{}
	// A raw ExitError carries no Detail; the classified error runAZ returns does.
	az.Run = func(context.Context, ...string) ([]byte, error) {
		status, kind := classifyAZFailure([]byte(stderr))
		return nil, newAZFailureDetail(1, status, kind, []byte(stderr))
	}
	_, err := az.patch(t.Context(), PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}, WorkItem{ID: 101, Rev: 3}, []patchOp{{"add", "/fields/System.State", "Done"}}, "")
	var exit *azExitError
	if !errors.As(err, &exit) || exit.StatusCode != 0 || exit.Kind != "" || !strings.Contains(err.Error(), "KeyError: 'type'") ||
		!strings.Contains(err.Error(), "az failed without reporting an HTTP status") || strings.Contains(err.Error(), "before") ||
		strings.Contains(err.Error(), "may have changed") || strings.Contains(err.Error(), "may not be valid") || conflictStatus(err) {
		t.Fatalf("%#v %v", exit, err)
	}
}

func TestPatchSaysBeforeSendingOnlyForPreRequestFailures(t *testing.T) {
	stderr := "DEBUG: cli.knack.cli: Command arguments\nERROR: TF400813: The user is not authorized\n"
	az := AZ{Run: func(context.Context, ...string) ([]byte, error) {
		status, kind := classifyAZFailure([]byte(stderr))
		return nil, newAZFailureDetail(1, status, kind, []byte(stderr))
	}}
	_, err := az.patch(t.Context(), PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}, WorkItem{ID: 101, Rev: 3}, []patchOp{{"add", "/fields/System.State", "Done"}}, "")
	var exit *azExitError
	if !errors.As(err, &exit) || exit.Kind != azLoginRequired || !strings.Contains(err.Error(), "before sending the update to Azure DevOps") || strings.Contains(err.Error(), "may have changed") {
		t.Fatal(err)
	}
	az = AZ{Run: func(context.Context, ...string) ([]byte, error) { return nil, newAZFailure(-1, 0, azUnavailable) }}
	_, err = az.patch(t.Context(), PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}, WorkItem{ID: 101, Rev: 3}, []patchOp{{"add", "/fields/System.State", "Done"}}, "")
	if err == nil || !strings.Contains(err.Error(), "before sending the update to Azure DevOps") {
		t.Fatal(err)
	}
}

func TestPatchDoesNotClaimBeforeSendingForNetworkFailures(t *testing.T) {
	// A reset connection can follow a PATCH Azure DevOps already applied.
	for _, line := range []string{
		"ERROR: HTTPSConnectionPool: Max retries exceeded with url: /_apis (Caused by NameResolutionError)",
		"ERROR: ('Connection aborted.', ConnectionResetError(104, 'Connection reset by peer'))",
	} {
		stderr := "DEBUG: cli.knack.cli: Command arguments\n" + line + "\n"
		az := AZ{Run: func(context.Context, ...string) ([]byte, error) {
			status, kind := classifyAZFailure([]byte(stderr))
			return nil, newAZFailureDetail(1, status, kind, []byte(stderr))
		}}
		_, err := az.patch(t.Context(), PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}, WorkItem{ID: 101, Rev: 3}, []patchOp{{"add", "/fields/System.State", "Done"}}, "")
		var exit *azExitError
		if !errors.As(err, &exit) || exit.Kind != azNetwork || !strings.Contains(err.Error(), "az failed without reporting an HTTP status") ||
			strings.Contains(err.Error(), "before sending") || strings.Contains(err.Error(), "may have changed") || strings.Contains(err.Error(), "may not be valid") {
			t.Fatal(line, err)
		}
	}
}

func TestPatchUsesNeutralWordingWhenStatuslessFailureHasNoDetail(t *testing.T) {
	for name, stderr := range map[string]string{
		"killed mid-run": "DEBUG: cli.knack.cli: Command arguments\n",
		"bare ERROR":     "DEBUG: cli.knack.cli: Command arguments\nERROR:\n",
	} {
		az := AZ{Run: func(context.Context, ...string) ([]byte, error) {
			status, kind := classifyAZFailure([]byte(stderr))
			return nil, newAZFailureDetail(1, status, kind, []byte(stderr))
		}}
		_, err := az.patch(t.Context(), PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}, WorkItem{ID: 101, Rev: 3}, []patchOp{{"add", "/fields/System.State", "Done"}}, "")
		var exit *azExitError
		if !errors.As(err, &exit) || exit.StatusCode != 0 || exit.Kind != "" || exit.Detail != "" ||
			!strings.Contains(err.Error(), "az failed without reporting an HTTP status") || strings.Contains(err.Error(), "may have changed") ||
			strings.Contains(err.Error(), "may not be valid") || conflictStatus(err) {
			t.Fatalf("%s: %#v %v", name, exit, err)
		}
	}
}

func TestAZErrorDetailIgnoresHandledTracebackBeforeFinalError(t *testing.T) {
	const probe = "DEBUG: cli.knack.cli: Command arguments\nTraceback (most recent call last):\nknack.util.CLIError: Please run 'az login' to setup account.\n"
	for name, stderr := range map[string]string{
		"killed mid-run": probe,
		"bare ERROR":     probe + "ERROR:\n",
	} {
		if got := azErrorDetail([]byte(stderr)); got != "" {
			t.Fatalf("%s: %q", name, got)
		}
	}
}

// The final report's shape is az 2.93.0's: a generic ERROR line, the exception's ERROR line, and the
// command data logger repeating it, each followed by its traceback.
func TestAZErrorDetailReadsWholeFinalErrorReport(t *testing.T) {
	const tb = "Traceback (most recent call last):\n  File \"client.py\", line 116, in _create_request_message\nKeyError: 'type'\n"
	stderr := "DEBUG: cli.knack.cli: Command arguments\nTraceback (most recent call last):\nknack.util.CLIError: Please run 'az login' to setup account.\n" +
		"DEBUG: cli.azure.cli.core.azclierror: " + tb + "\n" +
		"ERROR: cli.azure.cli.core.azclierror: The command failed with an unexpected error. Here is the traceback:\n" +
		"ERROR: az_command_data_logger: The command failed with an unexpected error. Here is the traceback:\n" +
		"ERROR: cli.azure.cli.core.azclierror: 'type'\n" + tb +
		"ERROR: az_command_data_logger: 'type'\n" + tb +
		"To check existing issues, please visit: https://github.com/Azure/azure-cli/issues\n" +
		"DEBUG: cli.knack.cli: Event: Cli.PostExecute\nINFO: az_command_data_logger: exit code: 1\n"
	if got := azErrorDetail([]byte(stderr)); got != "KeyError: 'type'" {
		t.Fatal(got)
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
		if err == nil || conflictStatus(err) != conflict || !strings.Contains(err.Error(), "may have changed since it was read") || strings.Contains(err.Error(), "before sending") || strings.Contains(err.Error(), "without reporting") {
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

func TestAZErrorDetailRedactsCredentials(t *testing.T) {
	for in, leak := range map[string]string{
		"ERROR: cannot reach https://user:hunter2@dev.azure.com/example":                     "hunter2",
		"ERROR: rejected Authorization: Basic dXNlcjpodW50ZXIy":                              "dXNlcjpodW50ZXIy",
		"ERROR: bad request ?token=abc123secret&x=1":                                         "abc123secret",
		"ERROR: TF400813: PAT 4x7kq2mzr9p3vy6wb8nd5tcj2hl7fs1gx0ae3iu6oq9rz4kp2mwa rejected": "4x7kq2mzr9p3vy6wb8nd5tcj2hl7fs1gx0ae3iu6oq9rz4kp2mwa",
	} {
		if got := azErrorDetail([]byte(in)); strings.Contains(got, leak) || !strings.Contains(got, "***") {
			t.Fatal(in, got)
		}
	}
	if got := azErrorDetail([]byte("WorkItemFieldInvalidNotInListException: KeyError: 'type'")); strings.Contains(got, "***") {
		t.Fatal(got)
	}
}

func TestDebugLogBodiesDoNotChangeHTTPStatus(t *testing.T) {
	const location = "DEBUG: urllib3.connectionpool: https://dev.azure.com:443 \"OPTIONS /example/_apis/wit HTTP/1.1\" 200 None\n"
	bodies := "DEBUG: msrest.http_logger: Request body:\n" +
		"DEBUG: msrest.http_logger: [{\"op\":\"add\",\"path\":\"/fields/System.Title\",\"value\":\"Fix HTTP 500 handling (404) Not Found, status code: 403\"}]\n" +
		"DEBUG: msrest.http_logger: Response content:\n" +
		"DEBUG: msrest.http_logger: {\"message\":\"see HTTP 404 and Response status: 429\"}\n"
	for _, tc := range []struct {
		name, stderr string
		want         int
	}{
		{"bodies only", location + bodies + "ERROR: The command failed\n", 0},
		{"genuine 412", location + bodies + "DEBUG: urllib3.connectionpool: https://dev.azure.com:443 \"PATCH /example/acme/_apis/wit/workitems/101?api-version=7.1 HTTP/1.1\" 412 None\nDEBUG: msrest.http_logger: Response status: 412\nERROR: Revision mismatch\n", 412},
		{"genuine 409", location + bodies + "DEBUG: urllib3.connectionpool: https://dev.azure.com:443 \"PATCH /example/acme/_apis/wit/workitems/101 HTTP/1.1\" 409 117\nERROR: conflict\n", 409},
		{"phrase on status line", location + bodies + "DEBUG: msrest.http_logger: Response status: Precondition Failed\nERROR: x\n", 412},
		{"body on create POST", location + bodies + "DEBUG: urllib3.connectionpool: https://dev.azure.com:443 \"POST /example/acme/_apis/wit/workitems/$Task HTTP/1.1\" 200 None\nERROR: unexpected\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, kind := classifyAZFailure([]byte(tc.stderr)); got != tc.want || kind != "" {
				t.Fatal(got, kind)
			}
		})
	}
	stderr := location + bodies + "DEBUG: urllib3.connectionpool: https://dev.azure.com:443 \"PATCH /example/acme/_apis/wit/workItems/101 HTTP/1.1\" 412 None\nERROR: Revision mismatch\n"
	az := AZ{Run: func(context.Context, ...string) ([]byte, error) {
		code, kind := classifyAZFailure([]byte(stderr))
		return nil, newAZFailureDetail(1, code, kind, []byte(stderr))
	}}
	_, err := az.patch(t.Context(), PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}, WorkItem{ID: 101, Rev: 3}, []patchOp{{"add", "/fields/System.State", "Done"}}, "")
	var exit *azExitError
	if !errors.As(err, &exit) || exit.StatusCode != 412 || !conflictStatus(err) || exit.Detail != "" {
		t.Fatal(err)
	}
}

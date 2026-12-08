package cli

import (
	"context"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func (a *app) repo(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "rename" {
		return usagef("usage: repo rename [--json] FROM TO")
	}
	fs := newFlags("repo rename")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parse(fs, args[1:], 2); err != nil {
		return err
	}
	req := api.RepoRenameRequest{From: fs.Arg(0), To: fs.Arg(1)}
	if !*asJSON {
		return a.post(ctx, "/v1/repos/rename", req)
	}
	var result flow.Result
	if err := a.client.Post(ctx, "/v1/repos/rename", a.requestID, req, &result); err != nil {
		return err
	}
	return writeJSON(a.out, result)
}

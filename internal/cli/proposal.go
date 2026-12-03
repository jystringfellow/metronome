package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"

	"github.com/jystringfellow/metronome/internal/flow"
)

const proposalPath = "/v1/proposals"

func (a *app) proposal(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("usage: proposal answer|approve-plan|list|show|confirm|decline|withdraw")
	}
	command, args := args[0], args[1:]
	switch command {
	case "answer", "approve-plan":
		return a.createProposal(ctx, command, args)
	case "list":
		fs := newFlags("proposal list")
		all := fs.Bool("all", false, "include proposals where you are not a party (operator only)")
		if err := parse(fs, args, 0); err != nil {
			return err
		}
		path := proposalPath
		if *all {
			path += "?all=1"
		}
		var proposals []flow.Proposal
		if err := a.client.Get(ctx, path, &proposals); err != nil {
			return err
		}
		for _, p := range proposals {
			a.printProposal(p)
		}
		return nil
	case "show", "confirm", "decline", "withdraw":
		return a.proposalByID(ctx, command, args)
	default:
		return usagef("unknown proposal command %q", command)
	}
}

func (a *app) createProposal(ctx context.Context, command string, args []string) error {
	fs := newFlags("proposal " + command)
	note := fs.String("note", "", "explanation for the addressee")
	var req flow.ProposalRequest
	if command == "answer" {
		if len(args) < 2 {
			return usagef("usage: proposal answer FLAG TEXT [--note TEXT]")
		}
		if err := parse(fs, args[2:], 0); err != nil {
			return err
		}
		req.Kind, req.FlagID = flow.ProposalAnswer, args[0]
		req.Args, _ = json.Marshal(map[string]string{"answer": args[1]})
	} else {
		tier := fs.Int("tier", 0, "confirmed tier (default: the predicted tier)")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		req.Kind, req.ItemID = flow.ProposalPlanApprove, fs.Arg(0)
		req.Args = json.RawMessage(`{}`)
		fs.Visit(func(option *flag.Flag) {
			if option.Name == "tier" {
				req.Args, _ = json.Marshal(map[string]int{"tier": *tier})
			}
		})
	}
	req.Note = *note
	var res flow.Result
	if err := a.client.Post(ctx, proposalPath, a.requestID, req, &res); err != nil {
		return err
	}
	fmt.Fprintln(a.out, sourceMetadata(res.ProposalID))
	return nil
}

func (a *app) proposalByID(ctx context.Context, command string, args []string) error {
	fs := newFlags("proposal " + command)
	var reason *string
	if command == "decline" || command == "withdraw" {
		reason = fs.String("reason", "", "why the proposal was closed")
	}
	if err := parse(fs, args, 1); err != nil {
		return err
	}
	path := proposalPath + "/" + url.PathEscape(fs.Arg(0))
	var body any
	if reason != nil {
		body = map[string]string{"reason": *reason}
	} else {
		var p flow.Proposal
		if err := a.client.Get(ctx, path, &p); err != nil {
			return err
		}
		a.printProposal(p)
		if command == "show" {
			return nil
		}
	}
	var res flow.Result
	if err := a.client.Post(ctx, path+"/"+command, a.requestID, body, &res); err != nil {
		return err
	}
	if res.Duplicate {
		fmt.Fprintln(a.out, "already recorded; nothing changed")
	}
	for _, ev := range res.Events {
		fmt.Fprintf(a.out, "%d\t%s\n", ev.Seq, sourceMetadata(ev.Type))
	}
	return nil
}

func (a *app) printProposal(p flow.Proposal) {
	fmt.Fprintf(a.out, "%s\t%s\t%s\n", sourceMetadata(p.ID), sourceMetadata(p.Kind), sourceMetadata(p.Status))
	fmt.Fprintf(a.out, "proposer: %s (%s %s)\n", sourceMetadata(p.Proposer.Actor), sourceMetadata(p.Proposer.Issuer), sourceMetadata(p.Proposer.Subject))
	fmt.Fprintf(a.out, "addressee: %s; item: %s; flag: %s\n", sourceMetadata(p.Addressee), sourceMetadata(p.ItemID), sourceMetadata(p.FlagID))
	if p.Redacted {
		fmt.Fprintln(a.out, "arguments redacted")
		return
	}
	var args struct {
		Answer string `json:"answer"`
		Tier   *int   `json:"tier"`
	}
	if json.Unmarshal(p.Args, &args) == nil {
		if p.Kind == flow.ProposalAnswer {
			fmt.Fprintln(a.out, "answer:", sourceMetadata(args.Answer))
		} else if args.Tier != nil {
			fmt.Fprintln(a.out, "tier:", *args.Tier)
		}
	}
	if p.Note != "" {
		fmt.Fprintln(a.out, "note:", sourceMetadata(p.Note))
	}
	if p.Reason != "" {
		fmt.Fprintln(a.out, "reason:", sourceMetadata(p.Reason))
	}
}

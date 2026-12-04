package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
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
			printProposal(a.out, p)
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
	var yes bool
	if command == "confirm" {
		fs.BoolVar(&yes, "yes", false, "confirm without prompting")
	}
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
		if command == "show" {
			printProposal(a.out, p)
			return nil
		}
		if err := a.reviewProposal(ctx, p, yes); err != nil {
			return err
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

func (a *app) reviewProposal(ctx context.Context, p flow.Proposal, yes bool) error {
	id := sourceMetadata(p.ID)
	if p.Redacted {
		return fmt.Errorf("proposal %s is redacted; only the addressee can confirm it", id)
	}
	var ask *flow.Flag
	var item *flow.Item
	if p.Status == "pending" {
		var board api.Board
		if err := a.client.Get(ctx, "/v1/board", &board); err != nil {
			return err
		}
		switch p.Kind {
		case flow.ProposalAnswer:
			index := slices.IndexFunc(board.Flags, func(flag flow.Flag) bool { return flag.ID == p.FlagID && !flag.Closed })
			if index < 0 {
				return fmt.Errorf("the pinned ask %s is not open on the board; nothing was confirmed", sourceMetadata(p.FlagID))
			}
			ask = &board.Flags[index]
		case flow.ProposalPlanApprove:
			item = boardItem(board, p.ItemID)
			if item == nil {
				return fmt.Errorf("item %s is not on the board for pinned plan revision %d; nothing was confirmed", sourceMetadata(p.ItemID), p.PlanSeq)
			}
			if len(item.Proposal) == 0 || item.ProposalRevision != p.PlanSeq {
				return fmt.Errorf("item %s does not show pinned plan revision %d (board revision %d); nothing was confirmed", sourceMetadata(p.ItemID), p.PlanSeq, item.ProposalRevision)
			}
		default:
			return fmt.Errorf("cannot preview proposal kind %q", sourceMetadata(p.Kind))
		}
	}
	if yes {
		writeConfirmPreview(a.out, p, ask, item)
		return nil
	}
	if !a.terminal() {
		return usagef("no terminal to confirm on; review with show and rerun with --yes")
	}
	writeConfirmPreview(a.errOut, p, ask, item)
	fmt.Fprintf(a.errOut, "Confirm proposal %s? [y/N] ", id)
	line, err := bufio.NewReader(a.stdin).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	if err != nil || (answer != "y" && answer != "yes") {
		return fmt.Errorf("proposal %s not confirmed", id)
	}
	return nil
}

func writeConfirmPreview(w io.Writer, p flow.Proposal, ask *flow.Flag, item *flow.Item) {
	printProposal(w, p)
	switch p.Kind {
	case flow.ProposalAnswer:
		if ask == nil {
			fmt.Fprintln(w, "pinned ask no longer available")
			return
		}
		fmt.Fprintln(w, "question:", sourceMetadata(ask.Question))
	case flow.ProposalPlanApprove:
		if item == nil {
			fmt.Fprintln(w, "pinned plan no longer available")
			return
		}
		fmt.Fprintf(w, "item: %s (%s)\n", sourceMetadata(item.Title), sourceMetadata(item.ID))
		for index, spec := range item.Proposal {
			fmt.Fprintf(w, "slice %d: %s\n  repo: %s\n  criteria:\n", index+1, sourceMetadata(spec.Title), sourceMetadata(spec.Repo))
			for _, criterion := range spec.Criteria {
				fmt.Fprintln(w, "  -", sourceMetadata(criterion))
			}
			fmt.Fprintln(w, "  notes:", sourceMetadata(spec.Notes))
			fmt.Fprintln(w, "  approvers:", sourceMetadata(strings.Join(spec.Approvers, ", ")))
			fmt.Fprintln(w, "  after:", spec.After)
			fmt.Fprintln(w, "  after items:", sourceMetadata(strings.Join(spec.AfterItems, ", ")))
		}
		for index, decision := range item.ProposalDecisions {
			fmt.Fprintf(w, "decision %d: %s\n  assumed answer: %s\n", index+1, sourceMetadata(decision.Question), sourceMetadata(decision.Assumed))
		}
	}
}

func printProposal(w io.Writer, p flow.Proposal) {
	status := sourceMetadata(p.Status)
	if p.Status == "stale" && p.StaleReason != "" {
		reason := sourceMetadata(p.StaleReason)
		if p.StaleReason == flow.ProposalStaleTimedOut {
			reason = "timed out"
		}
		status += " (" + reason + ")"
	}
	fmt.Fprintf(w, "%s\t%s\t%s\n", sourceMetadata(p.ID), sourceMetadata(p.Kind), status)
	fmt.Fprintf(w, "proposer: %s (%s %s)\n", sourceMetadata(p.Proposer.Actor), sourceMetadata(p.Proposer.Issuer), sourceMetadata(p.Proposer.Subject))
	fmt.Fprintf(w, "addressee: %s; item: %s; flag: %s\n", sourceMetadata(p.Addressee), sourceMetadata(p.ItemID), sourceMetadata(p.FlagID))
	if p.Kind == flow.ProposalPlanApprove && p.PlanSeq > 0 {
		fmt.Fprintln(w, "revision:", p.PlanSeq)
	}
	if p.Redacted {
		fmt.Fprintln(w, "arguments redacted")
		return
	}
	var args struct {
		Answer string `json:"answer"`
		Tier   *int   `json:"tier"`
	}
	if json.Unmarshal(p.Args, &args) == nil {
		if p.Kind == flow.ProposalAnswer {
			fmt.Fprintln(w, "answer:", sourceMetadata(args.Answer))
		} else if args.Tier != nil {
			fmt.Fprintln(w, "tier:", *args.Tier)
		}
	}
	if p.Note != "" {
		fmt.Fprintln(w, "note:", sourceMetadata(p.Note))
	}
	if p.Reason != "" {
		fmt.Fprintln(w, "reason:", sourceMetadata(p.Reason))
	}
}

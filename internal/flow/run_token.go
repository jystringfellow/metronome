package flow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

const RunTokenPrefix = "mrt_"

var runTokenPattern = regexp.MustCompile(regexp.QuoteMeta(RunTokenPrefix) + `[A-Za-z0-9]+_[A-Za-z0-9_-]{43}`)

func HoldsRunToken(value string) bool { return runTokenPattern.MatchString(value) }

func RedactRunTokens(value string) string {
	return runTokenPattern.ReplaceAllString(value, "[redacted]")
}

type runTokenIssued struct {
	RunID     string `json:"run_id"`
	TokenHash string `json:"token_hash"`
}

type RunGrant struct {
	RunID string
	Actor string
	Auth  EventAuth
	hash  string
}

type runGrantKey struct{}

func WithRunGrant(ctx context.Context, grant RunGrant) context.Context {
	ctx = context.WithValue(ctx, authContextKey{}, &grant.Auth)
	return context.WithValue(ctx, runGrantKey{}, grant)
}

func runTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (d *decider) issueRunToken(runID string) string {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		panic(err)
	}
	d.runToken = RunTokenPrefix + runID + "_" + base64.RawURLEncoding.EncodeToString(secret[:])
	return runTokenHash(d.runToken)
}

func matchesRunToken(run *Run, hash string) bool {
	return run != nil && len(hash) == sha256.Size*2 && subtle.ConstantTimeCompare([]byte(run.TokenHash), []byte(hash)) == 1
}

func runTokenLifetimeError(run *Run, now time.Time) error {
	if run.Closed {
		return fail(CodeUnauthenticated, "invalid run token: run %s is closed", run.ID)
	}
	if !now.Before(run.LeaseUntil) {
		return fail(CodeUnauthenticated, "invalid run token: run %s's lease has expired", run.ID)
	}
	return nil
}

func (e *Engine) RunGrant(token string) (RunGrant, error) {
	return e.runGrant(token, "", "")
}

func (e *Engine) RunGrantForCommand(token, runID, requestID string) (RunGrant, error) {
	return e.runGrant(token, runID, requestID)
}

func (e *Engine) runGrant(token, commandRunID, requestID string) (RunGrant, error) {
	rest, prefix := strings.CutPrefix(token, RunTokenPrefix)
	runID, secret, sep := strings.Cut(rest, "_")
	if !prefix || !sep || len(secret) != base64.RawURLEncoding.EncodedLen(32) {
		return RunGrant{}, fail(CodeUnauthenticated, "invalid run token")
	}
	hash := runTokenHash(token)
	e.mu.Lock()
	defer e.mu.Unlock()
	run := e.state.Runs[runID]
	if !matchesRunToken(run, hash) {
		return RunGrant{}, fail(CodeUnauthenticated, "invalid run token")
	}
	grant := RunGrant{RunID: runID, Actor: run.Claimant, hash: hash}
	if run.ClaimAuth != nil {
		grant.Auth = *run.ClaimAuth
	}
	grant.Auth.RunToken = hash[:16]
	if err := runTokenLifetimeError(run, e.clock()); err != nil {
		i, found := e.requestStart(requestID)
		if commandRunID != runID || !found || !grant.ownsEvent(e.events[i]) {
			return RunGrant{}, err
		}
	}
	return grant, nil
}

func (g RunGrant) ownsEvent(ev Event) bool {
	return ev.Actor == g.Actor && ev.Auth != nil && *ev.Auth == g.Auth
}

func sameClaimIdentity(left, right *EventAuth) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func claimEventRun(ev Event, ref *DispatcherRef, actor string, auth *EventAuth, eventType string) (string, error) {
	if ev.Type != eventType || ev.Actor != actor || !sameClaimIdentity(ev.Auth, auth) {
		return "", nil
	}
	var claim struct {
		RunID      string         `json:"run_id"`
		Dispatcher *DispatcherRef `json:"dispatcher"`
	}
	if err := json.Unmarshal(ev.Data, &claim); err != nil {
		return "", err
	}
	if ref != nil && (claim.Dispatcher == nil || *claim.Dispatcher != *ref) {
		return "", nil
	}
	return claim.RunID, nil
}

func (e *Engine) dispatcherClaimFence(ctx context.Context, ref *DispatcherRef, actor, requestID, eventType string) error {
	if start, found := e.requestStart(requestID); found {
		for index := start; index < len(e.events) && e.events[index].ID == eventID(requestID, index-start); index++ {
			id, err := claimEventRun(e.events[index], ref, actor, AuthFrom(ctx), eventType)
			if err != nil {
				return err
			}
			if id != "" {
				run := e.state.Runs[id]
				if run == nil || run.Closed || !e.clock().Before(run.LeaseUntil) {
					return fail(CodeConflict, "claim request %s resolved to a closed or expired run", requestID)
				}
				return nil
			}
		}
	}
	if ws := e.state.Workstreams[ref.Workstream]; ws != nil {
		if dispatcher := ws.Dispatchers[ref.Name]; dispatcher != nil && dispatcher.Pending != nil {
			return fail(CodeConflict, "dispatcher %s/%s has a pending update", ref.Workstream, ref.Name)
		}
		if ws.Paused[ref.Name] {
			return fail(CodeConflict, "dispatcher %s/%s is paused", ref.Workstream, ref.Name)
		}
	}
	return nil
}

func (e *Engine) executeClaim(ctx context.Context, actor, requestID, workstream, eventType string, fn func(*decider) error) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkPermission(ctx, actor); err != nil {
		return Result{}, err
	}
	if start, ok := e.requestStart(requestID); ok && e.cfg.SignIn && !isLocalLoop(ctx) {
		for i := start; i < len(e.events) && e.events[i].ID == eventID(requestID, i-start); i++ {
			id, err := claimEventRun(e.events[i], DispatcherFrom(ctx), actor, AuthFrom(ctx), eventType)
			if err != nil {
				return Result{}, err
			}
			if id == "" {
				continue
			}
			r := e.state.Runs[id]
			ws := ""
			if r != nil {
				if it := e.state.Items[r.ItemID]; it != nil {
					ws = it.Workstream
				}
				if sl := e.state.Slices[r.SliceID]; sl != nil {
					ws = sl.Workstream
				}
			}
			if !canContribute(e.state, e.cfg, e.state.Workstreams[ws], actor) {
				return Result{}, fail(CodeForbidden, "claim replay requires a workstream collaborator, owner or operator")
			}
		}
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if err := e.checkDispatcherRevision(ctx, workstream); err != nil {
		return Result{}, err
	}
	ref := DispatcherFrom(ctx)
	if ref != nil {
		bound := false
		if ref.Origin == "stored" {
			if ws := e.state.Workstreams[ref.Workstream]; ws != nil {
				if d := ws.Dispatchers[ref.Name]; d != nil {
					bound = d.Skill != ""
				}
			}
		} else if p, ok := e.cfg.Skills.(FileSkillPolicy); ok {
			bound = p.FileDispatcherSkill(ref.Workstream, ref.Name) != ""
		}
		if bound {
			return Result{}, fail(CodeConflict, "skill delivery is not available; dispatcher claims are disabled")
		}
	}
	if ref != nil {
		if err := e.dispatcherClaimFence(ctx, ref, actor, requestID, eventType); err != nil {
			return Result{}, err
		}
	}
	res, err := e.executeLocked(ctx, actor, requestID, fn)
	if err != nil || !res.Duplicate {
		return res, err
	}
	for _, ev := range res.Events {
		id, err := claimEventRun(ev, ref, actor, AuthFrom(ctx), eventType)
		if err != nil {
			return Result{}, err
		}
		if id == "" {
			continue
		}
		now := e.clock()
		run := e.state.Runs[id]
		if run == nil || run.Closed || !now.Before(run.LeaseUntil) {
			if ref != nil {
				return Result{}, fail(CodeConflict, "claim request %s resolved to a closed or expired run", requestID)
			}
			break
		}
		d := e.newDecider(now, actor, "")
		d.emit(EvRunTokenIssued, runTokenIssued{RunID: run.ID, TokenHash: d.issueRunToken(run.ID)})
		issued, err := e.commit(ctx, d)
		if err != nil {
			return Result{}, err
		}
		res.RunToken = issued.RunToken
		return res, nil
	}
	if ref != nil {
		return Result{}, fail(CodeConflict, "claim request %s belongs to a different command or dispatcher", requestID)
	}
	return res, nil
}

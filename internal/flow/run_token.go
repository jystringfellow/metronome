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

func (e *Engine) executeClaim(ctx context.Context, actor, requestID, workstream, eventType string, fn func(*decider) error) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkDispatcherRevision(ctx, workstream); err != nil {
		return Result{}, err
	}
	res, err := e.executeLocked(ctx, actor, requestID, fn)
	if err != nil || !res.Duplicate {
		return res, err
	}
	for _, ev := range res.Events {
		if ev.Type != eventType || ev.Actor != actor || !sameClaimIdentity(ev.Auth, AuthFrom(ctx)) {
			continue
		}
		var claim runTokenIssued
		if err := json.Unmarshal(ev.Data, &claim); err != nil {
			return Result{}, err
		}
		now := e.clock()
		run := e.state.Runs[claim.RunID]
		if run == nil || run.Closed || !now.Before(run.LeaseUntil) {
			break
		}
		d := e.newDecider(now, actor, "")
		d.emit(EvRunTokenIssued, runTokenIssued{RunID: run.ID, TokenHash: d.issueRunToken(run.ID)})
		issued, err := e.commit(ctx, d)
		if err != nil {
			return Result{}, err
		}
		res.RunToken = issued.RunToken
		break
	}
	return res, nil
}

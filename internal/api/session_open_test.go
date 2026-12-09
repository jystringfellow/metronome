package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
)

func boardPermissions(t *testing.T, f *boardFixture, creation string) {
	t.Helper()
	f.cfg.SignIn = true
	f.cfg.WorkstreamCreation = creation
	var err error
	f.eng, err = flow.NewEngine(t.Context(), f.cfg, f.storage, f.now)
	if err != nil {
		t.Fatal(err)
	}
	f.use(f.options, false)
}

func TestBoardAdmissionPolicies(t *testing.T) {
	for _, policy := range []string{"", "anyone", "roles", "unknown", "Anyone", " anyone", " "} {
		for _, actor := range []string{"operator", "owner", "collaborator", "reader"} {
			for _, redirect := range []bool{false, true} {
				for _, silent := range []bool{false, true} {
					if silent && !redirect {
						continue
					}
					t.Run(fmt.Sprintf("%q/%s/redirect=%t/silent=%t", policy, actor, redirect, silent), func(t *testing.T) {
						var f *boardFixture
						if redirect {
							f = newRedirectFixture(t, redirectOptions{auto: true})
						} else {
							f = newBoardFixture(t, false)
						}
						f.options.BoardSignIn = policy
						boardPermissions(t, f, "")
						ok := boardRequireResult(t)
						ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "owner"))
						ok(f.eng.AddCollaborator(t.Context(), "operator", "", "default", "collaborator"))
						allowed := policy == "" || policy == "anyone" || actor == "operator" || actor == "owner"
						var cookie *http.Cookie
						if redirect {
							body := `{"return_to":"/"}`
							if silent {
								body = `{"return_to":"/","silent":true}`
							}
							started := f.beginRedirect(body)
							f.issue(f.tokenClaims(started, actor))
							response := f.callback(started.callbackQuery(), started.cookie)
							if allowed {
								assertSignedIn(t, response, started, "/")
								cookie = response.cookies[1]
							} else {
								if silent {
									if response.status != 303 {
										t.Fatal(response.status)
									}
									assertExpiredCookie(t, response, started.cookie.Name)
								} else {
									assertCallbackPage(t, response, 403, "/")
								}
								return
							}
						} else {
							pending := f.started().cookies[0]
							response := f.finish(pending, map[string]any{"id_token": f.token(actor, actor+"-sub", time.Hour)})
							if !allowed {
								response.check(t, 403, "-"+pendingCookie)
								return
							}
							response.check(t, 200, "-"+pendingCookie, sessionCookie)
							cookie = response.cookies[1]
							polled := boardDecode[api.Identity](t, response)
							who := boardDecode[api.Identity](t, f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{cookie}}))
							if !reflect.DeepEqual(polled, who) {
								t.Fatalf("poll/whoami differ: %+v %+v", polled, who)
							}
						}
						for _, path := range []string{"/v1/whoami", "/v1/board", "/v1/workstreams", "/v1/events"} {
							f.request(boardRequest{method: "GET", path: path, cookies: []*http.Cookie{cookie}}).check(t, 200)
						}
						if actor == "owner" {
							ok(f.eng.RemoveOwner(t.Context(), "operator", "", "default", actor))
							response := f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{cookie}})
							if policy == "" || policy == "anyone" {
								response.check(t, 200)
							} else {
								response.check(t, 403, "-"+sessionCookie)
							}
						}
					})
				}
			}
		}
	}
}

func TestBoardOpenCreationAndCollaborators(t *testing.T) {
	for _, creation := range []string{"", "anyone", "operators"} {
		t.Run(creation, func(t *testing.T) {
			f := newBoardFixture(t, false)
			boardPermissions(t, f, creation)
			reader := f.signIn("reader", "reader-sub", time.Hour)
			operator := f.signIn("operator", "operator-sub", time.Hour)
			identity := boardDecode[api.Identity](t, f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{reader}}))
			if identity.Operator || identity.CanCreateWorkstream != (creation != "operators") {
				t.Fatal(identity)
			}
			opIdentity := boardDecode[api.Identity](t, f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{operator}}))
			if !opIdentity.Operator || !opIdentity.CanCreateWorkstream {
				t.Fatal(opIdentity)
			}
			post := func(cookie *http.Cookie, path, key, body string, want int) boardResponse {
				t.Helper()
				req := f.marked(path, cookie)
				req.key, req.body = key, body
				before := f.eng.LastSeq()
				response := f.request(req)
				response.check(t, want)
				if want >= 400 && f.eng.LastSeq() != before {
					t.Fatal("refusal appended events")
				}
				return response
			}
			if creation == "operators" {
				response := post(reader, "/v1/workstreams", "create", `{"name":"team"}`, 403)
				if !strings.Contains(string(response.data), "operator") {
					t.Fatal(string(response.data))
				}
				f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{reader}}).check(t, 200)
				post(operator, "/v1/workstreams", "create", `{"name":"team"}`, 200)
			} else {
				post(reader, "/v1/workstreams", "create", `{"name":"team"}`, 200)
				f.eng.View(func(st *flow.State) {
					if !reflect.DeepEqual(st.Workstreams["team"].Owners, []string{"reader"}) {
						t.Fatal(st.Workstreams["team"].Owners)
					}
				})
			}
			post(operator, "/v1/workstreams", "other", `{"name":"other"}`, 200)
			boardRequireResult(t)(f.eng.AddOwner(t.Context(), "operator", "", "other", "reader"))
			owner := reader
			if creation == "operators" {
				owner = operator
			}
			const add = "/v1/workstreams/team/collaborators/add"
			result := post(owner, add, "add", `{"actor":"sam"}`, 200)
			if len(boardDecode[flow.Result](t, result).Events) != 1 {
				t.Fatal("missing add event")
			}
			if !boardDecode[flow.Result](t, post(owner, add, "add", `{"actor":"sam"}`, 200)).Duplicate {
				t.Fatal("retry not duplicate")
			}
			post(owner, "/v1/workstreams/other/collaborators/add", "add", `{"actor":"sam"}`, 409)
			sam := f.signIn("sam", "sam-sub", time.Hour)
			for _, cookie := range []*http.Cookie{sam, f.signIn("outsider", "outsider-sub", time.Hour)} {
				for _, action := range []string{"add", "remove"} {
					for _, ws := range []string{"team", "other"} {
						response := post(cookie, "/v1/workstreams/"+ws+"/collaborators/"+action, "", `{"actor":"lee"}`, 403)
						if !strings.Contains(string(response.data), "owner") {
							t.Fatal(string(response.data))
						}
					}
				}
				f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).check(t, 200)
			}
			post(operator, "/v1/workstreams/team/collaborators/remove", "remove", `{"actor":"sam"}`, 200)
			post(operator, "/v1/workstreams/other/collaborators/remove", "remove", `{"actor":"sam"}`, 409)
			f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{sam}}).check(t, 200)
		})
	}
}

func TestBoardOpenAddressedActions(t *testing.T) {
	for _, action := range []string{"answer", "confirm", "decline", "approve", "send-back"} {
		t.Run(action, func(t *testing.T) {
			f := newBoardFixture(t, false)
			boardPermissions(t, f, "")
			ok := boardRequireResult(t)
			ok(f.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "operator"}}))
			path, body := "", ""
			switch action {
			case "answer", "confirm", "decline":
				ok(f.eng.RaiseFlag(t.Context(), "operator", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "reader"))
				path, body = "/v1/flags/F1/resolve", `{"answer":"JSON"}`
				if action != "answer" {
					proposal, err := f.eng.ProposeAction(flow.WithAuth(t.Context(), f.issuer.URL, "operator-sub"), "operator", "propose", flow.ProposalRequest{Kind: flow.ProposalAnswer, FlagID: "F1", Args: json.RawMessage(body)})
					ok(proposal, err)
					path, body = "/v1/proposals/"+proposal.ProposalID+"/"+action, `{}`
				}
			default:
				ok(f.eng.StartPlan(t.Context(), "operator", "", "", "I1"))
				ok(f.eng.ProposePlan(t.Context(), "operator", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, "reader"))
				var revision int64
				f.eng.View(func(st *flow.State) { revision = st.Items["I1"].ProposalRevision })
				path = "/v1/items/I1/plan/" + action
				body = fmt.Sprintf(`{"revision":%d,"tier":0}`, revision)
				if action == "send-back" {
					body = fmt.Sprintf(`{"revision":%d,"reason":"More detail"}`, revision)
				}
			}
			other := f.signIn("other", "other-sub", time.Hour)
			denied := f.marked(path, other)
			denied.body = body
			before := f.eng.LastSeq()
			f.request(denied).check(t, 403)
			if f.eng.LastSeq() != before {
				t.Fatal("unaddressed write appended events")
			}
			reader := f.signIn("reader", "reader-sub", time.Hour)
			request := f.marked(path, reader)
			request.body = body
			f.request(request).check(t, 200)
		})
	}
}

func TestBoardCollaboratorAskAndRevocation(t *testing.T) {
	f := newBoardFixture(t, false)
	boardPermissions(t, f, "")
	ok := boardRequireResult(t)
	ok(f.eng.CreateWorkstream(t.Context(), "operator", "", "other", flow.PartialLimits{}))
	ok(f.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	ok(f.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "operator", PredictedTier: new(2)}}))
	ok(f.eng.SyncBacklog(t.Context(), "operator", "", "other", []flow.BacklogItem{{Ref: "EX-2", Title: "Other", Owner: "operator"}}))
	ok(f.eng.RaiseFlag(t.Context(), "operator", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "operator"))
	ok(f.eng.RaiseFlag(t.Context(), "operator", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskAnswer, "Which format?", "operator"))
	sam := f.signIn("sam", "sam-sub", time.Hour)
	req := f.marked("/v1/flags/F2/resolve", sam)
	req.body = `{"answer":"JSON"}`
	before := f.eng.LastSeq()
	f.request(req).check(t, 403)
	if f.eng.LastSeq() != before {
		t.Fatal("cross-workstream write appended events")
	}
	req.path = "/v1/flags/F1/resolve"
	req.key = "answer"
	f.request(req).check(t, 200)
	ctx := t.Context()
	ok(f.eng.AddCollaborator(ctx, "operator", "", "default", "planner"))
	ok(f.eng.StartPlan(ctx, "operator", "", "", "I1"))
	ok(f.eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, ""))
	ok(f.eng.ApprovePlan(ctx, "operator", "", "I1", new(2)))
	claimResult, err := f.eng.Claim(ctx, "operator", "", "builder", "", "I1.1")
	ok(claimResult, err)
	claim, claimed := flow.ClaimFrom(claimResult)
	if !claimed {
		t.Fatal("missing slice claim")
	}
	ok(f.eng.Submit(ctx, "operator", "", claim.RunID, "feature"))
	ok(f.eng.PROpened(ctx, "operator", "", claim.SliceID, "acme/app", 1, "head"))
	ok(f.eng.PRMerged(ctx, "operator", "", claim.SliceID, "operator"))
	releaseResult, err := f.eng.ClaimRelease(ctx, "operator", "", flow.ReleaseClaimRequest{Runner: "deploy", Item: "I1"})
	ok(releaseResult, err)
	release, claimed := flow.ReleaseClaimFrom(releaseResult)
	if !claimed {
		t.Fatal("missing release claim")
	}
	ok(f.eng.ReportRelease(ctx, "operator", "", release.RunID, flow.ReleaseReport{Outcome: "released", Summary: "Verified", Evidence: "https://example.com/releases/1"}))
	var signoff string
	f.eng.View(func(st *flow.State) { signoff = st.Items["I1"].ReleaseSignoff })
	if signoff == "" {
		t.Fatal("missing release sign-off ask")
	}
	signoffRequest := f.marked("/v1/flags/"+signoff+"/resolve", sam)
	signoffRequest.body = fmt.Sprintf(`{"answer":%q}`, flow.SignoffAnswer)
	before = f.eng.LastSeq()
	refused := f.request(signoffRequest)
	refused.check(t, 403)
	if !strings.Contains(string(refused.data), "item owner with an active workstream role") {
		t.Fatalf("missing required role in sign-off refusal: %s", refused.data)
	}
	if f.eng.LastSeq() != before {
		t.Fatal("collaborator sign-off refusal appended events")
	}
	f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{sam}}).check(t, 200)
	ok(f.eng.RemoveCollaborator(t.Context(), "operator", "", "default", "sam"))
	before = f.eng.LastSeq()
	f.request(req).check(t, 403)
	if f.eng.LastSeq() != before {
		t.Fatal("revoked replay appended events")
	}
	f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{sam}}).check(t, 200)
}

func TestBoardNewActionBoundaries(t *testing.T) {
	for _, policy := range []string{"anyone", "roles"} {
		for _, path := range []string{"/v1/workstreams", "/v1/workstreams/default/collaborators/add", "/v1/workstreams/default/collaborators/remove"} {
			t.Run(policy+path, func(t *testing.T) {
				f := newBoardFixture(t, false)
				f.options.BoardSignIn = policy
				boardPermissions(t, f, "")
				cookie := f.signIn("operator", "operator-sub", time.Hour)
				for _, change := range []string{"marker", "origin", "actor", "authorization", "encoded", "unknown"} {
					req := f.marked(path, cookie)
					req.body = `{"actor":"sam"}`
					if path == "/v1/workstreams" {
						req.body = `{"name":"team"}`
					}
					switch change {
					case "marker":
						req.marked = false
					case "origin":
						req.origin = "https://other.example.com"
					case "actor":
						req.actor = "forged"
					case "authorization":
						req.authorization = "Bearer " + f.token("operator", "operator-sub", time.Hour)
					case "encoded":
						req.path = strings.Replace(path, "workstreams", "%77orkstreams", 1)
					case "unknown":
						req.path = path + "/unknown"
					}
					before := f.eng.LastSeq()
					response := f.request(req)
					want := 403
					if change == "marker" {
						want = 401
					}
					if change == "authorization" {
						want = 400
					}
					response.check(t, want)
					if f.eng.LastSeq() != before {
						t.Fatal("invalid request appended events")
					}
				}
				f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).check(t, 200)
			})
		}
	}
}

func TestBoardSessionCapacityAdmissionPaths(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		for _, actor := range []string{"operator", "owner", "collaborator", "reader"} {
			for _, protected := range []bool{false, true} {
				t.Run(fmt.Sprintf("redirect=%t/%s/protected=%t", redirect, actor, protected), func(t *testing.T) {
					var f *boardFixture
					if redirect {
						f = newRedirectFixture(t, redirectOptions{})
					} else {
						f = newBoardFixture(t, false)
					}
					boardPermissions(t, f, "")
					ok := boardRequireResult(t)
					ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "owner"))
					ok(f.eng.AddCollaborator(t.Context(), "operator", "", "default", "collaborator"))
					fillActor := "unroled"
					if protected {
						fillActor = "operator"
					}
					api.FillBoardSessions(f.backend.Load(), "prior", oidc.Identity{Actor: fillActor}, f.now().Add(time.Hour))
					allowed := !protected || actor != "reader"
					if redirect {
						started := f.beginRedirect("")
						f.issue(f.tokenClaims(started, actor))
						response := f.callback(started.callbackQuery(), started.cookie)
						if allowed {
							assertSignedIn(t, response, started, "/")
							f.assertSession(response.cookies[1], actor)
						} else {
							assertCallbackPage(t, response, 429, "/")
						}
					} else {
						pending := f.started().cookies[0]
						response := f.finish(pending, map[string]any{"id_token": f.token(actor, actor+"-sub", time.Hour)})
						if allowed {
							response.check(t, 200, "-"+pendingCookie, sessionCookie)
						} else {
							response.check(t, 429, "-"+pendingCookie)
						}
					}
					if !allowed {
						f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{{Name: sessionCookie, Value: "prior"}}}).check(t, 200)
					}
				})
			}
		}
	}
}

func TestBoardRestrictedCompatibility(t *testing.T) {
	f := newBoardFixture(t, false)
	f.options.BoardSignIn = "roles"
	boardPermissions(t, f, "operators")
	ok := boardRequireResult(t)
	ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "pat"))
	owner := f.signIn("pat", "pat-sub", time.Hour)
	who := boardDecode[api.Identity](t, f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{owner}}))
	if who.Operator || who.CanCreateWorkstream {
		t.Fatal(who)
	}
	req := f.marked("/v1/workstreams", owner)
	req.body = `{"name":"team"}`
	before := f.eng.LastSeq()
	response := f.request(req)
	response.check(t, 403)
	if f.eng.LastSeq() != before || !strings.Contains(string(response.data), "operator") {
		t.Fatal("creation gate did not preserve events/name the role")
	}
	f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{owner}}).check(t, 200)
	operator := f.signIn("operator", "operator-sub", time.Hour)
	req.cookies = []*http.Cookie{operator}
	f.request(req).check(t, 200)
	ok(f.eng.RemoveOwner(t.Context(), "operator", "", "default", "pat"))
	f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{owner}}).check(t, 403, "-"+sessionCookie)
}

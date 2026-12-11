package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

const (
	newWorkstreamButton = `document.querySelector('#new-workstream')`
	newWorkstreamDialog = `document.querySelector('[data-dialog="new-workstream"] [role="dialog"]')`
	requestAccessButton = `document.querySelector('[data-header-access] [data-key="request-access"]')`
	peopleSection       = `document.querySelector('[data-people]')`
	dialogClosed        = `!document.querySelector('[data-dialog="new-workstream"]')`
)

func personRow(actor string) string {
	return `document.querySelector('[data-people] tr[data-person=` + strconv.Quote(actor) + `]')`
}

func personRole(actor, role string) string {
	return personRow(actor) + `?.dataset.role === ` + strconv.Quote(role)
}

func createWorkstream(page *boardBrowser, name string) {
	page.t.Helper()
	page.click(`#new-workstream`)
	page.waitFor(newWorkstreamDialog + ` && document.activeElement?.name === 'name'`)
	page.typeText(name)
	page.click(actionSelector("create-workstream"))
}

func removeCollaborator(page *boardBrowser, actor string) {
	page.t.Helper()
	page.click(`[data-remove=` + strconv.Quote(actor) + `]`)
	page.waitFor(`document.activeElement?.dataset.action === 'remove-collaborator'`)
	page.click(actionSelector("remove-collaborator"))
}

func requestAccess(page *boardBrowser, message string) {
	page.t.Helper()
	page.click(`[data-header-access] [data-key="request-access"]`)
	page.waitFor(`document.activeElement?.name === 'message'`)
	if message != "" {
		page.typeText(message)
	}
	page.click(actionSelector("request-access"))
}

func archivedBoard(name string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/board" {
				next.ServeHTTP(w, r)
				return
			}
			r = r.Clone(r.Context())
			r.Header.Del("Accept-Encoding")
			r.Header.Del("If-None-Match")
			recorded := httptest.NewRecorder()
			next.ServeHTTP(recorded, r)
			body := recorded.Body.Bytes()
			var board map[string]any
			if recorded.Code == http.StatusOK && json.Unmarshal(body, &board) == nil {
				workstreams, _ := board["workstreams"].([]any)
				for _, entry := range workstreams {
					if ws, ok := entry.(map[string]any); ok && ws["name"] == name {
						ws["archived"] = true
					}
				}
				body, _ = json.Marshal(board)
			}
			for key, values := range recorded.Header() {
				if key != "Content-Length" && key != "Etag" {
					w.Header()[key] = values
				}
			}
			w.WriteHeader(recorded.Code)
			_, _ = w.Write(body)
		})
	}
}

func TestBoardPagePeopleNewWorkstreamDialog(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	page := fixture.page
	page.open("/?workstream=default")
	page.check(`!` + newWorkstreamButton)
	fixture.issue("reader", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(newWorkstreamButton + `?.closest('#rail')`)
	page.check(`!` + actionButton("create-workstream") + ` && !document.querySelector('main input[name="name"]')`)
	page.check(`!document.querySelector('main').textContent.includes('Create workstream')`)

	page.click(`#new-workstream`)
	page.waitFor(newWorkstreamDialog + ` && document.activeElement?.name === 'name'`)
	page.check(newWorkstreamDialog + `.getAttribute('aria-labelledby') && document.getElementById(` + newWorkstreamDialog + `.getAttribute('aria-labelledby')).textContent === 'New workstream'`)
	page.check(newWorkstreamDialog + `.querySelector('button[aria-label="Close"]') && ` + newWorkstreamDialog + `.querySelector('[data-action="create-workstream"]').getAttribute('aria-label') === 'Create workstream'`)
	for range 4 {
		page.key("Shift+Tab")
		page.check(newWorkstreamDialog + `.contains(document.activeElement)`)
	}
	page.key("Escape")
	page.waitFor(dialogClosed + ` && document.activeElement === ` + newWorkstreamButton)

	page.allowErrors(browserErrorEntry{"/v1/workstreams", 409})
	before := fixture.eng.LastSeq()
	createWorkstream(page, "default")
	page.waitFor(newWorkstreamDialog + `?.querySelector('[data-workstream-status]')?.textContent.includes('default')`)
	page.check(newWorkstreamDialog + `.querySelector('input[name="name"]').value === 'default'`)
	fixture.noEventsSince(before)
	page.click(`[data-dialog="new-workstream"] button[aria-label="Close"]`)
	page.waitFor(dialogClosed + ` && document.activeElement === ` + newWorkstreamButton)

	createWorkstream(page, "team")
	page.waitFor(`document.querySelector('#view-title')?.textContent === 'team' && ` + dialogClosed)
	page.waitFor(personRole("reader", "Owner"))
}

func TestBoardPagePeopleNewWorkstreamClosesRail(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	page := fixture.page
	page.open("/?workstream=default")
	fixture.issue("reader", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(newWorkstreamButton)
	page.viewport(390, 844)
	page.waitFor(`!document.querySelector('#rail') && document.querySelector('#rail-toggle')`)
	page.click(`#rail-toggle`)
	page.waitFor(`document.querySelector('#rail') && document.querySelector('#rail-toggle').getAttribute('aria-expanded') === 'true' &&
		document.querySelector('#new-workstream').getBoundingClientRect().left >= 0`)
	createWorkstream(page, "team")
	page.waitFor(`document.querySelector('#view-title')?.textContent === 'team' && ` + dialogClosed)
	page.waitFor(`!document.querySelector('#rail') && document.querySelector('#rail-toggle').getAttribute('aria-expanded') === 'false'`)
}

func TestBoardPagePeopleSection(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) {
		cfg.SignIn = true
		cfg.Operators = append(cfg.Operators, "planner")
		cfg.ServiceActors = map[string]bool{"service": true}
	})
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(personRole("pat", "Owner") + ` && ` + personRole("sam", "Collaborator"))
	page.check(`document.querySelectorAll('[data-people]').length === 1 && document.querySelectorAll('[data-people] tr[data-person="pat"]').length === 1`)
	page.check(`document.querySelector('#view-title').compareDocumentPosition(` + peopleSection + `) & Node.DOCUMENT_POSITION_FOLLOWING`)
	page.check(peopleSection + `.querySelector('h2').textContent === 'People' && Array.from(` + peopleSection + `.querySelectorAll('thead th')).map(th => th.textContent).slice(0, 2).join() === 'Person,Role'`)
	page.check(`!document.body.textContent.includes('Owners:') && !document.body.textContent.includes('Collaborators:') && !document.querySelector('[aria-label="Workstream members"]')`)
	page.check(`!` + personRow("pat") + `.querySelector('button') && ` + personRow("sam") + `.querySelector('[data-remove="sam"]').getAttribute('aria-label') === 'Remove sam…'`)
	page.check(`!` + requestAccessButton)

	before := fixture.eng.LastSeq()
	page.click(`[data-remove="sam"]`)
	page.waitFor(`document.querySelector('[data-confirm-remove="sam"]')?.textContent.includes('Remove sam as a collaborator?')`)
	page.check(`document.activeElement?.dataset.action === 'remove-collaborator' && document.activeElement.getAttribute('aria-label') === 'Remove sam'`)
	page.click(`[data-confirm-remove="sam"] button:not([data-action])`)
	page.waitFor(`!document.querySelector('[data-confirm-remove="sam"]') && document.activeElement === document.querySelector('[data-remove="sam"]')`)
	fixture.noEventsSince(before)
	removeCollaborator(page, "sam")
	page.waitFor(`!` + personRow("sam"))
	events := fixture.eng.EventsAfter(before, 0)
	if len(events) != 1 || events[0].Type != flow.EvCollaboratorRemoved || events[0].Actor != "pat" {
		t.Fatalf("remove events = %+v", events)
	}

	page.check(`document.querySelector('[data-add-person]').compareDocumentPosition(` + peopleSection + `.querySelector('table')) & Node.DOCUMENT_POSITION_PRECEDING`)
	page.allowErrors(browserErrorEntry{"/v1/workstreams/default/collaborators/add", 400})
	before = fixture.eng.LastSeq()
	fillWorkstreamAction(page, "add-collaborator", "actor", "service")
	page.click(actionSelector("add-collaborator"))
	page.waitFor(`document.querySelector('[data-workstream-status]')?.textContent.includes('cannot add collaborator: reserved service identity')`)
	page.check(`document.querySelector('[data-add-person] input[name="actor"]').value === 'service'`)
	fixture.noEventsSince(before)
	fillWorkstreamAction(page, "add-collaborator", "actor", "kim")
	page.click(actionSelector("add-collaborator"))
	page.waitFor(personRole("kim", "Collaborator") + ` && document.querySelector('[data-add-person] input[name="actor"]').value === ''`)
}

func TestBoardPagePeopleReadOnly(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	ok(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "kim-sub"), "kim", "", "default", "Please add me."))
	page := fixture.page
	controls := `!document.querySelector('[data-people] [data-remove], [data-people] [data-decline], [data-people] [data-action], [data-people] input')`

	page.open("/?workstream=default")
	page.waitFor(personRole("pat", "Owner") + ` && ` + personRole("sam", "Collaborator"))
	page.check(controls + ` && !` + requestAccessButton)

	fixture.issue("sam", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(sessionUI + `?.textContent === 'Signed in as sam'`)
	page.check(personRole("sam", "Collaborator") + ` && ` + controls + ` && !` + requestAccessButton + ` && !document.querySelector('[data-access-request]')`)
}

func TestBoardPagePeopleOperatorSeesNoRequestAccess(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	fixture.issue("operator", time.Now().Add(time.Hour))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(sessionUI + `?.textContent === 'Signed in as operator' && ` + actionButton("add-collaborator"))
	page.check(`!` + requestAccessButton + ` && !` + personRow("pat") + `.querySelector('button')`)
}

func TestBoardPagePeopleArchived(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") }, archivedBoard("default"))
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	ok(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "kim-sub"), "kim", "", "default", "Please add me."))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(sessionUI + `?.textContent === 'Signed in as pat' && ` + personRole("pat", "Owner") + ` && ` + personRole("sam", "Collaborator"))
	page.check(`!document.querySelector('[data-people] [data-remove], [data-people] [data-decline], [data-people] [data-action], [data-people] input') && !` + requestAccessButton)
}

func TestBoardPagePeopleFocusAfterConfirm(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	ok(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "kim-sub"), "kim", "", "default", "Please add me."))
	ok(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "lee-sub"), "lee", "", "default", "Me too."))
	pendingID := func(requester string) string {
		t.Helper()
		var id string
		fixture.eng.View(func(st *flow.State) {
			for _, request := range st.AccessRequestsFor(fixture.eng.Config(), "default", requester) {
				if request.Status == flow.AccessPending {
					id = request.ID
				}
			}
		})
		if id == "" {
			t.Fatalf("no pending request for %s", requester)
		}
		return id
	}
	kim, lee := pendingID("kim"), pendingID("lee")
	page := fixture.page
	const addPerson = `document.querySelector('[data-add-person] input[name="actor"]')`
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(personRole("sam", "Collaborator") + ` && ` + actionButton("approve-access:"+kim) + ` && ` + actionButton("approve-access:"+lee))

	// A confirmed remove moves focus to a surviving control, not document.body.
	removeCollaborator(page, "sam")
	page.waitFor(`!` + personRow("sam") + ` && document.activeElement === ` + addPerson)

	// A confirmed approve moves focus to a surviving control.
	page.click(actionSelector("approve-access:" + kim))
	page.waitFor(`!` + actionButton("approve-access:"+kim) + ` && document.activeElement === ` + addPerson)

	// A confirmed decline moves focus to a surviving control.
	page.click(`[data-decline="` + lee + `"]`)
	page.waitFor(`document.querySelector('[data-confirm-decline="` + lee + `"]')`)
	page.click(actionSelector("decline-access:" + lee))
	page.waitFor(`!document.querySelector('[data-access-request="` + lee + `"]') && document.activeElement === ` + addPerson)
}

func TestBoardPagePeopleAccessNoStaleSnapshot(t *testing.T) {
	boardBrowserPath(t)
	var pending atomic.Int32
	var injectZzz atomic.Bool
	var blockAccess atomic.Bool
	pending.Store(1)
	const kimJSON = `{"requests":[{"id":"req-kim","workstream":"default","requester":"kim","addressees":["pat"],"status":"pending","requested_at":"2026-01-01T00:00:00Z"}],"can_decide":true}`
	control := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/workstreams/default/access" {
				if blockAccess.Load() {
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(kimJSON))
				return
			}
			if r.URL.Path != "/v1/board" {
				next.ServeHTTP(w, r)
				return
			}
			r = r.Clone(r.Context())
			r.Header.Del("Accept-Encoding")
			r.Header.Del("If-None-Match")
			recorded := httptest.NewRecorder()
			next.ServeHTTP(recorded, r)
			body := recorded.Body.Bytes()
			var board map[string]any
			if recorded.Code == http.StatusOK && json.Unmarshal(body, &board) == nil {
				workstreams, _ := board["workstreams"].([]any)
				for _, entry := range workstreams {
					ws, ok := entry.(map[string]any)
					if !ok || ws["name"] != "default" {
						continue
					}
					ws["access_pending"] = float64(pending.Load())
					if injectZzz.Load() {
						collaborators, _ := ws["collaborators"].([]any)
						ws["collaborators"] = append(collaborators, "zzz")
					}
				}
				body, _ = json.Marshal(board)
			}
			for key, values := range recorded.Header() {
				if key != "Content-Length" && key != "Etag" {
					w.Header()[key] = values
				}
			}
			w.WriteHeader(recorded.Code)
			_, _ = w.Write(body)
		})
	}
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") }, control)
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	// Phase 0: kim's pending request is visible once the first access fetch lands.
	page.waitFor(actionButton("approve-access:req-kim"))

	// Block further access fetches so only a stale snapshot could resurface kim.
	blockAccess.Store(true)

	// Disable the hook: access_pending drops to 0 and the request disappears.
	pending.Store(0)
	page.waitFor(`!document.querySelector('[data-access-request="req-kim"]')`)

	// Re-enable the hook with a co-rendered signal (a new collaborator row). With the
	// refetch blocked, a stale snapshot would resurface kim in the same render as zzz.
	injectZzz.Store(true)
	pending.Store(1)
	page.waitFor(personRow("zzz"))
	page.check(`!` + actionButton("approve-access:req-kim") + ` && !document.querySelector('[data-access-request="req-kim"]')`)
}

// holdPost parks one POST route until release is closed, counting arrivals and requests the client abandoned.
type holdPost struct {
	started, aborted atomic.Int32
	release          chan struct{}
}

func newHoldPost() *holdPost { return &holdPost{release: make(chan struct{})} }

func (hold *holdPost) middleware(path string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != path {
				next.ServeHTTP(w, r)
				return
			}
			hold.started.Add(1)
			select {
			case <-hold.release:
				next.ServeHTTP(w, r)
			case <-r.Context().Done():
				hold.aborted.Add(1)
			}
		})
	}
}

// arrived waits for the parked POST to reach the server, so the dialog checks run while it is genuinely in flight.
func arrived(t *testing.T, hold *holdPost) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for hold.started.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("parked posts = %d, want 1", hold.started.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBoardPageDialogsStayOpenWhileSubmitting(t *testing.T) {
	boardBrowserPath(t)
	create, request := newHoldPost(), newHoldPost()
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") },
		func(next http.Handler) http.Handler {
			return create.middleware("/v1/workstreams")(request.middleware("/v1/workstreams/default/access/request")(next))
		})
	page := fixture.page
	page.open("/?workstream=default")
	fixture.issue("reader", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(newWorkstreamButton + ` && ` + requestAccessButton)

	// With the submit parked, Escape, the backdrop, x and Cancel leave the dialog open, the controls read as disabled, and nothing aborts the request.
	stays := func(name, action string, hold *holdPost) {
		t.Helper()
		dialog := `document.querySelector('[data-dialog="` + name + `"] [role="dialog"]')`
		page.waitFor(`document.querySelector('[data-dialog="` + name + `"] button[aria-label="Close"]')?.disabled === true && ` + actionButton(action) + `.disabled`)
		page.check(`Array.from(` + dialog + `.querySelectorAll('button')).filter(button => button.textContent === 'Cancel').length === 1 &&
			Array.from(` + dialog + `.querySelectorAll('button')).filter(button => button.textContent === 'Cancel').every(button => button.disabled)`)
		page.eval(`(() => { const root = ` + dialog + `.closest('[tabindex="-1"]'); if (!` + dialog + `.contains(document.activeElement)) root.focus(); })()`)
		page.check(`document.querySelector('[data-dialog="` + name + `"]').contains(document.activeElement)`)
		page.key("Escape")
		page.call("Input.dispatchMouseEvent", map[string]any{"x": 3, "y": 3, "button": "left", "clickCount": 1, "type": "mousePressed"}, true)
		page.call("Input.dispatchMouseEvent", map[string]any{"x": 3, "y": 3, "button": "left", "clickCount": 1, "type": "mouseReleased"}, true)
		page.eval(`document.querySelector('[data-dialog="` + name + `"] button[aria-label="Close"]').click()`)
		page.eval(`Array.from(` + dialog + `.querySelectorAll('button')).find(button => button.textContent === 'Cancel').click()`)
		time.Sleep(500 * time.Millisecond)
		page.check(dialog + ` !== null`)
		if hold.aborted.Load() != 0 {
			t.Fatalf("%s: request aborted while the dialog was busy", name)
		}
	}

	page.click(`[data-header-access] [data-key="request-access"]`)
	page.waitFor(`document.activeElement?.name === 'message'`)
	page.typeText("I can review docs.")
	before := fixture.eng.LastSeq()
	page.click(actionSelector("request-access"))
	page.waitFor(`document.querySelector('[data-dialog="request-access"] button[aria-label="Close"]')?.disabled === true`)
	arrived(t, request)
	stays("request-access", "request-access", request)
	close(request.release)
	page.waitFor(`document.querySelector('[data-header-access] [data-access-mine="pending"]')?.textContent === 'Request pending' && !document.querySelector('[data-dialog="request-access"]')`)
	if events := fixture.eng.EventsAfter(before, 0); len(events) != 1 || events[0].Type != flow.EvAccessRequested {
		t.Fatalf("access request events = %+v", events)
	}

	page.click(`#new-workstream`)
	page.waitFor(newWorkstreamDialog + ` && document.activeElement?.name === 'name'`)
	page.typeText("team")
	page.click(actionSelector("create-workstream"))
	page.waitFor(`document.querySelector('[data-dialog="new-workstream"] button[aria-label="Close"]')?.disabled === true`)
	arrived(t, create)
	stays("new-workstream", "create-workstream", create)
	close(create.release)
	page.waitFor(`document.querySelector('#view-title')?.textContent === 'team' && ` + dialogClosed)
	page.waitFor(personRole("reader", "Owner"))
	if create.started.Load() != 1 || create.aborted.Load() != 0 {
		t.Fatalf("create posts = %d aborted = %d, want 1 and 0", create.started.Load(), create.aborted.Load())
	}
}

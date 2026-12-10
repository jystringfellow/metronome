package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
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

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

const (
	newWorkstreamButton = `document.querySelector('#new-workstream')`
	newWorkstreamDialog = `document.querySelector('[data-dialog="new-workstream"] [role="dialog"]')`
	requestAccessButton = `document.querySelector('[data-header-access] [data-key="request-access"]')`
	dialogClosed        = `!document.querySelector('[data-dialog="new-workstream"]')`
	peopleSummary       = `document.querySelector('[data-people-summary]')`
	peopleDialog        = `document.querySelector('[data-dialog="people"] [role="dialog"]')`
	peopleClosed        = `!document.querySelector('[data-dialog="people"]')`
	managesPeople       = peopleSummary + `?.getAttribute('aria-label').startsWith('Manage people:')`
	viewsPeople         = peopleSummary + `?.getAttribute('aria-label').startsWith('View people:')`
	peopleStatus        = `document.querySelector('[data-dialog="people"] [data-workstream-status]')?.textContent`
	toastText           = `document.querySelector('[data-toast]')?.textContent`
	noPeopleControls    = `!document.querySelector('[data-dialog="people"] :is(select, input, textarea, [data-remove], [data-decline], [data-action], [data-operators-note])')`
)

func personRow(actor string) string {
	return `document.querySelector('[data-dialog="people"] [data-person=` + strconv.Quote(actor) + `]')`
}

func personRole(actor, role string) string {
	return personRow(actor) + `?.dataset.role === ` + strconv.Quote(role)
}

func roleSelect(actor string) string {
	return `document.querySelector('[data-role-select=` + strconv.Quote(actor) + `]')`
}

func openPeople(page *boardBrowser) {
	page.t.Helper()
	page.click(`[data-people-summary]`)
	page.waitFor(peopleDialog + ` && ` + peopleDialog + `.contains(document.activeElement)`)
}

func closePeople(page *boardBrowser) {
	page.t.Helper()
	page.key("Escape")
	page.waitFor(peopleClosed + ` && document.activeElement === ` + peopleSummary)
}

func chooseOption(page *boardBrowser, selector, value string) {
	page.t.Helper()
	page.eval(`(() => { const select = document.querySelector(` + strconv.Quote(selector) + `); select.focus(); select.value = ` + strconv.Quote(value) + `;
		select.dispatchEvent(new Event('change', { bubbles: true })); })()`)
}

func addPerson(page *boardBrowser, actor string) {
	page.t.Helper()
	fillWorkstreamAction(page, "add-person", "actor", actor)
	page.click(actionSelector("add-person"))
}

func createWorkstream(page *boardBrowser, name string) {
	page.t.Helper()
	page.click(`#new-workstream`)
	page.waitFor(newWorkstreamDialog + ` && document.activeElement?.name === 'name'`)
	page.typeText(name)
	page.click(actionSelector("create-workstream"))
}

func removePerson(page *boardBrowser, actor string) {
	page.t.Helper()
	page.click(`[data-remove=` + strconv.Quote(actor) + `]`)
	page.waitFor(`document.activeElement?.dataset.action === 'remove-person'`)
	page.click(actionSelector("remove-person"))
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
	page.waitFor(peopleSummary + `?.getAttribute('aria-label') === 'Manage people: 1 owner, 0 collaborators'`)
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

func TestBoardPagePeopleCollapsed(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(sessionUI + ` && ` + managesPeople)
	page.check(`!document.querySelector('[data-people], main table, main input, main select, main form, [data-add-person]') && ` + peopleClosed)
	page.check(`document.querySelector('#view-title').parentElement.contains(` + peopleSummary + `)`)
	page.check(peopleSummary + `.querySelector('[data-people-counts]').textContent === '1 owner · 1 collaborator' && !document.querySelector('[data-people-pending]')`)
	page.check(peopleSummary + `.getAttribute('aria-label') === 'Manage people: 1 owner, 1 collaborator' && ` + peopleSummary + `.getAttribute('aria-haspopup') === 'dialog'`)

	openPeople(page)
	page.check(`document.getElementById(` + peopleDialog + `.getAttribute('aria-labelledby')).textContent === 'People in default'`)
	page.check(personRole("pat", "Owner") + ` && ` + personRole("sam", "Collaborator") + ` && ` + personRow("pat") + `.textContent.includes('(you)') && !` + personRow("sam") + `.textContent.includes('(you)')`)
	page.check(personRow("pat") + `.compareDocumentPosition(` + personRow("sam") + `) & Node.DOCUMENT_POSITION_FOLLOWING`)
	page.check(`Array.from(` + peopleDialog + `.querySelectorAll('button, input, select')).every(control => control.getAttribute('aria-label') || control.labels?.length || control.textContent.trim())`)
	for range 12 {
		page.key("Tab")
		page.check(peopleDialog + `.contains(document.activeElement)`)
	}
	for range 4 {
		page.key("Shift+Tab")
		page.check(peopleDialog + `.contains(document.activeElement)`)
	}
	closePeople(page)
	openPeople(page)
	page.click(`[data-dialog="people"] [data-key="people-done"]`)
	page.waitFor(peopleClosed + ` && document.activeElement === ` + peopleSummary)
}

func TestBoardPagePeoplePendingBadge(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	ok(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "kim-sub"), "kim", "", "default", "Please add me."))
	page := fixture.page
	noBadge := `!document.querySelector('[data-people-pending]') && !` + peopleSummary + `.getAttribute('aria-label').includes('request')`
	page.open("/?workstream=default")
	page.waitFor(viewsPeople)
	page.check(noBadge)
	signOut := func() {
		page.allowErrors(browserErrorEntry{"/v1/whoami", 401})
		page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
		page.waitFor(`document.querySelector('[data-auth="anonymous"]')`)
	}
	for _, viewer := range []struct {
		actor  string
		badged bool
	}{{"pat", true}, {"sam", false}, {"reader", false}, {"operator", true}} {
		fixture.issue(viewer.actor, time.Now().Add(time.Hour))
		fixture.signIn()
		page.waitFor(sessionUI + `?.textContent === 'Signed in as ` + viewer.actor + `'`)
		if viewer.badged {
			page.waitFor(`document.querySelector('[data-people-pending="1"]')?.textContent === '1 request'`)
			page.check(peopleSummary + `.getAttribute('aria-label').endsWith(', 1 pending access request')`)
		} else {
			page.waitFor(viewsPeople)
			page.check(noBadge)
		}
		signOut()
	}
}

func TestBoardPagePeopleRoleChange(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	page.check(`document.querySelector('[data-operators-note]')?.textContent === 'Instance operators can also manage this workstream.' && !` + personRow("operator") + ` && !` + personRow("planner"))
	page.check(roleSelect("sam") + `.value === 'collaborator' && ` + roleSelect("sam") + `.getAttribute('aria-label') === 'Role for sam' && ` + roleSelect("pat") + `.disabled`)
	events := func(before int64, want ...string) {
		t.Helper()
		got := []string{}
		for _, event := range fixture.eng.EventsAfter(before, 0) {
			if event.Actor != "pat" {
				t.Fatalf("event %s by %s", event.Type, event.Actor)
			}
			got = append(got, event.Type)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("events %v, want %v", got, want)
		}
	}

	before := fixture.eng.LastSeq()
	chooseOption(page, `[data-role-select="sam"]`, "owner")
	page.waitFor(personRole("sam", "Owner") + ` && ` + toastText + ` === 'sam is now an owner.'`)
	events(before, flow.EvOwnerAdded, flow.EvCollaboratorRemoved)
	page.check(`document.activeElement === ` + roleSelect("sam"))
	page.waitFor(`!` + roleSelect("pat") + `.disabled && !document.querySelector('[data-last-owner]') && document.querySelector('[data-remove="pat"]')`)
	page.check(`!document.body.textContent.includes('Saved.') && !` + peopleStatus)

	before = fixture.eng.LastSeq()
	chooseOption(page, `[data-role-select="sam"]`, "collaborator")
	page.waitFor(personRole("sam", "Collaborator") + ` && ` + toastText + ` === 'sam is now a collaborator.'`)
	events(before, flow.EvCollaboratorAdded, flow.EvOwnerRemoved)
	if operators := fixture.eng.Config().Operators; strings.Join(operators, ",") != "operator,planner" {
		t.Fatalf("operators changed: %v", operators)
	}
	page.check(`!document.body.textContent.includes('Saved.')`)
}

func TestBoardPagePeopleLastOwner(t *testing.T) {
	boardBrowserPath(t)
	var demote atomic.Bool
	var fixture *boardSessionBrowser
	fixture = newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") },
		func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/workstreams/default/owners/remove" && demote.CompareAndSwap(true, false) {
					if _, err := fixture.eng.RemoveOwner(r.Context(), "operator", "", "default", "sam"); err != nil {
						t.Errorf("remove the other owner: %v", err)
					}
				}
				next.ServeHTTP(w, r)
			})
		})
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	page.check(personRow("pat") + `.querySelector('[data-last-owner]')?.textContent === 'The last owner cannot be demoted or removed. Make someone else an owner first.'`)
	page.check(roleSelect("pat") + `.disabled && document.getElementById(` + roleSelect("pat") + `.getAttribute('aria-describedby'))?.dataset.lastOwner !== undefined && !document.querySelector('[data-remove="pat"]')`)

	boardRequireResult(t)(fixture.eng.AddOwner(t.Context(), "operator", "", "default", "sam"))
	page.waitFor(personRole("sam", "Owner") + ` && !` + roleSelect("pat") + `.disabled`)
	page.allowErrors(browserErrorEntry{"/v1/workstreams/default/owners/remove", 409})
	demote.Store(true)
	before := fixture.eng.LastSeq()
	chooseOption(page, `[data-role-select="pat"]`, "collaborator")
	page.waitFor(`document.querySelector('[data-confirm-self="pat"]')`)
	page.click(`[data-confirm-self="pat"] [data-confirm-self-apply]`)
	page.waitFor(peopleStatus + `?.includes(` + strconv.Quote(flow.LastOwnerRefusal) + `)`)
	page.waitFor(personRole("pat", "Owner") + ` && !` + personRow("sam") + ` && ` + roleSelect("pat") + `.disabled`)
	got := []string{}
	for _, event := range fixture.eng.EventsAfter(before, 0) {
		got = append(got, event.Type+":"+event.Actor)
	}
	if want := []string{flow.EvCollaboratorAdded + ":pat", flow.EvOwnerRemoved + ":operator", flow.EvCollaboratorRemoved + ":pat"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events %v, want %v", got, want)
	}
	fixture.eng.View(func(st *flow.State) {
		if owners := st.Workstreams["default"].Owners; len(owners) != 1 || owners[0] != "pat" || st.IsActiveCollaborator(fixture.eng.Config(), "default", "pat") {
			t.Fatalf("owners %v", owners)
		}
	})
}

func TestBoardPagePeopleUndoOnlyWhatChanged(t *testing.T) {
	boardBrowserPath(t)
	var stale atomic.Bool
	var fixture *boardSessionBrowser
	fixture = newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") },
		func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/workstreams/default/collaborators/add" && stale.Load() {
					if _, err := fixture.eng.AddCollaborator(r.Context(), "operator", "", "default", "pat"); err != nil {
						t.Errorf("add pat as a collaborator elsewhere: %v", err)
					}
				}
				if r.Method == http.MethodPost && r.URL.Path == "/v1/workstreams/default/owners/remove" && stale.CompareAndSwap(true, false) {
					if _, err := fixture.eng.RemoveOwner(r.Context(), "operator", "", "default", "sam"); err != nil {
						t.Errorf("remove the other owner: %v", err)
					}
				}
				next.ServeHTTP(w, r)
			})
		})
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	boardRequireResult(t)(fixture.eng.AddOwner(t.Context(), "operator", "", "default", "sam"))
	page.waitFor(personRole("sam", "Owner") + ` && ` + personRole("pat", "Owner") + ` && !` + roleSelect("pat") + `.disabled`)
	page.allowErrors(browserErrorEntry{"/v1/workstreams/default/owners/remove", 409})
	stale.Store(true)
	before := fixture.eng.LastSeq()
	chooseOption(page, `[data-role-select="pat"]`, "collaborator")
	page.waitFor(`document.querySelector('[data-confirm-self="pat"]')`)
	page.click(`[data-confirm-self="pat"] [data-confirm-self-apply]`)
	page.waitFor(peopleStatus + `?.includes(` + strconv.Quote(flow.LastOwnerRefusal) + `)`)
	got := []string{}
	for _, event := range fixture.eng.EventsAfter(before, 0) {
		got = append(got, event.Type+":"+event.Actor)
	}
	if want := []string{flow.EvCollaboratorAdded + ":operator", flow.EvOwnerRemoved + ":operator"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events %v, want %v", got, want)
	}
	fixture.eng.View(func(st *flow.State) {
		if owners := st.Workstreams["default"].Owners; len(owners) != 1 || owners[0] != "pat" || !st.IsActiveCollaborator(fixture.eng.Config(), "default", "pat") {
			t.Fatalf("undo removed a role the action did not grant: owners %v", owners)
		}
	})
}

func TestBoardPagePeopleRetryReplaysRequest(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "kim"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	const lost = `'Could not confirm the action. Retry to check its result.'`
	loseResponses := func(path string) {
		t.Helper()
		page.eval(`(() => { const original = window.fetch; let lost = 3; window.fetch = function (input, init) {
			const response = original.apply(this, arguments);
			if (init?.method !== 'POST' || !String(input).endsWith(` + strconv.Quote(path) + `) || lost <= 0) return response;
			lost--;
			return response.then(() => { throw new TypeError('Failed to fetch'); });
		}; return true; })()`)
	}
	replayed := func(path, actor string) {
		t.Helper()
		var posts []browserPost
		for _, post := range fixture.requests.apiPosts() {
			if post.Path == path && strings.Contains(post.Body, `"`+actor+`"`) {
				posts = append(posts, post)
			}
		}
		if len(posts) != 4 {
			t.Fatalf("%s posts for %s = %d, want 3 lost attempts and 1 retry: %v", path, actor, len(posts), posts)
		}
		for _, post := range posts {
			if post.Key != posts[0].Key || post.Body != posts[0].Body || post.Status != http.StatusOK {
				t.Fatalf("retry did not replay the original request: %v", posts)
			}
		}
	}
	events := func(before int64, want ...string) {
		t.Helper()
		got := []string{}
		for _, event := range fixture.eng.EventsAfter(before, 0) {
			got = append(got, event.Type)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("events %v, want %v", got, want)
		}
	}

	loseResponses("/v1/workstreams/default/owners/add")
	before := fixture.eng.LastSeq()
	chooseOption(page, `[data-role-select="sam"]`, "owner")
	page.waitFor(peopleStatus + ` === ` + lost + ` && ` + actionButton("role:sam") + `?.textContent === 'Retry: Change role' &&
		` + actionButton("role:sam") + `.getAttribute('aria-label') === 'Retry: Change role for sam' && !` + actionButton("role:sam") + `.disabled`)
	page.click(actionSelector("role:sam"))
	page.waitFor(personRole("sam", "Owner") + ` && ` + toastText + ` === 'sam is now an owner.' && !` + actionButton("role:sam"))
	events(before, flow.EvOwnerAdded, flow.EvCollaboratorRemoved)
	replayed("/v1/workstreams/default/owners/add", "sam")

	loseResponses("/v1/workstreams/default/collaborators/remove")
	before = fixture.eng.LastSeq()
	removePerson(page, "kim")
	page.waitFor(peopleStatus + ` === ` + lost + ` && ` + actionButton("remove-person") + `?.textContent === 'Retry: Remove' && !` + actionButton("remove-person") + `.disabled`)
	page.click(actionSelector("remove-person"))
	page.waitFor(`!` + personRow("kim") + ` && ` + toastText + ` === 'Removed kim.'`)
	events(before, flow.EvCollaboratorRemoved)
	replayed("/v1/workstreams/default/collaborators/remove", "kim")
}

func TestBoardPagePeopleReadOnly(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	ok(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "kim-sub"), "kim", "", "default", "Please add me."))
	page := fixture.page
	readOnly := func() {
		t.Helper()
		page.waitFor(viewsPeople)
		openPeople(page)
		page.check(personRole("pat", "Owner") + ` && ` + personRole("sam", "Collaborator") + ` && ` + noPeopleControls + ` && !document.querySelector('[data-access-request]')`)
		page.check(personRow("sam") + `.querySelector('[data-role-text]').textContent === 'Collaborator'`)
		closePeople(page)
	}
	page.open("/?workstream=default")
	readOnly()
	page.check(`!` + requestAccessButton)

	fixture.issue("sam", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(sessionUI + `?.textContent === 'Signed in as sam'`)
	readOnly()
	page.check(`!` + requestAccessButton)
	page.allowErrors(browserErrorEntry{"/v1/whoami", 401})
	page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
	page.waitFor(`document.querySelector('[data-auth="anonymous"]')`)

	fixture.issue("reader", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(sessionUI + `?.textContent === 'Signed in as reader' && ` + requestAccessButton)
	readOnly()
}

func TestBoardPagePeopleOperator(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	fixture.issue("operator", time.Now().Add(time.Hour))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(sessionUI + `?.textContent === 'Signed in as operator' && ` + managesPeople)
	page.check(`!` + requestAccessButton)
	openPeople(page)
	page.check(`document.querySelector('[data-operators-note]') && ` + actionButton("add-person") + ` && !` + personRow("operator") + ` && ` + roleSelect("pat") + `.disabled`)
	addPerson(page, "sam")
	page.waitFor(personRole("sam", "Collaborator"))
	chooseOption(page, `[data-role-select="sam"]`, "owner")
	page.waitFor(personRole("sam", "Owner") + ` && !` + personRow("operator"))
	removePerson(page, "sam")
	page.waitFor(`!` + personRow("sam"))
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
	page.waitFor(sessionUI + `?.textContent === 'Signed in as pat' && ` + viewsPeople)
	page.check(`!document.querySelector('[data-people-pending]') && !` + requestAccessButton)
	openPeople(page)
	page.check(personRole("pat", "Owner") + ` && ` + personRole("sam", "Collaborator") + ` && ` + noPeopleControls)
}

func TestBoardPagePeopleSearch(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) {
		cfg.SignIn = true
		cfg.Operators = append(cfg.Operators, "planner")
		cfg.ServiceActors = map[string]bool{"service": true}
	})
	ok := boardRequireResult(t)
	ok(fixture.eng.CreateWorkstream(t.Context(), "alex", "", "team", flow.PartialLimits{}))
	ok(fixture.eng.AddCollaborator(t.Context(), "alex", "", "team", "alana"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	const field = `document.querySelector('[data-add-person] input[name="actor"]')`
	options := `Array.from(document.querySelectorAll('[role="listbox"] [role="option"]')).map(option => option.textContent).join()`
	page.check(field + `.labels[0]?.textContent.includes('Search people or enter an address') && ` + field + `.getAttribute('role') === 'combobox'`)
	page.focus(`[data-add-person] input[name="actor"]`)
	page.typeText("a")
	page.waitFor(options + ` === 'alana,alex,operator,planner'`)
	page.typeText("l")
	page.waitFor(options + ` === 'alana,alex'`)
	page.typeText("e")
	page.waitFor(options + ` === 'alex'`)
	page.click(`[role="listbox"] [role="option"]`)
	page.waitFor(field + `.value === 'alex' && !document.querySelector('[role="listbox"]')`)
	chooseOption(page, `[data-add-person] select[name="add-role"]`, "owner")
	page.check(actionButton("add-person") + `.getAttribute('aria-label') === 'Add person as owner'`)
	before := fixture.eng.LastSeq()
	page.click(actionSelector("add-person"))
	page.waitFor(personRole("alex", "Owner") + ` && ` + field + `.value === '' && ` + toastText + ` === 'Added alex as an owner.'`)
	if events := fixture.eng.EventsAfter(before, 0); len(events) != 1 || events[0].Type != flow.EvOwnerAdded || events[0].Actor != "pat" {
		t.Fatalf("add owner events = %+v", events)
	}

	chooseOption(page, `[data-add-person] select[name="add-role"]`, "collaborator")
	page.allowErrors(browserErrorEntry{"/v1/workstreams/default/collaborators/add", 400})
	before = fixture.eng.LastSeq()
	addPerson(page, "service")
	page.waitFor(peopleStatus + `?.includes('cannot add collaborator: reserved service identity')`)
	page.check(field + `.value === 'service'`)
	fixture.noEventsSince(before)
	addPerson(page, "robin@example.com")
	page.waitFor(personRole("robin@example.com", "Collaborator") + ` && ` + toastText + ` === 'Added robin@example.com as a collaborator.' && !` + peopleStatus)
	page.check(`!document.body.textContent.includes('Saved.')`)
}

func TestBoardPagePeopleRequests(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	ok := boardRequireResult(t)
	ok(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "kim-sub"), "kim", "", "default", "Can I help with the intake work?"))
	ok(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "lee-sub"), "lee", "", "default", ""))
	ok(fixture.eng.AddOwner(t.Context(), "operator", "", "default", "lee"))
	pendingID := func(requester string) string {
		t.Helper()
		var id string
		fixture.eng.View(func(st *flow.State) {
			for _, request := range st.AccessRequestsFor(fixture.eng.Config(), "default", requester) {
				if request.Requester == requester && request.Status == flow.AccessPending {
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
	page.open("/?workstream=default")
	fixture.issue("lee", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(sessionUI + `?.textContent === 'Signed in as lee' && document.querySelector('[data-people-pending="2"]')`)
	openPeople(page)
	page.waitFor(`document.querySelector('[data-access-request="` + kim + `"]')`)
	page.check(`!document.querySelector('[data-access-request="` + lee + `"]')`)
	closePeople(page)
	page.allowErrors(browserErrorEntry{"/v1/whoami", 401})
	page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
	page.waitFor(`document.querySelector('[data-auth="anonymous"]')`)

	fixture.issue("pat", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(sessionUI + `?.textContent === 'Signed in as pat' && document.querySelector('[data-people-pending="2"]')`)
	openPeople(page)
	request := `document.querySelector('[data-access-request="` + kim + `"]')`
	page.waitFor(request + `?.textContent.includes('kim asks to collaborate: “Can I help with the intake work?”') && document.querySelector('[data-access-request="` + lee + `"]')`)
	page.check(actionButton("approve-access:"+kim) + `.textContent === 'Approve as collaborator' && document.querySelector('[data-grant="` + kim + `"]').getAttribute('aria-label') === 'Role to grant kim'`)
	chooseOption(page, `[data-grant="`+kim+`"]`, "owner")
	page.waitFor(actionButton("approve-access:"+kim) + `.textContent === 'Approve as owner' && ` + actionButton("approve-access:"+kim) + `.getAttribute('aria-label') === 'Approve kim as owner'`)
	before := fixture.eng.LastSeq()
	page.click(actionSelector("approve-access:" + kim))
	page.waitFor(personRole("kim", "Owner") + ` && !` + request + ` && ` + toastText + ` === 'Approved kim as an owner.'`)
	got := []string{}
	for _, event := range fixture.eng.EventsAfter(before, 0) {
		got = append(got, event.Type)
	}
	if want := []string{flow.EvAccessApproved, flow.EvCollaboratorAdded, flow.EvOwnerAdded, flow.EvCollaboratorRemoved}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("approve as owner events %v, want %v", got, want)
	}

	page.click(`[data-decline="` + lee + `"]`)
	page.waitFor(`document.querySelector('[data-confirm-decline="` + lee + `"]')?.textContent.includes('Decline lee’s request?') && document.activeElement?.name === 'reason'`)
	fillWorkstreamAction(page, "decline-access:"+lee, "reason", "Already an owner.")
	page.click(actionSelector("decline-access:" + lee))
	page.waitFor(`!document.querySelector('[data-access-request="` + lee + `"]') && !document.querySelector('[data-people-pending]')`)
	fixture.eng.View(func(st *flow.State) {
		if request := st.AccessRequest(lee); request.Status != flow.AccessDeclined || request.Reason != "Already an owner." || request.DecidedBy != "pat" {
			t.Fatalf("declined request = %+v", request)
		}
	})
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
	const addField = `document.querySelector('[data-add-person] input[name="actor"]')`
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	page.waitFor(personRole("sam", "Collaborator") + ` && ` + actionButton("approve-access:"+kim) + ` && ` + actionButton("approve-access:"+lee))

	before := fixture.eng.LastSeq()
	page.click(`[data-remove="sam"]`)
	page.waitFor(`document.querySelector('[data-confirm-remove="sam"]')?.textContent.includes('Remove sam from this workstream?')`)
	page.check(`document.activeElement?.dataset.action === 'remove-person' && document.activeElement.getAttribute('aria-label') === 'Remove sam' && document.activeElement.textContent === 'Remove'`)
	page.click(`[data-confirm-remove="sam"] button:not([data-action])`)
	page.waitFor(`!document.querySelector('[data-confirm-remove="sam"]') && document.activeElement === document.querySelector('[data-remove="sam"]')`)
	page.check(`document.activeElement.textContent === 'Remove…' && document.activeElement.getAttribute('aria-label') === 'Remove sam…'`)
	fixture.noEventsSince(before)

	removePerson(page, "sam")
	page.waitFor(`!` + personRow("sam") + ` && document.activeElement === ` + addField)
	if events := fixture.eng.EventsAfter(before, 0); len(events) != 1 || events[0].Type != flow.EvCollaboratorRemoved || events[0].Actor != "pat" {
		t.Fatalf("remove events = %+v", events)
	}

	page.click(actionSelector("approve-access:" + kim))
	page.waitFor(`!` + actionButton("approve-access:"+kim) + ` && document.activeElement === ` + addField)

	page.click(`[data-decline="` + lee + `"]`)
	page.waitFor(`document.querySelector('[data-confirm-decline="` + lee + `"]')`)
	page.click(actionSelector("decline-access:" + lee))
	page.waitFor(`!document.querySelector('[data-access-request="` + lee + `"]') && document.activeElement === ` + addField)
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
	page.waitFor(managesPeople)
	openPeople(page)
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
	page.waitFor(peopleSummary + `?.getAttribute('aria-label') === 'Manage people: 1 owner, 0 collaborators'`)
	if create.started.Load() != 1 || create.aborted.Load() != 0 {
		t.Fatalf("create posts = %d aborted = %d, want 1 and 0", create.started.Load(), create.aborted.Load())
	}
}

// containedContrast returns a JS expression for the WCAG contrast ratio between a contained button's text and fill,
// compositing a partly transparent text colour over the fill so the measured value matches what a reader sees.
func containedContrast(selector string) string {
	return `(() => {
		const style = getComputedStyle(document.querySelector(` + strconv.Quote(selector) + `));
		const parse = value => { const parts = value.match(/[\d.]+/g).map(Number); if (parts.length < 4) parts.push(1); return parts; };
		const channel = v => { v /= 255; return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); };
		const luminance = ([r, g, b]) => 0.2126 * channel(r) + 0.7152 * channel(g) + 0.0722 * channel(b);
		const fill = parse(style.backgroundColor);
		const text = parse(style.color);
		const composited = [0, 1, 2].map(i => text[i] * text[3] + fill[i] * (1 - text[3]));
		const high = Math.max(luminance(composited), luminance(fill));
		const low = Math.min(luminance(composited), luminance(fill));
		return (high + 0.05) / (low + 0.05);
	})()`
}

func injectCollaborator(workstream, collaborator string) func(http.Handler) http.Handler {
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
					if ws, ok := entry.(map[string]any); ok && ws["name"] == workstream {
						collaborators, _ := ws["collaborators"].([]any)
						ws["collaborators"] = append(collaborators, collaborator)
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

// TestBoardPagePeopleButtonContrast measures the contained primary Add button and the contained error Remove-confirm
// button's own fill and text colours and asserts the theme keeps each at least at the WCAG AA 4.5:1 minimum in both
// light and dark mode. The error button is covered because MUI's default red fails the ratio in dark.
func TestBoardPagePeopleButtonContrast(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	boardRequireResult(t)(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	page := fixture.page
	page.media("light")
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	const add = `[data-action="add-person"]`
	const remove = `[data-action="remove-person"]`
	// Open sam's remove confirmation first, so its contained error button is on screen before the Add field's
	// autocomplete popup can overlap the click target.
	page.waitFor(personRole("sam", "Collaborator"))
	page.click(`[data-remove="sam"]`)
	page.waitFor(`document.activeElement?.dataset.action === 'remove-person'`)
	page.focus(`[data-add-person] input[name="actor"]`)
	page.typeText("sam")
	page.waitFor(actionButton("add-person") + ` && !` + actionButton("add-person") + `.disabled`)
	page.waitFor(`getComputedStyle(document.querySelector(` + strconv.Quote(add) + `)).backgroundColor === 'rgb(106, 58, 153)'`)
	page.check(containedContrast(add) + ` >= 4.5`)
	page.waitFor(`getComputedStyle(document.querySelector(` + strconv.Quote(remove) + `)).backgroundColor === 'rgb(148, 38, 59)'`)
	page.check(containedContrast(remove) + ` >= 4.5`)
	page.media("dark")
	page.waitFor(`getComputedStyle(document.querySelector(` + strconv.Quote(add) + `)).backgroundColor === 'rgb(217, 191, 255)'`)
	page.check(containedContrast(add) + ` >= 4.5`)
	page.waitFor(`getComputedStyle(document.querySelector(` + strconv.Quote(remove) + `)).backgroundColor === 'rgb(255, 182, 193)'`)
	page.check(containedContrast(remove) + ` >= 4.5`)
}

// hideEvents drops matching events from /v1/events, as if they had aged out of the board's loaded window.
func hideEvents(hide func(event map[string]any) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/events" {
				next.ServeHTTP(w, r)
				return
			}
			r = r.Clone(r.Context())
			r.Header.Del("Accept-Encoding")
			r.Header.Del("If-None-Match")
			recorded := httptest.NewRecorder()
			next.ServeHTTP(recorded, r)
			body := recorded.Body.Bytes()
			var events []map[string]any
			if recorded.Code == http.StatusOK && json.Unmarshal(body, &events) == nil {
				kept := []map[string]any{}
				for _, event := range events {
					if !hide(event) {
						kept = append(kept, event)
					}
				}
				body, _ = json.Marshal(kept)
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

func addedByText(actor string) string {
	return personRow(actor) + `?.querySelector('[data-added-by]')?.textContent`
}

// TestBoardPagePeopleAddedBy shows "added by NAME on DATE" for the add that established each person's current
// membership, and nothing where the events do not record that add: a collaborator injected into the board without an
// event, and a person whose original add is outside the loaded events but who was promoted inside them. A promotion
// does not replace the original adder, and a removal clears the credit so a re-add names whoever re-added them.
func TestBoardPagePeopleAddedBy(t *testing.T) {
	boardBrowserPath(t)
	outsideWindow := func(event map[string]any) bool {
		data, _ := event["data"].(map[string]any)
		return event["type"] == flow.EvCollaboratorAdded && data["actor"] == "kim"
	}
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") },
		injectCollaborator("default", "zzz"), hideEvents(outsideWindow))
	ctx := t.Context()
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(ctx, "operator", "", "default", "sam"))
	ok(fixture.eng.AddOwner(ctx, "pat", "", "default", "sam"))
	ok(fixture.eng.RemoveCollaborator(ctx, "pat", "", "default", "sam"))
	ok(fixture.eng.AddCollaborator(ctx, "operator", "", "default", "kim"))
	ok(fixture.eng.AddOwner(ctx, "pat", "", "default", "kim"))
	ok(fixture.eng.RemoveCollaborator(ctx, "pat", "", "default", "kim"))
	ok(fixture.eng.AddCollaborator(ctx, "operator", "", "default", "ray"))
	ok(fixture.eng.RemoveCollaborator(ctx, "operator", "", "default", "ray"))
	readd := fixture.eng.LastSeq()
	ok(fixture.eng.AddCollaborator(ctx, "pat", "", "default", "ray"))
	readdAt := fixture.eng.EventsAfter(readd, 0)[0].At
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	page.waitFor(personRole("sam", "Owner") + ` && ` + personRole("kim", "Owner") + ` && ` + personRole("ray", "Collaborator") + ` && ` + personRow("zzz"))
	page.check(addedByText("pat") + `?.startsWith('added by operator on ')`)
	page.check(addedByText("sam") + `?.startsWith('added by operator on ')`)
	page.check(addedByText("ray") + ` === 'added by pat on ' + new Date(` + strconv.FormatInt(readdAt.UnixMilli(), 10) + `).toLocaleDateString()`)
	page.check(addedByText("kim") + ` === undefined`)
	page.check(addedByText("zzz") + ` === undefined`)
}

// TestBoardPagePeopleRoleChangeFeed checks a role change reads as one line naming the person and both roles, without
// the raw "recorded workstream owner" event type, and that a plain removal still reads as a removal.
func TestBoardPagePeopleRoleChangeFeed(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	boardRequireResult(t)(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	chooseOption(page, `[data-role-select="sam"]`, "owner")
	page.waitFor(personRole("sam", "Owner") + ` && ` + toastText + ` === 'sam is now an owner.'`)
	closePeople(page)
	page.eval(`document.querySelector('[data-key="events:toggle"]').click(); true`)
	const list = `document.getElementById('events-list')`
	page.waitFor(list + ` && ` + list + `.textContent.includes('changed sam from collaborator to owner')`)
	page.check(`!` + list + `.textContent.includes('recorded workstream owner')`)
	page.check(`Array.from(` + list + `.querySelectorAll('li')).filter(row => row.textContent.includes('sam') && row.textContent.includes('owner')).length === 1`)
	openPeople(page)
	removePerson(page, "sam")
	page.waitFor(`!` + personRow("sam"))
	closePeople(page)
	page.waitFor(list + `.textContent.includes('removed sam as an owner of default')`)
}

// TestBoardPagePeopleRoleChangeFocus promotes a collaborator whose name sorts the row to a new position and checks
// focus follows the person's role selector there, with the toast's aria-live region announcing the new role.
func TestBoardPagePeopleRoleChangeFocus(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	boardRequireResult(t)(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "amy"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	page.check(personRow("pat") + `.compareDocumentPosition(` + personRow("amy") + `) & Node.DOCUMENT_POSITION_FOLLOWING`)
	chooseOption(page, `[data-role-select="amy"]`, "owner")
	page.waitFor(personRole("amy", "Owner") + ` && ` + toastText + ` === 'amy is now an owner.'`)
	page.waitFor(`document.querySelector('[data-toast]')?.getAttribute('aria-live') === 'polite'`)
	page.waitFor(`document.activeElement === ` + roleSelect("amy"))
	page.check(personRow("amy") + `.compareDocumentPosition(` + personRow("pat") + `) & Node.DOCUMENT_POSITION_FOLLOWING`)
}

func slowBoard(slow *atomic.Bool, delay time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/board" && slow.Load() {
				time.Sleep(delay)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// TestBoardPagePeopleRoleChangeFocusDemotion demotes an owner whose row drops below another owner's into the
// collaborator group and checks focus follows the person's role selector to its new position after the rows
// re-sort, with the toast's aria-live region announcing the new role. The board refresh is slowed so the re-sort,
// which moves the focused row in the DOM, lands well after the action has reported success.
func TestBoardPagePeopleRoleChangeFocusDemotion(t *testing.T) {
	boardBrowserPath(t)
	var slow atomic.Bool
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") },
		slowBoard(&slow, 1500*time.Millisecond))
	boardRequireResult(t)(fixture.eng.AddOwner(t.Context(), "operator", "", "default", "amy"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	// Owners sort alphabetically, so amy starts above pat; both are owners, so neither selector is the last-owner lock.
	page.waitFor(personRole("amy", "Owner") + ` && ` + personRole("pat", "Owner") + ` && !` + roleSelect("amy") + `.disabled`)
	page.check(personRow("amy") + `.compareDocumentPosition(` + personRow("pat") + `) & Node.DOCUMENT_POSITION_FOLLOWING`)
	slow.Store(true)
	chooseOption(page, `[data-role-select="amy"]`, "collaborator")
	page.waitFor(toastText + ` === 'amy is now a collaborator.' && ` + personRole("amy", "Owner"))
	page.waitFor(personRole("amy", "Collaborator"))
	page.waitFor(`document.querySelector('[data-toast]')?.getAttribute('aria-live') === 'polite'`)
	page.waitFor(`document.activeElement === ` + roleSelect("amy") + ` && ` + roleSelect("amy") + `.value === 'collaborator'`)
	// The demoted row has moved below pat, the remaining owner, and focus landed on amy's selector there.
	page.check(personRow("pat") + `.compareDocumentPosition(` + personRow("amy") + `) & Node.DOCUMENT_POSITION_FOLLOWING`)
}

// TestBoardPagePeopleSelfChange checks that demoting or removing yourself asks for a confirmation naming the loss of
// people-management access, that cancelling changes nothing, and that confirming the demotion applies it.
func TestBoardPagePeopleSelfChange(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	boardRequireResult(t)(fixture.eng.AddOwner(t.Context(), "operator", "", "default", "sam"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	page.waitFor(personRole("pat", "Owner") + ` && ` + personRole("sam", "Owner") + ` && !` + roleSelect("pat") + `.disabled`)

	before := fixture.eng.LastSeq()
	chooseOption(page, `[data-role-select="pat"]`, "collaborator")
	page.waitFor(`document.querySelector('[data-confirm-self="pat"]')?.textContent.includes('lose access to managing people')`)
	page.check(`document.activeElement?.dataset.confirmSelfApply !== undefined`)
	fixture.noEventsSince(before)
	page.click(`[data-confirm-self="pat"] button:not([data-confirm-self-apply])`)
	page.waitFor(`!document.querySelector('[data-confirm-self="pat"]') && ` + personRole("pat", "Owner") + ` && document.activeElement === ` + roleSelect("pat"))
	fixture.noEventsSince(before)

	page.click(`[data-remove="pat"]`)
	page.waitFor(`document.querySelector('[data-confirm-remove="pat"]')?.textContent.includes('You will lose access to managing people')`)
	page.click(`[data-confirm-remove="pat"] button:not([data-action])`)
	page.waitFor(`!document.querySelector('[data-confirm-remove="pat"]') && ` + personRole("pat", "Owner"))
	fixture.noEventsSince(before)

	chooseOption(page, `[data-role-select="pat"]`, "collaborator")
	page.waitFor(`document.querySelector('[data-confirm-self="pat"]')`)
	page.click(`[data-confirm-self="pat"] [data-confirm-self-apply]`)
	page.waitFor(personRole("pat", "Collaborator") + ` && !` + roleSelect("pat") + ` && document.activeElement === ` + personRow("pat") + `.querySelector('[data-role-text]')`)
	fixture.eng.View(func(st *flow.State) {
		if owners := st.Workstreams["default"].Owners; len(owners) != 1 || owners[0] != "sam" {
			t.Fatalf("owners after self-demote %v", owners)
		}
	})
}

// TestBoardPagePeopleSelfRemoveFocus checks that removing yourself, which unmounts the add-person field the removal
// would otherwise refocus, lands focus on the dialog heading instead of the page body.
func TestBoardPagePeopleSelfRemoveFocus(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	boardRequireResult(t)(fixture.eng.AddOwner(t.Context(), "operator", "", "default", "sam"))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(managesPeople)
	openPeople(page)
	page.waitFor(personRole("pat", "Owner") + ` && ` + personRole("sam", "Owner"))
	page.click(`[data-remove="pat"]`)
	page.waitFor(`document.querySelector('[data-confirm-remove="pat"] [data-action]')`)
	page.click(`[data-confirm-remove="pat"] [data-action]`)
	page.waitFor(`!` + personRow("pat") + ` && document.activeElement === ` + peopleDialog + `?.querySelector('h2')`)
}

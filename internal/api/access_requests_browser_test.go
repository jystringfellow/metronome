package api_test

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBoardPageAccessRequest(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") })
	page := fixture.page
	signOut := func() {
		page.allowErrors(browserErrorEntry{"/v1/whoami", 401})
		page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
		page.waitFor(`document.querySelector('[data-auth="anonymous"]')`)
	}
	fixture.issue("reader", time.Now().Add(time.Hour))
	page.open("/?workstream=default")
	fixture.signIn()
	page.waitFor(requestAccessButton + ` && ` + viewsPeople)

	const requestDialog = `document.querySelector('[data-dialog="request-access"] [role="dialog"]')`
	page.click(`[data-header-access] [data-key="request-access"]`)
	page.waitFor(requestDialog + ` && document.activeElement?.name === 'message'`)
	page.check(`!document.querySelector('[data-header-access]').contains(` + requestDialog + `) && document.getElementById(` + requestDialog + `.getAttribute('aria-labelledby')).textContent === 'Request collaborator access' &&
		` + requestDialog + `.querySelector('[data-action="request-access"]').getAttribute('aria-label') === 'Send access request'`)
	for range 4 {
		page.key("Shift+Tab")
		page.check(requestDialog + `.contains(document.activeElement)`)
	}
	page.key("Escape")
	page.waitFor(`!document.querySelector('[data-dialog="request-access"]') && document.activeElement === ` + requestAccessButton)

	before := fixture.eng.LastSeq()
	requestAccess(page, "I can review docs.")
	page.waitFor(`document.querySelector('[data-header-access] [data-access-mine="pending"]')?.textContent === 'Request pending' && ` + actionButton("withdraw-access"))
	page.waitFor(`!document.querySelector('[data-dialog="request-access"]')`)
	page.check(`Array.from(document.querySelectorAll('[data-workstream-status]')).every(line => !line.textContent.includes('Saved'))`)
	page.waitFor(toastText + ` === 'Access requested.'`)
	events := fixture.eng.EventsAfter(before, 0)
	if len(events) != 1 || events[0].Type != flow.EvAccessRequested || events[0].Actor != "reader" || events[0].Auth == nil {
		t.Fatalf("board request events = %+v", events)
	}
	page.check(`!` + requestAccessButton + ` && !` + actionButton("request-access"))

	page.click(actionSelector("withdraw-access"))
	page.waitFor(`document.querySelector('[data-access-mine="withdrawn"]') && ` + requestAccessButton)
	requestAccess(page, "")
	page.waitFor(`document.querySelector('[data-access-mine="pending"]')`)
	var pending string
	fixture.eng.View(func(st *flow.State) {
		for _, request := range st.AccessRequestsFor(fixture.eng.Config(), "default", "reader") {
			if request.Status == flow.AccessPending {
				pending = request.ID
			}
		}
	})
	if pending == "" {
		t.Fatal("no pending request after asking again")
	}
	page.check(`!document.querySelector('[data-people-pending]')`)
	openPeople(page)
	page.check(`!` + actionButton("approve-access:"+pending) + ` && !document.querySelector('[data-decline], [data-access-request]')`)
	closePeople(page)

	signOut()
	fixture.issue("pat", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(`document.querySelector('[data-people-pending="1"]')`)
	openPeople(page)
	page.waitFor(`document.querySelector('[data-access-request="` + pending + `"]')?.textContent.includes('reader asks to collaborate') && ` + actionButton("approve-access:"+pending))
	page.check(`!` + requestAccessButton)
	before = fixture.eng.LastSeq()
	page.click(actionSelector("approve-access:" + pending))
	page.waitFor(personRole("reader", "Collaborator") + ` && !` + actionButton("approve-access:"+pending))
	events = fixture.eng.EventsAfter(before, 0)
	if len(events) != 2 || events[0].Type != flow.EvAccessApproved || events[1].Type != flow.EvCollaboratorAdded || events[0].Actor != "pat" {
		t.Fatalf("board approve events = %+v", events)
	}

	boardRequireResult(t)(fixture.eng.RequestAccess(flow.WithAuth(t.Context(), fixture.issuer.URL, "kim-sub"), "kim", "", "default", "Please add me."))
	var second string
	fixture.eng.View(func(st *flow.State) {
		requests := st.AccessRequestsFor(fixture.eng.Config(), "default", "kim")
		second = requests[len(requests)-1].ID
	})
	page.waitFor(`document.querySelector('[data-access-request="` + second + `"]')?.textContent.includes('Please add me.')`)
	page.click(`[data-decline="` + second + `"]`)
	page.waitFor(`document.querySelector('[data-confirm-decline="` + second + `"]')?.textContent.includes('Decline kim’s request?') && document.activeElement?.name === 'reason'`)
	fillWorkstreamAction(page, "decline-access:"+second, "reason", "Not this quarter.")
	page.click(actionSelector("decline-access:" + second))
	page.waitFor(`!document.querySelector('[data-access-request="` + second + `"]')`)
	fixture.eng.View(func(st *flow.State) {
		if request := st.AccessRequest(second); request.Status != flow.AccessDeclined || request.Reason != "Not this quarter." || request.DecidedBy != "pat" {
			t.Fatalf("declined request = %+v", request)
		}
	})

	closePeople(page)
	signOut()
	fixture.issue("kim", time.Now().Add(time.Hour))
	fixture.signIn()
	page.waitFor(`document.querySelector('[data-access-mine="declined"]')?.textContent.includes('Not this quarter.') && ` + requestAccessButton)
	page.allowErrors(browserErrorEntry{"/v1/workstreams/default/access/request", 409})
	before = fixture.eng.LastSeq()
	requestAccess(page, "")
	page.waitFor(`document.querySelector('[data-dialog="request-access"] [data-workstream-status]')?.textContent.includes('declined; ask again after')`)
	fixture.noEventsSince(before)
}

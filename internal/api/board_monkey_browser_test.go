package api_test

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

const (
	monkeyWorkstream  = "big"
	monkeyMarker      = "monkey-marker-0"
	monkeyServeHeader = "X-Monkey-Serve"
)

var monkeyTitles = []string{
	strings.Repeat("Long title for the board. ", 14),
	"🚀✅ 看板の項目 — עבודה مهمة — e\u0301\u0308",
	`<img src=x onerror=alert(1)> <script>window.monkeyXSS=1</script> &amp;`,
}

func monkeyBrowserPath(t *testing.T) string {
	t.Helper()
	if os.Getenv("METRONOME_MONKEY") != "1" {
		t.Skip("set METRONOME_MONKEY=1 to run the board monkey tests")
	}
	if path := os.Getenv("METRONOME_BROWSER"); path != "" {
		return path
	}
	t.Skip("set METRONOME_BROWSER to a Chromium executable")
	return ""
}

type monkeyFixture struct {
	engine  *flow.Engine
	mem     *store.Memory
	items   []flow.BacklogItem
	ready   []flow.Item
	streams int
}

func monkeyClock() time.Time { return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC) }

func newMonkeyFixture(ctx context.Context) (monkeyFixture, error) {
	fixture := monkeyFixture{mem: store.NewMemory()}
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), fixture.mem, monkeyClock)
	if err != nil {
		return fixture, err
	}
	fixture.engine = eng
	limit := 60
	if _, err := eng.CreateWorkstream(ctx, "pat", "", monkeyWorkstream, flow.PartialLimits{Ready: &limit}); err != nil {
		return fixture, err
	}
	if _, err := eng.CreateWorkstream(ctx, "pat", "", "small", flow.PartialLimits{}); err != nil {
		return fixture, err
	}
	if _, err := eng.SyncBacklog(ctx, "pat", "", "small", []flow.BacklogItem{{Ref: "TEAM-1", Title: "Small workstream item", Owner: "pat", Labels: []string{"triage"}}}); err != nil {
		return fixture, err
	}
	for index := range 52 {
		label := []string{"triage", "team.example", "priority:1"}[index%3]
		if normal, err := flow.NormaliseLabel(label); err != nil || normal != label {
			return fixture, fmt.Errorf("invalid fixture label %q: %v", label, err)
		}
		fixture.items = append(fixture.items, flow.BacklogItem{
			Ref: fmt.Sprintf("ACME-%d", index+1), Title: fmt.Sprintf("%02d %s", index, monkeyTitles[index%len(monkeyTitles)]),
			Owner: "pat", Labels: []string{label},
		})
	}
	fixture.items[0].Title = monkeyMarker
	for round := range 11 {
		items := slices.Clone(fixture.items)
		if round < 10 {
			for index := 1; index < len(items); index++ {
				items[index].Title += fmt.Sprintf(" (revision %d)", round)
			}
		}
		if _, err := eng.IntakeBacklog(ctx, "pat", "", monkeyWorkstream, items); err != nil {
			return fixture, err
		}
	}
	fixture.items = fixture.items[:49]
	if _, err := eng.IntakeBacklog(ctx, "pat", "", monkeyWorkstream, fixture.items); err != nil {
		return fixture, err
	}
	shelved, readyUsage, readyLimit := 0, 0, 0
	eng.View(func(state *flow.State) {
		fixture.streams = len(state.WorkstreamViews())
		readyLimit = state.Workstreams[monkeyWorkstream].Limits().Ready
		readyUsage = state.StageUsage(monkeyWorkstream).Ready
		for _, item := range state.Items {
			if item.Workstream != monkeyWorkstream {
				continue
			}
			switch item.Status {
			case flow.ItemReady:
				fixture.ready = append(fixture.ready, *item)
			case flow.ItemShelved:
				shelved++
			}
		}
	})
	slices.SortFunc(fixture.ready, func(left, right flow.Item) int { return left.Rank - right.Rank })
	if fixture.streams < 2 || readyLimit < 45 || readyUsage < 45 || len(fixture.ready) != len(fixture.items) || shelved < 3 || eng.LastSeq() <= 500 {
		return fixture, fmt.Errorf("fixture: streams=%d limit=%d ready=%d/%d shelved=%d last sequence=%d", fixture.streams, readyLimit, len(fixture.ready), readyUsage, shelved, eng.LastSeq())
	}
	if probe := fixture.ready[0]; probe.Rank != 1 || probe.Title != monkeyMarker {
		return fixture, fmt.Errorf("fixture: wrong rank-one probe: %s %q", probe.ID, probe.Title)
	}
	return fixture, nil
}

type monkeyRoute struct{ method, path, query string }

var monkeyBoardRoute = monkeyRoute{method: http.MethodGet, path: "/v1/board"}

type monkeyInjection struct {
	route              monkeyRoute
	status             int
	delay              time.Duration
	ticket             string
	claimed, delivered bool
}

func (entry *monkeyInjection) matchesStatus(status int) bool {
	// A delayed board refresh can validate its cached snapshot instead of
	// downloading it again. Failure injections still require their exact status.
	return status == entry.status || (entry.route == monkeyBoardRoute &&
		entry.status == http.StatusOK && entry.delay > 0 && status == http.StatusNotModified)
}

type monkeyHold struct {
	started chan string
	release chan struct{}
}

type monkeyService struct {
	handler    http.Handler
	generation int
}

type monkeyServer struct {
	service        atomic.Pointer[monkeyService]
	inFlight       atomic.Int64
	mu             sync.Mutex
	sequence       int
	swapSequence   int
	boardAfterSwap string
	ledger         []*monkeyInjection
	windowUntil    time.Time
	unplanned      bool
	hold           *monkeyHold
	unexpected     []monkeyFinding
}

func monkeyNewService(eng *flow.Engine, mem *store.Memory, generation int) *monkeyService {
	svc := api.NewService()
	svc.Ready(eng, mem)
	return &monkeyService{svc, generation}
}

func (server *monkeyServer) arm(route monkeyRoute, status int, delay time.Duration) *monkeyInjection {
	server.mu.Lock()
	defer server.mu.Unlock()
	entry := &monkeyInjection{route: route, status: status, delay: delay}
	server.ledger = append(server.ledger, entry)
	return entry
}

func (server *monkeyServer) evidence(entry *monkeyInjection) monkeyInjection {
	server.mu.Lock()
	defer server.mu.Unlock()
	return *entry
}

func monkeyAllowedRequest(request *http.Request) bool {
	if request.Method != http.MethodGet {
		return false
	}
	switch request.URL.Path {
	case "/", "/favicon.svg", "/ui-v2", "/ui-v2/":
		return true
	case "/v1/board":
		return request.URL.RawQuery == "" || request.URL.RawQuery == "archived=true"
	case "/v1/whoami":
		return request.URL.RawQuery == ""
	case "/v1/events":
		values := request.URL.Query()
		return len(values) == 2 && len(values["after"]) == 1 && len(values["limit"]) == 1
	}
	for _, prefix := range []string{"/items/", "/ui-v2/items/", "/assets/", "/brand/"} {
		if strings.HasPrefix(request.URL.Path, prefix) {
			return true
		}
	}
	return false
}

func (server *monkeyServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	route := monkeyRoute{request.Method, request.URL.Path, request.URL.RawQuery}
	if !monkeyAllowedRequest(request) {
		server.mu.Lock()
		server.unexpected = append(server.unexpected, monkeyFinding{"unexpected request", route.path, route.method + " ?" + route.query, 0})
		server.mu.Unlock()
		http.NotFound(writer, request)
		return
	}
	if !strings.HasPrefix(route.path, "/v1/") {
		server.service.Load().handler.ServeHTTP(writer, request)
		return
	}
	server.inFlight.Add(1)
	defer server.inFlight.Add(-1)
	server.mu.Lock()
	service := server.service.Load()
	server.sequence++
	ticket := fmt.Sprintf("%d-%d", server.sequence, service.generation)
	if route == monkeyBoardRoute && server.swapSequence != 0 && server.sequence > server.swapSequence && server.boardAfterSwap == "" {
		server.boardAfterSwap = ticket
	}
	var injection *monkeyInjection
	unplanned := server.unplanned && route == monkeyBoardRoute
	if unplanned {
		server.unplanned = false
	} else if time.Now().Before(server.windowUntil) {
		injection = &monkeyInjection{route: route, status: 503}
		server.ledger = append(server.ledger, injection)
	} else {
		for _, armed := range server.ledger {
			if !armed.claimed && armed.route == route {
				injection = armed
				break
			}
		}
	}
	if injection != nil {
		injection.claimed, injection.ticket = true, ticket
	}
	var hold *monkeyHold
	if route.path == "/v1/events" {
		hold, server.hold = server.hold, nil
	}
	server.mu.Unlock()

	writer.Header().Set(monkeyServeHeader, ticket)
	if hold != nil {
		hold.started <- ticket
		select {
		case <-hold.release:
		case <-request.Context().Done():
			return
		}
	}
	if unplanned {
		http.Error(writer, "unplanned failure", http.StatusInternalServerError)
		return
	}
	if injection == nil {
		service.handler.ServeHTTP(writer, request)
		return
	}
	var err error
	if injection.delay != 0 {
		timer := time.NewTimer(injection.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-request.Context().Done():
			return
		}
		response := &monkeyWriteObserver{ResponseWriter: writer}
		service.handler.ServeHTTP(response, request)
		err = response.err
	} else {
		writer.Header().Set("Content-Type", "text/plain")
		writer.WriteHeader(injection.status)
		_, err = io.WriteString(writer, "monkey injected failure\n")
	}
	if err == nil {
		err = http.NewResponseController(writer).Flush()
	}
	if err == nil && request.Context().Err() == nil {
		server.mu.Lock()
		injection.delivered = true
		server.mu.Unlock()
	}
}

type monkeyWriteObserver struct {
	http.ResponseWriter
	err error
}

func (writer *monkeyWriteObserver) Write(data []byte) (int, error) {
	count, err := writer.ResponseWriter.Write(data)
	if err != nil {
		writer.err = err
	}
	return count, err
}

type monkeyFinding struct {
	kind, path, message string
	status              int
}

type monkeyRequest struct {
	id, loader, href, ticket, failure string
	route                             monkeyRoute
	order                             int
	status                            int
	terminal, failed, canceled        bool
}

type monkeyNetworkLog struct {
	browserLogEntry
	Source           string
	NetworkRequestID string `json:"networkRequestId"`
	loader           string
}

type monkeyOracle struct {
	requests  map[string]*monkeyRequest
	order     []*monkeyRequest
	lastStart time.Time
	loader    string
	replaced  map[string]bool
	logs      []monkeyNetworkLog
	findings  []monkeyFinding
	console   map[string]int
	expected  map[string]int
	consumed  map[string]int
}

func newMonkeyOracle() *monkeyOracle {
	return &monkeyOracle{
		requests: make(map[string]*monkeyRequest), replaced: make(map[string]bool),
		console: make(map[string]int), expected: make(map[string]int), consumed: make(map[string]int),
	}
}

func (oracle *monkeyOracle) request(id string) *monkeyRequest {
	if oracle.requests[id] == nil {
		oracle.requests[id] = &monkeyRequest{id: id}
	}
	return oracle.requests[id]
}

func (oracle *monkeyOracle) observe(message boardCDPMessage) {
	var event struct {
		RequestID string `json:"requestId"`
		LoaderID  string `json:"loaderId"`
		Request   struct{ URL, Method string }
		Response  struct {
			Status  int
			Headers map[string]any
		}
		Frame struct {
			LoaderID string `json:"loaderId"`
			ParentID string `json:"parentId"`
		}
		ErrorText string
		Canceled  bool
		Entry     monkeyNetworkLog
		Type      string
		Args      []struct {
			Value       json.RawMessage
			Description string
		}
		ExceptionDetails struct {
			Text      string
			Exception struct{ Description string }
		}
	}
	switch message.Method {
	case "Network.requestWillBeSent", "Network.responseReceived", "Network.loadingFinished", "Network.loadingFailed",
		"Page.frameNavigated", "Log.entryAdded", "Runtime.consoleAPICalled", "Runtime.exceptionThrown":
		if err := json.Unmarshal(message.Params, &event); err != nil {
			oracle.findings = append(oracle.findings, monkeyFinding{"CDP decode", "", err.Error(), 0})
			return
		}
	default:
		return
	}
	switch message.Method {
	case "Network.requestWillBeSent":
		parsed, err := url.Parse(event.Request.URL)
		if err != nil || !strings.HasPrefix(parsed.Path, "/v1/") {
			return
		}
		request := oracle.request(event.RequestID)
		request.href, request.loader = event.Request.URL, event.LoaderID
		request.route = monkeyRoute{event.Request.Method, parsed.Path, parsed.RawQuery}
		request.order = len(oracle.order)
		oracle.order = append(oracle.order, request)
		oracle.lastStart = time.Now()
	case "Network.responseReceived":
		request := oracle.request(event.RequestID)
		request.status = event.Response.Status
		for key, value := range event.Response.Headers {
			if strings.EqualFold(key, monkeyServeHeader) {
				request.ticket, _ = value.(string)
				break
			}
		}
	case "Network.loadingFinished", "Network.loadingFailed":
		request := oracle.request(event.RequestID)
		request.terminal = true
		request.failed = message.Method == "Network.loadingFailed"
		request.canceled, request.failure = event.Canceled, event.ErrorText
	case "Page.frameNavigated":
		if event.Frame.ParentID == "" && event.Frame.LoaderID != "" && event.Frame.LoaderID != oracle.loader {
			if oracle.loader != "" {
				oracle.replaced[oracle.loader] = true
			}
			oracle.loader = event.Frame.LoaderID
		}
	case "Log.entryAdded":
		if event.Entry.Level == "error" {
			event.Entry.loader = oracle.loader
			oracle.logs = append(oracle.logs, event.Entry)
		}
	case "Runtime.consoleAPICalled":
		text := ""
		if len(event.Args) != 0 {
			if err := json.Unmarshal(event.Args[0].Value, &text); err != nil {
				text = event.Args[0].Description
			}
		}
		oracle.console[text]++
		if event.Type == "error" {
			if len(event.Args) == 1 && oracle.expected[text] > oracle.consumed[text] {
				oracle.consumed[text]++
			} else {
				oracle.findings = append(oracle.findings, monkeyFinding{"console.error", "", text, 0})
			}
		}
	case "Runtime.exceptionThrown":
		oracle.findings = append(oracle.findings, monkeyFinding{"exception", "", event.ExceptionDetails.Text + " " + event.ExceptionDetails.Exception.Description, 0})
	}
}

type monkeyVerdict struct {
	findings []monkeyFinding
	judged   map[string]*monkeyRequest
	exempt   map[string]*monkeyRequest
}

func (oracle *monkeyOracle) judge(server *monkeyServer) monkeyVerdict {
	server.mu.Lock()
	defer server.mu.Unlock()
	verdict := monkeyVerdict{append(slices.Clone(oracle.findings), server.unexpected...), make(map[string]*monkeyRequest), make(map[string]*monkeyRequest)}
	add := func(kind, path, detail string, status int) {
		verdict.findings = append(verdict.findings, monkeyFinding{kind, path, detail, status})
	}
	injected := make(map[string]*monkeyInjection)
	observed := make(map[string]bool)
	for _, entry := range server.ledger {
		if entry.delivered {
			injected[entry.ticket] = entry
		}
	}
	for _, request := range oracle.order {
		if !request.terminal {
			add("unfinished /v1 request", request.route.path, request.href, request.status)
			continue
		}
		verdict.judged[request.ticket] = request
		if entry := injected[request.ticket]; entry != nil && !observed[entry.ticket] && !request.failed && entry.route == request.route && entry.matchesStatus(request.status) {
			observed[entry.ticket] = true
			if request.status >= 400 {
				verdict.exempt[request.id] = request
			}
			continue
		}
		if request.status >= 400 || (request.failed && !(request.canceled && oracle.replaced[request.loader])) {
			add("unplanned /v1 failure", request.route.path, request.route.method+" ?"+request.route.query+" "+request.failure, request.status)
		}
	}
	for _, entry := range server.ledger {
		if !observed[entry.ticket] {
			add("armed injection not delivered", entry.route.path, entry.route.method+" ?"+entry.route.query+" (no matching Chromium outcome)", entry.status)
		}
	}
	for _, log := range oracle.logs {
		if log.Source == "network" {
			request := oracle.requests[log.NetworkRequestID]
			if request != nil && strings.HasPrefix(request.route.path, "/v1/") && (request.status >= 400 || request.failed || !request.terminal) {
				continue
			}
		}
		if log.Source == "network" && log.NetworkRequestID == "" {
			if entry, ok := log.httpError(); ok && entry.Status >= 400 && strings.HasPrefix(entry.Path, "/v1/") {
				matches := 0
				for _, request := range oracle.order {
					if request.loader == log.loader && request.href == log.URL && request.status == entry.Status {
						matches++
					}
				}
				if matches == 1 {
					continue
				}
			}
		}
		add("Chromium log error", log.URL, log.Text, 0)
	}
	for text, count := range oracle.expected {
		if oracle.consumed[text] != count {
			add("missing planted console error", "", text, 0)
		}
	}
	return verdict
}

const monkeyRecorder = `(() => {
  const events = [];
  window.__monkey = events;
  window.__monkeyOrigin = performance.timeOrigin;
  const record = (event, extra) => {
    const node = event.target instanceof Element ? event.target : null;
    events.push({type:event.type, trusted:event.isTrusted, key:event.key,
      target:node?.closest('[data-key]')?.dataset.key ?? node?.id,
      value:node?.value, time:performance.now(), href:location.href, width:innerWidth, ...extra});
    if (events.length > 512) events.shift();
  };
  for (const type of ['click','keydown','input','popstate','resize'])
    window.addEventListener(type, event => record(event), true);
  matchMedia('(prefers-color-scheme: dark)').addEventListener('change', event => record(event, {dark:event.matches}));
})()`

type monkeyEvent struct {
	Type, Key, Target, Value, Href string
	Trusted, Dark                  bool
	Time                           float64
	Width                          int
}

type monkeyRun struct {
	fixture          monkeyFixture
	server           *monkeyServer
	oracle           *monkeyOracle
	page             *boardBrowser
	until            time.Time
	seed             uint64
	actions          []monkeyAction
	length           int
	replayable       bool
	lateSentinelRead atomic.Bool
}

func newMonkeyRun(seed uint64, length int) *monkeyRun {
	return &monkeyRun{seed: seed, length: length, server: &monkeyServer{}, oracle: newMonkeyOracle()}
}

func openMonkeyBrowser(t *testing.T, run *monkeyRun) error {
	t.Helper()
	path := monkeyBrowserPath(t)
	fixture, err := newMonkeyFixture(t.Context())
	if err != nil {
		return err
	}
	run.fixture = fixture
	run.server.service.Store(monkeyNewService(fixture.engine, fixture.mem, 1))
	server := httptest.NewServer(run.server)
	t.Cleanup(server.Close)
	run.page, err = newBoardBrowserWith(t, path, server.URL, boardBrowserOptions{
		lossless: true,
		observe:  run.oracle.observe,
		read: func(message boardCDPMessage) {
			if message.Method == "Runtime.consoleAPICalled" && bytes.Contains(message.Params, []byte(`"monkey-late-sentinel"`)) {
				run.lateSentinelRead.Store(true)
			}
		},
	})
	if err != nil {
		return err
	}
	if _, err := run.page.tryCall("Network.enable", nil, true); err != nil {
		return err
	}
	if _, err := run.page.tryCall("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": monkeyRecorder}, true); err != nil {
		return err
	}
	run.until = time.Now().Add(10 * time.Second)
	if err := run.resize(1360); err != nil {
		return err
	}
	return run.media(false)
}

func (run *monkeyRun) finding(kind string, err error) {
	if err != nil {
		run.oracle.findings = append(run.oracle.findings, monkeyFinding{kind, "", err.Error(), 0})
	}
}

func (run *monkeyRun) call(method string, params any) error {
	_, err := run.page.tryCallUntil(method, params, true, run.until)
	return err
}

func (run *monkeyRun) eval(expression string, result any) error {
	value, err := run.page.tryEvalUntil(expression, run.until)
	if err != nil {
		return err
	}
	if result != nil {
		return json.Unmarshal(value, result)
	}
	return nil
}

func (run *monkeyRun) wait(expression string) error {
	return run.page.tryWaitFor(expression, time.Until(run.until))
}

func (run *monkeyRun) check(expression string) error {
	var value bool
	if err := run.eval("Boolean("+expression+")", &value); err != nil {
		return err
	}
	if !value {
		return fmt.Errorf("browser check failed: %s", expression)
	}
	return nil
}

func monkeyKey(key string) string { return `[data-key=` + strconv.Quote(key) + `]` }
func monkeyCard(id string) string { return `[data-card=` + strconv.Quote(id) + `]` }
func monkeyQuery(selector string) string {
	return `document.querySelector(` + strconv.Quote(selector) + `)`
}

func (run *monkeyRun) events() ([]monkeyEvent, error) {
	var events []monkeyEvent
	err := run.eval(`window.__monkey?.splice(0) ?? []`, &events)
	return events, err
}

func (run *monkeyRun) witness(expression string) error {
	return run.wait(`window.__monkey?.some(event => ` + expression + `)`)
}

func (run *monkeyRun) focus(selector string) error {
	return run.wait(`(() => {
		const node=` + monkeyQuery(selector) + `;
		if (!node?.getClientRects().length) return false;
		if (document.activeElement !== node) node.focus();
		return document.activeElement === node;
	})()`)
}

func monkeyVisible(selector string) string {
	return `(() => {const node=` + monkeyQuery(selector) + `; return node?.getClientRects().length && getComputedStyle(node).visibility==='visible'})()`
}

type monkeyPoint struct{ X, Y float64 }

func (run *monkeyRun) clickPoint(selector string) (*monkeyPoint, error) {
	var point *monkeyPoint
	err := run.eval(`(() => {
		const node=`+monkeyQuery(selector)+`;
		if (!node?.getClientRects().length) return null;
		node.scrollIntoView({block:'center',inline:'nearest',behavior:'instant'});
		const rect=node.getBoundingClientRect();
		const x=(Math.max(rect.left,0)+Math.min(rect.right,innerWidth))/2;
		const y=(Math.max(rect.top,0)+Math.min(rect.bottom,innerHeight))/2;
		return node.contains(document.elementFromPoint(x,y)) ? {x,y} : null;
	})()`, &point)
	return point, err
}

func (run *monkeyRun) click(selector string, count int) error {
	if err := run.wait(monkeyVisible(selector)); err != nil {
		return err
	}
	for time.Now().Before(run.until) {
		point, err := run.clickPoint(selector)
		if err != nil {
			return err
		}
		if point != nil {
			return run.dispatchClicks(point, count)
		}
		time.Sleep(min(50*time.Millisecond, time.Until(run.until)))
	}
	return fmt.Errorf("click target is obscured: %s", selector)
}

func (run *monkeyRun) dispatchClicks(point *monkeyPoint, count int) error {
	params := map[string]any{"x": point.X, "y": point.Y, "button": "left"}
	for index := 1; index <= count; index++ {
		params["clickCount"] = index
		for _, kind := range []string{"mousePressed", "mouseReleased"} {
			params["type"] = kind
			if count == 1 {
				if err := run.call("Input.dispatchMouseEvent", params); err != nil {
					return err
				}
			} else if _, err := run.page.sendOnly("Input.dispatchMouseEvent", params); err != nil {
				return err
			}
		}
	}
	return nil
}

func (run *monkeyRun) key(key string, modifiers int) error {
	return run.page.keyWith(key, modifiers, run.until)
}

func (run *monkeyRun) clear(selector string) error {
	if err := run.focus(selector); err != nil {
		return err
	}
	params := map[string]any{"type": "keyDown", "key": "a", "code": "KeyA", "windowsVirtualKeyCode": 65, "commands": []string{"selectAll"}}
	if err := run.call("Input.dispatchKeyEvent", params); err != nil {
		return err
	}
	params["type"] = "keyUp"
	delete(params, "commands")
	if err := run.call("Input.dispatchKeyEvent", params); err != nil {
		return err
	}
	if err := run.key("Backspace", 0); err != nil {
		return err
	}
	valueExpr := monkeyQuery(selector) + `.value`
	if err := run.page.tryWaitFor(valueExpr+` === ''`, time.Until(run.until)-250*time.Millisecond); err != nil {
		var value string
		if valueErr := run.eval(valueExpr, &value); valueErr != nil {
			return fmt.Errorf("clear %s: %w (value unavailable: %v)", selector, err, valueErr)
		}
		if value != "" {
			return fmt.Errorf("clear %s: value remained %q: %w", selector, value, err)
		}
	}
	return nil
}

func (run *monkeyRun) resize(width int) error {
	return run.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 900, "deviceScaleFactor": 1, "mobile": false})
}

func (run *monkeyRun) media(dark bool) error {
	scheme := "light"
	if dark {
		scheme = "dark"
	}
	return run.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{
		{"name": "prefers-color-scheme", "value": scheme}, {"name": "prefers-reduced-motion", "value": "reduce"},
	}})
}

func (run *monkeyRun) monkeyNavigate(path, canonical string) error {
	return run.changeDocument("Page.navigate", map[string]string{"url": run.page.origin + path}, run.page.origin+canonical)
}

func (run *monkeyRun) changeDocument(command string, params any, href string) error {
	var previous float64
	if err := run.eval(`performance.timeOrigin`, &previous); err != nil {
		return err
	}
	if err := run.drainUntil(run.until, func() bool {
		return run.server.inFlight.Load() == 0 && !slices.ContainsFunc(run.oracle.order, func(request *monkeyRequest) bool {
			return request.loader == run.oracle.loader && !request.terminal
		})
	}); err != nil {
		return fmt.Errorf("before document replacement: %w", err)
	}
	if err := run.call(command, params); err != nil {
		return err
	}
	return run.wait(`window.__monkeyOrigin === performance.timeOrigin && performance.timeOrigin !== ` + strconv.FormatFloat(previous, 'f', -1, 64) + ` && location.href === ` + strconv.Quote(href))
}

func (run *monkeyRun) reload() error {
	var href string
	if err := run.eval(`location.href`, &href); err != nil {
		return err
	}
	return run.changeDocument("Page.reload", nil, href)
}

func (run *monkeyRun) initialBoard() error {
	run.until = time.Now().Add(15 * time.Second)
	if err := run.monkeyNavigate("/", "/"); err != nil {
		return err
	}
	if err := run.wait(fmt.Sprintf(`document.querySelector('#updated')?.textContent.startsWith('Last updated') &&
		document.querySelectorAll('.overview-card').length === %d && !document.querySelector('[data-stage]')`, run.fixture.streams)); err != nil {
		return err
	}
	sawWhoami := false
	for _, request := range run.oracle.order {
		if request.route.path == "/v1/whoami" {
			if request.status != 200 || !request.terminal || request.failed {
				return fmt.Errorf("first /v1/whoami did not complete with 200: %+v", request)
			}
			sawWhoami = true
			break
		}
		if request.route.path == "/v1/board" {
			return errors.New("first /v1/board was sent before /v1/whoami")
		}
	}
	if !sawWhoami {
		return errors.New("no /v1/whoami observed")
	}
	if err := run.click(monkeyKey("overview:"+monkeyWorkstream), 1); err != nil {
		return err
	}
	if err := run.wait(monkeyQuery(monkeyCard(run.fixture.ready[0].ID))); err != nil {
		return err
	}
	const primary = 20
	ready := `[data-stage="ready"]`
	accordion := monkeyKey("ready:" + monkeyWorkstream)
	if err := run.check(fmt.Sprintf(`document.querySelectorAll(%q).length === %d && %s?.textContent.trim() === %q`,
		ready+` [data-card]`, primary, monkeyQuery(accordion), fmt.Sprintf("%d more in Ready", len(run.fixture.ready)-primary))); err != nil {
		return err
	}
	var overflow []string
	for _, item := range run.fixture.ready[primary:] {
		overflow = append(overflow, monkeyCard(item.ID))
	}
	if err := run.check(`!` + monkeyQuery(strings.Join(overflow, ","))); err != nil {
		return err
	}
	summary := accordion + ` button`
	if err := run.click(summary, 1); err != nil {
		return err
	}
	if err := run.wait(monkeyQuery(summary) + `?.getAttribute('aria-expanded') === 'true' && ` + monkeyQuery(accordion+` .MuiCollapse-entered`)); err != nil {
		return err
	}
	checks := []string{`!window.monkeyXSS`, `!document.querySelector('#columns img[src="x"],#columns script')`}
	for _, item := range run.fixture.ready[primary:] {
		checks = append(checks, monkeyQuery(accordion+" "+monkeyCard(item.ID))+`?.textContent.includes(`+strconv.Quote(item.Title)+`)`)
	}
	return run.check(strings.Join(checks, " && "))
}

const monkeyClosed = `!document.querySelector('#detail-title') && !location.pathname.startsWith('/items/')`

func (run *monkeyRun) closeDialog() error {
	var open bool
	if err := run.eval(`location.pathname.startsWith('/items/') || !!document.querySelector('#detail-title')`, &open); err != nil || !open {
		return err
	}
	if err := run.wait(`document.querySelector('#detail-title')`); err != nil {
		return err
	}
	if err := run.key("Escape", 0); err != nil {
		return err
	}
	return run.wait(monkeyClosed)
}

func (run *monkeyRun) openRail() error {
	var narrow bool
	if err := run.eval(`innerWidth < 768`, &narrow); err != nil {
		return err
	}
	if narrow {
		if err := run.wait(`document.querySelector('main #rail-toggle')`); err != nil {
			return err
		}
		var open bool
		if err := run.eval(`document.querySelector('main #rail-toggle').getAttribute('aria-expanded') === 'true'`, &open); err != nil {
			return err
		}
		if !open {
			if err := run.click("main #rail-toggle", 1); err != nil {
				return err
			}
		}
		if err := run.wait(`(() => {
			const paper = document.querySelector('#rail')?.closest('.MuiDrawer-paper');
			return document.querySelector('main #rail-toggle')?.getAttribute('aria-expanded') === 'true' &&
				paper?.getBoundingClientRect().left >= -0.5 &&
				!paper.getAnimations().some(animation => animation.playState === 'running' || animation.pending);
		})()`); err != nil {
			return err
		}
	}
	return nil
}

func (run *monkeyRun) railClick(key, state string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err := run.openRail(); err != nil {
			return err
		}
		var started float64
		if err := run.eval(`performance.now()`, &started); err != nil {
			return err
		}
		if err := run.click(monkeyKey(key), 1); err != nil {
			return err
		}
		observed := fmt.Sprintf(`(%s) && (innerWidth >= 768 || document.querySelector('main #rail-toggle[aria-expanded="false"]')) &&
			window.__monkey.some(event => event.trusted && event.type === 'click' && event.target === %q && event.time >= %f)`, state, key, started)
		err = run.page.tryWaitFor(observed, min(750*time.Millisecond, time.Until(run.until)))
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return fmt.Errorf("no witnessed rail activation for %s: %w", key, err)
}

func (run *monkeyRun) selectBig() error {
	if err := run.closeDialog(); err != nil {
		return err
	}
	if err := run.railClick("tab:all", `!new URLSearchParams(location.search).has('filter')`); err != nil {
		return fmt.Errorf("tab All: %w", err)
	}
	if err := run.railClick("label:", `!new URLSearchParams(location.search).has('label')`); err != nil {
		return fmt.Errorf("Any label: %w", err)
	}
	if err := run.openRail(); err != nil {
		return err
	}
	if err := run.clear("#search"); err != nil {
		return fmt.Errorf("clear search: %w", err)
	}
	if err := run.railClick("ws:"+monkeyWorkstream, `document.querySelector('#view-title')?.textContent === `+strconv.Quote(monkeyWorkstream)); err != nil {
		return fmt.Errorf("select workstream: %w", err)
	}
	return run.wait(monkeyVisible(monkeyCard(run.fixture.ready[0].ID)))
}

func (run *monkeyRun) probe() error {
	run.until = time.Now().Add(15 * time.Second)
	if err := run.selectBig(); err != nil {
		return err
	}
	if err := run.click(monkeyCard(run.fixture.ready[0].ID), 1); err != nil {
		return err
	}
	if err := run.wait(monkeyQuery("#detail-title") + `?.textContent.includes(` + strconv.Quote(monkeyMarker) + `)`); err != nil {
		return err
	}
	return run.closeDialog()
}

func (run *monkeyRun) drainUntil(deadline time.Time, ready func() bool) error {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case message, open := <-run.page.output:
			if !open {
				return io.EOF
			}
			run.page.checkEvent(message)
		default:
			if ready() {
				return nil
			}
			select {
			case message, open := <-run.page.output:
				if !open {
					return io.EOF
				}
				run.page.checkEvent(message)
			case <-tick.C:
			case <-timer.C:
				return context.DeadlineExceeded
			}
		}
		if time.Now().After(deadline) {
			return context.DeadlineExceeded
		}
	}
}

func (run *monkeyRun) settle() error {
	stopped := time.Now()
	err := run.drainUntil(stopped.Add(20*time.Second), func() bool {
		return run.server.inFlight.Load() == 0 && !slices.ContainsFunc(run.oracle.order, func(request *monkeyRequest) bool { return !request.terminal }) &&
			time.Since(run.oracle.lastStart) >= time.Second && time.Since(stopped) >= time.Second
	})
	if err != nil {
		return fmt.Errorf("/v1 did not reach terminal outcomes and stay idle: %w", err)
	}
	return nil
}

func (run *monkeyRun) waitInjection(arm *monkeyInjection) error {
	return run.drainUntil(run.until, func() bool {
		entry := run.server.evidence(arm)
		return entry.delivered && slices.ContainsFunc(run.oracle.order, func(request *monkeyRequest) bool {
			return request.ticket == entry.ticket && request.terminal && !request.failed && entry.matchesStatus(request.status) && request.route == entry.route
		})
	})
}

func (run *monkeyRun) refreshNow() error {
	return run.eval(`document.dispatchEvent(new Event('visibilitychange'))`, nil)
}

func (run *monkeyRun) restart(ctx context.Context, count int) error {
	if err := run.selectBig(); err != nil {
		return err
	}
	if err := run.reload(); err != nil {
		return err
	}
	item := run.fixture.ready[1]
	card := monkeyQuery(monkeyCard(item.ID))
	title := fmt.Sprintf("monkey-restart-%d", count)
	if err := run.wait(card + `?.textContent.includes(` + strconv.Quote(item.Title) + `) && !` + card + `?.textContent.includes(` + strconv.Quote(title) + `)`); err != nil {
		return err
	}
	server := run.server
	items := slices.Clone(run.fixture.items)
	index := slices.IndexFunc(items, func(backlog flow.BacklogItem) bool { return backlog.Ref == item.Ref })
	if index < 0 {
		return errors.New("restart item not in intake")
	}
	items[index].Title = title
	writer, err := flow.NewEngine(ctx, flow.DefaultConfig(), run.fixture.mem, monkeyClock)
	if err != nil {
		return err
	}
	if err := run.settle(); err != nil {
		return fmt.Errorf("before refresh: %w", err)
	}
	run.until = time.Now().Add(15 * time.Second)
	server.mu.Lock()
	server.windowUntil = time.Now().Add(3 * time.Second)
	server.mu.Unlock()
	defer func() {
		server.mu.Lock()
		server.windowUntil = time.Time{}
		server.swapSequence = 0
		server.mu.Unlock()
	}()
	beforeWindow := len(run.oracle.order)
	if err := run.refreshNow(); err != nil {
		return err
	}
	if err := run.drainUntil(time.Now().Add(2*time.Second), func() bool {
		return run.server.inFlight.Load() == 0 && slices.ContainsFunc(run.oracle.order, func(request *monkeyRequest) bool {
			return request.order >= beforeWindow && request.route == monkeyBoardRoute && request.terminal && request.status == 503 && !request.failed
		})
	}); err != nil {
		return fmt.Errorf("no completed Chromium 503 during restart window: %w", err)
	}
	if _, err := writer.IntakeBacklog(ctx, "pat", "", monkeyWorkstream, items); err != nil {
		return err
	}
	engine, err := flow.NewEngine(ctx, flow.DefaultConfig(), run.fixture.mem, monkeyClock)
	if err != nil {
		return err
	}
	replacement := monkeyNewService(engine, run.fixture.mem, 2)
	err = func() error {
		server.mu.Lock()
		defer server.mu.Unlock()
		if !time.Now().Before(server.windowUntil) {
			return errors.New("503 window ended before swap")
		}
		if !slices.ContainsFunc(server.ledger, func(entry *monkeyInjection) bool {
			return entry.status == 503 && entry.delivered && entry.route == monkeyBoardRoute
		}) {
			return errors.New("503 window did not deliver a board failure")
		}
		if server.inFlight.Load() != 0 {
			return errors.New("/v1 not quiescent at service swap")
		}
		server.swapSequence = server.sequence
		server.boardAfterSwap = ""
		server.service.Store(replacement)
		server.windowUntil = time.Time{}
		return nil
	}()
	if err != nil {
		return err
	}
	var first *monkeyRequest
	if err := run.drainUntil(run.until, func() bool {
		server.mu.Lock()
		ticket := server.boardAfterSwap
		server.mu.Unlock()
		if ticket == "" {
			return false
		}
		for _, request := range run.oracle.order[beforeWindow:] {
			if request.ticket == ticket && request.terminal {
				first = request
				return true
			}
		}
		return false
	}); err != nil {
		server.mu.Lock()
		ticket := server.boardAfterSwap
		server.mu.Unlock()
		return fmt.Errorf("no completed /v1/board after swap (ticket %q): %w", ticket, err)
	}
	if first.status != 200 || first.failed || !strings.HasSuffix(first.ticket, "-2") {
		return fmt.Errorf("first /v1/board after swap did not complete with 200 from the new service: %+v", first)
	}
	if err := run.wait(card + `?.textContent.includes(` + strconv.Quote(title) + `)`); err != nil {
		return fmt.Errorf("card did not show %s after the completed refresh: %w", title, err)
	}
	return nil
}

type monkeyAction struct {
	index     int
	kind      string
	arg       int
	required  bool
	target    string
	witnesses int
}

var monkeyRequired = []string{"click", "burst", "keys", "search", "me", "narrow", "theme", "reload", "history", "legacy", "slow", "failure", "restart"}
var monkeyRandom = []string{"pick", "pick", "pick", "viewport", "scheme", "scroll", "scroll", "find", "dismiss", "reload-random", "disrupt"}

func monkeySchedule(seed uint64, length int, plant bool) []monkeyAction {
	random := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	slots := random.Perm(min(100, length))
	actions := make([]monkeyAction, length)
	if plant {
		actions[39].kind = "planted"
	}
	for _, kind := range monkeyRequired {
		for {
			slot := slots[0]
			slots = slots[1:]
			if actions[slot].kind == "" {
				actions[slot].kind, actions[slot].required = kind, true
				break
			}
		}
	}
	for index := range actions {
		action := &actions[index]
		if action.kind == "" {
			action.kind = monkeyRandom[random.IntN(len(monkeyRandom))]
		}
		action.index, action.arg = index+1, random.IntN(10000)
	}
	return actions
}

func (run *monkeyRun) clickWitness(key, state string) error {
	if err := run.wait(state); err != nil {
		return err
	}
	return run.witness(`event.trusted && event.type === 'click' && event.target === ` + strconv.Quote(key))
}

func (run *monkeyRun) keyWitness(key, state string) error {
	if err := run.key(key, 0); err != nil {
		return err
	}
	if err := run.wait(state); err != nil {
		return err
	}
	return run.witness(`event.trusted && event.type === 'keydown' && event.key === ` + strconv.Quote(key))
}

func (run *monkeyRun) keys() error {
	if err := run.selectBig(); err != nil {
		return err
	}
	if err := run.focus("#view-title"); err != nil {
		return err
	}
	if err := run.keyWitness("/", `document.activeElement.id === 'search'`); err != nil {
		return err
	}
	first, second := monkeyCard(run.fixture.ready[0].ID), monkeyCard(run.fixture.ready[1].ID)
	var narrow bool
	if err := run.eval(`innerWidth < 768`, &narrow); err != nil {
		return err
	}
	if narrow {
		if err := run.key("Escape", 0); err != nil {
			return err
		}
		if err := run.wait(`document.querySelector('main #rail-toggle[aria-expanded="false"]')`); err != nil {
			return err
		}
	}
	if err := run.focus(first); err != nil {
		return err
	}
	if err := run.keyWitness("ArrowDown", `document.activeElement === `+monkeyQuery(second)); err != nil {
		return err
	}
	if err := run.keyWitness("ArrowUp", `document.activeElement === `+monkeyQuery(first)); err != nil {
		return err
	}
	if err := run.keyWitness("Enter", `document.querySelector('#detail-title')?.textContent.includes('monkey-marker-0')`); err != nil {
		return err
	}
	var opened float64
	if err := run.eval(`performance.now()`, &opened); err != nil {
		return err
	}
	if err := run.key("Escape", 0); err != nil {
		return err
	}
	if err := run.wait(monkeyClosed); err != nil {
		return err
	}
	return run.witness(fmt.Sprintf(`event.trusted && event.type === 'keydown' && event.key === 'Escape' && event.time >= %f`, opened))
}

func (run *monkeyRun) typeInto(selector, text string, witness bool) error {
	if err := run.closeDialog(); err != nil {
		return err
	}
	if err := run.openRail(); err != nil {
		return err
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err := run.clear(selector); err != nil {
			return err
		}
		if text == "" {
			return nil
		}
		if err := run.focus(selector); err != nil {
			return err
		}
		if err := run.call("Input.insertText", map[string]string{"text": text}); err != nil {
			return err
		}
		if !witness {
			return nil
		}
		exact := monkeyQuery(selector) + `?.value === ` + strconv.Quote(text)
		observed := `window.__monkey.some(event => event.trusted && event.type === 'input' && event.target === ` + strconv.Quote(strings.TrimPrefix(selector, "#")) + ` && event.value === ` + strconv.Quote(text) + `)`
		err = run.page.tryWaitFor(exact+` && `+observed, min(750*time.Millisecond, time.Until(run.until)))
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return fmt.Errorf("no trusted input with the exact value in %s: %w", selector, err)
}

func (run *monkeyRun) history() error {
	if err := run.selectBig(); err != nil {
		return err
	}
	var before, after string
	if err := run.eval(`location.href`, &before); err != nil {
		return err
	}
	if err := run.railClick("ws:small", `document.querySelector('#view-title')?.textContent === 'small'`); err != nil {
		return err
	}
	if err := run.eval(`location.href`, &after); err != nil {
		return err
	}
	if before == after {
		return errors.New("history entries did not differ")
	}
	for _, entry := range []struct{ command, href, stream string }{{"back", before, monkeyWorkstream}, {"forward", after, "small"}} {
		var started float64
		if err := run.eval(`performance.now()`, &started); err != nil {
			return err
		}
		if err := run.eval(`history.`+entry.command+`()`, nil); err != nil {
			return err
		}
		if err := run.wait(`location.href === ` + strconv.Quote(entry.href) + ` && document.querySelector('#view-title')?.textContent === ` + strconv.Quote(entry.stream)); err != nil {
			return err
		}
		if err := run.witness(fmt.Sprintf(`event.trusted && event.type === 'popstate' && event.time >= %f && event.href === %q`, started, entry.href)); err != nil {
			return err
		}
	}
	return nil
}

func (run *monkeyRun) flipTheme() error {
	var before bool
	if err := run.eval(`matchMedia('(prefers-color-scheme: dark)').matches`, &before); err != nil {
		return err
	}
	if err := run.media(!before); err != nil {
		return err
	}
	dark := strconv.FormatBool(!before)
	if err := run.wait(`matchMedia('(prefers-color-scheme: dark)').matches === ` + dark); err != nil {
		return err
	}
	return run.witness(`event.trusted && event.type === 'change' && event.dark === ` + dark)
}

func (run *monkeyRun) burst() error {
	if err := run.resize(1360); err != nil {
		return err
	}
	if err := run.selectBig(); err != nil {
		return err
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := run.events(); err != nil {
			return err
		}
		if err := run.click("#view-title", 5); err != nil {
			return err
		}
		err = run.page.tryWaitFor(`(() => {
			const times=window.__monkey.filter(event=>event.type==='click' && event.trusted && event.target==='view-title').map(event=>event.time);
			return document.querySelector('#view-title')?.textContent==='big' && times.length>=5 && times[4]-times[0]<=200;
		})()`, min(time.Second, time.Until(run.until)))
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return fmt.Errorf("no five trusted clicks on the workstream heading within 200 ms: %w", err)
}

func (run *monkeyRun) readyBoard() error {
	return run.wait(`document.querySelector('#search') || document.querySelector('#rail-toggle')`)
}

func (run *monkeyRun) inject(status int, delay time.Duration) error {
	arm := run.server.arm(monkeyBoardRoute, status, delay)
	if err := run.refreshNow(); err != nil {
		return err
	}
	return run.waitInjection(arm)
}

func (run *monkeyRun) pick(action *monkeyAction) error {
	var keys []string
	if err := run.eval(`Array.from(document.querySelectorAll('[data-key]')).filter(node => {
		const key=node.dataset.key;
		const allowed = /^(item:.*:title|ws:(big|small)|overview:(big|small)|tab:(all|favorites|mine)|label:.*|search:.*)$/.test(key);
		if (innerWidth < 768 && node.closest('#rail') && !document.querySelector('main #rail-toggle[aria-expanded="true"]')) return false;
		return allowed && node.getClientRects().length && getComputedStyle(node).visibility==='visible' &&
		!node.closest('[aria-hidden="true"]') && (!node.href || new URL(node.href).origin===location.origin);
	}).map(node=>node.dataset.key).sort()`, &keys); err != nil {
		return err
	}
	if len(keys) == 0 {
		return run.closeDialog()
	}
	action.target = keys[action.arg%len(keys)]
	point, err := run.clickPoint(monkeyKey(action.target))
	if err != nil || point == nil {
		return err
	}
	return run.dispatchClicks(point, 1)
}

func (run *monkeyRun) act(ctx context.Context, action *monkeyAction) error {
	if _, err := run.events(); err != nil {
		return err
	}
	switch action.kind {
	case "click":
		if err := run.selectBig(); err != nil {
			return err
		}
		action.target = "label:triage"
		if err := run.railClick(action.target, `new URLSearchParams(location.search).get('label') === 'triage'`); err != nil {
			return err
		}
		return run.clickWitness(action.target, `new URLSearchParams(location.search).get('label') === 'triage'`)
	case "burst":
		action.target = "#view-title"
		return run.burst()
	case "keys":
		return run.keys()
	case "search", "me":
		action.target = "#" + action.kind
		return run.typeInto(action.target, strings.Join(monkeyTitles, " "), true)
	case "narrow":
		width := 560 + action.arg%170
		var previous int
		if err := run.eval(`innerWidth`, &previous); err != nil {
			return err
		}
		if previous == width {
			width++
		}
		if err := run.resize(width); err != nil {
			return err
		}
		expected := strconv.Itoa(width)
		if err := run.wait(`innerWidth === ` + expected + ` && document.querySelector('main #rail-toggle')`); err != nil {
			return err
		}
		return run.witness(`event.trusted && event.type === 'resize' && event.width === ` + expected)
	case "theme":
		return run.flipTheme()
	case "reload", "reload-random":
		if err := run.reload(); err != nil {
			return err
		}
		return run.readyBoard()
	case "history":
		return run.history()
	case "legacy":
		const query = "?workstream=big&label=triage"
		if err := run.monkeyNavigate("/ui-v2/"+query, "/"+query); err != nil {
			return err
		}
		return run.wait(`document.querySelector('#view-title')?.textContent === 'big' && ` + monkeyQuery(monkeyCard(run.fixture.ready[0].ID)))
	case "slow":
		return run.inject(200, time.Duration(1000+action.arg%2001)*time.Millisecond)
	case "failure":
		return run.inject(500, 0)
	case "restart":
		return run.restart(ctx, 1)
	case "pick":
		return run.pick(action)
	case "viewport":
		return run.resize(520 + action.arg%970)
	case "scheme":
		return run.media(action.arg%2 == 0)
	case "find":
		return run.typeInto("#search", []string{"", "big", "small", "🚀", "<b>", "ACME"}[action.arg%6], false)
	case "dismiss":
		return run.closeDialog()
	case "scroll":
		return run.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": 320, "y": 500, "deltaX": 0, "deltaY": action.arg%1200 - 600})
	case "disrupt":
		switch action.arg % 8 {
		case 0:
			return run.history()
		case 1:
			return run.inject(500, 0)
		default:
			return run.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 100 + action.arg%400, "y": 100 + action.arg%600})
		}
	case "planted":
		return run.eval(`console.error('monkey-planted')`, nil)
	default:
		return fmt.Errorf("unrecognised action %q", action.kind)
	}
}

func (run *monkeyRun) exercise(ctx context.Context, plant bool) {
	if err := run.initialBoard(); err != nil {
		run.finding("setup", err)
		return
	}
	covered := make(map[string]bool)
	for _, action := range monkeySchedule(run.seed, run.length, plant) {
		run.until = time.Now().Add(15 * time.Second)
		err := run.act(ctx, &action)
		if err == nil {
			var events []monkeyEvent
			events, err = run.events()
			action.witnesses = len(events)
		}
		run.actions = append(run.actions, action)
		if err != nil {
			kind := "action"
			if action.required {
				kind = "coverage"
			}
			if action.kind == "restart" {
				kind = "refresh"
			}
			run.finding(kind, fmt.Errorf("action %d %s: %w", action.index, action.kind, err))
		} else if action.required {
			covered[action.kind] = true
		}
		if action.index%25 == 0 || action.index == run.length {
			if err := run.probe(); err != nil {
				run.finding("responsiveness", fmt.Errorf("after action %d: %w", action.index, err))
			}
		}
	}
	for _, kind := range monkeyRequired {
		if !covered[kind] {
			run.finding("coverage", fmt.Errorf("no witness for %s", kind))
		}
	}
	run.finding("settling", run.settle())
}

var monkeyDigits = regexp.MustCompile(`[0-9]+`)

func monkeySignature(finding monkeyFinding) string {
	path := finding.path
	if parsed, err := url.Parse(path); err == nil {
		path = parsed.Path
	}
	message := monkeyDigits.ReplaceAllString(finding.message, "")
	if finding.status != 0 {
		message = strconv.Itoa(finding.status)
	}
	sum := sha256.Sum256([]byte(finding.kind + "\n" + monkeyDigits.ReplaceAllString(path, "") + "\n" + message))
	return fmt.Sprintf("%x", sum[:6])
}

func monkeyShellQuote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'"'"'`) + "'" }

func (run *monkeyRun) report(t *testing.T, findings []monkeyFinding) {
	t.Helper()
	if len(findings) == 0 {
		return
	}
	slices.SortFunc(findings, func(left, right monkeyFinding) int {
		return strings.Compare(fmt.Sprintf("%s %s %s %d", left.kind, left.path, left.message, left.status), fmt.Sprintf("%s %s %s %d", right.kind, right.path, right.message, right.status))
	})
	var detail strings.Builder
	for _, finding := range findings {
		fmt.Fprintf(&detail, "\n  %s %s %s", finding.kind, finding.path, finding.message)
		if finding.status != 0 {
			fmt.Fprintf(&detail, " (status %d)", finding.status)
		}
	}
	var history strings.Builder
	for _, action := range run.actions[max(0, len(run.actions)-20):] {
		fmt.Fprintf(&history, "\n  %03d %-13s arg=%d target=%q recorded=%d", action.index, action.kind, action.arg, action.target, action.witnesses)
	}
	command := "METRONOME_MONKEY=1 METRONOME_BROWSER=" + monkeyShellQuote(os.Getenv("METRONOME_BROWSER"))
	label := "seed fixed by the test; rerun"
	if run.replayable {
		label = "replay"
		command += fmt.Sprintf(" METRONOME_MONKEY_SEED=%d METRONOME_MONKEY_ACTIONS=%d", run.seed, run.length)
	}
	command += " go test -count=1 -v -run " + monkeyShellQuote("^"+strings.Split(t.Name(), "/")[0]+"$") + " ./internal/api"
	t.Errorf("seed=%d signature=%s\nfindings:%s\nlast actions:%s\n%s: %s",
		run.seed, monkeySignature(findings[0]), detail.String(), history.String(), label, command)
}

func (run *monkeyRun) verdict() monkeyVerdict {
	if run.page != nil {
		run.finding("shutdown", run.page.shutdownErr)
	}
	return run.oracle.judge(run.server)
}

func TestMonkeyBoard(t *testing.T) {
	monkeyBrowserPath(t)
	var seed uint64
	var err error
	if value := os.Getenv("METRONOME_MONKEY_SEED"); value != "" {
		seed, err = strconv.ParseUint(value, 10, 64)
	} else {
		var random [8]byte
		_, err = cryptorand.Read(random[:])
		seed = binary.LittleEndian.Uint64(random[:])
	}
	t.Logf("seed=%d", seed)
	length := 300
	run := newMonkeyRun(seed, length)
	run.replayable = true
	t.Cleanup(func() { run.report(t, run.verdict().findings) })
	if err != nil {
		run.finding("configuration", fmt.Errorf("METRONOME_MONKEY_SEED: %w", err))
		return
	}
	if value := os.Getenv("METRONOME_MONKEY_ACTIONS"); value != "" {
		length, err = strconv.Atoi(value)
		if err != nil || length < 100 {
			run.finding("configuration", errors.New("METRONOME_MONKEY_ACTIONS must be an integer of at least 100"))
			return
		}
		run.length = length
	}
	if err := openMonkeyBrowser(t, run); err != nil {
		run.finding("setup", err)
		return
	}
	schedule := sha256.New()
	for _, action := range monkeySchedule(seed, run.length, false) {
		fmt.Fprintf(schedule, "%d %s %d\n", action.index, action.kind, action.arg)
	}
	t.Logf("actions=%d schedule=%x", run.length, schedule.Sum(nil)[:6])
	run.exercise(t.Context(), false)
}

func TestMonkeyReplay(t *testing.T) {
	monkeyBrowserPath(t)
	const seed = 106108112117
	t.Logf("seed=%d", seed)
	var signatures []string
	var failures []monkeyFinding
	var run *monkeyRun
	for _, name := range []string{"original", "replay"} {
		run = newMonkeyRun(seed, 60)
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() {
				for _, finding := range run.verdict().findings {
					if finding.kind == "console.error" && finding.message == "monkey-planted" {
						signatures = append(signatures, monkeySignature(finding))
					} else {
						failures = append(failures, finding)
					}
				}
			})
			if err := openMonkeyBrowser(t, run); err != nil {
				run.finding("setup", err)
				return
			}
			run.exercise(t.Context(), true)
		})
	}
	if len(signatures) != 2 || signatures[0] == "" || signatures[0] != signatures[1] {
		failures = append(failures, monkeyFinding{"replay", "", fmt.Sprintf("expected two identical planted signatures, got %v", signatures), 0})
	} else {
		t.Logf("planted signature=%s", signatures[0])
	}
	run.report(t, failures)
}

func TestMonkeyShutdown(t *testing.T) {
	monkeyBrowserPath(t)
	const seed = 112
	t.Logf("seed=%d", seed)
	run := newMonkeyRun(seed, 0)
	var held string
	t.Cleanup(func() {
		verdict := run.verdict()
		logs, sentinel := run.oracle.console["monkey-late"], run.oracle.console["monkey-late-sentinel"]
		if logs != 200 || sentinel != 1 || run.oracle.consumed["monkey-late-sentinel"] != 1 {
			verdict.findings = append(verdict.findings, monkeyFinding{"shutdown", "", fmt.Sprintf("late console drain: judged %d logs and %d sentinel; consumed=%d", logs, sentinel, run.oracle.consumed["monkey-late-sentinel"]), 0})
		}
		request := verdict.judged[held]
		if held == "" || request == nil || request.failed || request.status != 200 || request.route.path != "/v1/events" {
			verdict.findings = append(verdict.findings, monkeyFinding{"shutdown", "/v1/events", "held response's Chromium outcome was not judged as completed 200", 0})
		}
		run.report(t, verdict.findings)
	})
	if err := openMonkeyBrowser(t, run); err != nil {
		run.finding("setup", err)
		return
	}
	hold := &monkeyHold{started: make(chan string, 1), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(hold.release) })
	defer release()
	run.server.mu.Lock()
	run.server.hold = hold
	run.server.mu.Unlock()
	if err := run.monkeyNavigate("/", "/"); err != nil {
		run.finding("setup", err)
		return
	}
	if err := run.drainUntil(time.Now().Add(10*time.Second), func() bool {
		select {
		case held = <-hold.started:
			return true
		default:
			return false
		}
	}); err != nil {
		run.finding("shutdown", fmt.Errorf("waiting for held response: %w", err))
		return
	}
	release()
	if err := run.settle(); err != nil {
		run.finding("settling", err)
		return
	}
	run.oracle.expected["monkey-late-sentinel"] = 1
	id, err := run.page.sendOnly("Runtime.evaluate", map[string]string{"expression": `for(let index=0;index<200;index++) console.log('monkey-late',index); console.error('monkey-late-sentinel')`})
	if err != nil {
		run.finding("shutdown", err)
		return
	}
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		responseRead := run.page.highestResponseID.Load() >= int64(id)
		sentinelRead := run.lateSentinelRead.Load()
		if responseRead && sentinelRead {
			break
		}
		if time.Now().After(until) {
			run.finding("shutdown", fmt.Errorf("forwarder timed out: evaluate response read=%t, console sentinel read=%t", responseRead, sentinelRead))
			return
		}
	}
}

func TestMonkeyRequestExemption(t *testing.T) {
	monkeyBrowserPath(t)
	const seed = 117
	t.Logf("seed=%d", seed)
	run := newMonkeyRun(seed, 0)
	var expectedNegative bool
	t.Cleanup(func() {
		verdict := run.verdict()
		if expectedNegative {
			var unplanned, missing int
			for _, finding := range verdict.findings {
				if finding.path != "/v1/board" || finding.status != 500 {
					continue
				}
				switch finding.kind {
				case "unplanned /v1 failure":
					unplanned++
				case "armed injection not delivered":
					missing++
				}
			}
			allowance := errorAllowance{remaining: []browserErrorEntry{{"/v1/board", 500}}}
			acceptedByOld := false
			for _, log := range run.oracle.logs {
				if entry, ok := log.httpError(); ok && allowance.observe(entry) == nil {
					acceptedByOld = true
					t.Logf("unplanned 500: Chromium Log.entryAdded networkRequestId=%q", log.NetworkRequestID)
					break
				}
			}
			if unplanned == 1 && missing == 1 && len(verdict.findings) == 2 && len(verdict.exempt) == 1 && acceptedByOld {
				return
			}
			verdict.findings = append(verdict.findings, monkeyFinding{"exemption", "/v1/board", fmt.Sprintf("negative arm: unplanned=%d missing=%d consumed=%d legacy accepts=%t", unplanned, missing, len(verdict.exempt), acceptedByOld), 0})
		}
		run.report(t, verdict.findings)
	})
	if err := openMonkeyBrowser(t, run); err != nil {
		run.finding("setup", err)
		return
	}
	if err := run.initialBoard(); err != nil {
		run.finding("setup", err)
		return
	}
	if err := run.settle(); err != nil {
		run.finding("settling", err)
		return
	}
	run.until = time.Now().Add(15 * time.Second)
	clean := run.server.arm(monkeyBoardRoute, 503, 0)
	if err := run.reload(); err != nil {
		run.finding("exemption", err)
		return
	}
	if err := run.waitInjection(clean); err != nil {
		run.finding("exemption", err)
		return
	}
	if err := run.settle(); err != nil {
		run.finding("settling", err)
		return
	}
	verdict := run.oracle.judge(run.server)
	entry := run.server.evidence(clean)
	request := verdict.judged[entry.ticket]
	if len(verdict.findings) != 0 || len(verdict.exempt) != 1 || request == nil || request.status != 503 || request != verdict.exempt[request.id] {
		run.finding("exemption", fmt.Errorf("clean arm: findings=%v consumed=%d Chromium response=%+v", verdict.findings, len(verdict.exempt), request))
		return
	}
	successIndex := slices.IndexFunc(run.oracle.order, func(request *monkeyRequest) bool {
		return request.route == monkeyBoardRoute && request.status == 200 && request.terminal && !request.failed
	})
	if successIndex < 0 {
		run.finding("exemption", errors.New("no successful board request for log attribution check"))
		return
	}
	success := run.oracle.order[successIndex]
	logOracle := *run.oracle
	logOracle.logs = []monkeyNetworkLog{
		{browserLogEntry: browserLogEntry{Level: "error", URL: request.href, Text: "security error"}, Source: "security", NetworkRequestID: request.id},
		{browserLogEntry: browserLogEntry{Level: "error", URL: success.href, Text: "network log on a successful request"}, Source: "network", NetworkRequestID: success.id},
	}
	logFindings := logOracle.judge(run.server).findings
	if len(logFindings) != 2 || logFindings[0].kind != "Chromium log error" || logFindings[1].kind != "Chromium log error" {
		run.finding("exemption", fmt.Errorf("unrelated log errors were not both reported: %v", logFindings))
		return
	}
	undelivered := run.server.arm(monkeyBoardRoute, 500, 0)
	run.server.mu.Lock()
	undelivered.claimed = true
	run.server.unplanned = true
	run.server.mu.Unlock()
	run.until = time.Now().Add(15 * time.Second)
	if err := run.reload(); err != nil {
		run.finding("exemption", err)
		return
	}
	if err := run.drainUntil(run.until, func() bool {
		return slices.ContainsFunc(run.oracle.order, func(request *monkeyRequest) bool {
			return request.route == monkeyBoardRoute && request.status == 500 && request.terminal && !request.failed
		})
	}); err != nil {
		run.finding("exemption", err)
		return
	}
	if err := run.settle(); err != nil {
		run.finding("settling", err)
		return
	}
	expectedNegative = true
}

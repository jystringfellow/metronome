package ado

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const workItemLocations = `{"count":5,"value":[
{"id":"e81700f7-3be2-46de-8624-2eb35882fcaa","area":"Location","resourceName":"ResourceAreas","routeTemplate":"_apis/{resource}/{areaId}","resourceVersion":1,"minVersion":"3.2","maxVersion":"7.2","releasedVersion":"0.0"},
{"id":"62d3d110-0047-428c-ad3c-4fe872c91c74","area":"wit","resourceName":"workItems","routeTemplate":"{project}/_apis/{area}/{resource}/${type}","resourceVersion":3,"minVersion":"1.0","maxVersion":"7.2","releasedVersion":"7.1"},
{"id":"72c7ddf8-2cdc-4f60-90cd-ab71c14a399b","area":"wit","resourceName":"workItems","routeTemplate":"{project}/_apis/{area}/{resource}/{id}","resourceVersion":3,"minVersion":"1.0","maxVersion":"7.2","releasedVersion":"7.1"},
{"id":"908509b6-4248-4475-a1cd-829139ba419f","area":"wit","resourceName":"workItemsBatch","routeTemplate":"{project}/_apis/{area}/{resource}","resourceVersion":1,"minVersion":"1.0","maxVersion":"7.2","releasedVersion":"7.1"},
{"id":"7c8d1a2e-0000-4000-8000-000000000001","area":"wit","resourceName":"workitemtypes","routeTemplate":"{project}/_apis/{area}/{resource}/{type}","resourceVersion":2,"minVersion":"1.0","maxVersion":"7.2","releasedVersion":"7.1"}]}`

type stubRequest struct{ Method, Path, Query, ContentType, Body string }

type adoStub struct {
	mu       sync.Mutex
	requests []stubRequest
	respond  func(stubRequest) (int, string)
}

// setRespond installs the response function under the same lock ServeHTTP reads it with: the stub's
// HTTPS server runs on its own goroutine, so a bare field write from the test would race.
func (s *adoStub) setRespond(f func(stubRequest) (int, string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.respond = f
}

func (s *adoStub) work() []stubRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stubRequest(nil), s.requests...)
}

func (s *adoStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/_apis/ResourceAreas"):
		io.WriteString(w, `{"count":1,"value":[{"id":"5264459e-e5e0-4bd8-b118-0985e68a4ec5","name":"wit","locationUrl":"https://dev.azure.com/example/"}]}`)
		return
	case r.Method == http.MethodOptions:
		io.WriteString(w, workItemLocations)
		return
	}
	req := stubRequest{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Content-Type"), string(body)}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	respond := s.respond
	s.mu.Unlock()
	status, payload := http.StatusOK, `{}`
	if respond != nil {
		status, payload = respond(req)
	}
	w.WriteHeader(status)
	io.WriteString(w, payload)
}

type connListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *connListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *connListener) Addr() net.Addr { return &net.TCPAddr{} }

type realAZ struct {
	az   AZ
	stub *adoStub
}

// newRealAZ runs the pinned az and azure-devops extension against a local stub: az only talks to
// dev.azure.com over HTTPS, so a CONNECT proxy hands those connections to the stub.
func newRealAZ(t *testing.T) *realAZ {
	t.Helper()
	cliVersion, extVersion := AzureCLIVersion, AzureDevOpsExtensionVersion
	required := os.Getenv("METRONOME_REQUIRE_AZ") != ""
	skip := func(format string, args ...any) {
		t.Helper()
		if required {
			t.Fatalf(format, args...)
		}
		t.Skipf(format, args...)
	}
	if _, err := exec.LookPath("az"); err != nil {
		skip("az is not installed; install azure-cli %s and the azure-devops extension %s to run this test", cliVersion, extVersion)
	}
	out, err := exec.Command("az", "version", "--output", "json").Output()
	var versions struct {
		CLI        string            `json:"azure-cli"`
		Extensions map[string]string `json:"extensions"`
	}
	if err != nil || json.Unmarshal(out, &versions) != nil {
		skip("az version failed: %v", err)
	}
	if versions.CLI != cliVersion || versions.Extensions["azure-devops"] != extVersion {
		skip("need azure-cli %s with azure-devops %s, found %s with %q", cliVersion, extVersion, versions.CLI, versions.Extensions["azure-devops"])
	}
	extDir := ""
	if data, err := exec.Command("az", "extension", "list", "--output", "json").Output(); err == nil {
		var list []struct{ Name, Path string }
		if json.Unmarshal(data, &list) == nil {
			for _, ext := range list {
				if ext.Name == "azure-devops" {
					extDir = filepath.Dir(ext.Path)
				}
			}
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "dev.azure.com"}, DNSNames: []string{"dev.azure.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}

	stub := &adoStub{}
	listener := &connListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	tlsListener := tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	httpsServer := &http.Server{Handler: stub}
	go httpsServer.Serve(tlsListener)
	proxy := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "dev.azure.com:443" {
			http.Error(w, "unexpected proxy request "+r.Method+" "+r.Host, http.StatusBadGateway)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		rw.Flush()
		select {
		case listener.conns <- conn:
		case <-listener.closed:
			conn.Close()
		}
	})}
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go proxy.Serve(proxyListener)
	t.Cleanup(func() {
		proxy.Close()
		httpsServer.Close()
		tlsListener.Close()
	})

	proxyURL := "http://" + proxyListener.Addr().String()
	env := []string{"AZURE_CONFIG_DIR=" + filepath.Join(dir, "azure"), "AZURE_CORE_COLLECT_TELEMETRY=false", "AZURE_DEVOPS_EXT_PAT=example-pat",
		"HTTPS_PROXY=" + proxyURL, "https_proxy=" + proxyURL, "REQUESTS_CA_BUNDLE=" + ca, "SSL_CERT_FILE=" + ca, "NO_PROXY=", "no_proxy="}
	if extDir != "" {
		env = append(env, "AZURE_EXTENSION_DIR="+extDir)
	}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}
	return &realAZ{az: AZ{}, stub: stub}
}

func realAZItem(rev int) WorkItem {
	return WorkItem{ID: 101, Rev: rev, Project: "acme", Type: "Task", State: "New"}
}

func realAZOptions() PublishOptions {
	return PublishOptions{Org: "https://dev.azure.com/example", Project: "acme"}
}

func TestRealAZUpdateReachesWorkItemEndpoint(t *testing.T) {
	h := newRealAZ(t)
	h.stub.setRespond(func(stubRequest) (int, string) { return 200, typedFixtureItem(101, 4, "Committed", "", "Task") })
	ops := []patchOp{
		{"add", "/fields/System.State", "Committed"},
		{"add", "/relations/-", map[string]any{"rel": "Hyperlink", "url": "https://github.com/acme/app/pull/12", "attributes": map[string]string{"comment": "Metronome slice I3.1"}}},
	}
	updated, err := h.az.patch(t.Context(), realAZOptions(), realAZItem(3), ops, "https://github.com/acme/app/pull/12")
	if err != nil || updated.Rev != 4 {
		t.Fatal(updated, err)
	}
	requests := h.stub.work()
	if len(requests) != 1 {
		t.Fatalf("%+v", requests)
	}
	got := requests[0]
	want := `[{"op":"test","path":"/rev","value":3},{"op":"add","path":"/fields/System.State","value":"Committed"},{"op":"add","path":"/relations/-","value":{"attributes":{"comment":"Metronome slice I3.1"},"rel":"Hyperlink","url":"https://github.com/acme/app/pull/12"}}]`
	var gotBody, wantBody any
	if got.Method != "PATCH" || !strings.EqualFold(got.Path, "/example/acme/_apis/wit/workitems/101") || got.Query != "" || !strings.HasPrefix(got.ContentType, "application/json-patch+json") ||
		json.Unmarshal([]byte(got.Body), &gotBody) != nil || json.Unmarshal([]byte(want), &wantBody) != nil || !reflect.DeepEqual(gotBody, wantBody) {
		t.Fatalf("%+v", got)
	}
}

func TestRealAZSingleReadReachesWorkItemEndpoint(t *testing.T) {
	h := newRealAZ(t)
	h.stub.setRespond(func(stubRequest) (int, string) { return 200, typedFixtureItem(101, 4, "New", "", "Task") })
	items, err := h.az.childItems(t.Context(), realAZOptions(), 101)
	if err != nil || len(items) != 1 || items[0].ID != 101 {
		t.Fatal(items, err)
	}
	requests := h.stub.work()
	if len(requests) != 1 || requests[0].Method != "GET" || !strings.EqualFold(requests[0].Path, "/example/acme/_apis/wit/workitems/101") || requests[0].Query != "%24expand=relations" && requests[0].Query != "$expand=relations" {
		t.Fatalf("%+v", requests)
	}
}

func TestRealAZRevisionMismatchAndInvalidStateKeepHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"revision mismatch", 412, `{"$id":"1","message":"The work item has been updated by someone else. Revision mismatch.","typeKey":"WorkItemRevisionMismatchException","errorCode":0,"eventId":3200}`},
		{"invalid state", 400, `{"$id":"1","message":"VS403507: The field 'State' contains the value 'Nope' that is not in the list of supported values","typeKey":"WorkItemFieldInvalidNotInListException","errorCode":0,"eventId":3200}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRealAZ(t)
			h.stub.setRespond(func(stubRequest) (int, string) { return tc.status, tc.body })
			_, err := h.az.patch(t.Context(), realAZOptions(), realAZItem(3), []patchOp{{"add", "/fields/System.State", "Nope"}}, "")
			var exit *azExitError
			if !errors.As(err, &exit) || exit.StatusCode != tc.status || conflictStatus(err) != (tc.status == 412) || !strings.Contains(err.Error(), "may have changed since it was read") {
				t.Fatalf("%#v %v", exit, err)
			}
		})
	}
}

func TestRealAZFailureBeforeRequestReportsAZError(t *testing.T) {
	h := newRealAZ(t)
	_, err := h.az.invoke(t.Context(), "https://dev.azure.com/example", "acme", "workitems", []string{"id=101"}, nil, "PATCH", "application/json-patch+json", []patchOp{})
	var exit *azExitError
	if !errors.As(err, &exit) || exit.StatusCode != 0 || !strings.Contains(err.Error(), "KeyError") || len(h.stub.work()) != 0 {
		t.Fatalf("%#v %v %+v", exit, err, h.stub.work())
	}
}

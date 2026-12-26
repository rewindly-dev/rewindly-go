package rewindly

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func TestDBTypeDefaults(t *testing.T) {
	if MySQL.DefaultPort() != 3306 {
		t.Errorf("expected MySQL default port 3306, got %d", MySQL.DefaultPort())
	}
	if PostgreSQL.DefaultPort() != 5432 {
		t.Errorf("expected PostgreSQL default port 5432, got %d", PostgreSQL.DefaultPort())
	}
	if MySQL.DefaultProxyPort() != 13306 {
		t.Errorf("expected MySQL default proxy port 13306, got %d", MySQL.DefaultProxyPort())
	}
	if PostgreSQL.DefaultProxyPort() != 15432 {
		t.Errorf("expected PostgreSQL default proxy port 15432, got %d", PostgreSQL.DefaultProxyPort())
	}
}

func TestConfigDefaultsMySQL(t *testing.T) {
	c := Config{DBType: MySQL, Database: "mydb"}
	c.setDefaults()

	if c.ControlPlane != "http://127.0.0.1:13000" {
		t.Errorf("expected ControlPlane to be 'http://127.0.0.1:13000', got %s", c.ControlPlane)
	}
	if c.Upstream != "127.0.0.1:3306" {
		t.Errorf("expected Upstream to be '127.0.0.1:3306', got %s", c.Upstream)
	}
	if c.User != "" {
		t.Errorf("expected User to be empty, got %s", c.User)
	}
	if c.Password != "" {
		t.Errorf("expected Password to be empty, got %s", c.Password)
	}
	if c.BasePort != 13306 {
		t.Errorf("expected BasePort to be 13306, got %d", c.BasePort)
	}
	if c.HTTPClient == nil {
		t.Error("expected HTTPClient to be set")
	}
	if !c.ownsHTTPClient {
		t.Error("expected default HTTPClient to be owned by the session")
	}

	transport, ok := c.HTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", c.HTTPClient.Transport)
	}
	if transport.IdleConnTimeout != defaultKeepAlive {
		t.Errorf("expected idle timeout %v, got %v", defaultKeepAlive, transport.IdleConnTimeout)
	}
	if c.HTTPClient.Timeout != defaultHTTPTimeout {
		t.Errorf("expected HTTP timeout %v, got %v", defaultHTTPTimeout, c.HTTPClient.Timeout)
	}
	if transport.MaxIdleConnsPerHost != 1 {
		t.Errorf("expected one idle connection per host, got %d", transport.MaxIdleConnsPerHost)
	}
	if !transport.DisableCompression {
		t.Error("expected automatic HTTP compression to be disabled")
	}

	if c.Passthrough {
		t.Error("expected passthrough disabled")
	}
}

func TestConfigDefaultsPostgreSQL(t *testing.T) {
	c := Config{DBType: PostgreSQL, Database: "mydb"}
	c.setDefaults()

	if c.Upstream != "127.0.0.1:5432" {
		t.Errorf("expected Upstream to be '127.0.0.1:5432', got %s", c.Upstream)
	}
	if c.User != "" {
		t.Errorf("expected User to be empty, got %s", c.User)
	}
	if c.Password != "" {
		t.Errorf("expected Password to be empty, got %s", c.Password)
	}
	if c.BasePort != 15432 {
		t.Errorf("expected BasePort to be 15432, got %d", c.BasePort)
	}
}

func TestConfigProxyPort(t *testing.T) {
	tests := []struct {
		workerID int
		basePort int
		want     int
	}{
		{0, 13306, 13306},
		{1, 13306, 13307},
		{5, 13306, 13311},
		{0, 14000, 14000},
		{3, 14000, 14003},
	}

	for _, tt := range tests {
		c := Config{WorkerID: tt.workerID, BasePort: tt.basePort}
		if got := c.proxyPort(); got != tt.want {
			t.Errorf("proxyPort() with WorkerID=%d, BasePort=%d = %d, want %d",
				tt.workerID, tt.basePort, got, tt.want)
		}
	}
}

func TestSessionDSN(t *testing.T) {
	tests := []struct {
		dbType   DBType
		database string
		workerID int
		user     string
		password string
		want     string
	}{
		{MySQL, "mydb", 0, "root", "pass", "root:pass@tcp(127.0.0.1:13306)/mydb"},
		{MySQL, "mydb", 1, "root", "pass", "root:pass@tcp(127.0.0.1:13307)/mydb"},
		{PostgreSQL, "mydb", 0, "postgres", "pass", "postgres:pass@127.0.0.1:15432/mydb?sslmode=disable"},
		{PostgreSQL, "db#1", 0, "user@host", "a/b#c%d", "user%40host:a%2Fb%23c%25d@127.0.0.1:15432/db%231?sslmode=disable"},
		{PostgreSQL, "mydb", 2, "postgres", "pass", "postgres:pass@127.0.0.1:15434/mydb?sslmode=disable"},
	}

	for _, tt := range tests {
		config := Config{DBType: tt.dbType, Database: tt.database, WorkerID: tt.workerID}
		config.setDefaults()
		session := &Session{config: config}

		got := session.DSN(tt.user, tt.password)

		// For PostgreSQL, we need to check the full format
		if tt.dbType == PostgreSQL {
			want := "postgres://" + tt.want
			if got != want {
				t.Errorf("DSN() for %s = %q, want %q", tt.dbType, got, want)
			}
		} else {
			if got != tt.want {
				t.Errorf("DSN() for %s = %q, want %q", tt.dbType, got, tt.want)
			}
		}
	}
}

func TestSanitizeTestName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"simple", "simple"},
		{"with spaces", "with_spaces"},
		{"with\ttabs", "with_tabs"},
		{"with\nnewlines", "with_newlines"},
		{"TestFoo_subtest_name", "TestFoo_subtest_name"},
		{"test-with-dashes", "test-with-dashes"},
		{"test.with.dots", "test.with.dots"},
		// Comment terminators should be removed
		{"test*/name", "testname"},
		{"test */ name", "test__name"},
		// Unsafe characters should be removed
		{"test;name", "testname"},
		{"test'name", "testname"},
		{"test\"name", "testname"},
	}

	for _, tt := range tests {
		if got := sanitizeTestName(tt.input); got != tt.want {
			t.Errorf("sanitizeTestName(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestSessionConnectionOptions(t *testing.T) {
	config := Config{
		DBType:   MySQL,
		Database: "testdb",
		WorkerID: 2,
		BasePort: 13306,
	}
	config.setDefaults()
	session := &Session{config: config}

	opts := session.ConnectionOptions("user", "pass")

	if opts["host"] != "127.0.0.1" {
		t.Errorf("expected host '127.0.0.1', got %v", opts["host"])
	}
	if opts["port"] != 13308 {
		t.Errorf("expected port 13308, got %v", opts["port"])
	}
	if opts["database"] != "testdb" {
		t.Errorf("expected database 'testdb', got %v", opts["database"])
	}
	if opts["user"] != "user" {
		t.Errorf("expected user 'user', got %v", opts["user"])
	}
	if opts["password"] != "pass" {
		t.Errorf("expected password 'pass', got %v", opts["password"])
	}
}

func TestSessionLifecycleReusesHTTPConnectionAndClosesIt(t *testing.T) {
	t.Parallel()

	var newConnections atomic.Int32
	closed := make(chan struct{})
	var closeOnce sync.Once
	createRequests := make(chan createSessionRequest, 1)

	handler := sessionLifecycleHandler(t, createRequests)

	server := httptest.NewUnstartedServer(handler)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			newConnections.Add(1)
		case http.StateClosed:
			closeOnce.Do(func() { close(closed) })
		}
	}

	server.Start()
	t.Cleanup(server.Close)

	session, err := NewSession(Config{
		DBType:       MySQL,
		ControlPlane: server.URL,
		Database:     "mydb",
		User:         "root",
		Password:     "secret",
		SearchPath:   "core,public",
		ExceptTables: map[string]ExceptTableConfig{
			"users": {Cached: true},
		},
		Passthrough: true,
	})
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}

	exerciseSessionLifecycle(t, session)

	request := <-createRequests
	if request.SearchPath != "core,public" {
		t.Errorf("SearchPath = %q, want core,public", request.SearchPath)
	}
	if !request.ExceptTables["users"].Cached {
		t.Error("expected users table to use PK caching")
	}
	if !request.Passthrough {
		t.Error("expected passthrough true")
	}

	if got := newConnections.Load(); got != 1 {
		t.Errorf("HTTP connections = %d, want 1", got)
	}

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Error("session-owned HTTP connection was not closed")
	}
}

func exerciseSessionLifecycle(t *testing.T, session *Session) {
	t.Helper()

	if err := session.Setup(); err != nil {
		t.Fatalf("Setup() error = %v", err)
	}

	if err := session.StartTest("TestSessionLifecycle"); err != nil {
		t.Fatalf("StartTest() error = %v", err)
	}

	endResult, err := session.EndTest()
	if err != nil {
		t.Fatalf("EndTest() error = %v", err)
	}
	if len(endResult.RestoreTables) != 1 || endResult.RestoreTables[0] != "users" {
		t.Fatalf("EndTest() restore tables = %v, want [users]", endResult.RestoreTables)
	}

	if _, err := session.Status(); err != nil {
		t.Fatalf("Status() error = %v", err)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func sessionLifecycleHandler(t *testing.T, createRequests chan<- createSessionRequest) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			var request createSessionRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode create request: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			createRequests <- request
			w.WriteHeader(http.StatusCreated)
			writeTestResponse(t, w, `{"port":13306,"state":"pending"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sessions/13306/setup":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/sessions/13306/test":
			w.WriteHeader(http.StatusCreated)
			writeTestResponse(t, w, `{"name":"TestSessionLifecycle"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sessions/13306/test/end":
			w.Header().Set("Content-Type", "application/json")
			writeTestResponse(t, w, `{"restore_tables":["users"],"restore_all_dependents":false}`)
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/13306":
			w.Header().Set("Content-Type", "application/json")
			writeTestResponse(t, w, `{"port":13306,"state":"connected","tables":[]}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/sessions/13306":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
}

func TestCustomHTTPClientIsNotClosed(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method == http.MethodDelete && r.URL.Path == "/sessions/13306" {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	transport := &closeTrackingTransport{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	t.Cleanup(transport.Transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	session, err := NewSession(Config{
		DBType:       MySQL,
		ControlPlane: server.URL,
		Database:     "mydb",
		HTTPClient:   client,
	})
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if got := transport.closeCalls.Load(); got != 0 {
		t.Errorf("custom transport CloseIdleConnections calls = %d, want 0", got)
	}
}

func TestTrackTestRegistersAtomicCleanup(t *testing.T) {
	t.Parallel()

	var methods []string
	var paths []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		paths = append(paths, r.URL.Path)

		switch r.URL.Path {
		case "/sessions":
			w.WriteHeader(http.StatusCreated)
		case "/sessions/13306/test":
			w.WriteHeader(http.StatusCreated)
		case "/sessions/13306/test/end":
			writeTestResponse(t, w, `{"restore_tables":[],"restore_all_dependents":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	session, err := NewSession(Config{
		DBType: MySQL, ControlPlane: server.URL, Database: "db",
	})
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}
	t.Cleanup(session.closeHTTP)

	test := &fakeTestingT{name: "TestTrackTest"}
	if err := session.TrackTest(test); err != nil {
		t.Fatalf("TrackTest() error = %v", err)
	}
	if len(test.cleanups) != 1 {
		t.Fatalf("cleanup count = %d, want 1", len(test.cleanups))
	}

	test.cleanups[0]()
	if len(test.errors) != 0 {
		t.Fatalf("cleanup errors = %v", test.errors)
	}

	wantMethods := []string{http.MethodPost, http.MethodPost, http.MethodPost}
	wantPaths := []string{"/sessions", "/sessions/13306/test", "/sessions/13306/test/end"}
	if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
		t.Errorf("methods = %v, want %v", methods, wantMethods)
	}
	if strings.Join(paths, ",") != strings.Join(wantPaths, ",") {
		t.Errorf("paths = %v, want %v", paths, wantPaths)
	}
}

func TestTrackTestWithRestoreForwardsAtomicMetadata(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sessions":
			w.WriteHeader(http.StatusCreated)
		case "/sessions/13306/test":
			w.WriteHeader(http.StatusCreated)
		case "/sessions/13306/test/end":
			writeTestResponse(t, w, `{"restore_tables":["profiles"],"restore_all_dependents":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	session, err := NewSession(Config{
		DBType: MySQL, ControlPlane: server.URL, Database: "db",
	})
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}
	t.Cleanup(session.closeHTTP)

	var restored *EndTestResult
	test := &fakeTestingT{name: "TestRestore"}
	if err := session.TrackTestWithRestore(test, func(result *EndTestResult) error {
		restored = result
		return nil
	}); err != nil {
		t.Fatalf("TrackTestWithRestore() error = %v", err)
	}

	test.cleanups[0]()

	if len(test.errors) != 0 {
		t.Fatalf("cleanup errors = %v", test.errors)
	}
	if restored == nil || !restored.RestoreAllDependents ||
		len(restored.RestoreTables) != 1 || restored.RestoreTables[0] != "profiles" {
		t.Fatalf("restored metadata = %#v", restored)
	}
}

func TestValidateConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		config Config
		want   string
	}{
		{"missing db type", Config{Database: "db"}, "db type is required"},
		{"unsupported db type", Config{DBType: "oracle", Database: "db"}, "unsupported db type"},
		{"missing database", Config{DBType: MySQL}, "database is required"},
		{"negative worker", Config{DBType: MySQL, Database: "db", WorkerID: -1}, "worker ID"},
		{"negative slots", Config{DBType: MySQL, Database: "db", WorkerSlots: -1}, "worker slots"},
		{"SQLite slots", Config{DBType: SQLite, Database: "db", WorkerSlots: 2}, "only supported for MySQL and PostgreSQL"},
		{"negative base port", Config{DBType: MySQL, Database: "db", BasePort: -1}, "base port"},
		{"large base port", Config{DBType: MySQL, Database: "db", BasePort: 65536}, "base port"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateConfig(test.config)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateConfig() error = %v, want containing %q", err, test.want)
			}
		})
	}

	if err := validateConfig(Config{DBType: PostgreSQL, Database: "db"}); err != nil {
		t.Fatalf("validateConfig() error = %v", err)
	}
}

func TestNewSessionRejectsProxyPortOverflow(t *testing.T) {
	t.Parallel()

	_, err := NewSession(Config{
		DBType:   MySQL,
		Database: "db",
		BasePort: 65535,
		WorkerID: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "proxy port") {
		t.Fatalf("NewSession() error = %v", err)
	}
}

func TestSessionAPIErrorResponses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		method string
		path   string
		status int
		body   string
		want   string
		invoke func(*Session) error
	}{
		{
			name: "setup JSON error", method: http.MethodPost, path: "/sessions/13306/setup",
			status: http.StatusInternalServerError, body: `{"error":"setup exploded"}`, want: "setup exploded",
			invoke: func(session *Session) error { return session.Setup() },
		},
		{
			name: "start plain error", method: http.MethodPost, path: "/sessions/13306/test",
			status: http.StatusConflict, body: "conflict", want: "status 409",
			invoke: func(session *Session) error { return session.StartTest("test") },
		},
		{
			name: "end error", method: http.MethodPost, path: "/sessions/13306/test/end",
			status: http.StatusConflict, body: `{"error":"no test"}`, want: "no test",
			invoke: func(session *Session) error { _, err := session.EndTest(); return err },
		},
		{
			name: "status error", method: http.MethodGet, path: "/sessions/13306",
			status: http.StatusNotFound, body: `{"error":"missing"}`, want: "missing",
			invoke: func(session *Session) error { _, err := session.Status(); return err },
		},
		{
			name: "close error", method: http.MethodDelete, path: "/sessions/13306",
			status: http.StatusInternalServerError, body: `{"error":"close exploded"}`, want: "close exploded",
			invoke: func(session *Session) error { return session.Close() },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(sessionErrorHandler(t, test.method, test.path, test.status, test.body))
			t.Cleanup(server.Close)

			session, err := NewSession(Config{
				DBType: MySQL, ControlPlane: server.URL, Database: "db",
			})
			if err != nil {
				t.Fatalf("NewSession() error = %v", err)
			}
			t.Cleanup(session.closeHTTP)

			err = test.invoke(session)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("API error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func writeTestResponse(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write test response: %v", err)
	}
}

func TestParseErrorReadFailure(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}
	err := parseError(resp, "setup failed")
	if !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "setup failed: status 502") {
		t.Fatalf("parseError = %v, want operation, status and read failure", err)
	}
}

func sessionErrorHandler(t *testing.T, method, path string, status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method == method && r.URL.Path == path {
			w.WriteHeader(status)
			writeTestResponse(t, w, body)
			return
		}

		http.NotFound(w, r)
	}
}

func TestNewSessionCreateError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		writeTestResponse(t, w, `{"error":"port in use"}`)
	}))
	t.Cleanup(server.Close)

	_, err := NewSession(Config{DBType: MySQL, ControlPlane: server.URL, Database: "db"})
	if err == nil || !strings.Contains(err.Error(), "port in use") {
		t.Fatalf("NewSession() error = %v", err)
	}
}

func TestNewSessionWorkerSlots(t *testing.T) {
	t.Parallel()

	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			respondToWorkerSlotCreate(t, w, r)
		case r.Method == http.MethodDelete && r.URL.Path == "/sessions/65535":
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	closeSession := func(session *Session) {
		t.Helper()

		if err := session.Close(); err != nil {
			t.Errorf("close session: %v", err)
		}
	}

	config := Config{
		DBType: MySQL, ControlPlane: server.URL, Database: "orders",
		BasePort: 65533, WorkerID: 1, WorkerSlots: 2,
	}
	session, err := NewSession(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeSession(session) })

	if got := session.DSN("user", "pass"); got != "user:pass@tcp(127.0.0.1:65535)/orders" {
		t.Errorf("DSN = %q", got)
	}

	closeSession(session)

	config.Database = "users"
	replacement, err := NewSession(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeSession(replacement) })

	closeSession(session)
	if got := deletes.Load(); got != 1 {
		t.Errorf("DELETE calls before replacement closes = %d, want 1", got)
	}
}

func respondToWorkerSlotCreate(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()

	var req createSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("decode create request: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	switch req.Port {
	case 65534:
		w.WriteHeader(http.StatusConflict)
	case 65535:
		w.WriteHeader(http.StatusCreated)
	default:
		t.Errorf("unexpected port %d", req.Port)
		w.WriteHeader(http.StatusBadRequest)
	}
}

func TestNewSessionWorkerSlotErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status int
		slots  int
		calls  int32
		want   string
	}{
		{"range overflow", http.StatusConflict, 3, 0, "proxy port must not exceed 65535"},
		{"all busy", http.StatusConflict, 2, 2, "65534-65535: failed to create session: bind permission denied"},
		{"non-conflict", http.StatusBadRequest, 2, 1, "status 400"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempt := calls.Add(1)
				w.WriteHeader(tc.status)
				if tc.status == http.StatusConflict && attempt == 2 {
					writeTestResponse(t, w, `{"error":"bind permission denied"}`)
				}
			}))
			t.Cleanup(server.Close)

			_, err := NewSession(Config{
				DBType: PostgreSQL, ControlPlane: server.URL, Database: "orders",
				BasePort: 65534, WorkerSlots: tc.slots,
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("NewSession() error = %v, want containing %q", err, tc.want)
			}
			if got := calls.Load(); got != tc.calls {
				t.Errorf("creation requests = %d, want %d", got, tc.calls)
			}
		})
	}
}

func TestWorkerSlotCloseRetry(t *testing.T) {
	t.Parallel()

	const token = "e0dc8c6c-b4b7-4fd8-9e04-68f87abfa8c8"
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
			w.Header().Set(sessionTokenHeader, token)
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method != http.MethodDelete || r.URL.Path != "/sessions/13306" || r.Header.Get(sessionTokenHeader) != token {
			t.Errorf("unexpected follow-up request: %s %s, token %q", r.Method, r.URL.Path, r.Header.Get(sessionTokenHeader))
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		switch deletes.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusPreconditionFailed)
		}
	}))
	t.Cleanup(server.Close)

	session, err := NewSession(Config{DBType: MySQL, Database: "orders", WorkerSlots: 2, ControlPlane: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	if err := session.Close(); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("Close() error = %v, want 503", err)
	}

	for range 2 {
		if err := session.Close(); err != nil {
			t.Fatalf("retry Close(): %v", err)
		}
	}
}

func TestSessionTransportErrors(t *testing.T) {
	t.Parallel()

	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("network down")
	})}

	config := Config{
		DBType: MySQL, ControlPlane: "http://control.test", Database: "db",
		BasePort: 13306, HTTPClient: client,
	}
	session := &Session{config: config}

	tests := []struct {
		name   string
		invoke func() error
	}{
		{"setup", session.Setup},
		{"start", func() error { return session.StartTest("test") }},
		{"end", func() error { _, err := session.EndTest(); return err }},
		{"status", func() error { _, err := session.Status(); return err }},
		{"close", session.Close},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.invoke()
			if err == nil || !strings.Contains(err.Error(), "network down") {
				t.Fatalf("error = %v", err)
			}
		})
	}

	_, err := NewSession(config)
	if err == nil || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("NewSession() error = %v", err)
	}
}

func TestStatusDecodeError(t *testing.T) {
	t.Parallel()

	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("not-json")),
			Header:     make(http.Header),
		}, nil
	})}

	session := &Session{config: Config{
		ControlPlane: "http://control.test", BasePort: 13306, HTTPClient: client,
	}}

	if _, err := session.Status(); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("Status() error = %v", err)
	}
}

func TestSessionAccessors(t *testing.T) {
	t.Parallel()

	config := Config{DBType: PostgreSQL, Database: "db", WorkerID: 2}
	config.setDefaults()
	session := &Session{config: config}
	t.Cleanup(session.closeHTTP)

	if session.DBType() != PostgreSQL {
		t.Errorf("DBType() = %q", session.DBType())
	}
	if session.ProxyPort() != 15434 {
		t.Errorf("ProxyPort() = %d", session.ProxyPort())
	}
	if session.ProxyAddr() != "127.0.0.1:15434" {
		t.Errorf("ProxyAddr() = %q", session.ProxyAddr())
	}
}

type closeTrackingTransport struct {
	Transport  *http.Transport
	closeCalls atomic.Int32
}

type fakeTestingT struct {
	name     string
	cleanups []func()
	errors   []string
}

func (t *fakeTestingT) Cleanup(cleanup func()) { t.cleanups = append(t.cleanups, cleanup) }
func (t *fakeTestingT) Errorf(format string, args ...any) {
	t.errors = append(t.errors, fmt.Sprintf(format, args...))
}
func (t *fakeTestingT) Helper()      {}
func (t *fakeTestingT) Name() string { return t.name }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func (t *closeTrackingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return t.Transport.RoundTrip(request)
}

func (t *closeTrackingTransport) CloseIdleConnections() {
	t.closeCalls.Add(1)
	t.Transport.CloseIdleConnections()
}

package rewindly

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestSQLiteDefaultsAndConnectionOptions(t *testing.T) {
	t.Parallel()

	if got := SQLite.DefaultPort(); got != 0 {
		t.Errorf("DefaultPort() = %d, want 0 (no upstream socket)", got)
	}
	if got := SQLite.DefaultProxyPort(); got != 16300 {
		t.Errorf("DefaultProxyPort() = %d, want session ID 16300", got)
	}

	config := sqliteUnitConfig(filepath.Join(t.TempDir(), "test database.sqlite3"))
	config.WorkerID = 7
	config.setDefaults()
	session := &Session{config: config}
	t.Cleanup(session.closeHTTP)

	if config.Upstream != "" {
		t.Errorf("SQLite default upstream = %q, want empty", config.Upstream)
	}
	if session.DBType() != SQLite {
		t.Errorf("DBType() = %q, want sqlite", session.DBType())
	}
	if session.SessionID() != 16307 || session.ProxyPort() != session.SessionID() {
		t.Errorf("session ID = %d, proxy port = %d, want 16307", session.SessionID(), session.ProxyPort())
	}
	if got := session.ProxyAddr(); got != "" {
		t.Errorf("ProxyAddr() = %q, want empty (SQLite uses the original file)", got)
	}
	if got := session.DSN("", ""); got != config.Database {
		t.Errorf("DSN() = %q, want unmodified file path %q", got, config.Database)
	}

	wantOptions := map[string]interface{}{"database": config.Database}
	if got := session.ConnectionOptions("", ""); !reflect.DeepEqual(got, wantOptions) {
		t.Errorf("ConnectionOptions() = %#v, want %#v", got, wantOptions)
	}
}

func TestSQLiteConfigRejectsUnsupportedOptions(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "test.sqlite3")
	tests := []struct {
		name   string
		change func(*Config)
	}{
		{"missing path", func(c *Config) { c.Database = "" }},
		{"relative path", func(c *Config) { c.Database = "test.sqlite3" }},
		{"memory", func(c *Config) { c.Database = ":memory:" }},
		{"URI", func(c *Config) { c.Database = "file:" + path + "?mode=rwc" }},
		{"memory URI", func(c *Config) { c.Database = "file::memory:?cache=shared" }},
		{"missing disconnect", func(c *Config) { c.Disconnect = nil }},
		{"missing reconnect", func(c *Config) { c.Reconnect = nil }},
		{"upstream", func(c *Config) { c.Upstream = "127.0.0.1:3306" }},
		{"user", func(c *Config) { c.User = "user" }},
		{"password", func(c *Config) { c.Password = "password" }},
		{"search path", func(c *Config) { c.SearchPath = "main" }},
		{"excluded tables", func(c *Config) { c.ExceptTables = map[string]ExceptTableConfig{"users": {}} }},
		{"cached tables", func(c *Config) { c.ExceptTables = map[string]ExceptTableConfig{"users": {Cached: true}} }},
		{"passthrough", func(c *Config) { c.Passthrough = true }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := sqliteUnitConfig(path)
			test.change(&config)
			config.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("invalid SQLite configuration must not reach the control plane")
				return nil, errors.New("unexpected HTTP request")
			})}

			if session, err := NewSession(config); err == nil || session != nil {
				t.Fatalf("NewSession() = %#v, %v, want configuration error", session, err)
			}
		})
	}

	// The path is on the daemon's filesystem. Validation must not require it to
	// exist on the client's machine, nor reject an empty map of table options.
	config := sqliteUnitConfig(path)
	config.ExceptTables = map[string]ExceptTableConfig{}
	if err := validateConfig(config); err != nil {
		t.Fatalf("valid SQLite config with daemon-owned path: %v", err)
	}
}

func TestSQLiteHTTPContractAndHookOrder(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "not-on-client.sqlite3")
	var events sqliteUnitEvents
	server := httptest.NewServer(sqliteContractHandler(t, &events, path))
	t.Cleanup(server.Close)

	config := sqliteUnitConfig(path)
	config.ControlPlane = server.URL
	config.WorkerID = 7
	config.Disconnect = func() error { events.add("disconnect"); return nil }
	config.Reconnect = func() error { events.add("reconnect"); return nil }

	session, err := NewSession(config)
	if err != nil {
		t.Fatalf("NewSession(): %v", err)
	}
	t.Cleanup(session.closeHTTP)

	if err := session.Setup(); err != nil {
		t.Fatalf("Setup(): %v", err)
	}

	if err := session.StartTest("TestSQLite with spaces"); err != nil {
		t.Fatalf("StartTest(): %v", err)
	}

	result, err := session.EndTest()
	if err != nil || result == nil {
		t.Fatalf("EndTest() = %#v, %v", result, err)
	}
	if len(result.RestoreTables) != 0 || result.RestoreAllDependents {
		t.Errorf("SQLite whole-database restore metadata = %#v", result)
	}

	state, err := session.Status()
	if err != nil || state.ConnectedConnections != 0 || len(state.Tables) != 0 {
		t.Fatalf("Status() = %#v, %v", state, err)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	events.assert(t, []string{
		"POST /sessions",
		"disconnect", "POST /sessions/16307/setup", "reconnect",
		"POST /sessions/16307/test",
		"disconnect", "POST /sessions/16307/test/end", "reconnect",
		"GET /sessions/16307",
		"disconnect", "DELETE /sessions/16307",
	})
}

func sqliteContractHandler(t *testing.T, events *sqliteUnitEvents, path string) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		events.add(r.Method + " " + r.URL.Path)

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			assertSQLiteCreateRequest(t, r, path)
			w.WriteHeader(http.StatusCreated)
			writeTestResponse(t, w, `{"port":16307,"state":"connected"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sessions/16307/setup":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/sessions/16307/test":
			assertSQLiteStartRequest(t, r)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/sessions/16307/test/end":
			writeTestResponse(t, w, `{"restore_tables":[],"restore_all_dependents":false}`)
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/16307":
			writeTestResponse(t, w, `{"port":16307,"state":"connected","connected_connections":0,"tables":[],"restore_tables":[],"restore_all_dependents":false}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/sessions/16307":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

func assertSQLiteCreateRequest(t *testing.T, r *http.Request, path string) {
	t.Helper()

	if got := r.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("create Content-Type = %q", got)
	}

	var request map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Errorf("create request: %v", err)
	}

	want := map[string]interface{}{"port": float64(16307), "database": path}
	if !reflect.DeepEqual(request, want) {
		t.Errorf("create payload = %#v, want only %#v", request, want)
	}
}

func assertSQLiteStartRequest(t *testing.T, r *http.Request) {
	t.Helper()

	var request struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Errorf("start request: %v", err)
	}
	if request.Name != "TestSQLite_with_spaces" {
		t.Errorf("start name = %q", request.Name)
	}
}

func TestSQLiteDisconnectFailureStopsHTTPAndReconnect(t *testing.T) {
	t.Parallel()

	disconnectErr := errors.New("background worker has not stopped")

	for _, operation := range sqliteUnitOperations() {
		t.Run(operation.name, func(t *testing.T) {
			var events sqliteUnitEvents
			session := sqliteUnitSession(&events, func(*http.Request) (*http.Response, error) {
				t.Error("HTTP request after failed disconnect")
				return nil, errors.New("unexpected HTTP")
			})
			session.config.Disconnect = func() error { events.add("disconnect"); return disconnectErr }

			if err := operation.invoke(session); !errors.Is(err, disconnectErr) {
				t.Fatalf("%s() error = %v, want wrapped disconnect error", operation.name, err)
			}
			events.assert(t, []string{"disconnect"})
		})
	}
}

func TestSQLiteHTTPFailureKeepsConnectionsClosed(t *testing.T) {
	t.Parallel()

	for _, operation := range sqliteUnitOperations() {
		for _, failure := range []string{"daemon error", "transport error"} {
			t.Run(operation.name+"/"+failure, func(t *testing.T) {
				var events sqliteUnitEvents
				session := sqliteUnitSession(&events, func(request *http.Request) (*http.Response, error) {
					if failure == "transport error" {
						return nil, errors.New("network unavailable")
					}

					return sqliteUnitResponse(http.StatusConflict, `{"error":"database is locked"}`), nil
				})

				if err := operation.invoke(session); err == nil {
					t.Fatalf("%s() succeeded after %s", operation.name, failure)
				}
				events.assert(t, []string{"disconnect", operation.request})
			})
		}
	}
}

func TestSQLiteEndRetryPreservesActiveTest(t *testing.T) {
	t.Parallel()

	var events sqliteUnitEvents
	active := false
	endAttempts := 0

	session := sqliteUnitSession(&events, func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/sessions/16300/test":
			if active {
				return sqliteUnitResponse(http.StatusConflict, `{"error":"test already active"}`), nil
			}

			active = true
			return sqliteUnitResponse(http.StatusOK, ""), nil
		case "/sessions/16300/test/end":
			if !active {
				t.Error("retry lost active test")
			}

			endAttempts++
			if endAttempts == 1 {
				return sqliteUnitResponse(http.StatusConflict, `{"error":"database is locked"}`), nil
			}

			active = false
			return sqliteUnitResponse(http.StatusOK, `{"restore_tables":[],"restore_all_dependents":false}`), nil
		default:
			t.Errorf("unexpected endpoint: %s", request.URL.Path)
			return sqliteUnitResponse(http.StatusNotFound, ""), nil
		}
	})

	assertSQLiteEndRetry(t, session, &active)

	events.assert(t, []string{
		"POST /sessions/16300/test",
		"disconnect", "POST /sessions/16300/test/end",
		"disconnect", "POST /sessions/16300/test/end", "reconnect",
	})
}

func assertSQLiteEndRetry(t *testing.T, session *Session, active *bool) {
	t.Helper()

	if err := session.StartTest("TestRetry"); err != nil {
		t.Fatal(err)
	}

	if result, err := session.EndTest(); err == nil || result != nil || !*active {
		t.Fatalf("failed end = %#v, %v; active = %v", result, err, *active)
	}

	if result, err := session.EndTest(); err != nil || result == nil || *active {
		t.Fatalf("retried end = %#v, %v; active = %v", result, err, *active)
	}
}

func TestSQLiteMalformedEndResponseRequiresStatusBeforeReconnect(t *testing.T) {
	t.Parallel()

	var events sqliteUnitEvents
	session := sqliteUnitSession(&events, func(request *http.Request) (*http.Response, error) {
		switch {
		case request.Method == http.MethodPost && request.URL.Path == "/sessions/16300/test/end":
			// The daemon restored successfully, but the response was truncated in
			// transit. Retrying EndTest would now target an inactive test.
			return sqliteUnitResponse(http.StatusOK, `{"restore_tables":`), nil
		case request.Method == http.MethodGet && request.URL.Path == "/sessions/16300":
			return sqliteUnitResponse(http.StatusOK, `{"port":16300,"state":"connected","connected_connections":0,"tables":[],"restore_tables":[],"restore_all_dependents":false}`), nil
		default:
			t.Errorf("unexpected request: %s %s", request.Method, request.URL.Path)
			return sqliteUnitResponse(http.StatusNotFound, ""), nil
		}
	})

	if result, err := session.EndTest(); result != nil || err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("EndTest() = %#v, %v, want response decoding error", result, err)
	}
	events.assert(t, []string{"disconnect", "POST /sessions/16300/test/end"})

	state, err := session.Status()
	if err != nil || state.State != "connected" || state.Test != "" {
		t.Fatalf("Status() = %#v, %v, want restored session with no active test", state, err)
	}

	// The caller has established restoration completed. Retry only its opener,
	// preserving the original daemon operation rather than repeating it.
	if err := session.config.Reconnect(); err != nil {
		t.Fatal(err)
	}
	events.assert(t, []string{
		"disconnect", "POST /sessions/16300/test/end",
		"GET /sessions/16300", "reconnect",
	})
}

func TestSQLiteCloseFailureRetainsOwnedHTTPClientForRetry(t *testing.T) {
	t.Parallel()

	var events sqliteUnitEvents
	attempts := 0
	transport := &sqliteUnitCloseTransport{roundTrip: func(request *http.Request) (*http.Response, error) {
		events.add(request.Method + " " + request.URL.Path)
		attempts++
		if attempts == 1 {
			return sqliteUnitResponse(http.StatusConflict, `{"error":"database is locked"}`), nil
		}

		response := sqliteUnitResponse(http.StatusNoContent, "")
		response.Body = sqliteTrackedResponseBody{response.Body, &events}
		return response, nil
	}, onClose: func() { events.add("close idle connections") }}

	config := sqliteUnitConfig("/daemon/test.sqlite3")
	config.ControlPlane = "http://control.test"
	config.BasePort = 16300
	config.HTTPClient = &http.Client{Transport: transport}
	config.ownsHTTPClient = true
	config.Disconnect = func() error { events.add("disconnect"); return nil }
	config.Reconnect = func() error { events.add("reconnect"); return nil }
	session := &Session{config: config}

	if err := session.Close(); err == nil {
		t.Fatal("first Close() succeeded despite restore failure")
	}
	if transport.closeCalls != 0 {
		t.Errorf("failed deletion closed HTTP client %d times", transport.closeCalls)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("retried Close(): %v", err)
	}
	if transport.closeCalls != 1 {
		t.Errorf("successful deletion CloseIdleConnections calls = %d, want 1", transport.closeCalls)
	}

	events.assert(t, []string{
		"disconnect", "DELETE /sessions/16300",
		"disconnect", "DELETE /sessions/16300",
		"close response body", "close idle connections",
	})
}

func TestSQLiteReconnectErrorReportsSuccessfulOperation(t *testing.T) {
	t.Parallel()

	reconnectErr := errors.New("failed to reopen application database")

	for _, operation := range []string{"setup", "end test"} {
		t.Run(operation, func(t *testing.T) {
			var events sqliteUnitEvents
			session := sqliteUnitSession(&events, func(request *http.Request) (*http.Response, error) {
				if operation == "setup" {
					return sqliteUnitResponse(http.StatusNoContent, ""), nil
				}

				return sqliteUnitResponse(http.StatusOK, `{"restore_tables":[],"restore_all_dependents":false}`), nil
			})
			session.config.Reconnect = func() error { events.add("reconnect"); return reconnectErr }

			var err error
			var result *EndTestResult
			if operation == "setup" {
				err = session.Setup()
			} else {
				result, err = session.EndTest()
				if result == nil {
					t.Fatal("successful restore metadata lost after reconnect failure")
				}
			}

			assertSQLiteReconnectError(t, operation, err, reconnectErr)
		})
	}
}

func assertSQLiteReconnectError(t *testing.T, operation string, err, reconnectErr error) {
	t.Helper()

	var reconnectFailure *ReconnectError
	if !errors.As(err, &reconnectFailure) || !errors.Is(err, reconnectErr) {
		t.Fatalf("error = %T %v, want wrapped *ReconnectError", err, err)
	}
	if reconnectFailure.Operation != operation || reconnectFailure.Err != reconnectErr {
		t.Errorf("ReconnectError = %#v", reconnectFailure)
	}
	if !strings.Contains(err.Error(), operation) || !strings.Contains(err.Error(), reconnectErr.Error()) {
		t.Errorf("ReconnectError.Error() = %q", err.Error())
	}
}

func TestSQLiteTrackTestReportsRestorationAndReconnectFailures(t *testing.T) {
	t.Parallel()

	for _, failure := range []string{"database is locked", "reconnect failed"} {
		t.Run(failure, func(t *testing.T) {
			session := sqliteCleanupFailureSession(failure)

			test := &fakeTestingT{name: "TestSQLiteCleanup"}
			if err := session.TrackTest(test); err != nil {
				t.Fatalf("TrackTest(): %v", err)
			}
			if len(test.cleanups) != 1 {
				t.Fatalf("cleanup count = %d, want 1", len(test.cleanups))
			}

			test.cleanups[0]()
			if len(test.errors) != 1 || !strings.Contains(test.errors[0], failure) {
				t.Errorf("cleanup errors = %v, want %q", test.errors, failure)
			}
		})
	}
}

func sqliteCleanupFailureSession(failure string) *Session {
	var events sqliteUnitEvents
	session := sqliteUnitSession(&events, func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/sessions/16300/test" {
			return sqliteUnitResponse(http.StatusOK, ""), nil
		}
		if failure == "database is locked" {
			return sqliteUnitResponse(http.StatusConflict, `{"error":"database is locked"}`), nil
		}

		return sqliteUnitResponse(http.StatusOK, `{"restore_tables":[],"restore_all_dependents":false}`), nil
	})

	if failure == "reconnect failed" {
		session.config.Reconnect = func() error { events.add("reconnect"); return errors.New(failure) }
	}

	return session
}

func TestWireSessionsDoNotInvokeSQLiteHooks(t *testing.T) {
	t.Parallel()

	for _, dbType := range []DBType{MySQL, PostgreSQL} {
		t.Run(string(dbType), func(t *testing.T) {
			var events sqliteUnitEvents
			session := sqliteUnitSession(&events, func(request *http.Request) (*http.Response, error) {
				switch request.URL.Path {
				case "/sessions/16300/setup":
					return sqliteUnitResponse(http.StatusNoContent, ""), nil
				case "/sessions/16300/test":
					return sqliteUnitResponse(http.StatusCreated, ""), nil
				case "/sessions/16300/test/end":
					return sqliteUnitResponse(http.StatusOK, `{"restore_tables":[],"restore_all_dependents":false}`), nil
				default:
					return sqliteUnitResponse(http.StatusNoContent, ""), nil
				}
			})
			session.config.DBType = dbType

			for _, invoke := range []func() error{session.Setup, func() error { return session.StartTest("test") }, func() error { _, err := session.EndTest(); return err }, session.Close} {
				if err := invoke(); err != nil {
					t.Fatal(err)
				}
			}

			events.assert(t, []string{
				"POST /sessions/16300/setup", "POST /sessions/16300/test",
				"POST /sessions/16300/test/end", "DELETE /sessions/16300",
			})
		})
	}
}

func sqliteUnitConfig(path string) Config {
	return Config{DBType: SQLite, Database: path, Disconnect: func() error { return nil }, Reconnect: func() error { return nil }}
}

func sqliteUnitSession(events *sqliteUnitEvents, roundTrip roundTripFunc) *Session {
	config := sqliteUnitConfig("/daemon/test.sqlite3")
	config.ControlPlane = "http://control.test"
	config.BasePort = 16300
	config.Disconnect = func() error { events.add("disconnect"); return nil }
	config.Reconnect = func() error { events.add("reconnect"); return nil }
	config.HTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		events.add(request.Method + " " + request.URL.Path)
		return roundTrip(request)
	})}

	return &Session{config: config}
}

func sqliteUnitResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func sqliteUnitOperations() []struct {
	name    string
	request string
	invoke  func(*Session) error
} {
	return []struct {
		name    string
		request string
		invoke  func(*Session) error
	}{
		{"Setup", "POST /sessions/16300/setup", func(session *Session) error { return session.Setup() }},
		{"EndTest", "POST /sessions/16300/test/end", func(session *Session) error { _, err := session.EndTest(); return err }},
		{"Close", "DELETE /sessions/16300", func(session *Session) error { return session.Close() }},
	}
}

type sqliteUnitEvents struct {
	mu     sync.Mutex
	values []string
}

func (e *sqliteUnitEvents) add(value string) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.values = append(e.values, value)
}

func (e *sqliteUnitEvents) assert(t *testing.T, want []string) {
	t.Helper()

	e.mu.Lock()
	defer e.mu.Unlock()

	if !reflect.DeepEqual(e.values, want) {
		t.Errorf("lifecycle order = %v, want %v", e.values, want)
	}
}

type sqliteUnitCloseTransport struct {
	roundTrip  roundTripFunc
	closeCalls int
	onClose    func()
}

func (t *sqliteUnitCloseTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return t.roundTrip(request)
}

func (t *sqliteUnitCloseTransport) CloseIdleConnections() {
	t.closeCalls++
	if t.onClose != nil {
		t.onClose()
	}
}

type sqliteTrackedResponseBody struct {
	io.ReadCloser
	events *sqliteUnitEvents
}

func (b sqliteTrackedResponseBody) Close() error {
	b.events.add("close response body")
	return b.ReadCloser.Close()
}

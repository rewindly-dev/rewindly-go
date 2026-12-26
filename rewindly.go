// Package rewindly provides a Go client for the Rewindly database proxy.
//
// Rewindly tracks table modifications during tests and cleans them up automatically,
// providing clean-state testing without transactions or manual cleanup.
//
// Basic usage with testing package:
//
//	var session *rewindly.Session
//	var db *sql.DB
//
//	func TestMain(m *testing.M) {
//	    var err error
//	    session, err = rewindly.NewSession(rewindly.Config{
//	        DBType:   rewindly.MySQL,
//	        Database: "myapp_test",
//	        User:     "root",
//	        Password: "root",
//	    })
//	    if err != nil {
//	        log.Fatal(err)
//	    }
//	    db, _ = sql.Open("mysql", session.DSN("root", "root"))
//	    if err := db.Ping(); err != nil {
//	        log.Fatal(err)
//	    }
//	    if err := session.Setup(); err != nil {
//	        log.Fatal(err)
//	    }
//	    code := m.Run()
//	    _ = db.Close()
//	    _ = session.Close()
//	    os.Exit(code)
//	}
//
//	func TestExample(t *testing.T) {
//	    if err := session.TrackTest(t); err != nil {
//	        t.Fatal(err)
//	    }
//
//	    // Your test code here - all changes will be cleaned up
//	}
package rewindly

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DBType represents the database type.
type DBType string

const (
	// MySQL database type
	MySQL DBType = "mysql"
	// PostgreSQL database type
	PostgreSQL DBType = "postgres"
	// SQLite restores a local file using snapshots rather than a TCP proxy.
	SQLite DBType = "sqlite"
)

// ExceptTableConfig controls cleanup behavior for an excluded table.
type ExceptTableConfig struct {
	// Cached preserves rows present at Setup time and removes rows added by tests.
	// When false, the table is excluded from cleanup entirely.
	Cached bool `json:"cached"`
}

const (
	defaultControlPlane   = "http://127.0.0.1:13000"
	defaultHTTPTimeout    = 120 * time.Second
	defaultKeepAlive      = 120 * time.Second
	defaultMaxIdlePerHost = 1
	sessionTokenHeader    = "Rewindly-Session-Token"
)

// DefaultPort returns the default database port, or zero for SQLite.
func (t DBType) DefaultPort() int {
	switch t {
	case PostgreSQL:
		return 5432
	case SQLite:
		return 0
	default:
		return 3306
	}
}

// DefaultProxyPort returns the default proxy port, or base session ID for SQLite.
func (t DBType) DefaultProxyPort() int {
	switch t {
	case PostgreSQL:
		return 15432
	case SQLite:
		return 16300
	default:
		return 13306
	}
}

// Config holds the configuration for creating a Rewindly session.
type Config struct {
	// DBType is the database type (mysql, postgres or sqlite). Required.
	DBType DBType

	// ControlPlane is the HTTP address of the control plane.
	// Default: "http://127.0.0.1:13000"
	ControlPlane string

	// Upstream is the address of the upstream database.
	// Default: "127.0.0.1:3306" for MySQL, "127.0.0.1:5432" for PostgreSQL
	Upstream string

	// Database is the database name, or an existing absolute SQLite file path
	// on the daemon's filesystem.
	Database string

	// User is the database user.
	User string

	// Password is the database password.
	Password string

	// SearchPath is the PostgreSQL search_path used by cleanup queries.
	SearchPath string

	// ExceptTables configures tables that are excluded from full cleanup.
	ExceptTables map[string]ExceptTableConfig

	// Passthrough bypasses SQL tracking while retaining proxy transport.
	Passthrough bool

	// WorkerID is used to calculate the proxy port.
	// Proxy port (or SQLite session ID) = BasePort + WorkerID.
	// Default: 0
	WorkerID int

	// WorkerSlots is the number of consecutive worker IDs to try, starting at
	// WorkerID. MySQL and PostgreSQL advance to the next slot on HTTP 409.
	// Each concurrent session still needs its own database.
	// The default (0) and 1 both use only WorkerID.
	WorkerSlots int

	// BasePort is the base port for the proxy, or the base SQLite session ID.
	// Default: 13306 for MySQL, 15432 for PostgreSQL, 16300 for SQLite.
	BasePort int

	// Disconnect is required for SQLite. It must stop all database users and
	// background work, finalize statements, and close every application connection.
	// It is called before setup, restoration, and session deletion, including retries.
	Disconnect func() error

	// Reconnect is required for SQLite. It must reopen the application's database
	// pools and restore connection-local settings, including any logger/decorators.
	// It is called only after successful setup or restoration, never after deletion.
	Reconnect func() error

	// HTTPClient is the HTTP client to use for API calls.
	// When nil, a session-owned client with persistent connections is used.
	HTTPClient *http.Client

	ownsHTTPClient bool
}

func (c *Config) setDefaults() {
	if c.ControlPlane == "" {
		c.ControlPlane = defaultControlPlane
	}
	if c.Upstream == "" && c.DBType != SQLite {
		c.Upstream = fmt.Sprintf("127.0.0.1:%d", c.DBType.DefaultPort())
	}
	if c.BasePort == 0 {
		c.BasePort = c.DBType.DefaultProxyPort()
	}
	if c.HTTPClient == nil {
		transport, ok := http.DefaultTransport.(*http.Transport)
		if ok {
			transport = transport.Clone()
		} else {
			transport = &http.Transport{Proxy: http.ProxyFromEnvironment}
		}

		transport.MaxIdleConns = defaultMaxIdlePerHost
		transport.MaxIdleConnsPerHost = defaultMaxIdlePerHost
		transport.IdleConnTimeout = defaultKeepAlive
		transport.DisableCompression = true

		c.HTTPClient = &http.Client{
			Transport: transport,
			Timeout:   defaultHTTPTimeout,
		}
		c.ownsHTTPClient = true
	}

	c.ControlPlane = strings.TrimRight(c.ControlPlane, "/")
}

func (c *Config) proxyPort() int {
	return c.BasePort + c.WorkerID
}

func (c *Config) proxyAddr() string {
	return fmt.Sprintf("127.0.0.1:%d", c.proxyPort())
}

// Session represents a Rewindly session with the control plane.
type Session struct {
	config    Config
	endpoints sessionEndpoints
	token     string
	closeOnce func() error
}

type sessionEndpoints struct {
	status, setup      string
	startTest, endTest postEndpoint
}

// Clone the parsed request so transports and redirects get independent URL
// and header values on every call.
type postEndpoint struct {
	template *http.Request
	err      error
}

func newPostEndpoint(endpoint string) postEndpoint {
	request, err := http.NewRequest(http.MethodPost, endpoint, nil)
	return postEndpoint{template: request, err: err}
}

func (p postEndpoint) request(payload string) (*http.Request, error) {
	if p.err != nil {
		return nil, p.err
	}

	req := p.template.Clone(p.template.Context())
	if payload != "" {
		req.Body = io.NopCloser(strings.NewReader(payload))
		req.ContentLength = int64(len(payload))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(payload)), nil
		}

		req.Header.Set("Content-Type", "application/json")
	}

	return req, nil
}

func buildSessionEndpoints(config Config) sessionEndpoints {
	status := fmt.Sprintf("%s/sessions/%d", config.ControlPlane, config.proxyPort())

	return sessionEndpoints{
		status:    status,
		setup:     status + "/setup",
		startTest: newPostEndpoint(status + "/test"),
		endTest:   newPostEndpoint(status + "/test/end"),
	}
}

func (s *Session) sessionEndpoints() sessionEndpoints {
	if s.endpoints.status == "" {
		return buildSessionEndpoints(s.config)
	}

	return s.endpoints
}

// SessionState represents the current state of a session.
type SessionState struct {
	Port                 int      `json:"port"`
	State                string   `json:"state"`
	ConnectedConnections int      `json:"connected_connections"`
	Test                 string   `json:"test,omitempty"`
	Tables               []string `json:"tables"`
	RestoreTables        []string `json:"restore_tables"`
	RestoreAllDependents bool     `json:"restore_all_dependents"`
}

// EndTestResult describes baseline rows an integration may need to restore
// after the daemon has removed rows created by the test.
type EndTestResult struct {
	RestoreTables        []string `json:"restore_tables"`
	RestoreAllDependents bool     `json:"restore_all_dependents"`
}

// TestingT is the subset of testing.TB required by TrackTest.
type TestingT interface {
	Cleanup(func())
	Errorf(format string, args ...any)
	Helper()
	Name() string
}

type createSessionRequest struct {
	Port         int                          `json:"port"`
	Upstream     string                       `json:"upstream"`
	Database     string                       `json:"database"`
	User         string                       `json:"user"`
	Password     string                       `json:"password"`
	SearchPath   string                       `json:"search_path,omitempty"`
	ExceptTables map[string]ExceptTableConfig `json:"except_tables,omitempty"`
	Passthrough  bool                         `json:"passthrough"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// NewSession creates a new session with the Rewindly control plane.
// This spawns a proxy on a port selected by Config.WorkerID and Config.WorkerSlots
// for MySQL/PostgreSQL, or registers
// an existing SQLite file under the numeric session ID without a listener.
func NewSession(config Config) (*Session, error) {
	if err := validateConfig(config); err != nil {
		return nil, err
	}

	config.setDefaults()
	slots := max(1, config.WorkerSlots)
	session := &Session{config: config}

	if config.WorkerID > 65535-config.BasePort-(slots-1) {
		session.closeHTTP()

		if config.DBType == SQLite {
			return nil, fmt.Errorf("SQLite session ID must not exceed 65535")
		}

		return nil, fmt.Errorf("proxy port must not exceed 65535")
	}

	if err := session.createInAvailableSlot(slots); err != nil {
		session.closeHTTP()
		return nil, err
	}

	session.endpoints = buildSessionEndpoints(session.config)
	if slots > 1 && session.token == "" {
		session.closeOnce = sync.OnceValue(session.close)
	}

	return session, nil
}

func (s *Session) createInAvailableSlot(slots int) error {
	firstPort := s.config.proxyPort()
	var lastConflict error
	for range slots {
		conflict, err := s.create()
		if err == nil || !conflict || slots == 1 {
			return err
		}

		lastConflict = err
		s.config.WorkerID++
	}

	return fmt.Errorf("no available Rewindly worker slots in proxy port range %d-%d: %w",
		firstPort, firstPort+slots-1, lastConflict)
}

func validateConfig(config Config) error {
	if config.DBType == "" {
		return fmt.Errorf("db type is required")
	}
	if config.DBType != MySQL && config.DBType != PostgreSQL && config.DBType != SQLite {
		return fmt.Errorf("unsupported db type %q", config.DBType)
	}
	if config.Database == "" {
		return fmt.Errorf("database is required")
	}
	if config.WorkerID < 0 {
		return fmt.Errorf("worker ID must not be negative")
	}
	if config.WorkerSlots < 0 {
		return fmt.Errorf("worker slots must not be negative")
	}
	if config.BasePort < 0 || config.BasePort > 65535 {
		return fmt.Errorf("base port must be between 0 and 65535")
	}

	if config.DBType == SQLite {
		if config.WorkerSlots > 1 {
			return fmt.Errorf("multiple worker slots are only supported for MySQL and PostgreSQL")
		}

		return validateSQLiteConfig(config)
	}

	return nil
}

func (s *Session) create() (conflict bool, err error) {
	reqBody := createSessionRequest{
		Port:         s.config.proxyPort(),
		Upstream:     s.config.Upstream,
		Database:     s.config.Database,
		User:         s.config.User,
		Password:     s.config.Password,
		SearchPath:   s.config.SearchPath,
		ExceptTables: s.config.ExceptTables,
		Passthrough:  s.config.Passthrough,
	}

	var payload any = reqBody
	if s.config.DBType == SQLite {
		payload = sqliteCreateSessionRequest{Port: s.SessionID(), Database: s.config.Database}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return false, fmt.Errorf("failed to marshal request: %w", err)
	}

	resp, err := s.config.HTTPClient.Post(
		s.config.ControlPlane+"/sessions",
		"application/json",
		bytes.NewReader(body),
	)
	if err != nil {
		return false, fmt.Errorf("failed to create session: %w", err)
	}
	defer closeResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return resp.StatusCode == http.StatusConflict, parseError(resp, "failed to create session")
	}

	if s.config.WorkerSlots > 1 {
		s.token = resp.Header.Get(sessionTokenHeader)
	}

	return false, nil
}

// Setup completes session setup and caches the primary keys of seed rows for
// except tables whose Cached option is true. Call it after loading seed data
// and before starting the first test. SQLite disconnects, snapshots the whole
// file, then reconnects on success. A failed operation leaves connections closed.
func (s *Session) Setup() error {
	return s.sqliteConnectionBoundary("setup", s.setup)
}

func (s *Session) setup() error {
	endpoint := s.sessionEndpoints().setup
	req, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create setup request: %w", err)
	}

	resp, err := s.config.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("setup failed: %w", err)
	}
	defer closeResponseBody(resp.Body)

	if resp.StatusCode != http.StatusNoContent {
		return parseError(resp, "setup failed")
	}

	return nil
}

// StartTest starts tracking for a new test.
func (s *Session) StartTest(testName string) error {
	testName = sanitizeTestName(testName)
	endpoint := s.sessionEndpoints().startTest

	// Sanitization leaves only ASCII characters that need no JSON escaping.
	req, err := endpoint.request(`{"name":"` + testName + `"}`)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := s.config.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to start test: %w", err)
	}
	defer closeResponseBody(resp.Body)

	wantStatus := http.StatusCreated
	if s.config.DBType == SQLite {
		wantStatus = http.StatusOK
	}

	if resp.StatusCode != wantStatus {
		return parseError(resp, "failed to start test")
	}

	return nil
}

// EndTest stops tracking, cleans up modified tables, and returns restoration
// metadata captured before the daemon clears the tracked session state.
// SQLite closes connections and restores the full baseline. A failed restore
// leaves connections closed and the daemon test active; fix the cause and retry.
// If reconnection fails after restoration, result is non-nil and the error is a
// ReconnectError: retry the Reconnect callback rather than EndTest.
// If the HTTP response is lost or undecodable, check Status with connections
// closed before retrying: restoration may already have completed on the daemon.
func (s *Session) EndTest() (*EndTestResult, error) {
	if s.config.DBType != SQLite {
		return s.endTest()
	}

	var result *EndTestResult
	err := s.sqliteConnectionBoundary("end test", func() error {
		var err error
		result, err = s.endTest()
		return err
	})

	return result, err
}

func (s *Session) endTest() (*EndTestResult, error) {
	req, err := s.sessionEndpoints().endTest.request("")
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := s.config.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cleanup failed: %w", err)
	}
	defer closeResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return nil, parseError(resp, "cleanup failed")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read cleanup response: %w", err)
	}

	if bytes.Equal(body, []byte(`{"restore_tables":[],"restore_all_dependents":false}`)) {
		return &EndTestResult{RestoreTables: []string{}}, nil
	}

	var result EndTestResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to decode cleanup response: %w", err)
	}

	return &result, nil
}

// TrackTest starts tracking and registers daemon cleanup with the standard Go
// test lifecycle. Use TrackTestWithRestore when mutable baseline rows require
// adapter-level restoration.
func (s *Session) TrackTest(t TestingT) error {
	return s.TrackTestWithRestore(t, nil)
}

// TrackTestWithRestore starts tracking and passes the atomic end response to
// restore after daemon cleanup. It is safe to use multiple database connections
// within the test; concurrent tests still require independent sessions and
// databases.
func (s *Session) TrackTestWithRestore(
	t TestingT,
	restore func(*EndTestResult) error,
) error {
	t.Helper()

	if err := s.StartTest(t.Name()); err != nil {
		return err
	}

	t.Cleanup(func() {
		t.Helper()

		result, err := s.EndTest()
		if err != nil {
			t.Errorf("rewindly cleanup failed: %v", err)
			return
		}

		if restore != nil {
			if err := restore(result); err != nil {
				t.Errorf("rewindly baseline restore failed: %v", err)
			}
		}
	})

	return nil
}

// Status returns the current session status.
func (s *Session) Status() (*SessionState, error) {
	endpoint := s.sessionEndpoints().status
	resp, err := s.config.HTTPClient.Get(endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to get session status: %w", err)
	}
	defer closeResponseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return nil, parseError(resp, "failed to get session status")
	}

	var state SessionState
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &state, nil
}

// Close deletes the session and stops the proxy. SQLite disconnects first and
// restores any active test before deletion, without reconnecting. A failed
// deletion retains the session for retry with application connections closed.
// For automatic worker slots, retry failed deletions with a daemon that issues
// session tokens. With older daemons, Close returns the first attempt's result
// on subsequent calls because the port may belong to another session.
func (s *Session) Close() error {
	if s.closeOnce != nil {
		return s.closeOnce()
	}

	return s.close()
}

func (s *Session) close() error {
	if s.config.DBType == SQLite {
		if err := s.config.Disconnect(); err != nil {
			return fmt.Errorf("SQLite disconnect before close: %w", err)
		}
	} else {
		defer s.closeHTTP()
	}

	endpoint := s.sessionEndpoints().status
	req, err := http.NewRequest(http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	if s.token != "" {
		req.Header.Set(sessionTokenHeader, s.token)
	}

	resp, err := s.config.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to close session: %w", err)
	}

	sessionGone := s.token != "" && resp.StatusCode == http.StatusPreconditionFailed
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent && !sessionGone {
		defer closeResponseBody(resp.Body)
		return parseError(resp, "failed to close session")
	}

	closeResponseBody(resp.Body)
	if s.config.DBType == SQLite {
		s.closeHTTP()
	}

	return nil
}

func parseError(resp *http.Response, prefix string) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: status %d: read error response: %w", prefix, resp.StatusCode, err)
	}

	var errResp errorResponse
	if json.Unmarshal(body, &errResp) == nil && errResp.Error != "" {
		return fmt.Errorf("%s: %s", prefix, errResp.Error)
	}

	return fmt.Errorf("%s: status %d", prefix, resp.StatusCode)
}

func closeResponseBody(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, body) //nolint:errcheck // Drain to EOF for HTTP/1.x connection reuse.
	_ = body.Close()                 //nolint:errcheck // Closing cannot change the completed operation.
}

func (s *Session) closeHTTP() {
	if s.config.ownsHTTPClient {
		s.config.HTTPClient.CloseIdleConnections()
	}
}

// DBType returns the database type.
func (s *Session) DBType() DBType {
	return s.config.DBType
}

// ProxyAddr returns the address the proxy is listening on, or an empty string
// for SQLite sessions, which have no TCP listener.
func (s *Session) ProxyAddr() string {
	if s.config.DBType == SQLite {
		return ""
	}

	return s.config.proxyAddr()
}

// ProxyPort returns the proxy port, or the numeric session ID for SQLite.
func (s *Session) ProxyPort() int {
	return s.config.proxyPort()
}

// SessionID returns the numeric identifier used in control-plane requests.
func (s *Session) SessionID() int {
	return s.config.proxyPort()
}

// DSN returns a connection string for connecting through the proxy, or the raw
// SQLite file path. Add driver-specific SQLite options in the caller's opener.
func (s *Session) DSN(user, password string) string {
	switch s.config.DBType {
	case SQLite:
		return s.config.Database
	case PostgreSQL:
		dsn := url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(user, password),
			Host:     s.config.proxyAddr(),
			Path:     "/" + s.config.Database,
			RawQuery: "sslmode=disable",
		}
		return dsn.String()
	default:
		return fmt.Sprintf("%s:%s@tcp(%s)/%s",
			user, password, s.config.proxyAddr(), s.config.Database)
	}
}

// ConnectionOptions returns connection parameters for database drivers.
func (s *Session) ConnectionOptions(user, password string) map[string]interface{} {
	if s.config.DBType == SQLite {
		return map[string]interface{}{"database": s.config.Database}
	}

	return map[string]interface{}{
		"host":     "127.0.0.1",
		"port":     s.config.proxyPort(),
		"database": s.config.Database,
		"user":     user,
		"password": password,
	}
}

func safeTestNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
		b >= '0' && b <= '9' || b == '_' || b == '-' || b == '.'
}

func sanitizeTestName(name string) string {
	prefix := 0
	for prefix < len(name) && safeTestNameByte(name[prefix]) {
		prefix++
	}

	if prefix == len(name) {
		return name
	}

	var result strings.Builder
	result.Grow(len(name))
	result.WriteString(name[:prefix])

	for i := prefix; i < len(name); i++ {
		b := name[i]
		switch {
		case b == ' ' || b == '\t' || b == '\n' || b == '\r':
			result.WriteByte('_')
		case safeTestNameByte(b):
			result.WriteByte(b)
		}
	}

	return result.String()
}

package rewindly

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"time"
)

// PoolConfig describes a shared set of MySQL or PostgreSQL databases.
// Config.Database is a prefix. A worker uses <prefix>_<zero-based ID>.
type PoolConfig struct {
	Config
	Name string
	// Size overrides REWINDLY_WORKERS. Zero uses the environment, then go test -parallel.
	Size int
	// Version identifies a compatible schema and fixture set across packages.
	Version string
	// Prepare optionally provisions the named database before the first Open.
	Prepare func(context.Context, string) error
	// Open must return a new, exclusively owned pool using the supplied proxy address.
	Open func(addr, database string) (*sql.DB, error)
	// Setup runs once per worker before capturing the baseline.
	Setup func(context.Context, *sql.DB) error
	// Restore runs after daemon cleanup, while this test still owns the worker.
	Restore func(*sql.DB, *EndTestResult) error
}

// Pool is a process-local handle. Matching handles share workers via rewindlyd.
type Pool struct {
	config PoolConfig
	url    string
	size   func() int
	spec   func() ([]byte, error)
}

// Worker is valid only until the test's cleanup runs.
type Worker struct {
	ID       int
	Database string
	DB       *sql.DB
}

var poolName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// NewPool constructs a handle without reserving any workers.
func NewPool(c PoolConfig) (*Pool, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}

	c.setDefaults()
	c.ExceptTables = maps.Clone(c.ExceptTables)

	// A shared helper can construct its handle before testing parses -parallel.
	size := sync.OnceValue(c.resolveSize)
	spec := sync.OnceValues(func() ([]byte, error) {
		return c.marshalSpec(size())
	})

	return &Pool{config: c, url: c.ControlPlane + "/pools/" + c.Name + "/", size: size, spec: spec}, nil
}

func (c *PoolConfig) resolveSize() int {
	if c.Size > 0 {
		return c.Size
	}
	if f := flag.Lookup("test.parallel"); f != nil && flag.Parsed() {
		if n, err := strconv.Atoi(f.Value.String()); err == nil && n > 0 {
			return min(n, 65535)
		}
	}

	return min(runtime.GOMAXPROCS(0), 65535)
}

func (c *PoolConfig) marshalSpec(size int) ([]byte, error) {
	request := map[string]any{
		"engine": c.DBType, "size": size, "database": c.Database, "upstream": c.Upstream,
		"user": c.User, "password": c.Password, "version": c.Version,
	}

	if c.SearchPath != "" {
		request["search_path"] = c.SearchPath
	}
	if c.ExceptTables != nil {
		request["except_tables"] = c.ExceptTables
	}

	return json.Marshal(request)
}

func (c *PoolConfig) validate() error {
	if err := validateConfig(c.Config); err != nil {
		return err
	}
	if c.DBType == SQLite || c.Passthrough || c.WorkerID != 0 || c.WorkerSlots != 0 || c.BasePort != 0 {
		return errors.New("pools require MySQL or PostgreSQL with automatic ports and tracking enabled")
	}

	if c.Size == 0 {
		size, err := poolSizeFromEnv()
		if err != nil {
			return err
		}

		c.Size = size
	}

	if !poolName.MatchString(c.Name) || c.Size < 0 || c.Size > 65535 || c.Open == nil {
		return errors.New("pool requires a name (letters, digits, _ or -), size 0..65535 and Open")
	}

	return nil
}

func poolSizeFromEnv() (int, error) {
	value, ok := os.LookupEnv("REWINDLY_WORKERS")
	if !ok {
		return 0, nil
	}

	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("REWINDLY_WORKERS must be between 1 and 65535, got %q", value)
	}

	return n, nil
}

// Size resolves the shared worker limit once. Call after flag.Parse in TestMain.
func (p *Pool) Size() int { return p.size() }

var errBusy = errors.New("all workers busy")

func (p *Pool) post(ctx context.Context, path, token string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Rewindly-Lease", token)
	}

	resp, err := p.config.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer closeResponseBody(resp.Body)

	if path == "acquire" && resp.StatusCode == http.StatusConflict {
		return errBusy
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return parseError(resp, "pool "+path)
	}

	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}

	return nil
}

// Destroy releases daemon state, not the databases. Only the suite owner
// should call this after every participating package has finished.
func (p *Pool) Destroy(ctx context.Context) error {
	spec, err := p.spec()
	if err != nil {
		return err
	}

	return p.post(ctx, "destroy", "", spec, nil)
}

// Close releases local idle HTTP connections without affecting other packages.
func (p *Pool) Close() {
	if p.config.ownsHTTPClient {
		p.config.HTTPClient.CloseIdleConnections()
	}
}

type lease struct {
	ID       int
	Port     int
	Database string
	Token    string
	Setup    bool
	pool     *Pool
	db       *sql.DB
	stop     context.CancelFunc
}

func (l *lease) call(ctx context.Context, action string, body []byte, out any) error {
	return l.pool.post(ctx, fmt.Sprintf("%d/%s", l.ID, action), l.Token, body, out)
}

func (l *lease) renew(ctx context.Context) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			// The daemon rejects expired tokens and cleanup reports a lost lease.
			_ = l.call(ctx, "renew", nil, nil) //nolint:errcheck // Retry on the next tick.
		}
	}
}

// Acquire waits for a worker, starts tracking and registers automatic cleanup.
// Call after t.Parallel. Do not hold a worker while waiting for child tests.
func (p *Pool) Acquire(t TestingT) (*Worker, error) {
	ctx := context.Background()
	if test, ok := t.(interface{ Context() context.Context }); ok {
		ctx = test.Context()
	}

	return p.AcquireContext(ctx, t)
}

// AcquireContext bounds the wait and setup. Returning an unused worker can
// outlive the deadline because the daemon requires a completed cleanup cycle.
func (p *Pool) AcquireContext(ctx context.Context, t TestingT) (*Worker, error) {
	t.Helper()

	l, err := p.acquireLease(ctx)
	if err != nil {
		return nil, err
	}

	renewCtx, stop := context.WithCancel(context.Background())
	l.stop = stop
	go l.renew(renewCtx)

	started := false
	defer func() {
		if !started {
			l.discard(ctx, t)
		}
	}()

	if err := l.openDatabase(ctx); err != nil {
		return nil, err
	}
	startCtx, cancel := workerStartContext(ctx)
	defer cancel()
	if err := l.start(startCtx, t.Name()); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	started = true

	if err := ctx.Err(); err != nil {
		l.cleanup(startCtx, t, nil)
		return nil, err
	}

	t.Cleanup(func() { l.cleanup(context.Background(), t, p.config.Restore) })

	return &Worker{ID: l.ID, Database: l.Database, DB: l.db}, nil
}

func (p *Pool) acquireLease(ctx context.Context) (*lease, error) {
	spec, err := p.spec()
	if err != nil {
		return nil, err
	}

	l := &lease{pool: p}
	for {
		err := p.post(ctx, "acquire", "", spec, l)
		if err == nil {
			break
		}
		if !errors.Is(err, errBusy) {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}

	if l.ID < 0 || l.ID >= p.Size() || l.Database != fmt.Sprintf("%s_%d", p.config.Database, l.ID) || l.Token == "" || l.Port < 1 || l.Port > 65535 {
		return nil, errors.New("invalid worker assignment from rewindlyd")
	}

	return l, nil
}

func (l *lease) openDatabase(ctx context.Context) error {
	config := l.pool.config
	if l.Setup && config.Prepare != nil {
		if err := config.Prepare(ctx, l.Database); err != nil {
			return fmt.Errorf("prepare worker: %w", err)
		}
	}

	db, err := config.Open(fmt.Sprintf("127.0.0.1:%d", l.Port), l.Database)
	if err != nil {
		return err
	}
	if db == nil {
		return errors.New("open hook returned a nil database")
	}

	l.db = db

	if !l.Setup {
		return nil
	}

	if err = db.PingContext(ctx); err != nil {
		return err
	}

	if config.Setup != nil {
		if err = config.Setup(ctx, db); err != nil {
			return fmt.Errorf("setup worker: %w", err)
		}
	}

	return l.call(ctx, "setup", nil, nil)
}

// Give a healthy worker a short chance to complete an empty test after
// cancellation. Ping, start, end and release share this grace period.
func workerStartContext(ctx context.Context) (context.Context, context.CancelFunc) {
	const grace = 2 * time.Second
	deadline := time.Now().Add(defaultHTTPTimeout)
	if d, ok := ctx.Deadline(); ok && d.Add(grace).Before(deadline) {
		deadline = d.Add(grace)
	}

	start, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	stop := context.AfterFunc(ctx, func() {
		if ctx.Err() == context.Canceled {
			time.AfterFunc(grace, cancel)
		}
	})
	return start, func() {
		stop()
		cancel()
	}
}

// Core requires a live connection and a completed start/end cycle before
// release. Canceling start in flight would leave the lease phase unknown.
func (l *lease) start(ctx context.Context, name string) error {
	body, err := json.Marshal(map[string]string{"name": sanitizeTestName(name)})
	if err != nil {
		return fmt.Errorf("encode worker start: %w", err)
	}

	if !l.Setup {
		if err := l.db.PingContext(ctx); err != nil {
			return err
		}
	}

	return l.call(ctx, "start", body, nil)
}

func (l *lease) discard(ctx context.Context, t TestingT) {
	l.stop()

	if l.db != nil {
		if err := l.db.Close(); err != nil {
			t.Errorf("close discarded worker database: %v", err)
		}
	}

	// Never send a discard with a canceled or nearly expired request context.
	discardCtx := context.Background()
	if ctx.Done() != nil {
		var cancel context.CancelFunc
		discardCtx, cancel = context.WithTimeout(discardCtx, time.Second)
		defer cancel()
	}
	if err := l.call(discardCtx, "discard", nil, nil); err != nil {
		t.Errorf("discard worker: %v", err)
	}
}

func (l *lease) cleanup(ctx context.Context, t TestingT, restore func(*sql.DB, *EndTestResult) error) {
	complete := false
	defer func() {
		if !complete {
			l.discard(ctx, t)
		}
	}()

	var result EndTestResult
	if err := l.call(ctx, "end", nil, &result); err != nil {
		t.Errorf("cleanup worker: %v", err)
		return
	}

	if restore != nil {
		if err := restore(l.db, &result); err != nil {
			t.Errorf("restore worker: %v", err)
			return
		}
	}

	if err := l.db.Close(); err != nil {
		t.Errorf("close worker: %v", err)
		return
	}

	l.stop()

	if err := l.call(ctx, "release", nil, nil); err != nil {
		t.Errorf("release worker: %v", err)
		return
	}

	complete = true
}

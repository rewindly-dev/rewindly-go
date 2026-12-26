package rewindly

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Only connection establishment and close are needed to exercise the lease protocol.
type poolConnector struct {
	driver.Connector
	closeErr error
}

func (c poolConnector) Connect(context.Context) (driver.Conn, error) {
	return poolConn{closeErr: c.closeErr}, nil
}

type poolConn struct {
	driver.Conn
	closeErr error
}

func (c poolConn) Close() error { return c.closeErr }

const readyAssignment = `{"id":0,"port":12345,"database":"db_0","token":"key","setup":false}`

func lifecyclePool(t *testing.T, transport roundTripFunc, connector poolConnector) *Pool {
	t.Helper()

	cfg := poolTestConfig()
	cfg.Size = 1
	cfg.Open = func(string, string) (*sql.DB, error) { return sql.OpenDB(connector), nil }
	cfg.HTTPClient = &http.Client{Transport: transport}
	p, err := NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func poolResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestPoolCleanupFailure(t *testing.T) {
	for _, tc := range []struct {
		failure string
		actions []string
	}{
		{"close", []string{"acquire", "start", "end", "restore", "discard"}},
		{"end", []string{"acquire", "start", "end", "discard"}},
		{"release", []string{"acquire", "start", "end", "restore", "release", "discard"}},
		{"restore", []string{"acquire", "start", "end", "restore", "discard"}},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			checkCleanupFailure(t, tc.failure, tc.actions)
		})
	}
}

func checkCleanupFailure(t *testing.T, failure string, want []string) {
	t.Helper()

	var actions []string
	connector := poolConnector{}
	if failure == "close" {
		connector.closeErr = errors.New("close failed")
	}
	p := lifecyclePool(t, func(r *http.Request) (*http.Response, error) {
		action := path.Base(r.URL.Path)
		actions = append(actions, action)
		if action == "acquire" {
			return poolResponse(http.StatusOK, readyAssignment), nil
		}
		if r.Header.Get("Rewindly-Lease") != "key" {
			t.Errorf("%s missing lease token", action)
		}
		if action == failure {
			return poolResponse(http.StatusInternalServerError, "{}"), nil
		}
		return poolResponse(http.StatusOK, "{}"), nil
	}, connector)
	p.config.Restore = func(*sql.DB, *EndTestResult) error {
		actions = append(actions, "restore")
		if failure == "restore" {
			return errors.New("restore failed")
		}
		return nil
	}

	test := &fakeTestingT{name: t.Name()}
	worker, err := p.Acquire(test)
	if err != nil {
		t.Fatal(err)
	}
	test.cleanups[0]()
	if !slices.Equal(actions, want) || len(test.errors) != 1 {
		t.Fatalf("actions=%v, want %v, errors=%v", actions, want, test.errors)
	}
	if worker.DB.Ping() == nil {
		t.Error("discarded database still open")
	}
}

func TestPoolLeaseRenewal(t *testing.T) {
	synctest.Test(t, checkLeaseRenewal)
}

func checkLeaseRenewal(t *testing.T) {
	var renewals atomic.Int32
	p := lifecyclePool(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/pools/shared/acquire":
			return poolResponse(http.StatusOK, readyAssignment), nil
		case "/pools/shared/0/renew":
			if r.Header.Get("Rewindly-Lease") != "key" {
				t.Error("renewal missing lease token")
			}
			renewals.Add(1)
		}
		return poolResponse(http.StatusOK, "{}"), nil
	}, poolConnector{})

	test := &fakeTestingT{name: t.Name()}
	if _, err := p.Acquire(test); err != nil {
		t.Fatal(err)
	}
	for i := int32(1); i <= 5; i++ {
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if renewals.Load() != i {
			t.Errorf("renewals=%d, want %d", renewals.Load(), i)
		}
	}

	test.cleanups[0]()
	time.Sleep(30 * time.Second)
	synctest.Wait()
	if renewals.Load() != 5 || len(test.errors) != 0 {
		t.Fatalf("renewals after release=%d, errors=%v", renewals.Load(), test.errors)
	}
}

func TestPoolExplicitCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var discarded bool
		p := lifecyclePool(t, func(r *http.Request) (*http.Response, error) {
			switch path.Base(r.URL.Path) {
			case "acquire":
				return poolResponse(http.StatusOK, readyAssignment), nil
			case "start":
				cancel()
				<-r.Context().Done()
				return nil, r.Context().Err()
			case "discard":
				discarded = true
				return poolResponse(http.StatusNoContent, ""), nil
			default:
				return nil, errors.New("unexpected request")
			}
		}, poolConnector{})

		start := time.Now()
		_, err := p.AcquireContext(ctx, t)
		if !errors.Is(err, context.Canceled) || !discarded || time.Since(start) != 2*time.Second {
			t.Fatalf("elapsed=%s, discarded=%v, err=%v", time.Since(start), discarded, err)
		}
	})
}

func TestPoolDiscardDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		p := lifecyclePool(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/pools/shared/0/discard" {
				t.Fatalf("unexpected request: %s", r.URL.Path)
			}
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(5 * time.Second):
				return nil, errors.New("missing timeout")
			}
		}, poolConnector{})

		test := &fakeTestingT{}
		l := lease{pool: p, Token: "key", stop: cancel}
		start := time.Now()
		l.discard(ctx, test)
		if time.Since(start) != time.Second || len(test.errors) != 1 {
			t.Fatalf("elapsed=%s, errors=%v", time.Since(start), test.errors)
		}
	})
}

func TestPoolInvalidAssignment(t *testing.T) {
	for _, assignment := range []lease{
		{ID: -1, Port: 12345, Database: "db_-1", Token: "key"},
		{ID: 1, Port: 12345, Database: "db_1", Token: "key"},
		{Port: 0, Database: "db_0", Token: "key"},
		{Port: 65536, Database: "db_0", Token: "key"},
		{Port: 12345, Database: "db_1", Token: "key"},
		{Port: 12345, Database: "db_0"},
	} {
		body, err := json.Marshal(assignment)
		if err != nil {
			t.Fatal(err)
		}
		p := lifecyclePool(t, func(*http.Request) (*http.Response, error) {
			return poolResponse(http.StatusOK, string(body)), nil
		}, poolConnector{})
		if _, err := p.acquireLease(t.Context()); err == nil || !strings.Contains(err.Error(), "invalid worker assignment") {
			t.Errorf("assignment %s: %v", body, err)
		}
	}
}

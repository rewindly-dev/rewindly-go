package rewindly

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"
)

func poolTestConfig() PoolConfig {
	return PoolConfig{Name: "shared", Config: Config{DBType: MySQL, Database: "db"}, Open: func(string, string) (*sql.DB, error) { return nil, errors.New("unexpected open") }}
}

func TestPoolLimit(t *testing.T) {
	t.Setenv("REWINDLY_WORKERS", "bad")
	cfg := poolTestConfig()
	if _, err := NewPool(cfg); err == nil {
		t.Fatal("accepted invalid count")
	}

	cfg.Size = 3
	p, err := NewPool(cfg)
	if err != nil || p.Size() != 3 {
		t.Fatalf("explicit size: %v", err)
	}

	cfg.Size = 0
	t.Setenv("REWINDLY_WORKERS", "2")
	p, err = NewPool(cfg)
	if err != nil || p.Size() != 2 {
		t.Fatalf("environment size: %v", err)
	}

	if err := os.Unsetenv("REWINDLY_WORKERS"); err != nil {
		t.Fatal(err)
	}
	p, err = NewPool(cfg)
	if err != nil || strconv.Itoa(p.Size()) != flag.Lookup("test.parallel").Value.String() {
		t.Fatalf("automatic size: %v", err)
	}
}

func TestPoolWaitCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusConflict) }))
	defer srv.Close()

	c := poolTestConfig()
	c.Size = 1
	c.ControlPlane = srv.URL

	p, err := NewPool(c)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if _, err = p.AcquireContext(ctx, t); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestPoolPrepareFailureDiscards(t *testing.T) {
	discarded := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pools/shared/acquire":
			writeTestResponse(t, w, `{"id":0,"port":12345,"database":"db_0","token":"key","setup":true}`)
		case "/pools/shared/0/discard":
			if r.Header.Get("Rewindly-Lease") != "key" {
				t.Error("missing lease")
			}

			discarded <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := poolTestConfig()
	c.Size = 1
	c.ControlPlane = srv.URL

	failed := errors.New("prepare failed")
	c.Prepare = func(ctx context.Context, name string) error { return failed }

	p, err := NewPool(c)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if _, err = p.Acquire(t); !errors.Is(err, failed) || len(discarded) != 1 {
		t.Fatalf("prepare error: %v, discard count: %d", err, len(discarded))
	}
}

func TestPoolUnresponsiveMySQL(t *testing.T) {
	// TCP connects, but the server never sends the MySQL handshake.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	port := listener.Addr().(*net.TCPAddr).Port
	discarded := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pools/shared/acquire":
			writeTestResponse(t, w, fmt.Sprintf(`{"id":0,"port":%d,"database":"db_0","token":"key","setup":false}`, port))
		case "/pools/shared/0/discard":
			discarded <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	cfg := poolTestConfig()
	cfg.ControlPlane = srv.URL
	cfg.Size = 1
	cfg.Open = func(addr, database string) (*sql.DB, error) {
		return sql.Open("mysql", "test@tcp("+addr+")/"+database+"?readTimeout=5s")
	}
	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err = pool.AcquireContext(ctx, t)
	if elapsed := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || elapsed > 4*time.Second || len(discarded) != 1 {
		t.Fatalf("acquire after %s: %v, discards=%d", elapsed, err, len(discarded))
	}
}

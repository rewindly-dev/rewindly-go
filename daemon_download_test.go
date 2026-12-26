package rewindly

import (
	"bytes"
	"crypto/sha512"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestReleaseFor(t *testing.T) {
	for target, asset := range map[string]string{
		"darwin/arm64": "rewindlyd-darwin-aarch64",
		"linux/amd64":  "rewindlyd-linux-x86_64",
		"linux/arm64":  "rewindlyd-linux-aarch64",
	} {
		goos, arch, _ := strings.Cut(target, "/")
		r, err := releaseFor(goos, arch)
		if err != nil || r.asset != asset {
			t.Errorf("%s: asset=%q, err=%v", target, r.asset, err)
		}
	}
	if _, err := releaseFor("darwin", "amd64"); err == nil {
		t.Fatal("accepted unsupported architecture")
	}
}

func TestLocalDaemonPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("REWINDLYD_PATH", DefaultBinary)

	// Even a bare command name is authoritative when explicitly supplied.
	check := func(binary, want string) {
		t.Helper()
		d := NewDaemon(DaemonConfig{BinaryPath: binary})
		if got, err := d.resolveBinary(); err != nil || got != want {
			t.Fatalf("resolved %q, want %q: %v", got, want, err)
		}
	}
	check("explicit", "explicit")
	check("", DefaultBinary)
	t.Setenv("REWINDLYD_PATH", "")
	path := filepath.Join(dir, DefaultBinary)
	if err := os.WriteFile(path, []byte("local"), 0o700); err != nil {
		t.Fatal(err)
	}
	check("", path)
}

func testRelease() daemonRelease {
	return daemonRelease{
		asset:   "rewindlyd-linux-x86_64",
		digest:  fmt.Sprintf("%x", sha512.Sum512([]byte("verified"))),
		version: "1.2.3",
	}
}

func TestDaemonCacheConcurrentFirstUse(t *testing.T) {
	r := testRelease()
	dir := t.TempDir()
	want := filepath.Join(dir, "rewindly", r.version, r.asset)
	const url = "https://github.com/rewindly-dev/rewindly-core/releases/download/v1.2.3/rewindlyd-linux-x86_64"
	var stderr bytes.Buffer
	var downloads atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		downloads.Add(1)
		if req.URL.String() != url || !strings.Contains(stderr.String(), url) || !strings.Contains(stderr.String(), want) {
			t.Errorf("request %s, prior log %q", req.URL, stderr.String())
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("verified"))}, nil
	})}

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if path, err := r.cachedBinary(dir, client, &stderr); err != nil || path != want {
				t.Errorf("path=%q, err=%v", path, err)
			}
		})
	}
	wg.Wait()
	if downloads.Load() != 1 || strings.Count(stderr.String(), "downloading rewindlyd v1.2.3") != 1 {
		t.Fatalf("downloads=%d, stderr=%q", downloads.Load(), stderr.String())
	}
	if !r.validCache(want) {
		t.Fatal("missing verified executable")
	}

	if err := os.WriteFile(want, []byte("tampered"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.cachedBinary(dir, client, &stderr); err != nil || downloads.Load() != 2 || !r.validCache(want) {
		t.Fatalf("cache repair: %v, downloads=%d", err, downloads.Load())
	}
}

func TestDaemonDownloadFailure(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{
		{http.StatusOK, "SHA-512"},
		{http.StatusNotFound, "404"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			r := testRelease()
			dir := t.TempDir()
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status, Status: fmt.Sprint(tc.status),
					Body: io.NopCloser(strings.NewReader("bad binary")),
				}, nil
			})}
			path, err := r.cachedBinary(dir, client, io.Discard)
			if path != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("path=%q, err=%v", path, err)
			}
			files, err := os.ReadDir(filepath.Join(dir, "rewindly", r.version))
			if err != nil || len(files) != 0 {
				t.Fatalf("unexpected files: %v, err=%v", files, err)
			}
		})
	}
}

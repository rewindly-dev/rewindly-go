package rewindly

import (
	"crypto/sha512"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

//go:embed rewindly-core.json
var coreManifest []byte

type daemonRelease struct {
	asset   string
	digest  string
	version string
}

func (d *Daemon) resolveBinary() (string, error) {
	if d.config.BinaryPath != "" {
		return d.config.BinaryPath, nil
	}

	path, err := exec.LookPath(DefaultBinary)
	if !errors.Is(err, exec.ErrNotFound) {
		return path, err
	}

	release, err := releaseFor(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}

	client := &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || len(via) >= 10 {
				return errors.New("refusing insecure or excessive release redirects")
			}
			return nil
		},
	}
	return release.cachedBinary(cache, client, os.Stderr)
}

func releaseFor(goos, arch string) (daemonRelease, error) {
	var manifest struct {
		Version string            `json:"version"`
		SHA512  map[string]string `json:"sha512"`
	}
	if err := json.Unmarshal(coreManifest, &manifest); err != nil {
		return daemonRelease{}, fmt.Errorf("read rewindly-core.json: %w", err)
	}

	cpu := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[arch]
	asset := fmt.Sprintf("rewindlyd-%s-%s", goos, cpu)
	digest, ok := manifest.SHA512[asset]
	if !ok {
		return daemonRelease{}, fmt.Errorf("no rewindlyd release for %s/%s", goos, arch)
	}
	sum, err := hex.DecodeString(digest)
	if manifest.Version == "" || err != nil || len(sum) != sha512.Size {
		return daemonRelease{}, fmt.Errorf("invalid release pin for %s", asset)
	}

	return daemonRelease{asset: asset, digest: digest, version: manifest.Version}, nil
}

// Serialize first use in this process. Separate test binaries publish only
// complete, verified files via a same-directory rename.
var downloadMu sync.Mutex

func (r daemonRelease) cachedBinary(cache string, client *http.Client, stderr io.Writer) (string, error) {
	downloadMu.Lock()
	defer downloadMu.Unlock()

	dir := filepath.Join(cache, "rewindly", r.version)
	path := filepath.Join(dir, r.asset)
	if r.validCache(path) {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}

	url := "https://github.com/rewindly-dev/rewindly-core/releases/download/v" + r.version + "/" + r.asset
	log.New(stderr, "rewindly: ", 0).Printf("downloading rewindlyd v%s from %s to %s", r.version, url, path)
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck // The digest verifies the complete download.
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: %s", r.asset, resp.Status)
	}

	if err := r.install(path, resp.Body); err != nil {
		return "", err
	}
	return path, nil
}

const maxDaemonSize = 128 << 20

func (r daemonRelease) validCache(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o100 == 0 || info.Size() > maxDaemonSize {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close() //nolint:errcheck // Read-only file.

	return r.verify(io.Discard, file) == nil
}

func (r daemonRelease) verify(dst io.Writer, src io.Reader) error {
	hash := sha512.New()
	size, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, maxDaemonSize+1))
	if err != nil {
		return err
	}
	if size > maxDaemonSize || hex.EncodeToString(hash.Sum(nil)) != r.digest {
		return fmt.Errorf("SHA-512 verification failed for %s", r.asset)
	}
	return nil
}

func (r daemonRelease) install(path string, src io.Reader) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rewindlyd-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // The rename removes the temporary path.

	verifyErr := r.verify(tmp, src)
	if err := errors.Join(verifyErr, tmp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o700); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

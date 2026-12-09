package desktop

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	fixtureDir = "desktop-fixtures"
	// FixtureDir is the subdirectory under .harness/private holding read-only browser fixtures.
	FixtureDir = fixtureDir
	fixtureAddr = "127.0.0.1:8766"
	// FixtureAddr is the in-sandbox loopback address serving desktop fixtures.
	FixtureAddr = fixtureAddr
)

// The fixture listener runs inside Bubblewrap's network namespace. Its only
// files are the read-only fixture bind supplied by the operator at startup.
func serveFixtures() (*http.Server, error) {
	listener, err := net.Listen("tcp4", fixtureAddr)
	if err != nil {
		return nil, fmt.Errorf("listen for desktop fixtures: %w", err)
	}
	server := &http.Server{
		Handler: fixtureHandler(innerFixtures), ReadHeaderTimeout: 3 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 10 * time.Second,
	}
	go func() { _ = server.Serve(listener) }()
	return server, nil
}

// FixtureHandler serves only regular, non-symlinked, single-link files under root.
func FixtureHandler(root string) http.HandlerFunc {
	return fixtureHandler(root)
}

func fixtureHandler(root string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" || strings.HasSuffix(name, "/") {
			name += "index.html"
		}
		if !filepath.IsLocal(name) || filepath.Clean(name) != name {
			http.NotFound(w, r)
			return
		}
		dir, err := openDir(filepath.Join(root, filepath.Dir(name)), false)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer dir.Close()
		fd, err := syscall.Openat(int(dir.Fd()), filepath.Base(name), syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		file := os.NewFile(uintptr(fd), name)
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, name, info.ModTime(), file)
	}
}

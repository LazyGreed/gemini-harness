// Package release identifies the harness version and updates the installed
// executable from published release assets.
package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Version is the harness release version.
const Version = "0.2.12"

const (
	repository  = "LazyGreed/gemini-harness"
	releaseBase = "https://github.com/" + repository + "/releases/latest/download"

	maxManifestSize = 1 << 20
	maxBinarySize   = 256 << 20
	maxRedirects    = 5
)

// fetchFunc downloads one release asset, reading at most limit bytes.
type fetchFunc func(ctx context.Context, url string, limit int64) ([]byte, error)

// config carries the process-dependent inputs so tests can exercise the
// update decision without touching the network or the running executable.
type config struct {
	goos       string
	goarch     string
	executable string
	baseURL    string
	fetch      fetchFunc
}

// Update replaces the running executable with the latest published Linux
// build. Identical bytes are reported as already up to date. The executable is
// never restarted and no workspace state is read or changed.
func Update(ctx context.Context, out io.Writer) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate the running executable: %w", err)
	}
	return update(ctx, out, config{
		goos:       runtime.GOOS,
		goarch:     runtime.GOARCH,
		executable: executable,
		baseURL:    releaseBase,
		fetch:      fetchHTTPS,
	})
}

func update(ctx context.Context, out io.Writer, cfg config) error {
	if cfg.goos != "linux" || (cfg.goarch != "amd64" && cfg.goarch != "arm64") {
		return fmt.Errorf("self-update supports Linux amd64 and arm64 only (running %s/%s)", cfg.goos, cfg.goarch)
	}
	target, dir, mode, err := inspectExecutable(cfg.executable)
	if err != nil {
		return err
	}

	asset := "gemini-harness_linux_" + cfg.goarch
	manifest, err := cfg.fetch(ctx, cfg.baseURL+"/SHA256SUMS", maxManifestSize)
	if err != nil {
		return fmt.Errorf("download SHA256SUMS: %w", err)
	}
	expected, err := manifestDigest(manifest, asset)
	if err != nil {
		return err
	}
	binary, err := cfg.fetch(ctx, cfg.baseURL+"/"+asset, maxBinarySize)
	if err != nil {
		return fmt.Errorf("download %s: %w", asset, err)
	}
	downloaded := sha256.Sum256(binary)
	if hex.EncodeToString(downloaded[:]) != expected {
		return fmt.Errorf("downloaded %s does not match its SHA256SUMS digest", asset)
	}

	current, err := fileDigest(target)
	if err != nil {
		return err
	}
	if current == expected {
		fmt.Fprintf(out, "gemini-harness %s is already up to date at %s\n", Version, target)
		return nil
	}
	if err := install(target, dir, mode, binary); err != nil {
		return err
	}
	fmt.Fprintf(out, "Updated gemini-harness at %s\n", target)
	return nil
}

// inspectExecutable validates the running executable and every ancestor
// directory before anything is written. Symlinks are refused so an update
// cannot be redirected to another path, and no entry may be writable by group
// or other. The executable and its directory must belong to the current user;
// higher ancestors must belong to the current user or root.
func inspectExecutable(path string) (target, dir string, mode os.FileMode, err error) {
	target, err = filepath.Abs(path)
	if err != nil {
		return "", "", 0, fmt.Errorf("resolve executable path: %w", err)
	}
	info, err := os.Lstat(target)
	if err != nil {
		return "", "", 0, fmt.Errorf("inspect the running executable: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", "", 0, fmt.Errorf("refusing to update %s: it is a symlink", target)
	}
	if !info.Mode().IsRegular() {
		return "", "", 0, fmt.Errorf("refusing to update %s: it is not a regular file", target)
	}
	if err := checkOwnerMode(target, info, false); err != nil {
		return "", "", 0, err
	}
	dir = filepath.Dir(target)
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return "", "", 0, fmt.Errorf("inspect %s: %w", dir, err)
	}
	if !dirInfo.IsDir() {
		return "", "", 0, fmt.Errorf("refusing to update %s: %s is not a directory", target, dir)
	}
	if err := checkOwnerMode(dir, dirInfo, true); err != nil {
		return "", "", 0, err
	}
	for current := filepath.Dir(dir); ; current = filepath.Dir(current) {
		currentInfo, err := os.Lstat(current)
		if err != nil {
			return "", "", 0, fmt.Errorf("inspect %s: %w", current, err)
		}
		if !currentInfo.IsDir() {
			return "", "", 0, fmt.Errorf("refusing to update %s: %s is not a directory", target, current)
		}
		if err := checkAncestorMode(current, currentInfo); err != nil {
			return "", "", 0, err
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	return target, dir, info.Mode().Perm(), nil
}

func checkOwnerMode(path string, info os.FileInfo, directory bool) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("refusing to update %s: it must be owned by the current user", path)
	}
	if isUnsafeWriteMode(info.Mode().Perm(), stat) {
		kind := "file"
		if directory {
			kind = "directory"
		}
		return fmt.Errorf("refusing to update %s: %s must not be writable by group or other (use chmod go-w)", path, kind)
	}
	return nil
}

// checkAncestorMode validates directories above the executable's own
// directory. Root-owned system directories are expected, but no ancestor may be
// writable by a shared group or other, or owned by an unrelated user.
func checkAncestorMode(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (int(stat.Uid) != os.Geteuid() && stat.Uid != 0) {
		return fmt.Errorf("refusing to update %s: it must be owned by the current user or root", path)
	}
	if isUnsafeWriteMode(info.Mode().Perm(), stat) {
		return fmt.Errorf("refusing to update %s: directory must not be writable by group or other (use chmod go-w)", path)
	}
	return nil
}

// isUnsafeWriteMode rejects any world-writable entry and any group-writable
// entry unless the group is the current user's own single-user private group
// (standard UPG layout on Linux distros with umask 0002).
func isUnsafeWriteMode(perm os.FileMode, stat *syscall.Stat_t) bool {
	if perm&0o002 != 0 {
		return true
	}
	if perm&0o020 != 0 {
		return !isPrivateUserGroup(stat.Uid, stat.Gid)
	}
	return false
}

func isPrivateUserGroup(uid, gid uint32) bool {
	if int(uid) != os.Geteuid() || int(gid) != os.Getegid() {
		return false
	}
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil || u.Username == "" {
		return false
	}
	g, err := user.LookupGroupId(strconv.FormatUint(uint64(gid), 10))
	if err != nil || g.Name != u.Username {
		return false
	}
	data, err := os.ReadFile("/etc/group")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) >= 4 && fields[0] == g.Name {
			members := strings.TrimSpace(fields[3])
			return members == "" || members == u.Username
		}
	}
	return false
}

// manifestDigest selects the exact asset filename from SHA256SUMS. Missing,
// malformed, or conflicting entries fail instead of falling back.
func manifestDigest(manifest []byte, asset string) (string, error) {
	digest := ""
	for _, line := range strings.Split(string(manifest), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.TrimPrefix(fields[1], "*") != asset {
			continue
		}
		candidate := strings.ToLower(fields[0])
		if len(candidate) != sha256.Size*2 {
			return "", fmt.Errorf("SHA256SUMS has a malformed digest for %s", asset)
		}
		if _, err := hex.DecodeString(candidate); err != nil {
			return "", fmt.Errorf("SHA256SUMS has a malformed digest for %s", asset)
		}
		if digest != "" && digest != candidate {
			return "", fmt.Errorf("SHA256SUMS has conflicting digests for %s", asset)
		}
		digest = candidate
	}
	if digest == "" {
		return "", fmt.Errorf("SHA256SUMS has no entry for %s", asset)
	}
	return digest, nil
}

func fileDigest(path string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// install stages the verified bytes next to the target and renames them into
// place, so the existing executable stays intact until the final atomic step.
func install(target, dir string, mode os.FileMode, binary []byte) error {
	if mode&0o111 == 0 {
		mode |= 0o755
	}
	staged, err := os.CreateTemp(dir, "."+filepath.Base(target)+"-*")
	if err != nil {
		return fmt.Errorf("stage the update in %s: %w", dir, err)
	}
	name := staged.Name()
	discard := func() {
		staged.Close()
		os.Remove(name)
	}
	if _, err := staged.Write(binary); err != nil {
		discard()
		return fmt.Errorf("write the staged update: %w", err)
	}
	if err := staged.Sync(); err != nil {
		discard()
		return fmt.Errorf("flush the staged update: %w", err)
	}
	if err := staged.Chmod(mode); err != nil {
		discard()
		return fmt.Errorf("set the staged update mode: %w", err)
	}
	if err := staged.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("close the staged update: %w", err)
	}
	if err := os.Rename(name, target); err != nil {
		os.Remove(name)
		return fmt.Errorf("replace %s: %w", target, err)
	}
	if directory, err := os.Open(dir); err == nil {
		directory.Sync()
		directory.Close()
	}
	return nil
}

var httpClient = &http.Client{
	Timeout: 2 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("refusing a redirect away from HTTPS")
		}
		if len(via) >= maxRedirects {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// fetchHTTPS downloads release assets over HTTPS only, with bounded bodies.
func fetchHTTPS(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid release URL: %w", err)
	}
	if parsed.Scheme != "https" {
		return nil, fmt.Errorf("refusing to download %s: HTTPS is required", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", rawURL, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s: response exceeds %d bytes", rawURL, limit)
	}
	return body, nil
}

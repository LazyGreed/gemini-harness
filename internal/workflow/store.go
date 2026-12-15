package workflow

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

type stateStore struct {
	root             string
	files            *os.Root
	dir              string
	lock             *os.File
	legacy           []string
	state            State
	committed        []byte
	evidenceReserved int
	failure          error
	maxStateBytes    int
	maxStoredBytes   int
}

func newStateStore(root string, cfg managerConfig) (*stateStore, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("eval workspace symlinks: %w", err)
	}
	files, err := safefs.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	s := &stateStore{
		root:           abs,
		files:          files,
		dir:            StateDir,
		maxStateBytes:  cfg.maxStateBytes,
		maxStoredBytes: cfg.maxStoredBytes,
		state: State{
			Version:  stateVersion,
			Projects: map[string]*Project{},
			Tasks:    map[string]*Task{},
			Sessions: map[string]*Session{},
			Evidence: map[string]*Evidence{},
			Ledgers:  map[string]*RecoveryLedger{},
		},
	}
	if err := s.open(); err != nil {
		if s.lock != nil {
			_ = s.lock.Close()
		}
		_ = files.Close()
		return nil, err
	}
	return s, nil
}

func (s *stateStore) open() error {
	if err := s.makeDirs(s.dir); err != nil {
		return err
	}
	lockName := filepath.Join(s.dir, "lock")
	if err := s.noSymlinks(lockName); err != nil {
		return err
	}
	// O_NOFOLLOW also pins the lock inode against last-component replacement.
	file, err := s.files.OpenFile(lockName, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("open state lock: %w", err)
	}
	s.lock = file
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock workflow state: %w", err)
	}
	for _, name := range []string{".harness/state/harness.sqlite3", ".harness/state/ledgers"} {
		if _, err := s.files.Lstat(name); err == nil {
			s.legacy = append(s.legacy, name)
		}
	}
	body, err := s.readBound(filepath.Join(s.dir, "state.json"), s.maxStoredBytes)
	if errors.Is(err, os.ErrNotExist) {
		s.committed, err = json.Marshal(s.state)
		if err != nil {
			return fmt.Errorf("encode initial workflow state: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read workflow state: %w", err)
	}
	if err := json.Unmarshal(body, &s.state); err != nil {
		return fmt.Errorf("decode workflow state: %w", err)
	}
	if s.state.Version != stateVersion || s.state.Projects == nil || s.state.Tasks == nil || s.state.Sessions == nil || s.state.Evidence == nil || s.state.Ledgers == nil {
		return errors.New("unsupported or incomplete Go workflow state")
	}
	s.committed = body
	return nil
}

func (s *stateStore) close() error {
	var lockErr, rootErr error
	if s.lock != nil {
		lockErr = s.lock.Close()
	}
	if s.files != nil {
		rootErr = s.files.Close()
	}
	return errors.Join(s.failure, lockErr, rootErr)
}

func (s *stateStore) stats() StateStats {
	return StateStats{
		CommittedBytes: len(s.committed),
		ReservedBytes:  s.evidenceReserved,
		MaxStateBytes:  s.maxStateBytes,
		MaxStoredBytes: s.maxStoredBytes,
	}
}

func (s *stateStore) persist(onFailure func()) error {
	return s.commitState(false, onFailure)
}

func (s *stateStore) persistTerminal(onFailure func()) error {
	return s.commitState(true, onFailure)
}

func (s *stateStore) commitState(terminal bool, onFailure func()) error {
	if s.failure != nil {
		return s.failure
	}
	body, err := s.encodeState(s.state, terminal)
	if err != nil {
		return s.rejectState(err, onFailure)
	}
	return s.writeState(body, onFailure)
}

func (s *stateStore) encodeState(next State, terminal bool) ([]byte, error) {
	body, err := json.Marshal(next)
	if err != nil {
		return nil, fmt.Errorf("encode workflow state: %w", err)
	}
	size := len(body) + s.evidenceReserved
	if size > s.maxStoredBytes || (!terminal && size > s.maxStateBytes && len(body) >= len(s.committed)) {
		return nil, ErrStateCapacity
	}
	return body, nil
}

func (s *stateStore) writeState(body []byte, onFailure func()) error {
	if err := s.atomicWrite(filepath.Join(s.dir, "state.json"), body, s.maxStoredBytes); err != nil {
		s.failure = fmt.Errorf("persist workflow state: %w", err)
		if onFailure != nil {
			onFailure()
		}
		return s.failure
	}
	s.committed = body
	return nil
}

func (s *stateStore) rejectState(reason error, onFailure func()) error {
	// Decode into a fresh state so a rejected map insertion cannot survive.
	var previous State
	if err := json.Unmarshal(s.committed, &previous); err != nil {
		s.failure = fmt.Errorf("restore committed workflow state: %w", err)
		if onFailure != nil {
			onFailure()
		}
		return s.failure
	}
	s.state = previous
	return reason
}

func uid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *stateStore) atomicWrite(name string, body []byte, limit int) error {
	if len(body) > limit {
		return fmt.Errorf("%s exceeds %d bytes", name, limit)
	}
	if err := s.noSymlinks(name); err != nil {
		return err
	}
	return safefs.WriteFileAtomic(filepath.Join(s.root, name), body, 0o600)
}

func (s *stateStore) readBound(name string, limit int) ([]byte, error) {
	if err := s.noSymlinks(name); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, fmt.Errorf("file exceeds %d bytes: %s", limit, name)
	}
	if filepath.IsAbs(name) {
		return readAbsFileNoFollow(name, int64(limit))
	}
	return readFileNoFollowInRoot(s.files, name, int64(limit))
}

func hasPrivateHarnessPath(p string) bool {
	slash := filepath.ToSlash(filepath.Clean(p))
	return slash == ".harness/private" ||
		strings.HasPrefix(slash, ".harness/private/") ||
		strings.Contains(slash, "/.harness/private/") ||
		strings.HasSuffix(slash, "/.harness/private")
}

const maxSymlinkHops = 40

func joinRaw(base, rel string) string {
	if base == "" {
		return rel
	}
	if rel == "" {
		return base
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(base, sep) {
		return base + rel
	}
	return base + sep + rel
}

func splitRawComponents(p string) []string {
	sep := string(filepath.Separator)
	raw := strings.Split(p, sep)
	parts := make([]string, 0, len(raw))
	for _, part := range raw {
		if part == "" || part == "." {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

func evalDeepestAncestor(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	sep := string(filepath.Separator)
	var cur string
	var queue []string
	if filepath.IsAbs(p) {
		vol := filepath.VolumeName(p)
		cur = vol + sep
		queue = splitRawComponents(strings.TrimPrefix(p[len(vol):], sep))
	} else {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		if resolvedWD, err := filepath.EvalSymlinks(wd); err == nil {
			wd = resolvedWD
		}
		cur = filepath.Clean(wd)
		queue = splitRawComponents(p)
	}

	hops := 0
	for len(queue) > 0 {
		part := queue[0]
		queue = queue[1:]

		if part == ".." {
			cur = filepath.Dir(cur)
			continue
		}

		next := joinRaw(cur, part)
		fi, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				cur = next
				continue
			}
			return "", err
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", errors.New("too many levels of symbolic links")
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(target) {
				vol := filepath.VolumeName(target)
				cur = vol + sep
				targetParts := splitRawComponents(strings.TrimPrefix(target[len(vol):], sep))
				queue = append(targetParts, queue...)
			} else {
				targetParts := splitRawComponents(target)
				queue = append(targetParts, queue...)
			}
			continue
		}

		cur = next
	}

	return filepath.Clean(cur), nil
}

func noSymlinksAbs(cleaned string) error {
	if cleaned == string(filepath.Separator) {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(cleaned, string(filepath.Separator)), string(filepath.Separator))
	prefix := string(filepath.Separator)
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		prefix = filepath.Join(prefix, part)
		fi, err := os.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is disallowed: %s", prefix)
		}
	}
	return nil
}

func openAbsDirNoFollow(absPath string) (*os.File, error) {
	cleaned := filepath.Clean(absPath)
	if !filepath.IsAbs(cleaned) {
		return nil, fmt.Errorf("expected absolute path: %q", absPath)
	}
	rootFile, err := os.OpenFile(string(filepath.Separator), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer rootFile.Close()
	rel := strings.TrimPrefix(cleaned, string(filepath.Separator))
	if rel == "" {
		rel = "."
	}
	f, err := safefs.OpenDirUnder(rootFile, rel, false, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOTDIR) {
			return nil, fmt.Errorf("not a directory: %q", absPath)
		}
		return nil, err
	}
	return f, nil
}

func readBoundedRegularFile(f *os.File, name string, maxBytes int64) ([]byte, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file", safefs.ErrInvalidPath, name)
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("file exceeds %d bytes: %s", maxBytes, name)
	}
	if maxBytes == 0 {
		data, err := io.ReadAll(io.LimitReader(f, 1))
		if err != nil {
			return nil, err
		}
		if len(data) > 0 {
			return nil, fmt.Errorf("file exceeds %d bytes: %s", maxBytes, name)
		}
		return data, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes: %s", maxBytes, name)
	}
	return data, nil
}

func readFileNoFollowInRoot(root *os.Root, rel string, maxBytes int64) ([]byte, error) {
	cleaned := filepath.Clean(rel)
	if cleaned == "" || cleaned == "." || !filepath.IsLocal(cleaned) {
		return nil, fmt.Errorf("invalid relative path: %q", rel)
	}
	rootDir, err := root.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer rootDir.Close()

	parentDir := rootDir
	if dirRel := filepath.Dir(cleaned); dirRel != "." {
		subDir, err := safefs.OpenDirUnder(rootDir, dirRel, false, 0)
		if err != nil {
			return nil, err
		}
		defer subDir.Close()
		parentDir = subDir
	}

	f, err := safefs.OpenAtNoFollow(parentDir, filepath.Base(cleaned), syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBoundedRegularFile(f, rel, maxBytes)
}

func readAbsFileNoFollow(absPath string, maxBytes int64) ([]byte, error) {
	cleaned := filepath.Clean(absPath)
	parentDir, err := openAbsDirNoFollow(filepath.Dir(cleaned))
	if err != nil {
		return nil, err
	}
	defer parentDir.Close()

	f, err := safefs.OpenAtNoFollow(parentDir, filepath.Base(cleaned), syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBoundedRegularFile(f, absPath, maxBytes)
}

func (s *stateStore) relative(raw string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return "", errors.New("invalid workspace path")
	}
	cleanInput := filepath.Clean(raw)
	// Always protect .harness/private regardless of host mode.
	if hasPrivateHarnessPath(cleanInput) {
		return "", fmt.Errorf("access denied to private harness path: %q", raw)
	}
	if filepath.IsAbs(raw) {
		resolved, err := evalDeepestAncestor(raw)
		if err != nil {
			return "", fmt.Errorf("resolve workspace path %q: %w", raw, err)
		}
		if hasPrivateHarnessPath(resolved) {
			return "", fmt.Errorf("access denied to private harness path: %q", raw)
		}
		if rel, err := filepath.Rel(s.root, cleanInput); err == nil && filepath.IsLocal(rel) {
			return filepath.Clean(rel), nil
		}
		// Pure host execution (RFC-0001): allow host-wide absolute paths outside workspace_root.
		return cleanInput, nil
	}
	if !filepath.IsLocal(cleanInput) {
		return "", fmt.Errorf("path outside workspace: %q", raw)
	}
	resolved, err := evalDeepestAncestor(joinRaw(s.root, raw))
	if err != nil {
		return "", fmt.Errorf("resolve workspace path %q: %w", raw, err)
	}
	if hasPrivateHarnessPath(resolved) {
		return "", fmt.Errorf("access denied to private harness path: %q", raw)
	}
	return cleanInput, nil
}

func (s *stateStore) noSymlinks(name string) error {
	if filepath.IsAbs(name) {
		cleaned := filepath.Clean(name)
		if hasPrivateHarnessPath(cleaned) {
			return fmt.Errorf("access denied to private harness path: %q", name)
		}
		resolved, err := evalDeepestAncestor(name)
		if err != nil {
			return fmt.Errorf("resolve workspace path %q: %w", name, err)
		}
		if hasPrivateHarnessPath(resolved) {
			return fmt.Errorf("access denied to private harness path: %q", name)
		}
		return noSymlinksAbs(cleaned)
	}
	if !filepath.IsLocal(name) {
		return fmt.Errorf("invalid relative path: %q", name)
	}
	if name == "." {
		return nil
	}
	var prefix string
	for _, part := range strings.Split(name, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		fi, err := s.files.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is disallowed: %s", prefix)
		}
	}
	return nil
}

func (s *stateStore) makeDirs(name string) error {
	if err := s.noSymlinks(name); err != nil {
		return err
	}
	return s.files.MkdirAll(name, 0o700)
}

func (s *stateStore) userDir(raw string, allowWorktree bool) (string, error) {
	rel, err := s.relative(raw)
	if err != nil {
		return "", err
	}
	var extra []string
	if !allowWorktree {
		extra = []string{".wt"}
	}
	if _, restricted := safefs.HasProtectedSegment(rel, extra...); restricted {
		return "", fmt.Errorf("restricted workspace path: %q", raw)
	}
	fullPath := raw
	if !filepath.IsAbs(raw) {
		fullPath = joinRaw(s.root, raw)
	}
	resolved, err := evalDeepestAncestor(fullPath)
	if err != nil {
		return "", fmt.Errorf("resolve workspace path %q: %w", raw, err)
	}
	if hasPrivateHarnessPath(resolved) {
		return "", fmt.Errorf("access denied to private harness path: %q", raw)
	}
	if !filepath.IsAbs(rel) {
		relResolved, relErr := filepath.Rel(s.root, resolved)
		if relErr != nil || (relResolved != "." && !filepath.IsLocal(relResolved)) {
			return "", fmt.Errorf("path outside workspace: %q", raw)
		}
		if _, restricted := safefs.HasProtectedSegment(relResolved, extra...); restricted {
			return "", fmt.Errorf("restricted workspace path: %q", raw)
		}
	} else {
		if _, restricted := safefs.HasProtectedSegment(resolved, extra...); restricted {
			return "", fmt.Errorf("restricted workspace path: %q", raw)
		}
	}
	if err := s.noSymlinks(rel); err != nil {
		return "", err
	}
	var f *os.File
	if filepath.IsAbs(rel) {
		f, err = openAbsDirNoFollow(rel)
	} else {
		f, err = s.files.OpenFile(rel, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if errors.Is(err, syscall.ENOTDIR) {
			return "", fmt.Errorf("not a directory: %q", raw)
		}
	}
	if err != nil {
		return "", err
	}
	fi, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil {
		return "", statErr
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("not a directory: %q", raw)
	}
	return rel, nil
}

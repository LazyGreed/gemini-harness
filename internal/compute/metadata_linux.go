package compute

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type metadataMask struct {
	path string
	dir  bool
}

type inode struct {
	device uint64
	number uint64
}

type hardLinks struct {
	visible uint64
	total   uint64
}

const (
	metadataInventory           = ".harness/compute-metadata.json"
	defaultStagedCheckoutPrefix = ".harness/state/workflow-go-v1/clone-"
)

func (e *Engine) loadStartupMetadata() error {
	// Only a full engine owns control-plane storage. A scoped engine performs
	// the same discovery inside its one checkout, without persisting files.
	if !e.scoped {
		file, info, err := e.openPath(metadataInventory)
		if err == nil {
			defer file.Close()
			if !info.Mode().IsRegular() {
				return errors.New("compute metadata inventory must be a regular file")
			}
			data, err := readBounded(file, maxFileSize)
			if err != nil {
				return err
			}
			var paths []string
			if err := json.Unmarshal(data, &paths); err != nil || paths == nil {
				return errors.New("invalid compute metadata inventory")
			}
			e.startupMetadata = make(map[string]bool, len(paths))
			for _, path := range paths {
				if !filepath.IsLocal(path) || filepath.Clean(path) != path || !protected(path) {
					return errors.New("invalid path in compute metadata inventory")
				}
				e.startupMetadata[path] = true
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	masks, err := e.metadataMasks(ctx)
	if err != nil {
		return err
	}
	paths := make([]string, 0, len(masks))
	e.startupMetadata = make(map[string]bool, len(masks))
	for _, mask := range masks {
		e.startupMetadata[mask.path] = true
		paths = append(paths, mask.path)
	}
	if e.scoped {
		return nil
	}
	return e.writeMetadataInventory(paths, nil)
}

// EnrollProjectMetadata reserves the Git metadata path of a validated top-level
// checkout and checks a staged checkout against the full workspace scan limits.
// The caller must exclude full-workspace sandboxes until publication.
func (e *Engine) EnrollProjectMetadata(ctx context.Context, slug, stagedCheckout string) error {
	if e.scoped || !filepath.IsLocal(slug) || filepath.Base(slug) != slug || slug == "." || protected(strings.ToLower(slug)) || strings.ContainsRune(slug, 0) {
		return errors.New("project metadata requires a top-level checkout in the full workspace")
	}
	path := filepath.Join(slug, ".git")
	e.metadataMu.Lock()
	defer e.metadataMu.Unlock()
	if stagedCheckout != "" {
		prefix := strings.TrimSpace(e.cfg.StagedCheckoutPrefix)
		if prefix == "" {
			prefix = defaultStagedCheckoutPrefix
		}
		if !strings.HasPrefix(prefix, ".harness/state/") {
			return errors.New("project metadata requires a trusted staged checkout prefix under .harness/state/")
		}
		id, ok := strings.CutPrefix(stagedCheckout, prefix)
		id, hasCheckout := strings.CutSuffix(id, "/checkout")
		if !ok || !hasCheckout || len(id) != 32 || id != strings.ToLower(id) {
			return errors.New("project metadata requires a trusted staged checkout path")
		}
		if _, err := hex.DecodeString(id); err != nil {
			return errors.New("project metadata requires a trusted staged checkout path")
		}
		if _, err := e.scanMetadataMasks(ctx, stagedCheckout, slug); err != nil {
			return fmt.Errorf("cannot publish project within the sandbox inspection limits: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.startupMetadata[path] {
		return nil
	}
	file, info, err := e.openPath(metadataInventory)
	if err != nil {
		return err
	}
	defer file.Close()
	if !info.Mode().IsRegular() {
		return errors.New("compute metadata inventory must be a regular file")
	}
	paths := make([]string, 0, len(e.startupMetadata)+1)
	for known := range e.startupMetadata {
		paths = append(paths, known)
	}
	if err := e.writeMetadataInventory(append(paths, path), info); err != nil {
		return err
	}
	e.startupMetadata[path] = true
	return nil
}

func (e *Engine) writeMetadataInventory(paths []string, original os.FileInfo) error {
	slices.Sort(paths)
	data, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	if len(data)+1 > maxFileSize {
		return errors.New("compute metadata inventory capacity exceeded")
	}
	dir, err := e.openDir(".harness", false)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := e.atomicWrite(dir, ".harness", filepath.Base(metadataInventory), string(data)+"\n", 0600, original); err != nil {
		return err
	}
	return dir.Sync()
}

// MetadataMaskPaths returns the discovered metadata mask paths for the engine.
func (e *Engine) MetadataMaskPaths(ctx context.Context) ([]string, error) {
	masks, err := e.metadataMasks(ctx)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(masks))
	for i, m := range masks {
		paths[i] = m.path
	}
	return paths, nil
}

// Discover metadata using no-follow descriptors. The caller must quiesce
// running compute before introducing or moving trusted metadata on the host.
func (e *Engine) metadataMasks(ctx context.Context) ([]metadataMask, error) {
	e.metadataMu.RLock()
	defer e.metadataMu.RUnlock()
	return e.scanMetadataMasks(ctx, "", "")
}

// scanMetadataMasks runs with metadataMu held. A staged checkout contributes
// the same entries, depth and visible links as a published top-level project.
func (e *Engine) scanMetadataMasks(ctx context.Context, stagedCheckout, slug string) ([]metadataMask, error) {
	root, err := e.openDir(".", false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var masks []metadataMask
	visibleLinks := make(map[inode]hardLinks)
	visited := 0
	var pendingMask string
	if stagedCheckout != "" {
		visited = 1 // The new top-level directory is absent from the workspace root.
		pendingMask = filepath.Join(slug, ".git")
	}
	var walk func(*os.File, string, int) error
	walk = func(dir *os.File, path string, depth int) error {
		if depth > 128 {
			return errors.New("workspace nesting exceeds sandbox inspection limit")
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, err := dir.ReadDir(512)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			visited += len(entries)
			if visited > 1000000 {
				return errors.New("workspace exceeds sandbox inspection limit")
			}
			for _, child := range entries {
				name := child.Name()
				rel := filepath.Join(path, name)
				mode := child.Type()
				isMask := rel == pendingMask || e.metadataEntry(dir, path, name, mode)
				if !mode.IsDir() && !mode.IsRegular() {
					if isMask {
						return errors.New("unsupported protected metadata file type")
					}
					// Nested symlinks and special files are not Git metadata.
					// Never make them mount destinations. Any protected target
					// is masked at its physical path.
					continue
				}
				flags := oPath
				if mode.IsDir() {
					flags = syscall.O_RDONLY | syscall.O_DIRECTORY
				}
				next, err := openAt(dir, name, flags, 0)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				switch {
				case isMask:
					masks = append(masks, metadataMask{path: rel, dir: mode.IsDir()})
				case mode.IsDir():
					err = walk(next, rel, depth+1)
				default:
					var st syscall.Stat_t
					err = syscall.Fstat(int(next.Fd()), &st)
					if err == nil && st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Nlink > 1 {
						key := inode{uint64(st.Dev), st.Ino}
						links := visibleLinks[key]
						links.visible++
						links.total = max(links.total, uint64(st.Nlink))
						visibleLinks[key] = links
					}
				}
				next.Close()
				if err != nil {
					return err
				}
			}
		}
	}
	if err := walk(root, ".", 0); err != nil {
		return nil, err
	}
	if stagedCheckout != "" {
		checkout, err := e.openDir(stagedCheckout, false)
		if err != nil {
			return nil, err
		}
		defer checkout.Close()
		if err := walk(checkout, slug, 1); err != nil {
			return nil, err
		}
	}
	for _, links := range visibleLinks {
		if links.total != links.visible {
			return nil, errors.New("workspace contains a visible file linked to a hidden or external path")
		}
	}
	return masks, nil
}

// Names alone establish a mask only at the engine root and for repositories
// registered by the host. For other nested directories, look for the structure
// of Git metadata or a legacy control-plane directory without running Git.
func (e *Engine) metadataEntry(dir *os.File, parent, name string, mode os.FileMode) bool {
	_, registered := e.worktreeDirs[filepath.Join(parent, worktreeDir)]
	switch name {
	case worktreeDir:
		if registered {
			return true
		}
	case ".git", ".harness":
		if parent == "." || (name == ".git" && registered) {
			return true
		}
	default:
		return false
	}
	if e.startupMetadata != nil {
		return e.startupMetadata[filepath.Join(parent, name)]
	}
	if name == worktreeDir {
		return mode.IsDir() && gitDirectory(dir, ".git")
	}
	if name == ".git" {
		if mode.IsDir() {
			return gitDirectory(dir, name)
		}
		return mode.IsRegular() && e.gitPointer(parent)
	}
	if !mode.IsDir() {
		return false
	}
	control, err := openAt(dir, name, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false
	}
	defer control.Close()
	for _, subdir := range []string{"private", "state", "desktop", "jobs"} {
		if child, err := openAt(control, subdir, oPath|syscall.O_DIRECTORY, 0); err == nil {
			child.Close()
			return true
		}
	}
	return false
}

func gitDirectory(dir *os.File, name string) bool {
	metadata, err := openAt(dir, name, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false
	}
	defer metadata.Close()
	for _, name := range []string{"HEAD", "config"} {
		file, err := openAt(metadata, name, oPath, 0)
		if err != nil {
			return false
		}
		info, err := file.Stat()
		file.Close()
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	objects, err := openAt(metadata, "objects", oPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false
	}
	objects.Close()
	return true
}

func (e *Engine) gitPointer(parent string) bool {
	pointer := filepath.Join(parent, ".git")
	body, err := e.readMetadata(pointer)
	if err != nil {
		return false
	}
	target, ok := strings.CutPrefix(strings.TrimSuffix(body, "\n"), "gitdir: ")
	if !ok || target == "" || strings.ContainsAny(target, "\x00\r\n") {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(e.cfg.Root, parent, target)
	}
	rel, err := filepath.Rel(e.cfg.Root, filepath.Clean(target))
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if part != ".git" || len(parts) <= i+2 {
			continue
		}
		switch parts[i+1] {
		case "worktrees":
			back, err := e.readMetadata(filepath.Join(rel, "gitdir"))
			return err == nil && strings.TrimSuffix(back, "\n") == filepath.Join(e.cfg.Root, pointer)
		case "modules":
			dir, err := e.openDir(filepath.Dir(rel), false)
			if err != nil {
				return false
			}
			defer dir.Close()
			return gitDirectory(dir, filepath.Base(rel))
		}
	}
	return false
}

func (e *Engine) readMetadata(path string) (string, error) {
	dir, err := e.openDir(filepath.Dir(path), false)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	ref, err := openAt(dir, filepath.Base(path), oPath, 0)
	if err != nil {
		return "", err
	}
	defer ref.Close()
	if err := e.checkMount(ref); err != nil {
		return "", err
	}
	info, err := ref.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("metadata must be a regular file")
	}
	file, err := openCommandFile(ref)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := readBounded(file, 4096)
	return string(data), err
}

func (e *Engine) appendMetadataMounts(ctx context.Context, args []string, files []*os.File, bind string) ([]string, []*os.File, error) {
	masks, err := e.metadataMasks(ctx)
	if err != nil {
		return nil, files, err
	}
	_, _, _, allowGitCfg := e.Policy()
	allowGit := allowGitCfg && !e.scoped
	if !allowGit && !slices.ContainsFunc(masks, func(mask metadataMask) bool { return mask.path == ".git" }) {
		return nil, files, errors.New("root .git is unavailable for masking")
	}
	parents := make(map[string]bool)
	for path := range e.worktreeDirs {
		if !slices.ContainsFunc(masks, func(mask metadataMask) bool { return mask.path == path && mask.dir }) {
			return nil, files, errors.New("reserved .wt directory is unavailable for masking")
		}
	}
	for _, mask := range masks {
		if allowGit && filepath.Base(mask.path) == ".git" {
			continue
		}
		for parent := filepath.Dir(mask.path); parent != "."; parent = filepath.Dir(parent) {
			parents[parent] = true
		}
	}
	if len(parents) > 512 {
		return nil, files, errors.New("workspace contains too many metadata mount parents")
	}
	paths := make([]string, 0, len(parents))
	for path := range parents {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	// Mount each ancestor so even a writable sandbox cannot rename a
	// directory containing a protected mount out from under another sandbox.
	for _, path := range paths {
		dir, err := e.openDir(path, false)
		if err != nil {
			return nil, files, err
		}
		file, err := openCommandFile(dir)
		dir.Close()
		if err != nil {
			return nil, files, err
		}
		args = append(args, bind, strconv.Itoa(3+len(files)), filepath.Join(e.cfg.Root, path))
		files = append(files, file)
	}
	for _, mask := range masks {
		if !e.scoped && mask.path == ".harness" {
			continue // This mountpoint is always masked, even if the scan raced.
		}
		if allowGit && filepath.Base(mask.path) == ".git" {
			continue
		}
		path := filepath.Join(e.cfg.Root, mask.path)
		if mask.dir {
			args = append(args, "--tmpfs", path, "--remount-ro", path)
		} else {
			args = append(args, "--ro-bind", "/dev/null", path)
		}
	}
	return args, files, nil
}

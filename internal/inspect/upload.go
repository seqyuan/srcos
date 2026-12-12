package inspect

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/seqyuan/srcos/internal/resource"
	"github.com/seqyuan/srcos/internal/safefs"
)

// Upload is the write half of the resource protocol (upload security review,
// docs/plans/2026-12-12-upload-security-review.md).
//
// It is deliberately the *same* resolution as reading: the scope table and the
// jail decide where the bytes land, so "what I can see" and "where I can write"
// cannot drift into two different answers. What it adds is the part reading
// never needed — refusing to clobber, refusing symlinks, and a size ceiling.
//
// Not supported on purpose: archives (a second path grammar inside the file),
// directories, resumable chunks. Each would widen the attack surface without
// serving the actual use case (a reference table or a sample sheet).

// UploadResult is what the caller learns. Only the sandbox path is reported: a
// host path in a response is a disclosure with no use.
type UploadResult struct {
	SandboxPath string `json:"path"`
	Bytes       int64  `json:"bytes"`
	Created     bool   `json:"created"`
}

// SanitizeUploadName turns a browser-supplied filename into one safe component.
//
// The rules are the narrow ones: no separators, no dot-entries, no control
// characters, no leading dash (a name that starts with "-" becomes an option if
// anyone ever builds an argv from it), bounded length. Everything else is kept
// as-is — refusing non-ASCII names would break the actual users.
func SanitizeUploadName(name string) (string, error) {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return "", fmt.Errorf("%w: a filename is required", ErrBadRequest)
	}
	if base != filepath.Clean(base) || strings.ContainsAny(base, `/\`) {
		return "", fmt.Errorf("%w: the filename must not contain path separators", ErrBadRequest)
	}
	for _, r := range base {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: the filename contains control characters", ErrBadRequest)
		}
	}
	if len(base) > 255 {
		return "", fmt.Errorf("%w: the filename is longer than 255 bytes", ErrBadRequest)
	}
	if strings.HasPrefix(base, "-") {
		return "", fmt.Errorf("%w: the filename must not start with '-'", ErrBadRequest)
	}
	return base, nil
}

// UploadOptions carries the deployment's ceiling.
type UploadOptions struct {
	// MaxBytes caps one upload. Zero means DefaultMaxUpload.
	MaxBytes int64
	// Overwrite permits replacing an existing regular file.
	Overwrite bool
}

// DefaultMaxUpload is the per-file ceiling when the deployment sets none.
const DefaultMaxUpload = 512 << 20 // 512 MiB

// UploadTarget resolves a directory address into the host path a file may be
// written into.
//
// It exists so the API layer never handles host paths: it hands over an address
// and gets back something usable for exactly one purpose.
type UploadTarget struct {
	dir        string
	sandboxDir string
	maxBytes   int64
}

// PrepareUpload validates the destination.
func (r *Reader) PrepareUpload(username string, req ResourceRequest, opts UploadOptions) (*UploadTarget, error) {
	// The scope table is the only decision point. A storage may be writable if
	// it was declared rw; home and workspace always are; everything else is the
	// mount mode's call below, not a special case here.
	// Creating the *scope root* is part of "this scope exists" (same rule the
	// chooser applies): a fresh account's first action may well be uploading a
	// sample sheet, and failing with "not found: /home/<user>" would be an
	// accident of initialization order, not a policy. Subdirectories are still
	// never created, and storages are untouched.
	if req.Scope == resource.ScopeHome || req.Scope == resource.ScopeWorkspace {
		rel := strings.Trim(strings.TrimSpace(req.Path), "/")
		if rel == "" || rel == "." {
			r.ensureBuiltinRoot(req.Scope, req.Tool, username)
		}
	}
	spec, root, mode, err := r.resourceSpec(username, req)
	if err != nil {
		return nil, err
	}
	if mode != "rw" {
		return nil, fmt.Errorf("%w: %s is read-only (declared mode: %s)", ErrForbidden, req.Scope, mode)
	}
	rel := strings.Trim(strings.TrimSpace(req.Path), "/")
	sandboxDir := root
	if rel != "" {
		sandboxDir = root + "/" + filepath.ToSlash(rel)
	}
	host, mount, err := resolveHost(spec, sandboxDir)
	if err != nil {
		return nil, err
	}
	fi, err := os.Lstat(host)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForbidden, err)
	}
	if !fi.IsDir() {
		// A file address means "into its directory": that is what "upload next
		// to this file" means, and it keeps the endpoint tolerant of a viewer
		// URL that points at a file.
		host = filepath.Dir(host)
		sandboxDir = pathDir(sandboxDir)
	}
	// The directory itself must resolve inside the mount, and must already
	// exist: creating directories is a different verb with its own rules.
	canonical, err := spec.ResolveExisting(sandboxDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForbidden, err)
	}
	if canonical != host && filepath.Clean(canonical) != filepath.Clean(host) {
		return nil, fmt.Errorf("%w: the destination is not a plain directory", ErrForbidden)
	}
	if !isUnder(canonical, mount.HostPath) {
		return nil, fmt.Errorf("%w: the destination escapes its mount", ErrForbidden)
	}
	max := opts.MaxBytes
	if max <= 0 {
		max = DefaultMaxUpload
	}
	return &UploadTarget{dir: canonical, sandboxDir: sandboxDir, maxBytes: max}, nil
}

// Write stores src into the target under name. The caller has already limited
// the body length; this re-checks what actually arrived.
//
// Collision policy: an existing *regular* file is refused unless Overwrite; an
// existing symlink is always refused (following it would let a user replace a
// file outside the mount); an existing directory is refused.
func (t *UploadTarget) Write(src interface {
	Read([]byte) (int, error)
}, name string, overwrite bool) (*UploadResult, error) {
	path := filepath.Join(t.dir, name)

	// Lstat (not Stat): a symlink must be seen, not followed.
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: %s already exists as a symbolic link", ErrForbidden, name)
		}
		if fi.IsDir() {
			return nil, fmt.Errorf("%w: %s is a directory", ErrBadRequest, name)
		}
		if !overwrite {
			return nil, fmt.Errorf("%w: %s already exists (choose overwrite to replace it)", ErrConflict, name)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: %v", ErrForbidden, err)
	}

	// safefs.OpenFile adds O_NOFOLLOW itself: the final component cannot be a
	// link, so the Lstat above and this open cannot disagree.
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if overwrite {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := safefs.OpenFile(path, flags, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf("%w: %s appeared while uploading", ErrConflict, name)
		}
		return nil, fmt.Errorf("%w: %v", ErrForbidden, err)
	}
	// Never executable: an uploaded file is data, and nothing here is run.
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	written, cerr := copyLimited(f, src, t.maxBytes)
	if cerr != nil {
		_ = f.Close()
		_ = os.Remove(path) // never leave a truncated file behind
		return nil, cerr
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	// Re-check the final file is inside the mount (the parent was canonicalised;
	// this catches a mount root replaced mid-write).
	if resolved, rerr := filepath.EvalSymlinks(path); rerr == nil && !strings.HasPrefix(resolved, t.dir+string(filepath.Separator)) {
		_ = os.Remove(path)
		return nil, fmt.Errorf("%w: the destination escaped its directory", ErrForbidden)
	}
	return &UploadResult{
		SandboxPath: t.sandboxDir + "/" + name,
		Bytes:       written,
		Created:     true,
	}, nil
}

// copyLimited copies at most max bytes and is an error if there are more.
func copyLimited(dst *os.File, src interface {
	Read([]byte) (int, error)
}, max int64) (int64, error) {
	buf := make([]byte, 256<<10)
	var total int64
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > max {
				return 0, fmt.Errorf("%w: the upload exceeds the %d-byte limit", ErrBadRequest, max)
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return 0, werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return total, nil
			}
			return 0, rerr
		}
	}
}

// pathDir is filepath.Dir for a slash path.
func pathDir(p string) string {
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

// isUnder reports whether p is inside root.
func isUnder(p, root string) bool {
	root = filepath.Clean(root)
	p = filepath.Clean(p)
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

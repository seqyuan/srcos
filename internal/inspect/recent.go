package inspect

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/resource"
	"github.com/seqyuan/srcos/internal/sandbox"
)

// The resource chooser lists every workspace a user's tools could have — which
// is every granted tool, whether or not it was ever used. A page with eight
// "empty" rows is noise, and the file a user actually wants is usually one click
// away in *some* of them. This file adds the two facts that make the page
// useful: how much is in each scope, and what changed recently.
//
// Both are bounded walks, not filesystem surveys: a workspace can hold a
// hundred thousand output files, and a page render must not turn into one.

const (
	// recentMaxDepth bounds how deep the "recent files" walk goes. Three levels
	// covers /workspace/out/<task>/<file> and stops before a tool's internal
	// scratch trees.
	recentMaxDepth = 3
	// recentMaxEntries bounds one root's walk: past this the page falls back to
	// "open the directory", which is the honest answer for a tree this large.
	recentMaxEntries = 4000
	// recentSkipDirs are directories whose contents are platform bookkeeping, not
	// the user's files: the job drop-box (one job.json per submission) and the
	// sync markers SRCOS itself writes.
	recentSkipDirs = "jobs"
)

// RecentFile is one recently changed file the user can open.
type RecentFile struct {
	// Scope/Tool identify the address the viewer needs.
	Scope string
	Tool  string
	// SandboxPath is the file's path in the sandbox (what /view takes).
	SandboxPath string
	Name        string
	Size        int64
	ModTime     time.Time
}

// Addr is the srcos:// address of the file.
func (f RecentFile) Addr() string {
	a := resource.Address{Provider: resource.ProviderFile, Scope: f.Scope, Tool: f.Tool}
	if f.Scope == resource.ScopeWorkspace {
		// The sandbox path is /workspace/...; the address path is relative to the
		// scope root, so strip the well-known prefix.
		a.Path = strings.TrimPrefix(f.SandboxPath, "/workspace")
		a.Path = strings.TrimPrefix(a.Path, "/")
		return a.String()
	}
	a.Path = strings.TrimPrefix(f.SandboxPath, "/home/"+lastSegment(f.SandboxPath))
	return a.String()
}

// lastSegment is a helper for Addr's home case: the address path is relative to
// the home root, and the sandbox path starts with /home/<user>/.
func lastSegment(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) >= 2 && parts[0] == "home" {
		return parts[1]
	}
	return ""
}

// RecentFiles lists the user's most recently modified files across home and the
// workspaces of tools they can see.
//
// Storages are deliberately excluded: shared reference data is read-only, often
// huge, and "recently changed" there means someone else's upload — three
// properties that make it noise on this page.
func (r *Reader) RecentFiles(username string, limit int) []RecentFile {
	if limit <= 0 {
		limit = 8
	}
	var out []RecentFile

	home := config.HomeDir(r.ConfigDir, username)
	out = append(out, r.walkRecent(username, resource.ScopeHome, "", home, sandbox.HomePath(username))...)

	manifests, err := r.VisibleManifests(username)
	if err == nil {
		for _, t := range manifests {
			ws := config.WorkspaceDir(r.ConfigDir, username, t.ID)
			out = append(out, r.walkRecent(username, resource.ScopeWorkspace, t.ID, ws, "/workspace")...)
		}
	}

	sort.SliceStable(out, func(a, b int) bool { return out[a].ModTime.After(out[b].ModTime) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// walkRecent collects regular files under root, bounded by depth and count.
func (r *Reader) walkRecent(username, scope, toolID, root, sandboxRoot string) []RecentFile {
	var files []RecentFile
	entries := 0
	type frame struct {
		dir   string
		sb    string
		depth int
	}
	stack := []frame{{dir: root, sb: sandboxRoot}}
	for len(stack) > 0 {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		dir, err := os.ReadDir(f.dir)
		if err != nil {
			continue
		}
		for _, e := range dir {
			entries++
			if entries > recentMaxEntries {
				return files
			}
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			path := filepath.Join(f.dir, name)
			if e.IsDir() {
				if name == recentSkipDirs || name == "node_modules" || name == "__pycache__" {
					continue
				}
				if f.depth+1 <= recentMaxDepth {
					stack = append(stack, frame{dir: path, sb: f.sb + "/" + name, depth: f.depth + 1})
				}
				continue
			}
			// Lstat, not the DirEntry type bits alone: a symlink is reported by
			// the read side as its own thing, and it must not be advertised as a
			// file the viewer will open.
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			files = append(files, RecentFile{
				Scope:       scope,
				Tool:        toolID,
				SandboxPath: f.sb + "/" + name,
				Name:        name,
				Size:        info.Size(),
				ModTime:     info.ModTime(),
			})
		}
	}
	return files
}

// ScopeUsage reports how many entries a scope's root holds, so the chooser can
// collapse the ones that were never used instead of listing them as equals.
//
// An error (the directory does not exist yet) is "0 entries": a workspace is
// created on first use, and "not created" is exactly "empty" from the user's
// point of view.
func (r *Reader) ScopeUsage(username string, s ResourceScope) int {
	var root string
	switch s.Kind {
	case "workspace":
		if s.Tool == "" {
			return 0
		}
		root = config.WorkspaceDir(r.ConfigDir, username, s.Tool)
	case "home":
		root = config.HomeDir(r.ConfigDir, username)
	default:
		if r.Storages == nil {
			return 0
		}
		st, ok := r.Storages.Get(s.Scope)
		if !ok {
			return 0
		}
		root = st.HostRoot
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	return len(entries)
}

package api

import (
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/seqyuan/srcos/internal/agenttoken"
	"github.com/seqyuan/srcos/internal/audit"
	"github.com/seqyuan/srcos/internal/inspect"
	"github.com/seqyuan/srcos/internal/resource"
)

// This file is the upload door of the resource protocol. The design and its
// threat model are written down in
// docs/plans/2026-12-12-upload-security-review.md; the short version:
//
//   - the destination is resolved by the *read* side's scope table and jail, so
//     "what I can see" and "where I can write" cannot disagree;
//   - a symlink is never followed and never replaced; an existing file is a 409
//     unless the caller explicitly asked to overwrite;
//   - the body is bounded twice (request and stream), permissions are 0644, and
//     a failed upload leaves nothing behind;
//   - it is a write, so it needs the submit scope and is audited.
//
// What it deliberately does not do: archives (a second path grammar inside the
// file), directories, chunked/resumable bodies.

// uploadConcurrency bounds simultaneous uploads per process. Two is enough for
// a person and keeps one browser from filling the disk at line rate.
const uploadConcurrency = 2

var uploadSlots = make(chan struct{}, uploadConcurrency)

// handleResourceUpload stores one file into the directory an address names.
func (h *Handler) handleResourceUpload(w http.ResponseWriter, r *http.Request, ident agenttoken.Identity) {
	// The address travels in the form body (multipart), not the query string:
	// a URL ends up in logs and history, and the file name does not belong
	// there.
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected multipart/form-data: " + err.Error()})
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	src := strings.TrimSpace(r.FormValue("src"))
	if src == "" {
		writeJSON(w, 400, map[string]string{"error": "src is required"})
		return
	}
	addr, err := parseResourceAddress(src)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "a file field is required"})
		return
	}
	defer file.Close()

	name, err := inspect.SanitizeUploadName(hdr.Filename)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	overwrite := r.FormValue("overwrite") == "1"

	select {
	case uploadSlots <- struct{}{}:
		defer func() { <-uploadSlots }()
	default:
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": "too many uploads in flight; retry in a moment",
		})
		return
	}

	req := inspect.ResourceRequest{Scope: addr.Scope, Path: addr.Path, Tool: addr.Tool}
	target, err := h.reader().PrepareUpload(ident.User, req, inspect.UploadOptions{Overwrite: overwrite})
	if err != nil {
		writeJSON(w, ErrorStatus(err), map[string]string{"error": err.Error()})
		return
	}
	res, err := target.Write(file, name, overwrite)
	if err != nil {
		if h.opts.Audit != nil {
			h.opts.Audit.Record(audit.NewEvent(ident.AuditActor(), "upload").
				WithTarget("resource", addr.Scope, "").
				WithParams(map[string]any{"path": addr.Path, "name": name, "error": err.Error()}))
		}
		writeJSON(w, ErrorStatus(err), map[string]string{"error": err.Error()})
		return
	}
	if h.opts.Audit != nil {
		h.opts.Audit.Record(audit.NewEvent(ident.AuditActor(), "upload").
			WithTarget("resource", addr.Scope, "").
			WithParams(map[string]any{
				"path":      res.SandboxPath,
				"bytes":     strconv.FormatInt(res.Bytes, 10),
				"overwrite": strconv.FormatBool(overwrite),
			}))
	}
	log.Printf("[srcos] upload %s: %s (%d bytes, overwrite=%v)", ident.Describe(), res.SandboxPath, res.Bytes, overwrite)
	// A browser form post should land back on the directory it uploaded into,
	// not on a JSON body. The form carries `back`; API callers do not, and keep
	// the JSON answer.
	if back := strings.TrimSpace(r.FormValue("back")); back != "" {
		addr, aerr := parseResourceAddress(back)
		if aerr == nil {
			http.Redirect(w, r, "/view?src="+url.QueryEscape(addr.String()), http.StatusSeeOther)
			return
		}
	}
	writeJSON(w, http.StatusCreated, res)
}

// maxUploadBytes bounds the request body before multipart parsing buffers
// anything: the file ceiling plus multipart framing overhead.
func (h *Handler) maxUploadBytes() int64 {
	return inspect.DefaultMaxUpload + (32 << 20)
}

// parseResourceAddress parses an srcos:// address into its parts.
func parseResourceAddress(src string) (resource.Address, error) {
	return resource.Parse(src)
}

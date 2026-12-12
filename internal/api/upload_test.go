package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/agenttoken"
	"github.com/seqyuan/srcos/internal/auth"
	"github.com/seqyuan/srcos/internal/config"
)

// multipartBody builds the request the /view upload form sends.
func multipartBody(t *testing.T, src, name, content, overwrite string) (string, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("src", src); err != nil {
		t.Fatal(err)
	}
	if overwrite != "" {
		if err := mw.WriteField("overwrite", overwrite); err != nil {
			t.Fatal(err)
		}
	}
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return mw.FormDataContentType(), &buf
}

// uploadAs posts an upload as a browser session for user.
func (h *adminHarness) uploadAs(t *testing.T, user, src, name, content, overwrite string) *httptest.ResponseRecorder {
	t.Helper()
	ct, body := multipartBody(t, src, name, content, overwrite)
	req := httptest.NewRequest("POST", "/api/resources/upload", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Cookie", auth.SetSessionCookie("testsecret", 86400, user, auth.SessionRev(strings.Repeat("1", 64)), false))
	req.Header.Set("Origin", "http://gw:30152")
	req.Host = "gw:30152"
	rec := httptest.NewRecorder()
	if !h.ServeHTTP(rec, req) {
		panic("ServeHTTP declined the upload route")
	}
	return rec
}

func TestUploadIntoHomeOverHTTP(t *testing.T) {
	h := newAdminHarness(t)
	home := config.HomeDir(h.configDir, "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := h.uploadAs(t, "alice", "srcos://file/home", "notes.txt", "hello\n", "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"bytes":6`) {
		t.Fatalf("body = %s", rec.Body)
	}
	if data, err := os.ReadFile(filepath.Join(home, "notes.txt")); err != nil || string(data) != "hello\n" {
		t.Fatalf("file = %q, %v", data, err)
	}
	// Second upload without overwrite is a conflict, with it succeeds.
	if rec := h.uploadAs(t, "alice", "srcos://file/home", "notes.txt", "again", ""); rec.Code != http.StatusConflict {
		t.Fatalf("collision = %d, want 409: %s", rec.Code, rec.Body)
	}
	if rec := h.uploadAs(t, "alice", "srcos://file/home", "notes.txt", "again", "1"); rec.Code != http.StatusCreated {
		t.Fatalf("overwrite = %d: %s", rec.Code, rec.Body)
	}
}

// An upload is a write: a read-only agent token must be refused, exactly like a
// submission.
func TestUploadNeedsSubmitScope(t *testing.T) {
	h := newAdminHarness(t)
	home := config.HomeDir(h.configDir, "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	store := agenttoken.New(config.AgentTokensPath(h.configDir))
	_, raw, err := store.Create(agenttoken.CreateParams{User: "alice", Scopes: []agenttoken.Scope{agenttoken.ScopeRead}})
	if err != nil {
		t.Fatal(err)
	}
	h.opts.AgentTokens = store // the harness has no bearer chain by default
	ct, body := multipartBody(t, "srcos://file/home", "x.txt", "x", "")
	req := httptest.NewRequest("POST", "/api/resources/upload", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Authorization", "Bearer "+raw)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only token upload = %d, want 403: %s", rec.Code, rec.Body)
	}
}

// A cross-origin browser POST is refused before anything is written.
func TestUploadRejectsCrossOrigin(t *testing.T) {
	h := newAdminHarness(t)
	home := config.HomeDir(h.configDir, "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	ct, body := multipartBody(t, "srcos://file/home", "x.txt", "x", "")
	req := httptest.NewRequest("POST", "/api/resources/upload", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Cookie", auth.SetSessionCookie("testsecret", 86400, "alice", auth.SessionRev(strings.Repeat("1", 64)), false))
	req.Header.Set("Origin", "https://evil.example")
	req.Host = "gw:30152"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin upload = %d, want 403", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(home, "x.txt")); !os.IsNotExist(err) {
		t.Fatal("a cross-origin upload wrote a file")
	}
}

// A target the caller cannot see is "not permitted"/"not found", not a write.
func TestUploadRefusesAnotherUsersHome(t *testing.T) {
	h := newAdminHarness(t)
	// There is no addressing field for a user; the only way to try is to claim a
	// scope that is not theirs.
	rec := h.uploadAs(t, "alice", "srcos://file/data", "x.txt", "x", "")
	if rec.Code == http.StatusCreated {
		t.Fatalf("an undeclared storage upload succeeded: %s", rec.Body)
	}
}

func TestUploadRejectsBadFilename(t *testing.T) {
	h := newAdminHarness(t)
	home := config.HomeDir(h.configDir, "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := h.uploadAs(t, "alice", "srcos://file/home", "..", "x", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad filename = %d, want 400: %s", rec.Code, rec.Body)
	}
}

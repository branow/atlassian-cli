package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/branow/atlassian-cli/internal/atlapi"
	"github.com/branow/atlassian-cli/internal/cmdutil"
	"github.com/branow/atlassian-cli/internal/credentials"
	"github.com/branow/atlassian-cli/internal/jira"
)

// commentServer answers the comment endpoints from a route table and keeps
// every request, so a test can check the whole sequence (parent check,
// post, compensating delete).
type commentServer struct {
	routes   map[string]string
	requests []string
	posted   map[string]any
}

func (s *commentServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	if r.Method == http.MethodPost {
		data, _ := io.ReadAll(r.Body)
		json.Unmarshal(data, &s.posted)
	}
	body, ok := s.routes[r.Method+" "+r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"errorMessages":["not found"]}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(body))
}

func runComment(t *testing.T, srv *commentServer, args ...string) (string, error) {
	t.Helper()
	server := httptest.NewServer(srv)
	t.Cleanup(server.Close)
	f, out := attachTestFactory(t)
	f.ClientFn = func() (atlapi.Client, error) {
		creds, _ := f.CredentialsStore.Get(f.ActiveProfile())
		return atlapi.New(server.URL, creds), nil
	}
	root := NewRootCmd(f)
	root.SetArgs(append([]string{"jira", "issue", "comment"}, args...))
	err := root.Execute()
	return out.String(), err
}

func TestJiraIssueCommentReplySendsParentID(t *testing.T) {
	srv := &commentServer{routes: map[string]string{
		"GET /rest/api/3/issue/PROJ-1/comment/100": `{"id":"100"}`,
		"POST /rest/api/3/issue/PROJ-1/comment":    `{"id":"101","parentId":100}`,
	}}
	out, err := runComment(t, srv, "PROJ-1", "--reply-to", "100", "--body", "done")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := srv.posted["parentId"]; got != float64(100) {
		t.Errorf("parentId = %v, want 100", got)
	}
	if !strings.Contains(out, "Replied on PROJ-1 to comment 100") {
		t.Errorf("output = %q", out)
	}
}

func TestJiraIssueCommentReplyIgnoredIsDeletedAndFails(t *testing.T) {
	srv := &commentServer{routes: map[string]string{
		"GET /rest/api/3/issue/PROJ-1/comment/100":    `{"id":"100"}`,
		"POST /rest/api/3/issue/PROJ-1/comment":       `{"id":"101"}`,
		"DELETE /rest/api/3/issue/PROJ-1/comment/101": ``,
	}}
	_, err := runComment(t, srv, "PROJ-1", "--reply-to", "100", "--body", "done")
	if err == nil || !strings.Contains(err.Error(), "deleted again") {
		t.Fatalf("err = %v, want the reply to fail after deleting the top-level comment", err)
	}
	if last := srv.requests[len(srv.requests)-1]; last != "DELETE /rest/api/3/issue/PROJ-1/comment/101" {
		t.Errorf("last request = %q, want the delete", last)
	}
}

func TestJiraIssueCommentReplyUnknownParentPostsNothing(t *testing.T) {
	srv := &commentServer{routes: map[string]string{}}
	_, err := runComment(t, srv, "PROJ-1", "--reply-to", "999", "--body", "done")
	if cmdutil.ExitCode(err) != cmdutil.ExitNotFound {
		t.Fatalf("exit code = %d (%v), want not found", cmdutil.ExitCode(err), err)
	}
	if len(srv.requests) != 1 {
		t.Errorf("requests = %v, want only the parent check", srv.requests)
	}
}

func TestJiraIssueCommentRejectsBadInput(t *testing.T) {
	cases := [][]string{
		{"PROJ-1"},
		{"PROJ-1", "--body", "x", "--reply-to", "abc"},
		{"PROJ-1", "--attach", filepath.Join(t.TempDir(), "missing.png")},
	}
	for _, args := range cases {
		srv := &commentServer{}
		_, err := runComment(t, srv, args...)
		if cmdutil.ExitCode(err) != cmdutil.ExitValidation {
			t.Errorf("%v: exit code = %d (%v), want validation", args, cmdutil.ExitCode(err), err)
		}
		if len(srv.requests) != 0 {
			t.Errorf("%v: requests = %v, want none", args, srv.requests)
		}
	}
}

func TestJiraIssueCommentAttachEmbedsMedia(t *testing.T) {
	dir := t.TempDir()
	png := filepath.Join(dir, "shot.png")
	pdf := filepath.Join(dir, "report.pdf")
	for _, p := range []string{png, pdf} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var uploaded []string
	original := uploadCommentMedia
	uploadCommentMedia = func(_ context.Context, _ string, _ credentials.Credentials, key, file string) (jira.CommentMedia, error) {
		uploaded = append(uploaded, key+":"+filepath.Base(file))
		if strings.HasSuffix(file, ".png") {
			return jira.CommentMedia{AttachmentID: "1", FileID: "aaaaaaaa-0000-0000-0000-000000000001", Filename: "shot.png", MimeType: "image/png"}, nil
		}
		return jira.CommentMedia{AttachmentID: "2", FileID: "aaaaaaaa-0000-0000-0000-000000000002", Filename: "report.pdf", MimeType: "application/pdf"}, nil
	}
	defer func() { uploadCommentMedia = original }()

	srv := &commentServer{routes: map[string]string{
		"POST /rest/api/3/issue/PROJ-1/comment": `{"id":"101"}`,
	}}
	if _, err := runComment(t, srv, "PROJ-1", "--attach", png, "--attach", pdf); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Join(uploaded, ",") != "PROJ-1:shot.png,PROJ-1:report.pdf" {
		t.Errorf("uploaded = %v", uploaded)
	}
	raw, _ := json.Marshal(srv.posted["body"])
	for _, want := range []string{
		`"type":"mediaSingle"`, `"id":"aaaaaaaa-0000-0000-0000-000000000001"`,
		`"type":"mediaInline"`, `"id":"aaaaaaaa-0000-0000-0000-000000000002"`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("posted body missing %s:\n%s", want, raw)
		}
	}
}

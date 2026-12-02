package jira

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/branow/atlassian-cli/internal/credentials"
)

func TestUploadCommentMediaResolvesFileIDFromRedirect(t *testing.T) {
	const fileID = "2ae02552-e927-4590-a9ef-f7558c9d54ed"
	var followed bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /rest/api/3/issue/PROJ-1/attachments":
			w.Write([]byte(`[{"id":"175063","filename":"shot.png","mimeType":"image/png"}]`))
		case "GET /rest/api/3/attachment/content/175063":
			w.Header().Set("Location", "https://api.media.example/file/"+fileID+"/binary?token=x&dl=true")
			w.WriteHeader(http.StatusSeeOther)
		default:
			followed = true
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer server.Close()

	file := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(file, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := UploadCommentMedia(context.Background(), server.URL, credentials.Credentials{Email: "a@b", APIToken: "t"}, "PROJ-1", file)
	if err != nil {
		t.Fatalf("UploadCommentMedia: %v", err)
	}
	if m.FileID != fileID || m.AttachmentID != "175063" || m.MimeType != "image/png" {
		t.Errorf("media = %+v", m)
	}
	if followed {
		t.Error("the media redirect must not be followed")
	}
}

func TestMediaFileIDRejectsNonRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("bytes"))
	}))
	defer server.Close()
	if _, err := MediaFileID(context.Background(), server.URL, credentials.Credentials{}, "1"); err == nil {
		t.Fatal("want an error when the content endpoint does not redirect")
	}
}

func TestAppendMediaImageAndFile(t *testing.T) {
	doc := Document("hi")
	AppendMedia(doc, []CommentMedia{
		{FileID: "img", Filename: "a.png", MimeType: "image/png"},
		{FileID: "doc", Filename: "b.pdf", MimeType: "application/pdf"},
	})
	content := doc["content"].([]any)
	if len(content) != 3 {
		t.Fatalf("content = %v", content)
	}
	if content[1].(map[string]any)["type"] != "mediaSingle" {
		t.Errorf("image node = %v", content[1])
	}
	inline := content[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if inline["type"] != "mediaInline" || inline["attrs"].(map[string]any)["id"] != "doc" {
		t.Errorf("file node = %v", inline)
	}
}

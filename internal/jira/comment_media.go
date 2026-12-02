package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/branow/atlassian-cli/internal/atlapi"
	"github.com/branow/atlassian-cli/internal/credentials"
)

// CommentMedia is one uploaded attachment ready to embed in a comment: the
// issue attachment it is, and the media-platform file id an ADF media node
// must reference. The two ids differ: Jira numbers attachments, while ADF
// points at the media file behind the attachment by its UUID.
type CommentMedia struct {
	AttachmentID string
	FileID       string
	Filename     string
	MimeType     string
}

// mediaFileIDPattern finds the media file UUID in the presigned URL an
// attachment's content endpoint redirects to
// (https://api.media.atlassian.com/file/<uuid>/binary?...).
var mediaFileIDPattern = regexp.MustCompile(`/file/([0-9a-fA-F-]{36})(?:/|$)`)

// UploadCommentMedia uploads filePath to the issue and resolves the media
// file id behind the new attachment, so a comment can show the file inline
// instead of leaving it only in the attachments panel. Nothing in the public
// REST API returns that id; the attachment's content endpoint answers with a
// 303 to the media platform, and the id is the path segment after /file/.
func UploadCommentMedia(ctx context.Context, baseURL string, creds credentials.Credentials, issueKey, filePath string) (CommentMedia, error) {
	raw, err := UploadAttachment(ctx, baseURL, creds, issueKey, filePath)
	if err != nil {
		return CommentMedia{}, err
	}
	var atts []Attachment
	if err := json.Unmarshal(raw, &atts); err != nil || len(atts) != 1 {
		return CommentMedia{}, fmt.Errorf("unexpected attachment upload response: %s", attachmentErrorMessage(raw))
	}
	att := atts[0]
	fileID, err := MediaFileID(ctx, baseURL, creds, att.ID.String())
	if err != nil {
		return CommentMedia{}, fmt.Errorf("attachment %s (%s) uploaded, but its media id could not be resolved: %w", att.ID.String(), att.Filename, err)
	}
	return CommentMedia{AttachmentID: att.ID.String(), FileID: fileID, Filename: att.Filename, MimeType: att.MimeType}, nil
}

// MediaFileID reads the media file UUID of an attachment from the redirect
// its content endpoint answers with. The redirect is not followed: only its
// Location is needed, and the target is a third-party host the Atlassian
// credentials must not reach.
func MediaFileID(ctx context.Context, baseURL string, creds credentials.Credentials, attachmentID string) (string, error) {
	target := strings.TrimRight(baseURL, "/") + fmt.Sprintf(AttachmentContentPath, url.PathEscape(attachmentID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "*/*")
	req.SetBasicAuth(creds.Email, creds.APIToken)
	client := &http.Client{
		Timeout: attachmentTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if resp.StatusCode > 399 {
			return "", &atlapi.APIError{Status: resp.StatusCode, Message: attachmentErrorMessage(body), Raw: body}
		}
		return "", fmt.Errorf("attachment content answered %d, not a redirect to the media file", resp.StatusCode)
	}
	location, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		return "", fmt.Errorf("bad media redirect: %w", err)
	}
	m := mediaFileIDPattern.FindStringSubmatch(location.Path)
	if m == nil {
		return "", fmt.Errorf("media redirect %q carries no file id", location.Path)
	}
	return m[1], nil
}

// AppendMedia adds one node per file to the end of an ADF document, the way
// the Jira editor embeds them: an image as a mediaSingle block that renders
// the picture, any other file as an inline file card in its own paragraph.
func AppendMedia(doc map[string]any, media []CommentMedia) {
	content, _ := doc["content"].([]any)
	for _, m := range media {
		attrs := map[string]any{"type": "file", "id": m.FileID, "collection": ""}
		if strings.HasPrefix(m.MimeType, "image/") {
			attrs["alt"] = m.Filename
			content = append(content, map[string]any{
				"type":    "mediaSingle",
				"attrs":   map[string]any{"layout": "center"},
				"content": []any{map[string]any{"type": "media", "attrs": attrs}},
			})
			continue
		}
		content = append(content, map[string]any{
			"type":    "paragraph",
			"content": []any{map[string]any{"type": "mediaInline", "attrs": attrs}},
		})
	}
	doc["content"] = content
}

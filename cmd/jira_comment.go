package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/branow/atlassian-cli/internal/atlapi"
	"github.com/branow/atlassian-cli/internal/cmdutil"
	"github.com/branow/atlassian-cli/internal/jira"
)

// uploadCommentMedia is the seam --attach drives, defaulting to the real
// uploader. Like uploadJiraAttachment it bypasses the JSON client, so tests
// point it at their httptest server through this var.
var uploadCommentMedia = jira.UploadCommentMedia

// newJiraIssueCommentCmd adds a comment, wrapping the text as ADF. Plain
// --body stays a literal paragraph; --markdown opts into inline formatting,
// [text](url) links, and @[name] mentions (resolved to accounts via user
// search) without changing the default's behavior. --reply-to posts it in a
// comment's thread and --attach embeds uploaded files in it.
func newJiraIssueCommentCmd(f *cmdutil.Factory) *cobra.Command {
	var opts commentOptions
	cmd := &cobra.Command{
		Use:   "comment <KEY>",
		Short: "Add a comment to an issue, or reply to one",
		Long: `Add a comment to an issue.

By default --body is stored verbatim as a plain-text ADF paragraph. Pass
--markdown to interpret it as lightweight markdown:

  **bold**  *italic*  ` + "`code`" + `      inline marks
  [text](https://example.com)      link
  @[Jane Doe] or @[jane@acme.com]  mention (resolved to an account)

Blank lines separate paragraphs; single newlines become line breaks. Each
distinct mention query is resolved through user search and must match exactly
one active user (or one exact name/email); ambiguous queries are reported so
you can qualify them.

--reply-to <commentId> posts the comment as a reply in that comment's thread,
as the Reply button in Jira does. If Jira does not file it under that comment,
the comment is deleted again and the command fails, so a reply never lands at
top level by mistake.

--attach <file> (repeatable) uploads the file to the issue and shows it in the
comment: an image renders inline, any other file as a file card. --body may be
left out when at least one file is attached.`,
		Args: cobra.ExactArgs(1),
		Example: `  atl jira issue comment PROJ-123 --body "on it"
  atl jira issue comment PROJ-123 --reply-to 10042 --markdown --body "fixed, @[Jane Doe] see below" --attach ./after.png
  atl jira issue comment PROJ-123 --attach ./report.pdf --attach ./log.txt`,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.key = args[0]
			return runJiraIssueComment(cmd.Context(), f, opts)
		},
	}
	cmd.Flags().StringVar(&opts.body, "body", "", "comment text (stored as ADF)")
	cmd.Flags().BoolVar(&opts.markdown, "markdown", false, "interpret --body as markdown (marks, [text](url) links, @[name] mentions)")
	cmd.Flags().StringVar(&opts.replyTo, "reply-to", "", "id of the comment to reply to, in its thread")
	cmd.Flags().StringArrayVar(&opts.attach, "attach", nil, "file to upload and show in the comment (repeatable)")
	return cmd
}

type commentOptions struct {
	key      string
	body     string
	markdown bool
	replyTo  string
	attach   []string
}

// postedComment is the sliver of the add-comment response the command checks.
type postedComment struct {
	ID       atlapi.FlexString `json:"id"`
	ParentID atlapi.FlexString `json:"parentId"`
}

func runJiraIssueComment(ctx context.Context, f *cmdutil.Factory, opts commentOptions) error {
	if opts.body == "" && len(opts.attach) == 0 {
		return &cmdutil.ValidationError{Message: "--body or --attach is required"}
	}
	parentID, err := replyParentID(opts.replyTo)
	if err != nil {
		return err
	}
	for _, file := range opts.attach {
		if info, err := os.Stat(file); err != nil || info.IsDir() {
			return &cmdutil.ValidationError{Message: fmt.Sprintf("--attach %s: not a readable file", file)}
		}
	}
	commentsPath := "/rest/api/3/issue/" + url.PathEscape(opts.key) + "/comment"
	// Check the parent before anything is uploaded or posted, so a wrong id
	// leaves nothing behind on the issue.
	if opts.replyTo != "" {
		if _, err := doJira(ctx, f, http.MethodGet, commentsPath+"/"+url.PathEscape(opts.replyTo), nil, nil); err != nil {
			return err
		}
	}

	doc := map[string]any{"type": "doc", "version": 1, "content": []any{}}
	if opts.body != "" {
		if doc, err = commentBody(ctx, f, opts.body, opts.markdown); err != nil {
			return err
		}
	}
	media, err := uploadAllCommentMedia(ctx, f, opts.key, opts.attach)
	if err != nil {
		return err
	}
	jira.AppendMedia(doc, media)

	payload := map[string]any{"body": doc}
	if opts.replyTo != "" {
		payload["parentId"] = parentID
	}
	resp, err := doJira(ctx, f, http.MethodPost, commentsPath, nil, payload)
	if err != nil {
		return err
	}
	if opts.replyTo != "" {
		if err := checkReplyFiled(ctx, f, commentsPath, opts.replyTo, resp.Raw); err != nil {
			return err
		}
	}
	if wantJSON(f) {
		return jiraJSON(f, resp)
	}
	if opts.replyTo != "" {
		return printAction(f, "Replied on", fmt.Sprintf("%s to comment %s", opts.key, opts.replyTo))
	}
	return printAction(f, "Commented on", opts.key)
}

// replyParentID validates --reply-to. Jira comment ids are numbers and the
// API spells parentId as one, so it is sent as a number.
func replyParentID(replyTo string) (int64, error) {
	if replyTo == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(replyTo, 10, 64)
	if err != nil || id <= 0 {
		return 0, &cmdutil.ValidationError{Message: fmt.Sprintf("--reply-to %q: a comment id is a positive number", replyTo)}
	}
	return id, nil
}

// uploadAllCommentMedia uploads each --attach file in order. An upload that
// fails stops the command before the comment is posted; files already
// uploaded stay on the issue, and the error names them.
func uploadAllCommentMedia(ctx context.Context, f *cmdutil.Factory, key string, files []string) ([]jira.CommentMedia, error) {
	if len(files) == 0 {
		return nil, nil
	}
	creds, err := clientCredentials(f)
	if err != nil {
		return nil, err
	}
	baseURL, err := siteBaseURL(creds.Site)
	if err != nil {
		return nil, err
	}
	media := make([]jira.CommentMedia, 0, len(files))
	for _, file := range files {
		m, err := uploadCommentMedia(ctx, baseURL, creds, key, file)
		if err != nil {
			if len(media) > 0 {
				return nil, fmt.Errorf("%w (already attached to %s: %s)", err, key, mediaNames(media))
			}
			return nil, err
		}
		media = append(media, m)
	}
	return media, nil
}

func mediaNames(media []jira.CommentMedia) string {
	names := ""
	for i, m := range media {
		if i > 0 {
			names += ", "
		}
		names += m.Filename
	}
	return names
}

// checkReplyFiled confirms Jira put the new comment under the requested
// parent. parentId is not part of the published API, so a site that ignores
// it would post the reply at top level; the comment is deleted again then,
// and the command fails.
func checkReplyFiled(ctx context.Context, f *cmdutil.Factory, commentsPath, replyTo string, raw []byte) error {
	var posted postedComment
	if err := json.Unmarshal(raw, &posted); err != nil || posted.ID.String() == "" {
		return fmt.Errorf("reply posted, but the response carries no comment id to verify its thread: %s", raw)
	}
	if posted.ParentID.String() == replyTo {
		return nil
	}
	if _, err := doJira(ctx, f, http.MethodDelete, commentsPath+"/"+url.PathEscape(posted.ID.String()), nil, nil); err != nil {
		return fmt.Errorf("Jira posted comment %s at top level instead of under comment %s, and deleting it failed: %w", posted.ID.String(), replyTo, err)
	}
	return fmt.Errorf("Jira did not file the reply under comment %s; the comment was deleted again", replyTo)
}

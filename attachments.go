package main

// File and image support: four tools (attach_file, create_file_note,
// get_attachment, list_attachments) and embedLocalFiles, which the note
// writing tools run so that local paths in note text become real Trilium
// attachments.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func (h *handlers) registerFiles(s *server.MCPServer, readOnly, additive mcp.ToolAnnotation) {
	s.AddTool(mcp.NewTool("attach_file",
		mcp.WithDescription("Upload an image or PDF as an attachment of a note, from a local file or a web URL (web files are downloaded to a local copy first). By default it is also inserted at the end of a text note: images are shown inline, other files appear as a link. Allowed types: images and PDF (more via TRILIUM_MCP_EXTRA_FILE_TYPES)."),
		mcp.WithToolAnnotation(additive),
		mcp.WithString("note_id", mcp.Required(), mcp.Description("Note that will own the attachment")),
		mcp.WithString("source", mcp.Required(), mcp.Description("Absolute path, ~/path, file:// URL, or http(s) URL")),
		mcp.WithString("title", mcp.Description("Attachment file name (default: the source's file name)")),
		mcp.WithBoolean("insert", mcp.Description("Insert the image/link at the end of the note's text (default true; only for text notes)")),
	), h.withLogging("attach_file", h.attachFile))

	s.AddTool(mcp.NewTool("create_file_note",
		mcp.WithDescription("Create a standalone image note (for images) or file note (for PDFs and other files) in the tree, from a local file or a web URL."),
		mcp.WithToolAnnotation(additive),
		mcp.WithString("source", mcp.Required(), mcp.Description("Absolute path, ~/path, file:// URL, or http(s) URL")),
		mcp.WithString("parent_note_id", mcp.Description("Parent note id; defaults to 'root'")),
		mcp.WithString("title", mcp.Description("Note title (default: the file name)")),
	), h.withLogging("create_file_note", h.createFileNote))

	s.AddTool(mcp.NewTool("list_attachments",
		mcp.WithDescription("List a note's attachments (embedded images, PDFs, other files) with their ids, types and sizes."),
		mcp.WithToolAnnotation(readOnly),
		mcp.WithString("note_id", mcp.Required()),
	), h.withLogging("list_attachments", h.listAttachments))

	s.AddTool(mcp.NewTool("get_attachment",
		mcp.WithDescription("Fetch an attachment, or the file of an image/file note. PNG, JPEG, GIF and WebP images up to ~3.5 MB are returned as an image you can see; anything else is saved to a local file and its path returned."),
		mcp.WithToolAnnotation(readOnly),
		mcp.WithString("attachment_id", mcp.Description("Attachment id (from list_attachments). Give this or note_id.")),
		mcp.WithString("note_id", mcp.Description("Id of an image or file note. Give this or attachment_id.")),
		mcp.WithString("save_to", mcp.Description("Optional absolute path (file or existing folder) to also save the file to. Never overwrites.")),
	), h.withLogging("get_attachment", h.getAttachment))
}

// --- helpers ----------------------------------------------------------------

func attachmentImageSrc(a *Attachment) string {
	return "api/attachments/" + a.AttachmentID + "/image/" + strings.ReplaceAll(url.QueryEscape(a.Title), "+", "%20")
}

func attachmentLinkHref(noteID, attachmentID string) string {
	return "#root/" + noteID + "?viewMode=attachments&attachmentId=" + attachmentID
}

// attachmentRef is how a text note points at the attachment: an image src for
// images, an internal link for everything else.
func attachmentRef(noteID string, a *Attachment) string {
	if a.Role == "image" {
		return attachmentImageSrc(a)
	}
	return attachmentLinkHref(noteID, a.AttachmentID)
}

func attachmentSnippet(noteID string, a *Attachment) string {
	if a.Role == "image" {
		return `<figure class="image"><img src="` + html.EscapeString(attachmentImageSrc(a)) + `" alt="` + html.EscapeString(a.Title) + `"></figure>`
	}
	return `<p><a class="reference-link" href="` + html.EscapeString(attachmentLinkHref(noteID, a.AttachmentID)) + `">` + html.EscapeString(a.Title) + `</a></p>`
}

// uploadBlob creates the attachment and uploads its bytes. If the upload
// fails the empty attachment is deleted again.
func (h *handlers) uploadBlob(ctx context.Context, noteID string, b *blob) (*Attachment, error) {
	a, err := h.c.CreateAttachment(ctx, Attachment{OwnerID: noteID, Role: b.role(), Mime: b.Mime, Title: b.Name})
	if err != nil {
		return nil, fmt.Errorf("create attachment: %w", err)
	}
	if err := h.c.PutAttachmentContent(ctx, a.AttachmentID, b.Data); err != nil {
		if derr := h.c.DeleteAttachment(ctx, a.AttachmentID); derr != nil {
			return nil, fmt.Errorf("upload content: %v (and removing the empty attachment %s failed: %v)", err, a.AttachmentID, derr)
		}
		return nil, fmt.Errorf("upload content: %w", err)
	}
	a.ContentLength = len(b.Data)
	return a, nil
}

func argBoolDefault(req mcp.CallToolRequest, name string, def bool) bool {
	if v, ok := req.GetArguments()[name]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return def
}

// --- tools ------------------------------------------------------------------

func (h *handlers) attachFile(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	noteID := argString(req, "note_id")
	source := argString(req, "source")
	if noteID == "" || source == "" {
		return errResult("'note_id' and 'source' are required")
	}
	note, err := h.c.GetNote(ctx, noteID)
	if err != nil {
		return errResult("attach_file: note lookup failed: %v", err)
	}
	b, err := loadSource(ctx, h.files, source)
	if err != nil {
		return errResult("attach_file: %v", err)
	}
	if t := argString(req, "title"); t != "" {
		b.Name = fileName(t, b.Mime)
	}
	a, err := h.uploadBlob(ctx, noteID, b)
	if err != nil {
		return errResult("attach_file: %v", err)
	}
	out := map[string]any{
		"note_id":       noteID,
		"attachment_id": a.AttachmentID,
		"role":          a.Role,
		"mime":          a.Mime,
		"title":         a.Title,
		"size":          len(b.Data),
		"reference":     attachmentRef(noteID, a),
		"inserted":      false,
	}
	if b.LocalCopy != "" {
		out["local_copy"] = b.LocalCopy
	}
	if argBoolDefault(req, "insert", true) {
		if note.Type != "text" {
			out["insert_skipped"] = "note type is " + note.Type + "; only text notes show inserted attachments"
		} else {
			existing, err := h.c.GetNoteContent(ctx, noteID)
			if err == nil {
				err = h.c.UpdateNoteContent(ctx, noteID, existing+attachmentSnippet(noteID, a))
			}
			if err != nil {
				return errResult("attach_file: attachment %s was uploaded but inserting it into the note failed: %v", a.AttachmentID, err)
			}
			out["inserted"] = true
		}
	}
	return okJSON(out)
}

func (h *handlers) createFileNote(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	source := argString(req, "source")
	if source == "" {
		return errResult("'source' is required")
	}
	b, err := loadSource(ctx, h.files, source)
	if err != nil {
		return errResult("create_file_note: %v", err)
	}
	title := argString(req, "title")
	if title == "" {
		title = b.Name
	}
	typ := "file"
	if b.isImage() {
		typ = "image"
	}
	resp, err := h.c.CreateNote(ctx, CreateNoteRequest{
		ParentNoteID: argString(req, "parent_note_id"),
		Title:        title,
		Type:         typ,
		Mime:         b.Mime,
		Content:      "",
	})
	if err != nil {
		return errResult("create_file_note: %v", err)
	}
	id := resp.Note.NoteID
	if err := h.c.UpdateNoteContentBytes(ctx, id, b.Data); err != nil {
		if derr := h.c.DeleteNote(ctx, id); derr != nil {
			return errResult("create_file_note: upload failed (%v) and removing the empty note %s failed: %v", err, id, derr)
		}
		return errResult("create_file_note: upload failed: %v", err)
	}
	// Trilium uses this label as the download name of file and image notes.
	if _, err := h.c.CreateAttribute(ctx, Attribute{NoteID: id, Type: "label", Name: "originalFileName", Value: b.Name}); err != nil {
		return errResult("create_file_note: note %s created but its originalFileName label failed: %v", id, err)
	}
	out := map[string]any{
		"note_id":        id,
		"title":          resp.Note.Title,
		"type":           typ,
		"mime":           b.Mime,
		"size":           len(b.Data),
		"parent_note_id": resp.Branch.ParentNoteID,
		"branch_id":      resp.Branch.BranchID,
	}
	if b.LocalCopy != "" {
		out["local_copy"] = b.LocalCopy
	}
	return okJSON(out)
}

func (h *handlers) listAttachments(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	noteID := argString(req, "note_id")
	if noteID == "" {
		return errResult("'note_id' is required")
	}
	list, err := h.c.ListAttachments(ctx, noteID)
	if err != nil {
		return errResult("list_attachments failed: %v", err)
	}
	type item struct {
		AttachmentID string `json:"attachment_id"`
		Role         string `json:"role"`
		Mime         string `json:"mime"`
		Title        string `json:"title"`
		Size         int    `json:"size"`
		Reference    string `json:"reference"`
		Modified     string `json:"modified,omitempty"`
	}
	items := make([]item, 0, len(list))
	for i := range list {
		a := &list[i]
		items = append(items, item{a.AttachmentID, a.Role, a.Mime, a.Title, a.ContentLength, attachmentRef(noteID, a), a.DateModified})
	}
	return okJSON(map[string]any{"note_id": noteID, "count": len(items), "attachments": items})
}

var inlineImageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

func (h *handlers) getAttachment(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	attID := argString(req, "attachment_id")
	noteID := argString(req, "note_id")
	if (attID == "") == (noteID == "") {
		return errResult("give exactly one of 'attachment_id' or 'note_id'")
	}
	var data []byte
	var mimeType, name string
	meta := map[string]any{}
	if attID != "" {
		a, err := h.c.GetAttachment(ctx, attID)
		if err != nil {
			return errResult("get_attachment failed: %v", err)
		}
		if data, _, err = h.c.GetAttachmentContent(ctx, attID); err != nil {
			return errResult("get_attachment: content fetch failed: %v", err)
		}
		mimeType, name = a.Mime, a.Title
		meta["attachment_id"], meta["owner_id"], meta["role"] = a.AttachmentID, a.OwnerID, a.Role
	} else {
		n, err := h.c.GetNote(ctx, noteID)
		if err != nil {
			return errResult("get_attachment failed: %v", err)
		}
		if n.Type != "image" && n.Type != "file" {
			return errResult("note %s is a %s note, not an image or file note; use get_note for its text, or list_attachments for its files", noteID, n.Type)
		}
		if data, _, err = h.c.GetNoteContentBytes(ctx, noteID); err != nil {
			return errResult("get_attachment: content fetch failed: %v", err)
		}
		mimeType, name = n.Mime, n.Title
		for _, at := range n.Attributes {
			if at.Type == "label" && at.Name == "originalFileName" && at.Value != "" {
				name = at.Value
			}
		}
		meta["note_id"], meta["type"] = n.NoteID, n.Type
	}
	name = fileName(filepath.Base(name), mimeType)
	meta["mime"], meta["title"], meta["size"] = mimeType, name, len(data)

	if p := argString(req, "save_to"); p != "" {
		saved, err := saveTo(p, name, data)
		if err != nil {
			return errResult("get_attachment: save_to failed: %v", err)
		}
		meta["saved_to"] = saved
	}
	if inlineImageTypes[mimeType] && len(data) <= maxInlineImageBytes {
		res, err := okJSON(meta)
		if err != nil || res.IsError {
			return res, err
		}
		res.Content = append(res.Content, mcp.NewImageContent(base64.StdEncoding.EncodeToString(data), mimeType))
		return res, nil
	}
	if meta["saved_to"] == nil {
		local, err := saveCopy(h.files, "from-trilium", name, data)
		if err != nil {
			return errResult("get_attachment: could not save a local copy: %v", err)
		}
		meta["saved_to"] = local
	}
	meta["note"] = "not returned inline (type or size); open the saved file instead"
	return okJSON(meta)
}

// saveTo writes data to p, or into p if it is a folder, refusing to overwrite.
func saveTo(p, name string, data []byte) (string, error) {
	dest, err := localPath(p)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(dest); err == nil && st.IsDir() {
		dest = filepath.Join(dest, name)
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("%s already exists", dest)
		}
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return "", err
	}
	return dest, f.Close()
}

// --- automatic embedding ----------------------------------------------------

type embeddedFile struct {
	Source       string `json:"source"`
	AttachmentID string `json:"attachment_id"`
	Role         string `json:"role"`
	Mime         string `json:"mime"`
	Title        string `json:"title"`
	LocalCopy    string `json:"local_copy,omitempty"`
}

type embedFailure struct {
	Source string `json:"source"`
	Error  string `json:"error"`
}

type embedReport struct {
	Attachments []embeddedFile `json:"attachments,omitempty"`
	Errors      []embedFailure `json:"embed_errors,omitempty"`
}

func (r *embedReport) empty() bool { return len(r.Attachments) == 0 && len(r.Errors) == 0 }

// addTo copies the report into a tool's JSON result.
func (r *embedReport) addTo(out map[string]any) {
	if len(r.Attachments) > 0 {
		out["attachments"] = r.Attachments
	}
	if len(r.Errors) > 0 {
		out["embed_errors"] = r.Errors
	}
}

var (
	// Regions never rewritten: code samples may legitimately show paths.
	protectedRe = regexp.MustCompile(`(?is)<pre\b.*?</pre>|<code\b.*?</code>`)
	// ![alt](path) or ![alt](<path with spaces>), optional "title".
	mdImageRe = regexp.MustCompile(`!\[([^\]\n]*)\]\(\s*(?:<([^>\n]+)>|([^\s()]+))(?:\s+"[^"\n]*")?\s*\)`)
	// [text](path), not preceded by ! or a backslash.
	mdLinkRe = regexp.MustCompile(`(^|[^!\\])\[([^\]\n]+)\]\(\s*(?:<([^>\n]+)>|([^\s()]+))\s*\)`)
	// <img ... src="...">
	htmlImgRe = regexp.MustCompile(`(?is)(<img\b[^>]*?\ssrc\s*=\s*)("[^"]*"|'[^']*')`)
	// <a ... href="..." ...>
	htmlLinkRe = regexp.MustCompile(`(?is)<a\b[^>]*>`)
	hrefRe     = regexp.MustCompile(`(?is)(\shref\s*=\s*)("[^"]*"|'[^']*')`)
	classRe    = regexp.MustCompile(`(?is)\sclass\s*=`)
)

func unquoteAttr(q string) string { return html.UnescapeString(q[1 : len(q)-1]) }

// embeddable says whether a reference in note text should be uploaded:
// local paths always; web URLs only for images, and only with fetchRemote.
func embeddable(ref string, image, fetchRemote bool) bool {
	switch classifySource(ref) {
	case srcLocal:
		return true
	case srcRemote:
		return image && fetchRemote
	}
	return false
}

// hasEmbeddable is a cheap check so notes without file references cost no
// extra API calls.
func hasEmbeddable(content string, fetchRemote bool) bool {
	if !strings.ContainsAny(content, "/~") {
		return false
	}
	found := false
	forEachRef(content, func(ref string, image bool) {
		if embeddable(ref, image, fetchRemote) {
			found = true
		}
	})
	return found
}

func forEachRef(content string, fn func(ref string, image bool)) {
	for _, seg := range splitProtected(content) {
		if seg.protected {
			continue
		}
		for _, m := range mdImageRe.FindAllStringSubmatch(seg.text, -1) {
			fn(m[2]+m[3], true)
		}
		for _, m := range mdLinkRe.FindAllStringSubmatch(seg.text, -1) {
			fn(m[3]+m[4], false)
		}
		for _, m := range htmlImgRe.FindAllStringSubmatch(seg.text, -1) {
			fn(unquoteAttr(m[2]), true)
		}
		for _, tag := range htmlLinkRe.FindAllString(seg.text, -1) {
			if m := hrefRe.FindStringSubmatch(tag); m != nil {
				fn(unquoteAttr(m[2]), false)
			}
		}
	}
}

type segment struct {
	text      string
	protected bool
}

func splitProtected(s string) []segment {
	var out []segment
	last := 0
	for _, loc := range protectedRe.FindAllStringIndex(s, -1) {
		if loc[0] > last {
			out = append(out, segment{s[last:loc[0]], false})
		}
		out = append(out, segment{s[loc[0]:loc[1]], true})
		last = loc[1]
	}
	if last < len(s) {
		out = append(out, segment{s[last:], false})
	}
	return out
}

// embedLocalFiles uploads every embeddable file referenced in content as an
// attachment of noteID and returns the content with references rewritten to
// point at the attachments. A reference that fails stays as it was and is
// listed in the report; it never fails the whole call. Each distinct source
// is uploaded once.
func (h *handlers) embedLocalFiles(ctx context.Context, noteID, content string, fetchRemote bool) (string, embedReport) {
	var rep embedReport
	done := map[string]*Attachment{}
	failed := map[string]bool{}
	resolve := func(ref string) *Attachment {
		// The same file may be written several ways (/p, file:///p, ~/p,
		// %-encoded); key on the resolved path so it is uploaded once.
		key := sourceKey(ref)
		if a, ok := done[key]; ok {
			return a
		}
		if failed[key] {
			return nil
		}
		b, err := loadSource(ctx, h.files, ref)
		if err == nil {
			var a *Attachment
			if a, err = h.uploadBlob(ctx, noteID, b); err == nil {
				done[key] = a
				rep.Attachments = append(rep.Attachments, embeddedFile{ref, a.AttachmentID, a.Role, a.Mime, a.Title, b.LocalCopy})
				return a
			}
		}
		failed[key] = true
		rep.Errors = append(rep.Errors, embedFailure{ref, err.Error()})
		return nil
	}

	var sb strings.Builder
	for _, seg := range splitProtected(content) {
		if seg.protected {
			sb.WriteString(seg.text)
			continue
		}
		t := seg.text
		t = mdImageRe.ReplaceAllStringFunc(t, func(m string) string {
			sm := mdImageRe.FindStringSubmatch(m)
			ref := sm[2] + sm[3]
			if !embeddable(ref, true, fetchRemote) {
				return m
			}
			a := resolve(ref)
			if a == nil {
				return m
			}
			alt := sm[1]
			if alt == "" {
				alt = a.Title
			}
			return `<img src="` + html.EscapeString(attachmentRef(noteID, a)) + `" alt="` + html.EscapeString(alt) + `">`
		})
		t = mdLinkRe.ReplaceAllStringFunc(t, func(m string) string {
			sm := mdLinkRe.FindStringSubmatch(m)
			ref := sm[3] + sm[4]
			if !embeddable(ref, false, fetchRemote) {
				return m
			}
			a := resolve(ref)
			if a == nil {
				return m
			}
			return sm[1] + `<a class="reference-link" href="` + html.EscapeString(attachmentLinkHref(noteID, a.AttachmentID)) + `">` + sm[2] + `</a>`
		})
		t = htmlImgRe.ReplaceAllStringFunc(t, func(m string) string {
			sm := htmlImgRe.FindStringSubmatch(m)
			ref := unquoteAttr(sm[2])
			if !embeddable(ref, true, fetchRemote) {
				return m
			}
			a := resolve(ref)
			if a == nil {
				return m
			}
			return sm[1] + `"` + html.EscapeString(attachmentRef(noteID, a)) + `"`
		})
		t = htmlLinkRe.ReplaceAllStringFunc(t, func(tag string) string {
			sm := hrefRe.FindStringSubmatchIndex(tag)
			if sm == nil {
				return tag
			}
			ref := unquoteAttr(tag[sm[4]:sm[5]])
			if !embeddable(ref, false, fetchRemote) {
				return tag
			}
			a := resolve(ref)
			if a == nil {
				return tag
			}
			out := tag[:sm[4]] + `"` + html.EscapeString(attachmentLinkHref(noteID, a.AttachmentID)) + `"` + tag[sm[5]:]
			if !classRe.MatchString(out) {
				out = strings.Replace(out, "<a", `<a class="reference-link"`, 1)
			}
			return out
		})
		sb.WriteString(t)
	}
	return sb.String(), rep
}

// embedForNote runs embedLocalFiles if the note is a text note and the content
// references files. noteType may be "" to look it up (only when needed).
func (h *handlers) embedForNote(ctx context.Context, noteID, noteType, content string, fetchRemote bool) (string, embedReport, error) {
	if !hasEmbeddable(content, fetchRemote) {
		return content, embedReport{}, nil
	}
	if noteType == "" {
		n, err := h.c.GetNote(ctx, noteID)
		if err != nil {
			return content, embedReport{}, err
		}
		noteType = n.Type
	}
	if noteType != "text" {
		return content, embedReport{}, nil
	}
	out, rep := h.embedLocalFiles(ctx, noteID, content, fetchRemote)
	return out, rep, nil
}

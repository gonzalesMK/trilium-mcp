package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

var (
	pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")
	pdfBytes = []byte("%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF\n")
)

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeTrilium records calls and serves just enough ETAPI for the file tools.
type fakeTrilium struct {
	mu          sync.Mutex
	t           *testing.T
	noteType    string
	content     string            // current text content of note N
	attachments map[string][]byte // id -> uploaded bytes
	attMeta     map[string]Attachment
	created     []map[string]any // create-note bodies
	noteBytes   []byte           // binary content PUT on a created note
	attrs       []Attribute
	deleted     []string
	failPut     bool
	next        int
}

func newFake(t *testing.T) *fakeTrilium {
	return &fakeTrilium{t: t, noteType: "text", attachments: map[string][]byte{}, attMeta: map[string]Attachment{}}
}

func (f *fakeTrilium) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	p := r.URL.Path
	switch {
	case r.Method == "GET" && p == "/etapi/notes/N":
		_ = json.NewEncoder(w).Encode(Note{NoteID: "N", Title: "Note", Type: f.noteType, Mime: "text/html"})
	case r.Method == "GET" && p == "/etapi/notes/N/content":
		_, _ = w.Write([]byte(f.content))
	case r.Method == "PUT" && p == "/etapi/notes/N/content":
		if ct := r.Header.Get("Content-Type"); ct != "text/plain" {
			f.t.Errorf("note content PUT with %q", ct)
		}
		f.content = string(body)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "POST" && p == "/etapi/create-note":
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		f.created = append(f.created, m)
		f.content, _ = m["content"].(string)
		typ, _ := m["type"].(string)
		f.noteType = typ
		_, _ = w.Write([]byte(`{"note":{"noteId":"N","title":` + mustJSON(m["title"]) + `,"type":` + mustJSON(typ) + `},"branch":{"branchId":"root_N","noteId":"N","parentNoteId":"root"}}`))
	case r.Method == "POST" && p == "/etapi/attachments":
		var a Attachment
		_ = json.Unmarshal(body, &a)
		f.next++
		a.AttachmentID = "A" + string(rune('0'+f.next))
		f.attMeta[a.AttachmentID] = a
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(a)
	case r.Method == "PUT" && strings.HasPrefix(p, "/etapi/attachments/") && strings.HasSuffix(p, "/content"):
		if ct := r.Header.Get("Content-Type"); ct != "application/octet-stream" {
			f.t.Errorf("attachment content PUT with %q", ct)
		}
		if f.failPut {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		f.attachments[strings.Split(p, "/")[3]] = body
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "DELETE" && strings.HasPrefix(p, "/etapi/attachments/"):
		f.deleted = append(f.deleted, strings.Split(p, "/")[3])
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "POST" && p == "/etapi/attributes":
		var a Attribute
		_ = json.Unmarshal(body, &a)
		f.attrs = append(f.attrs, a)
		_, _ = w.Write([]byte(`{"attributeId":"X"}`))
	default:
		f.t.Errorf("unexpected call: %s %s", r.Method, p)
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func newFileHandlers(t *testing.T, f *fakeTrilium) *handlers {
	h := newHandlers(t, f.handler)
	h.files = fileConfig{filesDir: t.TempDir()}
	return h
}

// --- type checks ------------------------------------------------------------

func TestCheckType(t *testing.T) {
	cfg := fileConfig{}
	cases := []struct {
		name string
		data []byte
		want string // "" = refused
	}{
		{"a.png", pngBytes, "image/png"},
		{"no-extension", pngBytes, "image/png"},
		{"doc.pdf", pdfBytes, "application/pdf"},
		{"x.svg", []byte(`<?xml version="1.0"?><!-- c --><svg xmlns="http://www.w3.org/2000/svg"></svg>`), "image/svg+xml"},
		{".env", []byte("TRILIUM_TOKEN=secret\n"), ""},
		{"fake.png", []byte("#!/bin/sh\nrm -rf /\n"), ""},
		{"id_ed25519", []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n"), ""},
	}
	for _, c := range cases {
		got, err := checkType(cfg, c.data, c.name)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: accepted as %s, want refused", c.name, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

func TestCheckType_ExtraTypes(t *testing.T) {
	cfg := fileConfigFromEnv(func(k string) string {
		if k == "TRILIUM_MCP_EXTRA_FILE_TYPES" {
			return "application/vnd.openxmlformats-officedocument.wordprocessingml.document, text/plain"
		}
		return ""
	})
	zip := []byte("PK\x03\x04\x14\x00\x00\x00\x08\x00rest-of-zip")
	if m, err := checkType(cfg, zip, "report.docx"); err != nil || !strings.Contains(m, "wordprocessingml") {
		t.Errorf("docx: %q %v", m, err)
	}
	if _, err := checkType(fileConfig{}, zip, "report.docx"); err == nil {
		t.Error("docx should be refused without the opt-in")
	}
	if m, err := checkType(cfg, []byte("hello"), "notes.txt"); err != nil || m != "text/plain" {
		t.Errorf("txt opted in: %q %v", m, err)
	}
}

func TestFileName(t *testing.T) {
	cases := map[[2]string]string{
		{"shot.png", "image/png"}:          "shot.png",
		{"photo.JPEG", "image/jpeg"}:       "photo.JPEG",
		{"download", "application/pdf"}:    "download.pdf",
		{"a.txt", "image/png"}:             "a.txt.png",
		{"../../etc/x.png", "image/png"}:   "_.._etc_x.png",
		{"", "image/gif"}:                  "file.gif",
		{"my shot (1).png", "image/png"}:   "my shot _1_.png",
		{"weird\"<name>.png", "image/png"}: "weird_name_.png",
	}
	for in, want := range cases {
		if got := fileName(in[0], in[1]); got != want {
			t.Errorf("fileName(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func TestClassifySource(t *testing.T) {
	cases := map[string]sourceKind{
		"/home/u/a.png":         srcLocal,
		"~/a.png":               srcLocal,
		"file:///tmp/a.png":     srcLocal,
		"https://x.org/a.png":   srcRemote,
		"HTTP://x.org/a.png":    srcRemote,
		"//cdn.x.org/a.png":     srcNone,
		"api/attachments/A/img": srcNone,
		"#root/N":               srcNone,
		"a.png":                 srcNone,
		"data:image/png;base64": srcNone,
	}
	for in, want := range cases {
		if got := classifySource(in); got != want {
			t.Errorf("classifySource(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.16.0.1", "100.98.226.14", "169.254.169.254", "::1", "fd7a:115c:a1e0::1", "fe80::1", "0.0.0.0", "::ffff:127.0.0.1"} {
		if publicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s should not be public", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !publicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s should be public", s)
		}
	}
}

// --- loading ----------------------------------------------------------------

func TestLoadLocal(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "my shot.png", pngBytes)
	b, err := loadSource(context.Background(), fileConfig{}, p)
	if err != nil || b.Mime != "image/png" || b.Name != "my shot.png" {
		t.Fatalf("got %+v, %v", b, err)
	}
	// %-encoded and file:// forms resolve to the same file.
	for _, src := range []string{strings.ReplaceAll(p, " ", "%20"), "file://" + strings.ReplaceAll(p, " ", "%20")} {
		if _, err := loadSource(context.Background(), fileConfig{}, src); err != nil {
			t.Errorf("%s: %v", src, err)
		}
	}
	if _, err := loadSource(context.Background(), fileConfig{}, "relative.png"); err == nil {
		t.Error("relative path should be refused")
	}
	if _, err := loadSource(context.Background(), fileConfig{}, dir); err == nil {
		t.Error("directory should be refused")
	}
	big := writeFile(t, dir, "big.png", append(append([]byte{}, pngBytes...), make([]byte, 2<<20)...))
	if _, err := loadSource(context.Background(), fileConfig{maxBytes: 1 << 20}, big); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("oversized file: %v", err)
	}
}

func TestDownload(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/pic":
			_, _ = w.Write(pngBytes)
		case "/doc":
			w.Header().Set("Content-Disposition", `attachment; filename="../../Report.pdf"`)
			_, _ = w.Write(pdfBytes)
		case "/page":
			_, _ = w.Write([]byte("<html>not an image</html>"))
		case "/redirect":
			http.Redirect(w, r, "/pic", http.StatusFound)
		}
	}))
	defer srv.Close()
	ctx := context.Background()

	// Default: loopback refused, even though the URL is otherwise fine.
	if _, err := download(ctx, fileConfig{filesDir: t.TempDir()}, srv.URL+"/pic"); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("loopback download should be refused, got %v", err)
	}

	cfg := fileConfig{filesDir: t.TempDir(), allowPrivate: true}
	b, err := download(ctx, cfg, srv.URL+"/redirect")
	if err != nil {
		t.Fatal(err)
	}
	if b.Mime != "image/png" || b.Name != "pic.png" || gotAuth != "" {
		t.Errorf("got %+v auth=%q", b, gotAuth)
	}
	st, err := os.Stat(b.LocalCopy)
	if err != nil || st.Mode().Perm() != 0o600 || filepath.Dir(b.LocalCopy) != filepath.Join(cfg.filesDir, "downloads") {
		t.Errorf("local copy %s: %v %v", b.LocalCopy, st, err)
	}
	if b, err = download(ctx, cfg, srv.URL+"/doc"); err != nil || b.Name != "Report.pdf" {
		t.Errorf("pdf: %+v %v", b, err)
	}
	if _, err = download(ctx, cfg, srv.URL+"/page"); err == nil {
		t.Error("HTML page should be refused")
	}
	if _, err = download(ctx, cfg, "https://user:pw@example.com/a.png"); err == nil {
		t.Error("URL with credentials should be refused")
	}
}

// --- tools ------------------------------------------------------------------

func TestAttachFile_ImageInserted(t *testing.T) {
	f := newFake(t)
	f.content = "<p>hello</p>"
	h := newFileHandlers(t, f)
	p := writeFile(t, t.TempDir(), "shot.png", pngBytes)

	res, _ := h.attachFile(context.Background(), toolReq(map[string]any{"note_id": "N", "source": p}))
	if res.IsError {
		t.Fatal(resultText(t, res))
	}
	if string(f.attachments["A1"]) != string(pngBytes) {
		t.Error("uploaded bytes differ")
	}
	if m := f.attMeta["A1"]; m.Role != "image" || m.Mime != "image/png" || m.Title != "shot.png" || m.OwnerID != "N" {
		t.Errorf("attachment meta %+v", m)
	}
	want := `<p>hello</p><figure class="image"><img src="api/attachments/A1/image/shot.png" alt="shot.png"></figure>`
	if f.content != want {
		t.Errorf("content = %s", f.content)
	}
}

func TestAttachFile_PDFLinkAndNoInsert(t *testing.T) {
	f := newFake(t)
	h := newFileHandlers(t, f)
	p := writeFile(t, t.TempDir(), "paper.pdf", pdfBytes)
	res, _ := h.attachFile(context.Background(), toolReq(map[string]any{"note_id": "N", "source": p, "title": "My paper"}))
	if res.IsError {
		t.Fatal(resultText(t, res))
	}
	if !strings.Contains(f.content, `<a class="reference-link" href="#root/N?viewMode=attachments&amp;attachmentId=A1">My paper.pdf</a>`) {
		t.Errorf("content = %s", f.content)
	}
	f.content = ""
	res, _ = h.attachFile(context.Background(), toolReq(map[string]any{"note_id": "N", "source": p, "insert": false}))
	if res.IsError || f.content != "" {
		t.Errorf("insert=false changed content: %q %s", f.content, resultText(t, res))
	}
}

func TestAttachFile_UploadFailureRemovesAttachment(t *testing.T) {
	f := newFake(t)
	f.failPut = true
	h := newFileHandlers(t, f)
	p := writeFile(t, t.TempDir(), "shot.png", pngBytes)
	res, _ := h.attachFile(context.Background(), toolReq(map[string]any{"note_id": "N", "source": p}))
	if !res.IsError || len(f.deleted) != 1 || f.deleted[0] != "A1" {
		t.Errorf("isError=%v deleted=%v", res.IsError, f.deleted)
	}
}

func TestAttachFile_RefusesSecrets(t *testing.T) {
	f := newFake(t)
	h := newFileHandlers(t, f)
	p := writeFile(t, t.TempDir(), ".env", []byte("TRILIUM_TOKEN=abc\n"))
	res, _ := h.attachFile(context.Background(), toolReq(map[string]any{"note_id": "N", "source": p}))
	if !res.IsError || len(f.attMeta) != 0 {
		t.Errorf(".env must not be uploaded: %s", resultText(t, res))
	}
}

func TestCreateFileNote(t *testing.T) {
	f := newFake(t)
	h := newHandlers(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && r.URL.Path == "/etapi/notes/N/content" {
			if r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Errorf("binary note content sent as %q", r.Header.Get("Content-Type"))
			}
			f.noteBytes, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		f.handler(w, r)
	})
	h.files = fileConfig{filesDir: t.TempDir()}
	p := writeFile(t, t.TempDir(), "doc.pdf", pdfBytes)
	res, _ := h.createFileNote(context.Background(), toolReq(map[string]any{"source": p, "parent_note_id": "P"}))
	if res.IsError {
		t.Fatal(resultText(t, res))
	}
	c := f.created[0]
	if c["type"] != "file" || c["mime"] != "application/pdf" || c["title"] != "doc.pdf" || c["parentNoteId"] != "P" {
		t.Errorf("create body %v", c)
	}
	if string(f.noteBytes) != string(pdfBytes) {
		t.Error("note bytes differ")
	}
	if len(f.attrs) != 1 || f.attrs[0].Name != "originalFileName" || f.attrs[0].Value != "doc.pdf" {
		t.Errorf("attrs %+v", f.attrs)
	}
}

func TestGetAttachment_InlineImageAndSavedPDF(t *testing.T) {
	h := newHandlers(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/etapi/attachments/IMG":
			_, _ = w.Write([]byte(`{"attachmentId":"IMG","ownerId":"N","role":"image","mime":"image/png","title":"shot.png"}`))
		case "/etapi/attachments/IMG/content":
			_, _ = w.Write(pngBytes)
		case "/etapi/notes/F":
			_, _ = w.Write([]byte(`{"noteId":"F","title":"Paper","type":"file","mime":"application/pdf","attributes":[{"type":"label","name":"originalFileName","value":"paper.pdf"}]}`))
		case "/etapi/notes/F/content":
			_, _ = w.Write(pdfBytes)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	h.files = fileConfig{filesDir: t.TempDir()}

	res, _ := h.getAttachment(context.Background(), toolReq(map[string]any{"attachment_id": "IMG"}))
	if res.IsError || len(res.Content) != 2 {
		t.Fatalf("image result: %+v", res)
	}
	if img, ok := res.Content[1].(mcp.ImageContent); !ok || img.MIMEType != "image/png" {
		t.Errorf("second block %+v", res.Content[1])
	}

	saveDir := t.TempDir()
	res, _ = h.getAttachment(context.Background(), toolReq(map[string]any{"note_id": "F", "save_to": saveDir}))
	if res.IsError {
		t.Fatal(resultText(t, res))
	}
	got, err := os.ReadFile(filepath.Join(saveDir, "paper.pdf"))
	if err != nil || string(got) != string(pdfBytes) {
		t.Errorf("saved pdf: %v", err)
	}
	// Never overwrites.
	res, _ = h.getAttachment(context.Background(), toolReq(map[string]any{"note_id": "F", "save_to": filepath.Join(saveDir, "paper.pdf")}))
	if !res.IsError {
		t.Error("save_to over an existing file should fail")
	}
	res, _ = h.getAttachment(context.Background(), toolReq(map[string]any{}))
	if !res.IsError {
		t.Error("no id should fail")
	}
}

func TestGetNote_BinaryContentOmitted(t *testing.T) {
	h := newHandlers(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/etapi/notes/I" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"noteId":"I","title":"pic","type":"image","mime":"image/png"}`))
	})
	res, _ := h.getNote(context.Background(), toolReq(map[string]any{"note_id": "I", "include_content": true}))
	if res.IsError || !strings.Contains(resultText(t, res), "content_omitted") {
		t.Errorf("got %s", resultText(t, res))
	}
}

// --- automatic embedding ----------------------------------------------------

func TestEmbedLocalFiles(t *testing.T) {
	f := newFake(t)
	h := newFileHandlers(t, f)
	dir := t.TempDir()
	png := writeFile(t, dir, "shot.png", pngBytes)
	pdf := writeFile(t, dir, "paper.pdf", pdfBytes)
	spaced := writeFile(t, dir, "with space.png", pngBytes)
	missing := filepath.Join(dir, "missing.png")

	in := `<p>![diagram](` + png + `) and again <img src="` + png + `" width="50"></p>` +
		`<p>See [the paper](` + pdf + `) or <a href="file://` + pdf + `" class="x">here</a>.</p>` +
		`<p>![](<` + spaced + `>) <img src='` + missing + `'> <img src="https://example.com/a.png"> <a href="https://example.com">web</a></p>` +
		`<pre>![keep](` + png + `)</pre><code>` + png + `</code>`

	out, rep := h.embedLocalFiles(context.Background(), "N", in, false)

	// One upload per distinct file: png, pdf, spaced png.
	if len(f.attMeta) != 3 || len(rep.Attachments) != 3 {
		t.Errorf("uploads=%d report=%+v", len(f.attMeta), rep.Attachments)
	}
	if len(rep.Errors) != 1 || rep.Errors[0].Source != missing {
		t.Errorf("errors=%+v", rep.Errors)
	}
	for _, want := range []string{
		`<img src="api/attachments/A1/image/shot.png" alt="diagram">`,
		`<img src="api/attachments/A1/image/shot.png" width="50">`,
		`<a class="reference-link" href="#root/N?viewMode=attachments&amp;attachmentId=A3">the paper</a>`,
		`<a href="#root/N?viewMode=attachments&amp;attachmentId=A3" class="x">here</a>`,
		`<img src="api/attachments/A2/image/with%20space.png" alt="with space.png">`,
		`<img src='` + missing + `'>`,
		`<img src="https://example.com/a.png">`,
		`<a href="https://example.com">web</a>`,
		`<pre>![keep](` + png + `)</pre><code>` + png + `</code>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %s\n--- got:\n%s", want, out)
		}
	}
}

func TestEmbed_FetchRemote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(pngBytes) }))
	defer srv.Close()
	f := newFake(t)
	h := newFileHandlers(t, f)
	h.files.allowPrivate = true
	out, rep := h.embedLocalFiles(context.Background(), "N", `<img src="`+srv.URL+`/logo">`, true)
	if len(rep.Attachments) != 1 || rep.Attachments[0].LocalCopy == "" || !strings.Contains(out, "api/attachments/A1/image/logo.png") {
		t.Errorf("out=%s rep=%+v", out, rep)
	}
}

func TestCreateNote_AutoEmbeds(t *testing.T) {
	f := newFake(t)
	h := newFileHandlers(t, f)
	png := writeFile(t, t.TempDir(), "shot.png", pngBytes)
	res, _ := h.createNote(context.Background(), toolReq(map[string]any{
		"title": "T", "content": `<p>Look: <img src="` + png + `"></p>`,
	}))
	if res.IsError {
		t.Fatal(resultText(t, res))
	}
	if f.content != `<p>Look: <img src="api/attachments/A1/image/shot.png"></p>` {
		t.Errorf("content = %s", f.content)
	}
	if !strings.Contains(resultText(t, res), `"attachment_id": "A1"`) {
		t.Errorf("result = %s", resultText(t, res))
	}
}

func TestAppendContent_AutoEmbeds(t *testing.T) {
	f := newFake(t)
	f.content = "<p>old</p>"
	h := newFileHandlers(t, f)
	pdf := writeFile(t, t.TempDir(), "a.pdf", pdfBytes)
	res, _ := h.appendContent(context.Background(), toolReq(map[string]any{"note_id": "N", "content": `[doc](` + pdf + `)`}))
	if res.IsError {
		t.Fatal(resultText(t, res))
	}
	if f.content != "<p>old</p>\n\n"+`<a class="reference-link" href="#root/N?viewMode=attachments&amp;attachmentId=A1">doc</a>` {
		t.Errorf("content = %s", f.content)
	}
}

func TestUpdateNote_CodeNoteNotEmbedded(t *testing.T) {
	f := newFake(t)
	f.noteType = "code"
	h := newFileHandlers(t, f)
	png := writeFile(t, t.TempDir(), "shot.png", pngBytes)
	content := `![x](` + png + `)`
	res, _ := h.updateNote(context.Background(), toolReq(map[string]any{"note_id": "N", "content": content}))
	if res.IsError || f.content != content || len(f.attMeta) != 0 {
		t.Errorf("code note should be left alone: %q %s", f.content, resultText(t, res))
	}
}

func TestHasEmbeddable(t *testing.T) {
	if hasEmbeddable(`<p>plain</p><img src="api/attachments/A/image/x.png"><a href="https://x.org">x</a>`, true) {
		t.Error("nothing local here")
	}
	if hasEmbeddable(`<img src="https://x.org/a.png">`, false) {
		t.Error("remote image without fetch_remote")
	}
	if !hasEmbeddable(`<img src="https://x.org/a.png">`, true) || !hasEmbeddable(`![](~/a.png)`, false) {
		t.Error("should find embeddable refs")
	}
}

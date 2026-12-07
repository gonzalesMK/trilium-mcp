package main

// Loading files for upload: from a local path or from a web URL.
//
// Safety rules, all enforced here so every tool gets them:
//   - Only an allowlist of file types is accepted (images and PDF by default,
//     more via TRILIUM_MCP_EXTRA_FILE_TYPES), judged by the file's content, not
//     just its name. A stray path to .env, an SSH key or a shell script is
//     refused rather than copied into Trilium.
//   - Files are capped at TRILIUM_MCP_MAX_FILE_MB (default 25).
//   - Web downloads use a separate HTTP client that never sends the Trilium
//     token, ignores proxy settings, follows at most 5 redirects, and refuses
//     to connect to loopback, private, link-local, CGNAT (Tailscale) or other
//     non-public addresses unless TRILIUM_MCP_ALLOW_PRIVATE_URLS is set. The
//     address check runs on every connection, so redirects and DNS tricks
//     cannot get around it.
//   - Each download is kept as a local copy (mode 0600) in
//     <files dir>/downloads; files fetched from Trilium go to
//     <files dir>/from-trilium. The files dir is TRILIUM_MCP_FILES_DIR,
//     default ~/.cache/trilium-mcp.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultMaxFileMB = 25
	// Images returned to the model inline are capped well below the ~5 MB
	// limit model APIs put on one image (base64 adds a third on top).
	maxInlineImageBytes = 3_500_000
)

// fileConfig holds the upload/download settings. The zero value is usable:
// every field falls back to its default.
type fileConfig struct {
	maxBytes     int64
	filesDir     string
	extraTypes   map[string]bool
	allowPrivate bool
	httpTimeout  time.Duration
}

func fileConfigFromEnv(getenv func(string) string) fileConfig {
	cfg := fileConfig{}
	if v := strings.TrimSpace(getenv("TRILIUM_MCP_MAX_FILE_MB")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.maxBytes = int64(n) << 20
		}
	}
	cfg.filesDir = strings.TrimSpace(getenv("TRILIUM_MCP_FILES_DIR"))
	if v := strings.TrimSpace(getenv("TRILIUM_MCP_EXTRA_FILE_TYPES")); v != "" {
		cfg.extraTypes = map[string]bool{}
		for _, t := range strings.Split(v, ",") {
			if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
				cfg.extraTypes[t] = true
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(getenv("TRILIUM_MCP_ALLOW_PRIVATE_URLS"))) {
	case "1", "true", "yes", "on":
		cfg.allowPrivate = true
	}
	return cfg
}

func (c fileConfig) max() int64 {
	if c.maxBytes > 0 {
		return c.maxBytes
	}
	return defaultMaxFileMB << 20
}

// dir returns <files dir>/<sub>, creating it with mode 0700. The files dir
// is TRILIUM_MCP_FILES_DIR, default ~/.cache/trilium-mcp.
func (c fileConfig) dir(sub string) (string, error) {
	base := c.filesDir
	if base == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("no cache directory available (set TRILIUM_MCP_FILES_DIR): %w", err)
		}
		base = filepath.Join(cache, "trilium-mcp")
	}
	d := filepath.Join(base, sub)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return "", err
	}
	return d, nil
}

// blob is a loaded file, ready to upload.
type blob struct {
	Data      []byte
	Mime      string
	Name      string // file name used as the attachment / note title
	Source    string // what the caller passed in
	LocalCopy string // for downloads: where the local copy was saved
}

func (b *blob) isImage() bool { return strings.HasPrefix(b.Mime, "image/") }

// role is the Trilium attachment role: images are shown inline, the rest are
// downloadable files.
func (b *blob) role() string {
	if b.isImage() {
		return "image"
	}
	return "file"
}

var builtinTypes = map[string]string{
	"image/png":       ".png",
	"image/jpeg":      ".jpg",
	"image/gif":       ".gif",
	"image/webp":      ".webp",
	"image/bmp":       ".bmp",
	"image/svg+xml":   ".svg",
	"image/avif":      ".avif",
	"image/x-icon":    ".ico",
	"application/pdf": ".pdf",
}

// sourceKind classifies a reference found in a tool argument or note text.
type sourceKind int

const (
	srcNone sourceKind = iota
	srcLocal
	srcRemote
)

func classifySource(s string) sourceKind {
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		return srcRemote
	case strings.HasPrefix(lower, "file://"), strings.HasPrefix(s, "~/"):
		return srcLocal
	case strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//"):
		return srcLocal
	}
	return srcNone
}

// localPath turns "/abs", "~/rel" or "file:///abs" into an absolute path.
func localPath(s string) (string, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", fmt.Errorf("bad file URL: %w", err)
		}
		if u.Host != "" && u.Host != "localhost" {
			return "", fmt.Errorf("file URL must point to this machine, got host %q", u.Host)
		}
		s = u.Path
	}
	if strings.HasPrefix(s, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		s = filepath.Join(home, s[2:])
	}
	if !filepath.IsAbs(s) {
		return "", fmt.Errorf("path must be absolute (or start with ~/): %q", s)
	}
	return filepath.Clean(s), nil
}

// sourceKey identifies the file a reference points to, for de-duplication.
func sourceKey(ref string) string {
	if classifySource(ref) != srcLocal {
		return strings.TrimSpace(ref)
	}
	p, err := localPath(ref)
	if err != nil {
		return ref
	}
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		if dec, derr := url.PathUnescape(p); derr == nil {
			return dec
		}
	}
	return p
}

// loadSource reads a local path or downloads a URL, then checks its type.
func loadSource(ctx context.Context, cfg fileConfig, source string) (*blob, error) {
	switch classifySource(source) {
	case srcLocal:
		return loadLocal(cfg, source)
	case srcRemote:
		return download(ctx, cfg, source)
	}
	return nil, fmt.Errorf("source must be an absolute path, a ~/ path, a file:// URL or an http(s) URL, got %q", source)
}

func loadLocal(cfg fileConfig, source string) (*blob, error) {
	p, err := localPath(source)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		// Paths copied from URLs or markdown may be %-encoded ("my%20shot.png").
		if dec, derr := url.PathUnescape(p); derr == nil && dec != p {
			if st2, err2 := os.Stat(dec); err2 == nil {
				p, st, err = dec, st2, nil
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	if st.Size() > cfg.max() {
		return nil, fmt.Errorf("%s is %s, over the %s limit (TRILIUM_MCP_MAX_FILE_MB)", p, humanBytes(st.Size()), humanBytes(cfg.max()))
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, cfg.max()+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > cfg.max() {
		return nil, fmt.Errorf("%s grew past the %s limit while reading", p, humanBytes(cfg.max()))
	}
	m, err := checkType(cfg, data, filepath.Base(p))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return &blob{Data: data, Mime: m, Name: fileName(filepath.Base(p), m), Source: source}, nil
}

// checkType sniffs data and returns its MIME type if it is allowed.
func checkType(cfg fileConfig, data []byte, name string) (string, error) {
	m := sniffMime(data)
	if _, ok := builtinTypes[m]; ok {
		return m, nil
	}
	if cfg.extraTypes[m] {
		return m, nil
	}
	// Formats the sniffer can't tell apart (e.g. .docx is "application/zip")
	// may be allowed by extension, but only if the user opted that type in
	// and the content looks binary or zip-like, not like plain text.
	if byExt := extMime(name); byExt != "" && cfg.extraTypes[byExt] {
		if m == "application/zip" || m == "application/octet-stream" || m == byExt {
			return byExt, nil
		}
	}
	return "", fmt.Errorf("file type %s is not allowed (allowed: images, PDF, plus TRILIUM_MCP_EXTRA_FILE_TYPES)", m)
}

func extMime(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ext == "" {
		return ""
	}
	t := mime.TypeByExtension(ext)
	if i := strings.IndexByte(t, ';'); i >= 0 {
		t = t[:i]
	}
	return strings.TrimSpace(t)
}

var svgRe = regexp.MustCompile(`(?is)^\s*(<\?xml[^>]*>\s*)?(<!--.*?-->\s*|<!DOCTYPE[^>]*>\s*)*<svg[\s>]`)

func sniffMime(data []byte) string {
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "avif", "avis":
			return "image/avif"
		}
	}
	head := data
	if len(head) > 4096 {
		head = head[:4096]
	}
	head = bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))
	if svgRe.Match(head) {
		return "image/svg+xml"
	}
	m := http.DetectContentType(data)
	if i := strings.IndexByte(m, ';'); i >= 0 {
		m = m[:i]
	}
	if m == "image/vnd.microsoft.icon" {
		m = "image/x-icon"
	}
	return strings.TrimSpace(m)
}

var unsafeNameChars = regexp.MustCompile(`[^\p{L}\p{N}._ -]+`)

// fileName makes a clean file name with an extension that matches m.
func fileName(name, m string) string {
	name = strings.TrimSpace(unsafeNameChars.ReplaceAllString(name, "_"))
	name = strings.Trim(name, ". ")
	if len(name) > 120 {
		ext := path.Ext(name)
		if len(ext) > 10 {
			ext = ""
		}
		name = name[:120-len(ext)] + ext
	}
	want := builtinTypes[m]
	if want == "" {
		if exts, _ := mime.ExtensionsByType(m); len(exts) > 0 {
			want = exts[0]
		}
	}
	if name == "" {
		name = "file"
	}
	if want != "" {
		ext := strings.ToLower(path.Ext(name))
		same := ext == want || (want == ".jpg" && ext == ".jpeg")
		if !same {
			name += want
		}
	}
	return name
}

// --- web downloads ----------------------------------------------------------

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func publicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() &&
		!ip.IsLinkLocalUnicast() && !cgnat.Contains(ip)
}

func (c fileConfig) downloadClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if !c.allowPrivate {
		dialer.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return err
			}
			if !publicAddr(ip) {
				return fmt.Errorf("refusing to download from non-public address %s (set TRILIUM_MCP_ALLOW_PRIVATE_URLS=1 to allow)", ip)
			}
			return nil
		}
	}
	timeout := c.httpTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 nil, // connect directly so the address check sees the real target
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}

func download(ctx context.Context, cfg fileConfig, rawURL string) (*blob, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("bad URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("only http(s) URLs can be downloaded")
	}
	if u.User != nil {
		return nil, fmt.Errorf("URLs with embedded credentials are not allowed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", serverName+"/"+serverVersion)
	resp, err := cfg.downloadClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > cfg.max() {
		return nil, fmt.Errorf("download is %s, over the %s limit (TRILIUM_MCP_MAX_FILE_MB)", humanBytes(resp.ContentLength), humanBytes(cfg.max()))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, cfg.max()+1))
	if err != nil {
		return nil, fmt.Errorf("download failed: %w", err)
	}
	if int64(len(data)) > cfg.max() {
		return nil, fmt.Errorf("download is over the %s limit (TRILIUM_MCP_MAX_FILE_MB)", humanBytes(cfg.max()))
	}

	name := ""
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil {
		name = filepath.Base(params["filename"])
	}
	if name == "" || name == "." || name == "/" {
		name = path.Base(resp.Request.URL.Path)
	}
	if name == "" || name == "." || name == "/" {
		name = "download"
	}
	m, err := checkType(cfg, data, name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rawURL, err)
	}
	b := &blob{Data: data, Mime: m, Name: fileName(name, m), Source: rawURL}

	local, err := saveCopy(cfg, "downloads", b.Name, data)
	if err != nil {
		return nil, fmt.Errorf("could not save local copy: %w", err)
	}
	b.LocalCopy = local
	return b, nil
}

// saveCopy writes data into <files dir>/<sub> under
// a content-hash-prefixed name, so the same file is stored once. Mode 0600.
func saveCopy(cfg fileConfig, sub, name string, data []byte) (string, error) {
	dir, err := cfg.dir(sub)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	p := filepath.Join(dir, hex.EncodeToString(sum[:])[:16]+"-"+name)
	if st, err := os.Stat(p); err == nil && st.Size() == int64(len(data)) {
		return p, nil
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return "", err
	}
	return p, nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

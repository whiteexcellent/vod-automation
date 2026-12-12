package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
)

const (
	adminShellMaxFiles = 256
	adminShellMaxFile  = 16 << 20
	adminShellMaxTotal = 32 << 20
)

// AdminStartupPolicy is the already verified local startup decision. It does
// not open verifier storage or infer enrollment from missing configuration.
// Exactly one of AuthRequired or LegacyLocal must be explicitly selected.
type AdminStartupPolicy struct {
	Mode         string
	Origin       string
	AuthRequired bool
	LegacyLocal  bool
	Manager      *adminauth.Manager
	PublicShell  http.Handler
	PublicPaths  []string
}

// NewAdminStartupGate turns an explicit, already verified startup decision
// into the outer management gate. Storage identity and native ACL checks must
// happen before this call; this function deliberately cannot verify them.
func NewAdminStartupGate(c AdminStartupPolicy) (*AdminGate, error) {
	if c.AuthRequired == c.LegacyLocal {
		return nil, adminauth.ErrInvalid
	}
	var enrollment AdminEnrollmentProof
	configured := false
	if c.AuthRequired {
		if c.Manager == nil {
			return nil, adminauth.ErrUnavailable
		}
		enrollment, configured = EnrollmentRequired, true
	} else {
		if c.Mode != "pc" || c.Manager != nil || c.PublicShell != nil || len(c.PublicPaths) != 0 {
			return nil, adminauth.ErrUnavailable
		}
		enrollment = EnrollmentLegacyLocal
	}
	g := NewAdminGate(AdminGateConfig{
		Mode: c.Mode, Enrollment: enrollment, AuthConfigured: configured,
		Origin: c.Origin, Manager: c.Manager, PublicShell: c.PublicShell, PublicPaths: c.PublicPaths,
	})
	if g == nil || g.state == adminGateBlocked {
		return nil, adminauth.ErrUnavailable
	}
	return g, nil
}

type adminShellFile struct {
	name, contentType string
	data              []byte
	modified          time.Time
}

// AdminAuthUnavailableShell is the deliberately small pre-login response
// when an independently trusted auth-aware Studio snapshot is not enabled.
// It avoids serving any unreviewed Studio application by default.
func AdminAuthUnavailableShell() (http.Handler, []string) {
	const page = "<!doctype html><html lang=\"en\"><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width,initial-scale=1\"><title>VOD Studio authentication</title><main><h1>Authenticated management is enabled</h1><p>The browser login interface is not available in this startup configuration. A reviewed Studio bundle must be explicitly pinned. Management APIs require an authenticated session and CSRF header.</p></main></html>"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r == nil || r.URL == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			r.URL.Path != "/" || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(page)))
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, page)
		}
	})
	return handler, []string{"/"}
}

// AdminStaticShell snapshots only exact reviewed build paths into memory.
// No directory listing, SPA fallback, nested path, dynamic route, or symlink
// is exposed before login. The shell is public so it can display the login UI;
// every API and media path remains behind AdminGate.
func AdminStaticShell(web fs.FS) (http.Handler, []string, error) {
	if web == nil {
		return nil, nil, adminauth.ErrInvalid
	}
	entries, err := fs.ReadDir(web, ".")
	if err != nil {
		return nil, nil, adminauth.ErrInvalid
	}
	root := make(map[string]fs.DirEntry, len(entries))
	for _, entry := range entries {
		root[entry.Name()] = entry
	}
	index, ok := root["index.html"]
	if !ok || entryIsSymlink(index) || !index.Type().IsRegular() {
		return nil, nil, adminauth.ErrInvalid
	}
	files := make(map[string]adminShellFile)
	paths := []string{"/", "/index.html"}
	var total int64
	add := func(urlPath, fsPath string, entry fs.DirEntry) error {
		if entry == nil || entryIsSymlink(entry) || !entry.Type().IsRegular() {
			return adminauth.ErrInvalid
		}
		f, e := web.Open(fsPath)
		if e != nil {
			return adminauth.ErrInvalid
		}
		defer f.Close()
		before, e := f.Stat()
		if e != nil || !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > adminShellMaxFile {
			return adminauth.ErrInvalid
		}
		raw, e := io.ReadAll(io.LimitReader(f, adminShellMaxFile+1))
		if e != nil || int64(len(raw)) != before.Size() || len(raw) > adminShellMaxFile {
			return adminauth.ErrInvalid
		}
		after, e := f.Stat()
		if e != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return adminauth.ErrInvalid
		}
		total += int64(len(raw))
		if total > adminShellMaxTotal {
			return adminauth.ErrInvalid
		}
		contentType := mime.TypeByExtension(path.Ext(fsPath))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		if strings.HasPrefix(contentType, "text/") && !strings.Contains(contentType, "charset=") {
			contentType += "; charset=utf-8"
		}
		files[urlPath] = adminShellFile{name: path.Base(fsPath), contentType: contentType, data: raw, modified: before.ModTime()}
		return nil
	}
	if err = add("/index.html", "index.html", index); err != nil {
		return nil, nil, err
	}
	if favicon, exists := root["favicon.ico"]; exists {
		if err = add("/favicon.ico", "favicon.ico", favicon); err != nil {
			return nil, nil, err
		}
		paths = append(paths, "/favicon.ico")
	}
	if assetsDir, exists := root["assets"]; exists {
		if entryIsSymlink(assetsDir) || !assetsDir.IsDir() {
			return nil, nil, adminauth.ErrInvalid
		}
		assets, e := fs.ReadDir(web, "assets")
		if e != nil || len(assets) > adminShellMaxFiles {
			return nil, nil, adminauth.ErrInvalid
		}
		for _, entry := range assets {
			if entryIsSymlink(entry) {
				return nil, nil, adminauth.ErrInvalid
			}
			if entry.IsDir() {
				continue
			}
			urlPath := "/assets/" + entry.Name()
			if !adminPublicPath(urlPath) {
				continue
			}
			if err = add(urlPath, "assets/"+entry.Name(), entry); err != nil {
				return nil, nil, err
			}
			paths = append(paths, urlPath)
		}
	}
	if len(paths) > adminShellMaxFiles {
		return nil, nil, adminauth.ErrInvalid
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r == nil || r.URL == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			r.URL.RawQuery != "" || r.URL.ForceQuery || !adminCanonicalPath(r.URL.Path, r.URL.RawPath) {
			http.NotFound(w, r)
			return
		}
		key := r.URL.Path
		if key == "/" {
			key = "/index.html"
		}
		file, exists := files[key]
		if !exists {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", file.contentType)
		http.ServeContent(w, r, file.name, file.modified, bytes.NewReader(file.data))
	})
	return handler, paths, nil
}

func entryIsSymlink(entry fs.DirEntry) bool {
	return entry == nil || entry.Type()&fs.ModeSymlink != 0
}

var (
	adminStudioPinPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	adminStudioAsset      = regexp.MustCompile(`^index-[A-Za-z0-9_-]{6,64}\.(js|css|woff2?|png|svg|webp|ico)$`)
	adminStudioWorker     = regexp.MustCompile(`^admin-media-worker-[0-9a-f]{16}\.js$`)
	adminStudioIndexTag   = regexp.MustCompile(`^(?:<script type="module" crossorigin src="/assets/(index-[A-Za-z0-9_-]{6,64}\.js)"></script>|<link rel="(?:modulepreload|stylesheet)" crossorigin href="/assets/(index-[A-Za-z0-9_-]{6,64}\.(?:js|css))">)$`)
	// Match generated file names in Vite JS/CSS dependency URLs, not arbitrary
	// strings containing a filename as a substring.
	adminStudioReference = regexp.MustCompile(`(?:index-[A-Za-z0-9_-]{6,64}|admin-media-worker-[0-9a-f]{16})\.(?:js|css|woff2?|png|svg|webp|ico)`)
)

// ValidAdminStudioPin accepts only an explicit canonical SHA-256 pin.
func ValidAdminStudioPin(pin string) bool { return adminStudioPinPattern.MatchString(pin) }

// AdminPinnedStudioShell serves a single bounded immutable snapshot, never
// reopens files during requests, and never grants access to management APIs.
// The operator must independently trust/review the auth-aware build. The pin
// is SHA256 of the concatenation, in ascending bytewise relative-path order,
// of lowercase hex SHA256(raw file bytes), two ASCII spaces, relative path
// from web/dist (forward slash), and LF. No BOM, normalization or directory
// records. This matches the existing distribution checksum line format but
// covers exactly the strict web/dist inventory (including index.html).
//
// The caller must use a rooted filesystem with Lstat support, reject aliased
// root paths and verify the native auth store before using this handler.
// The structure/reference checks reject stale or unexpected build entries;
// they are not a source review, signature, or proof of browser behavior.
func AdminPinnedStudioShell(web fs.ReadLinkFS, pin string) (http.Handler, []string, error) {
	if web == nil || !ValidAdminStudioPin(pin) {
		return nil, nil, adminauth.ErrInvalid
	}
	bad := func() (http.Handler, []string, error) { return nil, nil, adminauth.ErrInvalid }
	top, err := adminStudioDir(web, ".", 2)
	if err != nil || len(top) != 2 || top[0] != "assets" || top[1] != "index.html" {
		return bad()
	}
	names, err := adminStudioDir(web, "assets", adminShellMaxFiles-2)
	if err != nil || len(names) < 2 {
		return bad()
	}
	files := make(map[string]adminShellFile, len(names)+1)
	seen := make(map[string]bool, len(names))
	worker := ""
	var total int64
	read := func(rel string) bool {
		file, err := adminStudioRead(web, rel)
		if err != nil {
			return false
		}
		total += int64(len(file.data))
		if total > adminShellMaxTotal {
			return false
		}
		files[rel] = file
		return true
	}
	if !read("index.html") {
		return bad()
	}
	for _, name := range names {
		lower := strings.ToLower(name)
		rel := "assets/" + name
		if seen[lower] || !adminPublicPath("/"+rel) {
			return bad()
		}
		seen[lower] = true
		switch {
		case adminStudioWorker.MatchString(name):
			if worker != "" {
				return bad()
			}
			worker = rel
		case adminStudioAsset.MatchString(name):
		default:
			return bad()
		}
		if !read(rel) {
			return bad()
		}
	}
	if worker == "" {
		return bad()
	}
	// Check inventory once more before hashing the actual captured bytes.
	// A concurrent replacement cannot introduce unpinned response bytes.
	topAfter, err := adminStudioDir(web, ".", 2)
	if err != nil || strings.Join(top, "\n") != strings.Join(topAfter, "\n") {
		return bad()
	}
	namesAfter, err := adminStudioDir(web, "assets", adminShellMaxFiles-2)
	if err != nil || strings.Join(names, "\n") != strings.Join(namesAfter, "\n") {
		return bad()
	}
	rels := make([]string, 0, len(files))
	for rel := range files {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	digest := sha256.New()
	paths := []string{"/"}
	for _, rel := range rels {
		sum := sha256.Sum256(files[rel].data)
		_, _ = fmt.Fprintf(digest, "%x  %s\n", sum, rel)
		paths = append(paths, "/"+rel)
	}
	if hex.EncodeToString(digest.Sum(nil)) != pin || !adminStudioReferences(files, worker) {
		return bad()
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r == nil || r.URL == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			r.URL.RawQuery != "" || r.URL.ForceQuery || !adminCanonicalPath(r.URL.Path, r.URL.RawPath) {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(r.URL.Path, "/")
		if rel == "" {
			rel = "index.html"
		}
		file, exists := files[rel]
		if !exists {
			http.NotFound(w, r)
			return
		}
		if rel == worker {
			w.Header().Set("Service-Worker-Allowed", "/")
		}
		w.Header().Set("Content-Type", file.contentType)
		http.ServeContent(w, r, file.name, file.modified, bytes.NewReader(file.data))
	})
	return handler, paths, nil
}

func adminStudioDir(web fs.ReadLinkFS, rel string, limit int) ([]string, error) {
	info, err := web.Lstat(rel)
	if err != nil || !info.IsDir() {
		return nil, adminauth.ErrInvalid
	}
	f, err := web.Open(rel)
	if err != nil {
		return nil, adminauth.ErrInvalid
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !adminStudioSameInfo(f, info, actual) {
		return nil, adminauth.ErrInvalid
	}
	dir, ok := f.(fs.ReadDirFile)
	if !ok {
		return nil, adminauth.ErrInvalid
	}
	var entries []fs.DirEntry
	for {
		batch, err := dir.ReadDir(limit + 1 - len(entries))
		entries = append(entries, batch...)
		if (err != nil && err != io.EOF) || len(entries) > limit {
			return nil, adminauth.ErrInvalid
		}
		if err == io.EOF {
			break
		}
		if len(batch) == 0 {
			return nil, adminauth.ErrInvalid
		}
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entryIsSymlink(entry) || name == "." || name == ".." || !fs.ValidPath(name) || path.Base(name) != name {
			return nil, adminauth.ErrInvalid
		}
		names = append(names, name)
	}
	after, err := web.Lstat(rel)
	if err != nil || !adminStudioSameInfo(f, actual, after) {
		return nil, adminauth.ErrInvalid
	}
	sort.Strings(names)
	for i := 1; i < len(names); i++ {
		if names[i] == names[i-1] {
			return nil, adminauth.ErrInvalid
		}
	}
	return names, nil
}

func adminStudioSameInfo(f fs.File, a, b fs.FileInfo) bool {
	if a == nil || b == nil || a.Mode() != b.Mode() || a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return false
	}
	if _, realFile := f.(*os.File); realFile {
		return os.SameFile(a, b)
	}
	return true // synthetic FS fixtures; production uses os.Root.FS.
}

func adminStudioRead(web fs.ReadLinkFS, rel string) (adminShellFile, error) {
	bad := adminShellFile{}
	before, err := web.Lstat(rel)
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > adminShellMaxFile {
		return bad, adminauth.ErrInvalid
	}
	f, err := web.Open(rel)
	if err != nil {
		return bad, adminauth.ErrInvalid
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !adminStudioSameInfo(f, before, opened) {
		return bad, adminauth.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, adminShellMaxFile+1))
	if err != nil || int64(len(data)) != before.Size() {
		return bad, adminauth.ErrInvalid
	}
	after, err := f.Stat()
	if err != nil || !adminStudioSameInfo(f, opened, after) {
		return bad, adminauth.ErrInvalid
	}
	current, err := web.Lstat(rel)
	if err != nil || !adminStudioSameInfo(f, after, current) {
		return bad, adminauth.ErrInvalid
	}
	typ := mime.TypeByExtension(path.Ext(rel))
	switch path.Ext(rel) {
	case ".js":
		typ = "text/javascript; charset=utf-8"
	case ".html":
		typ = "text/html; charset=utf-8"
	case ".css":
		typ = "text/css; charset=utf-8"
	}
	if typ == "" {
		typ = "application/octet-stream"
	}
	return adminShellFile{name: path.Base(rel), contentType: typ, data: data, modified: before.ModTime()}, nil
}

// The current Studio index template is intentionally closed: no inline code,
// arbitrary tags, external URLs, query strings, or unreviewed entry points.
// Vite adds the module entry and optional modulepreload/stylesheet tags.
func adminStudioReferences(files map[string]adminShellFile, worker string) bool {
	const prefix = "<!doctype html>\n<html lang=\"tr\">\n  <head>\n    <meta charset=\"UTF-8\" />\n    <meta name=\"viewport\" content=\"width=device-width, initial-scale=1.0\" />\n    <meta name=\"theme-color\" content=\"#141820\" />\n    <title>VOD Automation Studio</title>\n"
	const suffix = "  </head>\n  <body><div id=\"app\"></div></body>\n</html>"
	html := strings.TrimSuffix(strings.ReplaceAll(string(files["index.html"].data), "\r\n", "\n"), "\n")
	if !strings.HasPrefix(html, prefix) || !strings.HasSuffix(html, suffix) {
		return false
	}
	tags := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(html, prefix), suffix), "\n")
	visited := map[string]bool{"index.html": true}
	var pending []string
	scripts := 0
	for _, tag := range strings.Split(tags, "\n") {
		m := adminStudioIndexTag.FindStringSubmatch(strings.TrimSpace(tag))
		if len(m) != 3 {
			return false
		}
		name := m[2]
		if m[1] != "" {
			scripts++
			name = m[1]
		} else if strings.Contains(tag, `rel="stylesheet"`) != strings.HasSuffix(name, ".css") {
			return false
		}
		rel := "assets/" + name
		if _, ok := files[rel]; !ok || visited[rel] {
			return false
		}
		visited[rel] = true
		pending = append(pending, rel)
	}
	if scripts != 1 {
		return false
	}
	workerURL := false
	for len(pending) > 0 {
		rel := pending[0]
		pending = pending[1:]
		if !strings.HasSuffix(rel, ".js") && !strings.HasSuffix(rel, ".css") {
			continue
		}
		data := files[rel].data
		if rel != worker && strings.HasSuffix(rel, ".js") {
			for _, quote := range []string{"\"", "'", "`"} {
				if bytes.Contains(data, []byte(quote+"/"+worker+quote)) {
					workerURL = true
				}
			}
		}
		// Scan only generated filename candidates and require token
		// boundaries. This avoids a dependency edge from a substring.
		for offset := 0; offset < len(data); {
			loc := adminStudioReference.FindIndex(data[offset:])
			if loc == nil {
				break
			}
			start, end := offset+loc[0], offset+loc[1]
			offset = end
			if (start > 0 && adminStudioNameByte(data[start-1])) || (end < len(data) && adminStudioNameByte(data[end])) {
				continue
			}
			name := string(data[start:end])
			dep := "assets/" + name
			if _, ok := files[dep]; !ok {
				return false
			}
			if !visited[dep] {
				visited[dep] = true
				pending = append(pending, dep)
			}
		}
	}
	return workerURL && visited[worker] && len(visited) == len(files)
}

func adminStudioNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_' || b == '.'
}

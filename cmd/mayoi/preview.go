package main

import (
	"bytes"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"mayoi/internal/bg"
	"mayoi/internal/remote"
	"mayoi/internal/vfs"
	"mayoi/locales"
)

// Extension tables for rich file previews.
var (
	htmlExts     = map[string]bool{".html": true, ".htm": true}
	csvExts      = map[string]bool{".csv": true, ".tsv": true}
	audioExts    = map[string]bool{".mp3": true, ".wav": true, ".ogg": true, ".oga": true, ".m4a": true, ".aac": true, ".flac": true, ".opus": true}
	pdfExts      = map[string]bool{".pdf": true}
	fontExts     = map[string]bool{".ttf": true, ".otf": true, ".woff": true, ".woff2": true}
	webImageExts = map[string]bool{".ico": true, ".avif": true, ".heic": true, ".heif": true, ".tif": true, ".tiff": true}
)

func isHTMLPath(p string) bool { return htmlExts[strings.ToLower(filepath.Ext(p))] }
func isHTML(d *document) bool  { return d.path != "" && isHTMLPath(d.path) }
func isCSVPath(p string) bool  { return csvExts[strings.ToLower(filepath.Ext(p))] }
func isCSV(d *document) bool   { return d.path != "" && isCSVPath(d.path) }
func isAudio(p string) bool    { return audioExts[strings.ToLower(filepath.Ext(p))] }
func isPDF(p string) bool      { return pdfExts[strings.ToLower(filepath.Ext(p))] }
func isFont(p string) bool     { return fontExts[strings.ToLower(filepath.Ext(p))] }
func isWebImage(p string) bool { return webImageExts[strings.ToLower(filepath.Ext(p))] }
func isViewerFile(p string) bool {
	return isImage(p) || isVideo(p) || isAudio(p) || isPDF(p) || isFont(p) || isWebImage(p)
}

func isDiffPreviewablePath(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	return isMarkdownPath(p) || isHTMLPath(p) || ext == ".svg" || isCSVPath(p) || ext == ".mmd" || ext == ".mermaid"
}

func previewMIME(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".svg":
		return "image/svg+xml; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs", ".cjs":
		return "text/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".pdf":
		return "application/pdf"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".ogg", ".oga":
		return "audio/ogg"
	case ".m4a":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".flac":
		return "audio/flac"
	case ".opus":
		return "audio/opus"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ico":
		return "image/x-icon"
	case ".avif":
		return "image/avif"
	case ".heic":
		return "image/heic"
	case ".heif":
		return "image/heif"
	case ".tif", ".tiff":
		return "image/tiff"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	}
	if ct := mime.TypeByExtension(filepath.Ext(p)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// previewEntry is a registered file or live document served over localhost
// to an embedded WebView.
type previewEntry struct {
	mu      sync.RWMutex
	path    string // local file path on disk (for file entries)
	name    string // entry filename (e.g. "index.html", "doc.pdf")
	baseDir string // directory for resolving relative assets of a live doc
	rootDir string // optional workspace root boundary
	mime    string
	data    []byte // live document buffer or remote file bytes
	mod     time.Time
	inline  bool // set Content-Disposition: inline (for PDF)
}

var previewServer = struct {
	once    sync.Once
	baseURL string
	token   string
	err     error

	mu      sync.RWMutex
	entries map[string]*previewEntry
	nextID  atomic.Uint64
}{
	entries: map[string]*previewEntry{},
}

func startPreviewServer() (string, error) {
	previewServer.once.Do(func() {
		var tok [16]byte
		if _, err := rand.Read(tok[:]); err != nil {
			previewServer.err = err
			return
		}
		previewServer.token = hex.EncodeToString(tok[:])
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			previewServer.err = err
			return
		}
		previewServer.baseURL = "http://" + ln.Addr().String() + "/p/" + previewServer.token + "/"
		prefix := "/p/" + previewServer.token + "/"
		mux := http.NewServeMux()
		mux.HandleFunc(prefix, servePreviewHTTP)
		srv := &http.Server{Handler: mux}
		go srv.Serve(ln)
	})
	return previewServer.baseURL, previewServer.err
}

func servePreviewHTTP(w http.ResponseWriter, r *http.Request) {
	prefix := "/p/" + previewServer.token + "/"
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	id, sub, _ := strings.Cut(rest, "/")
	previewServer.mu.RLock()
	entry, ok := previewServer.entries[id]
	previewServer.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	entry.mu.RLock()
	filePath := entry.path
	entryName := entry.name
	baseDir := entry.baseDir
	rootDir := entry.rootDir
	contentType := entry.mime
	data := entry.data
	mod := entry.mod
	inline := entry.inline
	entry.mu.RUnlock()

	// Standalone file entry (PDF, audio, font, web image).
	if filePath != "" {
		if contentType != "" && contentType != "application/octet-stream" {
			w.Header().Set("Content-Type", contentType)
		}
		if inline {
			w.Header().Set("Content-Disposition", "inline")
		}
		http.ServeFile(w, r, filePath)
		return
	}

	// Live document entry: serve the live buffer on the entry URL, and
	// resolve relative sibling/child assets from disk.
	decodedSub, err := url.PathUnescape(sub)
	if err != nil {
		decodedSub = sub
	}
	cleanSub := strings.TrimPrefix(path.Clean("/"+decodedSub), "/")
	if cleanSub == "" || cleanSub == entryName {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		if inline {
			w.Header().Set("Content-Disposition", "inline")
		}
		http.ServeContent(w, r, entryName, mod, bytes.NewReader(data))
		return
	}

	// Relative asset lookup for live HTML/SVG documents.
	if baseDir == "" {
		http.NotFound(w, r)
		return
	}
	target := filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(cleanSub)))
	allowedRoot := baseDir
	if rootDir != "" && (inFolder(rootDir, baseDir) || rootDir == baseDir) {
		allowedRoot = rootDir
	}
	if target != allowedRoot && !inFolder(allowedRoot, target) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	if ct := previewMIME(target); ct != "application/octet-stream" {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeFile(w, r, target)
}

func registerPreviewFile(filePath string, inline bool) (id, rawURL string, err error) {
	base, err := startPreviewServer()
	if err != nil {
		return "", "", err
	}
	id = strconv.FormatUint(previewServer.nextID.Add(1), 36)
	name := filepath.Base(filePath)
	previewServer.mu.Lock()
	previewServer.entries[id] = &previewEntry{
		path:   filePath,
		name:   name,
		mime:   previewMIME(filePath),
		inline: inline,
	}
	previewServer.mu.Unlock()
	return id, base + id + "/" + url.PathEscape(name), nil
}

func registerPreviewBytes(name, contentType string, data []byte, inline bool) (id, rawURL string, err error) {
	base, err := startPreviewServer()
	if err != nil {
		return "", "", err
	}
	id = strconv.FormatUint(previewServer.nextID.Add(1), 36)
	previewServer.mu.Lock()
	previewServer.entries[id] = &previewEntry{
		name:   name,
		mime:   contentType,
		data:   data,
		mod:    time.Now(),
		inline: inline,
	}
	previewServer.mu.Unlock()
	return id, base + id + "/" + url.PathEscape(name), nil
}

func registerPreviewDoc(docPath, rootDir, contentType string, data []byte) (id, rawURL string, err error) {
	base, err := startPreviewServer()
	if err != nil {
		return "", "", err
	}
	id = strconv.FormatUint(previewServer.nextID.Add(1), 36)
	name := filepath.Base(docPath)
	if name == "" || name == "." || name == "/" {
		name = "index.html"
	}
	baseDir := ""
	if docPath != "" && !remote.Is(docPath) {
		baseDir = filepath.Dir(docPath)
	}
	if remote.Is(rootDir) {
		rootDir = ""
	}
	previewServer.mu.Lock()
	previewServer.entries[id] = &previewEntry{
		name:    name,
		baseDir: baseDir,
		rootDir: rootDir,
		mime:    contentType,
		data:    data,
		mod:     time.Now(),
	}
	previewServer.mu.Unlock()
	return id, base + id + "/" + url.PathEscape(name), nil
}

func updatePreviewDoc(id string, data []byte) {
	if id == "" {
		return
	}
	previewServer.mu.RLock()
	entry, ok := previewServer.entries[id]
	previewServer.mu.RUnlock()
	if !ok {
		return
	}
	entry.mu.Lock()
	entry.data = data
	entry.mod = time.Now()
	entry.mu.Unlock()
}

func unregisterPreview(id string) {
	if id == "" {
		return
	}
	previewServer.mu.Lock()
	delete(previewServer.entries, id)
	previewServer.mu.Unlock()
}

type webPreviewKind uint8

const (
	webPreviewNone webPreviewKind = iota
	webPreviewHTML
	webPreviewSVG
	webPreviewCSV
	webPreviewPDF
	webPreviewAudio
	webPreviewFont
	webPreviewImage
)

// webPreview holds the state and native WebView of a rich file preview
// (HTML, SVG, CSV/TSV, PDF, Audio, Font, or Web Image).
type webPreview struct {
	kind      webPreviewKind
	entryID   string
	url       string
	wv        *mygo.WebView
	themeKey  string // palette signature to sync light/dark changes
	title     string // HTML page title if reported
	w, h      int    // SVG or web-image natural dimensions
	zoomPct   int    // SVG or web-image zoom percentage reported by WebView
	duration  float64
	rows      int
	cols      int
	truncated bool
	err       string
	// svgSource keeps the last valid SVG text pushed to the WebView.
	svgSource string
	// htmlBody keeps the rendered HTML for CSV/Audio/Font/Image/SVG wrapper.
	htmlBody string
	// reloadSeq bumps whenever the user clicks Reload.
	reloadSeq int
}

func (wp *webPreview) stop() {
	if wp == nil {
		return
	}
	if wp.wv != nil {
		wp.wv.Destroy()
		wp.wv = nil
	}
	if wp.entryID != "" {
		unregisterPreview(wp.entryID)
		wp.entryID = ""
	}
	wp.url = ""
}

func newWebViewer(path string, kind webPreviewKind) *viewer {
	return &viewer{path: path, web: &webPreview{kind: kind}}
}

func webViewerKind(path string) webPreviewKind {
	switch {
	case isAudio(path):
		return webPreviewAudio
	case isPDF(path):
		return webPreviewPDF
	case isFont(path):
		return webPreviewFont
	case isWebImage(path):
		return webPreviewImage
	}
	return webPreviewNone
}

// loadWebFile prepares a standalone file (PDF, Audio, Font, Web Image)
// for WebView preview in the background.
func (a *app) loadWebFile(v *viewer) {
	v.loading++
	n, path := v.loading, v.path
	kind := v.web.kind
	bg.Go(func() {
		defer recoverCrash()
		var id, rawURL string
		var size int64
		var err error
		inline := kind == webPreviewPDF
		if remote.Is(path) {
			var data []byte
			data, err = vfs.ReadFileLimit(path, maxOpenBytes)
			if errors.Is(err, remote.ErrTooLarge) {
				err = errors.New(locales.ErrFileTooLarge())
			}
			if err == nil {
				size = int64(len(data))
				id, rawURL, err = registerPreviewBytes(filepath.Base(path), previewMIME(path), data, inline)
			}
		} else {
			var info os.FileInfo
			info, err = os.Stat(path)
			if err == nil && !info.Mode().IsRegular() {
				err = errors.New(locales.ErrImageNotRegular())
			}
			if err == nil {
				size = info.Size()
				id, rawURL, err = registerPreviewFile(path, inline)
			}
		}
		a.post(func() {
			if v.loading != n {
				unregisterPreview(id)
				return
			}
			v.loaded = true
			if err != nil {
				unregisterPreview(id)
				v.err = err.Error()
				return
			}
			v.err, v.size = "", size
			v.web.stop()
			v.web.err = ""
			v.web.w, v.web.h, v.web.duration, v.web.zoomPct = 0, 0, 0, 0
			v.web.entryID, v.web.url = id, rawURL
		})
	})
}

// followHTML keeps a live HTML document preview synced with its buffer.
func (a *app) followHTML(v *viewer) {
	d := v.doc
	ver := d.buf.Version()
	if v.loaded && ver == v.version || v.wait != nil {
		return
	}
	update := func() {
		v.wait = nil
		if !d.transient && !slices.Contains(a.docs, d) {
			return
		}
		v.version = d.buf.Version()
		v.loaded = true
		data := []byte(d.buf.String())
		v.size = int64(len(data))
		if v.web == nil {
			v.web = &webPreview{kind: webPreviewHTML}
		}
		if v.web.entryID == "" {
			id, rawURL, err := registerPreviewDoc(d.path, a.root, "text/html; charset=utf-8", data)
			if err != nil {
				v.err = err.Error()
				return
			}
			v.err = ""
			v.web.entryID, v.web.url = id, rawURL
			if v.web.wv != nil && !v.web.wv.IsDestroyed() {
				_ = v.web.wv.Page().LoadURL(rawURL)
			}
			return
		}
		updatePreviewDoc(v.web.entryID, data)
		if v.web.wv != nil && !v.web.wv.IsDestroyed() {
			v.web.wv.Page().ReloadIgnoringCache()
		}
	}
	if !v.loaded {
		update()
		return
	}
	v.wait = time.AfterFunc(svgDelay, func() { a.post(update) })
}

// maxCSVPreviewRows bounds the HTML table size so huge CSVs stay fast.
const maxCSVPreviewRows = 5000

// parseDelimited parses CSV or TSV text into rows, tolerating uneven row lengths.
func parseDelimited(text string, sep rune) (rows [][]string, cols int, truncated bool, err error) {
	r := csv.NewReader(strings.NewReader(text))
	r.Comma = sep
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	for {
		rec, rerr := r.Read()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rows, cols, truncated, rerr
		}
		if len(rows) >= maxCSVPreviewRows {
			truncated = true
			break
		}
		if len(rec) > cols {
			cols = len(rec)
		}
		rows = append(rows, rec)
	}
	return rows, cols, truncated, nil
}

// followCSV parses a CSV or TSV document and builds its themed table HTML
// off the UI thread so large files stay responsive.
func (a *app) followCSV(v *viewer) {
	d := v.doc
	ver := d.buf.Version()
	tk := a.previewThemeKey()
	if v.loaded && ver == v.version && v.web != nil && v.web.themeKey == tk || v.wait != nil || v.drawing {
		return
	}
	parse := func() {
		v.wait = nil
		if !d.transient && !slices.Contains(a.docs, d) {
			return
		}
		v.drawing = true
		v.loading++
		n := v.loading
		ver := d.buf.Version()
		raw := d.buf.String()
		curTK := a.previewThemeKey()
		vars := a.previewPaletteCSS()
		sep := ','
		if strings.EqualFold(filepath.Ext(d.path), ".tsv") {
			sep = '\t'
		}
		bg.Go(func() {
			defer recoverCrash()
			rows, cols, truncated, err := parseDelimited(raw, sep)
			var htmlBody string
			if err == nil || len(rows) > 0 {
				htmlBody = csvPreviewHTML(rows, cols, truncated, vars)
			}
			a.post(func() {
				v.drawing = false
				if v.loading != n {
					return
				}
				v.version = ver
				v.loaded = true
				v.size = int64(len(raw))
				if v.web == nil {
					v.web = &webPreview{kind: webPreviewCSV}
				}
				v.web.themeKey = curTK
				if err != nil && len(rows) == 0 {
					v.err = err.Error()
					a.invalidate()
					return
				}
				v.err = ""
				v.web.rows = len(rows)
				if len(rows) > 1 {
					v.web.rows = len(rows) - 1 // exclude header row from data count
				}
				v.web.cols = cols
				v.web.truncated = truncated
				v.web.htmlBody = htmlBody
				if v.web.wv != nil && !v.web.wv.IsDestroyed() {
					v.web.wv.Page().LoadHTML(v.web.htmlBody, "")
				}
				a.invalidate()
			})
		})
	}
	if !v.loaded {
		parse()
		return
	}
	v.wait = time.AfterFunc(svgDelay, func() { a.post(parse) })
}

// validateSVGXML checks whether src is well-formed XML with an <svg> root.
func validateSVGXML(src string) error {
	dec := xml.NewDecoder(strings.NewReader(src))
	dec.Strict = true
	sawSVG := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if se, ok := tok.(xml.StartElement); ok && !sawSVG {
			if !strings.EqualFold(se.Name.Local, "svg") {
				return fmt.Errorf("expected <svg>, got <%s>", se.Name.Local)
			}
			sawSVG = true
		}
	}
	if !sawSVG {
		return errors.New(locales.ErrSVGNoSize())
	}
	return nil
}

// syncSVGWebView updates the desktop SVG WebView with the latest valid SVG
// markup, preserving zoom/pan across live edits.
func (a *app) syncSVGWebView(v *viewer) {
	if v.web == nil {
		v.web = &webPreview{kind: webPreviewSVG}
	}
	if v.doc == nil {
		return
	}
	src := v.doc.buf.String()
	// Validate XML so malformed edits show an error banner while keeping
	// the last valid SVG rendered.
	if err := validateSVGXML(src); err != nil {
		v.err = err.Error()
		return
	}
	// If native ParseSVG failed (e.g. complex SVG with CSS/filters/viewBox-only),
	// clear the error on desktop even on frame 1 before ensureWebView creates wv.
	if _, desktopHost := a.host.(*desktop); desktopHost || v.web.wv != nil {
		v.err = ""
	}
	if v.web.svgSource == src && v.web.themeKey == a.previewThemeKey() {
		return
	}
	v.web.svgSource = src
	v.web.themeKey = a.previewThemeKey()
	if v.web.wv != nil && !v.web.wv.IsDestroyed() {
		encoded, _ := json.Marshal(src)
		_, _ = v.web.wv.Page().Eval(fmt.Sprintf("window.__mayoiSetSVG && window.__mayoiSetSVG(%s);", string(encoded)))
	}
}

// previewThemeKey uniquely identifies the current palette colors used by
// themed WebView previews.
func (a *app) previewThemeKey() string {
	p := a.pal
	return fmt.Sprintf("%t:%s:%s:%s:%s:%s", p.dark, hexColor(p.editor), hexColor(p.chrome), hexColor(p.text), hexColor(p.muted), hexColor(p.accent))
}

type previewCSSVars struct {
	Dark     bool
	BG       string
	Chrome   string
	Surface  string
	Border   string
	Text     string
	Muted    string
	Accent   string
	CheckA   string
	CheckB   string
	FontMono string
}

func (a *app) previewPaletteCSS() previewCSSVars {
	p := a.pal
	checkA, checkB := "#ffffff", "#e8e8e8"
	if p.dark {
		checkA, checkB = "#2e2e2e", "#262626"
	}
	return previewCSSVars{
		Dark:     p.dark,
		BG:       hexColor(p.editor),
		Chrome:   hexColor(p.chrome),
		Surface:  hexColor(p.surface),
		Border:   hexColor(p.border),
		Text:     hexColor(p.text),
		Muted:    hexColor(p.muted),
		Accent:   hexColor(p.accent),
		CheckA:   checkA,
		CheckB:   checkB,
		FontMono: a.settings.FontFamily,
	}
}

// ensureWebView creates or updates the native WebView for a webPreview on a
// desktop window. Returns nil in headless test environments.
func (wp *webPreview) ensureWebView(a *app, v *viewer) *mygo.WebView {
	if wp == nil {
		return nil
	}
	h, ok := a.host.(*desktop)
	if !ok || h.f == nil || h.f.win == nil {
		return nil
	}
	bgHex := hexColor(a.pal.editor)
	if wp.kind == webPreviewHTML {
		bgHex = "#ffffff"
	}
	tk := a.previewThemeKey()
	if wp.wv != nil && !wp.wv.IsDestroyed() {
		if wp.themeKey != tk && wp.kind != webPreviewHTML && wp.kind != webPreviewPDF {
			wp.themeKey = tk
			_ = wp.wv.SetBackgroundColor(bgHex)
			wp.loadIntoWebView(a, v)
		}
		return wp.wv
	}
	wv, err := h.f.win.NewWebView(mygo.WebViewOptions{BackgroundColor: bgHex})
	if err != nil {
		wp.err = err.Error()
		return nil
	}
	wp.wv = wv
	wp.themeKey = tk
	pg := wv.Page()
	pg.OnWillNavigate(func(e *mygo.NavigateEvent) {
		if data, ok := strings.CutPrefix(e.URL, "mayoi-message:"); ok {
			e.PreventDefault()
			raw, err := url.PathUnescape(data)
			if err != nil {
				return
			}
			var msg struct {
				W        int     `json:"w"`
				H        int     `json:"h"`
				Zoom     int     `json:"zoom"`
				Duration float64 `json:"duration"`
				Err      string  `json:"err"`
			}
			if json.Unmarshal([]byte(raw), &msg) != nil {
				return
			}
			a.post(func() {
				if msg.Err != "" {
					wp.err = msg.Err
					return
				}
				wp.err = ""
				if msg.W > 0 || msg.H > 0 {
					wp.w, wp.h = msg.W, msg.H
				}
				if msg.Zoom > 0 {
					wp.zoomPct = msg.Zoom
				}
				if msg.Duration > 0 {
					wp.duration = msg.Duration
				}
			})
			return
		}
		// Keep preview navigation inside our localhost server; open external
		// http(s) links in the system's default browser.
		if wp.kind != webPreviewPDF && (strings.HasPrefix(e.URL, "http://") || strings.HasPrefix(e.URL, "https://")) {
			if previewServer.baseURL == "" || !strings.HasPrefix(e.URL, previewServer.baseURL) {
				e.PreventDefault()
				_ = mygo.Shell.OpenExternal(e.URL)
			}
		}
	})
	if wp.kind == webPreviewHTML {
		pg.OnPageTitleUpdated(func(e *mygo.TitleEvent) {
			title := strings.TrimSpace(e.Title)
			a.post(func() { wp.title = title })
		})
	}
	wp.loadIntoWebView(a, v)
	return wv
}

func (wp *webPreview) loadIntoWebView(a *app, v *viewer) {
	if wp == nil || wp.wv == nil || wp.wv.IsDestroyed() {
		return
	}
	pg := wp.wv.Page()
	vars := a.previewPaletteCSS()
	switch wp.kind {
	case webPreviewHTML, webPreviewPDF:
		if wp.url != "" {
			_ = pg.LoadURL(wp.url)
		}
	case webPreviewSVG:
		wp.htmlBody = svgPreviewHTML(wp.svgSource, vars)
		pg.LoadHTML(wp.htmlBody, "")
	case webPreviewCSV:
		if wp.htmlBody != "" {
			pg.LoadHTML(wp.htmlBody, "")
		}
	case webPreviewAudio:
		if wp.url != "" {
			wp.htmlBody = audioPreviewHTML(filepath.Base(v.path), strings.ToUpper(strings.TrimPrefix(filepath.Ext(v.path), ".")), sizeText(v.size), wp.url, vars)
			pg.LoadHTML(wp.htmlBody, "")
		}
	case webPreviewFont:
		if wp.url != "" {
			wp.htmlBody = fontPreviewHTML(filepath.Base(v.path), strings.ToUpper(strings.TrimPrefix(filepath.Ext(v.path), ".")), sizeText(v.size), wp.url, vars)
			pg.LoadHTML(wp.htmlBody, "")
		}
	case webPreviewImage:
		if wp.url != "" {
			wp.htmlBody = webImagePreviewHTML(wp.url, vars)
			pg.LoadHTML(wp.htmlBody, "")
		}
	}
}

// zoomWebView sends a zoom command (+1, -1, 0=fit) to an interactive SVG or
// web-image WebView.
func (wp *webPreview) zoomWebView(step int) {
	if wp == nil || wp.wv == nil || wp.wv.IsDestroyed() {
		return
	}
	if wp.kind != webPreviewSVG && wp.kind != webPreviewImage {
		return
	}
	_, _ = wp.wv.Page().Eval(fmt.Sprintf("window.__mayoiZoom && window.__mayoiZoom(%d);", step))
}

// reloadWebView reloads an HTML or PDF preview.
func (wp *webPreview) reloadWebView() {
	if wp == nil || wp.wv == nil || wp.wv.IsDestroyed() {
		return
	}
	wp.reloadSeq++
	wp.wv.Page().ReloadIgnoringCache()
}

// webViewPane renders a webPreview (HTML, CSV, PDF, Audio, Font, Web Image)
// inside a viewer pane.
func (a *app) webViewPane(c *ui.Context, v *viewer, name string) {
	p := a.pal
	wp := v.web
	switch wp.kind {
	case webPreviewHTML:
		a.followHTML(v)
	case webPreviewCSV:
		a.followCSV(v)
	}
	label := locales.PreviewLabel(name)
	icon := iconFileCode
	switch wp.kind {
	case webPreviewAudio:
		label, icon = locales.AudioLabel(name), iconAudio
	case webPreviewPDF:
		label, icon = locales.PdfLabel(name), iconFileText
	case webPreviewFont:
		label, icon = locales.FontLabel(name), iconType
	case webPreviewImage:
		label, icon = locales.ImageLabel(name), iconImage
	case webPreviewCSV:
		icon = iconTable
	}
	pane := ui.Box(c.Key("web-viewer")).Bind(&v.pane).Fill().Background(p.editor).Clip().Focusable().FocusRing(false).Label(label)
	pane.Children(func() {
		if !v.loaded {
			return
		}
		errMsg := v.err
		if errMsg == "" {
			errMsg = wp.err
		}
		if errMsg != "" {
			ui.Column(c).Fill().Center().Padding(24).Gap(10).Children(func() {
				ui.Icon(c, icon).FontSize(32).TextColor(p.faint)
				ui.Text(c, locales.CannotShowWhy(name, errMsg)).FontSize(13).TextColor(p.muted).TextAlign(ui.Center).MaxWidth(420)
				a.fileOpenActions(c, v.filePath())
			})
			return
		}
		if wv := wp.ensureWebView(a, v); wv != nil {
			key := fmt.Sprintf("web:%d:%s", wp.kind, wp.entryID)
			ui.WebView(c.Key(key), wv).Fill()
			return
		}
		// Headless environment (tests): show a quiet summary of the preview.
		ui.Column(c).Fill().Center().Padding(24).Gap(8).Children(func() {
			ui.Icon(c, icon).FontSize(32).TextColor(p.faint)
			ui.Text(c, name).FontSize(13).FontWeight(500).TextColor(p.text)
			switch wp.kind {
			case webPreviewCSV:
				ui.Text(c, locales.PreviewRowsCols(wp.rows, wp.cols)).FontSize(12).TextColor(p.muted)
			case webPreviewHTML:
				ui.Text(c, locales.PreviewHTML()).FontSize(12).TextColor(p.muted)
			default:
				if v.size > 0 {
					ui.Text(c, sizeText(v.size)).FontSize(12).TextColor(p.muted)
				}
			}
		})
	})
}

// filePath returns the backing path of a viewer (standalone file or document).
func (v *viewer) filePath() string {
	if v.path != "" {
		return v.path
	}
	if v.doc != nil {
		return v.doc.path
	}
	return ""
}

// fileOpenActions renders "Open in Default App" and "Reveal in Finder" buttons
// on error/unsupported-file views for local files.
func (a *app) fileOpenActions(c *ui.Context, filePath string) {
	if filePath == "" || remote.Is(filePath) {
		return
	}
	ui.Row(c).Gap(8).Children(func() {
		if ui.Button(c.Key("open-default:"+filePath), locales.OpenInDefaultApp()).Clicked() {
			a.openDefault(filePath)
		}
		if ui.Button(c.Key("reveal:"+filePath), revealLabel()).Clicked() {
			a.host.reveal(filePath)
		}
	})
}

// svgPreviewHTML builds an interactive, browser-grade SVG viewer page with
// checkerboard background, zoom, pan, and live update hook.
func svgPreviewHTML(svgSource string, vars previewCSSVars) string {
	encoded, _ := json.Marshal(svgSource)
	return fmt.Sprintf(`<!doctype html>
<html>
<head>
<meta charset="utf-8">
<style>
:root {
  --bg: %s;
  --chrome: %s;
  --border: %s;
  --text: %s;
  --muted: %s;
  --check-a: %s;
  --check-b: %s;
}
* { box-sizing: border-box; }
html, body {
  margin: 0; padding: 0; width: 100%%; height: 100%%;
  overflow: hidden; background: var(--bg); color: var(--text);
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  user-select: none; -webkit-user-select: none;
}
#stage {
  position: relative; width: 100%%; height: 100%%;
  overflow: hidden; cursor: grab;
}
#stage.dragging { cursor: grabbing; }
#canvas {
  position: absolute; left: 0; top: 0;
  transform-origin: 0 0;
  background-image:
    linear-gradient(45deg, var(--check-b) 25%%, transparent 25%%),
    linear-gradient(-45deg, var(--check-b) 25%%, transparent 25%%),
    linear-gradient(45deg, transparent 75%%, var(--check-b) 75%%),
    linear-gradient(-45deg, transparent 75%%, var(--check-b) 75%%);
  background-color: var(--check-a);
  background-size: 16px 16px;
  background-position: 0 0, 0 8px, 8px -8px, -8px 0;
  box-shadow: 0 4px 24px rgba(0,0,0,0.22);
  outline: 1px solid var(--border);
  display: flex; align-items: center; justify-content: center;
}
#canvas > svg { display: block; width: 100%%; height: 100%%; }
#hud {
  position: fixed; right: 12px; bottom: 12px;
  display: flex; align-items: center; gap: 2px;
  background: var(--chrome); border: 1px solid var(--border);
  border-radius: 6px; padding: 2px; font-size: 11px;
  box-shadow: 0 2px 10px rgba(0,0,0,0.18);
}
#hud button {
  background: transparent; border: none; color: var(--muted);
  padding: 3px 7px; border-radius: 4px; cursor: pointer; font-size: 11.5px;
}
#hud button:hover { background: rgba(127,127,127,0.16); color: var(--text); }
</style>
</head>
<body>
<div id="stage"><div id="canvas"></div></div>
<div id="hud">
  <button id="zout" title="%s">−</button>
  <button id="zfit" title="%s">100%%</button>
  <button id="zin" title="%s">+</button>
</div>
<script>
(function() {
  const stage = document.getElementById('stage');
  const canvas = document.getElementById('canvas');
  const zfitBtn = document.getElementById('zfit');
  const steps = [0.05, 0.1, 0.25, 1/3, 0.5, 2/3, 1, 1.5, 2, 3, 4, 6, 8, 12, 16, 24, 32];
  let natW = 300, natH = 150, zoom = 0, panX = 0, panY = 0;
  let dragging = false, gx = 0, gy = 0;

  function post(msg) {
    window.location.href = 'mayoi-message:' + encodeURIComponent(JSON.stringify(msg));
  }
  function fitScale() {
    const sw = stage.clientWidth || window.innerWidth || 800;
    const sh = stage.clientHeight || window.innerHeight || 600;
    const pad = (sw > 192 && sh > 192) ? 48 : 16;
    return Math.max(0.05, Math.min(1, (sw - pad) / natW, (sh - pad) / natH));
  }
  function curScale() { return zoom === 0 ? fitScale() : zoom; }
  function render(notify) {
    const sw = stage.clientWidth || 1, sh = stage.clientHeight || 1;
    const s = curScale();
    const iw = natW * s, ih = natH * s;
    const maxX = Math.max(iw - sw, 0) / 2, maxY = Math.max(ih - sh, 0) / 2;
    panX = Math.max(-maxX, Math.min(maxX, panX));
    panY = Math.max(-maxY, Math.min(maxY, panY));
    const x = (sw - iw) / 2 + panX;
    const y = (sh - ih) / 2 + panY;
    canvas.style.width = natW + 'px';
    canvas.style.height = natH + 'px';
    canvas.style.transform = 'translate(' + x + 'px,' + y + 'px) scale(' + s + ')';
    const pct = Math.round(s * 100);
    zfitBtn.textContent = pct + '%%';
    if (notify) post({ w: Math.round(natW), h: Math.round(natH), zoom: pct });
  }
  function zoomAt(s, cx, cy) {
    const old = curScale();
    s = Math.max(steps[0], Math.min(steps[steps.length - 1], s));
    const sw = stage.clientWidth || 1, sh = stage.clientHeight || 1;
    const dx = cx - sw / 2 - panX, dy = cy - sh / 2 - panY;
    panX = cx - sw / 2 - dx * s / old;
    panY = cy - sh / 2 - dy * s / old;
    zoom = s;
    render(true);
  }
  function measureSVG(svg) {
    let w = 0, h = 0;
    const vb = svg.getAttribute('viewBox');
    const wa = svg.getAttribute('width');
    const ha = svg.getAttribute('height');
    if (wa && !wa.includes('%%')) w = parseFloat(wa) || 0;
    if (ha && !ha.includes('%%')) h = parseFloat(ha) || 0;
    if ((w <= 0 || h <= 0) && vb) {
      const parts = vb.trim().split(/[\s,]+/).map(Number);
      if (parts.length === 4 && parts[2] > 0 && parts[3] > 0) {
        if (w <= 0 && h <= 0) { w = parts[2]; h = parts[3]; }
        else if (w <= 0) { w = h * parts[2] / parts[3]; }
        else if (h <= 0) { h = w * parts[3] / parts[2]; }
      }
    }
    if (w <= 0 || h <= 0) {
      try {
        const bb = svg.getBBox();
        if (bb.width > 0 && bb.height > 0) { w = bb.width; h = bb.height; }
      } catch (e) {}
    }
    return [Math.max(1, w || 300), Math.max(1, h || 150)];
  }
  window.__mayoiSetSVG = function(src) {
    const parser = new DOMParser();
    const doc = parser.parseFromString(src, 'image/svg+xml');
    if (doc.querySelector('parsererror')) return;
    const svg = doc.documentElement;
    if (!svg || svg.tagName.toLowerCase() !== 'svg') return;
    const [w, h] = measureSVG(svg);
    if (w !== natW || h !== natH) { zoom = 0; panX = 0; panY = 0; }
    natW = w; natH = h;
    canvas.innerHTML = '';
    canvas.appendChild(document.importNode(svg, true));
    render(true);
  };
  window.__mayoiZoom = function(step) {
    if (step === 0) { zoom = 0; panX = 0; panY = 0; render(true); return; }
    const now = curScale();
    let next = now;
    if (step > 0) { for (const s of steps) { if (s > now * 1.001) { next = s; break; } } }
    else { for (let i = steps.length - 1; i >= 0; i--) { if (steps[i] < now * 0.999) { next = steps[i]; break; } } }
    zoomAt(next, stage.clientWidth / 2, stage.clientHeight / 2);
  };
  stage.addEventListener('wheel', function(e) {
    e.preventDefault();
    if (e.ctrlKey || e.metaKey) {
      zoomAt(curScale() * Math.exp(-e.deltaY / 200), e.clientX, e.clientY);
    } else {
      panX -= e.deltaX; panY -= e.deltaY; render(false);
    }
  }, { passive: false });
  stage.addEventListener('mousedown', function(e) {
    if (e.button !== 0) return;
    dragging = true; gx = e.clientX; gy = e.clientY;
    stage.classList.add('dragging');
  });
  window.addEventListener('mousemove', function(e) {
    if (!dragging) return;
    panX += e.clientX - gx; panY += e.clientY - gy;
    gx = e.clientX; gy = e.clientY; render(false);
  });
  window.addEventListener('mouseup', function() {
    dragging = false; stage.classList.remove('dragging');
  });
  stage.addEventListener('dblclick', function(e) {
    if (zoom === 0 && fitScale() < 1) zoomAt(1, e.clientX, e.clientY);
    else { zoom = 0; panX = 0; panY = 0; render(true); }
  });
  document.getElementById('zin').onclick = function() { window.__mayoiZoom(1); };
  document.getElementById('zout').onclick = function() { window.__mayoiZoom(-1); };
  zfitBtn.onclick = function() { window.__mayoiZoom(0); };
  window.addEventListener('resize', function() { render(true); });
  window.__mayoiSetSVG(%s);
  requestAnimationFrame(function() { render(true); });
})();
</script>
</body>
</html>`, vars.BG, vars.Chrome, vars.Border, vars.Text, vars.Muted, vars.CheckA, vars.CheckB,
		html.EscapeString(locales.CmdViewZoomOut()), html.EscapeString(locales.FitToView()), html.EscapeString(locales.CmdViewZoomIn()), string(encoded))
}

// webImagePreviewHTML builds an interactive checkerboard image viewer for
// browser-decoded image formats (ICO, AVIF, HEIC, TIFF).
func webImagePreviewHTML(imgURL string, vars previewCSSVars) string {
	encodedURL, _ := json.Marshal(imgURL)
	return fmt.Sprintf(`<!doctype html>
<html>
<head>
<meta charset="utf-8">
<style>
:root {
  --bg: %s;
  --chrome: %s;
  --border: %s;
  --text: %s;
  --muted: %s;
  --check-a: %s;
  --check-b: %s;
}
html, body {
  margin: 0; padding: 0; width: 100%%; height: 100%%;
  overflow: hidden; background: var(--bg); color: var(--text);
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  user-select: none; -webkit-user-select: none;
}
#stage { position: relative; width: 100%%; height: 100%%; overflow: hidden; cursor: grab; }
#stage.dragging { cursor: grabbing; }
#frame {
  position: absolute; left: 0; top: 0; transform-origin: 0 0;
  background-image:
    linear-gradient(45deg, var(--check-b) 25%%, transparent 25%%),
    linear-gradient(-45deg, var(--check-b) 25%%, transparent 25%%),
    linear-gradient(45deg, transparent 75%%, var(--check-b) 75%%),
    linear-gradient(-45deg, transparent 75%%, var(--check-b) 75%%);
  background-color: var(--check-a);
  background-size: 16px 16px;
  background-position: 0 0, 0 8px, 8px -8px, -8px 0;
  box-shadow: 0 4px 24px rgba(0,0,0,0.22);
  outline: 1px solid var(--border);
  display: none;
}
#frame img { display: block; width: 100%%; height: 100%%; }
#hud {
  position: fixed; right: 12px; bottom: 12px;
  display: flex; align-items: center; gap: 2px;
  background: var(--chrome); border: 1px solid var(--border);
  border-radius: 6px; padding: 2px; font-size: 11px;
}
#hud button {
  background: transparent; border: none; color: var(--muted);
  padding: 3px 7px; border-radius: 4px; cursor: pointer; font-size: 11.5px;
}
#hud button:hover { background: rgba(127,127,127,0.16); color: var(--text); }
</style>
</head>
<body>
<div id="stage"><div id="frame"><img id="img" draggable="false"></div></div>
<div id="hud">
  <button id="zout">−</button>
  <button id="zfit">100%%</button>
  <button id="zin">+</button>
</div>
<script>
(function() {
  const stage = document.getElementById('stage');
  const frame = document.getElementById('frame');
  const img = document.getElementById('img');
  const zfitBtn = document.getElementById('zfit');
  const steps = [0.05, 0.1, 0.25, 1/3, 0.5, 2/3, 1, 1.5, 2, 3, 4, 6, 8, 12, 16, 24, 32];
  let natW = 1, natH = 1, zoom = 0, panX = 0, panY = 0;
  let dragging = false, gx = 0, gy = 0;
  function post(msg) { window.location.href = 'mayoi-message:' + encodeURIComponent(JSON.stringify(msg)); }
  function fitScale() {
    const sw = stage.clientWidth || window.innerWidth || 800;
    const sh = stage.clientHeight || window.innerHeight || 600;
    const pad = (sw > 192 && sh > 192) ? 48 : 16;
    return Math.max(0.05, Math.min(1, (sw - pad) / natW, (sh - pad) / natH));
  }
  function curScale() { return zoom === 0 ? fitScale() : zoom; }
  function render(notify) {
    const sw = stage.clientWidth || 1, sh = stage.clientHeight || 1;
    const s = curScale();
    const iw = natW * s, ih = natH * s;
    const maxX = Math.max(iw - sw, 0) / 2, maxY = Math.max(ih - sh, 0) / 2;
    panX = Math.max(-maxX, Math.min(maxX, panX));
    panY = Math.max(-maxY, Math.min(maxY, panY));
    frame.style.width = natW + 'px';
    frame.style.height = natH + 'px';
    frame.style.transform = 'translate(' + ((sw - iw) / 2 + panX) + 'px,' + ((sh - ih) / 2 + panY) + 'px) scale(' + s + ')';
    img.style.imageRendering = s > 1 ? 'pixelated' : 'auto';
    const pct = Math.round(s * 100);
    zfitBtn.textContent = pct + '%%';
    if (notify) post({ w: natW, h: natH, zoom: pct });
  }
  function zoomAt(s, cx, cy) {
    const old = curScale();
    s = Math.max(steps[0], Math.min(steps[steps.length - 1], s));
    const sw = stage.clientWidth || 1, sh = stage.clientHeight || 1;
    const dx = cx - sw / 2 - panX, dy = cy - sh / 2 - panY;
    panX = cx - sw / 2 - dx * s / old;
    panY = cy - sh / 2 - dy * s / old;
    zoom = s;
    render(true);
  }
  window.__mayoiZoom = function(step) {
    if (step === 0) { zoom = 0; panX = 0; panY = 0; render(true); return; }
    const now = curScale();
    let next = now;
    if (step > 0) { for (const s of steps) { if (s > now * 1.001) { next = s; break; } } }
    else { for (let i = steps.length - 1; i >= 0; i--) { if (steps[i] < now * 0.999) { next = steps[i]; break; } } }
    zoomAt(next, stage.clientWidth / 2, stage.clientHeight / 2);
  };
  img.onload = function() {
    natW = img.naturalWidth || 1; natH = img.naturalHeight || 1;
    frame.style.display = 'block';
    render(true);
  };
  img.onerror = function() { post({ err: %q }); };
  stage.addEventListener('wheel', function(e) {
    e.preventDefault();
    if (e.ctrlKey || e.metaKey) zoomAt(curScale() * Math.exp(-e.deltaY / 200), e.clientX, e.clientY);
    else { panX -= e.deltaX; panY -= e.deltaY; render(false); }
  }, { passive: false });
  stage.addEventListener('mousedown', function(e) {
    if (e.button !== 0) return;
    dragging = true; gx = e.clientX; gy = e.clientY; stage.classList.add('dragging');
  });
  window.addEventListener('mousemove', function(e) {
    if (!dragging) return;
    panX += e.clientX - gx; panY += e.clientY - gy; gx = e.clientX; gy = e.clientY; render(false);
  });
  window.addEventListener('mouseup', function() { dragging = false; stage.classList.remove('dragging'); });
  stage.addEventListener('dblclick', function(e) {
    if (zoom === 0 && fitScale() < 1) zoomAt(1, e.clientX, e.clientY);
    else { zoom = 0; panX = 0; panY = 0; render(true); }
  });
  document.getElementById('zin').onclick = function() { window.__mayoiZoom(1); };
  document.getElementById('zout').onclick = function() { window.__mayoiZoom(-1); };
  zfitBtn.onclick = function() { window.__mayoiZoom(0); };
  window.addEventListener('resize', function() { render(true); });
  img.src = %s;
})();
</script>
</body>
</html>`, vars.BG, vars.Chrome, vars.Border, vars.Text, vars.Muted, vars.CheckA, vars.CheckB, locales.ErrUnsupportedImageFormat(), string(encodedURL))
}

// audioPreviewHTML builds a clean, themed HTML5 audio player page.
func audioPreviewHTML(name, ext, size, mediaURL string, vars previewCSSVars) string {
	return fmt.Sprintf(`<!doctype html>
<html>
<head>
<meta charset="utf-8">
<style>
html, body {
  margin: 0; padding: 0; width: 100%%; height: 100%%;
  background: %s; color: %s;
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  display: flex; align-items: center; justify-content: center;
}
.card {
  width: min(460px, 90vw);
  padding: 28px 28px 24px;
  border-radius: 12px;
  background: %s;
  border: 1px solid %s;
  display: flex; flex-direction: column; gap: 16px;
}
.head { display: flex; align-items: center; gap: 14px; }
.badge {
  width: 44px; height: 44px; border-radius: 10px; flex-shrink: 0;
  background: %s22; color: %s;
  display: flex; align-items: center; justify-content: center;
  font-weight: 700; font-size: 12px; letter-spacing: 0.4px;
}
.meta { min-width: 0; }
.name { font-size: 14px; font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.sub { font-size: 12px; color: %s; margin-top: 3px; }
audio { width: 100%%; outline: none; }
</style>
</head>
<body>
<div class="card">
  <div class="head">
    <div class="badge">%s</div>
    <div class="meta">
      <div class="name">%s</div>
      <div class="sub" id="sub">%s</div>
    </div>
  </div>
  <audio id="a" controls preload="metadata" src="%s"></audio>
</div>
<script>
(function() {
  const a = document.getElementById('a');
  const sub = document.getElementById('sub');
  const baseSub = sub.textContent;
  function post(msg) { window.location.href = 'mayoi-message:' + encodeURIComponent(JSON.stringify(msg)); }
  a.addEventListener('loadedmetadata', function() {
    const d = isFinite(a.duration) ? a.duration : 0;
    if (d > 0) {
      const m = Math.floor(d / 60), s = Math.floor(d %% 60);
      sub.textContent = (baseSub ? baseSub + ' · ' : '') + m + ':' + String(s).padStart(2, '0');
    }
    post({ duration: d });
  });
  a.addEventListener('error', function() {
    const code = a.error ? a.error.code : 0;
    post({ err: code ? ('audio error ' + code) : %q });
  });
})();
</script>
</body>
</html>`, vars.BG, vars.Text, vars.Chrome, vars.Border, vars.Accent, vars.Accent, vars.Muted,
		html.EscapeString(ext), html.EscapeString(name), html.EscapeString(size), html.EscapeString(mediaURL), locales.ErrUnsupportedAudioFormat())
}

// fontPreviewHTML builds an interactive @font-face specimen page.
func fontPreviewHTML(name, ext, size, fontURL string, vars previewCSSVars) string {
	return fmt.Sprintf(`<!doctype html>
<html>
<head>
<meta charset="utf-8">
<style>
@font-face {
  font-family: 'MayoiPreviewFont';
  src: url('%s');
  font-display: swap;
}
* { box-sizing: border-box; }
html, body {
  margin: 0; padding: 0; min-height: 100%%;
  background: %s; color: %s;
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
}
.wrap { max-width: 860px; margin: 0 auto; padding: 28px 32px 48px; }
.head { display: flex; align-items: baseline; gap: 12px; margin-bottom: 18px; }
.title { font-size: 18px; font-weight: 600; }
.pill {
  font-size: 11px; font-weight: 600; padding: 2px 7px; border-radius: 4px;
  background: %s22; color: %s;
}
.size { font-size: 12px; color: %s; }
.input {
  width: 100%%; padding: 9px 12px; border-radius: 7px;
  border: 1px solid %s; background: %s; color: %s;
  font-size: 13px; outline: none; margin-bottom: 24px;
}
.input:focus { border-color: %s; }
.row {
  display: flex; align-items: baseline; gap: 16px;
  padding: 10px 0; border-bottom: 1px solid %s;
}
.px { width: 42px; flex-shrink: 0; font-size: 11px; color: %s; font-variant-numeric: tabular-nums; }
.sample { font-family: 'MayoiPreviewFont', sans-serif; line-height: 1.35; word-break: break-word; }
.glyphs {
  margin-top: 26px; padding-top: 16px;
  font-family: 'MayoiPreviewFont', sans-serif; font-size: 22px; line-height: 1.7;
  letter-spacing: 0.06em; word-break: break-word;
}
.label { font-size: 11px; text-transform: uppercase; letter-spacing: 0.08em; color: %s; margin-bottom: 8px; font-family: -apple-system, sans-serif; }
</style>
</head>
<body>
<div class="wrap">
  <div class="head">
    <div class="title">%s</div>
    <div class="pill">%s</div>
    <div class="size">%s</div>
  </div>
  <input id="txt" class="input" type="text" value="The quick brown fox jumps over the lazy dog. 0123456789 敏捷的棕色狐狸">
  <div id="rows"></div>
  <div class="glyphs">
    <div class="label">%s</div>
    ABCDEFGHIJKLMNOPQRSTUVWXYZ<br>
    abcdefghijklmnopqrstuvwxyz<br>
    0123456789 !@#$%%^&amp;*()-_=+[]{};:'",.&lt;&gt;/?
  </div>
</div>
<script>
(function() {
  const sizes = [12, 16, 20, 28, 36, 48];
  const rows = document.getElementById('rows');
  const txt = document.getElementById('txt');
  const els = sizes.map(function(px) {
    const r = document.createElement('div');
    r.className = 'row';
    const l = document.createElement('div');
    l.className = 'px';
    l.textContent = px + 'px';
    const s = document.createElement('div');
    s.className = 'sample';
    s.style.fontSize = px + 'px';
    r.appendChild(l); r.appendChild(s); rows.appendChild(r);
    return s;
  });
  function sync() {
    const val = txt.value || 'The quick brown fox jumps over the lazy dog.';
    els.forEach(function(el) { el.textContent = val; });
  }
  txt.addEventListener('input', sync);
  sync();
})();
</script>
</body>
</html>`, html.EscapeString(fontURL), vars.BG, vars.Text, vars.Accent, vars.Accent, vars.Muted,
		vars.Border, vars.Chrome, vars.Text, vars.Accent, vars.Border, vars.Muted, vars.Muted,
		html.EscapeString(name), html.EscapeString(ext), html.EscapeString(size), html.EscapeString(locales.PrefOptDiffHighlightChar()))
}

// csvPreviewHTML builds a themed, sortable, filterable HTML table for CSV/TSV.
func csvPreviewHTML(rows [][]string, cols int, truncated bool, vars previewCSSVars) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<!doctype html>
<html>
<head>
<meta charset="utf-8">
<style>
* { box-sizing: border-box; }
html, body {
  margin: 0; padding: 0; width: 100%%; height: 100%%;
  background: %s; color: %s;
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  font-size: 12.5px; display: flex; flex-direction: column;
}
.bar {
  display: flex; align-items: center; gap: 10px; padding: 8px 14px;
  background: %s; border-bottom: 1px solid %s; flex-shrink: 0;
}
.bar input {
  width: 240px; padding: 4px 9px; border-radius: 5px;
  border: 1px solid %s; background: %s; color: %s;
  font-size: 12px; outline: none;
}
.bar input:focus { border-color: %s; }
.info { color: %s; font-size: 11.5px; font-variant-numeric: tabular-nums; margin-left: auto; }
.scroller { flex: 1; overflow: auto; }
table { border-collapse: collapse; width: max-content; min-width: 100%%; }
th, td {
  padding: 5px 11px; border-right: 1px solid %s; border-bottom: 1px solid %s;
  text-align: left; white-space: pre; max-width: 420px; overflow: hidden; text-overflow: ellipsis;
  font-variant-numeric: tabular-nums;
}
th {
  position: sticky; top: 0; z-index: 2;
  background: %s; font-weight: 600; cursor: pointer; user-select: none;
}
th:hover { color: %s; }
th.rn, td.rn {
  width: 44px; text-align: right; color: %s; background: %s;
  position: sticky; left: 0; z-index: 1; cursor: default;
}
th.rn { z-index: 3; }
tbody tr:nth-child(even) td:not(.rn) { background: rgba(127,127,127,0.04); }
tbody tr:hover td:not(.rn) { background: rgba(127,127,127,0.10); }
.sort-ind { margin-left: 5px; font-size: 10px; opacity: 0.7; }
</style>
</head>
<body>
<div class="bar">
  <input id="q" type="search" placeholder="%s">
  <div class="info" id="info"></div>
</div>
<div class="scroller">
<table id="t"><thead><tr><th class="rn">#</th>`,
		vars.BG, vars.Text, vars.Chrome, vars.Border,
		vars.Border, vars.BG, vars.Text, vars.Accent, vars.Muted,
		vars.Border, vars.Border, vars.Chrome, vars.Accent, vars.Muted, vars.Chrome,
		html.EscapeString(locales.PreviewFilterRows()))

	if len(rows) > 0 {
		for c := range cols {
			val := ""
			if c < len(rows[0]) {
				val = rows[0][c]
			}
			fmt.Fprintf(&b, `<th data-col="%d">%s<span class="sort-ind"></span></th>`, c, html.EscapeString(val))
		}
	}
	b.WriteString(`</tr></thead><tbody>`)
	for i := 1; i < len(rows); i++ {
		fmt.Fprintf(&b, `<tr><td class="rn">%d</td>`, i)
		for c := range cols {
			val := ""
			if c < len(rows[i]) {
				val = rows[i][c]
			}
			fmt.Fprintf(&b, `<td>%s</td>`, html.EscapeString(val))
		}
		b.WriteString(`</tr>`)
	}
	truncNote := ""
	if truncated {
		truncNote = locales.PreviewShowingFirstRows(strconv.Itoa(maxCSVPreviewRows))
	}
	fmt.Fprintf(&b, `</tbody></table></div>
<script>
(function() {
  const tbody = document.querySelector('#t tbody');
  const q = document.getElementById('q');
  const info = document.getElementById('info');
  const allRows = Array.from(tbody.rows);
  const rowsUnit = %q;
  const trunc = %q;
  let sortCol = -1, sortAsc = true;
  function updateInfo(shown) {
    info.textContent = shown + ' / ' + allRows.length + ' ' + rowsUnit + trunc;
  }
  updateInfo(allRows.length);
  q.addEventListener('input', function() {
    const term = q.value.trim().toLowerCase();
    let shown = 0;
    for (const tr of allRows) {
      const ok = !term || tr.textContent.toLowerCase().includes(term);
      tr.style.display = ok ? '' : 'none';
      if (ok) shown++;
    }
    updateInfo(shown);
  });
  document.querySelectorAll('#t thead th[data-col]').forEach(function(th) {
    th.addEventListener('click', function() {
      const col = Number(th.dataset.col);
      if (sortCol === col) sortAsc = !sortAsc; else { sortCol = col; sortAsc = true; }
      document.querySelectorAll('.sort-ind').forEach(function(el) { el.textContent = ''; });
      th.querySelector('.sort-ind').textContent = sortAsc ? '▲' : '▼';
      const sorted = allRows.slice().sort(function(a, b) {
        const av = (a.cells[col + 1] ? a.cells[col + 1].textContent : '').trim();
        const bv = (b.cells[col + 1] ? b.cells[col + 1].textContent : '').trim();
        const an = Number(av), bn = Number(bv);
        let cmp = (av !== '' && bv !== '' && !isNaN(an) && !isNaN(bn)) ? (an - bn) : av.localeCompare(bv);
        return sortAsc ? cmp : -cmp;
      });
      sorted.forEach(function(tr) { tbody.appendChild(tr); });
    });
  });
})();
</script>
</body>
</html>`, locales.PreviewRowsUnit(), truncNote)
	return b.String()
}

// webStatus draws the status bar items for a webPreview.
func (a *app) webStatus(c *ui.Context, v *viewer, item func(key, label, tip string, icon *ui.SVG, fn func())) {
	wp := v.web
	switch wp.kind {
	case webPreviewHTML:
		if wp.title != "" {
			item("title", wp.title, "", nil, nil)
		}
		item("preview", locales.PreviewHTML(), "", nil, nil)
		if v.size > 0 {
			item("size", sizeText(v.size), "", nil, nil)
		}
	case webPreviewSVG:
		if wp.w > 0 && wp.h > 0 {
			item("dims", fmt.Sprintf("%d × %d", wp.w, wp.h), "", nil, nil)
		} else if v.src != nil {
			item("dims", fmt.Sprintf("%d × %d", int(math.Round(float64(v.w))), int(math.Round(float64(v.h)))), "", nil, nil)
		}
		if wp.zoomPct > 0 {
			item("zoom", fmt.Sprintf("%d%%", wp.zoomPct), a.withKey(locales.FitToView(), "image.zoomReset"), nil, func() { wp.zoomWebView(0) })
		}
		item("preview", locales.PreviewSVG(), "", nil, nil)
	case webPreviewCSV:
		item("dims", locales.PreviewRowsCols(wp.rows, wp.cols), "", nil, nil)
		item("preview", locales.PreviewTable(), "", nil, nil)
	case webPreviewPDF:
		item("kind", "PDF", "", nil, nil)
		if v.size > 0 {
			item("size", sizeText(v.size), "", nil, nil)
		}
	case webPreviewAudio:
		if d := formatDuration(wp.duration); d != "" {
			item("duration", d, "", nil, nil)
		}
		if v.size > 0 {
			item("size", sizeText(v.size), "", nil, nil)
		}
	case webPreviewFont:
		if ext := strings.ToUpper(strings.TrimPrefix(filepath.Ext(v.path), ".")); ext != "" {
			item("kind", ext, "", nil, nil)
		}
		if v.size > 0 {
			item("size", sizeText(v.size), "", nil, nil)
		}
	case webPreviewImage:
		if wp.w > 0 && wp.h > 0 {
			item("dims", fmt.Sprintf("%d × %d", wp.w, wp.h), "", nil, nil)
		}
		if v.size > 0 {
			item("size", sizeText(v.size), "", nil, nil)
		}
		if wp.zoomPct > 0 {
			item("zoom", fmt.Sprintf("%d%%", wp.zoomPct), a.withKey(locales.FitToView(), "image.zoomReset"), nil, func() { wp.zoomWebView(0) })
		}
	}
}

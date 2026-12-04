package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mayoi/locales"
)

func TestHTMLPreviewLiveAndAssets(t *testing.T) {
	hs := newHarness(t, true)
	a, tt := hs.a, hs.tt
	htmlPath := hs.path("web/index.html")
	a.openFile(htmlPath, true)
	hs.settle()
	d := a.activeEditor()
	if d == nil || d.preview != nil || !canPreview(d.document) {
		t.Fatalf("expected previewable HTML editor, got %v", d)
	}
	if !tt.HasText("Show Preview (⇧⌘V)") {
		t.Fatalf("missing preview button in %q", tt.Texts())
	}

	a.run("view.togglePreview")
	hs.until("html preview loaded", func() bool {
		return d.preview != nil && d.preview.loaded && d.preview.web != nil && d.preview.web.url != ""
	})
	wp := d.preview.web
	if wp.kind != webPreviewHTML {
		t.Fatalf("kind=%v want webPreviewHTML", wp.kind)
	}

	// Main URL serves live HTML content.
	resp, err := http.Get(wp.url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "<title>Mayoi</title>") {
		t.Fatalf("status=%d body=%q", resp.StatusCode, string(body))
	}

	// Sibling CSS asset resolves relative to the HTML file's directory.
	cssURL := strings.TrimSuffix(wp.url, "index.html") + "style.css"
	respCSS, err := http.Get(cssURL)
	if err != nil {
		t.Fatal(err)
	}
	cssBody, _ := io.ReadAll(respCSS.Body)
	respCSS.Body.Close()
	if respCSS.StatusCode != http.StatusOK || !strings.Contains(string(cssBody), "color: #333") {
		t.Fatalf("css status=%d body=%q", respCSS.StatusCode, string(cssBody))
	}

	// Unsaved buffer edits update the served HTML live.
	d.edit(d.sel, textEdit{0, d.buf.Len(), "<!doctype html><h1>Live Edit</h1>"})
	hs.until("html live update", func() bool {
		r, err := http.Get(wp.url)
		if err != nil {
			return false
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		return strings.Contains(string(b), "Live Edit")
	})

	// Closing preview unregisters the route.
	savedURL := wp.url
	a.setPreview(d, false)
	hs.settle()
	respGone, err := http.Get(savedURL)
	if err != nil {
		t.Fatal(err)
	}
	respGone.Body.Close()
	if respGone.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after closing preview, got %d", respGone.StatusCode)
	}
}

func TestCSVPreview(t *testing.T) {
	hs := newHarness(t, true)
	a, tt := hs.a, hs.tt
	csvPath := hs.path("data.csv")
	if err := os.WriteFile(csvPath, []byte("Name,Score,City\nAlice,95,Singapore\nBob,88,Tokyo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.openFile(csvPath, true)
	hs.settle()
	d := a.activeEditor()
	if d == nil || !canPreview(d.document) {
		t.Fatalf("expected CSV to be previewable")
	}
	a.run("view.togglePreview")
	hs.until("csv preview loaded", func() bool {
		return d.preview != nil && d.preview.loaded && d.preview.web != nil
	})
	wp := d.preview.web
	if wp.rows != 2 || wp.cols != 3 {
		t.Fatalf("got %d rows × %d cols, want 2 × 3", wp.rows, wp.cols)
	}
	if !strings.Contains(wp.htmlBody, "<td>Alice</td>") || !strings.Contains(wp.htmlBody, "<td>Singapore</td>") {
		t.Fatalf("csv html missing expected cells")
	}
	if !tt.HasText("2 rows · 3 columns") {
		t.Fatalf("status bar missing row/col count in %q", tt.Texts())
	}
}

func TestComplexSVGValidationAndHTML(t *testing.T) {
	complexSVG := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 100"><style>.t{fill:#4af;font:bold 24px sans-serif}</style><text x="10" y="60" class="t">Mayoi</text></svg>`
	if err := validateSVGXML(complexSVG); err != nil {
		t.Fatalf("valid complex SVG rejected: %v", err)
	}
	if err := validateSVGXML(`<svg><rect></svg>`); err == nil {
		t.Fatalf("malformed SVG should fail validation")
	}
	page := svgPreviewHTML(complexSVG, previewCSSVars{BG: "#1e1e1e", Chrome: "#252526", Border: "#333", Text: "#fff", Muted: "#aaa", CheckA: "#2e2e2e", CheckB: "#262626"})
	if !strings.Contains(page, "__mayoiSetSVG") || !strings.Contains(page, "Mayoi") {
		t.Fatalf("svg preview page missing expected hooks")
	}
}

func TestStandaloneViewersPDFAndAudioAndFont(t *testing.T) {
	hs := newHarness(t, true)
	a := hs.a

	cases := []struct {
		name     string
		data     []byte
		wantKind webPreviewKind
		wantMIME string
		inline   bool
	}{
		{"report.pdf", []byte("%PDF-1.4\n%fake pdf\n"), webPreviewPDF, "application/pdf", true},
		{"track.mp3", []byte("ID3\x03\x00\x00\x00\x00\x00\x00fake-mp3"), webPreviewAudio, "audio/mpeg", false},
		{"ui.woff2", []byte("wOF2\x00\x01\x00\x00fake-font"), webPreviewFont, "font/woff2", false},
		{"favicon.ico", []byte{0, 0, 1, 0, 0, 0}, webPreviewImage, "image/x-icon", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := hs.path(tc.name)
			if err := os.WriteFile(p, tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			a.openFile(p, true)
			hs.until(tc.name+" loaded", func() bool {
				v := a.activeViewer()
				return v != nil && v.loaded && v.web != nil && v.web.url != ""
			})
			v := a.activeViewer()
			if a.activeEditor() != nil {
				t.Fatalf("%s opened as editor instead of viewer", tc.name)
			}
			if v.web.kind != tc.wantKind {
				t.Fatalf("%s kind=%v want %v", tc.name, v.web.kind, tc.wantKind)
			}
			resp, err := http.Get(v.web.url)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != string(tc.data) {
				t.Fatalf("%s status=%d bodyLen=%d", tc.name, resp.StatusCode, len(body))
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, tc.wantMIME) {
				t.Fatalf("%s Content-Type=%q want %q", tc.name, ct, tc.wantMIME)
			}
			if tc.inline && resp.Header.Get("Content-Disposition") != "inline" {
				t.Fatalf("%s missing Content-Disposition: inline", tc.name)
			}
			a.closeActive()
			hs.settle()
		})
	}
}

func TestOpenInDefaultApp(t *testing.T) {
	hs := newHarness(t, true)
	a, tt := hs.a, hs.tt

	// Command palette / action opens active file in default app.
	p := hs.path("web/index.html")
	a.openFile(p, true)
	hs.settle()
	a.run("file.openDefault")
	hs.settle()
	if !slices.Equal(hs.h.openedDefault, []string{p}) {
		t.Fatalf("openedDefault=%v want [%s]", hs.h.openedDefault, p)
	}

	// Breadcrumb button on previewable file opens in default app.
	if err := tt.Click(locales.OpenInDefaultApp()); err != nil {
		t.Fatalf("breadcrumb open default button missing: %v", err)
	}
	hs.settle()
	if len(hs.h.openedDefault) != 2 {
		t.Fatalf("expected 2 opens after clicking breadcrumb button, got %v", hs.h.openedDefault)
	}

	// Explorer context menu has Open in Default App.
	if err := tt.RightClick("main.go"); err != nil {
		t.Fatal(err)
	}
	if err := tt.ChooseMenuItem(locales.OpenInDefaultApp()); err != nil {
		t.Fatalf("explorer menu missing Open in Default App: %v", err)
	}
	hs.settle()
	if got := hs.h.openedDefault[len(hs.h.openedDefault)-1]; got != hs.path("main.go") {
		t.Fatalf("explorer menu opened %q want %q", got, hs.path("main.go"))
	}

	// Binary file error screen offers Open in Default App button.
	binPath := hs.path("archive.bin")
	if err := os.WriteFile(binPath, []byte("a\x00b\x00c"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.openFile(binPath, true)
	hs.settle()
	if err := tt.Click(locales.OpenInDefaultApp()); err != nil {
		t.Fatalf("binary file error screen missing Open in Default App button: %v", err)
	}
	hs.settle()
	if got := hs.h.openedDefault[len(hs.h.openedDefault)-1]; got != binPath {
		t.Fatalf("binary screen opened %q want %q", got, binPath)
	}

	// Failure from host.openDefault reports an error toast.
	hs.h.openDefaultErr = errors.New("no application registered")
	a.openDefault(binPath)
	hs.settle()
	if !tt.HasText(locales.FailOpen(filepath.Base(binPath), "no application registered")) {
		t.Fatalf("expected failure toast in %q", tt.Texts())
	}
}

func TestParseDelimitedTruncatesEarly(t *testing.T) {
	var b strings.Builder
	b.WriteString("a,b\n")
	for range maxCSVPreviewRows + 20 {
		b.WriteString("1,2\n")
	}
	rows, cols, truncated, err := parseDelimited(b.String(), ',')
	if err != nil {
		t.Fatalf("parseDelimited: %v", err)
	}
	if !truncated {
		t.Fatal("expected truncated = true")
	}
	if len(rows) != maxCSVPreviewRows || cols != 2 {
		t.Fatalf("got %d rows, %d cols; want %d, 2", len(rows), cols, maxCSVPreviewRows)
	}
}

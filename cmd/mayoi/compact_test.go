package main

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
)

// TestCompactViewToggleKeepsEditorState verifies that toggling Compact View
// expands the sidebar across the window, hides the right editor/diff pane,
// preserves open editor state (caret and undo history), and restores cleanly.
func TestCompactViewToggleKeepsEditorState(t *testing.T) {
	hs := newHarness(t, true)
	a, tt := hs.a, hs.tt
	a.openFile(hs.path("main.go"), true)
	hs.settle()
	tt.Type("// compact-check\n")
	hs.settle()
	caret := a.activeEditor().caret

	// Toggle Compact View on.
	a.run("view.compact")
	hs.settle()
	if !a.window.CompactView {
		t.Fatal("CompactView not enabled after view.compact")
	}
	if len(hs.h.compactResizes) != 1 || !hs.h.compactResizes[0] {
		t.Fatalf("compactResizes = %v, want [true]", hs.h.compactResizes)
	}
	if got := a.effectiveSidebarWidth(); got < 1100 {
		t.Errorf("effectiveSidebarWidth = %v in 1200pt Compact View, want ~1200", got)
	}
	if _, shown := tt.Find(a.withKey("Toggle Sidebar", "view.sidebar")); shown {
		t.Error("sidebar toggle button should hide in Compact View")
	}
	if _, shown := tt.Find("Compact View"); !shown {
		t.Error("Compact View button not shown in title bar")
	}

	// Toggle Compact View off: editor state and sidebar width restore.
	a.run("view.compact")
	hs.settle()
	if a.window.CompactView {
		t.Fatal("CompactView still enabled after second view.compact")
	}
	if len(hs.h.compactResizes) != 2 || hs.h.compactResizes[1] {
		t.Fatalf("compactResizes = %v, want [true false]", hs.h.compactResizes)
	}
	d := a.activeEditor()
	if d == nil || d.caret != caret {
		t.Fatalf("caret after restoring Compact View = %v, want %d", d, caret)
	}
	d.vscroll.Focus()
	hs.settle()
	tt.Key(ui.Cmd, ui.KeyZ)
	hs.settle()
	if strings.Contains(d.buf.String(), "// compact-check") {
		t.Error("undo history lost across Compact View toggle")
	}
}

// TestNarrowResponsiveAutoMode verifies automatic narrow layout thresholds
// with and without project tabs, and that the sidebar expands even if it
// was previously closed in wide mode.
func TestNarrowResponsiveAutoMode(t *testing.T) {
	hs := newHarness(t, true)
	a, tt := hs.a, hs.tt

	// Without project rail: 760pt stays wide, 540pt switches to narrow.
	tt.SetSize(760, 700)
	hs.settle()
	if a.isNarrow(a.lastWidth) {
		t.Fatal("760pt without project rail should remain wide")
	}

	a.window.SidebarClosed = true
	tt.SetSize(540, 700)
	hs.settle()
	if !a.isNarrow(a.lastWidth) {
		t.Fatal("540pt without project rail should switch to narrow")
	}
	if !tt.HasText("EXPLORER") {
		t.Errorf("sidebar should stay visible in narrow mode even when SidebarClosed was true: %q", tt.Texts())
	}
	if got := a.effectiveSidebarWidth(); got < 500 {
		t.Errorf("effectiveSidebarWidth = %v at 540pt, want ~540", got)
	}

	// With project rail: 720pt (half-screen on 14" laptop) auto-switches to narrow.
	a.settings.ProjectTabs = true
	a.rail = func(c *ui.Context) {
		a.railWidth = 180
		ui.Box(c.Key("rail")).Width(180).Shrink(0)
	}
	tt.SetSize(720, 700)
	hs.settle()
	if !a.isNarrow(a.lastWidth) {
		t.Fatal("720pt with project rail should switch to narrow")
	}
	if got := a.effectiveSidebarWidth(); got < 520 || got > 560 {
		t.Errorf("effectiveSidebarWidth = %v at 720pt with 180pt rail, want ~540", got)
	}

	// Widening back to 1100pt returns to wide layout.
	tt.SetSize(1100, 700)
	hs.settle()
	if a.isNarrow(a.lastWidth) {
		t.Fatal("1100pt should return to wide layout")
	}
}

package nativeui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// Markdown names are shown and edited without their extension. Keep the
// original spelling of the extension when renaming, including .MD.
func markdownExtension(path string) string {
	ext := filepath.Ext(path)
	switch strings.ToLower(ext) {
	case ".md", ".markdown", ".mdx":
		return ext
	}
	return ""
}

func (a *App) documentNameButton(c *ui.Context) {
	t := c.Theme()
	name := strings.TrimSuffix(a.displayName(), markdownExtension(a.path))
	label, tip := "重命名当前文档", "点击重命名"
	if a.path == "" {
		label, tip = "命名并保存文档", "点击命名并保存"
	}
	b := ui.ButtonBase(c).Height(28).MaxWidth(280).Shrink(1).Padding(0, 6).Margin(0, 0, 0, -6).
		Radius(6).Cursor(ui.CursorPointer).Label(label).Tooltip(tip)
	switch {
	case b.Pressed():
		b.Background(t.SurfacePressed)
	case b.Hovered():
		b.Background(t.SurfaceHover)
	}
	b.Children(func() {
		ui.Text(c, name).FontSize(13).FontWeight(600).SingleLine().Ellipsis("…")
	})
	b.OnClick(a.renameCurrentDocument)
}

func (a *App) renameCurrentDocument() {
	if a.path == "" {
		a.saveAs()
		return
	}
	a.beginRename(a.path)
}

func (a *App) beginRename(path string) {
	a.renamePath = path
	a.renameExt = ""
	if st, err := os.Stat(path); err == nil && !st.IsDir() {
		a.renameExt = markdownExtension(path)
	}
	a.renameValue = strings.TrimSuffix(filepath.Base(path), a.renameExt)
	a.renameError = ""
	a.renameOpen = true
	// The window comes up after this frame, not in the middle of building
	// it. Headless tests have no window; the show is a no-op there.
	if a.win != nil {
		a.win.Update(a.showRenameWindow)
	} else {
		a.showRenameWindow()
	}
	a.invalidate()
}

// renameWinSize is the rename dialog's own size: one title, one field, one
// answer, and room for an error line to appear in.
const (
	renameWinW = 420
	renameWinH = 250
)

// ensureRenameWindow creates the rename dialog's window when there is none.
// A little frameless child of the main window, out of the taskbar: the page
// behind stays alive, the system draws its shadow and its corners, and its
// header drags it — term-fleet's reach dialog is the shape this follows.
func (a *App) ensureRenameWindow() {
	if a.renameWin != nil || a.win == nil || a.win.IsDestroyed() {
		return
	}
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:                "重命名",
		Parent:               a.win,
		Width:                renameWinW,
		Height:               renameWinH,
		Hidden:               true,
		DisableResize:        true,
		SkipTaskbar:          true,
		BackgroundColor:      "light-dark(#f5f5f5, #1a1a1a)",
		Transparent:          true,
		Vibrancy:             cardVibrancy(a.cardBlur()),
		TitleBarStyle:        mygo.TitleBarHidden,
		TrafficLightPosition: &mygo.Point{X: 20, Y: 23},
		HideWindowButtons:    true,
		Content:              ui.View(a.renameWindowView),
	})
	win.OnClosed(func() {
		a.renameWin = nil
		// The system's close is an answer too: the question must not outlive
		// its window.
		if a.renameOpen {
			a.renameOpen = false
			a.renamePath, a.renameError = "", ""
			a.invalidate()
		}
	})
	a.renameWin = win
}

// showRenameWindow asks the rename window on screen, over the document it
// names. Tests run without real windows, and a nil one skips all of it.
func (a *App) showRenameWindow() {
	a.ensureRenameWindow()
	if a.renameWin != nil {
		a.renameWin.Show()
		a.renameWin.Focus()
	}
}

// hideRenameWindow puts the rename window away without destroying it.
func (a *App) hideRenameWindow() {
	if a.renameWin != nil {
		a.renameWin.Hide()
	}
}

// cancelRename puts the question away: no name has been chosen, the file
// stands as it was.
func (a *App) cancelRename() {
	a.renameOpen = false
	a.renamePath, a.renameError = "", ""
	// The window hides after this frame, not in the middle of building it —
	// the answer itself is what the build is for.
	if a.win != nil {
		a.win.Update(a.hideRenameWindow)
	}
	a.invalidate()
}

// renameWindowView is the rename dialog's whole view: the window is the
// dialog, its header drags it, and Escape answers it from inside.
func (a *App) renameWindowView(c *ui.Context) {
	if !a.renameOpen {
		return
	}
	if c.Shortcut(0, ui.KeyEscape) {
		a.cancelRename()
		return
	}
	t := c.Theme()
	if c.Vibrancy() {
		c.Root().Background(ui.Transparent)
	} else {
		c.Root().Background(a.windowBG())
	}
	ui.Column(c).Fill().Children(func() {
		ui.Row(c).Height(44).Shrink(0).Padding(0, 16).
			AlignItems(ui.Center).Cursor(ui.CursorGrab).DragWindow().Children(func() {
			ui.Text(c, "重命名").FontSize(14).FontWeight(600)
		})
		ui.Column(c).Grow(1).MinHeight(0).Padding(0, 16, 16, 16).Gap(10).Children(func() {
			ui.Text(c, "新名称").FontSize(12).TextColor(t.TextMuted)
			input := ui.TextInput(c, &a.renameValue).AutoFocus().Label("新名称").
				Invalid(a.renameError != "")
			if input.Changed() {
				a.renameError = ""
			}
			if a.renameExt != "" {
				ui.Text(c, "自动保留 "+a.renameExt+" 扩展名").FontSize(12).TextColor(t.TextMuted)
			}
			if a.renameError != "" {
				ui.Text(c, a.renameError).FontSize(12).TextColor(t.Danger)
			}
			// The answers sit at the foot of the card, wherever its height
			// ends up: the spacer takes what an error line leaves.
			ui.Spacer(c).Grow(1)
			ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
				if ui.Button(c, "取消").Clicked() {
					a.cancelRename()
				}
				if ui.PrimaryButton(c, "重命名").Clicked() || input.Submitted() {
					a.applyRename()
				}
			})
		})
	})
}

func (a *App) applyRename() {
	name := strings.TrimSpace(a.renameValue)
	if name == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\:*?"<>|`) || strings.ContainsFunc(name, unicode.IsControl) {
		a.renameError = "请输入有效的文件名，不要包含路径或特殊字符。"
		a.invalidate()
		return
	}
	old := a.renamePath
	if old == "" {
		return
	}
	if a.renameExt != "" {
		name = strings.TrimSuffix(name, markdownExtension(name)) + a.renameExt
	}
	newPath := filepath.Join(filepath.Dir(old), name)
	if newPath == old {
		a.cancelRename()
		return
	}
	// os.Rename can replace an existing file on Unix. A name conflict must
	// keep both documents and leave the dialog open for another name.
	if _, err := os.Lstat(newPath); !os.IsNotExist(err) {
		if err == nil {
			a.renameError = "这个名称已存在，请换一个名称。"
		} else {
			a.renameError = fmt.Sprintf("无法使用这个名称：%v", err)
		}
		a.invalidate()
		return
	}
	if err := os.Rename(old, newPath); err != nil {
		a.renameError = fmt.Sprintf("重命名失败：%v", err)
		a.invalidate()
		return
	}
	a.followRenamedPath(old, newPath)
	a.cancelRename()
	a.clearTreeCache()
	a.notice("已重命名")
	a.updateTitle()
	a.invalidate()
}

// The same dialog serves the file tree, so a renamed folder also updates
// any open document and recent entries inside it. The editor buffer and
// its undo history are left intact.
func (a *App) followRenamedPath(old, next string) {
	remap := func(path string) string {
		if path == "" {
			return path
		}
		rel, err := filepath.Rel(old, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return path
		}
		return filepath.Join(next, rel)
	}
	a.path = remap(a.path)
	a.selectedPath = remap(a.selectedPath)
	a.root = remap(a.root)
	for path, open := range a.expanded {
		if newPath := remap(path); newPath != path {
			delete(a.expanded, path)
			a.expanded[newPath] = open
		}
	}
	for i := range a.recents {
		a.recents[i].Path = remap(a.recents[i].Path)
	}
	_ = saveRecents(a.recents)
}

// Package nativeui is Muse's fully native shell: MyGo draws the window, the
// context panel and the Markdown editor, with no webview and
// no frontend build.
//
// The layout is a horizontal module bar, one shared context panel (files / outline
// / search / AI) and the editor card, which shows the document as Typora
// does: one surface the user writes on, rendered as it reads (package
// mdedit).
package nativeui

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"muse/internal/mdedit"
	"muse/internal/mdoc"
	"muse/internal/services"
)

const (
	railWidth      float32 = 56
	railButtonSize float32 = 34
	// railInset centres the 34px buttons in the 56px rail instead of letting
	// them hug the window edge: (56-34)/2 = 11px on each side.
	railInset = (railWidth - railButtonSize) / 2

	// canvasPadding is how far the editor card sits from the window's top,
	// right and bottom, and from the context panel; editorHeaderH is the
	// height of the 44px line the panel header and the editor header share.
	canvasPadding float32 = 8
	editorHeaderH float32 = 44

	// railGapY is the vertical rhythm between the rail's buttons.
	railGapY float32 = 4
	// cardBorder is the editor card's hairline. As in CSS it takes room
	// inside the card, so what the card holds sits 1 DIP inside the padding
	// the rest of the shell measures from.
	cardBorder float32 = 1
	// topLineCenter is the height every control on the window's first line
	// centres on: the rail's module buttons, the panel header's title and
	// close, the editor header's title and the window buttons alike.
	topLineCenter = canvasPadding + cardBorder + editorHeaderH/2

	// The context panel's width, as a drag at its edge moves it: between
	// these, and folding away when a drag releases past foldWidth.
	// panelDefaultWidth is the one width of every module: switching views
	// never resizes the panel, and so never reflows the editor beside it.
	panelDefaultWidth float32 = 268
	panelMinWidth     float32 = 224
	panelMaxWidth     float32 = 440
	panelFoldOn       float32 = 200
)

// panelView is the page the context panel shows.
type panelView int

const (
	panelFiles panelView = iota
	panelOutline
	panelAI
	panelSearch
)

// heading is one entry of the document outline.
type heading struct {
	level  int
	text   string
	offset int // where the heading's text starts in the source
}

// clipboardWrite is a seam for tests: the real clipboard waits on the app's
// main loop, which a headless test does not run.
var clipboardWrite = mygo.Clipboard.WriteText

// setAppAppearance tells the system which way to draw its own surfaces —
// the acrylic material behind the rail and the panel, the title bar — so
// they follow the theme the page draws instead of the desktop's. It is a
// seam for tests: the real call waits on the app's main loop, and there is
// nothing to restyle before the app is ready.
var setAppAppearance = func(s mygo.ThemeSource) {
	if mygo.App.IsReady() {
		mygo.Theme.SetSource(s)
	}
}

// Dialog seams keep the blocking desktop APIs testable and document that
// every call runs off the UI thread.
var (
	openDialog    = mygo.Dialog.Open
	saveDialog    = mygo.Dialog.Save
	messageDialog = mygo.Dialog.Message
	errorDialog   = mygo.Dialog.Error
	trashItem     = mygo.Shell.TrashItem
)

// App is the window's state: everything the view reads and the actions write.
type App struct {
	win *mygo.Window

	folderToggled map[string]time.Time

	// quick open (⌘O): fuzzy file jump inside the workspace
	quickOpen      bool
	quickOpenValue string
	quickOpenSel   int

	// command palette (⌘P): searchable menu actions
	cmdPalette bool
	cmdValue   string
	cmdSel     int

	// appearance
	themeMode int  // 0 pure white, 1 near black
	dark      bool // derived from themeMode for the view
	// themeApplied 是已经交给系统的主题；系统画的材料与标题栏跟随它，
	// 与页面所画的主题保持一致。-1 表示还没交过。
	themeApplied int

	// context panel
	panel      panelView
	panelOpen  bool
	panelWidth float32
	// panelW is the animated width the last frame drew, 0 when collapsed.
	// The canvas reads it instead of panelOpen so it moves with the slide
	// instead of jumping at the ends.
	panelW float32
	// sidebarProgress is the one animation clock shared by the rail and panel.
	// Keeping one clock prevents their independent layout animations from
	// briefly disagreeing while the editor card is moving beside them.
	sidebarProgress float32
	// pendingOpen 是窗口还没开起来时系统交来的文件路径：双击 .md 启动 Muse
	// 就是这样，文件比窗口先到。窗口一开就把它打开，不然用户看到的是一个
	// 空文档，而不是他双击的那个文件。
	pendingOpen string
	// railW is the animated width of the icon column, which folds away with
	// the panel: a fold is a way to get the sidebar out of the way, and the
	// rail is that sidebar's other half. It slides on the same clock as the
	// panel, so both leave together instead of the rail staying behind as a
	// strip of icons down the window's left edge.
	railW float32
	// panelDrag 累计一次边缘拖动，拖动期间面板宽度逐帧跟手；
	// panelNarrow 记录这次拖动已经越过了收起的阈值。
	panelDrag   float32
	panelNarrow bool
	// panelFoldedWidth 是拖到折叠之前的宽度。拖动把宽度实时钳进
	// [panelMinWidth, panelMaxWidth]，手指拖到阈值以下时 panelWidth 当场
	// 就被钳成最小值，折叠前的宽度必须在这里留一份——否则重新打开时读到的
	// 是钳过的值，每一次「拖到折叠再打开」都把宽度往最小值推一截，用户
	// 拖宽的面板会越用越窄且回不来。0 表示没有记：用 panelWidth 就好。
	panelFoldedWidth float32

	// workspace
	recents []recentEntry
	// dirMu 守住 dirs/isDir 两个树缓存：children 在渲染帧里跑，而
	// 打开文件夹的 goroutine 也写它们，headless 下这两者真的并发。
	dirMu sync.Mutex
	// mainMu 在 headless 下把 onMain 和渲染帧串起来：没有窗口事件循环
	// 时 onMain 就地执行，后台 Agent 会与测试的帧同时改编辑器和 AI
	// 状态；有窗口时 onMain 本来就在帧的线程上，锁空转。
	mainMu       sync.Mutex
	root         string
	dirs         map[string][]string
	isDir        map[string]bool
	expanded     map[string]bool
	fileList     ui.ListState
	selectedPath string

	// document: the editor owns the Markdown being written; source mirrors
	// it for what reads the document (saving, search, the AI's tools), and
	// every change goes through the editor, as a step of its undo.
	ed       *mdedit.Editor
	path     string
	source   string
	crlf     bool
	headings []heading
	dirty    bool

	// settings
	settingsOpen bool
	settingsTab  int
	// settingsWin is the settings window itself: settings are a window of
	// their own now, a child of the main window that the system drags — the
	// way Gloss's settings window and term-fleet's are. nil until the first
	// open and nil again once the system's close destroyed it; headless tests
	// never see one.
	settingsWin *mygo.Window
	fontSize    float64
	lineHeight  float64
	// revealMarkdownInFinder 是 revealCurrentMarkdown 探出去的那道口子：默认
	// 是 nil，也就是真的去 Finder 里显示。测试替掉它，才能断言「揭示的是哪个
	// 文件」而不真的弹一个 Finder 窗口。
	revealMarkdownInFinder func(path string)
	// markdownDefaultApp 是「设为默认」要交给 macOS 的应用包路径；空串表示
	// 当前不是从 .app 运行，没有 bundle 可交。markdownDefaultRequest 是
	// 按钮背后的系统调用，测试替掉它，headless 下不碰真的 NSWorkspace。
	markdownDefaultApp     string
	markdownDefaultRequest func(appPath string, done func(error)) error
	markdownDefaultBusy    bool
	markdownDefaultMsg     string

	// appearance: the editor card's translucency, the material behind it and
	// where a drag at its left edge left it. 0 与空串都是未设置，见
	// cardOpacity / cardBlur / cardWidth。
	cardOpacityPref float64
	cardBlurPref    string
	cardWidthPref   float32
	// cardDrag 累计一次左边缘拖动，拖动期间卡片宽度逐帧跟手。
	cardDrag float32

	// updates is the settings page's view of the updater. New() starts with
	// the unavailable controller so tests and headless builds can open the
	// page without registering the plugin; Run() swaps in the live one after
	// mygo.Use.
	updates updateController

	// updateInstalled and quitCanceled resume a relaunch that the dirty-
	// document guard interrupted: the updater installed an update and asked
	// the app to restart, the guard canceled that quit to ask about saving,
	// and the save dialog's answer decides whether to restart again. Both
	// are read and written on the main thread only.
	updateInstalled bool
	quitCanceled    bool

	// AI
	ai          aiSettings
	aiClient    *services.AI
	aiMessages  []chatMessage
	aiInput     string
	aiBusy      bool
	aiPhase     string // 流式进行中的一句话状态，如「深度思考中…」
	aiRequestID string
	aiErr       string
	aiScroll    ui.ScrollState
	aiStop      atomic.Bool
	// aiToolsUnsupported 由 Agent 循环置位：端点不支持 function
	// calling 时整个会话退回纯对话，只在循环 goroutine 上读写。
	aiToolsUnsupported bool
	// aiApprovals 是等待用户确认的工具调用（主线程读写）：调用 ID →
	// 决定通道，审批卡按钮经 decideApproval 递结果。
	aiApprovals map[string]chan approvalDecision
	// aiPerm 是修改类工具的权限预设（每次询问/完全访问/只读），
	// 会话内有效；审批卡上的「总是允许」会把它切到完全访问。
	aiPerm       aiPerm
	aiModels     []services.ProviderModel
	aiModelsBusy bool
	aiModelsErr  string
	// aiMdCache keeps the text of the last few Markdown parts parsed: a
	// frame that draws a part whose text has not changed does not parse it
	// again, as scrolling or a chunk arriving elsewhere redraws it.
	aiMdCache [8]aiMdEntry
	aiMdNext  int

	// search: the matches in the document, and the row chosen
	query       string
	matches     int
	searchHits  []searchHit
	searchState ui.ListState
	searchRow   int
	// searchKey is the query and source the hits were found for.
	searchKey [2]string
	// replaceWith is what the matches are replaced with.
	replaceWith string

	// outline rows
	outlineState ui.ListState
	outlineRow   int

	// status line
	status   string
	statusAt time.Time

	// blocking dialog guard: one native dialog at a time, never on the UI thread
	busy    bool
	closing bool

	// inline rename dialog
	renameOpen  bool
	renamePath  string
	renameValue string
	renameExt   string
	renameError string
	// renameWin is the rename dialog's own little window, like term-fleet's
	// reach dialog: nil in headless tests, nil again after the system's close
	// destroyed it.
	renameWin *mygo.Window
}

// New returns the app on an empty untitled document, with the panel on files.
func New() *App {
	a := &App{
		panel:        panelFiles,
		panelOpen:    true,
		panelWidth:   panelDefaultWidth,
		panelW:       panelDefaultWidth,
		railW:        railWidth,
		themeApplied: -1,
		dirs:         map[string][]string{},
		isDir:        map[string]bool{},
		expanded:     map[string]bool{},
		outlineRow:   -1,
		fontSize:     16,
		lineHeight:   1.75,
		recents:      loadRecents(),
		updates:      unavailableUpdates{},
		ai:           loadAISettings(),
		aiClient:     services.NewAI(),
		aiMessages:   loadAIChat(),

		markdownDefaultApp:     currentAppBundle(),
		markdownDefaultRequest: requestDefaultMarkdownApp,
	}
	if p := loadAppearance(); p.CardOpacity > 0 || p.CardBlur != "" || p.CardWidth > 0 {
		a.cardOpacityPref, a.cardBlurPref, a.cardWidthPref = p.CardOpacity, p.CardBlur, p.CardWidth
	}
	// 新窗口就是一张空白未命名文档：光标停在空段落里，直接就能写。
	a.ed = mdedit.New("", a.editorOptions())
	a.loadDoc("")
	return a
}

// ---------------------------------------------------------------------------
// View

func (a *App) View(c *ui.Context) {
	a.mainMu.Lock()
	defer a.mainMu.Unlock()
	a.applyTheme(c)
	target := float32(0)
	if a.panelOpen {
		target = 1
	}
	a.sidebarProgress = c.Root().AnimateTo("sidebar-progress", target, ui.Animation{Duration: 180 * time.Millisecond, Ease: ui.EaseOut})
	row := ui.Row(c).Fill()
	if c.Vibrancy() {
		// 亚克力在视图没画背景的地方透出来：轨道与面板后面是材料，
		// 编辑卡片仍是不透明的表面。材料只在支持它的窗口上有，其余
		// 平台画不透明的底色。
		c.Root().Background(ui.Transparent)
	} else {
		row.Background(a.windowBG())
	}
	row.Children(func() {
		a.rail(c)
		a.contextPanel(c)
		a.canvas(c)
	})

	a.windowControls(c)
	a.quickOpenDialog(c)
	a.commandPaletteDialog(c)
}

// windowBG is a single flat color, not a wash: the light side is a neutral
// canvas with a white editor card, the dark side a near-black canvas.
func (a *App) windowBG() ui.Color {
	if a.dark {
		return ui.Hex("#1a1a1a")
	}
	return ui.Hex("#f5f5f5")
}

func (a *App) applyTheme(c *ui.Context) {
	a.dark = a.themeMode == 1
	a.syncAppearance()
	t := *c.Theme()
	if a.dark {
		t.Dark = true
		t.Background = ui.Hex("#232328")
		t.Surface = ui.Hex("#2a2a30")
		t.SurfaceHover = ui.RGBA(255, 255, 255, 0.07)
		t.SurfacePressed = ui.RGBA(255, 255, 255, 0.12)
		t.Border = ui.RGBA(255, 255, 255, 0.07)
		t.Text = ui.Hex("#ececf0")
		t.TextMuted = ui.Hex("#a9a9b4")
		t.Accent = ui.Hex("#6b93ff")
		t.AccentHover = ui.Hex("#7fa3ff")
		t.AccentPressed = ui.Hex("#5580f0")
		t.AccentText = ui.Hex("#101014")
		t.Selection = ui.RGBA(107, 147, 255, 0.28)
		t.Focus = ui.Hex("#6b93ff")
	} else {
		t.Dark = false
		t.Background = ui.Hex("#ffffff")
		t.Surface = ui.Hex("#f3f3f6")
		t.SurfaceHover = ui.RGBA(0, 0, 0, 0.045)
		t.SurfacePressed = ui.RGBA(0, 0, 0, 0.08)
		t.Border = ui.RGBA(0, 0, 0, 0.07)
		t.Text = ui.Hex("#1d1d1f")
		t.TextMuted = ui.Hex("#6e6e78")
		t.Accent = ui.Hex("#3b6cf6")
		t.AccentHover = ui.Hex("#4d7cf7")
		t.AccentPressed = ui.Hex("#2f5ce0")
		t.AccentText = ui.Hex("#ffffff")
		t.Selection = ui.RGBA(59, 108, 246, 0.25)
		t.Focus = ui.Hex("#3b6cf6")
	}
	t.Radius = 7
	t.FontSize = 13
	c.SetTheme(&t)
}

// syncAppearance hands the theme to the system so its own surfaces follow:
// the acrylic behind the rail and the panel, and the title bar, are drawn
// by the desktop and would keep the desktop's appearance while the page
// switches to the other theme.
func (a *App) syncAppearance() {
	if a.themeApplied == a.themeMode {
		return
	}
	a.themeApplied = a.themeMode
	if a.themeMode == 1 {
		setAppAppearance(mygo.ThemeDark)
		return
	}
	setAppAppearance(mygo.ThemeLight)
}

// canvas is the floating editor card: 8px away from the window's top, right
// and bottom, and from the panel by whatever the drag at its left edge left.
// The rail and the panel paint nothing, so the window color — or the acrylic
// material — shows behind them.
func (a *App) canvas(c *ui.Context) {
	t := c.Theme()
	ui.Row(c).Grow(1).FillHeight().MinWidth(0).Padding(canvasPadding, canvasPadding, canvasPadding, a.canvasLeft(c)).Children(func() {
		// 卡片底色是主题的卡片色乘一个不透明度，材料在它背后透出来。拖动
		// 滑杆时底色跟着走，用 AnimateColor 补上过渡，不会一跳一跳的。
		card := ui.Column(c).Fill().Radius(14).Clip()
		card.Background(card.AnimateColor("card-bg", a.cardColor(t.Dark), ui.Animation{Duration: 140 * time.Millisecond}))
		if t.Dark {
			card.Border(1, ui.RGBA(236, 236, 240, 0.12)).
				Shadow(0, 1, 1, 0, ui.RGBA(0, 0, 0, 0.2)).
				Shadow(0, 4, 6, -3, ui.RGBA(0, 0, 0, 0.24))
		} else {
			card.Border(1, ui.RGBA(0, 0, 0, 0.06)).
				Shadow(0, 1, 2, 0, ui.RGBA(0, 0, 0, 0.07)).
				Shadow(0, 1, 6, 0, ui.RGBA(0, 0, 0, 0.035))
		}
		card.Children(func() {
			a.editorContent(c)
		})
		a.cardResizeHandle(c)
	})
}

// rail is the 56px icon-only column. Its background is the window color; the active
// view is a raised card, as the demo's chosen sidebar row is.
func (a *App) rail(c *ui.Context) {
	bar := c.TitleBar()
	// Keep the native traffic lights clear; module controls live in the
	// panel's horizontal toolbar.
	col := ui.Column(c).FillHeight()
	a.railW = railWidth * a.sidebarProgress
	col.Width(a.railW)
	col.Children(func() {
		ui.Box(c).Height(max(bar.Height, topLineCenter-railButtonSize/2)).DragWindow()
		ui.Spacer(c)
	})
}

// iconTint is the colour of the shell's line icons. In the light theme
// they keep the muted grey the labels use; on the dark shell that grey
// nearly vanishes, because the thin strokes antialias into the near-black
// surface, so they draw as a bright white there instead.
func iconTint(t *ui.Theme) ui.Color {
	if t.Dark {
		return ui.RGBA(255, 255, 255, 0.92)
	}
	return t.TextMuted
}

func (a *App) railButton(c *ui.Context, icon *ui.SVG, label string, active bool, fn func()) {
	t := c.Theme()
	b := ui.ButtonBase(c).Width(railButtonSize).Height(railButtonSize).Radius(8).Padding(0).
		Justify(ui.Center).AlignItems(ui.Center).Label(label).Description(label)
	switch {
	case active:
		if t.Dark {
			b.Background(ui.RGBA(255, 255, 255, 0.08))
		} else {
			b.Background(t.Background)
			b.Shadow(0, 0.5, 2, 0, ui.RGBA(0, 0, 0, 0.06))
		}
	case b.Hovered():
		b.Background(t.SurfaceHover)
	}
	b.OnClick(fn)
	b.Children(func() {
		el := ui.Icon(c, icon).Size(16, 16)
		if active {
			el.TextColor(t.Accent)
		} else {
			el.TextColor(iconTint(t))
		}
	})
	a.railTooltip(c, b, label)
}

// railTooltip shows the label to the right of the rail, where it does not
// cover the context panel's header or the rail's own icons.
func (a *App) railTooltip(c *ui.Context, anchor ui.Element, label string) {
	t := c.Theme()
	fill, text := t.Inverse, t.InverseText
	if fill == ui.Transparent {
		fill = t.Text
	}
	if text == ui.Transparent {
		text = t.Background
	}
	ui.TooltipBase(c, anchor, func(tip ui.Element) {
		tip.MaxWidth(220).Padding(5, 8).Radius(6).Background(fill).TextColor(text).
			FontSize(t.FontSize - 1)
		tip.Shadow(0, 2, 8, 0, ui.RGBA(0, 0, 0, 0.2))
		tip.Children(func() { ui.Text(c, label) })
		tip.AttachTo(anchor, ui.AnchorRight, ui.AnchorLeft).Margin(0, 0, 0, 6)
	})
}

// ---------------------------------------------------------------------------
// Context panel

func (a *App) contextPanel(c *ui.Context) {
	// The panel is always built so its width can slide instead of vanishing
	// from one frame to the next. The content keeps the full panel width and
	// the outer box clips it, so text does not reflow on the way.
	panel := ui.Column(c).Shrink(0).FillHeight().Clip()
	w := a.panelWidth * a.sidebarProgress
	a.panelW = w
	panel.Width(w)
	if w < 0.5 || !a.panelOpen {
		return
	}
	panel.Children(func() {
		ui.Column(c).Width(a.panelWidth).FillHeight().
			Padding(canvasPadding+cardBorder, 0, 0, 0).Children(func() {
			a.panelHeader(c)
			a.panelToolbar(c)
			ui.Column(c).Grow(1).MinHeight(0).Children(func() {
				switch a.panel {
				case panelFiles:
					a.filesView(c)
				case panelOutline:
					a.outlineView(c)
				case panelAI:
					a.aiView(c)
				case panelSearch:
					a.searchView(c)
				}
			})
			a.panelFooter(c)
			// The edge goes in last, so it hits above the content.
			if a.panelW > a.panelWidth-0.5 {
				a.panelResizeHandle(c)
			}
		})
	})
}

func (a *App) panelToolbar(c *ui.Context) {
	ui.Row(c).FillWidth().Height(railButtonSize).Shrink(0).Justify(ui.Start).Gap(4).Padding(0, 12).AlignItems(ui.Center).Children(func() {
		a.railButton(c, iconFiles, "文件", a.panelOpen && a.panel == panelFiles, func() { a.showPanel(panelFiles) })
		a.railButton(c, iconOutline, "大纲", a.panelOpen && a.panel == panelOutline, func() { a.showPanel(panelOutline) })
		a.railButton(c, iconSearch, "搜索", a.panelOpen && a.panel == panelSearch, func() { a.showPanel(panelSearch) })
		a.railButton(c, iconAI, "AI 助手", a.panelOpen && a.panel == panelAI, func() { a.showPanel(panelAI) })
	})
}

func (a *App) panelFooter(c *ui.Context) {
	themeIcon, themeLabel := iconMoon, "切换到深色"
	if a.dark {
		themeIcon, themeLabel = iconSun, "切换到浅色"
	}
	ui.Row(c).FillWidth().Height(34).Shrink(0).Justify(ui.End).AlignItems(ui.Center).Gap(2).Padding(0, 12, 8, 12).Children(func() {
		a.smallIcon(c, themeIcon, themeLabel, func() { a.themeMode = 1 - a.themeMode })
		a.smallIcon(c, iconSettings, "设置", a.openSettings)
	})
}

// cardResizeHandle is the editor card's left edge: a drag moves it, which
// narrows or widens the card against a panel that stays exactly where it
// was, so the material shows through the gap that opens between them. A
// double click puts the card back to following the panel.
func (a *App) cardResizeHandle(c *ui.Context) {
	// 手柄站在卡片左边缘上，跟着卡片走：卡片被拖窄之后它仍在卡片左边缘，
	// 而不是留在面板旁边。Absolute 的 Left 相对的是这一行 Row 的边框盒，
	// 卡片在自己内容盒里偏出 canvasLeft 那么远，所以这里要把那份补上。
	// 面板的手柄在自己右边缘同样宽的一行上，两行中间隔着那道缝，不重叠。
	h := ui.Box(c).Key("card-resize").Absolute().Left(a.canvasLeft(c) - cardResizeGrab).
		Top(canvasPadding + cardBorder + editorHeaderH).
		Bottom(0).Width(cardResizeGrab).Cursor(ui.CursorResizeEW).Label("调整卡片宽度")
	if dx, _, ok := h.Dragged(); ok {
		if a.cardDrag == 0 {
			// 拖动的起点是按下时卡片的真实左边缘，不是「没拖过时的那 8px」：
			// 取后者的话，一次拖动越过下限就被钳住，指针继续往右卡片也不动。
			a.cardDrag = a.cardLeft(c)
		}
		a.cardDrag += dx
		a.setCardWidth(a.clampCardLeft(a.cardDrag, c))
	} else if a.cardDrag != 0 {
		a.cardDrag = 0
	}
	if h.DoubleClicked() {
		a.setCardWidth(0)
	}
}

// panelResizeHandle is the panel's right edge, which a drag moves, a double
// click puts back at the module's width, and a drag released past the fold
// collapses.
func (a *App) panelResizeHandle(c *ui.Context) {
	h := ui.Box(c).Key("panel-resize").Absolute().Left(a.panelWidth - 8).
		Top(canvasPadding + cardBorder + editorHeaderH).
		Bottom(0).Width(8).Cursor(ui.CursorResizeEW).Label("调整面板宽度")
	if dx, _, ok := h.Dragged(); ok {
		if a.panelDrag == 0 {
			a.panelDrag = a.panelWidth
			// 拖动开始时的宽度就是折叠后要还回去的那个：此刻还没被钳过。
			a.panelFoldedWidth = a.panelWidth
		}
		a.panelDrag += dx
		a.panelNarrow = a.panelDrag < panelFoldOn
		a.panelWidth = min(max(a.panelDrag, panelMinWidth), panelMaxWidth)
	} else if a.panelDrag != 0 {
		a.panelDrag = 0
		if a.panelNarrow {
			a.panelNarrow = false
			// 折叠动画从拖动前的真实宽度开始，而不是从拖动过程中
			// 钳住的最小宽度开始。这个宽度也会在重新打开时还回来。
			if a.panelFoldedWidth > panelMinWidth {
				a.panelWidth = a.panelFoldedWidth
			}
			a.collapsePanel()
			return
		}
		// 没折叠：这次拖动定的宽度就是以后的宽度，折叠前的记录清掉。
		a.panelFoldedWidth = 0
	}
	if h.DoubleClicked() {
		a.panelWidth = a.panelTargetWidth()
		a.invalidate()
	}
}

// panelHeader is the line over the context panel: the module names show on
// the rail, so the line holds only the way to fold the panel away, and the
// room to drag the window.
func (a *App) panelHeader(c *ui.Context) {
	bar := c.TitleBar()
	left := float32(12)
	if extra := bar.Left - railWidth + 8; extra > left {
		left = extra
	}
	ui.Row(c).Height(editorHeaderH).Shrink(0).Padding(0, 12, 0, left).Gap(4).DragWindow().
		AlignItems(ui.Center).Children(func() {
		ui.Spacer(c)
		a.smallIcon(c, iconPanelLeftClose, "收起侧栏", a.collapsePanel)
	})
}

func (a *App) smallIcon(c *ui.Context, icon *ui.SVG, label string, fn func()) {
	t := c.Theme()
	b := ui.ButtonBase(c).Width(26).Height(26).Radius(6).Padding(0).
		Justify(ui.Center).AlignItems(ui.Center).Label(label).Tooltip(label)
	if b.Hovered() {
		b.Background(t.SurfaceHover)
	}
	b.OnClick(fn)
	b.Children(func() { ui.Icon(c, icon).Size(16, 16).TextColor(iconTint(t)) })
}

// filesView draws the workspace tree. Directories open lazily; the list builds
// only the rows in view, so a large repository is still quick.
func (a *App) filesView(c *ui.Context) {
	t := c.Theme()
	if a.root == "" {
		ui.Column(c).Fill().Center().Gap(10).Padding(20).Children(func() {
			ui.Icon(c, iconFolderOpen).Size(30, 30).TextColor(iconTint(t))
			// 一个入口、一个按钮：文件与文件夹都会结束空态；下拉里还有
			// 最近打开过的记录，点一下直接回到那里。
			open := ui.Button(c, "打开文件或文件夹")
			open.Menu(func(m *ui.Menu) {
				if m.Item("打开文件…").Chosen() {
					a.openFileDialog()
				}
				if m.Item("打开文件夹…").Chosen() {
					a.openFolderDialog()
				}
				live, labels := a.liveRecents()
				if len(live) > 0 {
					m.Separator()
					for i, r := range live {
						entry := r
						if m.Item(labels[i]).Chosen() {
							a.openRecent(entry)
						}
					}
				}
			})
		})
		return
	}

	// 新建文件/新建文件夹在列表内容顶部成排展示（Obsidian 的资源管理器
	// 头部方式），落在选中的文件夹里；未选中任何目录时落在根目录。
	ui.Row(c).Shrink(0).Padding(6, 10, 4, 6).Gap(2).AlignItems(ui.Center).Children(func() {
		a.smallIcon(c, iconFilePlus, "新建文件", func() { a.newFileIn(a.createTarget()) })
		a.smallIcon(c, iconFolderPlus, "新建文件夹", func() { a.newFolderIn(a.createTarget()) })
		ui.Spacer(c)
		a.smallIcon(c, iconChevronDown, "全部折叠", a.collapseAll)
	})

	rows := a.fileRows()
	if len(rows) == 0 {
		ui.Column(c).Fill().Center().Gap(6).Padding(20).Children(func() {
			ui.Text(c, "没有可编辑的文本文件").FontSize(12).TextColor(t.TextMuted)
			ui.Text(c, "支持 md / txt / json 等文本类型").FontSize(10.5).TextColor(t.TextMuted)
		})
		return
	}
	ui.List(c, &a.fileList, len(rows), func(i int) {
		r := rows[i]
		row := ui.Row(c).Height(28).Radius(6).Gap(5).
			Padding(0, 8, 0, 4+float32(r.depth*14)).Cursor(ui.CursorPointer)
		switch {
		case r.path == a.selectedPath:
			if t.Dark {
				row.Background(ui.RGBA(255, 255, 255, 0.08))
			} else {
				row.Background(t.Background)
				row.Shadow(0, 0.5, 2, 0, ui.RGBA(0, 0, 0, 0.06))
			}
		case !r.dir && r.path == a.path:
			// 当前打开的文件在树里保持高亮（Obsidian 式）。
			row.Background(t.SurfaceHover)
		case row.Hovered():
			row.Background(t.SurfaceHover)
		}
		row.Children(func() {
			if r.dir {
				if a.expanded[r.path] {
					ui.Icon(c, iconChevronDown).Size(12, 12).TextColor(iconTint(t))
				} else {
					ui.Icon(c, iconChevron).Size(12, 12).TextColor(iconTint(t))
				}
				ui.Icon(c, iconFolder).Size(14, 14).TextColor(iconTint(t))
			} else {
				ui.Box(c).Width(12)
				ui.Icon(c, iconFile).Size(14, 14).TextColor(iconTint(t))
			}
			ui.Text(c, filepath.Base(r.path)).FontSize(12.5).TextColor(t.Text).
				SingleLine().Ellipsis("…")
		})
		row.OnClick(func() {
			if r.dir {
				// 双击的第二下不算：连点不再表现为"展开又立刻折叠"。
				if last, ok := a.folderToggled[r.path]; ok && time.Since(last) < 300*time.Millisecond {
					return
				}
				a.folderToggled[r.path] = time.Now()
				a.expanded[r.path] = !a.expanded[r.path]
			} else {
				a.selectedPath = r.path
				a.requestOpen(r.path)
			}
		})
		a.fileMenu(c, row, r.path)
	}).Grow(1).Padding(0, 8).Gap(1)
}

type fileRow struct {
	path  string
	depth int
	dir   bool
}

func (a *App) fileRows() []fileRow {
	var out []fileRow
	if a.root == "" {
		return nil
	}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		for _, p := range a.children(dir) {
			a.dirMu.Lock()
			dir := a.isDir[p]
			a.dirMu.Unlock()
			out = append(out, fileRow{path: p, depth: depth, dir: dir})
			if dir && a.expanded[p] {
				walk(p, depth+1)
			}
		}
	}
	walk(a.root, 0)
	return out
}

func (a *App) outlineView(c *ui.Context) {
	t := c.Theme()
	if len(a.headings) == 0 {
		ui.Column(c).Fill().Center().Padding(20).Children(func() {
			ui.Text(c, "这篇文档还没有标题").FontSize(12).TextColor(t.TextMuted)
		})
		return
	}
	current := -1
	for i, h := range a.headings {
		if h.offset <= a.ed.Caret() {
			current = i
		}
	}
	if current >= 0 {
		a.outlineRow = current
	}
	ui.List(c, &a.outlineState, len(a.headings), func(i int) {
		h := a.headings[i]
		row := ui.Row(c).Height(26).Radius(6).Padding(0, 8, 0, 6+float32(h.level-1)*14).
			Gap(7).AlignItems(ui.Center).Cursor(ui.CursorPointer)
		switch {
		case i == a.outlineRow:
			row.Background(t.SurfaceHover)
		case row.Hovered():
			row.Background(t.SurfaceHover)
		}
		row.Children(func() {
			// 层级条：H1 实心强调点，深层弱化为细条，替代整行大色块
			if i == a.outlineRow {
				ui.Box(c).Width(2.5).Height(14).Radius(1.5).Background(t.Accent)
			} else {
				ui.Box(c).Width(2.5).Height(14).Radius(1.5).Opacity(0)
			}
			label := ui.Text(c, h.text).SingleLine().Ellipsis("…")
			switch {
			case h.level == 1:
				label.FontSize(12.5).FontWeight(600).TextColor(t.Text)
			case h.level == 2:
				label.FontSize(12).FontWeight(500).TextColor(t.Text)
			default:
				label.FontSize(11.5).TextColor(t.TextMuted)
			}
		})
		row.OnClick(func() {
			a.outlineRow = i
			a.ed.ScrollToOffset(h.offset)
			a.ed.Focus()
		})
	}).Grow(1).Padding(0, 8).Gap(0)
}

// snippetParts splits a search snippet at the first case-insensitive
// occurrence of the query: before, match, after. match is "" when the
// snippet no longer contains the query.
func snippetParts(snippet, query string) (string, string, string) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return snippet, "", ""
	}
	lower := strings.ToLower(snippet)
	idx := strings.Index(lower, q)
	if idx < 0 {
		return snippet, "", ""
	}
	return snippet[:idx], snippet[idx : idx+len(q)], snippet[idx+len(q):]
}

func (a *App) searchView(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Fill().Padding(10).Gap(8).Children(func() {
		ui.TextInput(c, &a.query).Placeholder("在当前文档中查找").Label("查找")
		a.refreshSearch()
		if a.query == "" {
			ui.Text(c, "输入关键词，点击结果跳到对应位置").FontSize(11.5).TextColor(t.TextMuted).Wrap()
			return
		}
		if a.matches == 0 {
			ui.Text(c, "没有匹配").FontSize(11.5).TextColor(t.TextMuted)
			return
		}
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.TextInput(c, &a.replaceWith).Placeholder("替换为").Label("替换为").Grow(1).MinWidth(0)
			if ui.Button(c, "替换").Clicked() {
				a.replaceHit()
			}
			if ui.Button(c, "全部").Tooltip("全部替换").Clicked() {
				a.replaceAllHits()
			}
		})
		ui.Textf(c, "%d 处匹配", a.matches).FontSize(11).TextColor(t.TextMuted)
		ui.List(c, &a.searchState, len(a.searchHits), func(i int) {
			row := ui.Row(c).Height(28).Radius(6).Padding(0, 8).Cursor(ui.CursorPointer)
			switch {
			case i == a.searchRow:
				if t.Dark {
					row.Background(ui.RGBA(255, 255, 255, 0.08))
				} else {
					row.Background(t.Background)
					row.Shadow(0, 0.5, 2, 0, ui.RGBA(0, 0, 0, 0.06))
				}
			case row.Hovered():
				row.Background(t.SurfaceHover)
			}
			row.Children(func() {
				// 行内关键词强调色高亮（首个命中，大小写不敏感）。
				before, hit, after := snippetParts(a.searchHits[i].snippet, a.query)
				ui.Text(c, before).FontSize(11.5).TextColor(t.Text)
				if hit != "" {
					ui.Text(c, hit).FontSize(11.5).FontWeight(620).TextColor(t.Accent)
				}
				ui.Text(c, after).FontSize(11.5).TextColor(t.Text)
			})
			row.OnClick(func() { a.goToHit(i) })
		}).Grow(1).Gap(1)
	})
}

// searchHit is one match of the search in the document.
type searchHit struct {
	start, end int
	snippet    string
}

// refreshSearch finds the query in the document again when either changed,
// and shows the matches in the editor.
func (a *App) refreshSearch() {
	key := [2]string{a.query, a.source}
	if key == a.searchKey {
		return
	}
	a.searchKey = key
	a.searchHits = findHits(a.source, a.query)
	a.matches = len(a.searchHits)
	if a.searchRow >= a.matches {
		a.searchRow = -1
	}
	ranges := make([]mdedit.Range, len(a.searchHits))
	for i, h := range a.searchHits {
		ranges[i] = mdedit.Range{Start: h.start, End: h.end}
	}
	a.ed.SetHighlights(ranges, a.searchRow)
}

// goToHit selects match i in the editor.
func (a *App) goToHit(i int) {
	if i < 0 || i >= len(a.searchHits) {
		return
	}
	a.searchRow = i
	h := a.searchHits[i]
	ranges := make([]mdedit.Range, len(a.searchHits))
	for k, x := range a.searchHits {
		ranges[k] = mdedit.Range{Start: x.start, End: x.end}
	}
	a.ed.SetHighlights(ranges, i)
	a.ed.Select(h.start, h.end)
	a.ed.Focus()
}

// replaceHit replaces the chosen match, or the first, and goes to the next.
func (a *App) replaceHit() {
	i := max(a.searchRow, 0)
	if i >= len(a.searchHits) {
		return
	}
	h := a.searchHits[i]
	a.ed.Replace(h.start, h.end, a.replaceWith)
	a.docChanged()
	a.refreshSearch()
	if a.matches > 0 {
		a.goToHit(min(i, a.matches-1))
	}
}

// replaceAllHits replaces every match, as one step of undo.
func (a *App) replaceAllHits() {
	if len(a.searchHits) == 0 {
		return
	}
	var b strings.Builder
	at := 0
	for _, h := range a.searchHits {
		b.WriteString(a.source[at:h.start])
		b.WriteString(a.replaceWith)
		at = h.end
	}
	b.WriteString(a.source[at:])
	n := len(a.searchHits)
	a.editDoc(b.String())
	a.refreshSearch()
	a.notice(fmt.Sprintf("已替换 %d 处", n))
}

// findHits returns the matches of query in src, ignoring case, at most 500,
// each with the line it is on, cut for a row.
func findHits(src, query string) []searchHit {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	hay, needle := src, q
	if lower := strings.ToLower(src); len(lower) == len(src) {
		hay, needle = lower, strings.ToLower(q)
	}
	var out []searchHit
	for from := 0; len(out) < 500; {
		i := strings.Index(hay[from:], needle)
		if i < 0 {
			break
		}
		s := from + i
		e := s + len(needle)
		out = append(out, searchHit{start: s, end: e, snippet: hitSnippet(src, s, e)})
		from = e
	}
	return out
}

// hitSnippet is the line around a match, trimmed and cut to about 60
// characters around it: enough to recognise the passage.
func hitSnippet(src string, s, e int) string {
	ls := strings.LastIndexByte(src[:s], '\n') + 1
	le := len(src)
	if k := strings.IndexByte(src[e:], '\n'); k >= 0 {
		le = e + k
	}
	line := []rune(strings.TrimSpace(src[ls:le]))
	if len(line) <= 60 {
		return string(line)
	}
	at := len([]rune(strings.TrimLeft(src[ls:s], " \t")))
	from := max(0, min(at-20, len(line)-60))
	out := string(line[from:min(from+60, len(line))])
	if from > 0 {
		out = "…" + out
	}
	if from+60 < len(line) {
		out += "…"
	}
	return out
}

// ---------------------------------------------------------------------------
// Editor

func (a *App) editorContent(c *ui.Context) {
	ui.Column(c).Fill().Children(func() {
		a.editorHeader(c)
		a.ed.SetOptions(a.editorOptions())
		a.ed.View(c).Grow(1)
	})
}

func (a *App) editorHeader(c *ui.Context) {
	t := c.Theme()
	// Windows and Linux put the view's own window buttons at the top right
	// (frame.go); the header keeps them clear. macOS keeps the system's
	// traffic lights at the left, and c.TitleBar says how much they take.
	bar := c.TitleBar()
	padRight := 18 + bar.Right
	if controlsAtRight {
		padRight += windowButtonsRoom
	}
	// 左边要避开 macOS 的红绿灯：它们画在窗口左上角，卡片折叠后贴到窗口
	// 左边，标题行就压在它们身上——所以这里按 TitleBar().Left 让位，和面板
	// 头部是同一套做法。8 是卡片自己的边距，红绿灯比它宽多少就再让多少。
	padLeft := float32(40)
	if !a.panelOpen {
		padLeft = max(8, bar.Left)
	}
	ui.Row(c).Height(editorHeaderH).Shrink(0).Padding(0, padRight, 0, padLeft).Gap(8).
		DragWindow().
		AlignItems(ui.Center).Children(func() {
		// The panel's reopen slot: the icon that brings the panel back
		// keeps this room at the header's left whether it shows or not,
		// so the title never slides when the panel folds away.
		if !a.panelOpen {
			a.smallIcon(c, iconPanelLeftOpen, "打开侧栏", func() { a.showPanel(a.panel) })
		}
		a.documentNameButton(c)
		if a.dirty {
			ui.Box(c).Size(6, 6).Radius(3).Background(t.Accent)
		}
		if a.path != "" {
			ui.Row(c).Gap(4).Padding(2, 6).Radius(6).Background(t.Surface).Children(func() {
				ui.Icon(c, iconFolder).Size(11, 11).TextColor(iconTint(t))
				ui.Text(c, a.location()).FontSize(11).TextColor(t.TextMuted).SingleLine().Ellipsis("…")
			})
		}
		ui.Spacer(c)
		chars, _, lines := countText(a.source)
		if a.status != "" {
			ui.Text(c, a.status).FontSize(11).TextColor(t.TextMuted).SingleLine().Ellipsis("…")
		}
		ui.Textf(c, "%d 字 · %d 行", chars, lines).FontSize(11).TextColor(t.TextMuted)
		if a.dirty {
			a.smallIcon(c, iconSave, "保存", func() { a.save() })
		}
	})
}

// ---------------------------------------------------------------------------
// Files

func (a *App) setWorkspace(root string) {
	a.root = root
	a.dirMu.Lock()
	a.dirs = map[string][]string{}
	a.isDir = map[string]bool{}
	a.dirMu.Unlock()
	a.expanded = map[string]bool{}
	a.fileList = ui.ListState{}
	a.selectedPath = ""
	a.children(root)
	a.addRecent(root, true)
	a.panel = panelFiles
	a.panelOpen = true
}

func (a *App) children(dir string) []string {
	a.dirMu.Lock()
	defer a.dirMu.Unlock()
	if entries, ok := a.dirs[dir]; ok {
		return entries
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		a.dirs[dir] = nil
		return nil
	}
	names := make([]string, 0, len(des))
	for _, de := range des {
		name := de.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" {
			continue
		}
		path := filepath.Join(dir, name)
		if de.IsDir() {
			a.isDir[path] = true
			names = append(names, path)
			continue
		}
		if isEditableFile(path) {
			names = append(names, path)
		}
	}
	sort.SliceStable(names, func(i, j int) bool {
		di, dj := a.isDir[names[i]], a.isDir[names[j]]
		if di != dj {
			return di
		}
		return strings.ToLower(filepath.Base(names[i])) < strings.ToLower(filepath.Base(names[j]))
	})
	a.dirs[dir] = names
	return names
}

func (a *App) startBusy() {
	if a.busy {
		return
	}
	a.busy = true
	if a.win != nil {
		a.win.Invalidate()
	}
}

// finish runs the state change on the UI thread and clears the busy guard.
// Every blocking desktop dialog runs in a goroutine: MyGo's dialogs wait for
// the main loop, so calling one from a click callback deadlocks the window.
func (a *App) onMain(fn func()) {
	if a.win == nil {
		// Headless: there is no event loop to post to, so the caller is a
		// background goroutine. Serialize with the frame it would race.
		a.mainMu.Lock()
		defer a.mainMu.Unlock()
		fn()
		return
	}
	mygo.RunOnMain(fn)
}

func (a *App) finish(fn func()) {
	a.onMain(func() {
		if fn != nil {
			fn()
		}
		a.busy = false
		if a.win != nil {
			a.win.Invalidate()
		}
	})
}

func (a *App) snapshotDoc() (dirty bool, name, path, source string) {
	a.onMain(func() {
		dirty, name, path, source = a.dirty, a.displayName(), a.path, a.diskSource()
	})
	return
}

func (a *App) openFolderDialog() {
	if a.busy {
		return
	}
	a.startBusy()
	go func() {
		paths, err := openDialog(mygo.OpenDialogOptions{
			Parent:    a.win,
			Title:     "打开文件夹",
			Directory: true,
		})
		a.finish(func() {
			if err == nil && len(paths) > 0 {
				a.setWorkspace(paths[0])
			}
		})
	}()
}

func (a *App) openFileDialog() {
	if a.busy {
		return
	}
	a.startBusy()
	go func() {
		paths, err := openDialog(mygo.OpenDialogOptions{
			Parent: a.win,
			Title:  "打开文本文件",
			Filters: []mygo.FileFilter{
				{Name: "文本文件", Extensions: textFileFilter()},
			},
		})
		if err != nil || len(paths) == 0 {
			a.finish(nil)
			return
		}
		if !a.confirmDiscardOffUI() {
			a.finish(nil)
			return
		}
		data, err := os.ReadFile(paths[0])
		if err != nil {
			errorDialog("打开失败", err.Error())
			a.finish(nil)
			return
		}
		if !isTextData(data) {
			errorDialog("无法打开", "这个文件不是文本文件。")
			a.finish(nil)
			return
		}
		a.finish(func() { a.applyOpen(paths[0], string(data)) })
	}()
}

func (a *App) openPathNow(path string) {
	if !isEditableFile(path) {
		a.notice("不支持的文件类型：" + filepath.Base(path))
		a.invalidate()
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		a.notice(fmt.Sprintf("打开失败：%v", err))
		a.invalidate()
		return
	}
	if !isTextData(data) {
		a.notice("这个文件不是文本文件：" + filepath.Base(path))
		a.invalidate()
		return
	}
	a.applyOpen(path, string(data))
	a.invalidate()
}

// openFileFromSystem opens a path the system handed over: a .md double-clicked
// in the Finder, dropped on the Dock icon, or passed on the command line. It is
// requestOpen — the same confirm-if-dirty, same unsupported-type notice — because
// a file from the system is a file the user asked to open, exactly as one picked
// in the panel is.
//
// mygo delivers it on the main thread, and it can arrive before the window
// exists: the file then waits until the window opens, so launching Muse by
// double-clicking shows that file rather than an empty document.
func (a *App) openFileFromSystem(path string) {
	if a.win == nil || a.win.IsDestroyed() {
		a.pendingOpen = path
		return
	}
	a.requestOpen(path)
}

// requestOpen opens a path from the UI. A clean document opens at once; an
// edited one asks first, with the dialog off the UI thread.
func (a *App) requestOpen(path string) {
	if !isEditableFile(path) {
		a.notice("不支持的文件类型：" + filepath.Base(path))
		a.invalidate()
		return
	}
	if !a.dirty {
		a.openPathNow(path)
		return
	}
	if a.win == nil || a.busy {
		return
	}
	a.startBusy()
	go func() {
		if !a.confirmDiscardOffUI() {
			a.finish(nil)
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			errorDialog("打开失败", err.Error())
			a.finish(nil)
			return
		}
		a.finish(func() { a.applyOpen(path, string(data)) })
	}()
}

func (a *App) applyOpen(path, data string) {
	a.path = path
	a.selectedPath = path
	a.loadDoc(data)
	a.dirty = false
	a.updateTitle()
	a.addRecent(path, false)
	a.ed.Focus()
}

func (a *App) newDoc() {
	if !a.dirty {
		a.resetDoc()
		return
	}
	if a.busy {
		return
	}
	a.startBusy()
	go func() {
		if !a.confirmDiscardOffUI() {
			a.finish(nil)
			return
		}
		a.finish(a.resetDoc)
	}()
}

func (a *App) resetDoc() {
	a.path = ""
	a.selectedPath = ""
	a.loadDoc("")
	a.dirty = false
	a.updateTitle()
	a.ed.Focus()
}

func (a *App) save() {
	if a.path == "" {
		a.saveAs()
		return
	}
	if !isEditableFile(a.path) {
		a.notice("不支持的文件类型：" + filepath.Base(a.path))
		a.invalidate()
		return
	}
	if err := os.WriteFile(a.path, []byte(a.diskSource()), 0o644); err != nil {
		a.notice(fmt.Sprintf("保存失败：%v", err))
	} else {
		a.dirty = false
		a.notice("已保存")
	}
	a.updateTitle()
	a.invalidate()
}

// confirmDiscardOffUI asks about an edited document without blocking the UI
// thread. It runs in a goroutine; every state change hops back to the main
// thread. It returns true when it is safe to replace the document.
func (a *App) confirmDiscardOffUI() bool {
	dirty, name, path, source := a.snapshotDoc()
	if !dirty {
		return true
	}
	res, err := messageDialog(mygo.MessageOptions{
		Parent:        a.win,
		Type:          mygo.MessageWarning,
		Message:       "要保存对「" + name + "」的更改吗？",
		Detail:        "如果不保存，更改会丢失。",
		Buttons:       []string{"保存", "不保存", "取消"},
		DefaultButton: 0,
		CancelButton:  2,
	})
	if err != nil || res.Button == 2 {
		return false
	}
	if res.Button == 1 {
		a.onMain(func() { a.dirty = false })
		return true
	}
	savePath := path
	if savePath == "" {
		var defaultName string
		a.onMain(func() { defaultName = a.suggestedFileName() })
		savePath, err = saveDialog(mygo.SaveDialogOptions{
			Parent:      a.win,
			Title:       "保存文件",
			DefaultPath: defaultName,
			Filters:     []mygo.FileFilter{{Name: "文本文件", Extensions: textFileFilter()}},
		})
		if err != nil || savePath == "" {
			return false
		}
	}
	if !isEditableFile(savePath) {
		errorDialog("无法保存", "请选择文本文件扩展名。")
		return false
	}
	if err := os.WriteFile(savePath, []byte(source), 0o644); err != nil {
		errorDialog("保存失败", err.Error())
		return false
	}
	a.onMain(func() {
		a.path = savePath
		a.selectedPath = savePath
		a.dirty = false
		a.updateTitle()
	})
	return true
}

func (a *App) saveAs() {
	if a.busy {
		return
	}
	var name, source string
	a.onMain(func() {
		name = a.suggestedFileName()
		if a.path != "" {
			name = filepath.Base(a.path)
		}
		source = a.diskSource()
	})
	a.startBusy()
	go func() {
		path, err := saveDialog(mygo.SaveDialogOptions{
			Parent:      a.win,
			Title:       "保存文件",
			DefaultPath: name,
			Filters:     []mygo.FileFilter{{Name: "文本文件", Extensions: textFileFilter()}},
		})
		if err != nil || path == "" {
			a.finish(nil)
			return
		}
		if !isEditableFile(path) {
			errorDialog("无法保存", "请选择文本文件扩展名。")
			a.finish(nil)
			return
		}
		if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
			errorDialog("保存失败", err.Error())
			a.finish(nil)
			return
		}
		a.finish(func() {
			a.path = path
			a.selectedPath = path
			a.dirty = false
			a.updateTitle()
			a.clearTreeCache()
		})
	}()
}

// collapseAll folds every expanded directory in the tree.
func (a *App) collapseAll() {
	for p := range a.expanded {
		a.expanded[p] = false
	}
	a.folderToggled = map[string]time.Time{}
	a.invalidate()
}

// createTarget is where panel "new" actions land: the selected folder when
// one is selected, otherwise the workspace root.
func (a *App) createTarget() string {
	a.dirMu.Lock()
	isDir := a.isDir[a.selectedPath]
	a.dirMu.Unlock()
	if a.selectedPath != "" && isDir {
		return a.selectedPath
	}
	return a.root
}

func (a *App) newFileIn(dir string) {
	path := uniquePath(dir, "未命名", ".md")
	if err := os.WriteFile(path, []byte(""), 0o644); err != nil {
		a.notice(fmt.Sprintf("新建失败：%v", err))
		a.invalidate()
		return
	}
	a.clearTreeCache()
	a.requestOpen(path)
}

func (a *App) newFolderIn(dir string) {
	path := uniquePath(dir, "新建文件夹", "")
	if err := os.Mkdir(path, 0o755); err != nil {
		a.notice(fmt.Sprintf("新建失败：%v", err))
	} else {
		a.clearTreeCache()
	}
	a.invalidate()
}

func (a *App) clearTreeCache() {
	a.dirMu.Lock()
	a.dirs = map[string][]string{}
	a.isDir = map[string]bool{}
	a.dirMu.Unlock()
}

// fileMenu is the file tree's context menu: directory actions, path copying
// (relative or absolute), rename, trash and reveal.
func (a *App) fileMenu(c *ui.Context, row ui.Element, path string) {
	row.ContextMenu(func(m *ui.Menu) {
		a.dirMu.Lock()
		isDir := a.isDir[path]
		a.dirMu.Unlock()
		if isDir {
			if m.Item("新建文件").Chosen() {
				a.newFileIn(path)
			}
			if m.Item("新建文件夹").Chosen() {
				a.newFolderIn(path)
			}
			m.Separator()
		}
		if m.Item("复制相对路径").Chosen() {
			a.copyPath(path, true)
		}
		if m.Item("复制绝对路径").Chosen() {
			a.copyPath(path, false)
		}
		m.Separator()
		if m.Item("重命名…").Chosen() {
			a.beginRename(path)
		}
		if m.Item("移到废纸篓").Chosen() {
			a.trash(path)
		}
		m.Separator()
		if m.Item("在 Finder 中显示").Chosen() {
			mygo.Shell.ShowItemInFolder(path)
		}
	})
}

func (a *App) copyPath(path string, relative bool) {
	text := path
	if relative {
		if rel, err := filepath.Rel(a.root, path); err == nil && !strings.HasPrefix(rel, "..") {
			text = rel
		}
	}
	clipboardWrite(text)
	if relative {
		a.notice("已复制相对路径")
	} else {
		a.notice("已复制绝对路径")
	}
	a.invalidate()
}

func (a *App) trash(path string) {
	if a.busy {
		return
	}
	a.startBusy()
	go func() {
		name := filepath.Base(path)
		res, err := messageDialog(mygo.MessageOptions{
			Parent:        a.win,
			Type:          mygo.MessageWarning,
			Message:       "确定把「" + name + "」移到废纸篓？",
			Detail:        "可以从废纸篓恢复。",
			Buttons:       []string{"移到废纸篓", "取消"},
			DefaultButton: 0,
			CancelButton:  1,
		})
		if err != nil || res.Button != 0 {
			a.finish(nil)
			return
		}
		if err := trashItem(path); err != nil {
			errorDialog("删除失败", err.Error())
			a.finish(nil)
			return
		}
		a.finish(func() {
			if a.path == path {
				a.path = ""
				a.selectedPath = ""
				a.loadDoc("")
				a.dirty = false
				a.updateTitle()
			}
			a.clearTreeCache()
			a.notice("已移到废纸篓")
		})
	}()
}

func uniquePath(dir, base, ext string) string {
	path := filepath.Join(dir, base+ext)
	for i := 2; ; i++ {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return path
		}
		path = filepath.Join(dir, fmt.Sprintf("%s %d%s", base, i, ext))
	}
}

// ---------------------------------------------------------------------------
// Settings

// settingsWinSize is the settings window's own size. It no longer takes the
// main window's: a window of its own is as big as the forms need, and the
// person sizes it after that.
const (
	settingsWinW    = 820
	settingsWinH    = 620
	settingsWinMinW = 720
	settingsWinMinH = 460
)

// ensureSettingsWindow creates the settings window when there is none: the
// first open, and again after the system's close destroyed it. It is a child
// of the main window, framed exactly as the main window is — the same hidden
// title bar, the same per-platform controls — so the two windows read as one
// app. term-fleet's settings window and Gloss's are the shape this follows;
// the lesson both paid for is that the frame options must be copied whole,
// not half, and that every way out of settings funnels into one answer.
func (a *App) ensureSettingsWindow() {
	if a.settingsWin != nil || a.win == nil || a.win.IsDestroyed() {
		return
	}
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:                "设置",
		Parent:               a.win,
		Width:                settingsWinW,
		Height:               settingsWinH,
		MinWidth:             settingsWinMinW,
		MinHeight:            settingsWinMinH,
		BackgroundColor:      "light-dark(#f5f5f5, #1a1a1a)",
		Transparent:          true,
		Vibrancy:             cardVibrancy(a.cardBlur()),
		TitleBarStyle:        mygo.TitleBarHidden,
		TitleBarHeight:       44,
		TrafficLightPosition: &mygo.Point{X: 20, Y: 23},
		HideWindowButtons:    controlsAtRight,
		Content:              ui.View(a.settingsWindowView),
	})
	win.OnClosed(func() {
		a.settingsWin = nil
		// The system's close is closing settings. The ways out of settings
		// must funnel into one answer, or the state outlives its window.
		if a.settingsOpen {
			a.settingsOpen = false
			a.invalidate()
		}
	})
	// The maximize control's drawing follows the window's state, and the
	// state can change from outside the view (a double click on the header).
	win.OnMaximize(a.invalidate)
	win.OnUnmaximize(a.invalidate)
	a.settingsWin = win
}

// showSettingsWindow asks the settings window on screen. Tests run without
// real windows, and a nil one skips all of it.
func (a *App) showSettingsWindow() {
	a.ensureSettingsWindow()
	if a.settingsWin != nil {
		a.settingsWin.Show()
		a.settingsWin.Focus()
	}
}

// hideSettingsWindow puts the settings window away without destroying it: it
// comes back where it was, at the size it was.
func (a *App) hideSettingsWindow() {
	if a.settingsWin != nil {
		a.settingsWin.Hide()
	}
}

// closeSettings puts settings away. Every way out funnels here — the header's
// ✕, Escape, the system's close through its own OnClosed — because paths that
// do not meet turn into a window that is gone while the state stays.
func (a *App) closeSettings() {
	if !a.settingsOpen {
		return
	}
	a.settingsOpen = false
	// The window hides after this frame, not in the middle of building it.
	if a.win != nil {
		a.win.Update(a.hideSettingsWindow)
	}
	a.invalidate()
}

// settingsWindowView is the settings window's whole view: framed as the main
// window is, the header drags the window itself and yields to the system's
// controls, and the pages keep their navigation and cards. The window is the
// settings surface — no wash over the page behind, because there is no page
// under it at all.
func (a *App) settingsWindowView(c *ui.Context) {
	if !a.settingsOpen {
		return
	}
	if c.Shortcut(0, ui.KeyEscape) {
		a.closeSettings()
		return
	}
	t := c.Theme()
	// 材料与主窗口同一套：acrylic 在视图没画背景的地方透出来，不支持的
	// 平台画不透明的底色。
	if c.Vibrancy() {
		c.Root().Background(ui.Transparent)
	} else {
		c.Root().Background(a.windowBG())
	}
	// The header is the window's title bar: it drags the window itself, its
	// left end yields to macOS's traffic lights (c.TitleBar reports the room),
	// and its right end carries the window's own controls on Windows and
	// Linux. Copying the main window's frame whole — not half — is the lesson
	// Gloss's settings window paid for.
	bar := c.TitleBar()
	var padRight float32 = 16
	hasControls := controlsAtRight && a.settingsWin != nil
	if hasControls {
		padRight += windowButtonsRoom
	}
	ui.Column(c).Fill().Children(func() {
		ui.Row(c).Height(44).Shrink(0).Padding(0, padRight, 0, max(16, bar.Left)).Gap(10).
			AlignItems(ui.Center).Cursor(ui.CursorGrab).DragWindow().Children(func() {
			ui.Text(c, "设置").FontSize(14).FontWeight(600)
			ui.Text(c, "更改会立即生效").FontSize(11.5).TextColor(t.TextMuted)
			ui.Spacer(c)
			if hasControls {
				windowButtonControls(c, a.settingsWin)
			} else {
				// No frame to hang the window's own controls on — the headless
				// tests' case — where the ✕ stays the way out.
				a.smallIcon(c, iconClose, "关闭设置", func() { a.closeSettings() })
			}
		})
		ui.Row(c).Fill().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
			// Left navigation, 184px.
			ui.Column(c).Width(184).Shrink(0).FillHeight().Padding(0, 8, 8, 4).Gap(2).Children(func() {
				ui.Text(c, "外观").FontSize(11).FontWeight(600).TextColor(t.TextMuted).Padding(10, 10, 4, 10)
				a.settingsNavItem(c, "主题", 0)
				a.settingsNavItem(c, "排版", 1)
				a.settingsNavItem(c, "模型", 2)
				ui.Text(c, "应用").FontSize(11).FontWeight(600).TextColor(t.TextMuted).Padding(10, 10, 4, 10)
				a.settingsNavItem(c, "应用更新", 3)
			})
			// Right content card, with its own 44px page header.
			ui.Column(c).Grow(1).MinWidth(0).FillHeight().Padding(0, 8, 8, 8).Children(func() {
				card := ui.Column(c).FillWidth().FillHeight().Radius(14).Clip().
					Background(t.Surface).Border(1, t.Border)
				card.Children(func() {
					title := "主题"
					switch a.settingsTab {
					case 1:
						title = "排版"
					case 2:
						title = "模型"
					case 3:
						title = "应用更新"
					}
					ui.Row(c).Height(44).Shrink(0).Padding(0, 18).AlignItems(ui.Center).
						BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
						ui.Text(c, title).FontSize(15).FontWeight(650)
					})
					ui.Scroll(c).Fill().Children(func() {
						ui.Column(c).FillWidth().Padding(18).Gap(18).Children(func() {
							switch a.settingsTab {
							case 0:
								a.appearanceSettings(c)
							case 1:
								a.typographySettings(c)
							case 2:
								a.modelSettings(c)
							default:
								a.updateSettings(c)
							}
						})
					})
				})
			})
		})
		footer := "设置会立即生效"
		if a.settingsTab == 2 {
			footer = "模型设置保存后生效"
		}
		ui.Row(c).Height(34).Shrink(0).Padding(0, 16).Gap(7).AlignItems(ui.Center).
			BorderWidth(1, 0, 0, 0).BorderColor(t.Border).Children(func() {
			ui.Box(c).Size(6, 6).Radius(3).Background(t.TextMuted)
			ui.Text(c, footer).FontSize(11.5).TextColor(t.TextMuted)
		})
	})
}

func (a *App) settingsNavItem(c *ui.Context, label string, tab int) {
	t := c.Theme()
	b := ui.ButtonBase(c).Width(168).Height(32).Padding(0, 10).Radius(7).Label(label)
	switch {
	case a.settingsTab == tab:
		if t.Dark {
			b.Background(ui.RGBA(255, 255, 255, 0.08))
		} else {
			b.Background(t.Background).Border(1, t.Border)
		}
	case b.Hovered():
		b.Background(t.SurfaceHover)
	}
	b.OnClick(func() { a.settingsTab = tab })
	b.Children(func() {
		ui.Text(c, label).FontSize(13).TextColor(t.Text)
	})
}

// settingsGroup is the inset panel the settings pages group their rows in.
func settingsGroup(c *ui.Context, title string, fn func()) {
	t := c.Theme()
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		if title != "" {
			ui.Text(c, title).FontSize(12).FontWeight(600).TextColor(t.TextMuted).Padding(0, 4)
		}
		ui.Column(c).FillWidth().Radius(12).Background(t.Surface).Padding(4, 16).Children(fn)
	})
}

func settingsRow(c *ui.Context, label, detail string, control func()) {
	t := c.Theme()
	ui.Row(c).FillWidth().Padding(11, 0).Gap(16).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(3).Children(func() {
			ui.Text(c, label).FontSize(13.5).TextColor(t.Text)
			if detail != "" {
				ui.Text(c, detail).FontSize(12).TextColor(t.TextMuted).Wrap()
			}
		})
		ui.Row(c).Shrink(0).Gap(8).AlignItems(ui.Center).Children(control)
	})
}

func (a *App) appearanceSettings(c *ui.Context) {
	t := c.Theme()
	blur := cardBlurIndex(a.cardBlur())
	settingsGroup(c, "", func() {
		a.settingsDivider(c, false)
		settingsRow(c, "主题", "Rex 色洗的浅色或深色；编辑器、上下文栏与弹层同步切换。", func() {
			ui.Segmented(c, &a.themeMode, "浅色", "深色").Label("主题")
		})
		a.settingsDivider(c, true)
		settingsRow(c, "卡片不透明度", "编辑器卡片透出多少桌面材料；颜色跟着主题走，能调的只有透多少。", func() {
			ui.Textf(c, "%.0f%%", a.cardOpacity()*100).FontSize(12).TextColor(t.TextMuted).Width(38)
			if ui.Slider(c, &a.cardOpacityPref, minCardOpacity, 1).Width(190).Label("卡片不透明度").Changed() {
				a.setCardOpacity(a.cardOpacityPref)
			}
		})
		a.settingsDivider(c, true)
		settingsRow(c, "背景材料", "卡片背后的材料强度：无就是窗口底色，等同于不透明。", func() {
			if ui.Segmented(c, &blur, "无", "弱", "中", "强").Label("背景材料").Changed() {
				a.setCardBlur(cardBlurChoices[blur].id)
			}
		})
	})
	ui.Text(c, "native 渲染与编辑器共用同一套颜色；切换后立即生效。").
		FontSize(11.5).TextColor(t.TextMuted).Padding(0, 4)
	settingsGroup(c, "Markdown", func() {
		a.settingsDivider(c, false)
		detail := a.markdownDefaultNote()
		if a.markdownDefaultMsg != "" {
			detail = a.markdownDefaultMsg
		}
		settingsRow(c, "Markdown 默认打开方式", detail, func() {
			switch {
			case a.markdownDefaultBusy:
				ui.Text(c, "等待系统确认…").FontSize(12).TextColor(t.TextMuted)
			case a.markdownDefaultApp != "" && a.markdownDefaultRequest != nil:
				if ui.Button(c, "设为默认").Clicked() {
					a.setMarkdownAsDefault()
				}
			}
			if a.path == "" {
				// 没有文档就没有文件可揭示；有「设为默认」时不需要再解释
				// 什么，没有时才说清楚下一步。
				if a.markdownDefaultApp == "" || a.markdownDefaultRequest == nil {
					ui.Text(c, "先保存文档").FontSize(12).TextColor(t.TextMuted)
				}
				return
			}
			if ui.Button(c, "在 Finder 中显示").Clicked() {
				a.revealCurrentMarkdown()
			}
		})
	})
}

// markdownDefaultNote says what this row can do. macOS owns the choice of
// default app and asks before changing it; there is no default-apps settings
// page. A running .app can be handed to the system from here. A bundle-less
// `go run` cannot, and then Finder's Get Info is the way.
func (a *App) markdownDefaultNote() string {
	if a.markdownDefaultApp == "" {
		return "当前不是从 Muse.app 运行，设不了系统默认。打包后的 Muse 才能用这个按钮；也可以在 Finder 里选中 .md 按 ⌘I，在「打开方式」里改。"
	}
	return "点「设为默认」让 macOS 把 .md 交给 Muse。系统会弹出确认框，确认后双击 .md 就直接打开 Muse；也可以在 Finder 里按 ⌘I 手动改。"
}

func (a *App) typographySettings(c *ui.Context) {
	settingsGroup(c, "", func() {
		a.settingsDivider(c, false)
		settingsRow(c, "字号", "编辑器正文的基准字号。", func() {
			ui.Textf(c, "%.0fpx", a.fontSize).FontSize(12).TextColor(c.Theme().TextMuted).Width(38)
			ui.Slider(c, &a.fontSize, 12, 22).Width(190).Label("字号")
		})
		a.settingsDivider(c, true)
		settingsRow(c, "行高", "正文的行距倍数。", func() {
			ui.Textf(c, "%.1f", a.lineHeight).FontSize(12).TextColor(c.Theme().TextMuted).Width(38)
			ui.Slider(c, &a.lineHeight, 1.4, 2.2).Width(190).Label("行高")
		})
	})
}

// settingsDivider draws the hairline between rows, never above the first or
// below the last, as the platform's settings windows do.
func (a *App) settingsDivider(c *ui.Context, between bool) {
	if between {
		ui.Box(c).FillWidth().Height(1).Background(c.Theme().Border)
	}
}

// ---------------------------------------------------------------------------
// The document

// revealCurrentMarkdown shows the document being edited in the Finder, where
// macOS also lets you change which app opens a .md by hand: select the file,
// press ⌘I, and pick an app under "Open with". The settings row's 设为默认
// button asks the system directly when Muse runs from a .app; this Finder
// route remains for the bundle-less case and as the manual fallback. A
// document that has never been saved has no path, so there is nothing to
// reveal and nothing happens.
func (a *App) revealCurrentMarkdown() {
	if a.path == "" {
		return
	}
	if a.revealMarkdownInFinder != nil {
		a.revealMarkdownInFinder(a.path)
		return
	}
	mygo.Shell.ShowItemInFolder(a.path)
}

// setMarkdownAsDefault hands this running Muse.app to macOS. The system asks
// the user before changing a handler, so this returns while the answer is
// still outstanding; done fires after that answer.
func (a *App) setMarkdownAsDefault() {
	if a.markdownDefaultBusy || a.markdownDefaultApp == "" || a.markdownDefaultRequest == nil {
		return
	}
	a.markdownDefaultBusy = true
	a.markdownDefaultMsg = ""
	err := a.markdownDefaultRequest(a.markdownDefaultApp, func(err error) {
		a.onMain(func() {
			a.markdownDefaultBusy = false
			if err != nil {
				a.markdownDefaultMsg = "没有改成：" + err.Error()
			} else {
				a.markdownDefaultMsg = "已设为默认。双击 .md 会打开 Muse。"
			}
			a.invalidate()
		})
	})
	if err != nil {
		// 请求根本没送到系统，别再等一个不会来的 completion。
		a.markdownDefaultBusy = false
		a.markdownDefaultMsg = "没有改成：" + err.Error()
	}
}

// docDir is the folder images and links of the document resolve in.
func (a *App) docDir() string {
	if a.path != "" {
		return filepath.Dir(a.path)
	}
	return a.root
}

// editorOptions are the editor's options, from the settings and the
// document being edited.
func (a *App) editorOptions() mdedit.Options {
	return mdedit.Options{
		FontSize:         float32(a.fontSize),
		LineHeight:       float32(a.lineHeight),
		BaseDir:          a.docDir(),
		Placeholder:      "开始写作…",
		TitlePlaceholder: "标题",
		Label:            "文档",
		Code:             codeLanguage(a.path),
		Invalidate:       a.invalidate,
		OnChange:         a.docChanged,
		OnLink:           a.openLink,
		SaveImage:        a.saveImage,
		OnDropFiles:      a.openDropped,
	}
}

// openDropped opens the first document among files dropped on the editor.
func (a *App) openDropped(paths []string) {
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			a.setWorkspace(p)
			a.invalidate()
			return
		}
		if isEditableFile(p) {
			a.requestOpen(p)
			return
		}
	}
}

// codeLanguage returns the language a file is code in, for the editor to
// show it as code, or "" for Markdown: .md files, and README-like files
// without an extension.
func codeLanguage(path string) string {
	if path == "" {
		return ""
	}
	base := filepath.Base(path)
	ext := strings.ToLower(filepath.Ext(base))
	switch ext {
	case ".md", ".markdown", ".mdx":
		return ""
	}
	if lang := editor.LanguageFor(base); lang != nil {
		if strings.EqualFold(lang.Name, "markdown") {
			return ""
		}
		return lang.Name
	}
	if ext == "" {
		return ""
	}
	return "text"
}

// loadDoc makes src the document, as opening a file does: the history of
// undo starts over. Windows line endings are kept as \n while editing and
// written back as they were.
func (a *App) loadDoc(src string) {
	a.crlf = strings.Contains(src, "\r\n")
	if a.crlf {
		src = strings.ReplaceAll(src, "\r\n", "\n")
	}
	a.ed.SetOptions(a.editorOptions())
	a.ed.SetSource(src)
	a.source = src
	a.searchKey = [2]string{}
	a.refreshHeadings()
}

// docChanged takes a change of the document from the editor: the user's
// typing, or an edit the app made through it.
func (a *App) docChanged() {
	src := a.ed.Source()
	if src == a.source {
		return
	}
	a.source = src
	a.dirty = true
	a.refreshHeadings()
	a.updateTitle()
}

// refreshHeadings reads the outline from the editor's parse.
func (a *App) refreshHeadings() {
	a.headings = a.headings[:0]
	for _, h := range a.ed.Headings() {
		a.headings = append(a.headings, heading{level: h.Level, text: h.Text, offset: h.Offset})
	}
	if a.outlineRow >= len(a.headings) {
		a.outlineRow = -1
	}
}

// editDoc replaces the document with src as an edit the user can undo, as
// the AI's tools change it.
func (a *App) editDoc(src string) {
	a.ed.ReplaceAll(src)
	a.docChanged()
	a.invalidate()
}

// diskSource is the document as it is written to disk.
func (a *App) diskSource() string {
	if a.crlf {
		return strings.ReplaceAll(a.source, "\n", "\r\n")
	}
	return a.source
}

// openLink opens a link Cmd-clicked in the document: a heading of the
// document by its anchor, a document of the workspace by its path, or a
// page in the browser.
func (a *App) openLink(href string) {
	href = strings.TrimSpace(href)
	switch {
	case href == "":
		return
	case strings.HasPrefix(href, "#"):
		slug := strings.TrimPrefix(href, "#")
		for _, h := range a.headings {
			if headingSlug(h.text) == strings.ToLower(slug) {
				a.ed.ScrollToOffset(h.offset)
				return
			}
		}
		return
	case strings.Contains(href, "://") || strings.HasPrefix(href, "mailto:"):
		go openExternal(href)
		return
	}
	p := href
	if i := strings.IndexAny(p, "#?"); i >= 0 {
		p = p[:i]
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(a.docDir(), filepath.FromSlash(p))
	}
	if st, err := os.Stat(p); err == nil && !st.IsDir() && isEditableFile(p) {
		a.requestOpen(p)
		return
	}
	go openExternal(p)
}

// headingSlug is the anchor of a heading, as GitHub makes it.
func headingSlug(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(text)) {
		switch {
		case r == ' ' || r == '-':
			b.WriteRune('-')
		case r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r > 127:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// saveImage stores an image pasted into the document in an assets folder
// next to it, and returns the path the document links it by. An unsaved
// document keeps it in the temporary folder, by its absolute path.
func (a *App) saveImage(data []byte, ext string) (string, error) {
	if ext == "" {
		ext = ".png"
	}
	dir := a.docDir()
	rel := dir != ""
	if !rel {
		dir = filepath.Join(os.TempDir(), "muse-images")
	} else {
		dir = filepath.Join(dir, "assets")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := uniquePath(dir, "image-"+time.Now().Format("20060102-150405"), ext)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return "", err
	}
	if rel {
		return "assets/" + filepath.Base(p), nil
	}
	return filepath.ToSlash(p), nil
}

func plainSpans(spans []mdoc.Span) string {
	var b strings.Builder
	for _, s := range spans {
		b.WriteString(s.Text)
	}
	return b.String()
}

func countText(s string) (chars, words, lines int) {
	lines = strings.Count(s, "\n") + 1
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			continue
		}
		chars++
	}
	words = len(strings.Fields(s))
	return
}

func (a *App) displayName() string {
	if a.path == "" {
		return "未命名"
	}
	return filepath.Base(a.path)
}

// suggestedFileName is the name the save dialog offers a document never
// saved: its title, the level-one heading on its first line, or
// Untitled.md when it has none.
func (a *App) suggestedFileName() string {
	first, _, _ := strings.Cut(strings.TrimLeft(a.source, "\n"), "\n")
	if strings.HasPrefix(first, "# ") && len(a.headings) > 0 && a.headings[0].level == 1 {
		if name := fileNameOf(a.headings[0].text); name != "" {
			return name + ".md"
		}
	}
	return "Untitled.md"
}

// fileNameOf turns a title into a file name: characters file systems
// refuse become spaces, runs of space one, and leading dots (a hidden
// file) and trailing dots and spaces (which Windows drops) go. A long
// title is cut. "" means the title gives no name.
func fileNameOf(title string) string {
	s := strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return ' '
		}
		return r
	}, title)
	s = strings.Trim(strings.Join(strings.Fields(s), " "), ". ")
	if r := []rune(s); len(r) > 80 {
		s = strings.TrimRight(string(r[:80]), ". ")
	}
	return s
}

func (a *App) location() string {
	if a.path == "" {
		return "未保存"
	}
	rootName := func() string {
		if a.root == "" {
			return ""
		}
		return filepath.Base(a.root)
	}()
	if a.root != "" {
		if rel, err := filepath.Rel(a.root, a.path); err == nil && !strings.HasPrefix(rel, "..") {
			dir := filepath.Dir(rel)
			if dir == "." {
				return rootName
			}
			if rootName == "" {
				return dir
			}
			return filepath.Join(rootName, dir)
		}
	}
	return filepath.Dir(a.path)
}

func (a *App) openSettings() {
	a.settingsOpen = true
	// The window comes up after this frame, not in the middle of building
	// it: raising a native window is not something a build pass should be
	// interrupted by. Headless tests have no window; the show is a no-op
	// there, so it runs here directly.
	if a.win != nil {
		a.win.Update(a.showSettingsWindow)
	} else {
		a.showSettingsWindow()
	}
}

// panelTargetWidth 是面板的默认宽度，也是双击边缘恢复到的宽度。四个模块
// 共用这一个宽度：切换模块时面板不伸缩，编辑器不会跟着重排。
func (a *App) panelTargetWidth() float32 {
	return panelDefaultWidth
}

// railTarget 是图标列要去的宽度：面板折叠时一起归零，展开时回到 railWidth。
func (a *App) railTarget() float32 {
	if a.panelOpen {
		return railWidth
	}
	return 0
}

// showPanel selects a module without ever collapsing or resizing: the rail
// is a view switch, and clicking the active icon twice used to hide the
// panel.
func (a *App) showPanel(v panelView) {
	a.panel = v
	a.restorePanelWidth()
	a.panelOpen = true
	a.invalidate()
}

// restorePanelWidth puts the panel back at the width it should have: the one
// the drag before a fold left it at (panelFoldedWidth), else whatever width it
// already holds, else the module's default for a first open.
func (a *App) restorePanelWidth() {
	if a.panelFoldedWidth > 0.5 {
		a.panelWidth = a.panelFoldedWidth
		a.panelFoldedWidth = 0
		return
	}
	if a.panelWidth <= 0 {
		a.panelWidth = a.panelTargetWidth()
	}
}

// collapsePanel is the panel header's dedicated close control.
func (a *App) collapsePanel() {
	a.panelOpen = false
	a.invalidate()
}

func (a *App) togglePanel(v panelView) {
	if a.panelOpen && a.panel == v {
		a.panelOpen = false
	} else {
		a.panel = v
		a.restorePanelWidth()
		a.panelOpen = true
	}
	a.invalidate()
}

// canvasLeft is the gap between the panel's right edge and the card's left
// edge — the padding this row puts before the card. The card's left edge is
// kept from the window's left edge (cardLeft), and this row starts after the
// rail and the panel, so the gap is the difference between the two.
//
// It follows the animated panel width so the card slides with the panel
// instead of jumping when panelOpen flips.
func (a *App) canvasLeft(c *ui.Context) float32 {
	if w := a.cardWidth(); w > 0 {
		// Preserve the dragged coordinate for reopening, while interpolating
		// its gap to the collapsed inset on the same clock as the sidebar.
		gap := max(w-railWidth-a.panelWidth, 0)
		return canvasPadding + (gap-canvasPadding)*a.sidebarProgress
	}
	// The header handles traffic-light clearance. Adding it here would
	// leave a growing gap during collapse, then snap it away at the end.
	return canvasPadding
}

// cardLeft is where the editor card's left edge sits, from the window's left
// edge: the rail, the panel, then whatever canvasLeft puts between them. It is
// the card's own coordinate, which is what a drag of its left edge moves, and
// what cardWidth stores — so a reload puts the card back exactly where it was
// left, whatever width the panel has by then.
//
// The stored coordinate is not clamped here: this is what a drag reads back to
// know where it stands, and clamping it mid-drag would stop the card following
// the pointer. The fold's clamp lives in canvasLeft, which is what positions
// the card.
func (a *App) cardLeft(c *ui.Context) float32 {
	if w := a.cardWidth(); w > 0 {
		return w
	}
	return railWidth + a.panelW + a.canvasLeft(c)
}

// cardMinLeft is how far left the card's left edge may go: to the panel's right
// edge, exactly touching it. Any further and the card would cover the panel,
// hiding the very thing the gap is there to leave visible.
func (a *App) cardMinLeft() float32 {
	return railWidth + a.panelW
}

// cardMaxLeft is how far right the card's left edge may go: far enough that
// the card keeps cardMinWidth of room. Past that a line of text no longer fits, and
// a card you cannot write in is not an editor.
//
// It is a bound on the drag alone, measured against the window: the panel's
// edge is not part of it, because a drag is a live gesture against the room
// there is now. The panel's edge is enforced where the card is positioned
// (canvasLeft), which is what keeps a fold from leaving the card stranded out
// where the panel used to be.
func (a *App) cardMaxLeft(c *ui.Context) float32 {
	w, _ := c.Size()
	return w - canvasPadding - cardMinWidth
}

// clampCardLeft keeps a dragged left edge inside the room the window has: not
// over the panel on the left, not past a card you can still write in on the
// right. A window too small for both lets the panel win — covering it is the
// worse of the two failures.
func (a *App) clampCardLeft(v float32, c *ui.Context) float32 {
	lo := a.cardMinLeft()
	hi := max(a.cardMaxLeft(c), lo)
	return min(max(v, lo), hi)
}

func (a *App) notice(s string) {
	a.status = s
	a.statusAt = time.Now()
	if a.win != nil {
		time.AfterFunc(3*time.Second, func() {
			if time.Since(a.statusAt) >= 3*time.Second {
				a.status = ""
				a.win.Invalidate()
			}
		})
	}
}

func (a *App) updateTitle() {
	if a.win == nil {
		return
	}
	name := a.displayName()
	if a.dirty {
		name = "● " + name
	}
	a.win.SetTitle(name + " — Muse")
}

func (a *App) invalidate() {
	if a.win != nil {
		a.win.Invalidate()
	}
	// The settings and rename windows draw the app's state too; when they
	// are up, their next frame draws it as it now stands.
	if a.settingsWin != nil {
		a.settingsWin.Invalidate()
	}
	if a.renameWin != nil {
		a.renameWin.Invalidate()
	}
}

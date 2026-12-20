package tui

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/lazynop/lazyenv/internal/config"
	"github.com/lazynop/lazyenv/internal/model"
)

// AppMode represents the current application mode.
type AppMode int

const (
	ModeNormal AppMode = iota
	ModeEditing
	ModeEditingCompare
	ModeCompareSelect
	ModeComparing
	ModeConfirmDelete
	ModeHelp
	ModeSearching
	ModeMatrix
	ModeMatrixEditing
	ModeConfigError
	ModeCreateFile
	ModeDuplicateFile
	ModeConfirmDeleteFile
	ModeRenameFile
	ModeTemplateFile
	ModeConfirmMatrixDelete
	ModeReorderMenu
	ModeReorderConfirm
)

// Focus represents which panel has focus.
type Focus int

const (
	FocusFiles Focus = iota
	FocusVars
)

// FilesLoadedMsg is sent when directory scanning completes.
type FilesLoadedMsg struct {
	Files []*model.EnvFile
	Err   error
}

// ClearMessageMsg clears the status bar message, but only if it is still the
// message that scheduled the clear (matched by generation). This prevents a
// stale auto-clear timer from wiping a newer message or a persistent prompt.
type ClearMessageMsg struct{ gen int }

// StartupNoticeMsg is sent at startup when an input was ignored or adjusted
// but the run can go on (e.g. an unknown --theme).
type StartupNoticeMsg struct{ Notice string }

// StartupMessages are the problems found while building the config, before
// the TUI starts.
type StartupMessages struct {
	// ConfigPath is the config file the ConfigErrors are about.
	ConfigPath string
	// ConfigErrors are the reasons the config file was rejected and the
	// defaults are in use. The App shows them on a blocking screen and quits
	// on the next key.
	ConfigErrors []string
	// Notices report input that was ignored or adjusted. The App flashes them
	// in the status bar and the run goes on.
	Notices []string
}

// App is the main Bubble Tea model.
type App struct {
	config    config.Config
	keys      KeyMap
	theme     Theme
	hasDarkBg bool
	focus     Focus
	mode      AppMode
	width     int
	height    int
	fileWidth int
	ready     bool

	fileList    FileListModel
	varList     VarListModel
	statusBar   StatusBarModel
	diffView    DiffViewModel
	helpView    HelpViewModel
	editor      EditorModel
	searchInput textinput.Model
	matrixView  MatrixModel

	configErrorPath  string
	configErrorLines []string

	startupNotice string

	backupAttempted map[string]bool

	compareFirstFile *model.EnvFile
	compareEditFile  *model.EnvFile

	fileInput    textinput.Model
	fileOpSource *model.EnvFile

	reorderMode model.ReorderMode

	sessionStats *SessionStats
}

// NewApp creates a new App model.
func NewApp(cfg config.Config, startup StartupMessages) App {
	ti := textinput.New()
	ti.Placeholder = "Search..."
	ti.CharLimit = 100

	fi := textinput.New()
	fi.CharLimit = 256

	varList := NewVarListModel(cfg.Layout)
	if cfg.Sort == "alphabetical" {
		varList.SortAlpha = true
	}
	varList.Grouping = cfg.Group
	varList.ShowSecrets = cfg.ShowAll

	sb := NewStatusBarModel()
	sb.ReadOnly = cfg.ReadOnly

	var stats *SessionStats
	if cfg.SessionSummary && !cfg.ReadOnly {
		stats = NewSessionStats()
	}

	keys := DefaultKeyMap()
	app := App{
		config:          cfg,
		keys:            keys,
		theme:           BuildTheme(true, cfg.Colors),
		hasDarkBg:       true,
		mode:            ModeNormal,
		fileList:        NewFileListModel(),
		varList:         varList,
		statusBar:       sb,
		diffView:        NewDiffViewModel(cfg.Layout),
		helpView:        NewHelpViewModel(keys, !cfg.NoMouse && cfg.Layout.MouseScrollLines > 0),
		matrixView:      NewMatrixModel(nil, cfg.Layout),
		editor:          NewEditorModel(),
		searchInput:     ti,
		fileInput:       fi,
		backupAttempted: make(map[string]bool),
		sessionStats:    stats,
	}
	app.setFocus(FocusFiles)
	if len(startup.ConfigErrors) > 0 {
		app.configErrorPath = startup.ConfigPath
		app.configErrorLines = slices.Concat(startup.ConfigErrors, startup.Notices)
		app.mode = ModeConfigError
	} else {
		app.startupNotice = strings.Join(startup.Notices, "; ")
	}
	return app
}

// SessionSummary returns the formatted session summary (empty string if disabled
// or nothing to report).
func (a App) SessionSummary() string {
	return a.sessionStats.Format()
}

func (a App) Init() tea.Cmd {
	noGitCheck := a.config.NoGitCheck
	cmds := []tea.Cmd{
		func() tea.Msg {
			files, err := ScanDir(a.config.Dir, a.config.Recursive, a.config.Files, a.config.Secrets)
			if err == nil && !noGitCheck {
				CheckGitIgnore(files)
			}
			return FilesLoadedMsg{Files: files, Err: err}
		},
		tea.RequestBackgroundColor,
	}
	if notice := a.startupNotice; notice != "" {
		cmds = append(cmds, func() tea.Msg {
			return StartupNoticeMsg{Notice: notice}
		})
	}
	return tea.Batch(cmds...)
}

// Update handles msg, then lays the views out for the terminal size and fits
// the text input of the current mode's input bar to it, so View draws the
// state Update leaves. Input arriving while the terminal is below the minimum
// size goes to tooSmallInput instead.
func (a App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if handled, cmd := tooSmallInput(a.width, a.height, msg); handled {
		return a, cmd
	}

	updated, cmd := a.update(msg)
	if app, ok := updated.(App); ok {
		app.updateLayout()
		app.fitInputBar()
		return app, cmd
	}
	return updated, cmd
}

func (a App) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width = msg.Width
		a.height = msg.Height
		a.ready = true
		return a, nil

	case tea.BackgroundColorMsg:
		a.hasDarkBg = msg.IsDark()
		a.theme = BuildTheme(a.hasDarkBg, a.config.Colors)
		return a, nil

	case StartupNoticeMsg:
		cmd := a.flashError(msg.Notice)
		return a, cmd

	case FilesLoadedMsg:
		if msg.Err != nil {
			a.statusBar.SetAlert("Error: " + msg.Err.Error())
			return a, nil
		}
		a.fileList.SetFiles(msg.Files)
		for _, f := range msg.Files {
			a.sessionStats.RecordInitialLoad(f.Path, f.Vars)
		}
		if len(msg.Files) > 0 {
			a.varList.SetFile(msg.Files[0])
		}
		return a, nil

	case ClearMessageMsg:
		if msg.gen == a.statusBar.msgGen {
			a.statusBar.ClearMessage()
		}
		return a, nil

	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return a.handleMouseClick(msg)
		}
		return a, nil

	case tea.MouseWheelMsg:
		return a.handleMouseWheel(msg), nil

	case tea.PasteMsg:
		return a.handlePaste(msg)

	case tea.KeyPressMsg:
		return a.handleKey(msg)
	}

	return a, nil
}

func (a App) handlePaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	_, input := a.inputBar()
	if input == nil {
		return a, nil
	}
	msg.Content = strings.TrimSuffix(strings.TrimSuffix(msg.Content, "\n"), "\r")
	if strings.IndexFunc(msg.Content, unicode.IsControl) >= 0 {
		cmd := a.flashWarning("Paste a single line without control characters")
		return a, cmd
	}
	var cmd tea.Cmd
	*input, cmd = input.Update(msg)
	if a.mode == ModeSearching {
		a.varList.SetSearch(input.Value())
	}
	return a, cmd
}

func (a App) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch a.mode {
	case ModeEditing:
		return a.handleEditingKey(msg)
	case ModeEditingCompare:
		return a.handleEditingCompareKey(msg)
	case ModeConfirmDelete:
		return a.handleConfirmDeleteKey(msg)
	case ModeHelp:
		return a.handleHelpKey(msg)
	case ModeSearching:
		return a.handleSearchKey(msg)
	case ModeComparing:
		return a.handleComparingKey(msg)
	case ModeCompareSelect:
		return a.handleCompareSelectKey(msg)
	case ModeMatrix:
		return a.handleMatrixKey(msg)
	case ModeMatrixEditing:
		return a.handleMatrixEditingKey(msg)
	case ModeCreateFile, ModeDuplicateFile, ModeRenameFile, ModeTemplateFile:
		return a.handleFileInputKey(msg)
	case ModeConfirmDeleteFile:
		return a.handleConfirmDeleteFileKey(msg)
	case ModeConfirmMatrixDelete:
		return a.handleConfirmMatrixDeleteKey(msg)
	case ModeReorderMenu, ModeReorderConfirm:
		return a.handleReorderKey(msg)
	case ModeConfigError:
		return a, tea.Quit
	}

	return a.handleNormalKey(msg)
}

func (a App) handleNormalKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, a.keys.Quit):
		return a, tea.Quit
	case key.Matches(msg, a.keys.Help):
		a.mode = ModeHelp
		a.helpView.MoveToFirst()
		return a, nil
	}

	if updated, handled := a.handleNormalNavigation(msg); handled {
		return updated, nil
	}

	if m, cmd, handled := a.handleNormalVarAction(msg); handled {
		return m, cmd
	}

	if a.focus == FocusFiles {
		if m, cmd, handled := a.handleNormalFileAction(msg); handled {
			return m, cmd
		}
	}

	return a.handleNormalGlobalAction(msg)
}

func filesPanelHelp(keys KeyMap) helpSection {
	return helpSection{"Files panel", []helpRow{
		alternatives("Switch to the variables panel", keys.Right, keys.Enter),
		alternatives("Create new .env file", keys.CreateFile),
		alternatives("Duplicate file with new name", keys.DuplicateFile),
		alternatives("Delete file from disk (with confirmation)", keys.DeleteFile),
		alternatives("Rename file", keys.RenameFile),
		alternatives("Create template (keys only, no values)", keys.TemplateFile),
	}}
}

func varsPanelHelp(keys KeyMap) helpSection {
	return helpSection{"Variables panel", []helpRow{
		alternatives("Switch to the files panel", keys.Left),
		alternatives("Edit variable value", keys.Edit),
		alternatives("Rename variable key", keys.EditKey),
		alternatives("Add new variable", keys.Add),
		alternatives("Delete variable (with confirmation)", keys.Delete),
		alternatives("Copy value to clipboard", keys.YankValue),
		alternatives("Copy KEY=value to clipboard", keys.YankLine),
		alternatives("Peek original value (toggle)", keys.Peek),
		alternatives("Collapse/expand group (on header)", keys.Enter, keys.ToggleCollapse),
	}}
}

func bothPanelsHelp(keys KeyMap) helpSection {
	return helpSection{"Both panels", []helpRow{
		pair("Navigate items", keys.Up, keys.Down),
		pair("Scroll a page", keys.PageUp, keys.PageDown),
		pair("Jump to the first/last item", keys.Home, keys.End),
		alternatives("Save changes", keys.Save),
		alternatives("Reset file (discard changes)", keys.Reset),
		alternatives("Compare two files (diff view)", keys.Compare),
		alternatives("Completeness matrix (multi-file)", keys.Matrix),
		alternatives("Search variables", keys.Search),
		alternatives("Toggle sort (position / alphabetical)", keys.ToggleSort),
		alternatives("Reorder variables on disk (alphabetical / grouped)", keys.Reorder),
		alternatives("Toggle variable grouping by prefix", keys.ToggleGroup),
		alternatives("Toggle secret masking", keys.ToggleSecret),
		alternatives("Show this help", keys.Help),
		alternatives("Quit", keys.Quit),
	}}
}

func (a App) handleNormalFileAction(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if a.config.ReadOnly && key.Matches(msg, a.keys.CreateFile, a.keys.DuplicateFile, a.keys.DeleteFile, a.keys.RenameFile, a.keys.TemplateFile) {
		cmd := a.readOnlyFlash()
		return a, cmd, true
	}

	switch {
	case key.Matches(msg, a.keys.CreateFile):
		a.fileInput.SetValue("")
		a.fileInput.Placeholder = ".env.example"
		a.mode = ModeCreateFile
		cmd := a.fileInput.Focus()
		return a, cmd, true
	}

	f := a.fileList.SelectedFile()
	if f == nil {
		f = a.fileList.CursorFile()
	}
	if f == nil {
		return a, nil, false
	}

	switch {
	case key.Matches(msg, a.keys.DuplicateFile):
		a.fileOpSource = f
		a.fileInput.SetValue(duplicateName(f.Name))
		a.mode = ModeDuplicateFile
		cmd := a.fileInput.Focus()
		return a, cmd, true

	case key.Matches(msg, a.keys.DeleteFile):
		if f.Modified {
			cmd := a.flashWarning("Save or reset changes before deleting")
			return a, cmd, true
		}
		a.mode = ModeConfirmDeleteFile
		a.statusBar.SetAlert("Delete " + f.Name + "? " + yesNo(a.keys))
		return a, nil, true

	case key.Matches(msg, a.keys.RenameFile):
		if f.Modified {
			cmd := a.flashWarning("Save or reset changes before renaming")
			return a, cmd, true
		}
		a.fileOpSource = f
		a.fileInput.SetValue(f.Name)
		a.mode = ModeRenameFile
		cmd := a.fileInput.Focus()
		return a, cmd, true

	case key.Matches(msg, a.keys.TemplateFile):
		a.fileOpSource = f
		a.fileInput.SetValue(templateName(f.Name))
		a.mode = ModeTemplateFile
		cmd := a.fileInput.Focus()
		return a, cmd, true
	}

	return a, nil, false
}

func (a App) handleNormalGlobalAction(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, a.keys.Compare):
		if len(a.fileList.Files) < 2 {
			cmd := a.flashWarning("Need at least 2 files to compare")
			return a, cmd
		}
		f := a.fileList.SelectedFile()
		if f == nil {
			f = a.fileList.CursorFile()
		}
		a.compareFirstFile = f
		a.mode = ModeCompareSelect
		a.setFocus(FocusFiles)
		a.statusBar.ClearMessage()

	case key.Matches(msg, a.keys.Save):
		if cmd := a.readOnlyFlash(); cmd != nil {
			return a, cmd
		}
		return a.handleSave()

	case key.Matches(msg, a.keys.Reset):
		return a.handleReset()

	case key.Matches(msg, a.keys.Reorder):
		return a.startReorder()

	case key.Matches(msg, a.keys.ToggleSecret):
		a.varList.SetShowSecrets(!a.varList.ShowSecrets)
		if a.varList.ShowSecrets {
			cmd := a.flashMessage("Secrets revealed")
			return a, cmd
		}
		cmd := a.flashMessage("Secrets hidden")
		return a, cmd

	case key.Matches(msg, a.keys.ToggleSort):
		cmd := a.toggleSortFlash()
		return a, cmd

	case key.Matches(msg, a.keys.ToggleGroup):
		cmd := a.toggleGroupingFlash()
		return a, cmd

	case key.Matches(msg, a.keys.Search):
		a.mode = ModeSearching
		a.searchInput.SetValue("")
		cmd := a.searchInput.Focus()
		return a, cmd

	case key.Matches(msg, a.keys.Matrix):
		if len(a.fileList.Files) < 2 {
			cmd := a.flashWarning("Need at least 2 files for matrix")
			return a, cmd
		}
		a.matrixView = NewMatrixModel(a.fileList.Files, a.config.Layout)
		a.mode = ModeMatrix
	}

	return a, nil
}

func (a App) handleNormalNavigation(msg tea.KeyPressMsg) (App, bool) {
	if a.focus == FocusFiles && a.keys.navigate(msg, &a.fileList) {
		a.selectCursorFile()
		return a, true
	}
	if a.focus == FocusVars && a.keys.navigate(msg, &a.varList) {
		return a, true
	}

	switch {
	case key.Matches(msg, a.keys.Left):
		a.setFocus(FocusFiles)
		return a, true

	case key.Matches(msg, a.keys.Right):
		a.setFocus(FocusVars)
		return a, true

	case key.Matches(msg, a.keys.Enter):
		return a.handleNormalEnter(), true

	case key.Matches(msg, a.keys.ToggleCollapse) && a.focus == FocusVars && a.varList.IsHeaderAtCursor():
		a.varList.ToggleCollapseAtCursor()
		return a, true
	}

	return a, false
}

func (a App) handleNormalEnter() App {
	switch {
	case a.focus == FocusFiles:
		a.selectCursorFile()
		a.setFocus(FocusVars)
	case a.varList.IsHeaderAtCursor():
		a.varList.ToggleCollapseAtCursor()
	}
	return a
}

func (a *App) selectCursorFile() {
	a.fileList.Select()
	if f := a.fileList.SelectedFile(); f != nil && f != a.varList.File {
		a.varList.SetFile(f)
	}
}

func (a *App) setFocus(f Focus) {
	a.focus = f
	a.fileList.Focused = f == FocusFiles
	a.varList.SetFocused(f == FocusVars)
}

func (a App) handleNormalVarAction(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if a.focus != FocusVars {
		return a, nil, false
	}

	if key.Matches(msg, a.keys.Edit, a.keys.EditKey, a.keys.Add, a.keys.Delete) {
		return a.handleNormalVarMutation(msg)
	}

	switch {
	case key.Matches(msg, a.keys.YankValue):
		v := a.varList.SelectedVar()
		if v != nil {
			flash := a.flashMessage(fmt.Sprintf("Copied %s value to clipboard", v.Key))
			return a, tea.Batch(tea.SetClipboard(v.Value), flash), true
		}

	case key.Matches(msg, a.keys.YankLine):
		v := a.varList.SelectedVar()
		if v != nil {
			line := v.Key + "=" + v.Value
			flash := a.flashMessage(fmt.Sprintf("Copied %s to clipboard", v.Key+"=..."))
			return a, tea.Batch(tea.SetClipboard(line), flash), true
		}

	case key.Matches(msg, a.keys.Peek):
		a.varList.TogglePeek()
		return a, nil, true
	}

	return a, nil, false
}

func (a App) handleNormalVarMutation(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if cmd := a.readOnlyFlash(); cmd != nil {
		return a, cmd, true
	}
	if a.varList.IsHeaderAtCursor() {
		cmd := a.flashWarning("No variable selected")
		return a, cmd, true
	}

	switch {
	case key.Matches(msg, a.keys.Edit):
		v := a.varList.SelectedVar()
		if v != nil {
			idx := a.varList.SelectedVarIndex()
			if !a.editor.StartEdit(v, idx) {
				cmd := a.flashWarning(uneditableValueWarning)
				return a, cmd, true
			}
			a.mode = ModeEditing
			cmd := a.editor.input.Focus()
			return a, cmd, true
		}

	case key.Matches(msg, a.keys.EditKey):
		v := a.varList.SelectedVar()
		if v != nil {
			idx := a.varList.SelectedVarIndex()
			a.editor.StartEditKey(v, idx)
			a.mode = ModeEditing
			cmd := a.editor.input.Focus()
			return a, cmd, true
		}

	case key.Matches(msg, a.keys.Add):
		if a.varList.File != nil {
			a.editor.StartAdd()
			a.mode = ModeEditing
			cmd := a.editor.input.Focus()
			return a, cmd, true
		}

	case key.Matches(msg, a.keys.Delete):
		v := a.varList.SelectedVar()
		if v != nil {
			a.mode = ModeConfirmDelete
			return a, nil, true
		}
	}

	return a, nil, false
}

func (a App) handleConfirmDeleteKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, a.keys.Confirm):
		a.mode = ModeNormal
		idx := a.varList.SelectedVarIndex()
		if idx >= 0 {
			name := a.varList.File.Vars[idx].Key
			a.varList.File.DeleteVar(idx)
			a.varList.Refresh()
			cmd := a.flashMessage("Deleted " + name)
			return a, cmd
		}
		return a, nil
	case key.Matches(msg, a.keys.Deny), key.Matches(msg, a.keys.Escape):
		a.mode = ModeNormal
	}
	return a, nil
}

func helpScreenHelp(keys KeyMap, wheel bool) helpSection {
	scroll := "Scroll"
	if wheel {
		scroll += helpWheelNote
	}
	return helpSection{"This help", []helpRow{
		alternatives("Close", keys.Escape, keys.Help),
		alternatives("Close", keys.Quit),
		pair(scroll, keys.Up, keys.Down),
		pair("Scroll a page", keys.PageUp, keys.PageDown),
		pair("Jump to the top/bottom", keys.Home, keys.End),
	}}
}

func (a App) handleHelpKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, a.keys.Escape, a.keys.Help, a.keys.Quit) {
		a.mode = ModeNormal
	} else {
		a.keys.navigate(msg, &a.helpView)
	}
	return a, nil
}

func (a App) handleSearchKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, a.keys.Escape):
		a.mode = ModeNormal
		a.varList.SetSearch("")
		return a, nil
	case key.Matches(msg, a.keys.Enter):
		a.mode = ModeNormal
		return a, nil
	default:
		var cmd tea.Cmd
		a.searchInput, cmd = a.searchInput.Update(msg)
		a.varList.SetSearch(a.searchInput.Value())
		return a, cmd
	}
}

func (a App) View() tea.View {
	if !a.ready {
		return tea.NewView("Loading...")
	}

	var content string
	if terminalTooSmall(a.width, a.height) {
		content = tooSmallView(a.width, a.height, a.theme.PanelTitle, a.theme.MutedItem)
	} else {
		content = a.screen()
	}

	view := tea.NewView(content)
	view.AltScreen = true
	view.BackgroundColor = a.theme.ColorBg
	if !a.config.NoMouse {
		view.MouseMode = tea.MouseModeCellMotion
	}
	return view
}

func (a App) screen() string {
	var body, status string
	switch a.mode {
	case ModeConfigError:
		return a.viewConfigError()
	case ModeHelp:
		return a.helpView.View(a.theme)
	case ModeComparing:
		body = a.diffView.View(a.theme)
		status = a.statusBar.View(a.theme, a.keys, a.mode, a.focus, "", 0, a.diffView.Stats)
	case ModeEditingCompare:
		body = a.diffView.View(a.theme)
		status = a.statusBar.View(a.theme, a.keys, ModeEditing, a.focus, "", 0)
	case ModeMatrix, ModeConfirmMatrixDelete:
		body = a.matrixView.View(a.theme)
		status = a.statusBar.View(a.theme, a.keys, a.mode, a.focus, "", 0)
	case ModeMatrixEditing:
		body = a.matrixView.View(a.theme)
		status = a.statusBar.View(a.theme, a.keys, ModeEditing, a.focus, "", 0)
	default:
		filePanel := a.fileList.View(a.theme)
		varPanel := a.varList.View(a.theme)

		body = lipgloss.JoinHorizontal(lipgloss.Top, filePanel, varPanel)

		fileName := ""
		varCount := 0
		if f := a.varList.File; f != nil {
			fileName = f.Name
			varCount = len(f.Vars)
		}

		status = a.statusBar.View(a.theme, a.keys, a.mode, a.focus, fileName, varCount)
	}
	return a.withBottom(body, status)
}

func (a App) withBottom(body, status string) string {
	parts := []string{body}
	maxStatusRows := bottomChromeHeight
	if bar := a.inputBarView(); bar != "" {
		parts = append(parts, bar)
		maxStatusRows -= lipgloss.Height(bar)
	}
	if rows := strings.Split(status, "\n"); len(rows) > maxStatusRows {
		status = strings.Join(rows[:maxStatusRows], "\n")
	}
	return lipgloss.JoinVertical(lipgloss.Left, append(parts, status)...)
}

func (a *App) inputBar() (string, *textinput.Model) {
	switch a.mode {
	case ModeSearching:
		return "/ ", &a.searchInput
	case ModeEditing, ModeEditingCompare:
		return a.editor.label, &a.editor.input
	case ModeMatrixEditing:
		return a.matrixView.EditBar()
	}
	if label, ok := fileInputLabels[a.mode]; ok {
		return label, &a.fileInput
	}
	return "", nil
}

var fileInputLabels = map[AppMode]string{
	ModeCreateFile:    "New file: ",
	ModeDuplicateFile: "Duplicate as: ",
	ModeRenameFile:    "Rename: ",
	ModeTemplateFile:  "Template as: ",
}

const minInputWidth = 10

func layoutInputBar(room int, label string, in *textinput.Model) (string, int) {
	inputChrome := lipgloss.Width(in.Prompt) + inputCursorWidth
	label = truncate(flattenText(label), max(room-inputChrome-minInputWidth, 0))
	return label, max(room-lipgloss.Width(label)-inputChrome, 1)
}

func (a *App) fitInputBar() {
	label, in := a.inputBar()
	if in == nil {
		return
	}
	_, width := layoutInputBar(a.theme.barRoom(a.width), label, in)
	if in.Width() == width {
		return
	}
	in.SetWidth(width)
	refitScrolledValue(in)
}

func refitScrolledValue(in *textinput.Model) {
	pos := in.Position()
	in.CursorEnd()
	in.SetCursor(pos)
}

func (a App) inputBarView() string {
	label, in := a.inputBar()
	if in == nil {
		return ""
	}
	room := a.theme.barRoom(a.width)
	label, _ = layoutInputBar(room, label, in)
	return a.theme.StatusBar.Width(a.width).Render(ansi.Truncate(label+in.View(), room, ""))
}

func (a *App) updateLayout() {
	a.fileWidth = a.width / 4
	if w := a.config.Layout.FileListWidth; w != config.FileListWidthAuto {
		a.fileWidth = w
	}
	a.fileWidth = max(min(a.fileWidth, a.width-config.VarListMinWidth), config.FileListMinWidth)
	varWidth := a.width - a.fileWidth

	panelHeight := a.height - bottomChromeHeight

	a.fileList.SetSize(a.fileWidth, panelHeight)
	a.varList.SetSize(varWidth, panelHeight)
	a.diffView.SetSize(a.width-compareMarginWidth, panelHeight)
	a.matrixView.SetSize(a.width, panelHeight)
	a.helpView.SetSize(a.width, a.height)

	a.statusBar.Width = a.width
}

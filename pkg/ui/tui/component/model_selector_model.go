package component

import (
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
)

const (
	modelSelectorDefaultWidth        = 64
	modelSelectorDefaultHeight       = 16
	modelSelectorMaxHeight           = 18
	modelSelectorDiagnosticMaxHeight = 22
	modelSelectorHorizontalPadding   = 2
	modelSelectorSearchBg            = "#2A2E38"
)

type ModelSelectorSelectedMsg struct {
	OptionID string
}

type ModelSelectorCanceledMsg struct{}

type ModelSelectorDeleteMsg struct {
	OptionID string
}

type ModelSelectorInspectMsg struct {
	OptionID    string
	ProviderKey string
	ModelID     string
}

type ModelSelectorModel struct {
	Options        []agent.SelectionOption
	Width          int
	Height         int
	Focused        bool
	LoadingMessage string
	Title          string
	Description    string
	Cancellable    bool
	InspectEnabled bool

	searchInput    textinput.Model
	filtered       []int
	selected       int
	first          int
	inspecting     bool
	inspectLoading bool
	inspectOption  agent.SelectionOption
	inspectDetails *agent.ModelDetails
	inspectScroll  int
}

func newModelSelectorSearchInput() textinput.Model {
	searchBg := lipgloss.Color(modelSelectorSearchBg)
	input := textinput.New()
	input.Prompt = ""
	input.Placeholder = "Type to filter..."
	input.PromptStyle = lipgloss.NewStyle().
		Background(searchBg)
	input.TextStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#E2E8F0")).
		Background(searchBg)
	input.PlaceholderStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#6B7280")).
		Background(searchBg)
	input.Cursor.Style = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#0F172A")).
		Background(lipgloss.Color("#E2E8F0"))
	input.Cursor.TextStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#E2E8F0")).
		Background(searchBg)
	input.Focus()
	return input
}

func NewModelSelectorModel(options []agent.SelectionOption) ModelSelectorModel {
	items := append([]agent.SelectionOption(nil), options...)
	filtered := make([]int, len(items))
	selected := 0
	foundSelected := false
	for i, entry := range items {
		filtered[i] = i
		if !foundSelected && entry.Selected {
			selected = i
			foundSelected = true
		}
	}
	model := ModelSelectorModel{
		Options:     items,
		Width:       modelSelectorDefaultWidth,
		Height:      modelSelectorDefaultHeight,
		Focused:     true,
		Title:       "Select an option",
		Cancellable: true,
		searchInput: newModelSelectorSearchInput(),
		filtered:    filtered,
		selected:    selected,
	}
	model.keepSelectionVisible()
	return model
}

func (m ModelSelectorModel) Init() tea.Cmd {
	return nil
}

func (m ModelSelectorModel) searchEnabled() bool {
	return m.Description == "" && m.LoadingMessage == ""
}

func (m ModelSelectorModel) searchVisible() bool {
	return m.searchEnabled() && m.searchInput.Value() != ""
}

// IsInspecting reports whether the selector is currently displaying the model
// information detail page.
func (m ModelSelectorModel) IsInspecting() bool {
	return m.inspecting
}

// SetInspectDetails populates the detail page when the response matches the
// currently inspected option.
func (m *ModelSelectorModel) SetInspectDetails(optionID string, details agent.ModelDetails) {
	if !m.inspecting || m.inspectOption.ID != optionID {
		return
	}
	copyDetails := details
	m.inspectDetails = &copyDetails
	m.inspectLoading = false
	m.inspectScroll = 0
}

func (m ModelSelectorModel) Update(msg tea.Msg) (ModelSelectorModel, tea.Cmd) {
	if !m.Focused {
		return m, nil
	}
	keyMsg, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}

	if m.inspecting {
		switch keyMsg.String() {
		case "left", "esc":
			m.inspecting = false
			m.inspectLoading = false
			m.inspectDetails = nil
			m.inspectScroll = 0
			m.keepSelectionVisible()
			return m, nil
		case "up":
			m.scrollInspect(-1)
			return m, nil
		case "down":
			m.scrollInspect(1)
			return m, nil
		case "pgup":
			m.scrollInspect(-max(1, m.visibleInspectRows()))
			return m, nil
		case "pgdown":
			m.scrollInspect(max(1, m.visibleInspectRows()))
			return m, nil
		case "enter":
			if !m.inspectOption.Disabled && m.inspectOption.ID != "" {
				optionID := m.inspectOption.ID
				return m, func() tea.Msg { return ModelSelectorSelectedMsg{OptionID: optionID} }
			}
			return m, nil
		default:
			return m, nil
		}
	}

	switch keyMsg.String() {
	case "up":
		m.move(-1)
		return m, nil
	case "down":
		m.move(1)
		return m, nil
	case "pgup":
		m.movePage(-1)
		return m, nil
	case "pgdown":
		m.movePage(1)
		return m, nil
	case "right":
		atEnd := !m.searchEnabled() || m.searchInput.Position() >= len([]rune(m.searchInput.Value()))
		if m.InspectEnabled && atEnd && m.selected >= 0 && m.selected < len(m.filtered) {
			entry := m.Options[m.filtered[m.selected]]
			if !entry.Disabled {
				m.inspecting = true
				m.inspectLoading = true
				m.inspectOption = entry
				m.inspectDetails = nil
				m.inspectScroll = 0
				modelID := entry.ModelID
				if modelID == "" {
					modelID = entry.Label
				}
				return m, func() tea.Msg {
					return ModelSelectorInspectMsg{
						OptionID:    entry.ID,
						ProviderKey: entry.ProviderKey,
						ModelID:     modelID,
					}
				}
			}
		}
	case "enter":
		if m.selected < 0 || m.selected >= len(m.filtered) {
			return m, nil
		}
		entry := m.Options[m.filtered[m.selected]]
		if entry.Disabled {
			return m, nil
		}
		optionID := entry.ID
		return m, func() tea.Msg { return ModelSelectorSelectedMsg{OptionID: optionID} }
	case "esc":
		if m.Cancellable {
			return m, func() tea.Msg { return ModelSelectorCanceledMsg{} }
		}
		return m, nil
	}

	if m.searchEnabled() {
		prev := m.searchInput.Value()
		var cmd tea.Cmd
		m.searchInput, cmd = m.searchInput.Update(keyMsg)
		if m.searchInput.Value() != prev {
			m.applyFilter()
		}
		return m, cmd
	}

	return m, nil
}

func (m *ModelSelectorModel) Focus() {
	m.Focused = true
	m.searchInput.Focus()
}

func (m *ModelSelectorModel) Blur() {
	m.Focused = false
	m.searchInput.Blur()
}

func (m *ModelSelectorModel) SetSize(width, height int) {
	if m.Description != "" {
		m.Width = max(1, width)
		m.Height = min(max(1, height-2), modelSelectorDiagnosticMaxHeight)
		m.keepSelectionVisible()
		return
	}
	m.Width = max(1, width)
	m.Height = min(max(1, height), modelSelectorMaxHeight)
	m.keepSelectionVisible()
}

func (m *ModelSelectorModel) applyFilter() {
	prevSelectedID := ""
	if m.selected >= 0 && m.selected < len(m.filtered) {
		prevSelectedID = m.Options[m.filtered[m.selected]].ID
	}

	tokens := strings.Fields(strings.ToLower(m.searchInput.Value()))
	filtered := make([]int, 0, len(m.Options))
	for i, opt := range m.Options {
		if matchesSearchTokens(opt, tokens) {
			filtered = append(filtered, i)
		}
	}
	m.filtered = filtered

	if len(m.filtered) == 0 {
		m.selected = 0
		m.first = 0
		return
	}

	if prevSelectedID != "" {
		for idx, optIdx := range m.filtered {
			if m.Options[optIdx].ID == prevSelectedID {
				m.selected = idx
				m.keepSelectionVisible()
				return
			}
		}
	}

	m.selected = 0
	for idx, optIdx := range m.filtered {
		if !m.Options[optIdx].Disabled {
			m.selected = idx
			break
		}
	}
	m.keepSelectionVisible()
}

func matchesSearchTokens(opt agent.SelectionOption, tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	haystack := strings.ToLower(opt.Label + " " + opt.Description)
	for _, token := range tokens {
		if !strings.Contains(haystack, token) {
			return false
		}
	}
	return true
}

type modelSelectorLayout struct {
	width              int
	height             int
	innerWidth         int
	hasHorizPad        bool
	hasVertPad         bool
	hasTitle           bool
	hasSearch          bool
	hasSearchGapBefore bool
	hasSearchGapAfter  bool
	hasFooter          bool
	descLines          []string
	optionRows         int
}

func (m ModelSelectorModel) computeLayout() modelSelectorLayout {
	width := m.Width
	if width <= 0 {
		width = modelSelectorDefaultWidth
	}
	height := m.Height
	if height <= 0 {
		height = modelSelectorDefaultHeight
	}

	layout := modelSelectorLayout{
		width:      width,
		height:     height,
		innerWidth: width,
	}
	if width >= modelSelectorHorizontalPadding*2+1 {
		layout.hasHorizPad = true
		layout.innerWidth = width - modelSelectorHorizontalPadding*2
	}

	remaining := height
	if remaining >= 1 {
		layout.hasTitle = true
		remaining--
	}
	if !m.inspecting && m.searchVisible() && remaining >= 2 {
		layout.hasSearch = true
		remaining--
	}
	if remaining >= 3 {
		layout.hasVertPad = true
		remaining -= 2
	}
	if remaining >= 2 {
		layout.hasFooter = true
		remaining--
	}
	if layout.hasSearch {
		if remaining >= 2 {
			layout.hasSearchGapBefore = true
			remaining--
		}
		if remaining >= 2 {
			layout.hasSearchGapAfter = true
			remaining--
		}
	}

	if m.Description != "" && remaining > 0 {
		rawDesc := strings.Split(m.Description, "\n")
		minOptionRows := 0
		if len(m.filtered) > 0 && remaining > 1 {
			minOptionRows = 1
		}
		maxDescRows := max(0, remaining-minOptionRows)
		descBlock := rawDesc
		if len(rawDesc)+2 <= maxDescRows {
			descBlock = make([]string, 0, len(rawDesc)+2)
			descBlock = append(descBlock, "")
			descBlock = append(descBlock, rawDesc...)
			descBlock = append(descBlock, "")
		} else if len(descBlock) > maxDescRows {
			descBlock = descBlock[:maxDescRows]
		}
		layout.descLines = descBlock
		remaining -= len(descBlock)
	}

	layout.optionRows = max(0, remaining)
	return layout
}

func (m ModelSelectorModel) View() string {
	layout := m.computeLayout()
	if layout.width <= 0 || layout.height <= 0 {
		return ""
	}
	if m.inspecting {
		return m.renderInspectView(layout)
	}

	pad := ""
	if layout.hasHorizPad {
		pad = strings.Repeat(" ", modelSelectorHorizontalPadding)
	}
	blankRow := strings.Repeat(" ", layout.width)
	wrapRow := func(inner string) string {
		if pad != "" {
			return pad + inner + pad
		}
		return inner
	}

	lines := make([]string, 0, layout.height)
	if layout.hasVertPad {
		lines = append(lines, blankRow)
	}

	if layout.hasTitle {
		title := m.Title
		if title == "" {
			title = "Select an option"
		}
		titleStyle := lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8")).
			Bold(true)
		lines = append(lines, wrapRow(renderPaddedText(title, layout.innerWidth, titleStyle)))
	}

	if layout.hasSearch {
		if layout.hasSearchGapBefore {
			lines = append(lines, blankRow)
		}
		lines = append(lines, wrapRow(m.renderSearchRow(layout.innerWidth)))
		if layout.hasSearchGapAfter {
			lines = append(lines, blankRow)
		}
	}

	if len(layout.descLines) > 0 {
		descStyle := lipgloss.NewStyle().
			Foreground(lipgloss.Color("#E2E8F0"))
		for _, descLine := range layout.descLines {
			lines = append(lines, wrapRow(renderPaddedText(descLine, layout.innerWidth, descStyle)))
		}
	}

	if layout.optionRows > 0 {
		if m.LoadingMessage != "" {
			loadingStyle := lipgloss.NewStyle().
				Foreground(lipgloss.Color("#94A3B8"))
			lines = append(lines, wrapRow(renderPaddedText(m.LoadingMessage, layout.innerWidth, loadingStyle)))
		} else {
			slotRows := min(layout.optionRows, max(1, len(m.Options)))
			if len(m.filtered) == 0 {
				emptyStyle := lipgloss.NewStyle().
					Foreground(lipgloss.Color("#94A3B8"))
				lines = append(lines, wrapRow(renderPaddedText("No matching options", layout.innerWidth, emptyStyle)))
				for i := 1; i < slotRows; i++ {
					lines = append(lines, blankRow)
				}
			} else {
				first := m.first
				if first < 0 {
					first = 0
				}
				if first > len(m.filtered) {
					first = len(m.filtered)
				}
				end := min(len(m.filtered), first+slotRows)
				labelCol, descCol := m.optionColumnWidths(layout.innerWidth)
				var searchTokens []string
				if m.searchEnabled() {
					searchTokens = strings.Fields(strings.ToLower(m.searchInput.Value()))
				}
				rendered := 0
				for i := first; i < end; i++ {
					entry := m.Options[m.filtered[i]]
					highlighted := i == m.selected && m.Focused
					lines = append(lines, wrapRow(renderModelSelectorOptionRow(entry, labelCol, descCol, layout.innerWidth, highlighted, searchTokens)))
					rendered++
				}
				for i := rendered; i < slotRows; i++ {
					lines = append(lines, blankRow)
				}
			}
		}
	}

	if layout.hasFooter {
		footer := "↑/↓ move · enter select"
		if m.InspectEnabled && m.Cancellable {
			footer = "↑/↓ move · → info · enter select · esc close"
		} else if m.InspectEnabled {
			footer = "↑/↓ move · → info · enter select"
		} else if m.Cancellable {
			footer = "↑/↓ move · enter select · esc close"
		}
		footerStyle := lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8"))
		lines = append(lines, wrapRow(renderPaddedText(footer, layout.innerWidth, footerStyle)))
	}

	if layout.hasVertPad {
		lines = append(lines, blankRow)
	}

	if len(lines) > layout.height {
		lines = lines[:layout.height]
	}
	return strings.Join(lines, "\n")
}

func (m ModelSelectorModel) visibleInspectRows() int {
	return max(1, m.computeLayout().optionRows)
}

func (m *ModelSelectorModel) scrollInspect(delta int) {
	layout := m.computeLayout()
	body := m.inspectBodyLines(layout.innerWidth)
	visible := max(1, layout.optionRows)
	maxScroll := max(0, len(body)-visible)
	m.inspectScroll += delta
	if m.inspectScroll < 0 {
		m.inspectScroll = 0
	}
	if m.inspectScroll > maxScroll {
		m.inspectScroll = maxScroll
	}
}

func (m ModelSelectorModel) renderInspectView(layout modelSelectorLayout) string {
	pad := ""
	if layout.hasHorizPad {
		pad = strings.Repeat(" ", modelSelectorHorizontalPadding)
	}
	blankRow := strings.Repeat(" ", layout.width)
	wrapRow := func(inner string) string {
		if pad != "" {
			return pad + inner + pad
		}
		return inner
	}

	lines := make([]string, 0, layout.height)
	if layout.hasVertPad {
		lines = append(lines, blankRow)
	}

	if layout.hasTitle {
		modelID := m.inspectOption.ModelID
		if modelID == "" {
			modelID = m.inspectOption.Label
		}
		title := "Model info · " + modelID
		if m.inspectOption.Selected {
			title += " *"
		}
		titleStyle := lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8")).
			Bold(true)
		lines = append(lines, wrapRow(renderPaddedText(title, layout.innerWidth, titleStyle)))
	}

	if layout.optionRows > 0 {
		body := m.inspectBodyLines(layout.innerWidth)
		scroll := m.inspectScroll
		maxScroll := max(0, len(body)-layout.optionRows)
		if scroll > maxScroll {
			scroll = maxScroll
		}
		if scroll < 0 {
			scroll = 0
		}
		end := min(len(body), scroll+layout.optionRows)
		for i := scroll; i < end; i++ {
			lines = append(lines, wrapRow(body[i]))
		}
		for i := end - scroll; i < layout.optionRows; i++ {
			lines = append(lines, blankRow)
		}
	}

	if layout.hasFooter {
		footer := "←/esc back · ↑/↓ scroll · enter select"
		footerStyle := lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8"))
		lines = append(lines, wrapRow(renderPaddedText(footer, layout.innerWidth, footerStyle)))
	}

	if layout.hasVertPad {
		lines = append(lines, blankRow)
	}

	if len(lines) > layout.height {
		lines = lines[:layout.height]
	}
	return strings.Join(lines, "\n")
}

func (m ModelSelectorModel) inspectBodyLines(innerWidth int) []string {
	if innerWidth <= 0 {
		return nil
	}
	if m.inspectLoading || m.inspectDetails == nil {
		loadingStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#94A3B8"))
		return []string{renderPaddedText("Loading model information...", innerWidth, loadingStyle)}
	}
	d := *m.inspectDetails
	keyStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#94A3B8")).Bold(true)
	valStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E8F0"))
	warnStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#F59E0B"))

	formatKV := func(key, value string, vStyle lipgloss.Style) string {
		prefix := key + ": "
		prefixW := ansi.StringWidth(prefix)
		if prefixW >= innerWidth {
			return renderPaddedText(prefix, innerWidth, keyStyle)
		}
		valW := innerWidth - prefixW
		truncVal := ansi.Truncate(value, valW, "…")
		pad := max(0, valW-ansi.StringWidth(truncVal))
		return keyStyle.Render(prefix) + vStyle.Render(truncVal+strings.Repeat(" ", pad))
	}

	modelID := d.ModelID
	if modelID == "" {
		modelID = m.inspectOption.Label
	}
	providerText := d.ProviderName
	if providerText == "" {
		providerText = d.ProviderKey
	}
	if d.ProviderType != "" {
		if providerText != "" {
			providerText = fmt.Sprintf("%s (%s)", providerText, d.ProviderType)
		} else {
			providerText = d.ProviderType
		}
	}
	contextText := "Unknown"
	if d.ContextSize > 0 {
		contextText = fmt.Sprintf("%s tokens (%s)", formatIntWithCommas(d.ContextSize), formatCompactTokenCount(d.ContextSize))
	}

	rows := make([]string, 0, 8)
	if name := strings.TrimSpace(d.DisplayName); name != "" && name != modelID {
		rows = append(rows, formatKV("Name", name, valStyle))
	}
	rows = append(rows, formatKV("Model", modelID, valStyle))
	if family := strings.TrimSpace(d.Family); family != "" {
		rows = append(rows, formatKV("Family", family, valStyle))
	}
	if tagSummary := modelcatalog.FormatTagSummary(d.Tags); tagSummary != "" {
		rows = append(rows, formatKV("Tags", tagSummary, valStyle))
	}
	rows = append(rows,
		formatKV("Provider", providerText, valStyle),
		formatKV("Context", contextText, valStyle),
	)
	if d.Error != "" {
		rows = append(rows, formatKV("Error", d.Error, warnStyle))
	}
	if len(d.Attributes) > 0 {
		keys := make([]string, 0, len(d.Attributes))
		for k := range d.Attributes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			rows = append(rows, formatKV(k, formatModelAttrValue(d.Attributes[k]), valStyle))
		}
	}
	return rows
}

func formatIntWithCommas(n int) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func formatModelAttrValue(v any) string {
	switch val := v.(type) {
	case []string:
		return strings.Join(val, " ")
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, " ")
	default:
		return fmt.Sprint(val)
	}
}

func (m ModelSelectorModel) renderSearchRow(innerWidth int) string {
	if innerWidth <= 0 {
		return ""
	}
	bg := lipgloss.NewStyle().Background(lipgloss.Color(modelSelectorSearchBg))
	pad := ""
	fieldWidth := innerWidth
	if innerWidth >= 3 {
		pad = bg.Render(" ")
		fieldWidth = innerWidth - 2
	}

	search := m.searchInput
	search.Width = max(1, fieldWidth-1)
	raw := strings.TrimRight(search.View(), " ")
	raw = ansi.Truncate(raw, fieldWidth, "")
	remaining := max(0, fieldWidth-ansi.StringWidth(raw))
	if remaining > 0 {
		raw += bg.Render(strings.Repeat(" ", remaining))
	}
	if pad != "" {
		return pad + raw + pad
	}
	return raw
}

func (m ModelSelectorModel) optionColumnWidths(innerWidth int) (labelCol, descCol int) {
	hasDesc := false
	maxLabel := 0
	maxDesc := 0
	for _, idx := range m.filtered {
		opt := m.Options[idx]
		label := optionDisplayLabel(opt)
		maxLabel = max(maxLabel, ansi.StringWidth(label))
		if opt.Description != "" {
			hasDesc = true
			maxDesc = max(maxDesc, ansi.StringWidth(opt.Description))
		}
	}
	if !hasDesc || innerWidth <= 2 {
		return innerWidth, 0
	}

	desiredLabelCol := maxLabel + 2
	reservedDesc := min(maxDesc, max(8, innerWidth/3))
	maxLabelCol := max(1, innerWidth-reservedDesc)
	labelCol = min(desiredLabelCol, maxLabelCol)
	labelCol = max(1, min(labelCol, innerWidth))
	descCol = max(0, innerWidth-labelCol)
	return labelCol, descCol
}

func optionDisplayLabel(entry agent.SelectionOption) string {
	if entry.Selected {
		return entry.Label + " *"
	}
	return entry.Label
}

func renderModelSelectorOptionRow(entry agent.SelectionOption, labelCol, descCol, innerWidth int, highlighted bool, searchTokens []string) string {
	if innerWidth <= 0 {
		return ""
	}
	labelFg := lipgloss.Color("#E2E8F0")
	descFg := lipgloss.Color("#94A3B8")
	matchFg := lipgloss.Color("#5EEAD4")
	if entry.Disabled {
		labelFg = lipgloss.Color("#64748B")
		descFg = lipgloss.Color("#64748B")
	}

	labelStyle := lipgloss.NewStyle().Foreground(labelFg).Bold(highlighted)
	descStyle := lipgloss.NewStyle().Foreground(descFg)
	matchStyle := lipgloss.NewStyle().Foreground(matchFg).Bold(true)
	if highlighted {
		bg := lipgloss.Color("#E2E8F0")
		labelStyle = lipgloss.NewStyle().Background(bg).Foreground(lipgloss.Color("#0F172A")).Bold(true)
		descStyle = lipgloss.NewStyle().Background(bg).Foreground(lipgloss.Color("#475569"))
		matchStyle = lipgloss.NewStyle().Background(bg).Foreground(lipgloss.Color("#0F766E")).Bold(true)
	}

	renderLabelColumn := func(maxTextWidth, colWidth int) string {
		fullLabel := optionDisplayLabel(entry)
		truncFull := ansi.Truncate(fullLabel, maxTextWidth, "")
		labelPart := truncFull
		markerPart := ""
		if entry.Selected && len(truncFull) > len(entry.Label) {
			labelPart = entry.Label
			markerPart = truncFull[len(entry.Label):]
		}
		padWidth := max(0, colWidth-ansi.StringWidth(truncFull))
		var b strings.Builder
		b.WriteString(renderHighlightedText(labelPart, searchTokens, labelStyle, matchStyle))
		if tail := markerPart + strings.Repeat(" ", padWidth); tail != "" {
			b.WriteString(labelStyle.Render(tail))
		}
		return b.String()
	}

	if descCol <= 0 {
		return renderLabelColumn(innerWidth, innerWidth)
	}

	maxLabelText := max(0, labelCol-1)
	if labelCol == 1 {
		maxLabelText = 1
	}
	labelRendered := renderLabelColumn(maxLabelText, labelCol)

	truncDesc := ansi.Truncate(entry.Description, descCol, "")
	descPad := max(0, descCol-ansi.StringWidth(truncDesc))
	var descRendered strings.Builder
	descRendered.WriteString(renderHighlightedText(truncDesc, searchTokens, descStyle, matchStyle))
	if descPad > 0 {
		descRendered.WriteString(descStyle.Render(strings.Repeat(" ", descPad)))
	}

	return labelRendered + descRendered.String()
}

func renderHighlightedText(text string, tokens []string, baseStyle, matchStyle lipgloss.Style) string {
	if text == "" {
		return ""
	}
	if len(tokens) == 0 {
		return baseStyle.Render(text)
	}

	runes := []rune(text)
	lowerRunes := make([]rune, len(runes))
	for i, r := range runes {
		lowerRunes[i] = unicode.ToLower(r)
	}

	matched := make([]bool, len(runes))
	anyMatch := false
	for _, token := range tokens {
		if token == "" {
			continue
		}
		tokRunes := []rune(token)
		for i, r := range tokRunes {
			tokRunes[i] = unicode.ToLower(r)
		}
		tokLen := len(tokRunes)
		if tokLen == 0 || tokLen > len(lowerRunes) {
			continue
		}
		for i := 0; i <= len(lowerRunes)-tokLen; i++ {
			match := true
			for j := 0; j < tokLen; j++ {
				if lowerRunes[i+j] != tokRunes[j] {
					match = false
					break
				}
			}
			if match {
				anyMatch = true
				for j := 0; j < tokLen; j++ {
					matched[i+j] = true
				}
			}
		}
	}

	if !anyMatch {
		return baseStyle.Render(text)
	}

	var b strings.Builder
	start := 0
	for start < len(runes) {
		isMatch := matched[start]
		end := start + 1
		for end < len(runes) && matched[end] == isMatch {
			end++
		}
		seg := string(runes[start:end])
		if isMatch {
			b.WriteString(matchStyle.Render(seg))
		} else {
			b.WriteString(baseStyle.Render(seg))
		}
		start = end
	}
	return b.String()
}

func renderPaddedText(text string, width int, style lipgloss.Style) string {
	if width <= 0 {
		return ""
	}
	truncated := ansi.Truncate(text, width, "")
	pad := max(0, width-ansi.StringWidth(truncated))
	return style.Render(truncated + strings.Repeat(" ", pad))
}

func (m *ModelSelectorModel) move(delta int) {
	if len(m.filtered) == 0 {
		return
	}
	for i := m.selected + delta; i >= 0 && i < len(m.filtered); i += delta {
		if !m.Options[m.filtered[i]].Disabled {
			m.selected = i
			break
		}
	}
	m.keepSelectionVisible()
}

func (m *ModelSelectorModel) movePage(direction int) {
	if len(m.filtered) == 0 {
		return
	}
	step := max(1, m.visibleOptionRows())
	if direction < 0 {
		target := max(0, m.selected-step)
		for i := target; i >= 0; i-- {
			if !m.Options[m.filtered[i]].Disabled {
				m.selected = i
				m.keepSelectionVisible()
				return
			}
		}
		for i := target + 1; i < m.selected; i++ {
			if !m.Options[m.filtered[i]].Disabled {
				m.selected = i
				m.keepSelectionVisible()
				return
			}
		}
		return
	}
	target := min(len(m.filtered)-1, m.selected+step)
	for i := target; i < len(m.filtered); i++ {
		if !m.Options[m.filtered[i]].Disabled {
			m.selected = i
			m.keepSelectionVisible()
			return
		}
	}
	for i := target - 1; i > m.selected; i-- {
		if !m.Options[m.filtered[i]].Disabled {
			m.selected = i
			m.keepSelectionVisible()
			return
		}
	}
}

func (m ModelSelectorModel) visibleOptionRows() int {
	return max(1, m.computeLayout().optionRows)
}

func (m *ModelSelectorModel) keepSelectionVisible() {
	if len(m.filtered) == 0 {
		m.first = 0
		return
	}
	visibleRows := m.visibleOptionRows()
	if m.selected < m.first {
		m.first = m.selected
	}
	if m.selected >= m.first+visibleRows {
		m.first = m.selected - visibleRows + 1
	}
	maxFirst := max(0, len(m.filtered)-visibleRows)
	if m.first > maxFirst {
		m.first = maxFirst
	}
	if m.first < 0 {
		m.first = 0
	}
}

// Shared styles retained for ExecutorsPopupModel.
var (
	modelSelectorStyle = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#64748B"})
	modelSelectorTitle = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
				Bold(true)
	modelSelectorSelected = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
				Bold(true)
)

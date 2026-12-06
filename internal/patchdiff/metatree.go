package patchdiff

import (
	"path"
	"sort"
	"strings"
)

// ChangeKind classifies how a file differs from the effective baseline.
type ChangeKind int

const (
	ChangeAdded ChangeKind = iota + 1
	ChangeModified
	ChangeDeleted
)

// FileChange describes one changed file relative to the repository root.
type FileChange struct {
	Path      string // normalized POSIX relative path
	SHA256    string // current hash on disk (empty for ChangeDeleted)
	Kind      ChangeKind
	ObjectKey string // top-level metadata object identifier, e.g. "Documents/Поступление"
}

// CheckState is the 3-state checkbox status for metadata tree nodes.
type CheckState int

const (
	CheckUnchecked CheckState = iota
	CheckChecked
	CheckIndeterminate
)

// TreeNode represents a node in the 1C Configurator metadata tree.
type TreeNode struct {
	Key        string
	Label      string
	Icon       string // icon key from 1c-metadata-icons (e.g. "document", "form", "common_module")
	Order      int
	Parent     *TreeNode
	Children   []*TreeNode
	Files      []FileChange // non-empty on leaf nodes
	Check      CheckState
	ChangeKind ChangeKind // aggregated for leaf badge ([+] / [~])
}

type collectionDef struct {
	dir     string
	ruName  string
	icon    string
	common  bool
	order   int
	isForm  bool
	isTmpl  bool
	isSubsy bool
}

// Canonical 1C Configurator metadata tree order.
var collections = []collectionDef{
	// Общие
	{dir: "Subsystems", ruName: "Подсистемы", icon: "subsystem", common: true, order: 10, isSubsy: true},
	{dir: "CommonModules", ruName: "Общие модули", icon: "common_module", common: true, order: 20},
	{dir: "SessionParameters", ruName: "Параметры сеанса", icon: "session_parameter", common: true, order: 30},
	{dir: "Roles", ruName: "Роли", icon: "role", common: true, order: 40},
	{dir: "CommonAttributes", ruName: "Общие реквизиты", icon: "common_attribute", common: true, order: 50},
	{dir: "ExchangePlans", ruName: "Планы обмена", icon: "exchange_plan", common: true, order: 60},
	{dir: "FilterCriteria", ruName: "Критерии отбора", icon: "filter_criterion", common: true, order: 70},
	{dir: "EventSubscriptions", ruName: "Подписки на события", icon: "event_subscription", common: true, order: 80},
	{dir: "ScheduledJobs", ruName: "Регламентные задания", icon: "scheduled_job", common: true, order: 90},
	{dir: "Bots", ruName: "Боты", icon: "bot", common: true, order: 95},
	{dir: "FunctionalOptions", ruName: "Функциональные опции", icon: "functional_option", common: true, order: 100},
	{dir: "FunctionalOptionsParameters", ruName: "Параметры функциональных опций", icon: "functional_option_parameter", common: true, order: 110},
	{dir: "DefinedTypes", ruName: "Определяемые типы", icon: "defined_type", common: true, order: 120},
	{dir: "SettingsStorages", ruName: "Хранилища настроек", icon: "settings_storage", common: true, order: 130},
	{dir: "CommonCommands", ruName: "Общие команды", icon: "common_command", common: true, order: 140},
	{dir: "CommandGroups", ruName: "Группы команд", icon: "command_group", common: true, order: 150},
	{dir: "CommonForms", ruName: "Общие формы", icon: "common_form", common: true, order: 160, isForm: true},
	{dir: "CommonTemplates", ruName: "Общие макеты", icon: "common_template", common: true, order: 170, isTmpl: true},
	{dir: "CommonPictures", ruName: "Общие картинки", icon: "common_picture", common: true, order: 180},
	{dir: "XDTOPackages", ruName: "XDTO-пакеты", icon: "xdto_package", common: true, order: 190},
	{dir: "WebServices", ruName: "Web-сервисы", icon: "web_service", common: true, order: 200},
	{dir: "HTTPServices", ruName: "HTTP-сервисы", icon: "http_service", common: true, order: 210},
	{dir: "WSReferences", ruName: "WS-ссылки", icon: "ws_reference", common: true, order: 220},
	{dir: "WebSocketClients", ruName: "WebSocket-клиенты", icon: "web_socket_client", common: true, order: 225},
	{dir: "IntegrationServices", ruName: "Сервисы интеграции", icon: "integration_service", common: true, order: 230},
	{dir: "PaletteColors", ruName: "Цвета палитры", icon: "palette_color", common: true, order: 235},
	{dir: "StyleItems", ruName: "Элементы стиля", icon: "style_item", common: true, order: 240},
	{dir: "Styles", ruName: "Стили", icon: "style", common: true, order: 250},
	{dir: "Languages", ruName: "Языки", icon: "language", common: true, order: 260},

	// Основные разделы
	{dir: "Constants", ruName: "Константы", icon: "constant", order: 300},
	{dir: "Catalogs", ruName: "Справочники", icon: "catalog", order: 310},
	{dir: "Documents", ruName: "Документы", icon: "document", order: 320},
	{dir: "DocumentNumerators", ruName: "Нумераторы", icon: "document_numerator", order: 330},
	{dir: "Sequences", ruName: "Последовательности", icon: "sequence", order: 340},
	{dir: "DocumentJournals", ruName: "Журналы документов", icon: "document_journal", order: 350},
	{dir: "Enums", ruName: "Перечисления", icon: "enum", order: 360},
	{dir: "Reports", ruName: "Отчеты", icon: "report", order: 370},
	{dir: "DataProcessors", ruName: "Обработки", icon: "data_processor", order: 380},
	{dir: "ChartsOfCharacteristicTypes", ruName: "Планы видов характеристик", icon: "chart_of_characteristic_types", order: 390},
	{dir: "ChartsOfAccounts", ruName: "Планы счетов", icon: "chart_of_accounts", order: 400},
	{dir: "ChartsOfCalculationTypes", ruName: "Планы видов расчета", icon: "chart_of_calculation_types", order: 410},
	{dir: "InformationRegisters", ruName: "Регистры сведений", icon: "information_register", order: 420},
	{dir: "AccumulationRegisters", ruName: "Регистры накопления", icon: "accumulation_register", order: 430},
	{dir: "AccountingRegisters", ruName: "Регистры бухгалтерии", icon: "accounting_register", order: 440},
	{dir: "CalculationRegisters", ruName: "Регистры расчета", icon: "calculation_register", order: 450},
	{dir: "BusinessProcesses", ruName: "Бизнес-процессы", icon: "business_process", order: 460},
	{dir: "Tasks", ruName: "Задачи", icon: "task", order: 470},
	{dir: "ExternalDataSources", ruName: "Внешние источники данных", icon: "external_data_source", order: 480},
}

var collectionByLower = func() map[string]collectionDef {
	m := make(map[string]collectionDef, len(collections))
	for _, c := range collections {
		m[strings.ToLower(c.dir)] = c
	}
	return m
}()

type treeStep struct {
	key   string
	label string
	icon  string
	order int
}

// ObjectKeyForPath returns the top-level 1C metadata object identifier for a
// relative XML export path (e.g. "Documents/Поступление", "Configuration").
func ObjectKeyForPath(rel string) string {
	rel = normalizeRelPath(rel)
	if rel == "" {
		return "Configuration"
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 2 {
		return "Configuration"
	}
	col, ok := collectionByLower[strings.ToLower(parts[0])]
	if !ok {
		return "Configuration"
	}
	name := strings.TrimSuffix(parts[1], ".xml")
	return col.dir + "/" + name
}

// BuildMetadataTree constructs a 1C Configurator metadata tree containing only
// the supplied patchable (added/modified) files. All leaves start checked.
func BuildMetadataTree(changes []FileChange) *TreeNode {
	root := &TreeNode{
		Key:   "root",
		Label: "Конфигурация",
		Icon:  "configuration",
		Check: CheckChecked,
	}
	for _, ch := range changes {
		if ch.Kind == ChangeDeleted {
			continue
		}
		if ch.ObjectKey == "" {
			ch.ObjectKey = ObjectKeyForPath(ch.Path)
		}
		steps := classifyPath(ch.Path)
		cur := root
		for _, step := range steps {
			cur = cur.ensureChild(step.key, step.label, step.icon, step.order)
		}
		cur.Files = append(cur.Files, ch)
		if cur.ChangeKind == 0 || ch.Kind == ChangeModified {
			cur.ChangeKind = ch.Kind
		}
	}
	finalizeTree(root)
	// Do not auto-select Configuration.xml when other files changed: ibcmd-rs 0.4.4
	// reads the full Configuration.xml as an index automatically, whereas listing it
	// explicitly switches root Configuration/Properties merge from DoNotMerge to GetFromSecondConfiguration.
	if cfgNode := root.findChild("cfg:desc"); cfgNode != nil {
		_, totalFiles := root.TotalStats()
		if totalFiles > len(cfgNode.Files) {
			cfgNode.SetChecked(false)
		}
	}
	return root
}

func (n *TreeNode) findChild(key string) *TreeNode {
	for _, c := range n.Children {
		if c.Key == key {
			return c
		}
	}
	return nil
}

// HasConfigXML reports whether root Configuration.xml (cfg:desc) is present in the tree.
func (n *TreeNode) HasConfigXML() bool {
	return n != nil && n.findChild("cfg:desc") != nil
}

// IsConfigXMLSelected reports whether root Configuration.xml (cfg:desc) is checked.
func (n *TreeNode) IsConfigXMLSelected() bool {
	if n == nil {
		return false
	}
	c := n.findChild("cfg:desc")
	return c != nil && c.Check == CheckChecked
}

// HasPartialFormModuleOnly reports whether any form in the tree has a checked
// Module (leaf:module) while its modified sibling Form (leaf:form) is unchecked.
func (n *TreeNode) HasPartialFormModuleOnly() bool {
	if n == nil {
		return false
	}
	formLeaf := n.findChild("leaf:form")
	modLeaf := n.findChild("leaf:module")
	if formLeaf != nil && modLeaf != nil &&
		len(formLeaf.Files) > 0 && len(modLeaf.Files) > 0 &&
		formLeaf.Check == CheckUnchecked && modLeaf.Check == CheckChecked {
		return true
	}
	for _, c := range n.Children {
		if c.HasPartialFormModuleOnly() {
			return true
		}
	}
	return false
}

func (n *TreeNode) ensureChild(key, label, icon string, order int) *TreeNode {
	for _, child := range n.Children {
		if child.Key == key {
			if child.Icon == "" && icon != "" {
				child.Icon = icon
			}
			return child
		}
	}
	child := &TreeNode{
		Key:    key,
		Label:  label,
		Icon:   icon,
		Order:  order,
		Parent: n,
		Check:  CheckChecked,
	}
	n.Children = append(n.Children, child)
	return child
}

func finalizeTree(n *TreeNode) {
	if len(n.Files) > 1 {
		sort.Slice(n.Files, func(i, j int) bool {
			return n.Files[i].Path < n.Files[j].Path
		})
	}
	sort.Slice(n.Children, func(i, j int) bool {
		if n.Children[i].Order != n.Children[j].Order {
			return n.Children[i].Order < n.Children[j].Order
		}
		return strings.ToLower(n.Children[i].Label) < strings.ToLower(n.Children[j].Label)
	})
	for _, c := range n.Children {
		finalizeTree(c)
	}
	n.recalcCheck()
}

// IsLeaf reports whether the node has no child nodes and directly owns files.
func (n *TreeNode) IsLeaf() bool {
	return len(n.Children) == 0 && len(n.Files) > 0
}

// DisplayLabel returns the user-facing node text, adding a status suffix on leaves.
func (n *TreeNode) DisplayLabel() string {
	if !n.IsLeaf() {
		return n.Label
	}
	allAdded := true
	for _, f := range n.Files {
		if f.Kind != ChangeAdded {
			allAdded = false
			break
		}
	}
	if allAdded {
		return n.Label + " [новый]"
	}
	return n.Label
}

// Toggle flips the checkbox state of the node and updates descendants and ancestors.
func (n *TreeNode) Toggle() {
	if n.Check == CheckChecked {
		n.SetChecked(false)
	} else {
		n.SetChecked(true)
	}
}

// SetChecked sets checked/unchecked recursively on this node and its subtree,
// then updates parent 3-state checkboxes upward.
func (n *TreeNode) SetChecked(checked bool) {
	state := CheckUnchecked
	if checked {
		state = CheckChecked
	}
	setSubtreeCheck(n, state)
	for p := n.Parent; p != nil; p = p.Parent {
		p.recalcCheck()
	}
}

func setSubtreeCheck(n *TreeNode, state CheckState) {
	n.Check = state
	for _, c := range n.Children {
		setSubtreeCheck(c, state)
	}
}

func (n *TreeNode) recalcCheck() {
	if len(n.Children) == 0 {
		return
	}
	hasChecked := false
	hasUnchecked := false
	for _, c := range n.Children {
		switch c.Check {
		case CheckChecked:
			hasChecked = true
		case CheckUnchecked:
			hasUnchecked = true
		case CheckIndeterminate:
			hasChecked = true
			hasUnchecked = true
		}
	}
	switch {
	case hasChecked && hasUnchecked:
		n.Check = CheckIndeterminate
	case hasChecked:
		n.Check = CheckChecked
	default:
		n.Check = CheckUnchecked
	}
}

// SelectedFiles returns all checked files in deterministic sorted order.
func (n *TreeNode) SelectedFiles() []FileChange {
	var out []FileChange
	collectSelectedFiles(n, &out)
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out
}

func collectSelectedFiles(n *TreeNode, out *[]FileChange) {
	if len(n.Files) > 0 && n.Check == CheckChecked {
		*out = append(*out, n.Files...)
	}
	for _, c := range n.Children {
		collectSelectedFiles(c, out)
	}
}

// SelectedStats returns the count of distinct selected metadata objects and files.
func (n *TreeNode) SelectedStats() (objects int, files int) {
	selected := n.SelectedFiles()
	objs := make(map[string]struct{}, len(selected))
	for _, f := range selected {
		objs[f.ObjectKey] = struct{}{}
	}
	return len(objs), len(selected)
}

// TotalStats returns total distinct metadata objects and files in the tree.
func (n *TreeNode) TotalStats() (objects int, files int) {
	var all []FileChange
	collectAllFiles(n, &all)
	objs := make(map[string]struct{}, len(all))
	for _, f := range all {
		objs[f.ObjectKey] = struct{}{}
	}
	return len(objs), len(all)
}

func collectAllFiles(n *TreeNode, out *[]FileChange) {
	if len(n.Files) > 0 {
		*out = append(*out, n.Files...)
	}
	for _, c := range n.Children {
		collectAllFiles(c, out)
	}
}

func classifyPath(rel string) []treeStep {
	rel = normalizeRelPath(rel)
	parts := strings.Split(rel, "/")
	if len(parts) == 0 {
		return []treeStep{{key: rel, label: rel, order: 999}}
	}

	// Root configuration files (Configuration.xml, Ext/*)
	if len(parts) == 1 || strings.EqualFold(parts[0], "Ext") {
		return classifyRootFile(parts)
	}

	col, ok := collectionByLower[strings.ToLower(parts[0])]
	if !ok {
		return []treeStep{{key: "other:" + rel, label: rel, order: 999}}
	}

	var steps []treeStep
	if col.common {
		steps = append(steps, treeStep{key: "group:common", label: "Общие", icon: "common", order: 10})
	}
	steps = append(steps, treeStep{key: "col:" + col.dir, label: col.ruName, icon: col.icon, order: col.order})

	// Descriptor file directly in collection folder, e.g. Documents/Поступление.xml
	if len(parts) == 2 && strings.HasSuffix(strings.ToLower(parts[1]), ".xml") {
		objName := strings.TrimSuffix(parts[1], ".xml")
		steps = append(steps, treeStep{key: "obj:" + objName, label: objName, icon: col.icon, order: 100})
		switch {
		case col.isForm:
			steps = append(steps, treeStep{key: "leaf:form", label: "Форма", icon: "form", order: 10})
		case col.isTmpl:
			steps = append(steps, treeStep{key: "leaf:template", label: "Макет", icon: "template", order: 10})
		default:
			steps = append(steps, treeStep{key: "leaf:descriptor", label: "Описание объекта", icon: col.icon, order: 10})
		}
		return steps
	}

	objName := parts[1]
	steps = append(steps, treeStep{key: "obj:" + objName, label: objName, icon: col.icon, order: 100})
	rest := parts[2:]

	// CommonForms: CommonForms/Форма/Ext/Form.xml & CommonForms/Форма/Ext/Form/Module.bsl
	if col.isForm {
		return append(steps, classifyFormSubpath(rest)...)
	}
	// CommonTemplates: CommonTemplates/Макет/Ext/Template.*
	if col.isTmpl {
		return append(steps, treeStep{key: "leaf:template", label: "Макет", icon: "template", order: 10})
	}
	// Nested subsystems: Subsystems/A/Subsystems/B/...
	if col.isSubsy {
		return append(steps, classifySubsystemSubpath(rest)...)
	}

	return append(steps, classifyObjectSubpath(rest, col.icon)...)
}

func classifyRootFile(parts []string) []treeStep {
	joined := strings.Join(parts, "/")
	lower := strings.ToLower(joined)
	switch {
	case lower == "configuration.xml":
		return []treeStep{{key: "cfg:desc", label: "Описание конфигурации", icon: "configuration", order: 1}}
	case lower == "ext/managedapplicationmodule.bsl":
		return []treeStep{{key: "cfg:managed_app", label: "Модуль управляемого приложения", icon: "common_module", order: 2}}
	case lower == "ext/sessionmodule.bsl":
		return []treeStep{{key: "cfg:session", label: "Модуль сеанса", icon: "common_module", order: 3}}
	case lower == "ext/ordinaryapplicationmodule.bsl":
		return []treeStep{{key: "cfg:ordinary_app", label: "Модуль обычного приложения", icon: "common_module", order: 4}}
	case lower == "ext/externalconnectionmodule.bsl":
		return []treeStep{{key: "cfg:ext_conn", label: "Модуль внешнего соединения", icon: "common_module", order: 5}}
	case lower == "ext/commandinterface.xml":
		return []treeStep{{key: "cfg:cmd_iface", label: "Командный интерфейс", icon: "command_group", order: 6}}
	case lower == "ext/mainsectioncommandinterface.xml":
		return []treeStep{{key: "cfg:main_cmd_iface", label: "Командный интерфейс основного раздела", icon: "command_group", order: 7}}
	case lower == "ext/homepageworkarea.xml":
		return []treeStep{{key: "cfg:home_area", label: "Рабочая область начальной страницы", icon: "form", order: 8}}
	case lower == "ext/clientapplicationinterface.xml":
		return []treeStep{{key: "cfg:client_iface", label: "Интерфейс клиентского приложения", icon: "style", order: 9}}
	case strings.HasPrefix(lower, "ext/help/"):
		return []treeStep{{key: "cfg:help", label: "Справка", icon: "template", order: 9}}
	default:
		return []treeStep{{key: "cfg:" + lower, label: path.Base(joined), icon: "configuration", order: 9}}
	}
}

func classifySubsystemSubpath(rest []string) []treeStep {
	if len(rest) == 0 {
		return []treeStep{{key: "leaf:descriptor", label: "Описание объекта", icon: "subsystem", order: 10}}
	}
	if strings.EqualFold(rest[0], "Subsystems") && len(rest) >= 2 {
		steps := []treeStep{{key: "sub:subsystems", label: "Подсистемы", icon: "subsystem", order: 50}}
		if len(rest) == 2 && strings.HasSuffix(strings.ToLower(rest[1]), ".xml") {
			name := strings.TrimSuffix(rest[1], ".xml")
			return append(steps,
				treeStep{key: "obj:" + name, label: name, icon: "subsystem", order: 100},
				treeStep{key: "leaf:descriptor", label: "Описание объекта", icon: "subsystem", order: 10},
			)
		}
		name := rest[1]
		steps = append(steps, treeStep{key: "obj:" + name, label: name, icon: "subsystem", order: 100})
		return append(steps, classifySubsystemSubpath(rest[2:])...)
	}
	return classifyObjectSubpath(rest, "subsystem")
}

func classifyObjectSubpath(rest []string, objIcon string) []treeStep {
	if len(rest) == 0 {
		return []treeStep{{key: "leaf:descriptor", label: "Описание объекта", icon: objIcon, order: 10}}
	}
	head := strings.ToLower(rest[0])
	switch head {
	case "ext":
		return classifyObjectExt(rest[1:], objIcon)
	case "forms":
		if len(rest) == 1 {
			return []treeStep{{key: "sub:forms", label: "Формы", icon: "form", order: 40}}
		}
		steps := []treeStep{{key: "sub:forms", label: "Формы", icon: "form", order: 40}}
		if len(rest) == 2 && strings.HasSuffix(strings.ToLower(rest[1]), ".xml") {
			formName := strings.TrimSuffix(rest[1], ".xml")
			return append(steps,
				treeStep{key: "form:" + formName, label: formName, icon: "form", order: 100},
				treeStep{key: "leaf:form", label: "Форма", icon: "form", order: 10},
			)
		}
		formName := rest[1]
		steps = append(steps, treeStep{key: "form:" + formName, label: formName, icon: "form", order: 100})
		return append(steps, classifyFormSubpath(rest[2:])...)
	case "commands":
		if len(rest) < 2 {
			return []treeStep{{key: "sub:commands", label: "Команды", icon: "command", order: 50}}
		}
		cmdName := strings.TrimSuffix(rest[1], ".xml")
		return []treeStep{
			{key: "sub:commands", label: "Команды", icon: "command", order: 50},
			{key: "cmd:" + cmdName, label: cmdName, icon: "command", order: 100},
			{key: "leaf:cmd_module", label: "Модуль", icon: "common_module", order: 10},
		}
	case "templates":
		if len(rest) < 2 {
			return []treeStep{{key: "sub:templates", label: "Макеты", icon: "template", order: 60}}
		}
		tmplName := strings.TrimSuffix(rest[1], ".xml")
		return []treeStep{
			{key: "sub:templates", label: "Макеты", icon: "template", order: 60},
			{key: "tmpl:" + tmplName, label: tmplName, icon: "template", order: 100},
		}
	case "recalculations":
		if len(rest) < 2 {
			return []treeStep{{key: "sub:recalc", label: "Перерасчеты", icon: "recalculation", order: 70}}
		}
		name := strings.TrimSuffix(rest[1], ".xml")
		steps := []treeStep{
			{key: "sub:recalc", label: "Перерасчеты", icon: "recalculation", order: 70},
			{key: "recalc:" + name, label: name, icon: "recalculation", order: 100},
		}
		if len(rest) > 2 {
			return append(steps, classifyObjectSubpath(rest[2:], "recalculation")...)
		}
		return append(steps, treeStep{key: "leaf:descriptor", label: "Описание объекта", icon: "recalculation", order: 10})
	case "tables", "cubes", "functions":
		ruSub := map[string]string{"tables": "Таблицы", "cubes": "Кубы", "functions": "Функции"}[head]
		subIcon := map[string]string{"tables": "external_data_source_table", "cubes": "cube", "functions": "function"}[head]
		if len(rest) < 2 {
			return []treeStep{{key: "sub:" + head, label: ruSub, icon: subIcon, order: 70}}
		}
		name := strings.TrimSuffix(rest[1], ".xml")
		steps := []treeStep{
			{key: "sub:" + head, label: ruSub, icon: subIcon, order: 70},
			{key: head + ":" + name, label: name, icon: subIcon, order: 100},
		}
		if len(rest) > 2 {
			return append(steps, classifyObjectSubpath(rest[2:], subIcon)...)
		}
		return append(steps, treeStep{key: "leaf:descriptor", label: "Описание объекта", icon: subIcon, order: 10})
	default:
		joined := strings.Join(rest, "/")
		return []treeStep{{key: "raw:" + strings.ToLower(joined), label: joined, icon: objIcon, order: 90}}
	}
}

func classifyFormSubpath(rest []string) []treeStep {
	if len(rest) == 0 {
		return []treeStep{{key: "leaf:form", label: "Форма", icon: "form", order: 10}}
	}
	joined := strings.ToLower(strings.Join(rest, "/"))
	switch {
	case joined == "ext/form/module.bsl" || strings.HasSuffix(joined, "/module.bsl"):
		return []treeStep{{key: "leaf:module", label: "Модуль", icon: "common_module", order: 20}}
	case strings.HasPrefix(joined, "ext/help/"):
		return []treeStep{{key: "leaf:help", label: "Справка", icon: "template", order: 30}}
	default:
		return []treeStep{{key: "leaf:form", label: "Форма", icon: "form", order: 10}}
	}
}

func classifyObjectExt(extRest []string, objIcon string) []treeStep {
	if len(extRest) == 0 {
		return []treeStep{{key: "leaf:ext", label: "Файлы", icon: objIcon, order: 30}}
	}
	joined := strings.ToLower(strings.Join(extRest, "/"))
	switch {
	case joined == "objectmodule.bsl":
		return []treeStep{{key: "leaf:object_module", label: "Модуль объекта", icon: "common_module", order: 20}}
	case joined == "managermodule.bsl":
		return []treeStep{{key: "leaf:manager_module", label: "Модуль менеджера", icon: "common_module", order: 21}}
	case joined == "recordsetmodule.bsl":
		return []treeStep{{key: "leaf:recordset_module", label: "Модуль набора записей", icon: "common_module", order: 22}}
	case joined == "valuemanagermodule.bsl":
		return []treeStep{{key: "leaf:valmgr_module", label: "Модуль менеджера значения", icon: "common_module", order: 23}}
	case joined == "commandmodule.bsl":
		return []treeStep{{key: "leaf:command_module", label: "Модуль команды", icon: "common_module", order: 24}}
	case joined == "module.bsl":
		return []treeStep{{key: "leaf:module", label: "Модуль", icon: "common_module", order: 20}}
	case joined == "predefined.xml":
		return []treeStep{{key: "leaf:predefined", label: "Предопределённые", icon: "enum_value", order: 25}}
	case joined == "rights.xml":
		return []treeStep{{key: "leaf:rights", label: "Права", icon: "role", order: 25}}
	case joined == "content.xml":
		return []treeStep{{key: "leaf:content", label: "Состав", icon: "exchange_plan", order: 25}}
	case joined == "commandinterface.xml":
		return []treeStep{{key: "leaf:cmd_iface", label: "Командный интерфейс", icon: "command_group", order: 26}}
	case joined == "flowchart.xml":
		return []treeStep{{key: "leaf:flowchart", label: "Карта маршрута", icon: "business_process", order: 26}}
	case joined == "picture.png" || strings.HasPrefix(joined, "picture."):
		return []treeStep{{key: "leaf:picture", label: "Картинка", icon: "common_picture", order: 26}}
	case strings.HasPrefix(joined, "help/"):
		return []treeStep{{key: "leaf:help", label: "Справка", icon: "template", order: 29}}
	default:
		return []treeStep{{key: "leaf:ext:" + joined, label: path.Base(joined), icon: objIcon, order: 30}}
	}
}

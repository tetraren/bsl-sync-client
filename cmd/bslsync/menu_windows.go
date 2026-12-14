package main

import (
	"syscall"
	"unsafe"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

type menuCommand struct {
	label, hint string
	enabled     bool
	run         func()
}

func (a *application) available() bool {
	return a.conversion == nil && a.reindexing == "" && !a.busy
}

func (a *application) commands(add bool) []menuCommand {
	ready := a.available()
	caps := a.detectLocalCapabilities()
	if add {
		canAddRepo := ready && a.config.Import == nil && len(a.config.Projects) < 32
		unpackHint := "Распаковать конфигурацию или расширение в XML или преобразовать в проект 1C:EDT и сразу подключить."
		if !caps.UnpackAvailable {
			unpackHint = "Недоступно: рядом с программой не найден bslunpack.exe."
		}
		return []menuCommand{
			{"Добавить папку…", "Выбрать существующую папку, задать имя и режим работы (Локальный MCP / Сервер).", canAddRepo, a.add},
			{"Добавить CF/CFE…", unpackHint, canAddRepo && caps.UnpackAvailable, a.importFile},
			{"Добавить справку платформы 1С…", "Выбрать файл shcntx_ru.hbk из папки bin установленной 1С для полной справки по типам и методам платформы.", canAddRepo, a.addPlatformHelp},
			{},
			{"Добавить базу 1С…", "Подключить живую базу 1С для read-only запросов ИИ (bsl_data MCP).", ready && a.config.Import == nil, a.addDataSource},
		}
	}
	if _, ds, ok := a.selectedDataSource(); ok {
		return a.dataSourceCommands(ds, ready)
	}
	if src, ok := a.selectedServerDirect(); ok {
		return a.serverDirectCommands(src, ready)
	}
	i, _ := a.selected()
	removing := i >= 0 && a.isRemoving(a.config.Projects[i].Name)
	active := ready && i >= 0 && a.config.Projects[i].Removal == nil && !removing && a.config.Import == nil
	isEDT := i >= 0 && isEDTProject(a.config.Projects[i].Folder)
	isHelp := i >= 0 && a.config.Projects[i].IsPlatformHelp()
	canContainerOp := active && caps.UnpackAvailable && !isEDT && !isHelp
	updateHint := "Обновить XML-репозиторий из CF/CFE по сохранённым хешам, перезаписывая только изменившиеся файлы. Для проектов 1C:EDT недоступно."
	packHint := "Собрать конфигурацию или расширение из XML-репозитория. Сборку проекта EDT выполняет 1C:EDT."
	if !caps.UnpackAvailable {
		updateHint = "Недоступно: рядом с программой не найден bslunpack.exe."
		packHint = updateHint
	}
	removeLabel := "Убрать…"
	removeHint := "Убрать репозиторий из списка. Локальные файлы на диске сохранятся."
	if i >= 0 {
		p := a.config.Projects[i]
		switch {
		case removing:
			removeLabel = "Убрать только на клиенте…"
			removeHint = "Удаление на сервере ещё выполняется. Убрать запись на клиенте сейчас."
		case p.Removal != nil:
			removeLabel = "Завершить удаление…"
			removeHint = "Повторить удаление на сервере BSL Hub или удалить запись только на клиенте."
		case !p.DisableRemote:
			removeHint = "Удалить серверную копию на BSL Hub и исключить репозиторий из списка. Локальные файлы сохранятся."
		case p.EnableLocal:
			removeHint = "Отключить локальный MCP для проекта и удалить служебный индекс. Исходные файлы сохранятся."
		}
	}
	return []menuCommand{
		{"Скопировать имя", "Скопировать имя репозитория в буфер обмена для указания ИИ-агенту.", i >= 0, func() {
			if idx, _ := a.selected(); idx >= 0 {
				name := a.config.Projects[idx].Name
				a.copyToClipboard(name, "Имя скопировано: "+name)
			}
		}},
		{"Открыть папку в проводнике", "Открыть каталог исходников выбранного репозитория.", i >= 0, func() {
			if idx, _ := a.selected(); idx >= 0 {
				a.openFolderInExplorer(a.config.Projects[idx].Folder)
			}
		}},
		{"Режим репозитория…", "Переключить репозиторий между локальным MCP и сервером BSL Hub.", active, a.editProjectModes},
		{"Полная проверка изменений", "Сверить файлы с индексом и обновить состояние репозитория.", active, a.reindexSelected},
		{"Переместить…", "Указать новую папку после переноса исходников на диске.", active, a.relocate},
		{},
		{"Обновить из CF/CFE…", updateHint, canContainerOp, a.updateFromContainer},
		{"Собрать в CF/CFE…", packHint, canContainerOp, a.packSelected},
		{"История патчей…", "Просмотреть применённые патчи или вернуть их в список изменений.", active && !isEDT && !isHelp, func() {
			if idx, _ := a.selected(); idx >= 0 {
				a.openPatchHistoryDialog(a.config.Projects[idx])
			}
		}},
		{},
		{removeLabel, removeHint, ready && i >= 0, a.remove},
	}
}

func (a *application) buttonMenu(add bool) {
	button := a.actionsButton
	if add {
		button = a.addButton
	}
	var rect win.RECT
	win.GetWindowRect(button.Handle(), &rect)
	a.popup(add, rect.Left, rect.Bottom)
}

// A single popup is active on the UI thread. WM_MENUSELECT covers both mouse and keyboard navigation.
var activeMenuHint func(uintptr, uintptr)
var previousMenuProc uintptr
var menuProc = syscall.NewCallback(func(hwnd win.HWND, msg uint32, w, l uintptr) uintptr {
	if msg == win.WM_MENUSELECT && activeMenuHint != nil {
		activeMenuHint(w, l)
	}
	return win.CallWindowProc(previousMenuProc, hwnd, msg, w, l)
})

func (a *application) popup(add bool, x, y int32) {
	a.popupMenu(a.commands(add), x, y)
}

func (a *application) popupMenu(items []menuCommand, x, y int32) {
	menu := win.CreatePopupMenu()
	if menu == 0 {
		return
	}
	defer win.DestroyMenu(menu)
	for i, item := range items {
		info := win.MENUITEMINFO{}
		info.CbSize = uint32(unsafe.Sizeof(info))
		info.FMask = win.MIIM_FTYPE
		if item.label == "" {
			info.FType = win.MFT_SEPARATOR
		} else {
			info.FMask |= win.MIIM_ID | win.MIIM_STRING | win.MIIM_STATE
			info.WID = uint32(i + 1)
			info.DwTypeData, _ = windows.UTF16PtrFromString(item.label)
			if !item.enabled {
				info.FState = win.MFS_DISABLED
			}
		}
		if !win.InsertMenuItem(menu, uint32(i), true, &info) {
			return
		}
	}
	owner := a.window.Handle()
	activeMenuHint = func(w, l uintptr) {
		id := int(uint16(w))
		hint := ""
		if win.HMENU(l) == menu && id > 0 && id <= len(items) {
			hint = items[id-1].hint
		}
		a.setStatusHint(hint)
	}
	previousMenuProc = win.SetWindowLongPtr(owner, win.GWLP_WNDPROC, menuProc)
	id := win.TrackPopupMenu(menu, win.TPM_RETURNCMD|win.TPM_RIGHTBUTTON, x, y, 0, owner, nil)
	win.SetWindowLongPtr(owner, win.GWLP_WNDPROC, previousMenuProc)
	activeMenuHint = nil
	a.setStatusHint("")
	if id > 0 && int(id) <= len(items) && items[id-1].enabled {
		items[id-1].run()
	}
}

func (a *application) installContextMenu() {
	var previous uintptr
	proc := syscall.NewCallback(func(hwnd win.HWND, msg uint32, w, l uintptr) uintptr {
		if msg != win.WM_CONTEXTMENU {
			return win.CallWindowProc(previous, hwnd, msg, w, l)
		}
		if a.conversion != nil {
			return 0
		}
		if key, ok := a.selectedRow(); !ok || (key.Kind != rowProject && key.Kind != rowDataSource) {
			return 0
		}
		pt := win.POINT{X: int32(win.GET_X_LPARAM(l)), Y: int32(win.GET_Y_LPARAM(l))}
		if pt.X == -1 && pt.Y == -1 {
			var rect win.RECT
			win.GetWindowRect(hwnd, &rect)
			pt = win.POINT{X: rect.Left + 24, Y: rect.Top + 36}
		}
		a.popup(false, pt.X, pt.Y)
		return 0
	})
	previous = win.SetWindowLongPtr(a.table.Handle(), win.GWLP_WNDPROC, proc)
}

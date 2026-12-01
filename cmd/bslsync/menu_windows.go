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
	return a.conversion == nil && a.reindexing == "" && a.removing == "" && !a.busy
}

func (a *application) commands(add bool) []menuCommand {
	ready := a.available()
	if add {
		return []menuCommand{
			{"Добавить папку...", "Выбрать существующую папку и подключить её к синхронизации с BSL Hub.", ready && a.config.Import == nil, a.add},
			{"Добавить CF/CFE...", "Распаковать конфигурацию или расширение в локальную папку, затем предложить синхронизацию.", ready, a.importFile},
			{"Добавить CF/CFE как проект EDT...", "Распаковать CF/CFE и преобразовать XML-выгрузку в проект 1C:EDT через 1cedtcli.", ready && a.config.Import == nil, func() { a.importContainer(true) }},
		}
	}
	i, _ := a.selected()
	active := ready && i >= 0 && a.config.Projects[i].Removal == nil && a.config.Import == nil
	canPack := active && !isEDTProject(a.config.Projects[i].Folder)
	return []menuCommand{
		{"Собрать в CF/CFE...", "Собрать конфигурацию или расширение из XML-репозитория. Сборку проекта EDT выполняет 1C:EDT.", canPack, a.packSelected},
		{},
		{"Полная проверка изменений в каталоге", "Сверить файлы с локальным индексом. Используйте, если исходники могли измениться, пока клиент был закрыт.", active, a.reindexSelected},
		{"Переместить...", "Указать новую папку после переноса исходников. Имя репозитория и ревизия сохранятся.", active, a.relocate},
		{},
		{"Убрать...", "После подтверждения удалить серверную копию и исключить её из индекса. Локальные файлы сохранятся.", ready && i >= 0, a.remove},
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
	items := a.commands(add)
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
		a.menuHint.SetText(hint)
	}
	previousMenuProc = win.SetWindowLongPtr(owner, win.GWLP_WNDPROC, menuProc)
	id := win.TrackPopupMenu(menu, win.TPM_RETURNCMD|win.TPM_RIGHTBUTTON, x, y, 0, owner, nil)
	win.SetWindowLongPtr(owner, win.GWLP_WNDPROC, previousMenuProc)
	activeMenuHint = nil
	a.menuHint.SetText("")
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
		pt := win.POINT{X: int32(win.GET_X_LPARAM(l)), Y: int32(win.GET_Y_LPARAM(l))}
		keyboard := pt.X == -1 && pt.Y == -1
		i := a.list.CurrentIndex()
		if !keyboard {
			win.ScreenToClient(hwnd, &pt)
			hit := win.SendMessage(hwnd, win.LB_ITEMFROMPOINT, 0, uintptr(uint32(uint16(pt.X))|uint32(uint16(pt.Y))<<16))
			if hit>>16 != 0 {
				return 0
			}
			i = int(uint16(hit))
		}
		var rect win.RECT
		if i < 0 || i >= len(a.config.Projects) || int32(win.SendMessage(hwnd, win.LB_GETITEMRECT, uintptr(i), uintptr(unsafe.Pointer(&rect)))) == -1 {
			return 0
		}
		if keyboard {
			pt = win.POINT{X: rect.Left, Y: rect.Bottom}
		} else if pt.Y < rect.Top || pt.Y >= rect.Bottom {
			return 0
		}
		a.list.SetCurrentIndex(i)
		win.ClientToScreen(hwnd, &pt)
		a.popup(false, pt.X, pt.Y)
		return 0
	})
	previous = win.SetWindowLongPtr(a.list.Handle(), win.GWLP_WNDPROC, proc)
}

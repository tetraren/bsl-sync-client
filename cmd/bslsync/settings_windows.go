package main

import (
	"errors"
	"strings"
	"time"

	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

func (a *application) openSettings() {
	var dialog *walk.Dialog
	var interval *walk.NumberEdit
	var startup *walk.CheckBox
	var edtCLI, edtTemp *walk.LineEdit
	var cache *walk.CheckBox
	var ok, cancel *walk.PushButton

	previousSeconds := int(a.config.CheckInterval() / time.Second)
	starts := startsAtLogin(a.exe)
	prompt := d.Dialog{
		AssignTo: &dialog, Title: "Настройки", Icon: a.window.Icon(), MinSize: d.Size{Width: 500},
		Layout:        d.VBox{Margins: d.Margins{Left: 18, Top: 14, Right: 18, Bottom: 14}, Spacing: 12},
		DefaultButton: &ok, CancelButton: &cancel,
		Children: []d.Widget{
			d.GroupBox{Title: "Синхронизация", Layout: d.HBox{Spacing: 8}, Children: []d.Widget{
				d.Label{Text: "Интервал проверки"},
				d.NumberEdit{AssignTo: &interval, MinSize: d.Size{Width: 86}, MaxSize: d.Size{Width: 86},
					MinValue: 1, MaxValue: syncclient.MaxCheckSeconds, Value: float64(previousSeconds),
					Increment: 1, SpinButtonsVisible: true},
				d.Label{Text: "сек."},
				d.HSpacer{},
			}},
			d.GroupBox{Title: "Приложение", Layout: d.VBox{Spacing: 8}, Children: []d.Widget{
				d.CheckBox{AssignTo: &startup, Text: "Запускать при входе в Windows", Checked: starts},
				d.Composite{Layout: d.VBox{MarginsZero: true, Spacing: 4}, Children: []d.Widget{
					d.Label{Text: "Папка данных"},
					d.LineEdit{ReadOnly: true, Text: a.dir, ToolTipText: a.dir},
				}},
			}},
			d.GroupBox{Title: "Импорт CF/CFE", Layout: d.VBox{Spacing: 8}, Children: []d.Widget{
				d.CheckBox{AssignTo: &cache, Text: "Использовать локальный индекс при распаковке", Checked: !a.config.DisableUnpackCache,
					ToolTipText: "Использовать сохранённые хеши при импорте CF/CFE. При выключенной настройке распаковщик пересчитывает хеши по файлам."},
				d.Label{Text: "Путь к 1cedtcli.exe"},
				edtCLIField(func() walk.Form { return dialog }, &edtCLI, a.config.EDTCLI),
				d.Label{Text: "Расположение временных файлов EDT"},
				edtDirectoryField(func() walk.Form { return dialog }, &edtTemp, a.config.EDTTempDir, edtTempHint, "%TEMP% (по умолчанию)"),
			}},
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.HSpacer{},
				d.PushButton{AssignTo: &ok, Text: "ОК", ToolTipText: "Сохранить настройки и применить их к работе клиента.", MinSize: d.Size{Width: 90}, OnClicked: func() {
					err := a.applySettings(int(interval.Value()), startup.Checked(), starts, edtCLI.Text(), edtTemp.Text(), cache.Checked())
					if err != nil {
						a.errors.Error("Не удалось применить настройки", "error", err)
						a.recordEvent(time.Now(), "Ошибка настроек: "+err.Error())
						walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconError)
						return
					}
					dialog.Accept()
				}},
				d.PushButton{AssignTo: &cancel, Text: "Отмена", ToolTipText: "Закрыть окно без сохранения изменений.", MinSize: d.Size{Width: 90}, OnClicked: func() { dialog.Cancel() }},
			}},
		},
	}
	if _, err := prompt.Run(a.window); err != nil {
		a.showError(err)
	}
}

func (a *application) applySettings(seconds int, startup, previousStartup bool, edtCLI, edtTemp string, cache bool) error {
	if seconds < 1 || seconds > syncclient.MaxCheckSeconds {
		return errors.New("укажите интервал от 1 до 3600 секунд")
	}
	edtCLI = strings.TrimSpace(edtCLI)
	if edtCLI != "" && edtCLI != a.config.EDTCLI {
		var err error
		if edtCLI, err = validateEDTCLI(edtCLI); err != nil {
			return err
		}
	}
	edtTemp = normalizeEDTTempDir(edtTemp)
	if edtTemp != "" && edtTemp != a.config.EDTTempDir {
		if _, err := resolveEDTTempDir(edtTemp); err != nil {
			return err
		}
	}
	if startup != previousStartup {
		if err := setStartup(a.exe, startup); err != nil {
			return err
		}
	}
	intervalChanged := time.Duration(seconds)*time.Second != a.config.CheckInterval()
	if !intervalChanged && edtCLI == a.config.EDTCLI && edtTemp == a.config.EDTTempDir && cache == !a.config.DisableUnpackCache {
		return nil
	}
	next := a.config
	next.CheckSeconds = seconds
	next.EDTCLI = edtCLI
	next.EDTTempDir = edtTemp
	next.DisableUnpackCache = !cache
	if err := saveConfig(a.dir, next); err != nil {
		if startup != previousStartup {
			err = errors.Join(err, setStartup(a.exe, previousStartup))
		}
		return err
	}
	a.config = next
	if intervalChanged {
		a.restartWorkers()
	}
	return nil
}

func (a *application) updatePauseButton() {
	label := "Пауза"
	a.pause.SetToolTipText("Приостановить синхронизацию всех репозиториев до ручного возобновления, в том числе после перезапуска.")
	if a.config.Paused || (a.config.Import != nil && a.conversion == nil) {
		a.pause.SetToolTipText("Возобновить обмен всех репозиториев и проверить накопившиеся изменения.")
		label = "Продолжить"
	}
	_ = a.pause.SetText(label)
}

func (a *application) togglePause() {
	next := a.config
	if next.Import != nil && a.conversion == nil {
		if err := a.db.CheckResume(a.ctx); err != nil {
			a.showError(errors.Join(err, errors.New("Для восстановления выберите «Добавить CF/CFE...» и повторите распаковку исходного файла.")))
			return
		}
		next.Import = nil
		next.Paused = false
	} else {
		next.Paused = !next.Paused
	}
	if err := saveConfig(a.dir, next); err != nil {
		a.showError(err)
		return
	}
	a.config = next
	a.updatePauseButton()
	message := "Синхронизация возобновлена"
	if next.Paused {
		message = "Синхронизация приостановлена"
	}
	a.recordEvent(time.Now(), message)
	a.restartWorkers()
}

func (a *application) recordEvent(at time.Time, message string) {
	const maxEvents = 300
	message = strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(message))
	if message == "" {
		return
	}
	if strings.HasPrefix(message, "Ошибка") {
		if message == a.lastJournalError {
			return
		}
		a.lastJournalError = message
	}
	a.events = append(a.events, at.Local().Format("15:04")+" "+message)
	if len(a.events) > maxEvents {
		a.events = a.events[len(a.events)-maxEvents:]
	}
	_ = a.journal.SetText(strings.Join(a.events, "\r\n"))
	end := int(win.SendMessage(a.journal.Handle(), win.WM_GETTEXTLENGTH, 0, 0))
	a.journal.SetTextSelection(end, end)
	win.SendMessage(a.journal.Handle(), win.EM_SCROLLCARET, 0, 0)
}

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
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.HSpacer{},
				d.PushButton{AssignTo: &ok, Text: "ОК", MinSize: d.Size{Width: 90}, OnClicked: func() {
					err := a.applySettings(int(interval.Value()), startup.Checked(), starts)
					if err != nil {
						a.errors.Error("Не удалось применить настройки", "error", err)
						a.recordEvent(time.Now(), "Ошибка настроек: "+err.Error())
						walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconError)
						return
					}
					dialog.Accept()
				}},
				d.PushButton{AssignTo: &cancel, Text: "Отмена", MinSize: d.Size{Width: 90}, OnClicked: func() { dialog.Cancel() }},
			}},
		},
	}
	if _, err := prompt.Run(a.window); err != nil {
		a.showError(err)
	}
}

func (a *application) applySettings(seconds int, startup, previousStartup bool) error {
	if seconds < 1 || seconds > syncclient.MaxCheckSeconds {
		return errors.New("укажите интервал от 1 до 3600 секунд")
	}
	if startup != previousStartup {
		if err := setStartup(a.exe, startup); err != nil {
			return err
		}
	}
	if time.Duration(seconds)*time.Second == a.config.CheckInterval() {
		return nil
	}
	next := a.config
	next.CheckSeconds = seconds
	if err := saveConfig(a.dir, next); err != nil {
		if startup != previousStartup {
			err = errors.Join(err, setStartup(a.exe, previousStartup))
		}
		return err
	}
	a.config = next
	a.restartWorkers()
	return nil
}

func (a *application) updatePauseButton() {
	label := "Пауза"
	if a.config.Paused {
		label = "Продолжить"
	}
	_ = a.pause.SetText(label)
}

func (a *application) togglePause() {
	next := a.config
	next.Paused = !next.Paused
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
	a.events = append(a.events, at.Local().Format("15:04")+" "+message)
	if len(a.events) > maxEvents {
		a.events = a.events[len(a.events)-maxEvents:]
	}
	_ = a.journal.SetText(strings.Join(a.events, "\r\n"))
	end := int(win.SendMessage(a.journal.Handle(), win.WM_GETTEXTLENGTH, 0, 0))
	a.journal.SetTextSelection(end, end)
	win.SendMessage(a.journal.Handle(), win.EM_SCROLLCARET, 0, 0)
}

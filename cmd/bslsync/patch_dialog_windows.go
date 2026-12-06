package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"bsl-sync-client/internal/patchdiff"
	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

type patchDialogResult struct {
	outputPath            string
	mergePath             string
	platform              string
	selected              []patchdiff.FileChange
	partialFormModuleOnly bool
}

func defaultPatchPath(project syncclient.Project, ext string) string {
	dir := filepath.Dir(project.Folder)
	if dir == "" || dir == "." {
		dir = project.Folder
	}
	stamp := time.Now().Format("20060102-1504")
	return filepath.Join(dir, fmt.Sprintf("patch-%s-%s%s", project.Name, stamp, ext))
}

func mergeSettingsPathFor(patchPath string) string {
	ext := filepath.Ext(patchPath)
	stem := strings.TrimSuffix(patchPath, ext)
	return stem + ".merge.xml"
}

func (a *application) runPatchSelectionDialog(project syncclient.Project, info patchdiff.ConfigInfo, diff patchdiff.DiffResult, hasHistory bool) (*patchDialogResult, bool) {
	treeRoot := patchdiff.BuildMetadataTree(diff.Changes)
	totalObjs, totalFiles := treeRoot.TotalStats()
	if totalFiles == 0 {
		return nil, false
	}

	platforms := []string{patchdiff.Platform8327, patchdiff.Platform851}
	defaultPlatformIdx := 0
	if info.Platform == patchdiff.Platform851 {
		defaultPlatformIdx = 1
	}

	var dlg *walk.Dialog
	var treeHost *walk.Composite
	var treeCtrl *patchTreeControl
	var summaryLabel *walk.Label
	var mergeHintLabel *walk.Label
	var partialFormWarn *walk.TextLabel
	var platformCombo *walk.ComboBox
	var outputEdit *walk.LineEdit
	var buildBtn *walk.PushButton

	initialOut := defaultPatchPath(project, info.Ext)

	updateSummary := func() {
		objs, files := treeRoot.SelectedStats()
		if summaryLabel != nil {
			_ = summaryLabel.SetText(fmt.Sprintf("Выбрано: %d из %d объ. (файлов: %d из %d)", objs, totalObjs, files, totalFiles))
		}
		if partialFormWarn != nil {
			showWarn := treeRoot.HasPartialFormModuleOnly()
			if partialFormWarn.Visible() != showWarn {
				partialFormWarn.SetVisible(showWarn)
			}
		}
		if buildBtn != nil {
			out := ""
			if outputEdit != nil {
				out = strings.TrimSpace(outputEdit.Text())
			}
			buildBtn.SetEnabled(files > 0 && out != "")
		}
	}

	updateMergeHint := func() {
		if mergeHintLabel == nil || outputEdit == nil {
			return
		}
		out := strings.TrimSpace(outputEdit.Text())
		if out == "" {
			_ = mergeHintLabel.SetText("")
			return
		}
		_ = mergeHintLabel.SetText("Файл настроек объединения: " + filepath.Base(mergeSettingsPathFor(out)))
	}

	children := []d.Widget{
		d.Composite{
			Layout: d.HBox{MarginsZero: true, Spacing: 8},
			Children: []d.Widget{
				d.Label{Text: "Выберите объекты и файлы, которые попадут в патч:"},
				d.HSpacer{},
				d.PushButton{
					Text: "Выбрать все",
					OnClicked: func() {
						if treeCtrl != nil {
							treeCtrl.SetAllChecked(true)
						}
					},
				},
				d.PushButton{
					Text: "Снять все",
					OnClicked: func() {
						if treeCtrl != nil {
							treeCtrl.SetAllChecked(false)
						}
					},
				},
			},
		},
		d.Composite{
			AssignTo: &treeHost,
			MinSize:  d.Size{Height: 260},
			Layout:   d.VBox{MarginsZero: true},
		},
	}

	if treeRoot.HasConfigXML() {
		children = append(children, d.TextLabel{
			Text:     "Для добавления новых объектов отмечать Configuration.xml не требуется. Отмечайте только при изменении свойств самой конфигурации (комментарий, версия, основные роли/формы и т.д.).",
			MinSize:  d.Size{Width: 320},
			NoPrefix: true,
		})
	}

	children = append(children, d.TextLabel{
		AssignTo: &partialFormWarn,
		Text:     "Внимание: для выборочного переноса только модуля формы обязательно загрузите *.merge.xml в Конфигураторе.",
		MinSize:  d.Size{Width: 320},
		NoPrefix: true,
		Visible:  false,
	})

	if len(diff.Deleted) > 0 {
		children = append(children, d.Label{
			Text: fmt.Sprintf("Внимание: удалённые файлы (%d) не поддерживаются в патче — удалите их в Конфигураторе вручную.", len(diff.Deleted)),
		})
	}

	children = append(children,
		d.Composite{
			Layout: d.HBox{MarginsZero: true, Spacing: 8},
			Children: []d.Widget{
				d.Label{Text: "Платформа:"},
				d.ComboBox{
					AssignTo:     &platformCombo,
					Model:        platforms,
					CurrentIndex: defaultPlatformIdx,
					MinSize:      d.Size{Width: 96},
					MaxSize:      d.Size{Width: 110},
				},
				d.HSpacer{},
				d.Label{AssignTo: &summaryLabel, Text: ""},
			},
		},
		d.Composite{
			Layout: d.HBox{MarginsZero: true, Spacing: 8},
			Children: []d.Widget{
				d.Label{Text: "Файл патча:"},
				d.LineEdit{
					AssignTo: &outputEdit,
					Text:     initialOut,
					OnTextChanged: func() {
						updateMergeHint()
						updateSummary()
					},
				},
				d.PushButton{
					Text: "Обзор…",
					OnClicked: func() {
						chosen, err := savePatchFileDialog(dlg.Handle(), outputEdit.Text(), info.Ext)
						if err != nil {
							walk.MsgBox(dlg, title, err.Error(), walk.MsgBoxIconError)
							return
						}
						if chosen != "" {
							_ = outputEdit.SetText(chosen)
						}
					},
				},
			},
		},
		d.Label{
			AssignTo: &mergeHintLabel,
			Text:     "Файл настроек объединения: " + filepath.Base(mergeSettingsPathFor(initialOut)),
		},
	)

	bottomButtons := []d.Widget{
		d.PushButton{
			Text:        "Как применить патч…",
			ToolTipText: "Открыть инструкцию how-to-patch.html в браузере по умолчанию.",
			OnClicked: func() {
				a.openHowToPatch(info.Ext)
			},
		},
	}
	if hasHistory {
		bottomButtons = append(bottomButtons, d.PushButton{
			Text:        "История патчей…",
			ToolTipText: "Просмотреть ранее применённые патчи или вернуть их в список изменений.",
			OnClicked: func() {
				if a.openPatchHistoryDialog(project) {
					dlg.Cancel()
				}
			},
		})
	}

	var result *patchDialogResult
	bottomButtons = append(bottomButtons,
		d.HSpacer{},
		d.PushButton{
			AssignTo: &buildBtn,
			Text:     "Собрать патч",
			MinSize:  d.Size{Width: 112},
			OnClicked: func() {
				selected := treeRoot.SelectedFiles()
				if len(selected) == 0 {
					walk.MsgBox(dlg, title, "Выберите хотя бы один файл для включения в патч.", walk.MsgBoxIconWarning)
					return
				}
				outPath := strings.TrimSpace(outputEdit.Text())
				if outPath == "" {
					walk.MsgBox(dlg, title, "Укажите путь к файлу патча.", walk.MsgBoxIconWarning)
					return
				}
				if !strings.EqualFold(filepath.Ext(outPath), info.Ext) {
					outPath += info.Ext
				}
				plat := platforms[0]
				if idx := platformCombo.CurrentIndex(); idx >= 0 && idx < len(platforms) {
					plat = platforms[idx]
				}
				result = &patchDialogResult{
					outputPath:            outPath,
					mergePath:             mergeSettingsPathFor(outPath),
					platform:              plat,
					selected:              selected,
					partialFormModuleOnly: treeRoot.HasPartialFormModuleOnly(),
				}
				dlg.Accept()
			},
		},
		d.PushButton{
			Text:    "Отмена",
			MinSize: d.Size{Width: 88},
			OnClicked: func() {
				dlg.Cancel()
			},
		},
	)

	children = append(children, d.Composite{
		Layout:   d.HBox{MarginsZero: true, Spacing: 8},
		Children: bottomButtons,
	})

	spec := d.Dialog{
		AssignTo:      &dlg,
		Title:         fmt.Sprintf("Подготовка патча (%s) — %s [EXPERIMENTAL]", info.Ext, project.Name),
		Icon:          a.window.Icon(),
		MinSize:       d.Size{Width: 620, Height: 480},
		Size:          d.Size{Width: 680, Height: 540},
		DefaultButton: &buildBtn,
		Layout:        d.VBox{Margins: d.Margins{Left: 12, Top: 10, Right: 12, Bottom: 12}, Spacing: 8},
		Children:      children,
	}

	if err := spec.Create(a.window); err != nil {
		a.showError(err)
		return nil, false
	}
	ctrl, err := newPatchTreeControl(treeHost, buildBtn.Handle(), treeRoot, updateSummary)
	if err != nil {
		dlg.Dispose()
		a.showError(err)
		return nil, false
	}
	treeCtrl = ctrl
	updateSummary()
	updateMergeHint()

	if dlg.Run() != walk.DlgCmdOK || result == nil {
		return nil, false
	}
	return result, true
}

func savePatchFileDialog(owner win.HWND, currentPath, ext string) (string, error) {
	utf := func(s string) *uint16 { p, _ := windows.UTF16PtrFromString(s); return p }
	buf := make([]uint16, 32768)
	base := filepath.Base(currentPath)
	if base == "" || base == "." {
		base = "patch" + ext
	}
	name, _ := windows.UTF16FromString(base)
	copy(buf, name)
	filter, _ := windows.UTF16FromString("Патч 1С (*" + ext + ")")
	pattern, _ := windows.UTF16FromString("*" + ext)
	filter = append(append(filter, pattern...), 0)
	initDir := filepath.Dir(currentPath)
	ofn := win.OPENFILENAME{
		HwndOwner:       owner,
		LpstrFile:       &buf[0],
		NMaxFile:        uint32(len(buf)),
		LpstrDefExt:     utf(strings.TrimPrefix(ext, ".")),
		LpstrFilter:     &filter[0],
		NFilterIndex:    1,
		LpstrTitle:      utf("Сохранить патч " + ext),
		LpstrInitialDir: utf(initDir),
		Flags:           win.OFN_EXPLORER | win.OFN_NOCHANGEDIR | win.OFN_PATHMUSTEXIST | win.OFN_OVERWRITEPROMPT,
	}
	ofn.LStructSize = uint32(unsafe.Sizeof(ofn))
	if !win.GetSaveFileName(&ofn) {
		if code := win.CommDlgExtendedError(); code != 0 {
			return "", fmt.Errorf("диалог сохранения: 0x%x", code)
		}
		return "", nil
	}
	return windows.UTF16ToString(buf), nil
}

type patchHistoryModel struct {
	walk.TableModelBase
	items []patchdiff.SnapshotInfo
}

func (m *patchHistoryModel) RowCount() int { return len(m.items) }

func (m *patchHistoryModel) Value(row, col int) any {
	if row < 0 || row >= len(m.items) {
		return ""
	}
	it := m.items[row]
	switch col {
	case 0:
		at := it.AppliedAt
		if at.IsZero() {
			at = it.CreatedAt
		}
		return at.Format("02.01.2006 15:04")
	case 1:
		return filepath.Base(it.PatchFile)
	case 2:
		return fmt.Sprintf("%d", it.FileCount)
	case 3:
		return it.Platform
	default:
		return ""
	}
}

// openPatchHistoryDialog displays applied patches for project and allows reverting
// any of them (Undo "Патч применён"). Returns true if any patch was reverted.
func (a *application) openPatchHistoryDialog(project syncclient.Project) bool {
	if a.diff == nil || project.DiffID == "" {
		walk.MsgBox(a.window, title, "История применённых патчей для этого репозитория пока пуста.", walk.MsgBoxIconInformation)
		return false
	}
	items, err := a.diff.AppliedPatches(a.ctx, project.DiffID, 50)
	if err != nil {
		a.showError(err)
		return false
	}
	if len(items) == 0 {
		walk.MsgBox(a.window, title, "Нет применённых патчей с момента последнего импорта конфигурации.", walk.MsgBoxIconInformation)
		return false
	}

	model := &patchHistoryModel{items: items}
	var dlg *walk.Dialog
	var tbl *walk.TableView
	var revertBtn, openBtn *walk.PushButton
	revertedAny := false

	updateButtons := func() {
		idx := -1
		if tbl != nil {
			idx = tbl.CurrentIndex()
		}
		hasSel := idx >= 0 && idx < len(model.items)
		if revertBtn != nil {
			revertBtn.SetEnabled(hasSel)
		}
		if openBtn != nil {
			openBtn.SetEnabled(hasSel && model.items[idx].PatchFile != "")
		}
	}

	_, err = d.Dialog{
		AssignTo: &dlg,
		Title:    fmt.Sprintf("История патчей — %s", project.Name),
		Icon:     a.window.Icon(),
		MinSize:  d.Size{Width: 560, Height: 340},
		Layout:   d.VBox{Margins: d.Margins{Left: 12, Top: 10, Right: 12, Bottom: 12}, Spacing: 8},
		Children: []d.Widget{
			d.Label{Text: "Применённые патчи с последнего импорта/обновления CF/CFE. Вы можете вернуть любой патч в список изменений:"},
			d.TableView{
				AssignTo:              &tbl,
				Model:                 model,
				AlternatingRowBG:      true,
				ColumnsOrderable:      false,
				MinSize:               d.Size{Height: 180},
				OnCurrentIndexChanged: updateButtons,
				Columns: []d.TableViewColumn{
					{Title: "Применён", Width: 130},
					{Title: "Файл патча", Width: 250},
					{Title: "Файлов", Width: 70},
					{Title: "Платформа", Width: 80},
				},
			},
			d.Composite{
				Layout: d.HBox{MarginsZero: true, Spacing: 8},
				Children: []d.Widget{
					d.PushButton{
						AssignTo:    &revertBtn,
						Text:        "Вернуть в изменения",
						Enabled:     false,
						ToolTipText: "Отменить подтверждение выбранного патча. Файлы на диске не изменяются — объекты снова появятся в списке на патч.",
						OnClicked: func() {
							idx := tbl.CurrentIndex()
							if idx < 0 || idx >= len(model.items) {
								return
							}
							it := model.items[idx]
							msg := fmt.Sprintf("Отменить подтверждение патча «%s» (файлов: %d)?\r\n\r\nФайлы в папке репозитория не изменятся, объекты снова появятся в списке изменений.", filepath.Base(it.PatchFile), it.FileCount)
							if walk.MsgBox(dlg, title, msg, walk.MsgBoxYesNo|walk.MsgBoxIconQuestion|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
								return
							}
							if err := a.diff.RevertPatch(a.ctx, it.ID); err != nil {
								walk.MsgBox(dlg, title, err.Error(), walk.MsgBoxIconError)
								return
							}
							revertedAny = true
							a.recordEvent(time.Now(), fmt.Sprintf("[%s] Отменено подтверждение патча %s — объекты возвращены в список изменений", project.Name, filepath.Base(it.PatchFile)))
							model.items = append(model.items[:idx], model.items[idx+1:]...)
							model.PublishRowsReset()
							if len(model.items) > 0 {
								model.PublishRowsChanged(0, len(model.items)-1)
							}
							updateButtons()
							a.refreshPatchState(project.Name)
						},
					},
					d.PushButton{
						AssignTo: &openBtn,
						Text:     "Показать файл",
						Enabled:  false,
						OnClicked: func() {
							idx := tbl.CurrentIndex()
							if idx >= 0 && idx < len(model.items) {
								a.revealFileInExplorer(model.items[idx].PatchFile)
							}
						},
					},
					d.HSpacer{},
					d.PushButton{
						Text:    "Закрыть",
						MinSize: d.Size{Width: 88},
						OnClicked: func() {
							dlg.Accept()
						},
					},
				},
			},
		},
	}.Run(a.window)
	if err != nil {
		a.showError(err)
	}
	return revertedAny
}

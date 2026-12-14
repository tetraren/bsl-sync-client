package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
)

type rowKind uint8

const (
	rowNone rowKind = iota
	rowProject
	rowDataSource
	rowServerDirect
	rowImport
)

type rowKey struct {
	Kind rowKind
	ID   string
}

type repoRow struct {
	Key          rowKey
	ProjectName  string // non-empty only for project rows
	DataSourceID string // non-empty only for 1C data source rows
	Display      string
	Mode         string
	Status       string
	Index        string
	Folder       string
}

type repoTableModel struct {
	walk.TableModelBase
	rows []repoRow
}

func (m *repoTableModel) RowCount() int {
	return len(m.rows)
}

func (m *repoTableModel) Value(row, col int) any {
	if row < 0 || row >= len(m.rows) {
		return ""
	}
	item := m.rows[row]
	switch col {
	case 0:
		return item.Display
	case 1:
		return item.Mode
	case 2:
		return item.Status
	case 3:
		return item.Index
	default:
		return ""
	}
}

// setRows updates the table model and returns true when the row structure
// (count or project order) changed so the caller should restore selection.
// When only cell values changed, PublishRowsChanged triggers LVM_REDRAWITEMS
// directly without PublishRowsReset's LVSICF_NOINVALIDATEALL repaint drop.
func (m *repoTableModel) setRows(rows []repoRow) bool {
	if slices.Equal(m.rows, rows) {
		return false
	}
	if len(m.rows) == len(rows) {
		sameOrder := true
		first, last := -1, -1
		for i := range rows {
			if m.rows[i].Key != rows[i].Key {
				sameOrder = false
				break
			}
			if m.rows[i] != rows[i] {
				if first < 0 {
					first = i
				}
				last = i
			}
		}
		if sameOrder {
			m.rows = rows
			if first >= 0 {
				m.PublishRowsChanged(first, last)
			}
			return false
		}
	}
	m.rows = rows
	m.PublishRowsReset()
	if len(rows) > 0 {
		m.PublishRowsChanged(0, len(rows)-1)
	}
	return true
}

func projectModeLabel(project syncclient.Project) string {
	remote := !project.DisableRemote
	var mode string
	switch {
	case project.EnableLocal && remote:
		mode = "Локальный + Сервер"
	case project.EnableLocal:
		mode = "Локальный MCP"
	case remote:
		mode = "Сервер"
	default:
		mode = "Отключён"
	}
	if project.IsPlatformHelp() {
		return "Справка 1С · " + mode
	}
	return mode
}

func (a *application) buildRepoRow(project syncclient.Project) repoRow {
	row := repoRow{
		Key:         rowKey{Kind: rowProject, ID: project.Name},
		ProjectName: project.Name,
		Display:     project.Name,
		Mode:        projectModeLabel(project),
		Folder:      project.Folder,
	}

	var parts []string
	remoteEnabled := !project.DisableRemote

	switch {
	case a.isRemoving(project.Name):
		parts = append(parts, formatRemovalStatus(a.removals[project.Name], time.Now()))
	case project.Removal != nil:
		parts = append(parts, a.pendingRemovalStatus(project.Name))
	case project.Name == a.reindexing:
		parts = append(parts, "Сверка локального индекса…")
	case a.conversion != nil && project.Name == a.conversion.project:
		parts = append(parts, a.conversion.stage)
	case a.config.Import != nil || (a.conversion != nil && a.conversion.kind != "patch") || a.config.Paused:
		parts = append(parts, "На паузе")
	default:
		if project.EnableLocal {
			if local := a.localMessage(project); local != "" {
				if remoteEnabled {
					parts = append(parts, "MCP: "+local)
				} else {
					parts = append(parts, local)
				}
			}
		}
		if remoteEnabled {
			remoteMsg := a.remoteStatusMessage(project)
			if remoteMsg != "" {
				if project.EnableLocal {
					parts = append(parts, "Сервер: "+remoteMsg)
				} else {
					parts = append(parts, remoteMsg)
				}
			}
		}
	}

	if len(parts) == 0 {
		row.Status = "Отключён"
	} else {
		row.Status = parts[0]
		for _, p := range parts[1:] {
			row.Status += "  ·  " + p
		}
	}

	if st, ok := a.patchStates[project.Name]; ok && st.isMD && project.Removal == nil && !a.isRemoving(project.Name) {
		switch {
		case st.pending != nil:
			row.Status += "  ·  патч готов"
		case st.objectCount > 0:
			row.Status += fmt.Sprintf("  ·  изм.: %d", st.objectCount)
		}
	}

	row.Index = a.projectIndexSummary(project)
	return row
}

func (a *application) remoteStatusMessage(project syncclient.Project) string {
	if job := a.tasks[project.Name]; job != nil {
		if job.progress.IndexState == "pending" && (job.progress.Indexing || job.progress.ProgressStage != "") {
			started := job.progress.IndexingStartedAt
			if started != nil && !started.IsZero() {
				return syncclient.FormatIndexingStage(job.progress.ProgressStage, job.progress.ProgressCurrent, job.progress.ProgressTotal, started.Local())
			}
		}
		return job.progress.Message
	}
	if a.progress[project.Name].FolderMissing {
		return syncclient.ErrFolderNotFound.Error()
	}
	if syncclient.ValidateConnection(a.config) != nil {
		return "сервер не настроен"
	}
	return "ожидает входа (OAuth)"
}

func formatRemovalStatus(rem *activeRemoval, now time.Time) string {
	if rem == nil {
		return "удаление не завершено"
	}
	if rem.inProgress && !rem.startedAt.IsZero() {
		elapsed := now.Sub(rem.startedAt)
		if elapsed >= 2*time.Second {
			totalSec := int(elapsed.Round(time.Second) / time.Second)
			return fmt.Sprintf("удаление из кэша сервера (%d:%02d)", totalSec/60, totalSec%60)
		}
	}
	return "удаление из кэша сервера…"
}

func (a *application) pendingRemovalStatus(name string) string {
	if a.removalErrors != nil && a.removalErrors[name] != "" {
		return "ошибка удаления с сервера"
	}
	if !a.signed {
		return "удаление ожидает входа (OAuth)"
	}
	return "удаление не завершено"
}

func (a *application) projectIndexSummary(project syncclient.Project) string {
	if a.isRemoving(project.Name) || project.Removal != nil {
		return "—"
	}
	unit := "мод."
	if project.IsPlatformHelp() {
		unit = ".hbk"
	}
	var parts []string
	if project.EnableLocal {
		if st, ok := a.localProgress[project.LocalProjectID]; ok && st.IndexedAt != nil && !st.IndexedAt.IsZero() {
			label := st.IndexedAt.Local().Format("15:04:05")
			if st.Documents > 0 {
				label = fmt.Sprintf("%s (%d %s)", label, st.Documents, unit)
			}
			parts = append(parts, label)
		}
	}
	if !project.DisableRemote {
		progress := a.progress[project.Name]
		if progress.IndexedAt != nil && !progress.IndexedAt.IsZero() {
			if progress.Documents > 0 {
				parts = append(parts, fmt.Sprintf("%s (%d %s)", progress.IndexedAt.Local().Format("15:04:05"), progress.Documents, unit))
			} else if progress.Revision > 0 {
				parts = append(parts, fmt.Sprintf("%s (рев. %d)", progress.IndexedAt.Local().Format("15:04:05"), progress.Revision))
			}
		} else if progress.Revision > 0 {
			parts = append(parts, fmt.Sprintf("рев. %d", progress.Revision))
		}
	}
	if len(parts) == 0 {
		return "—"
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return parts[0] + " | " + parts[1]
}

func (a *application) buildConversionRow() repoRow {
	name := a.conversion.project
	if name == "" {
		name = filepath.Base(a.conversion.folder)
	}
	return repoRow{
		Key:         rowKey{Kind: rowImport, ID: a.conversion.folder},
		ProjectName: "",
		Display:     name,
		Mode:        "Импорт",
		Status:      a.conversion.stage,
		Index:       "—",
		Folder:      a.conversion.folder,
	}
}

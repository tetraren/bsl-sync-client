package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"bsl-sync-client/projectindex"
)

const edtTimingFile = "edt-import-timing.json"

var conversionStages = map[string]string{
	"pack": "Сборка", "unpack": "Распаковка", "index": "Запись файлов и проверка индекса",
	"prepare": "Подготовка импорта", "wait_exchange": "Ожидание остановки обмена",
	"export-xml": "Запуск выгрузки XML", "xml_prepare": "Чтение и подготовка CF/CFE",
	"xml_write": "Декодирование и запись XML", "xml_finalize": "Обработка форм и описания выгрузки",
	"xml_check": "Проверка структуры XML-выгрузки", "xml_publish": "Публикация XML-выгрузки",
	"xml_cleanup": "Очистка временных файлов распаковщика",
	"edt_base":    "Подготовка копии базового проекта", "edt_start": "Подготовка рабочей области EDT",
	"edt": "Импорт в 1C:EDT", "edt_verify": "Проверка проекта EDT",
	"edt_publish": "Публикация проекта EDT", "edt_copy": "Копирование проекта на диск назначения",
	"edt_index": "Первичное индексирование проекта EDT", "cleanup": "Удаление временных файлов",
}

type stageDuration struct {
	Stage string `json:"stage"`
	MS    int64  `json:"elapsed_ms"`
}

type edtTiming struct {
	Source      string              `json:"source"`
	Target      string              `json:"target"`
	Started     time.Time           `json:"started"`
	BeforeEDTMS *int64              `json:"before_edt_ms,omitempty"`
	TotalMS     int64               `json:"total_ms"`
	Status      string              `json:"status"`
	FailedStage string              `json:"failed_stage,omitempty"`
	Stages      []stageDuration     `json:"stages"`
	Index       *projectindex.Stats `json:"index,omitempty"`
	active      string
	since       time.Time
	notify      func(string)
}

func newEDTTiming(op *conversion, notify func(string)) *edtTiming {
	start := op.started
	if start.IsZero() {
		start = time.Now()
	}
	return &edtTiming{Source: op.container, Target: op.folder, Started: start, active: "prepare", since: start, notify: notify}
}

func (t *edtTiming) next(stage string) {
	if stage == t.active {
		return
	}
	now := time.Now()
	t.Stages = append(t.Stages, stageDuration{t.active, now.Sub(t.since).Milliseconds()})
	t.active, t.since = stage, now
	if stage == "edt" {
		ms := now.Sub(t.Started).Milliseconds()
		t.BeforeEDTMS = &ms
	}
	if stage != "" && t.notify != nil {
		t.notify(stage)
	}
}

func (t *edtTiming) finish(dir string, err error) error {
	t.Status = "ok"
	if err != nil {
		t.Status = "error"
		if errors.Is(err, context.Canceled) {
			t.Status = "cancelled"
		}
		if t.FailedStage == "" {
			t.FailedStage = t.active
		}
	}
	t.next("")
	t.TotalMS = t.since.Sub(t.Started).Milliseconds()
	data, marshalErr := json.MarshalIndent(t, "", "  ")
	if marshalErr != nil {
		return marshalErr
	}
	return saveFile(filepath.Join(dir, edtTimingFile), append(data, '\n'))
}

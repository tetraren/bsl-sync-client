package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const errorLogName = "error.log"

type dailyErrorLog struct {
	dir  string
	mu   sync.Mutex
	next time.Time
}

func openErrorLog(dir string) (*dailyErrorLog, error) {
	file, err := os.OpenFile(filepath.Join(dir, errorLogName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	return &dailyErrorLog{dir: dir}, file.Close()
}

func midnight(now time.Time) time.Time {
	year, month, day := now.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, now.Location())
}

func (l *dailyErrorLog) rotate(now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rotateLocked(now)
}

func (l *dailyErrorLog) rotateLocked(now time.Time) error {
	if now.Before(l.next) {
		return nil
	}
	start := midnight(now)
	active := filepath.Join(l.dir, errorLogName)
	info, err := os.Stat(active)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case info.ModTime().Before(start):
		first := filepath.Join(l.dir, "error.1.log")
		second := filepath.Join(l.dir, "error.2.log")
		if err := os.Rename(first, second); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.Rename(active, first); err != nil {
			return err
		}
	}
	file, err := os.OpenFile(active, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	l.next = start.AddDate(0, 0, 1)
	return nil
}

func (l *dailyErrorLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rotationErr := l.rotateLocked(time.Now())
	// Continue recording errors if an archive is temporarily locked by a reader.
	file, err := os.OpenFile(filepath.Join(l.dir, errorLogName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return 0, errors.Join(rotationErr, err)
	}
	n, err := file.Write(p)
	return n, errors.Join(rotationErr, err, file.Close())
}

func (l *dailyErrorLog) run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			now := time.Now()
			delay := time.Until(midnight(now).AddDate(0, 0, 1))
			if err := l.rotate(now); err != nil {
				delay = min(delay, time.Minute)
			}
			timer.Reset(delay)
		}
	}
}

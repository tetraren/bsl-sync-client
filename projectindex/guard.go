package projectindex

import (
	"context"
	"database/sql"
	"errors"
	"os"
)

// Guard coordinates cooperating processes by locking a byte outside the SQLite page domain.
// The OS releases it when the last owning handle closes, including after a crash.
func Guard(ctx context.Context, db *sql.DB, exclusive bool) (func(), error) {
	var seq int
	var name, filename string
	if err := db.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &filename); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filename, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if err = guardFile(file, exclusive); err != nil {
		file.Close()
		return nil, errors.New("обмен или операция проекта уже выполняется")
	}
	release := func() { file.Close() }
	if !exclusive {
		var pending bool
		err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM unpack_project WHERE pending<>'')").Scan(&pending)
		if err != nil || pending {
			release()
			if err != nil {
				return nil, err
			}
			return nil, errors.New("обмен приостановлен до завершения прерванной распаковки")
		}
	}
	return release, nil
}

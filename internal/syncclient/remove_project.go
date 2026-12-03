package syncclient

import (
	"bsl-sync-client/projectindex"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	ErrRemovalConflict   = errors.New("BSL Hub не подтвердил удаление")
	ErrRemovalInProgress = errors.New("удаление репозитория на сервере выполняется")
	ErrRemovalTimeout    = errors.New("истекло время ожидания удаления репозитория на сервере")
)

var (
	removalPollInterval       = 1500 * time.Millisecond
	removalWaitTimeout        = 10 * time.Minute
	maxTransientRemovalErrors = 5
)

type RemovalProgress struct {
	InProgress bool
	StartedAt  time.Time
}

// IsRemovalInProgress reports whether the Hub accepted the deletion and is
// still removing workspace files or analyzer caches in the background.
func IsRemovalInProgress(err error) bool {
	if errors.Is(err, ErrRemovalInProgress) {
		return true
	}
	var server *apiError
	if !errors.As(err, &server) {
		return false
	}
	if server.code == http.StatusAccepted {
		return true
	}
	return server.code == http.StatusServiceUnavailable &&
		strings.EqualFold(strings.TrimSpace(server.detail), "project deletion is in progress")
}

func isTransientRemovalPollError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, ErrLoginRequired) {
		return false
	}
	var server *apiError
	if errors.As(err, &server) {
		switch server.code {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	var netErr net.Error
	var urlErr *url.Error
	return errors.As(err, &netErr) || errors.As(err, &urlErr)
}

func wrapRemovalError(err error) error {
	if err == nil {
		return nil
	}
	if hasCode(err, http.StatusConflict) {
		return fmt.Errorf("%w: %w", ErrRemovalConflict, err)
	}
	if hasCode(err, http.StatusMethodNotAllowed) {
		return fmt.Errorf("для удаления репозиториев обновите BSL Hub до версии 0.3.2 и разрешите DELETE в Nginx: %w", err)
	}
	return err
}

func forgetProjectGuarded(ctx context.Context, db *Database, config Config, project Project) error {
	release, err := projectindex.Guard(ctx, db.db, false)
	if err != nil {
		return err
	}
	defer release()
	return db.ForgetProject(ctx, config, project)
}

// PrepareRemoval records the remote version selected by the user. A retry
// uses that same version even if the name has been reused on the Hub.
func PrepareRemoval(ctx context.Context, config Config, auth *OAuth, db *Database, project Project) (Removal, error) {
	release, guardErr := projectindex.Guard(ctx, db.db, false)
	if guardErr != nil {
		return Removal{}, guardErr
	}
	if err := ValidateProject(project); err != nil {
		release()
		return Removal{}, err
	}
	removal := Removal{Hub: config.Hub}
	if project.Removal != nil {
		removal = *project.Removal
		release()
		if err := validateRemoval(config, removal); err != nil || removal.Version != "" {
			return removal, err
		}
	} else {
		err := db.db.QueryRowContext(ctx, "SELECT owner FROM binding WHERE id = ?", bindingID(config, project)).Scan(&removal.Owner)
		release()
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Removal{}, err
		}
	}
	hub := api{config.Hub, newHTTP(55 * time.Second), auth}
	remote, err := hub.removalStatus(ctx, project.Name)
	if hasCode(err, http.StatusNotFound) {
		// Send the absence check to the new API as well. An older Hub or an
		// unmanaged workspace must not be mistaken for a completed deletion.
		removal.Version = "absent"
		return removal, nil
	}
	if err != nil {
		return Removal{}, err
	}
	if removal.Owner != "" && removal.Owner != remote.Owner {
		return Removal{}, errors.New("репозиторий привязан к другой учётной записи BSL Hub")
	}
	if !fileDigest.MatchString(remote.Version) {
		return Removal{}, errors.New("для удаления репозиториев обновите BSL Hub до версии 0.3.2")
	}
	if remote.SyncState == "recovering" {
		return Removal{}, errors.New("BSL Hub восстанавливает публикацию. Повторите удаление после её завершения")
	}
	removal.Owner, removal.Version = remote.Owner, remote.Version
	return removal, nil
}

func validateRemoval(config Config, removal Removal) error {
	if config.Hub != removal.Hub {
		return errors.New("удаление начато на другом BSL Hub. Откройте исходный адрес и повторите")
	}
	if removal.Version != "" && removal.Version != "absent" && !fileDigest.MatchString(removal.Version) {
		return errors.New("некорректная версия репозитория для удаления")
	}
	if removal.Owner != "" && !ownerID.MatchString(removal.Owner) {
		return errors.New("некорректная учётная запись для удаления")
	}
	return nil
}

func RemoveProject(ctx context.Context, config Config, auth *OAuth, db *Database, project Project) error {
	return RemoveProjectWithProgress(ctx, config, auth, db, project, nil)
}

func RemoveProjectWithProgress(ctx context.Context, config Config, auth *OAuth, db *Database, project Project, onProgress func(RemovalProgress)) error {
	if err := db.CheckResume(ctx); err != nil {
		return err
	}
	if err := ValidateProject(project); err != nil {
		return err
	}
	if project.Removal == nil {
		return errors.New("удаление репозитория ещё не сохранено")
	}
	removal := *project.Removal
	if err := validateRemoval(config, removal); err != nil {
		return err
	}
	if removal.Version == "" {
		return ErrRemovalConflict
	}
	hub := api{config.Hub, newHTTP(55 * time.Second), auth}
	err := hub.removeProject(ctx, project.Name, removal)
	if err == nil {
		return forgetProjectGuarded(ctx, db, config, project)
	}
	if !IsRemovalInProgress(err) {
		return wrapRemovalError(err)
	}

	startedAt := time.Now()
	if onProgress != nil {
		onProgress(RemovalProgress{InProgress: true, StartedAt: startedAt})
	}
	deadline := startedAt.Add(removalWaitTimeout)
	ticker := time.NewTicker(removalPollInterval)
	defer ticker.Stop()
	transientErrors := 0

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		if onProgress != nil {
			onProgress(RemovalProgress{InProgress: true, StartedAt: startedAt})
		}
		if time.Now().After(deadline) {
			return ErrRemovalTimeout
		}

		remote, statusErr := hub.removalStatus(ctx, project.Name)
		switch {
		case statusErr == nil:
			transientErrors = 0
			if remote.SyncState == "deleting" && (removal.Version == "absent" || remote.Version == removal.Version) {
				continue
			}
		case hasCode(statusErr, http.StatusNotFound):
			transientErrors = 0
		case isTransientRemovalPollError(ctx, statusErr):
			transientErrors++
			if transientErrors <= maxTransientRemovalErrors {
				continue
			}
			return statusErr
		default:
			return statusErr
		}

		err = hub.removeProject(ctx, project.Name, removal)
		if err == nil {
			return forgetProjectGuarded(ctx, db, config, project)
		}
		if IsRemovalInProgress(err) {
			transientErrors = 0
			continue
		}
		if isTransientRemovalPollError(ctx, err) {
			transientErrors++
			if transientErrors <= maxTransientRemovalErrors {
				continue
			}
			return err
		}
		return wrapRemovalError(err)
	}
}

func (a api) removalStatus(ctx context.Context, name string) (status, error) {
	return a.getStatus(ctx, name, false, url.Values{"project": {name}, "intent": {"remove"}})
}

func (a api) removeProject(ctx context.Context, name string, removal Removal) error {
	query := url.Values{"project": {name}, "version": {removal.Version}}
	if removal.Owner != "" {
		query.Set("owner", removal.Owner)
	}
	return a.request(ctx, http.MethodDelete, "projects?"+query.Encode(), "", nil, nil)
}

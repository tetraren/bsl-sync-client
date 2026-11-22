package syncclient

import (
	"bsl-sync-client/projectindex"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

var ErrRemovalConflict = errors.New("BSL Hub не подтвердил удаление")

// PrepareRemoval records the remote version selected by the user. A retry
// uses that same version even if the name has been reused on the Hub.
func PrepareRemoval(ctx context.Context, config Config, auth *OAuth, db *Database, project Project) (Removal, error) {
	release, guardErr := projectindex.Guard(ctx, db.db, false)
	if guardErr != nil {
		return Removal{}, guardErr
	}
	defer release()
	if err := ValidateProject(project); err != nil {
		return Removal{}, err
	}
	removal := Removal{Hub: config.Hub}
	if project.Removal != nil {
		removal = *project.Removal
		if err := validateRemoval(config, removal); err != nil || removal.Version != "" {
			return removal, err
		}
	} else {
		err := db.db.QueryRowContext(ctx, "SELECT owner FROM binding WHERE id = ?", bindingID(config, project)).Scan(&removal.Owner)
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
	release, guardErr := projectindex.Guard(ctx, db.db, false)
	if guardErr != nil {
		return guardErr
	}
	defer release()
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
	if err := hub.removeProject(ctx, project.Name, removal); err != nil {
		if hasCode(err, http.StatusConflict) {
			return fmt.Errorf("%w: %w", ErrRemovalConflict, err)
		}
		if hasCode(err, http.StatusMethodNotAllowed) {
			return fmt.Errorf("для удаления репозиториев обновите BSL Hub до версии 0.3.2 и разрешите DELETE в Nginx: %w", err)
		}
		return err
	}
	return db.ForgetProject(ctx, config, project)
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

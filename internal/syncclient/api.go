package syncclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

type tokenSource interface {
	Access(context.Context) (string, error)
	Invalidate(string)
}

type api struct {
	base   string
	http   *http.Client
	tokens tokenSource
}

func newHTTP(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

type apiError struct {
	code   int
	detail string
}

func (e *apiError) Error() string {
	if e.detail == "" {
		return fmt.Sprintf("Hub: HTTP %d", e.code)
	}
	return fmt.Sprintf("Hub: HTTP %d (%s)", e.code, e.detail)
}

func hasCode(err error, code int) bool {
	var server *apiError
	return errors.As(err, &server) && server.code == code
}

// ErrorForLog keeps arbitrary upstream response bodies out of the error file.
func ErrorForLog(err error) error {
	var server *apiError
	if errors.As(err, &server) {
		return fmt.Errorf("BSL Hub: HTTP %d %s", server.code, http.StatusText(server.code))
	}
	return err
}

var htmlErrorHeading = regexp.MustCompile(`(?is)<(?:h1|title)\b[^>]*>\s*([^<]+)</(?:h1|title)>`)

func responseError(resp *http.Response, bearer string) *apiError {
	err := &apiError{code: resp.StatusCode}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	body := strings.TrimSpace(string(raw))
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json") || strings.HasPrefix(body, "{"):
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			for _, key := range []string{"detail", "message", "error_description", "error", "title"} {
				err.detail = errorMessage(fields[key])
				if err.detail != "" {
					break
				}
			}
		}
	case mediaType == "text/html" || strings.HasPrefix(body, "<"):
		if m := htmlErrorHeading.FindStringSubmatch(body); len(m) == 2 {
			err.detail = html.UnescapeString(m[1])
		}
	case mediaType == "" || mediaType == "text/plain":
		err.detail = body
	}
	if bearer != "" {
		err.detail = strings.ReplaceAll(err.detail, bearer, "[скрыто]")
	}
	err.detail = strings.Join(strings.FieldsFunc(err.detail, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	if runes := []rune(err.detail); len(runes) > 400 {
		err.detail = string(runes[:400]) + "…"
	}
	return err
}

func errorMessage(raw json.RawMessage) string {
	var message string
	if json.Unmarshal(raw, &message) == nil {
		return strings.TrimSpace(message)
	}
	var nested struct {
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(raw, &nested) == nil {
		if detail := strings.TrimSpace(nested.Detail); detail != "" {
			return detail
		}
		return strings.TrimSpace(nested.Message)
	}
	return ""
}

func (a api) request(ctx context.Context, method, endpoint, kind string, body []byte, result any) error {
	for attempt := 0; attempt < 2; attempt++ {
		token, err := a.tokens.Access(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, a.base+"/v1/"+endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if kind == "zstd" {
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("Content-Encoding", "zstd")
		} else if kind != "" {
			req.Header.Set("Content-Type", kind)
		}
		resp, err := a.http.Do(req)
		if err != nil {
			return fmt.Errorf("Hub недоступен: %w", err)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			resp.Body.Close()
			a.tokens.Invalidate(token)
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			upstream := responseError(resp, token)
			if resp.StatusCode == 401 {
				a.tokens.Invalidate(token)
				return fmt.Errorf("%w: %w", ErrLoginRequired, upstream)
			}
			return upstream
		}
		if method == http.MethodDelete && resp.StatusCode != http.StatusNoContent {
			if resp.StatusCode == http.StatusAccepted {
				return ErrRemovalInProgress
			}
			return &apiError{code: resp.StatusCode, detail: "Hub не подтвердил удаление"}
		}
		if result != nil {
			err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result)
			if err != nil {
				return errors.New("не удалось прочитать ответ Hub")
			}
		}
		return nil
	}
	return ErrLoginRequired
}

func (a api) post(ctx context.Context, endpoint string, data, result any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return a.request(ctx, http.MethodPost, endpoint, "application/json", raw, result)
}

func (a api) projectStatus(ctx context.Context, name string, create bool) (status, error) {
	return a.getStatus(ctx, name, create, url.Values{"project": {name}})
}

func (a api) getStatus(ctx context.Context, name string, create bool, query url.Values) (status, error) {
	var value status
	err := a.request(ctx, http.MethodGet, "status?"+query.Encode(), "", nil, &value)
	if create && hasCode(err, http.StatusNotFound) {
		err = a.post(ctx, "projects", map[string]string{"project": name}, &value)
	}
	if err == nil && (value.Project != name || !ownerID.MatchString(value.Owner) || value.Revision < 0) {
		err = errors.New("Hub вернул некорректное состояние проекта")
	}
	return value, err
}

func (a api) plan(ctx context.Context, name string, rev int64, changes []batchChange) (plan, error) {
	var value plan
	wire := make([]fileChange, len(changes))
	for i, change := range changes {
		wire[i] = change.fileChange
	}
	err := a.post(ctx, "plan", struct {
		Project string       `json:"project"`
		Base    int64        `json:"baseRevision"`
		Changes []fileChange `json:"changes"`
	}{name, rev, wire}, &value)
	if err == nil && !fileDigest.MatchString(value.ID) {
		err = errors.New("Hub вернул некорректный план")
	}
	return value, err
}

func (a api) upload(ctx context.Context, name, planID, path string, data []byte) error {
	query := url.Values{"project": {name}, "planId": {planID}, "path": {path}}
	return a.request(ctx, http.MethodPut, "files?"+query.Encode(), "zstd", data, nil)
}

func (a api) uploadBatch(ctx context.Context, name, planID string, data []byte) error {
	query := url.Values{"project": {name}, "planId": {planID}}
	return a.request(ctx, http.MethodPut, "batch?"+query.Encode(), "zstd", data, nil)
}

func (a api) commit(ctx context.Context, name, planID string, more bool) (status, error) {
	var value status
	endpoint := "commit"
	if more {
		// A v1 Hub that predates this scheduling hint ignores the query parameter.
		endpoint += "?more=1"
	}
	err := a.post(ctx, endpoint, map[string]string{"project": name, "planId": planID}, &value)
	return value, err
}

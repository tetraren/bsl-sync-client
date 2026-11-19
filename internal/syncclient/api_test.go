package syncclient

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestHubErrorExtractsMessage(t *testing.T) {
	for _, tc := range []struct{ kind, body, want string }{
		{"text/plain; charset=utf-8", "Файл не принят\nУказан неверный хеш", "Файл не принят Указан неверный хеш"},
		{"application/problem+json", `{"title":"Publish failed","detail":"Ревизия устарела"}`, "Ревизия устарела"},
		{"application/json", `{"error":{"message":"Нужно войти заново"}}`, "Нужно войти заново"},
		{"text/html", "<html><title>Сервер &amp; сеть</title></html>", "Сервер & сеть"},
		{"application/json", `{"status":503}`, ""},
		{"text/plain", "Token test-bearer expired", "Token [скрыто] expired"},
	} {
		resp := &http.Response{StatusCode: 503, Header: http.Header{"Content-Type": {tc.kind}},
			Body: io.NopCloser(strings.NewReader(tc.body))}
		err := responseError(resp, "test-bearer")
		if err.detail != tc.want {
			t.Errorf("message from %s = %q, want %q", tc.kind, err.detail, tc.want)
		}
		if persisted := ErrorForLog(err).Error(); persisted != "BSL Hub: HTTP 503 Service Unavailable" {
			t.Errorf("unexpected persistent diagnostic %q", persisted)
		}
	}
}

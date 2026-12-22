package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jeffreyp/goread2/internal/database"
	"github.com/jeffreyp/goread2/internal/services"
)

func TestStarredAndSearchHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const starred, search = "/api/articles/starred", "/api/articles/search"

	for _, tt := range []struct {
		name, method, url, body string
		signedOut, fail         bool
		wantCode                int
		wantQuery               string
	}{
		{name: "starred", method: "GET", url: starred + "?limit=7&cursor=5_1", wantCode: http.StatusOK},
		{name: "starred signed out", method: "GET", url: starred, signedOut: true, wantCode: http.StatusUnauthorized},
		{name: "starred failure", method: "GET", url: starred, fail: true, wantCode: http.StatusInternalServerError},
		{name: "search", method: "POST", url: search + "?limit=7&cursor=5_1", body: `{"query":"  two words "}`, wantCode: http.StatusOK, wantQuery: "two words"},
		{name: "longest search", method: "POST", url: search + "?limit=7&cursor=5_1", body: `{"query":"` + strings.Repeat("é", 200) + `"}`, wantCode: http.StatusOK, wantQuery: strings.Repeat("é", 200)},
		{name: "overlong search", method: "POST", url: search, body: `{"query":"` + strings.Repeat("é", 201) + `"}`, wantCode: http.StatusBadRequest},
		{name: "blank search", method: "POST", url: search, body: `{"query":"  "}`, wantCode: http.StatusBadRequest},
		{name: "malformed search", method: "POST", url: search, body: `{`, wantCode: http.StatusBadRequest},
		{name: "search signed out", method: "POST", url: search, body: `{"query":"a"}`, signedOut: true, wantCode: http.StatusUnauthorized},
		{name: "search failure", method: "POST", url: search, body: `{"query":"a"}`, fail: true, wantCode: http.StatusInternalServerError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := newMockDBFeedHandler()
			db.shouldFailGetUserFeedArticles = tt.fail
			db.mockFeedArticles = []database.Article{{ID: 42, Title: "Found"}}
			db.mockNextCursor = "9_9"
			handler := NewFeedHandler(services.NewFeedService(db, nil), nil, nil, db)

			w := httptest.NewRecorder()
			_, r := gin.CreateTestContext(w)
			r.Use(func(c *gin.Context) {
				if !tt.signedOut {
					c.Set("user", &database.User{ID: 1})
				}
			})
			r.GET(starred, handler.GetStarredArticles)
			r.POST(search, handler.SearchArticles)
			r.ServeHTTP(w, httptest.NewRequest(tt.method, tt.url, strings.NewReader(tt.body)))

			if w.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d: %s", w.Code, tt.wantCode, w.Body)
			}
			if tt.wantCode != http.StatusOK {
				return
			}
			if db.capturedQuery != tt.wantQuery || db.capturedPaginationLimit != 7 || db.capturedCursor != "5_1" {
				t.Errorf("passed query %q, limit %d, cursor %q", db.capturedQuery, db.capturedPaginationLimit, db.capturedCursor)
			}
			if body := w.Body.String(); !strings.Contains(body, `"id":42`) || !strings.Contains(body, `"next_cursor":"9_9"`) {
				t.Errorf("unexpected body: %s", body)
			}
		})
	}
}

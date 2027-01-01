package routers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"patreonoj/internal/config"
	"patreonoj/internal/models"
	authsvc "patreonoj/internal/services/auth"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestUserRoutesAndSessionLogout(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	defer sqlDB.Close()
	oldDB, oldConfig := models.DB, config.GlobalConfig
	models.DB = db
	config.GlobalConfig = &config.Config{Judge: config.JudgeConfig{QueueSize: 100}, Server: config.ServerConfig{SecureCookies: true, AuthMaxConcurrent: 2, AuthRequestsPerMinute: 100}}
	defer func() { models.DB, config.GlobalConfig = oldDB, oldConfig }()
	if err := models.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	hash, err := authsvc.HashPassword("test-password")
	if err != nil {
		t.Fatal(err)
	}
	owner := models.User{UUID: "owner-uuid", Username: "owner", Password: hash, Email: "private@example.test"}
	other := models.User{UUID: "other-uuid", Username: "other", Password: hash}
	admin := models.User{UUID: "admin-uuid", Username: "admin", Password: hash, Permissions: "admin"}
	for _, user := range []*models.User{&owner, &other, &admin} {
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
	}
	expiry := time.Now().Add(time.Hour)
	if err := db.Create(&models.Session{SessionId: "admin-session", UserId: admin.Id, ExpiresAt: &expiry}).Error; err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	stop := RoutersInit(r, nil)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	request := func(method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	w := request("POST", "/user/login", `{"username":"owner","password":"test-password"}`, nil)
	if w.Code != 200 {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatal("missing secure session cookie")
	}
	cookie := cookies[0]
	w = request("GET", "/user/owner-uuid/avatar", "", nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("Location") != "" || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("unexpected public avatar response: %d %v", w.Code, w.Header())
	}
	for _, tc := range []struct {
		method, path, body string
		cookie             *http.Cookie
		want               int
	}{
		{"GET", "/healthz", "", nil, 200},
		{"GET", "/learning/tags/admin", "", nil, 401},
		{"GET", "/learning/tags/admin", "", cookie, 403},
		{"GET", "/learning/tags/admin", "", &http.Cookie{Name: "session_id", Value: "admin-session"}, 200},
		{"GET", "/question/?status=invalid", "", nil, 400},
		{"POST", "/question/import/preview", "", nil, 401},
		{"POST", "/question/import", "", cookie, 403},
		{"POST", "/question/import/preview", "", cookie, 403},
		{"POST", "/question/import", "", &http.Cookie{Name: "session_id", Value: "admin-session"}, 400},
		{"GET", "/learning/concepts", "", nil, 200},
		{"GET", "/learning/admin/catalog", "", nil, 401},
		{"GET", "/learning/admin/catalog", "", cookie, 403},
		{"GET", "/learning/admin/catalog", "", &http.Cookie{Name: "session_id", Value: "admin-session"}, 200},
		{"POST", "/learning/admin/catalog/batch", "{}", nil, 401},
		{"POST", "/learning/admin/catalog/batch", "{}", cookie, 403},
		{"POST", "/learning/admin/catalog/batch", "{}", &http.Cookie{Name: "session_id", Value: "admin-session"}, 400},
		{"POST", "/learning/concepts", `{"name":"数组"}`, nil, 401},
		{"POST", "/learning/concepts", `{"name":"数组"}`, cookie, 403},
		{"POST", "/learning/concepts", `{"name":"数组","definition":"索引序列","aliases":["array"]}`, &http.Cookie{Name: "session_id", Value: "admin-session"}, 200},
		{"PUT", "/learning/concepts/1", `{"name":"数组","tag_only":true}`, &http.Cookie{Name: "session_id", Value: "admin-session"}, 400},
		{"POST", "/learning/admin/catalog/batch", `{"action":"tag_only","items":[{"id":1,"name":"数组"}]}`, &http.Cookie{Name: "session_id", Value: "admin-session"}, 400},
		{"GET", "/learning/concepts/1", "", nil, 200},
		{"GET", "/learning/concepts/0", "", nil, 400},
		{"GET", "/learning/concepts/9999", "", nil, 404},
		{"POST", "/learning/concept-edges", `{}`, cookie, 403},
		{"PUT", "/learning/concepts/1/questions", `{}`, cookie, 403},
		{"GET", "/user/owner-uuid", "", cookie, 200},
		{"GET", "/user/unknown/avatar", "", nil, 404},
		{"PUT", "/user/owner-uuid", `{"gravatar_enabled":true}`, nil, 401},
		{"PUT", "/user/owner-uuid", `{"gravatar_enabled":true}`, &http.Cookie{Name: "session_id", Value: "admin-session"}, 403},
		{"PUT", "/user/owner-uuid", `{"gravatar_enabled":true}`, cookie, 200},
		{"PUT", "/user/owner-uuid", `{"gravatar_enabled":false}`, cookie, 200},
		{"GET", "/user/other-uuid", "", cookie, 403},
		{"PUT", "/user/owner-uuid", `{"nickname":"updated"}`, cookie, 200},
		{"PUT", "/user/other-uuid", `{"nickname":"hijacked"}`, cookie, 403},
		{"PUT", "/user/owner-uuid", `{"permissions":"admin"}`, cookie, 403},
		{"GET", "/user/owner-uuid", "", &http.Cookie{Name: "session_id", Value: "admin-session"}, 200},
	} {
		w := request(tc.method, tc.path, tc.body, tc.cookie)
		if w.Code != tc.want {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}

	for _, state := range []models.UserSkillState{{UserID: "owner-uuid", ConceptID: 1, Mastery: 0.2}, {UserID: "other-uuid", ConceptID: 1, Mastery: 0.9}} {
		if err := db.Create(&state).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		cookie *http.Cookie
		want   string
	}{{nil, `"state":null`}, {cookie, `"user_id":"owner-uuid"`}} {
		response := request("GET", "/learning/concepts/1?user_id=other-uuid", "", tc.cookie)
		if response.Code != 200 || !strings.Contains(response.Body.String(), tc.want) || strings.Contains(response.Body.String(), `"user_id":"other-uuid"`) {
			t.Fatalf("concept state isolation: %s", response.Body)
		}
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("personal concept state is cacheable")
		}
	}
	deleteNode := `{"action":"delete","items":[{"id":1,"name":"数组"}]}`
	if w := request("POST", "/learning/admin/catalog/batch", deleteNode, cookie); w.Code != 403 {
		t.Fatalf("non-admin deletion: %d", w.Code)
	}
	if w := request("POST", "/learning/admin/catalog/batch", deleteNode, &http.Cookie{Name: "session_id", Value: "admin-session"}); w.Code != 200 || !strings.Contains(w.Body.String(), `"count":1`) {
		t.Fatalf("admin deletion: %d %s", w.Code, w.Body)
	}
	if w := request("GET", "/learning/concepts/1", "", nil); w.Code != 404 {
		t.Fatalf("deleted concept still accessible: %d", w.Code)
	}
	w = request("GET", "/user/1/public", "", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "email") || strings.Contains(w.Body.String(), "gravatar_enabled") {
		t.Fatalf("public profile leaks email: %s", w.Body)
	}
	w = request("POST", "/user/logout", "", cookie)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 || w.Result().Cookies()[0].MaxAge != -1 {
		t.Fatalf("logout did not expire cookie: %s", w.Body)
	}
	w = request("GET", "/user/me", "", cookie)
	if w.Code != 401 {
		t.Fatalf("revoked cookie still works: %d", w.Code)
	}
}

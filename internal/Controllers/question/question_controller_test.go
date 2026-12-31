package question

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"patreonoj/internal/testcatalog"
	"strings"
	"testing"

	"patreonoj/internal/models"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestIndexExactTagFilterAndInputLimit(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.AutoMigrate(&models.QuestionReference{}, &models.QuestionAnalysisJob{}, &models.QuestionAnnotation{}, &models.KnowledgeOutbox{}, &models.KnowledgeProjectionLock{}, &models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.KnowledgeConceptEdge{}, &models.QuestionConcept{}, &models.UserSkillState{}, &models.LearningEvidence{}, &models.KnowledgeMigration{}, &models.Question{}); err != nil {
		t.Fatal(err)
	}
	testcatalog.Install(t, db)
	rows := []models.Question{
		{QuestionId: "A", Title: "sum", Tags: "数组,前缀和,蓝桥杯,2023", Difficulty: "简单", Status: "published"},
		{QuestionId: "B", Title: "sum", Tags: "二维数组,蓝桥杯", Difficulty: "简单", Status: "published"},
		{QuestionId: "C", Title: "sum", Tags: "数组", Difficulty: "简单", Status: "draft"},
		{QuestionId: "D", Title: "sum", Tags: "数组,蓝桥杯,2024", Difficulty: "简单", Status: "published"},
	}
	if err = db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.GET("/question/", NewQuestionController(db, nil).Index)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/question/?"+url.Values{"tag": {"数组"}, "q": {"sum"}, "difficult": {"简单"}}.Encode(), nil))
	var result struct {
		Total int               `json:"totalCnt"`
		Items []models.Question `json:"result"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || result.Total != 2 || len(result.Items) != 2 {
		t.Fatalf("unexpected public filtered response: %d %s", w.Code, w.Body)
	}

	// 验证控制器支持重复 tag 参数进行多标签交集筛选
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/question/?"+url.Values{"tag": {"数组", "蓝桥杯", "2023"}}.Encode(), nil))
	if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || result.Total != 1 || len(result.Items) != 1 || result.Items[0].QuestionId != "A" {
		t.Fatalf("unexpected multi-tag response: %d %s", w.Code, w.Body)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/question/?tag="+url.QueryEscape(strings.Repeat("数", 129)), nil))
	if w.Code != 400 {
		t.Fatalf("oversized tag: %d", w.Code)
	}

	// 超过最大标签组合数量限制时返回 400
	tooMany := url.Values{}
	for i := 0; i < 21; i++ {
		tooMany.Add("tag", fmt.Sprintf("t%d", i))
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/question/?"+tooMany.Encode(), nil))
	if w.Code != 400 {
		t.Fatalf("too many tags: %d", w.Code)
	}
}

func TestShowMissingQuestionDoesNotPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.AutoMigrate(&models.QuestionReference{}, &models.QuestionAnalysisJob{}, &models.QuestionAnnotation{}, &models.KnowledgeOutbox{}, &models.KnowledgeProjectionLock{}, &models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.KnowledgeConceptEdge{}, &models.QuestionConcept{}, &models.UserSkillState{}, &models.LearningEvidence{}, &models.KnowledgeMigration{}, &models.Question{}); err != nil {
		t.Fatal(err)
	}
	testcatalog.Install(t, db)
	r := gin.New()
	ctrl := NewQuestionController(db, nil)
	r.GET("/question/:id", ctrl.Show)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/question/12345", nil))
	if w.Code != 404 {
		t.Fatalf("got %d body=%s", w.Code, w.Body.String())
	}
}

func TestUpdateExplicitEmptyTagsAndContent(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.AutoMigrate(&models.QuestionReference{}, &models.QuestionAnalysisJob{}, &models.QuestionAnnotation{}, &models.KnowledgeOutbox{}, &models.KnowledgeProjectionLock{}, &models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.KnowledgeConceptEdge{}, &models.QuestionConcept{}, &models.UserSkillState{}, &models.LearningEvidence{}, &models.KnowledgeMigration{}, &models.Question{}, &models.QuestionRelationEdge{}); err != nil {
		t.Fatal(err)
	}
	testcatalog.Install(t, db)
	q := models.Question{QuestionId: "q1", Title: "Title", Content: "original", Tags: "array", Status: "published"}
	if err = db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	ctrl := NewQuestionController(db, nil)
	r.POST("/question/:id", ctrl.Update)
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/question/%d", q.Id), strings.NewReader(`{"tags":"","content":""}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("got %d body=%s", w.Code, w.Body.String())
	}
	if err = db.First(&q, q.Id).Error; err != nil {
		t.Fatal(err)
	}
	if q.Tags != "" || q.Content != "" || q.Title != "Title" {
		t.Fatalf("unexpected question: %+v", q)
	}
}

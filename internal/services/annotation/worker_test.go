package annotation

import (
	"context"
	"encoding/json"
	"fmt"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"net/http"
	"net/http/httptest"
	"patreonoj/internal/models"
	"testing"
	"time"
)

func setup(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Question{}, &models.QuestionReference{}, &models.QuestionAnalysisJob{}, &models.QuestionAnnotation{}, &models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.QuestionConcept{}, &models.KnowledgeOutbox{}, &models.Submission{}); err != nil {
		t.Fatal(err)
	}
	s, _ := db.DB()
	t.Cleanup(func() { s.Close() })
	return db
}
func TestMissingModelPreservesQuestionAndQueuesRetry(t *testing.T) {
	db := setup(t)
	q := models.Question{QuestionId: "a", Title: "题目", Content: "真实题面", Tags: "unknown algorithm", ManualConcepts: true, Status: "published"}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := models.QueueQuestionAnalysis(db, q.Id); err != nil {
		t.Fatal(err)
	}
	w := Worker{DB: db, Client: &http.Client{}}
	if err := w.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var job models.QuestionAnalysisJob
	db.First(&job)
	if job.State != "model_unavailable" || job.Attempts != 0 {
		t.Fatalf("%+v", job)
	}
	var n int64
	db.Model(&models.KnowledgeConcept{}).Count(&n)
	if n != 0 {
		t.Fatal("arbitrary tags created concepts")
	}
	db.Model(&models.Question{}).Count(&n)
	if n != 1 {
		t.Fatal("question lost")
	}
}
func TestResultsProtectManualAndRejectStaleInputs(t *testing.T) {
	t.Setenv("OJ_TAGGER_MODEL_VERSION", "test")
	t.Setenv("OJ_TAGGER_CATALOG_VERSION", "test")
	t.Setenv("OJ_TAGGER_PREPROCESSING_VERSION", "test")
	db := setup(t)
	c := models.KnowledgeConcept{Key: "bfs", Name: "BFS", CatalogVersion: "test", ReviewStatus: "approved", ActiveForPrediction: true}
	db.Create(&c)
	q := models.Question{QuestionId: "a", Title: "题目", Content: "题面", Status: "published"}
	db.Create(&q)
	db.Create(&models.QuestionConcept{QuestionID: q.Id, ConceptID: c.ID, Source: "manual", ReviewStatus: "approved", Role: "practice", Weight: 1, Confidence: 1})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		json.NewDecoder(r.Body).Decode(&payload)
		if _, ok := payload["cases"]; ok {
			t.Error("cases leaked")
		}
		json.NewEncoder(w).Encode(Result{ModelVersion: "test", CatalogVersion: "test", PreprocessingVersion: "test", Predictions: []Prediction{{ConceptID: c.ID, RawScore: .99, Decision: "auto_include"}}})
	}))
	defer server.Close()
	if _, err := models.QueueQuestionAnalysis(db, q.Id); err != nil {
		t.Fatal(err)
	}
	worker := Worker{DB: db, URL: server.URL, Client: server.Client()}
	if err := worker.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var link models.QuestionConcept
	db.First(&link)
	if link.Source != "manual" {
		t.Fatal("manual overridden")
	}
	var first models.QuestionAnalysisJob
	db.First(&first)
	if first.State != "completed" {
		t.Fatalf("%+v", first)
	}
	if _, err := models.QueueQuestionAnalysis(db, q.Id); err != nil {
		t.Fatal(err)
	}
	var n int64
	db.Model(&models.QuestionAnalysisJob{}).Count(&n)
	if n != 1 {
		t.Fatal("duplicate task")
	}
	db.Model(&q).Update("content", "修订题面")
	if _, err := models.QueueQuestionAnalysis(db, q.Id); err != nil {
		t.Fatal(err)
	}
	db.First(&first, first.ID)
	if first.State != "stale" {
		t.Fatal("old result not retired")
	}
	var jobs []models.QuestionAnalysisJob
	db.Find(&jobs)
	if len(jobs) != 2 {
		t.Fatal("missing revision task")
	}
	// Active judging pauses analysis without consuming a retry.
	db.Create(&models.Submission{ID: "busy", Status: "processing"})
	before := jobs[1].Attempts
	if err := worker.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	db.First(&jobs[1], jobs[1].ID)
	if jobs[1].Attempts != before {
		t.Fatal("competed with judging")
	}
	_ = time.Second
}

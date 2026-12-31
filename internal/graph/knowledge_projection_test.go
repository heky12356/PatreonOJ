package graph

import (
	"context"
	"errors"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"patreonoj/internal/models"
	"patreonoj/internal/testcatalog"
	"testing"
)

func TestProjectionFailureRetainsOutboxAndRetryUsesSQL(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.QuestionReference{}, &models.QuestionAnalysisJob{}, &models.QuestionAnnotation{}, &models.KnowledgeOutbox{}, &models.KnowledgeProjectionLock{}, &models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.KnowledgeConceptEdge{}, &models.QuestionConcept{}, &models.Question{}); err != nil {
		t.Fatal(err)
	}
	testcatalog.Install(t, db)
	sql, _ := db.DB()
	sql.SetMaxOpenConns(1)
	t.Cleanup(func() { sql.Close() })
	q := models.Question{QuestionId: "public", Title: "public", Tags: "数组", Status: "published"}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	draft := models.Question{QuestionId: "private", Tags: "数组", Status: "draft"}
	db.Create(&draft)
	fail := errors.New("neo4j unavailable")
	if err := DrainKnowledgeProjection(context.Background(), db, func(context.Context, KnowledgeSnapshot) error { return fail }); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	var pending int64
	db.Model(&models.KnowledgeOutbox{}).Count(&pending)
	if pending != 2 {
		t.Fatal("failed publication lost outbox")
	}
	calls := 0
	publish := func(_ context.Context, s KnowledgeSnapshot) error {
		calls++
		if len(s.Concepts) != 1 || len(s.Questions) != 1 || len(s.Alignments) != 1 || s.Questions[0].QuestionId != "public" {
			t.Fatalf("incorrect SQL projection: %+v", s)
		}
		return nil
	}
	if err := DrainKnowledgeProjection(context.Background(), db, publish); err != nil {
		t.Fatal(err)
	}
	if err := DrainKnowledgeProjection(context.Background(), db, publish); err != nil {
		t.Fatal(err)
	}
	db.Model(&models.KnowledgeOutbox{}).Count(&pending)
	if pending != 0 || calls != 1 {
		t.Fatal("successful projection not acknowledged")
	}
	// A rollback must not enqueue work that describes an uncommitted question.
	db.Transaction(func(tx *gorm.DB) error {
		v := models.Question{QuestionId: "rolled-back", Tags: "树"}
		if err := tx.Create(&v).Error; err != nil {
			t.Fatal(err)
		}
		return fail
	})
	db.Model(&models.KnowledgeOutbox{}).Count(&pending)
	if pending != 0 {
		t.Fatal("outbox escaped SQL rollback")
	}
}

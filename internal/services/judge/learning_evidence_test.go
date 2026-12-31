package judge

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"patreonoj/internal/testcatalog"
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"patreonoj/internal/config"
	"patreonoj/internal/models"
	"patreonoj/internal/oss"
)

func TestJudgeWAThenACRepeatedACAndRetry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.QuestionReference{}, &models.QuestionAnalysisJob{}, &models.QuestionAnnotation{}, &models.KnowledgeOutbox{}, &models.KnowledgeProjectionLock{}, &models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.QuestionConcept{}, &models.UserSkillState{}, &models.LearningEvidence{}, &models.Question{}, &models.TestCase{}, &models.Submission{}, &models.UserSolvedQuestion{}); err != nil {
		t.Fatal(err)
	}
	testcatalog.Install(t, db)
	sql, _ := db.DB()
	sql.SetMaxOpenConns(1)
	t.Cleanup(func() { sql.Close() })
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := "2\n"
		if strings.HasSuffix(r.URL.Path, "output") {
			data = "3\n"
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("ETag", "\"test\"")
		w.Header().Set("Last-Modified", "Sat, 12 Dec 2026 00:00:00 GMT")
		if r.Method != "HEAD" {
			fmt.Fprint(w, data)
		}
	}))
	defer objects.Close()
	sandbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Cmd []CmdRequest `json:"cmd"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		output := "3\n"
		if len(req.Cmd) > 0 && req.Cmd[0].CopyIn["main.py"].Content != nil && *req.Cmd[0].CopyIn["main.py"].Content == "wrong" {
			output = "0\n"
		}
		json.NewEncoder(w).Encode([]CmdResponse{{Status: "Accepted", Time: 3_000_000, Files: map[string]string{"stdout": output}}})
	}))
	defer sandbox.Close()
	store, err := oss.NewOSSClient(objects.URL, "", "access", "secret")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.JudgeConfig{Mode: "remote", Timeout: 5}
	cfg.GoJudge.Enabled = true
	cfg.GoJudge.APIURL = sandbox.URL
	svc := NewJudgeService(cfg, db, store, "cases", nil)
	q := models.Question{QuestionId: "A", Title: "A", Tags: "数组", Difficulty: "简单", Status: "published"}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.TestCase{QuestionID: q.Id, InputKey: "input", OutputKey: "output"}).Error; err != nil {
		t.Fatal(err)
	}
	for i, code := range []string{"wrong", "correct", "correct"} {
		sub := models.NewSubmission("u", q.Id, code, "python")
		if err := db.Create(sub).Error; err != nil {
			t.Fatal(err)
		}
		if err := svc.JudgeCode(sub); err != nil {
			t.Fatal(err)
		}
		if err := svc.JudgeCode(sub); err != nil {
			t.Fatal(err)
		} // same completed job retried
		want := "AC"
		if i == 0 {
			want = "WA"
		}
		if sub.Verdict != want {
			t.Fatalf("got %s want %s", sub.Verdict, want)
		}
	}
	var state models.UserSkillState
	if err := db.First(&state).Error; err != nil {
		t.Fatal(err)
	}
	if math.Abs(state.Mastery-0.1) > 1e-9 || state.Attempts != 3 || state.WrongAttempts != 1 || state.SolvedCount != 1 || state.RuntimeMs != 9 {
		t.Fatalf("incorrect evidence: %+v", state)
	}
	var solves, events int64
	db.Model(&models.UserSolvedQuestion{}).Count(&solves)
	db.Model(&models.LearningEvidence{}).Count(&events)
	if solves != 1 || events != 3 {
		t.Fatalf("solves=%d events=%d", solves, events)
	}

	// A failed assessment write must roll back verdict, solve and evidence together.
	if err := db.Callback().Create().Before("gorm:create").Register("test:fail_state", func(tx *gorm.DB) {
		if tx.Statement.Table == "user_skill_state" {
			tx.AddError(fmt.Errorf("injected state failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	sub := models.NewSubmission("other", q.Id, "correct", "python")
	db.Create(sub)
	if err := svc.JudgeCode(sub); err == nil {
		t.Fatal("expected failed transaction")
	}
	var saved models.Submission
	db.First(&saved, "id = ?", sub.ID)
	if saved.Status == "completed" {
		t.Fatal("completed submission escaped rollback")
	}
	db.Model(&models.UserSolvedQuestion{}).Where("user_uuid = ?", "other").Count(&solves)
	db.Model(&models.LearningEvidence{}).Where("user_id = ?", "other").Count(&events)
	if solves != 0 || events != 0 {
		t.Fatal("solve/evidence escaped rollback")
	}
}

// TestVerifySolutionContextDoesNotPolluteUserRecords 确保题包导入时的参考标程自检不会向提交表、解题通过表或能力画像表写入任何用户记录
func TestVerifySolutionContextDoesNotPolluteUserRecords(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.QuestionReference{}, &models.QuestionAnalysisJob{}, &models.QuestionAnnotation{}, &models.KnowledgeOutbox{}, &models.KnowledgeProjectionLock{}, &models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.QuestionConcept{}, &models.UserSkillState{}, &models.LearningEvidence{}, &models.Question{}, &models.TestCase{}, &models.Submission{}, &models.UserSolvedQuestion{}); err != nil {
		t.Fatal(err)
	}
	testcatalog.Install(t, db)
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })

	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := "1 2\n"
		if strings.HasSuffix(r.URL.Path, "output") {
			data = "3\n"
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("ETag", "\"test\"")
		w.Header().Set("Last-Modified", "Sat, 12 Dec 2026 00:00:00 GMT")
		if r.Method != "HEAD" {
			fmt.Fprint(w, data)
		}
	}))
	defer objects.Close()

	sandbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]CmdResponse{{Status: "Accepted", ExitStatus: 0, Time: 2_000_000, Files: map[string]string{"stdout": "3\n"}}})
	}))
	defer sandbox.Close()

	store, err := oss.NewOSSClient(objects.URL, "", "access", "secret")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewJudgeService(&config.JudgeConfig{
		Mode:    "remote",
		Timeout: 5,
		GoJudge: config.GoJudgeConfig{Enabled: true, APIURL: sandbox.URL + "/run", MaxTime: 2000, MaxMemory: 256},
	}, db, store, "bucket", nil)

	q := models.Question{QuestionId: "LQ9999", Title: "无状态自检测试", Tags: "数组", Difficulty: "简单", Status: "draft"}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.TestCase{QuestionID: q.Id, InputKey: "input", OutputKey: "output"}).Error; err != nil {
		t.Fatal(err)
	}

	results, verdict, err := svc.VerifySolutionContext(context.Background(), q.Id, "print(3)", "python")
	if err != nil {
		t.Fatalf("VerifySolutionContext 失败: %v", err)
	}
	if verdict != "AC" || len(results) != 1 || !results[0].IsCorrect {
		t.Fatalf("预期自检 AC，实际 verdict=%s results=%+v", verdict, results)
	}

	for _, model := range []any{&models.Submission{}, &models.UserSolvedQuestion{}, &models.LearningEvidence{}, &models.UserSkillState{}} {
		var n int64
		if err := db.Model(model).Count(&n).Error; err != nil || n != 0 {
			t.Fatalf("无状态标程自检不应写入 %T，实际行数=%d err=%v", model, n, err)
		}
	}
}

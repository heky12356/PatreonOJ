package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"os"
	"strings"
	"time"
)

type QuestionReference struct {
	QuestionID   int       `gorm:"primaryKey;autoIncrement:false" json:"question_id"`
	Editorial    string    `gorm:"type:mediumtext" json:"editorial"`
	SolutionCode string    `gorm:"type:mediumtext" json:"solution_code,omitempty"`
	SolutionLang string    `gorm:"size:32" json:"solution_lang,omitempty"`
	Revision     uint      `json:"revision"`
	UpdatedAt    time.Time `json:"updated_at"`
}
type QuestionAnalysisJob struct {
	InputRevision        uint      `json:"input_revision"`
	ID                   uint      `gorm:"primaryKey" json:"id"`
	TaskKey              string    `gorm:"size:64;uniqueIndex" json:"task_key"`
	QuestionID           int       `gorm:"index" json:"question_id"`
	InputHash            string    `gorm:"size:64" json:"input_hash"`
	ModelVersion         string    `gorm:"size:128" json:"model_version"`
	CatalogVersion       string    `gorm:"size:128" json:"catalog_version"`
	PreprocessingVersion string    `gorm:"size:128" json:"preprocessing_version"`
	Mode                 string    `gorm:"size:32" json:"mode"`
	State                string    `gorm:"size:32;index" json:"state"`
	Attempts             int       `json:"attempts"`
	LeaseUntil           time.Time `json:"lease_until"`
	NextAttemptAt        time.Time `gorm:"index" json:"next_attempt_at"`
	Error                string    `gorm:"size:256" json:"error"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}
type QuestionAnnotation struct {
	ReviewDecision string  `gorm:"size:32" json:"review_decision"`
	ID             uint    `gorm:"primaryKey" json:"id"`
	JobID          uint    `gorm:"uniqueIndex:idx_annotation" json:"job_id"`
	ConceptID      uint    `gorm:"uniqueIndex:idx_annotation" json:"concept_id"`
	RawScore       float64 `json:"raw_score"`
	Decision       string  `gorm:"size:32" json:"decision"`
	Mode           string  `gorm:"size:32" json:"mode"`
}

func AnalysisInput(tx *gorm.DB, id int) (Question, QuestionReference, string, error) {
	var q Question
	var ref QuestionReference
	if err := tx.First(&q, id).Error; err != nil {
		return q, ref, "", err
	}
	if err := tx.Where("question_id = ?", id).Limit(1).Find(&ref).Error; err != nil {
		return q, ref, "", err
	}
	b, _ := json.Marshal([]string{q.Title, q.Content, ref.Editorial})
	h := sha256.Sum256(b)
	return q, ref, hex.EncodeToString(h[:]), nil
}
func QueueQuestionAnalysis(tx *gorm.DB, id int) (QuestionAnalysisJob, error) {
	q, ref, hash, err := AnalysisInput(tx, id)
	if err != nil {
		return QuestionAnalysisJob{}, err
	}
	model, catalog, pre := os.Getenv("OJ_TAGGER_MODEL_VERSION"), os.Getenv("OJ_TAGGER_CATALOG_VERSION"), os.Getenv("OJ_TAGGER_PREPROCESSING_VERSION")
	var latest QuestionAnalysisJob
	if err := tx.Where("question_id = ?", id).Order("id DESC").Limit(1).Find(&latest).Error; err != nil {
		return QuestionAnalysisJob{}, err
	}
	revision := latest.InputRevision
	if revision == 0 || latest.InputHash != hash {
		revision++
	}
	key := sha256.Sum256([]byte(hash + "|" + model + "|" + catalog + "|" + pre))
	// 将题目主键纳入任务键计算，确保相同文本的不同题目仍拥有独立的异步标注任务
	b, _ := json.Marshal([]interface{}{id, revision, hex.EncodeToString(key[:])})
	h := sha256.Sum256(b)
	job := QuestionAnalysisJob{NextAttemptAt: time.Now(), LeaseUntil: time.Now(), InputRevision: revision, QuestionID: id, InputHash: hash, TaskKey: hex.EncodeToString(h[:]), ModelVersion: model, CatalogVersion: catalog, PreprocessingVersion: pre, Mode: "statement", State: "pending"}
	if strings.TrimSpace(ref.Editorial) != "" {
		job.Mode = "statement_with_editorial"
	}
	if strings.TrimSpace(q.Content) == "" {
		job.State = "needs_statement"
	}
	if err := tx.Where("question_id = ? AND input_hash <> ? AND state IN ?", id, hash, []string{"pending", "processing", "model_unavailable", "completed"}).Model(&QuestionAnalysisJob{}).Update("state", "stale").Error; err != nil {
		return job, err
	}
	// 仅清理旧版模型自动预测关联，保留教师人工指定与学习证据历史
	if latest.ID != 0 && latest.InputHash != hash {
		if err := tx.Where("question_id = ? AND source = ?", id, "model").Delete(&QuestionConcept{}).Error; err != nil {
			return job, err
		}
	}

	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&job).Error; err != nil {
		return job, err
	}
	err = tx.Where("task_key = ?", job.TaskKey).First(&job).Error
	return job, err
}

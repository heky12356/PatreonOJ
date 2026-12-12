package annotation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"io"
	"math"
	"net/http"
	"os"
	"patreonoj/internal/graphcache"
	"patreonoj/internal/models"
	"time"
)

type Prediction struct {
	ConceptID uint    `json:"concept_id"`
	RawScore  float64 `json:"raw_score"`
	Decision  string  `json:"decision"`
}
type Result struct {
	ModelVersion         string       `json:"model_version"`
	CatalogVersion       string       `json:"catalog_version"`
	PreprocessingVersion string       `json:"preprocessing_version"`
	Predictions          []Prediction `json:"predictions"`
}
type Worker struct {
	DB     *gorm.DB
	URL    string
	Client *http.Client
}

func (w *Worker) Tick(ctx context.Context) error {
	var busy int64
	if err := w.DB.Model(&models.Submission{}).Where("status IN ?", []string{"pending", "processing"}).Count(&busy).Error; err != nil {
		return err
	}
	if busy > 0 {
		return nil
	}
	var job models.QuestionAnalysisJob
	now := time.Now()
	if err := w.DB.Model(&models.QuestionAnalysisJob{}).Where("state = ? AND lease_until < ? AND attempts >= 5", "processing", now).Updates(map[string]interface{}{"state": "failed", "error": "lease_retry_exhausted"}).Error; err != nil {
		return err
	}
	err := w.DB.Where("((state IN ? AND next_attempt_at <= ?) OR (state = ? AND lease_until < ?)) AND attempts < 5", []string{"pending", "model_unavailable"}, now, "processing", now).Order("id").First(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	lease := now.Add(90 * time.Second)
	claimed := w.DB.Model(&models.QuestionAnalysisJob{}).Where("id = ? AND updated_at = ?", job.ID, job.UpdatedAt).Updates(map[string]interface{}{"state": "processing", "lease_until": lease, "attempts": gorm.Expr("attempts + 1")})
	if claimed.Error != nil {
		return claimed.Error
	}
	if claimed.RowsAffected != 1 {
		return nil
	}
	var owned models.QuestionAnalysisJob
	if err := w.DB.First(&owned, job.ID).Error; err != nil {
		return err
	}
	q, ref, hash, err := models.AnalysisInput(w.DB, job.QuestionID)
	if err != nil {
		return err
	}
	finishError := func(state, msg string) error {
		updates := map[string]interface{}{"state": state, "error": msg, "next_attempt_at": now.Add(time.Minute)}
		if state == "model_unavailable" {
			updates["attempts"] = owned.Attempts - 1
		}
		return w.DB.Model(&models.QuestionAnalysisJob{}).Where("id = ? AND state = ? AND updated_at = ?", job.ID, "processing", owned.UpdatedAt).Updates(updates).Error
	}
	if hash != job.InputHash {
		return finishError("stale", "input_changed")
	}
	if w.URL == "" || job.ModelVersion == "" || job.CatalogVersion == "" || job.PreprocessingVersion == "" {
		return finishError("model_unavailable", "model_not_configured")
	}
	body, _ := json.Marshal(map[string]interface{}{"statement": q.Title + "\n" + q.Content, "editorial": ref.Editorial, "mode": job.Mode})
	if len(body) > 200000 {
		return finishError("failed", "input_too_large")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", w.URL+"/predict", bytes.NewReader(body))
	if err != nil {
		return finishError("model_unavailable", "invalid_service_url")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.Client.Do(req)
	if err != nil {
		return finishError("model_unavailable", "inference_unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return finishError("model_unavailable", "inference_not_ready")
	}
	var result Result
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return finishError("failed", "invalid_model_response")
	}
	if result.ModelVersion != job.ModelVersion || result.CatalogVersion != job.CatalogVersion || result.PreprocessingVersion != job.PreprocessingVersion {
		return finishError("failed", "version_mismatch")
	}
	err = w.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current models.Question
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, job.QuestionID).Error; err != nil {
			return err
		}
		var locked models.QuestionAnalysisJob
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&locked, job.ID).Error; err != nil {
			return err
		}
		if locked.State != "processing" || !locked.UpdatedAt.Equal(owned.UpdatedAt) {
			return nil
		}
		_, _, live, err := models.AnalysisInput(tx, job.QuestionID)
		if err != nil {
			return err
		}
		if live != job.InputHash {
			return tx.Model(&locked).Update("state", "stale").Error
		}
		seen := map[uint]bool{}
		for _, p := range result.Predictions {
			if seen[p.ConceptID] || math.IsNaN(p.RawScore) || p.RawScore < 0 || p.RawScore > 1 {
				return errors.New("invalid prediction")
			}
			seen[p.ConceptID] = true
			var c models.KnowledgeConcept
			if err := tx.Where("id = ? AND catalog_version = ? AND review_status = ? AND active_for_prediction = ?", p.ConceptID, job.CatalogVersion, "approved", true).First(&c).Error; err != nil {
				return err
			}
			if p.Decision != "auto_include" && p.Decision != "needs_review" {
				return errors.New("invalid decision")
			}
		}
		if err := tx.Where("question_id = ? AND source = ?", job.QuestionID, "model").Delete(&models.QuestionConcept{}).Error; err != nil {
			return err
		}
		for _, p := range result.Predictions {
			a := models.QuestionAnnotation{JobID: job.ID, ConceptID: p.ConceptID, RawScore: p.RawScore, Decision: p.Decision, Mode: job.Mode}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&a).Error; err != nil {
				return err
			}
			if p.Decision == "auto_include" {
				link := models.QuestionConcept{AnalysisID: job.ID, QuestionID: job.QuestionID, ConceptID: p.ConceptID, Role: "practice", Weight: 1, Source: "model", Confidence: p.RawScore, ReviewStatus: "approved"}
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&link).Error; err != nil {
					return err
				}
			}
		}
		if err := tx.Model(&locked).Updates(map[string]interface{}{"state": "completed", "error": ""}).Error; err != nil {
			return err
		}
		return models.EnqueueKnowledgeProjection(tx)
	})
	if err != nil {
		return finishError("failed", "prediction_rejected")
	}
	graphcache.Invalidate()
	return nil
}
func Start(db *gorm.DB) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w := &Worker{DB: db, URL: os.Getenv("OJ_TAGGER_URL"), Client: &http.Client{Timeout: 60 * time.Second}}
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = w.Tick(ctx)
			}
		}
	}()
	return func() { cancel(); <-done }
}

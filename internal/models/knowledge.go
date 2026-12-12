package models

import (
	"strings"
	"time"
	"unicode"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Key is immutable. Names and aliases may change without moving learning history.
type KnowledgeConcept struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	Key          string    `gorm:"size:128;not null;uniqueIndex" json:"key"`
	Name         string    `gorm:"size:128;not null" json:"name"`
	Definition   string    `gorm:"type:text" json:"definition"`
	ReviewStatus string    `gorm:"size:16;not null;default:pending" json:"review_status"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (KnowledgeConcept) TableName() string { return "knowledge_concept" }

type KnowledgeConceptAlias struct {
	ID        uint   `gorm:"primaryKey" json:"id"`
	ConceptID uint   `gorm:"not null;index" json:"concept_id"`
	Name      string `gorm:"size:128;not null;uniqueIndex" json:"name"`
}

func (KnowledgeConceptAlias) TableName() string { return "knowledge_concept_alias" }

// BROADER points from a specific concept to a broader concept; PART_OF from
// part to whole; PREREQUISITE from prerequisite to dependent. Store one direction.
type KnowledgeConceptEdge struct {
	ID            uint      `gorm:"primaryKey" json:"id"`
	FromConceptID uint      `gorm:"not null;uniqueIndex:idx_concept_edge;index" json:"from_concept_id"`
	ToConceptID   uint      `gorm:"not null;uniqueIndex:idx_concept_edge;index" json:"to_concept_id"`
	EdgeType      string    `gorm:"size:32;not null;uniqueIndex:idx_concept_edge" json:"edge_type"`
	Source        string    `gorm:"size:16;not null" json:"source"`
	Confidence    float64   `gorm:"not null" json:"confidence"`
	ReviewStatus  string    `gorm:"size:16;not null;default:pending" json:"review_status"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (KnowledgeConceptEdge) TableName() string { return "knowledge_concept_edge" }

type QuestionConcept struct {
	QuestionID   int     `gorm:"primaryKey;autoIncrement:false" json:"question_id"`
	ConceptID    uint    `gorm:"primaryKey;autoIncrement:false;index" json:"concept_id"`
	Role         string  `gorm:"size:32;not null" json:"role"`
	Weight       float64 `gorm:"not null" json:"weight"`
	Source       string  `gorm:"size:16;not null" json:"source"`
	Confidence   float64 `gorm:"not null" json:"confidence"`
	ReviewStatus string  `gorm:"size:16;not null;default:pending" json:"review_status"`
}

func (QuestionConcept) TableName() string { return "question_concept" }

type UserSkillState struct {
	UserID        string    `gorm:"size:64;primaryKey" json:"user_id"`
	ConceptID     uint      `gorm:"primaryKey;autoIncrement:false" json:"concept_id"`
	Mastery       float64   `gorm:"not null;default:0" json:"mastery"`
	Attempts      int64     `gorm:"not null;default:0" json:"attempts"`
	WrongAttempts int64     `gorm:"not null;default:0" json:"wrong_attempts"`
	SolvedCount   int64     `gorm:"not null;default:0" json:"solved_count"`
	RuntimeMs     int64     `gorm:"not null;default:0" json:"runtime_ms"`
	LastAttemptAt time.Time `json:"last_attempt_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (UserSkillState) TableName() string { return "user_skill_state" }

// Runtime is execution time, not time spent learning. Each finalized submission
// is one immutable event; worker retries cannot create additional evidence.
type LearningEvidence struct {
	SubmissionID string    `gorm:"size:128;primaryKey" json:"submission_id"`
	UserID       string    `gorm:"size:64;not null;index" json:"user_id"`
	QuestionID   int       `gorm:"not null;index" json:"question_id"`
	Verdict      string    `gorm:"size:16;not null" json:"verdict"`
	FirstSolve   bool      `json:"first_solve"`
	RuntimeMs    int64     `json:"runtime_ms"`
	OccurredAt   time.Time `json:"occurred_at"`
}

func (LearningEvidence) TableName() string { return "learning_evidence" }

type KnowledgeMigration struct {
	Key string `gorm:"size:128;primaryKey"`
}

func NormalizeSkill(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), " "))
}
func SkillTokens(tags string) []string {
	fields := strings.FieldsFunc(tags, func(r rune) bool {
		return strings.ContainsRune(",，;；|/\\", r) || unicode.IsSpace(r)
	})
	seen := map[string]bool{}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		k := NormalizeSkill(f)
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func ResolveConcept(tx *gorm.DB, name string) (KnowledgeConcept, error) {
	name = NormalizeSkill(name)
	var alias KnowledgeConceptAlias
	if err := tx.Where("name = ?", name).Limit(1).Find(&alias).Error; err != nil {
		return KnowledgeConcept{}, err
	}
	var c KnowledgeConcept
	if alias.ConceptID != 0 {
		err := tx.First(&c, alias.ConceptID).Error
		return c, err
	}
	c = KnowledgeConcept{Key: name, Name: name, ReviewStatus: "pending"}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&c).Error; err != nil {
		return c, err
	}
	if err := tx.Where("`key` = ?", name).First(&c).Error; err != nil {
		return c, err
	}
	a := KnowledgeConceptAlias{ConceptID: c.ID, Name: name}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&a).Error; err != nil {
		return c, err
	}
	// A concurrent alias assignment must resolve to the same canonical concept.
	if err := tx.Where("name = ?", name).First(&alias).Error; err != nil {
		return c, err
	}
	if alias.ConceptID != c.ID {
		err := tx.First(&c, alias.ConceptID).Error
		return c, err
	}
	return c, nil
}

func SyncQuestionConcepts(tx *gorm.DB, q Question) error {
	if q.Id <= 0 {
		return nil
	}
	if err := tx.Where("question_id = ? AND source = ?", q.Id, "tag").Delete(&QuestionConcept{}).Error; err != nil {
		return err
	}
	for _, token := range SkillTokens(q.Tags) {
		c, err := ResolveConcept(tx, token)
		if err != nil {
			return err
		}
		link := QuestionConcept{QuestionID: q.Id, ConceptID: c.ID, Role: "practice", Weight: 1, Source: "tag", Confidence: 0.5, ReviewStatus: "pending"}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&link).Error; err != nil {
			return err
		}
	}
	return nil
}

// Hooks cover admin edits, imports and seed writers as well as the web service.
func (q *Question) AfterSave(tx *gorm.DB) error {
	if err := SyncQuestionConcepts(tx, *q); err != nil {
		return err
	}
	return EnqueueKnowledgeProjection(tx)
}
func (q *Question) AfterDelete(tx *gorm.DB) error {
	if q.Id == 0 {
		return nil
	}
	if err := tx.Where("question_id = ?", q.Id).Delete(&QuestionConcept{}).Error; err != nil {
		return err
	}
	return EnqueueKnowledgeProjection(tx)
}

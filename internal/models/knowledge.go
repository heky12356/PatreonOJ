package models

import (
	"strings"
	"time"
	"unicode"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// KnowledgeConcept 表示知识地图中的标准概念节点；Key 一经创建保持稳定，修改名称或别名不会丢失学习历史
type KnowledgeConcept struct {
	HiddenOnMap         bool      `gorm:"not null;default:false" json:"hidden_on_map"`
	Kind                string    `gorm:"size:16;not null;default:skill" json:"kind"`
	CatalogVersion      string    `gorm:"size:128" json:"catalog_version"`
	ActiveForPrediction bool      `json:"active_for_prediction"`
	SortOrder           int       `json:"sort_order"`
	ID                  uint      `gorm:"primaryKey" json:"id"`
	Key                 string    `gorm:"size:128;not null;uniqueIndex" json:"key"`
	Name                string    `gorm:"size:128;not null" json:"name"`
	Definition          string    `gorm:"type:text" json:"definition"`
	ReviewStatus        string    `gorm:"size:16;not null;default:pending" json:"review_status"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

func (KnowledgeConcept) TableName() string { return "knowledge_concept" }

type KnowledgeConceptAlias struct {
	ID        uint   `gorm:"primaryKey" json:"id"`
	ConceptID uint   `gorm:"not null;index" json:"concept_id"`
	Name      string `gorm:"size:128;not null;uniqueIndex" json:"name"`
}

func (KnowledgeConceptAlias) TableName() string { return "knowledge_concept_alias" }

// KnowledgeConceptEdge 存储概念间的有向语义关系：BROADER 由子概念指向父概念，PART_OF 由部分指向整体，PREREQUISITE 由先修概念指向后继概念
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
	AnalysisID   uint    `json:"analysis_id"`
	QuestionID   int     `gorm:"primaryKey;autoIncrement:false" json:"question_id"`
	ConceptID    uint    `gorm:"primaryKey;autoIncrement:false;index" json:"concept_id"`
	Role         string  `gorm:"size:32;not null" json:"role"`
	Weight       float64 `gorm:"not null" json:"weight"`
	Source       string  `gorm:"size:16;not null" json:"source"`
	Confidence   float64 `gorm:"not null" json:"confidence"`
	ReviewStatus string  `gorm:"size:16;not null;default:pending" json:"review_status"`
	Stage        int     `gorm:"not null;default:0" json:"stage"`
}

func (QuestionConcept) TableName() string { return "question_concept" }

type UserSkillState struct {
	UserID        string    `gorm:"size:64;primaryKey" json:"user_id"`
	ConceptID     uint      `gorm:"primaryKey;autoIncrement:false" json:"concept_id"`
	Mastery       float64   `gorm:"not null;default:0" json:"mastery"`
	Attempts      int64     `gorm:"not null;default:0" json:"attempts"`
	WrongAttempts int64     `gorm:"not null;default:0" json:"wrong_attempts"`
	SolvedCount   int64     `gorm:"not null;default:0" json:"solved_count"`
	SolvedEasy    int64     `gorm:"not null;default:0" json:"solved_easy"`
	SolvedMedium  int64     `gorm:"not null;default:0" json:"solved_medium"`
	SolvedHard    int64     `gorm:"not null;default:0" json:"solved_hard"`
	RuntimeMs     int64     `gorm:"not null;default:0" json:"runtime_ms"`
	LastAttemptAt time.Time `json:"last_attempt_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (UserSkillState) TableName() string { return "user_skill_state" }

// LearningEvidence 记录单次终态判题证据；RuntimeMs 为代码运行耗时，以提交主键幂等去重防止工作协程重试重复记分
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
	// 并发创建别名时必须收敛到同一个标准概念节点
	if err := tx.Where("name = ?", name).First(&alias).Error; err != nil {
		return c, err
	}
	if alias.ConceptID != c.ID {
		err := tx.First(&c, alias.ConceptID).Error
		return c, err
	}
	return c, nil
}

// AfterSave 覆盖后台编辑、题包导入与种子写入，自动同步题目概念归类与四维知识坐标
func (q *Question) AfterSave(tx *gorm.DB) error {
	if err := SyncQuestionConcepts(tx, *q); err != nil {
		return err
	}
	if err := SyncQuestionCoordinateOnSave(tx, *q); err != nil {
		return err
	}
	BumpKnowledgeTopoEpoch()
	return EnqueueKnowledgeProjection(tx)
}
func (q *Question) AfterDelete(tx *gorm.DB) error {
	if q.Id == 0 {
		return nil
	}
	if err := tx.Where("question_id = ?", q.Id).Delete(&QuestionConcept{}).Error; err != nil {
		return err
	}
	sqlDB, _ := tx.DB()
	if !IsMissingCoordTable(sqlDB) {
		if err := tx.Where("question_id = ?", q.Id).Delete(&QuestionCoordinate{}).Error; err != nil {
			if isMissingTableError(err) {
				MarkMissingCoordTable(sqlDB)
			} else {
				return err
			}
		}
	}
	BumpKnowledgeTopoEpoch()
	return EnqueueKnowledgeProjection(tx)
}

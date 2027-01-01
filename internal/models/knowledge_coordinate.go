package models

import (
	"database/sql"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

// QuestionCoordinate 存储题目的四维知识坐标与特征指纹，支撑新题零孤岛动态路由
type QuestionCoordinate struct {
	QuestionID      int       `gorm:"primaryKey;autoIncrement:false" json:"question_id"`
	Stage           int       `gorm:"not null;default:1;index" json:"stage"`             // 1:破冰模板 2:核心变式 3:综合实战
	PriorDifficulty float64   `gorm:"not null;default:0.45" json:"prior_difficulty"`     // 先验难度 [0,1]
	Purity          float64   `gorm:"not null;default:1" json:"purity"`                  // 单概念纯净度 (0,1]
	FingerprintJSON string    `gorm:"type:text" json:"fingerprint_json"`                 // 稀疏特征向量 map[string]float64 的 JSON
	DetectedSignals string    `gorm:"size:512" json:"detected_signals"`                  // 中文可解释识别依据
	ReviewNeeded    bool      `gorm:"not null;default:false;index" json:"review_needed"` // 低置信度待教研确认标记
	UpdatedAt       time.Time `json:"updated_at"`
}

func (QuestionCoordinate) TableName() string { return "question_coordinate" }

// StageLabel 返回教学阶梯对应的标准中文名称
func StageLabel(stage int) string {
	switch stage {
	case 1:
		return "破冰模板"
	case 2:
		return "核心变式"
	case 3:
		return "综合实战"
	default:
		return "破冰模板"
	}
}

var (
	knowledgeTopoEpoch atomic.Uint64
	knowledgeUserEpoch atomic.Uint64

	registeredDBMu sync.Mutex
	registeredDBs  = map[*sql.DB]bool{}

	missingTableMu  sync.RWMutex
	missingCoordDBs = map[*sql.DB]bool{}
	missingRefDBs   = map[*sql.DB]bool{}
	missingEdgeDBs  = map[*sql.DB]bool{}
)

func init() {
	knowledgeTopoEpoch.Store(1)
	knowledgeUserEpoch.Store(1)
}

// KnowledgeTopoEpoch 返回当前全局知识拓扑结构版本号
func KnowledgeTopoEpoch() uint64 {
	return knowledgeTopoEpoch.Load()
}

// BumpKnowledgeTopoEpoch 递增全局知识拓扑结构版本号
func BumpKnowledgeTopoEpoch() uint64 {
	return knowledgeTopoEpoch.Add(1)
}

// KnowledgeUserEpoch 返回当前全局用户解题与掌握度状态版本号
func KnowledgeUserEpoch() uint64 {
	return knowledgeUserEpoch.Load()
}

// BumpKnowledgeUserEpoch 递增全局用户解题与掌握度状态版本号
func BumpKnowledgeUserEpoch() uint64 {
	return knowledgeUserEpoch.Add(1)
}

// MarkMissingCoordTable 记录某个测试数据库未迁移四维坐标表，用于后续零查询快速跳过
func MarkMissingCoordTable(sqlDB *sql.DB) {
	if sqlDB == nil {
		return
	}
	missingTableMu.Lock()
	if len(missingCoordDBs) > 128 {
		missingCoordDBs = map[*sql.DB]bool{}
	}
	missingCoordDBs[sqlDB] = true
	missingTableMu.Unlock()
}

// ClearMissingCoordTable 在显式创建或迁移表后清除缺表标记
func ClearMissingCoordTable(sqlDB *sql.DB) {
	if sqlDB == nil {
		return
	}
	missingTableMu.Lock()
	delete(missingCoordDBs, sqlDB)
	missingTableMu.Unlock()
}

// IsMissingCoordTable 判断某个底层数据库连接是否已知缺少四维坐标表
func IsMissingCoordTable(sqlDB *sql.DB) bool {
	if sqlDB == nil {
		return false
	}
	missingTableMu.RLock()
	missing := missingCoordDBs[sqlDB]
	missingTableMu.RUnlock()
	return missing
}

// MarkMissingRefTable 记录某个测试数据库未迁移题目参考表
func MarkMissingRefTable(sqlDB *sql.DB) {
	if sqlDB == nil {
		return
	}
	missingTableMu.Lock()
	if len(missingRefDBs) > 128 {
		missingRefDBs = map[*sql.DB]bool{}
	}
	missingRefDBs[sqlDB] = true
	missingTableMu.Unlock()
}

// IsMissingRefTable 判断某个底层数据库连接是否已知缺少题目参考表
func IsMissingRefTable(sqlDB *sql.DB) bool {
	if sqlDB == nil {
		return false
	}
	missingTableMu.RLock()
	missing := missingRefDBs[sqlDB]
	missingTableMu.RUnlock()
	return missing
}

// MarkMissingEdgeTable 记录某个测试数据库未迁移概念关系边表
func MarkMissingEdgeTable(sqlDB *sql.DB) {
	if sqlDB == nil {
		return
	}
	missingTableMu.Lock()
	if len(missingEdgeDBs) > 128 {
		missingEdgeDBs = map[*sql.DB]bool{}
	}
	missingEdgeDBs[sqlDB] = true
	missingTableMu.Unlock()
}

// IsMissingEdgeTable 判断某个底层数据库连接是否已知缺少概念关系边表
func IsMissingEdgeTable(sqlDB *sql.DB) bool {
	if sqlDB == nil {
		return false
	}
	missingTableMu.RLock()
	missing := missingEdgeDBs[sqlDB]
	missingTableMu.RUnlock()
	return missing
}

// RegisterEpochCallbacks 为数据库连接幂等挂载表级写后钩子，确保直接按表名更新也能实时刷新缓存版本
func RegisterEpochCallbacks(db *gorm.DB) {
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return
	}
	registeredDBMu.Lock()
	defer registeredDBMu.Unlock()
	if registeredDBs[sqlDB] {
		return
	}
	if len(registeredDBs) > 128 {
		registeredDBs = map[*sql.DB]bool{}
	}
	registeredDBs[sqlDB] = true

	notify := func(tx *gorm.DB) {
		if tx == nil || tx.Error != nil || tx.Statement == nil {
			return
		}
		switch tx.Statement.Table {
		case "knowledge_concept", "knowledge_concept_alias", "knowledge_concept_edge",
			"question_concept", "question", "question_coordinate", "question_references",
			"question_relation_edges":
			BumpKnowledgeTopoEpoch()
		case "user_solved_question", "user_skill_state", "submissions", "learning_evidence":
			BumpKnowledgeUserEpoch()
		}
	}
	_ = db.Callback().Create().After("gorm:after_create").Register("patreonoj:epoch_create", notify)
	_ = db.Callback().Update().After("gorm:after_update").Register("patreonoj:epoch_update", notify)
	_ = db.Callback().Delete().After("gorm:after_delete").Register("patreonoj:epoch_delete", notify)
}

func (KnowledgeConcept) AfterSave(*gorm.DB) error        { BumpKnowledgeTopoEpoch(); return nil }
func (KnowledgeConcept) AfterDelete(*gorm.DB) error      { BumpKnowledgeTopoEpoch(); return nil }
func (KnowledgeConceptAlias) AfterSave(*gorm.DB) error   { BumpKnowledgeTopoEpoch(); return nil }
func (KnowledgeConceptAlias) AfterDelete(*gorm.DB) error { BumpKnowledgeTopoEpoch(); return nil }
func (KnowledgeConceptEdge) AfterSave(*gorm.DB) error    { BumpKnowledgeTopoEpoch(); return nil }
func (KnowledgeConceptEdge) AfterDelete(*gorm.DB) error  { BumpKnowledgeTopoEpoch(); return nil }
func (QuestionConcept) AfterSave(*gorm.DB) error         { BumpKnowledgeTopoEpoch(); return nil }
func (QuestionConcept) AfterDelete(*gorm.DB) error       { BumpKnowledgeTopoEpoch(); return nil }
func (QuestionCoordinate) AfterSave(*gorm.DB) error      { BumpKnowledgeTopoEpoch(); return nil }
func (QuestionCoordinate) AfterDelete(*gorm.DB) error    { BumpKnowledgeTopoEpoch(); return nil }
func (UserSolvedQuestion) AfterSave(*gorm.DB) error      { BumpKnowledgeUserEpoch(); return nil }
func (UserSolvedQuestion) AfterDelete(*gorm.DB) error    { BumpKnowledgeUserEpoch(); return nil }
func (UserSkillState) AfterSave(*gorm.DB) error          { BumpKnowledgeUserEpoch(); return nil }
func (UserSkillState) AfterDelete(*gorm.DB) error        { BumpKnowledgeUserEpoch(); return nil }
func (Submission) AfterSave(*gorm.DB) error              { BumpKnowledgeUserEpoch(); return nil }
func (Submission) AfterDelete(*gorm.DB) error            { BumpKnowledgeUserEpoch(); return nil }

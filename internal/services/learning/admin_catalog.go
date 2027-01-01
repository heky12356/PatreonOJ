package learning

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"patreonoj/internal/graphcache"
	"patreonoj/internal/models"
)

// Build a separate view so hidden nodes and their edges never enter the public cache.
func (s *LearningService) AdminCatalog() (*GlobalMap, error) {
	store := getDBSnapshotStore(s.db)
	store.adminMu.Lock()
	defer store.adminMu.Unlock()
	epoch, rev := models.KnowledgeTopoEpoch(), graphcache.Revision()
	if store.adminMap != nil && store.adminEpoch == epoch && store.adminGraphRev == rev {
		return store.adminMap, nil
	}
	snap, err := buildTopologySnapshot(s.db, epoch, rev, true)
	if err != nil {
		return nil, err
	}
	m := snap.GuestGlobalMap
	store.adminMap, store.adminEpoch, store.adminGraphRev = m, epoch, rev
	return m, nil
}

type ConceptTarget struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
}

type ConceptBatch struct {
	Action string          `json:"action"`
	Items  []ConceptTarget `json:"items"`
	Parent *ConceptTarget  `json:"parent,omitempty"`
}

func (s *LearningService) BatchConcepts(input ConceptBatch) error {
	if len(input.Items) == 0 || len(input.Items) > 1000 {
		return fmt.Errorf("%w: 请选择 1 至 1000 个节点", ErrConceptInput)
	}
	switch input.Action {
	case "add_parent", "set_parent":
		if input.Parent == nil || input.Parent.ID == 0 || input.Parent.Name == "" {
			return fmt.Errorf("%w: 请选择上级分类", ErrConceptInput)
		}
	case "hide", "show", "delete":
		if input.Parent != nil {
			return ErrConceptInput
		}
	default:
		return ErrConceptInput
	}
	names := make(map[uint]string, len(input.Items))
	ids := make([]uint, 0, len(input.Items))
	for _, item := range input.Items {
		if item.ID == 0 || item.Name == "" || names[item.ID] != "" {
			return ErrConceptInput
		}
		names[item.ID] = item.Name
		ids = append(ids, item.ID)
	}

	conceptMu.Lock()
	defer conceptMu.Unlock()
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var concepts []models.KnowledgeConcept
		// As in SaveConcept, serialize hierarchy edits across workers before checking cycles.
		query := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Order("id ASC")
		if input.Parent == nil {
			query = query.Where("id IN ?", ids)
		}
		if err := query.Where("review_status = 'approved'").Find(&concepts).Error; err != nil {
			return err
		}
		current := make(map[uint]string, len(concepts))
		for _, c := range concepts {
			current[c.ID] = c.Name
		}
		for id, name := range names {
			if current[id] == "" {
				return fmt.Errorf("%w: 部分节点已移出目录，请刷新后重试", ErrConceptInput)
			}
			if current[id] != name {
				return fmt.Errorf("%w: 节点名称已变更，请刷新后重试", ErrConceptInput)
			}
		}
		switch input.Action {
		case "add_parent", "set_parent":
			parent := input.Parent
			if current[parent.ID] != parent.Name {
				return fmt.Errorf("%w: 上级分类已变更，请刷新后重试", ErrConceptInput)
			}
			if err := updateParents(tx, ids, []uint{parent.ID}, concepts, input.Action == "set_parent"); err != nil {
				return err
			}
		case "delete":
			if err := deleteConcepts(tx, ids); err != nil {
				return err
			}
		case "hide", "show":
			if err := tx.Model(&models.KnowledgeConcept{}).Where("id IN ?", ids).
				Update("hidden_on_map", input.Action == "hide").Error; err != nil {
				return err
			}
		}
		return models.EnqueueKnowledgeProjection(tx)
	})
	if err == nil {
		InvalidateAllSnapshots()
	}
	return err
}

// Delete only the locked targets and their dependent rows. Children, questions,
// original labels and submission-level learning evidence belong to other entities.
func deleteConcepts(tx *gorm.DB, ids []uint) error {
	if err := tx.Where("from_concept_id IN ? OR to_concept_id IN ?", ids, ids).
		Delete(&models.KnowledgeConceptEdge{}).Error; err != nil {
		return err
	}
	for _, model := range []any{
		&models.KnowledgeConceptAlias{},
		&models.QuestionConcept{},
		&models.QuestionAnnotation{},
		&models.UserSkillState{},
	} {
		if err := tx.Where("concept_id IN ?", ids).Delete(model).Error; err != nil {
			return err
		}
	}
	result := tx.Where("id IN ?", ids).Delete(&models.KnowledgeConcept{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != int64(len(ids)) {
		return fmt.Errorf("%w: 节点已变更，请刷新后重试", ErrConceptInput)
	}
	return nil
}

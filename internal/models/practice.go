package models

import (
	"encoding/json"
	"errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"strings"
)

// A nil field means omitted. Only an explicit empty array clears the selection.
type IDSelection []uint

func (ids *IDSelection) UnmarshalJSON(data []byte) error {
	var v []uint
	if err := json.Unmarshal(data, &v); err != nil || v == nil {
		return errors.New("需要 ID 数组")
	}
	for _, id := range v {
		if id == 0 {
			return errors.New("ID 必须为正整数")
		}
	}
	*ids = v
	return nil
}

const PracticeCondition = "review_status = 'approved' AND role IN ('practice','assesses') AND source IN ('manual','tag','auto_tag')"

func PracticeLinks(db *gorm.DB) *gorm.DB {
	approved := db.Model(&KnowledgeConcept{}).Select("id").Where("review_status = 'approved'")
	return db.Model(&QuestionConcept{}).Where(PracticeCondition).Where("concept_id IN (?)", approved)
}

// Auto links are replaceable. A manual selection (even empty) freezes the question.
func SyncQuestionConcepts(tx *gorm.DB, q Question) error {
	if q.Id <= 0 || q.ManualConcepts {
		return nil
	}
	var links []QuestionConcept
	if err := tx.Where("question_id = ?", q.Id).Find(&links).Error; err != nil {
		return err
	}
	keep := map[uint]bool{}
	for _, l := range links {
		if l.Source != "auto_tag" && !(l.Source == "tag" && l.ReviewStatus == "pending" && l.Role == "practice") {
			keep[l.ConceptID] = true
		}
	}
	if err := tx.Where("question_id = ? AND role='practice' AND ((source='auto_tag' AND review_status='approved') OR (source='tag' AND review_status='pending'))", q.Id).Delete(&QuestionConcept{}).Error; err != nil {
		return err
	}
	for _, name := range QuestionTags(q.Tags) {
		var a KnowledgeConceptAlias
		if err := tx.Where("name = ?", name).Limit(1).Find(&a).Error; err != nil {
			return err
		}
		// Only catalog maintenance may introduce or approve a knowledge concept.
		if a.ConceptID == 0 {
			continue
		}
		var c KnowledgeConcept
		if err := tx.First(&c, a.ConceptID).Error; err != nil {
			return err
		}
		if keep[c.ID] || c.ReviewStatus != "approved" {
			continue
		}
		keep[c.ID] = true
		link := QuestionConcept{QuestionID: q.Id, ConceptID: c.ID, Source: "auto_tag", Role: "practice", Weight: 1, Confidence: 1, ReviewStatus: "approved"}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&link).Error; err != nil {
			return err
		}
	}
	return nil
}

// QuestionTags preserves spaces and slashes inside labels such as "0/1 背包".
func QuestionTags(raw string) []string {
	seen := map[string]bool{}
	var tags []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return strings.ContainsRune(",，;；|、\n\r\\", r)
	}) {
		name := NormalizeSkill(part)
		if name != "" && !seen[name] && len([]rune(name)) <= 128 {
			tags = append(tags, name)
			seen[name] = true
		}
	}
	return tags
}

// PracticeBranchIDs returns the root and all approved descendants, including shared children.
func PracticeBranchIDs(db *gorm.DB, key string) ([]uint, error) {
	var root KnowledgeConcept
	if err := db.Select("id").Where("`key` = ? AND review_status = 'approved'", key).First(&root).Error; err != nil {
		return nil, err
	}
	approved := db.Model(&KnowledgeConcept{}).Select("id").Where("review_status = 'approved'")
	var edges []KnowledgeConceptEdge
	if err := db.Where("edge_type = 'BROADER' AND source = 'manual' AND review_status = 'approved'").
		Where("from_concept_id IN (?)", approved).Find(&edges).Error; err != nil {
		return nil, err
	}
	children := map[uint][]uint{}
	for _, edge := range edges {
		children[edge.ToConceptID] = append(children[edge.ToConceptID], edge.FromConceptID)
	}
	ids := []uint{root.ID}
	seen := map[uint]bool{root.ID: true}
	for i := 0; i < len(ids); i++ {
		for _, child := range children[ids[i]] {
			if !seen[child] {
				seen[child] = true
				ids = append(ids, child)
			}
		}
	}
	return ids, nil
}

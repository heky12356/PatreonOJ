package learning

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"patreonoj/internal/graphcache"
	"patreonoj/internal/models"
)

var ErrConceptInput = errors.New("invalid concept input")
var conceptMu sync.Mutex

func (s *LearningService) AlignQuestion(link models.QuestionConcept) error {
	if link.QuestionID <= 0 || link.ConceptID == 0 || link.Weight <= 0 || link.Weight > 1 || link.Confidence < 0 || link.Confidence > 1 {
		return ErrConceptInput
	}
	switch link.Role {
	case "practice", "assesses", "requires":
	default:
		return ErrConceptInput
	}
	link.Source = "manual"
	link.ReviewStatus = "approved"
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var q models.Question
		var c models.KnowledgeConcept
		if err := tx.First(&q, link.QuestionID).Error; err != nil {
			return err
		}
		if err := tx.Where("review_status = 'approved'").First(&c, link.ConceptID).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "question_id"}, {Name: "concept_id"}}, DoUpdates: clause.AssignmentColumns([]string{"role", "weight", "source", "confidence", "review_status"})}).Create(&link).Error; err != nil {
			return err
		}
		return models.EnqueueKnowledgeProjection(tx)
	})
	if err == nil {
		graphcache.Invalidate()
	}
	return err
}

type ConceptSummary struct {
	models.KnowledgeConcept
	QuestionCount int64 `json:"question_count"`
}
type ConceptCatalog struct {
	Items    []ConceptSummary `json:"items"`
	Total    int64            `json:"total"`
	Page     int              `json:"page"`
	PageSize int              `json:"page_size"`
}

func (s *LearningService) ConceptCatalog(query string, page, size int) (*ConceptCatalog, error) {
	page = max(1, page)
	size = min(120, max(1, size))
	query = models.NormalizeSkill(query)
	snap, err := s.loadTopologySnapshot()
	if err != nil {
		return nil, err
	}
	matched := make([]ConceptSummary, 0, len(snap.Nodes))
	for _, entry := range snap.Nodes {
		if query != "" {
			hit := strings.Contains(strings.ToLower(entry.Concept.Name), query)
			if !hit {
				for _, al := range entry.Aliases {
					if strings.Contains(al, query) {
						hit = true
						break
					}
				}
			}
			if !hit {
				continue
			}
		}
		matched = append(matched, ConceptSummary{
			KnowledgeConcept: entry.Concept,
			QuestionCount:    int64(entry.DirectCount),
		})
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Name != matched[j].Name {
			return matched[i].Name < matched[j].Name
		}
		return matched[i].ID < matched[j].ID
	})
	total := int64(len(matched))
	start := min(len(matched), (page-1)*size)
	end := min(len(matched), start+size)
	return &ConceptCatalog{
		Items:    matched[start:end],
		Total:    total,
		Page:     page,
		PageSize: size,
	}, nil
}

type ConceptDetail struct {
	Concept        models.KnowledgeConcept       `json:"concept"`
	Aliases        []string                      `json:"aliases"`
	Nodes          []models.KnowledgeConcept     `json:"nodes"`
	Edges          []models.KnowledgeConceptEdge `json:"edges"`
	Questions      []ConceptQuestion             `json:"questions"`
	TotalQuestions int64                         `json:"total_questions"`
	Page           int                           `json:"page"`
	PageSize       int                           `json:"page_size"`
	Truncated      bool                          `json:"truncated"`
	State          *models.UserSkillState        `json:"state"`
}
type ConceptQuestion struct {
	models.QuestionConcept
	QuestionPK int    `json:"question_pk"`
	BusinessID string `json:"business_id"`
	Title      string `json:"title"`
	Difficulty string `json:"difficulty"`
}

func (s *LearningService) ConceptDetail(id uint, userID, query string, page, size int) (*ConceptDetail, error) {
	out := &ConceptDetail{Aliases: []string{}, Nodes: []models.KnowledgeConcept{}, Edges: []models.KnowledgeConceptEdge{}, Questions: []ConceptQuestion{}, Page: max(1, page), PageSize: min(120, max(1, size))}
	if err := s.db.Where("review_status = ?", "approved").First(&out.Concept, id).Error; err != nil {
		return nil, err
	}
	if err := s.db.Model(&models.KnowledgeConceptAlias{}).Where("concept_id = ?", id).Order("name").Pluck("name", &out.Aliases).Error; err != nil {
		return nil, err
	}
	var edges []models.KnowledgeConceptEdge
	if err := s.db.Where("review_status = ?", "approved").Where("from_concept_id = ? OR to_concept_id = ?", id, id).Order("id ASC").Limit(121).Find(&edges).Error; err != nil {
		return nil, err
	}
	if len(edges) > 120 {
		out.Truncated = true
		edges = edges[:120]
	}
	ids := []uint{id}
	for _, e := range edges {
		ids = append(ids, e.FromConceptID, e.ToConceptID)
	}
	if err := s.db.Where("id IN ?", ids).Order("id ASC").Find(&out.Nodes).Error; err != nil {
		return nil, err
	}
	out.Edges = edges
	base := s.db.Table("question_concept qc").Joins("JOIN question q ON q.id = qc.question_id").Where("qc.review_status = 'approved' AND qc.source IN ('manual','tag','auto_tag') AND qc.role IN ('practice','assesses') AND qc.concept_id = ? AND q.status = ?", id, "published")
	query = strings.TrimSpace(query)
	if query != "" {
		base = base.Where("INSTR(LOWER(q.title), ?) > 0 OR INSTR(LOWER(q.question_id), ?) > 0", strings.ToLower(query), strings.ToLower(query))
	}
	if err := base.Count(&out.TotalQuestions).Error; err != nil {
		return nil, err
	}
	if err := base.Select("qc.*, q.id AS question_pk, q.question_id AS business_id, q.title, q.difficulty").Order("q.id ASC").Offset((out.Page - 1) * out.PageSize).Limit(out.PageSize).Scan(&out.Questions).Error; err != nil {
		return nil, err
	}
	if userID != "" {
		var state models.UserSkillState
		result := s.db.Where("user_id = ? AND concept_id = ?", userID, id).Limit(1).Find(&state)
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected > 0 {
			out.State = &state
		}
	}
	return out, nil
}

type ConceptInput struct {
	TagOnly             bool               `json:"tag_only"`
	ParentIDs           models.IDSelection `json:"parent_ids"`
	PrerequisiteIDs     models.IDSelection `json:"prerequisite_ids"`
	Kind                *string            `json:"kind"`
	CatalogVersion      *string            `json:"catalog_version"`
	ActiveForPrediction *bool              `json:"active_for_prediction"`
	SortOrder           *int               `json:"sort_order"`
	Name                string             `json:"name"`
	Definition          string             `json:"definition"`
	Aliases             []string           `json:"aliases"`
}

func (s *LearningService) SaveConcept(id uint, input ConceptInput) (*models.KnowledgeConcept, error) {
	conceptMu.Lock()
	defer conceptMu.Unlock()
	if strings.TrimSpace(input.Name) == "" || len([]rune(input.Name)) > 128 || len(input.Aliases) > 50 || len([]rune(input.Definition)) > 20000 {
		return nil, ErrConceptInput
	}
	var c models.KnowledgeConcept
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var catalog []models.KnowledgeConcept
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Order("id ASC").Find(&catalog).Error; err != nil {
			return err
		}
		if input.TagOnly {
			if id == 0 {
				return ErrConceptInput
			}
			if err := tx.Where("review_status = 'approved'").First(&c, id).Error; err != nil {
				return err
			}
			if c.Name != input.Name {
				return fmt.Errorf("%w: 分类名称已变更，请刷新后重试", ErrConceptInput)
			}
			return keepAsTag(tx, &c)
		}
		if id == 0 {
			var n int64
			if err := tx.Model(&models.KnowledgeConceptAlias{}).Where("name=?", models.NormalizeSkill(input.Name)).Count(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				// Reuse the original ID when an administrator restores an archived tag.
				for _, item := range catalog {
					if item.ReviewStatus == "tag_only" && models.NormalizeSkill(item.Name) == models.NormalizeSkill(input.Name) {
						c = item
						break
					}
				}
				if c.ID == 0 {
					return fmt.Errorf("%w: 名称或别名已存在", ErrConceptInput)
				}
			}
			for _, item := range catalog {
				if item.ID != c.ID && item.Key == models.NormalizeSkill(input.Name) {
					return ErrConceptInput
				}
			}
			var err error
			c, err = models.ResolveConcept(tx, input.Name)
			if err != nil {
				return err
			}
		} else if err := tx.First(&c, id).Error; err != nil {
			return err
		}
		names := append(input.Aliases, c.Key, c.Name, input.Name)
		for _, name := range names {
			name = models.NormalizeSkill(name)
			if name == "" || len([]rune(name)) > 128 {
				return ErrConceptInput
			}
			var other models.KnowledgeConcept
			if err := tx.Where("`key` = ? AND id <> ?", name, c.ID).Limit(1).Find(&other).Error; err != nil {
				return err
			}
			if other.ID != 0 {
				return fmt.Errorf("%w: alias already names another concept", ErrConceptInput)
			}
			a := models.KnowledgeConceptAlias{ConceptID: c.ID, Name: name}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&a).Error; err != nil {
				return err
			}
			if err := tx.Where("name = ?", name).First(&a).Error; err != nil {
				return err
			}
			if a.ConceptID != c.ID {
				return fmt.Errorf("%w: alias already assigned", ErrConceptInput)
			}
		}
		if input.Kind != nil {
			switch *input.Kind {
			case "domain", "family", "skill":
				c.Kind = *input.Kind
			default:
				return ErrConceptInput
			}
		}
		if input.CatalogVersion != nil {
			if len(*input.CatalogVersion) > 128 {
				return ErrConceptInput
			}
			c.CatalogVersion = *input.CatalogVersion
		}
		if input.ActiveForPrediction != nil {
			if *input.ActiveForPrediction && c.CatalogVersion == "" {
				return ErrConceptInput
			}
			c.ActiveForPrediction = *input.ActiveForPrediction
		}
		if input.SortOrder != nil {
			c.SortOrder = *input.SortOrder
		}
		c.Name = strings.TrimSpace(input.Name)
		c.Definition = input.Definition
		c.ReviewStatus = "approved"
		if input.ParentIDs != nil {
			if err := replaceParents(tx, c.ID, input.ParentIDs, catalog); err != nil {
				return err
			}
		}
		if input.PrerequisiteIDs != nil {
			if err := replacePrerequisites(tx, c.ID, input.PrerequisiteIDs, catalog); err != nil {
				return err
			}
		}
		if err := tx.Save(&c).Error; err != nil {
			return err
		}
		return models.EnqueueKnowledgeProjection(tx)
	})
	if err == nil {
		InvalidateAllSnapshots()
	}
	return &c, err
}

func (s *LearningService) SaveConceptEdge(edge models.KnowledgeConceptEdge) error {
	conceptMu.Lock()
	defer conceptMu.Unlock()
	if edge.FromConceptID == 0 || edge.ToConceptID == 0 || edge.FromConceptID == edge.ToConceptID || edge.Confidence < 0 || edge.Confidence > 1 {
		return ErrConceptInput
	}
	switch edge.EdgeType {
	case "PART_OF", "BROADER", "RELATED", "PREREQUISITE":
	default:
		return ErrConceptInput
	}
	if edge.Source != "manual" && edge.Source != "auto" {
		return ErrConceptInput
	}
	if edge.ReviewStatus != "pending" && edge.ReviewStatus != "approved" && edge.ReviewStatus != "rejected" {
		return ErrConceptInput
	}
	if edge.EdgeType == "PREREQUISITE" && (edge.Source != "manual" || (edge.ReviewStatus != "approved" && edge.ReviewStatus != "rejected")) {
		return fmt.Errorf("%w: prerequisites require manual approval", ErrConceptInput)
	}
	if edge.EdgeType == "RELATED" && edge.FromConceptID > edge.ToConceptID {
		edge.FromConceptID, edge.ToConceptID = edge.ToConceptID, edge.FromConceptID
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// Lock the concept catalog in a stable order so concurrent workers cannot
		// approve opposite prerequisite edges after both pass the cycle check.
		var concepts []models.KnowledgeConcept
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Order("id ASC").Find(&concepts).Error; err != nil {
			return err
		}
		found := map[uint]bool{}
		for _, c := range concepts {
			found[c.ID] = c.ReviewStatus != "tag_only"
		}
		if !found[edge.FromConceptID] || !found[edge.ToConceptID] {
			return gorm.ErrRecordNotFound
		}
		if edge.EdgeType != "RELATED" && edge.ReviewStatus == "approved" {
			var existing []models.KnowledgeConceptEdge
			if err := tx.Where("edge_type = ? AND review_status = ?", edge.EdgeType, "approved").Find(&existing).Error; err != nil {
				return err
			}
			adj := map[uint][]uint{}
			for _, e := range existing {
				adj[e.FromConceptID] = append(adj[e.FromConceptID], e.ToConceptID)
			}
			queue := []uint{edge.ToConceptID}
			seen := map[uint]bool{}
			for len(queue) > 0 {
				n := queue[0]
				queue = queue[1:]
				if n == edge.FromConceptID {
					return fmt.Errorf("%w: relation creates a cycle", ErrConceptInput)
				}
				if seen[n] {
					continue
				}
				seen[n] = true
				queue = append(queue, adj[n]...)
			}
		}
		edge.ID = 0
		edge.CreatedAt = time.Time{}
		edge.UpdatedAt = time.Now()
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "from_concept_id"}, {Name: "to_concept_id"}, {Name: "edge_type"}}, DoUpdates: clause.AssignmentColumns([]string{"source", "confidence", "review_status", "updated_at"})}).Create(&edge).Error; err != nil {
			return err
		}
		return models.EnqueueKnowledgeProjection(tx)
	})
	if err == nil {
		graphcache.Invalidate()
	}
	return err
}

// Match canonical IDs through aliases, so renamed concepts and legacy tokens
// use the same exact alignment rules everywhere.
func (s *LearningService) questionsForSkills(base *gorm.DB, skills []string) ([]models.Question, error) {
	if len(skills) > 0 {
		keys := make([]string, 0, len(skills))
		for _, skill := range skills {
			keys = append(keys, models.NormalizeSkill(skill))
		}
		cids := s.db.Model(&models.KnowledgeConceptAlias{}).Select("concept_id").Where("name IN ?", keys)
		qids := models.PracticeLinks(s.db).Select("question_id").Where("concept_id IN (?)", cids)
		base = base.Where("id IN (?)", qids)
	}
	qs := []models.Question{}
	err := base.Select("id, question_id, title, difficulty, tags, status").Order("id DESC").Find(&qs).Error
	return qs, err
}

func (s *LearningService) conceptMasteries(user string) ([]models.UserSkillMastery, error) {
	var rows []struct {
		Name    string
		Mastery float64
	}
	err := s.db.Table("user_skill_state us").Select("c.name, us.mastery").Joins("JOIN knowledge_concept c ON c.id = us.concept_id").Where("us.user_id = ? AND c.review_status = 'approved'", user).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]models.UserSkillMastery, 0, len(rows))
	for _, r := range rows {
		out = append(out, models.UserSkillMastery{UserID: user, SkillKey: r.Name, Mastery: r.Mastery})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SkillKey < out[j].SkillKey })
	return out, nil
}

func (s *LearningService) conceptPathCandidates(currentQuestionID string, forward bool, limit int) ([]recCandidate, error) {
	var q models.Question
	if err := s.uniqueVisibleQuestions().Where("question_id = ?", currentQuestionID).First(&q).Error; err != nil {
		return nil, err
	}
	var cids []uint
	if err := s.db.Model(&models.QuestionConcept{}).Where("question_id = ? AND review_status <> ?", q.Id, "rejected").Pluck("concept_id", &cids).Error; err != nil {
		return nil, err
	}
	if len(cids) == 0 {
		return []recCandidate{}, nil
	}
	endpoint, target := "to_concept_id", "from_concept_id"
	reason := "依据人工审核的先修概念，补充前置练习。"
	if forward {
		endpoint, target = "from_concept_id", "to_concept_id"
		reason = "依据人工审核的先修概念，尝试后续练习。"
	}
	targets := s.db.Model(&models.KnowledgeConceptEdge{}).Select(target).Where(endpoint+" IN ? AND edge_type = ? AND source = ? AND review_status = ?", cids, "PREREQUISITE", "manual", "approved")
	aligned := s.db.Model(&models.QuestionConcept{}).Select("question_id").Where("concept_id IN (?) AND role IN ? AND review_status <> ?", targets, []string{"practice", "assesses"}, "rejected")
	var qs []models.Question
	if err := s.uniqueVisibleQuestions().Where("id IN (?) AND id <> ?", aligned, q.Id).Order("id DESC").Limit(limit).Find(&qs).Error; err != nil {
		return nil, err
	}
	out := []recCandidate{}
	for _, q := range qs {
		out = append(out, recCandidate{questionID: q.QuestionId, edgeType: "PREREQUISITE", reason: reason})
	}
	return out, nil
}

func replaceParents(tx *gorm.DB, child uint, ids []uint, catalog []models.KnowledgeConcept) error {
	valid := map[uint]bool{}
	for _, c := range catalog {
		valid[c.ID] = c.ReviewStatus == "approved"
	}
	want := map[uint]bool{}
	for _, id := range ids {
		if id == child || !valid[id] {
			return ErrConceptInput
		}
		want[id] = true
	}
	var edges []models.KnowledgeConceptEdge
	if err := tx.Where("edge_type='BROADER' AND review_status='approved' AND source='manual'").Find(&edges).Error; err != nil {
		return err
	}
	var drop []uint
	for i, e := range edges {
		if e.FromConceptID != child || !valid[e.ToConceptID] {
			continue
		}
		if !want[e.ToConceptID] {
			drop = append(drop, e.ID)
			edges[i].ReviewStatus = "rejected"
		}
		delete(want, e.ToConceptID)
	}
	var add []models.KnowledgeConceptEdge
	for id := range want {
		add = append(add, models.KnowledgeConceptEdge{FromConceptID: child, ToConceptID: id, EdgeType: "BROADER", Source: "manual", Confidence: 1, ReviewStatus: "approved"})
	}
	if !models.Acyclic(append(edges, add...)) {
		return fmt.Errorf("%w: 上级关系形成循环", ErrConceptInput)
	}
	if len(drop) > 0 {
		if err := tx.Model(&models.KnowledgeConceptEdge{}).Where("id IN ?", drop).Update("review_status", "rejected").Error; err != nil {
			return err
		}
	}
	if len(add) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "from_concept_id"}, {Name: "to_concept_id"}, {Name: "edge_type"}}, DoUpdates: clause.AssignmentColumns([]string{"source", "confidence", "review_status", "updated_at"})}).Create(&add).Error
}

// replacePrerequisites 批量替换指向目标概念的 PREREQUISITE 先修依赖集合并做全局有向无环校验
func replacePrerequisites(tx *gorm.DB, target uint, prereqIDs []uint, catalog []models.KnowledgeConcept) error {
	valid := map[uint]bool{}
	for _, c := range catalog {
		valid[c.ID] = c.ReviewStatus == "approved"
	}
	want := map[uint]bool{}
	for _, id := range prereqIDs {
		if id == target || !valid[id] {
			return ErrConceptInput
		}
		want[id] = true
	}
	var edges []models.KnowledgeConceptEdge
	if err := tx.Where("edge_type = 'PREREQUISITE' AND review_status = 'approved' AND source = 'manual'").Find(&edges).Error; err != nil {
		return err
	}
	var drop []uint
	for i, e := range edges {
		if e.ToConceptID != target || !valid[e.FromConceptID] {
			continue
		}
		if !want[e.FromConceptID] {
			drop = append(drop, e.ID)
			edges[i].ReviewStatus = "rejected"
		}
		delete(want, e.FromConceptID)
	}
	var add []models.KnowledgeConceptEdge
	for id := range want {
		add = append(add, models.KnowledgeConceptEdge{
			FromConceptID: id,
			ToConceptID:   target,
			EdgeType:      "PREREQUISITE",
			Source:        "manual",
			Confidence:    1,
			ReviewStatus:  "approved",
		})
	}
	if !models.Acyclic(append(edges, add...)) {
		return fmt.Errorf("%w: 先修关系形成循环", ErrConceptInput)
	}
	if len(drop) > 0 {
		if err := tx.Model(&models.KnowledgeConceptEdge{}).Where("id IN ?", drop).Update("review_status", "rejected").Error; err != nil {
			return err
		}
	}
	if len(add) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "from_concept_id"}, {Name: "to_concept_id"}, {Name: "edge_type"}},
		DoUpdates: clause.AssignmentColumns([]string{"source", "confidence", "review_status", "updated_at"}),
	}).Create(&add).Error
}

// keepAsTag retires an isolated legacy node without editing the original problem
// labels, aliases, learning history, or explicitly assigned classifications.
func keepAsTag(tx *gorm.DB, c *models.KnowledgeConcept) error {
	if c.Kind != "skill" || c.ActiveForPrediction || c.CatalogVersion != "" {
		return fmt.Errorf("%w: 只能将独立知识点转为普通标签", ErrConceptInput)
	}
	var count int64
	if err := tx.Model(&models.KnowledgeConceptEdge{}).
		Where("review_status <> 'rejected' AND (from_concept_id = ? OR to_concept_id = ?)", c.ID, c.ID).
		Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("%w: 请先解除该知识点的目录或知识关系", ErrConceptInput)
	}
	manual := tx.Model(&models.Question{}).Select("id").Where("manual_concepts = ?", true)
	if err := tx.Model(&models.QuestionConcept{}).
		Where("concept_id = ? AND review_status <> 'rejected'", c.ID).
		Where("source NOT IN ('auto_tag','tag') OR role <> 'practice' OR question_id IN (?)", manual).
		Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("%w: 请先调整人工指定或审核过的题目关联", ErrConceptInput)
	}
	if err := tx.Where("concept_id = ? AND source IN ('auto_tag','tag') AND role = 'practice' AND review_status <> 'rejected'", c.ID).
		Delete(&models.QuestionConcept{}).Error; err != nil {
		return err
	}
	if err := tx.Model(c).Update("review_status", "tag_only").Error; err != nil {
		return err
	}
	return models.EnqueueKnowledgeProjection(tx)
}

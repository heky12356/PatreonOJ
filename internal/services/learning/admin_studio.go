package learning

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"patreonoj/internal/models"
)

// UnmappedTagItem 描述全库尚未归入已审核知识地图的高频题目标签及智能推荐归并目标
type UnmappedTagItem struct {
	Tag                  string   `json:"tag"`
	Normalized           string   `json:"normalized"`
	QuestionCount        int      `json:"question_count"`
	PublishedCount       int      `json:"published_count"`
	IsMetaTag            bool     `json:"is_meta_tag"`
	SampleQuestions      []string `json:"sample_questions"`
	SuggestedConceptID   *uint    `json:"suggested_concept_id,omitempty"`
	SuggestedConceptName string   `json:"suggested_concept_name,omitempty"`
}

// UnmappedTagListResult 汇总未归类高频标签雷达扫描结果
type UnmappedTagListResult struct {
	Items []UnmappedTagItem `json:"items"`
	Total int               `json:"total"`
}

// ResolveUnmappedTagAction 表示单条未归类标签的归并或晋升指令
type ResolveUnmappedTagAction struct {
	Tag             string `json:"tag"`
	Action          string `json:"action"` // "alias"（合并为已有概念别名）或 "promote"（晋升为新知识节点）
	TargetConceptID uint   `json:"target_concept_id"`
	Kind            string `json:"kind"`
	ParentIDs       []uint `json:"parent_ids"`
	PrerequisiteIDs []uint `json:"prerequisite_ids"`
}

// ResolveUnmappedTagsInput 封装批量归并或晋升未归类标签的请求
type ResolveUnmappedTagsInput struct {
	Items []ResolveUnmappedTagAction `json:"items"`
}

// ResolveUnmappedTagsResult 返回批量处理标签后的命中统计
type ResolveUnmappedTagsResult struct {
	ResolvedTags      int `json:"resolved_tags"`
	AffectedQuestions int `json:"affected_questions"`
}

// CoordinateInboxConceptItem 表示收件箱单题已关联的概念摘要
type CoordinateInboxConceptItem struct {
	ConceptID uint    `json:"concept_id"`
	Name      string  `json:"name"`
	Role      string  `json:"role"`
	Weight    float64 `json:"weight"`
	Source    string  `json:"source"`
}

// CoordinateInboxItem 表示四维坐标与智能标注收件箱中的单行题目视图
type CoordinateInboxItem struct {
	QuestionPK      int                          `json:"question_pk"`
	QuestionID      string                       `json:"question_id"`
	Title           string                       `json:"title"`
	Difficulty      string                       `json:"difficulty"`
	Status          string                       `json:"status"`
	Tags            string                       `json:"tags"`
	Stage           int                          `json:"stage"`
	StageLabel      string                       `json:"stage_label"`
	PriorDifficulty float64                      `json:"prior_difficulty"`
	Purity          float64                      `json:"purity"`
	DetectedSignals string                       `json:"detected_signals"`
	ReviewNeeded    bool                         `json:"review_needed"`
	IsManual        bool                         `json:"is_manual"`
	HasSolution     bool                         `json:"has_solution"`
	Concepts        []CoordinateInboxConceptItem `json:"concepts"`
}

// CoordinateInboxPage 返回收件箱分页列表
type CoordinateInboxPage struct {
	Items    []CoordinateInboxItem `json:"items"`
	Total    int64                 `json:"total"`
	Page     int                   `json:"page"`
	PageSize int                   `json:"page_size"`
}

// ConfirmCoordinateItem 表示教研批量确认单题概念与教学阶梯的指令
type ConfirmCoordinateItem struct {
	QuestionPK int    `json:"question_pk"`
	ConceptIDs []uint `json:"concept_ids"`
	Stage      int    `json:"stage"`
}

// ConfirmCoordinateInput 封装批量确认四维坐标请求
type ConfirmCoordinateInput struct {
	Items []ConfirmCoordinateItem `json:"items"`
}

var reContestMetaTag = regexp.MustCompile(`(?i)^(20[0-3]\d([年届])?|第.+届|蓝桥杯|省赛|国赛|决赛|初赛|真题|模拟赛|练习赛|热身赛|(c\+\+|cpp|c/c\+\+|java|python|py)\s*([abc]组|大学[abc]组|研究生组|高职组)?|[abc]组|研究生组|大学[abc]组|高职组|职业院校组|青少年组|lanqiao|icpc|ccpc|noip|csp(-[js])?|leetcode|洛谷)$`)

// UnmappedTags 扫描全库题目的原始标签，发现尚未映射到已审核知识概念的高频标签并给出同义归并建议
func (s *LearningService) UnmappedTags() (*UnmappedTagListResult, error) {
	matcher, err := models.LoadCatalogMatcher(s.db)
	if err != nil {
		return nil, err
	}
	var questions []models.Question
	if err := s.db.Select("id, question_id, title, tags, status").Order("id DESC").Find(&questions).Error; err != nil {
		return nil, err
	}

	type aggTag struct {
		display   string
		norm      string
		total     int
		published int
		isMeta    bool
		samples   []string
	}
	aggMap := map[string]*aggTag{}

	for _, q := range questions {
		if strings.TrimSpace(q.Tags) == "" {
			continue
		}
		seenInQ := map[string]bool{}
		for _, part := range strings.FieldsFunc(q.Tags, func(r rune) bool {
			return strings.ContainsRune(",，;；|、\n\r\\", r)
		}) {
			disp := strings.TrimSpace(part)
			norm := models.NormalizeSkill(disp)
			if norm == "" || len([]rune(norm)) > 128 || seenInQ[norm] {
				continue
			}
			seenInQ[norm] = true
			if _, matched := matcher.Lookup(norm); matched {
				continue
			}
			item, ok := aggMap[norm]
			if !ok {
				item = &aggTag{
					display: disp,
					norm:    norm,
					isMeta:  isContestMetaLabel(norm),
				}
				aggMap[norm] = item
			}
			item.total++
			if q.Status == "published" {
				item.published++
			}
			if len(item.samples) < 3 {
				label := strings.TrimSpace(q.QuestionId + " " + q.Title)
				item.samples = append(item.samples, label)
			}
		}
	}

	// 准备概念列表用于子串/包含启发式推荐归并目标
	concepts := make([]models.KnowledgeConcept, 0, len(matcher.ByID))
	for _, c := range matcher.ByID {
		concepts = append(concepts, c)
	}
	sort.Slice(concepts, func(i, j int) bool { return concepts[i].ID < concepts[j].ID })

	items := make([]UnmappedTagItem, 0, len(aggMap))
	for _, ag := range aggMap {
		row := UnmappedTagItem{
			Tag:             ag.display,
			Normalized:      ag.norm,
			QuestionCount:   ag.total,
			PublishedCount:  ag.published,
			IsMetaTag:       ag.isMeta,
			SampleQuestions: ag.samples,
		}
		if !ag.isMeta {
			if sug := suggestTargetConcept(ag.norm, concepts, matcher); sug != nil {
				cid := sug.ID
				row.SuggestedConceptID = &cid
				row.SuggestedConceptName = sug.Name
			}
		}
		items = append(items, row)
	}

	// 算法标签排在前，赛事年份元标签排在后；同类内按覆盖题数降序
	sort.Slice(items, func(i, j int) bool {
		if items[i].IsMetaTag != items[j].IsMetaTag {
			return !items[i].IsMetaTag
		}
		if items[i].QuestionCount != items[j].QuestionCount {
			return items[i].QuestionCount > items[j].QuestionCount
		}
		return items[i].Normalized < items[j].Normalized
	})

	return &UnmappedTagListResult{
		Items: items,
		Total: len(items),
	}, nil
}

func isContestMetaLabel(norm string) bool {
	if reContestMetaTag.MatchString(norm) {
		return true
	}
	for _, kw := range []string{
		"蓝桥", "省赛", "国赛", "总决赛", "选拔赛", "研究生组", "大学a组", "大学b组", "大学c组",
		"c++a组", "c++b组", "c++c组", "javaa组", "javab组", "javac组",
		"pythona组", "pythonb组", "pythonc组", "c++", "java组", "python组",
	} {
		if strings.Contains(norm, kw) {
			return true
		}
	}
	return false
}

// suggestTargetConcept 基于常见算法同义词根与子串包含关系为未归类标签智能推荐已有概念
func suggestTargetConcept(norm string, concepts []models.KnowledgeConcept, matcher *models.CatalogMatcher) *models.KnowledgeConcept {
	synonymHints := map[string][]string{
		"尺取":   {"two-pointers", "双指针"},
		"双指针":  {"two-pointers", "双指针"},
		"滑窗":   {"sliding-window", "滑动窗口"},
		"快幂":   {"modular-power", "模快速幂"},
		"快速幂":  {"modular-power", "模快速幂"},
		"状压":   {"状态压缩"},
		"记忆化":  {"dp", "动态规划"},
		"动规":   {"dp", "动态规划"},
		"深搜":   {"dfs", "DFS"},
		"广搜":   {"bfs", "BFS"},
		"宽搜":   {"bfs", "BFS"},
		"暴搜":   {"search", "搜索"},
		"质数":   {"sieve", "素数筛"},
		"素数":   {"sieve", "素数筛"},
		"最大公因": {"gcd", "欧几里得算法"},
		"最大公约": {"gcd", "欧几里得算法"},
		"优先队列": {"heap", "堆"},
		"前缀树":  {"trie", "字典树"},
		"哈希":   {"hash-table", "哈希表"},
		"二分":   {"binary-search", "二分查找"},
		"背包":   {"knapsack", "背包问题"},
		"最短路":  {"shortest-path", "最短路径"},
		"生成树":  {"spanning-tree", "最小生成树"},
	}
	for kw, targets := range synonymHints {
		if strings.Contains(norm, kw) {
			if c, ok := matcher.Lookup(targets...); ok {
				copyC := c
				return &copyC
			}
		}
	}
	for _, c := range concepts {
		cNorm := models.NormalizeSkill(c.Name)
		if len([]rune(cNorm)) >= 2 && (strings.Contains(norm, cNorm) || (len([]rune(norm)) >= 2 && strings.Contains(cNorm, norm))) {
			copyC := c
			return &copyC
		}
	}
	return nil
}

// ResolveUnmappedTags 批量将未归类标签合并为已有概念别名或晋升为新知识节点，并自动回填关联题目与四维坐标
func (s *LearningService) ResolveUnmappedTags(input ResolveUnmappedTagsInput) (*ResolveUnmappedTagsResult, error) {
	if len(input.Items) == 0 {
		return nil, fmt.Errorf("%w: 请至少选择一项待处理标签", ErrConceptInput)
	}
	conceptMu.Lock()
	defer conceptMu.Unlock()

	resolvedCount := 0
	affectedSet := map[int]bool{}

	err := s.db.Transaction(func(tx *gorm.DB) error {
		var catalog []models.KnowledgeConcept
		if err := tx.Order("id ASC").Find(&catalog).Error; err != nil {
			return err
		}
		targetNormTags := map[string]uint{}

		for _, act := range input.Items {
			rawTag := strings.TrimSpace(act.Tag)
			normTag := models.NormalizeSkill(rawTag)
			if normTag == "" || len([]rune(normTag)) > 128 {
				return fmt.Errorf("%w: 标签名称无效", ErrConceptInput)
			}

			switch act.Action {
			case "alias":
				if act.TargetConceptID == 0 {
					return fmt.Errorf("%w: 合并别名必须指定目标概念", ErrConceptInput)
				}
				var target models.KnowledgeConcept
				if err := tx.Where("id = ? AND review_status = 'approved'", act.TargetConceptID).First(&target).Error; err != nil {
					return err
				}
				var other models.KnowledgeConcept
				if err := tx.Where("`key` = ? AND id <> ?", normTag, target.ID).Limit(1).Find(&other).Error; err != nil {
					return err
				}
				if other.ID != 0 {
					return fmt.Errorf("%w: 标签“%s”已对应其他概念主键", ErrConceptInput, rawTag)
				}
				aliasRow := models.KnowledgeConceptAlias{ConceptID: target.ID, Name: normTag}
				if err := tx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "name"}},
					DoUpdates: clause.AssignmentColumns([]string{"concept_id"}),
				}).Create(&aliasRow).Error; err != nil {
					return err
				}
				targetNormTags[normTag] = target.ID
				resolvedCount++

			case "promote":
				kind := strings.TrimSpace(act.Kind)
				if kind == "" {
					kind = "skill"
				}
				if kind != "domain" && kind != "family" && kind != "skill" {
					return ErrConceptInput
				}
				c, err := models.ResolveConcept(tx, rawTag)
				if err != nil {
					return err
				}
				c.Name = rawTag
				c.Kind = kind
				c.ReviewStatus = "approved"
				if err := tx.Save(&c).Error; err != nil {
					return err
				}
				// 更新本地目录快照以供上级与先修边环检测使用
				updatedInCat := false
				for idx := range catalog {
					if catalog[idx].ID == c.ID {
						catalog[idx] = c
						updatedInCat = true
						break
					}
				}
				if !updatedInCat {
					catalog = append(catalog, c)
				}
				if len(act.ParentIDs) > 0 {
					if err := replaceParents(tx, c.ID, models.IDSelection(act.ParentIDs), catalog); err != nil {
						return err
					}
				}
				if len(act.PrerequisiteIDs) > 0 {
					if err := replacePrerequisites(tx, c.ID, models.IDSelection(act.PrerequisiteIDs), catalog); err != nil {
						return err
					}
				}
				targetNormTags[normTag] = c.ID
				resolvedCount++

			default:
				return fmt.Errorf("%w: 不支持的操作类型 %s", ErrConceptInput, act.Action)
			}
		}

		// 扫描所有包含这些标签的题目并立刻挂载概念与刷新四维坐标（即使导入时设为 ManualConcepts 且此前为空，也自动补充该标签关联）
		var questions []models.Question
		if err := tx.Find(&questions).Error; err != nil {
			return err
		}
		var refs []models.QuestionReference
		_ = tx.Find(&refs).Error
		refByQ := map[int]*models.QuestionReference{}
		for i := range refs {
			r := refs[i]
			refByQ[r.QuestionID] = &r
		}

		for _, q := range questions {
			qTags := models.QuestionTags(q.Tags)
			matchedConceptIDs := []uint{}
			for _, qt := range qTags {
				if cid, ok := targetNormTags[qt]; ok {
					matchedConceptIDs = append(matchedConceptIDs, cid)
				}
			}
			if len(matchedConceptIDs) == 0 {
				continue
			}
			affectedSet[q.Id] = true
			if !q.ManualConcepts {
				if err := models.SyncQuestionConcepts(tx, q); err != nil {
					return err
				}
			} else {
				for _, cid := range matchedConceptIDs {
					link := models.QuestionConcept{
						QuestionID:   q.Id,
						ConceptID:    cid,
						Role:         "practice",
						Weight:       1,
						Source:       "tag",
						Confidence:   1,
						ReviewStatus: "approved",
					}
					if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&link).Error; err != nil {
						return err
					}
				}
			}
			if _, err := models.SyncQuestionCoordinate(tx, q, refByQ[q.Id]); err != nil {
				return err
			}
		}
		return models.EnqueueKnowledgeProjection(tx)
	})

	if err == nil {
		InvalidateAllSnapshots()
	}
	return &ResolveUnmappedTagsResult{
		ResolvedTags:      resolvedCount,
		AffectedQuestions: len(affectedSet),
	}, err
}

// RebuildCoordinates 触发全库题面与参考标程四维知识坐标批量重算并刷新内存快照
func (s *LearningService) RebuildCoordinates() (*models.CoordinateRebuildSummary, error) {
	summary, err := models.RebuildAllQuestionCoordinates(s.db)
	if err == nil {
		InvalidateAllSnapshots()
	}
	return summary, err
}

// EnsureInitialCoordinates 启动时幂等初始化全库历史题目的四维坐标
func EnsureInitialCoordinates(db *gorm.DB) error {
	return models.EnsureInitialCoordinates(db)
}

// CoordinateInbox 分页查询四维坐标与智能标注收件箱，展示中文概念名称与可解释识别依据
func (s *LearningService) CoordinateInbox(page, size int, filter, query string) (*CoordinateInboxPage, error) {
	page = max(1, page)
	size = min(100, max(1, size))
	query = strings.TrimSpace(query)

	base := s.db.Table("question q").
		Joins("LEFT JOIN question_coordinate qco ON qco.question_id = q.id")

	if filter == "review_needed" {
		base = base.Where("COALESCE(qco.review_needed, 1) = 1")
	}
	if query != "" {
		like := "%" + query + "%"
		base = base.Where("q.question_id LIKE ? OR q.title LIKE ? OR q.tags LIKE ?", like, like, like)
	}

	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, err
	}

	type inboxScanRow struct {
		ID              int     `gorm:"column:id"`
		QuestionID      string  `gorm:"column:question_id"`
		Title           string  `gorm:"column:title"`
		Difficulty      string  `gorm:"column:difficulty"`
		Status          string  `gorm:"column:status"`
		Tags            string  `gorm:"column:tags"`
		IsManual        bool    `gorm:"column:manual_concepts"`
		Stage           int     `gorm:"column:stage"`
		PriorDifficulty float64 `gorm:"column:prior_difficulty"`
		Purity          float64 `gorm:"column:purity"`
		DetectedSignals string  `gorm:"column:detected_signals"`
		ReviewNeeded    bool    `gorm:"column:review_needed"`
	}

	var rows []inboxScanRow
	err := base.Select("q.id, q.question_id, q.title, q.difficulty, q.status, q.tags, q.manual_concepts, COALESCE(qco.stage, 1) AS stage, COALESCE(qco.prior_difficulty, 0.48) AS prior_difficulty, COALESCE(qco.purity, 1.0) AS purity, COALESCE(qco.detected_signals, '待扫描坐标') AS detected_signals, COALESCE(qco.review_needed, 1) AS review_needed").
		Order("COALESCE(qco.review_needed, 1) DESC, q.id DESC").
		Offset((page - 1) * size).
		Limit(size).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	qPKs := make([]int, 0, len(rows))
	for _, r := range rows {
		qPKs = append(qPKs, r.ID)
	}

	// 批量查询当前页题目的已关联概念中文名称与标程存在性
	conceptsByQ := map[int][]CoordinateInboxConceptItem{}
	hasSolByQ := map[int]bool{}
	if len(qPKs) > 0 {
		type qConceptRow struct {
			QuestionID int     `gorm:"column:question_id"`
			ConceptID  uint    `gorm:"column:concept_id"`
			Name       string  `gorm:"column:name"`
			Role       string  `gorm:"column:role"`
			Weight     float64 `gorm:"column:weight"`
			Source     string  `gorm:"column:source"`
		}
		var cRows []qConceptRow
		_ = s.db.Table("question_concept qc").
			Select("qc.question_id, qc.concept_id, kc.name, qc.role, qc.weight, qc.source").
			Joins("JOIN knowledge_concept kc ON kc.id = qc.concept_id").
			Where("qc.question_id IN ? AND qc.review_status = 'approved' AND kc.review_status = 'approved'", qPKs).
			Order("qc.role ASC, qc.weight DESC, qc.concept_id ASC").
			Scan(&cRows).Error
		for _, cr := range cRows {
			conceptsByQ[cr.QuestionID] = append(conceptsByQ[cr.QuestionID], CoordinateInboxConceptItem{
				ConceptID: cr.ConceptID,
				Name:      cr.Name,
				Role:      cr.Role,
				Weight:    cr.Weight,
				Source:    cr.Source,
			})
		}

		var solQPKs []int
		_ = s.db.Model(&models.QuestionReference{}).
			Where("question_id IN ? AND COALESCE(solution_code, '') <> ''", qPKs).
			Pluck("question_id", &solQPKs).Error
		for _, pk := range solQPKs {
			hasSolByQ[pk] = true
		}
	}

	items := make([]CoordinateInboxItem, len(rows))
	for i, r := range rows {
		st := r.Stage
		if st < 1 || st > 3 {
			st = 1
		}
		cs := conceptsByQ[r.ID]
		if cs == nil {
			cs = []CoordinateInboxConceptItem{}
		}
		items[i] = CoordinateInboxItem{
			QuestionPK:      r.ID,
			QuestionID:      r.QuestionID,
			Title:           r.Title,
			Difficulty:      r.Difficulty,
			Status:          r.Status,
			Tags:            r.Tags,
			Stage:           st,
			StageLabel:      models.StageLabel(st),
			PriorDifficulty: r.PriorDifficulty,
			Purity:          r.Purity,
			DetectedSignals: r.DetectedSignals,
			ReviewNeeded:    r.ReviewNeeded,
			IsManual:        r.IsManual,
			HasSolution:     hasSolByQ[r.ID],
			Concepts:        cs,
		}
	}

	return &CoordinateInboxPage{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: size,
	}, nil
}

// ConfirmCoordinateInbox 批量确认或微调题目的标准概念与教学阶梯，并清除待审核标记
func (s *LearningService) ConfirmCoordinateInbox(input ConfirmCoordinateInput) (int, error) {
	if len(input.Items) == 0 {
		return 0, fmt.Errorf("%w: 请至少提供一道待确认题目", ErrConceptInput)
	}
	confirmed := 0
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var approved []models.KnowledgeConcept
		if err := tx.Where("review_status = 'approved'").Find(&approved).Error; err != nil {
			return err
		}
		validConcept := map[uint]bool{}
		for _, c := range approved {
			validConcept[c.ID] = true
		}

		for _, item := range input.Items {
			if item.QuestionPK <= 0 {
				return ErrConceptInput
			}
			stage := item.Stage
			if stage < 1 || stage > 3 {
				stage = 2
			}
			var q models.Question
			if err := tx.First(&q, item.QuestionPK).Error; err != nil {
				return err
			}

			// 去重并校验概念 ID 合法性
			seenCID := map[uint]bool{}
			cleanIDs := make([]uint, 0, len(item.ConceptIDs))
			for _, cid := range item.ConceptIDs {
				if !validConcept[cid] {
					return fmt.Errorf("%w: 概念 ID %d 不存在或未审核通过", ErrConceptInput, cid)
				}
				if !seenCID[cid] {
					seenCID[cid] = true
					cleanIDs = append(cleanIDs, cid)
				}
			}

			// 锁定为教研人工确认状态并替换主练习概念
			if err := tx.Model(&q).Update("manual_concepts", true).Error; err != nil {
				return err
			}
			if len(cleanIDs) == 0 {
				if err := tx.Where("question_id = ?", q.Id).Delete(&models.QuestionConcept{}).Error; err != nil {
					return err
				}
			} else {
				if err := tx.Where("question_id = ? AND concept_id NOT IN ?", q.Id, cleanIDs).Delete(&models.QuestionConcept{}).Error; err != nil {
					return err
				}
				for _, cid := range cleanIDs {
					link := models.QuestionConcept{
						QuestionID:   q.Id,
						ConceptID:    cid,
						Role:         "practice",
						Weight:       1,
						Source:       "manual",
						Confidence:   1,
						ReviewStatus: "approved",
						Stage:        stage,
					}
					if err := tx.Clauses(clause.OnConflict{
						Columns:   []clause.Column{{Name: "question_id"}, {Name: "concept_id"}},
						DoUpdates: clause.AssignmentColumns([]string{"role", "weight", "source", "confidence", "review_status", "stage"}),
					}).Create(&link).Error; err != nil {
						return err
					}
				}
			}

			var coord models.QuestionCoordinate
			_ = tx.Where("question_id = ?", q.Id).Limit(1).Find(&coord).Error
			if coord.QuestionID == 0 {
				matcher, _ := models.LoadCatalogMatcher(tx)
				var links []models.QuestionConcept
				_ = tx.Where("question_id = ?", q.Id).Find(&links).Error
				q.ManualConcepts = true
				coord = models.AnalyzeQuestionCoordinate(q, nil, links, matcher).Coordinate
			}
			coord.QuestionID = q.Id
			coord.Stage = stage
			coord.ReviewNeeded = false
			coord.UpdatedAt = time.Now()
			if !strings.Contains(coord.DetectedSignals, "教研已确认") {
				if strings.TrimSpace(coord.DetectedSignals) == "" || coord.DetectedSignals == "待补充算法特征" {
					coord.DetectedSignals = "教研已确认"
				} else {
					coord.DetectedSignals = "教研已确认；" + coord.DetectedSignals
				}
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "question_id"}},
				DoUpdates: clause.AssignmentColumns([]string{
					"stage", "prior_difficulty", "purity", "fingerprint_json",
					"detected_signals", "review_needed", "updated_at",
				}),
			}).Create(&coord).Error; err != nil {
				return err
			}
			confirmed++
		}
		return models.EnqueueKnowledgeProjection(tx)
	})
	if err == nil {
		InvalidateAllSnapshots()
	}
	return confirmed, err
}

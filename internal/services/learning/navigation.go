package learning

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"patreonoj/internal/models"
)

// NavigationConceptBrief 描述当前题目关联的知识点及其角色与用户当前有效掌握度
type NavigationConceptBrief struct {
	ID               uint     `json:"id"`
	Key              string   `json:"key"`
	Name             string   `json:"name"`
	Role             string   `json:"role"`
	Weight           float64  `json:"weight"`
	EffectiveMastery *float64 `json:"effective_mastery,omitempty"`
}

// NavigationQuestionItem 表示由四维坐标虚拟路由生成的单道引导题目卡片
type NavigationQuestionItem struct {
	ID           int      `json:"id"`
	QuestionID   string   `json:"question_id"`
	Title        string   `json:"title"`
	Difficulty   string   `json:"difficulty"`
	Stage        int      `json:"stage"`
	StageLabel   string   `json:"stage_label"`
	Solved       *bool    `json:"solved,omitempty"`
	Similarity   float64  `json:"similarity,omitempty"`
	ConceptNames []string `json:"concept_names,omitempty"`
	Reason       string   `json:"reason"`
}

// QuestionNavigationResult 返回单题「卡壳垫脚石 / 同级相似变式 / 通关进阶挑战」三维题间动态引导结果
type QuestionNavigationResult struct {
	QuestionPK           int                      `json:"question_pk"`
	QuestionID           string                   `json:"question_id"`
	Stage                int                      `json:"stage"`
	StageLabel           string                   `json:"stage_label"`
	CalibratedDifficulty float64                  `json:"calibrated_difficulty"`
	Signals              string                   `json:"signals,omitempty"`
	Concepts             []NavigationConceptBrief `json:"concepts"`
	RecommendedMode      string                   `json:"recommended_mode"`
	SteppingStones       []NavigationQuestionItem `json:"stepping_stones"`
	SimilarVariants      []NavigationQuestionItem `json:"similar_variants"`
	NextChallenges       []NavigationQuestionItem `json:"next_challenges"`
}

// QuestionNavigation 基于内存拓扑快照与四维知识坐标实时生成「题目 → 题目」动态引导链（新题入库零孤岛即刻可路由）
func (s *LearningService) QuestionNavigation(idOrKey string, userUUID string, limit int) (*QuestionNavigationResult, error) {
	if limit <= 0 {
		limit = 4
	}
	if limit > 10 {
		limit = 10
	}

	snap, err := s.loadTopologySnapshot()
	if err != nil {
		return nil, err
	}
	prog, err := s.loadUserProgress(snap, userUUID)
	if err != nil {
		return nil, err
	}

	// 1. 定位当前题目（支持数字物理主键或唯一已发布业务题号）
	var targetQ models.Question
	idOrKey = strings.TrimSpace(idOrKey)
	if pk, parseErr := strconv.Atoi(idOrKey); parseErr == nil && pk > 0 {
		if err := s.visibleQuestions().Where("id = ?", pk).First(&targetQ).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrLearningQuestionNotFound
			}
			return nil, err
		}
	} else {
		if err := s.uniqueVisibleQuestions().Where("question_id = ?", idOrKey).First(&targetQ).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrLearningQuestionNotFound
			}
			return nil, err
		}
	}

	// 2. 获取本题的四维坐标与概念关联（优先直接走内存快照，若未入快照则即时提取）
	var curCompact CompactQuestion
	inSnap := false
	if dIdx, ok := snap.QuestionDenseByPK[targetQ.Id]; ok {
		curCompact = snap.Questions[dIdx]
		inSnap = true
	}

	var rawLinks []models.QuestionConcept
	if err := s.db.Where("question_id = ? AND review_status = 'approved' AND source IN ('manual','tag','auto_tag','code_ast')", targetQ.Id).
		Order("role ASC, weight DESC, concept_id ASC").Find(&rawLinks).Error; err != nil {
		return nil, err
	}

	now := time.Now()
	conceptBriefs := make([]NavigationConceptBrief, 0, len(rawLinks))
	primaryConceptIDs := make([]uint, 0, len(rawLinks))
	requiresConceptIDs := make([]uint, 0, len(rawLinks))

	for _, l := range rawLinks {
		nIdx, ok := snap.NodeIndexByID[l.ConceptID]
		if !ok {
			continue
		}
		cEntry := snap.Nodes[nIdx]
		brief := NavigationConceptBrief{
			ID:     cEntry.Concept.ID,
			Key:    cEntry.Concept.Key,
			Name:   cEntry.Concept.Name,
			Role:   l.Role,
			Weight: l.Weight,
		}
		if prog != nil {
			eff := EffectiveMastery(prog.SkillStates[cEntry.Concept.ID], now)
			if eff == 0 && hasAnySolvedInConcept(cEntry, prog) {
				eff = 0.25
			}
			brief.EffectiveMastery = &eff
		}
		conceptBriefs = append(conceptBriefs, brief)
		if l.Role == "requires" {
			requiresConceptIDs = append(requiresConceptIDs, cEntry.Concept.ID)
		} else {
			primaryConceptIDs = append(primaryConceptIDs, cEntry.Concept.ID)
		}
	}

	if !inSnap {
		// 针对刚发布尚未归类或草稿状态题目，即时加载或计算四维坐标
		var coord models.QuestionCoordinate
		sqlDB, _ := s.db.DB()
		if !models.IsMissingCoordTable(sqlDB) {
			_ = s.db.Where("question_id = ?", targetQ.Id).Limit(1).Find(&coord).Error
		}
		if coord.QuestionID == 0 {
			matcher, _ := models.LoadCatalogMatcher(s.db)
			analyzed := models.AnalyzeQuestionCoordinate(targetQ, nil, rawLinks, matcher)
			coord = analyzed.Coordinate
		}
		var fp map[string]float64
		if coord.FingerprintJSON != "" {
			_ = json.Unmarshal([]byte(coord.FingerprintJSON), &fp)
		}
		stage := coord.Stage
		if stage < 1 || stage > 3 {
			stage = 1
		}
		curCompact = CompactQuestion{
			DenseIdx:             -1,
			ID:                   targetQ.Id,
			QuestionID:           targetQ.QuestionId,
			Title:                targetQ.Title,
			Difficulty:           targetQ.Difficulty,
			Stage:                stage,
			StageLabel:           models.StageLabel(stage),
			PriorDifficulty:      coord.PriorDifficulty,
			CalibratedDifficulty: coord.PriorDifficulty,
			Purity:               coord.Purity,
			PrimaryConceptIDs:    primaryConceptIDs,
			RequiresConceptIDs:   requiresConceptIDs,
			Signals:              coord.DetectedSignals,
			Fingerprint:          fp,
		}
	}

	isSolved := func(qpk int, denseIdx int) (*bool, bool) {
		if prog == nil {
			return nil, false
		}
		solved := false
		if denseIdx >= 0 {
			solved = hasBit(prog.SolvedBits, denseIdx)
		} else {
			solved = prog.SolvedPKSet[qpk]
		}
		return &solved, solved
	}

	toNavItem := func(cq CompactQuestion, sim float64, reason string) NavigationQuestionItem {
		solvedPtr, _ := isSolved(cq.ID, cq.DenseIdx)
		return NavigationQuestionItem{
			ID:           cq.ID,
			QuestionID:   cq.QuestionID,
			Title:        cq.Title,
			Difficulty:   cq.Difficulty,
			Stage:        cq.Stage,
			StageLabel:   cq.StageLabel,
			Solved:       solvedPtr,
			Similarity:   math.Round(sim*100) / 100,
			ConceptNames: cq.ConceptNames,
			Reason:       reason,
		}
	}

	// 读取人工审核置顶的物理题目边（作为最高优先级教研特权覆写层）
	var manualEdges []models.QuestionRelationEdge
	if strings.TrimSpace(targetQ.QuestionId) != "" {
		_ = s.db.Where("source = 'manual' AND review_status = 'approved' AND (from_question_id = ? OR to_question_id = ?)",
			targetQ.QuestionId, targetQ.QuestionId).Order("id DESC").Limit(20).Find(&manualEdges).Error
	}

	// 构建当前题的主概念集合，用于跨概念导航时排除当前题已拥有的主概念
	primarySet := make(map[uint]bool, len(curCompact.PrimaryConceptIDs))
	for _, cid := range curCompact.PrimaryConceptIDs {
		primarySet[cid] = true
	}

	// 判断候选题目是否与当前题共享至少一个主概念
	hasSharedPrimary := func(cq CompactQuestion) bool {
		for _, cid := range cq.PrimaryConceptIDs {
			if primarySet[cid] {
				return true
			}
		}
		return false
	}

	// 判断候选题目是否包含当前题尚未涉及的新主概念（用于识别综合迁移与融合桥接题）
	hasUnseenPrimary := func(cq CompactQuestion) bool {
		for _, cid := range cq.PrimaryConceptIDs {
			if !primarySet[cid] {
				return true
			}
		}
		return false
	}

	// 全局跨三栏互斥去重集合：同一道题目绝不能同时出现在两个或三个导航页签中
	usedGlobal := map[int]bool{targetQ.Id: true}

	stepping := make([]NavigationQuestionItem, 0, limit)
	variants := make([]NavigationQuestionItem, 0, limit)
	challenges := make([]NavigationQuestionItem, 0, limit)

	appendStepping := func(cq CompactQuestion, reason string) bool {
		if len(stepping) >= limit || usedGlobal[cq.ID] {
			return false
		}
		if _, solved := isSolved(cq.ID, cq.DenseIdx); solved {
			return false
		}
		usedGlobal[cq.ID] = true
		stepping = append(stepping, toNavItem(cq, 0, reason))
		return true
	}

	appendVariant := func(cq CompactQuestion, sim float64, reason string) bool {
		if len(variants) >= limit || usedGlobal[cq.ID] {
			return false
		}
		if _, solved := isSolved(cq.ID, cq.DenseIdx); solved {
			return false
		}
		usedGlobal[cq.ID] = true
		variants = append(variants, toNavItem(cq, sim, reason))
		return true
	}

	appendChallenge := func(cq CompactQuestion, reason string) bool {
		if len(challenges) >= limit || usedGlobal[cq.ID] {
			return false
		}
		if _, solved := isSolved(cq.ID, cq.DenseIdx); solved {
			return false
		}
		usedGlobal[cq.ID] = true
		challenges = append(challenges, toNavItem(cq, 0, reason))
		return true
	}

	// ==================== 0. 人工审核物理边优先置顶（全局互斥） ====================
	for _, me := range manualEdges {
		if me.ToQuestionID == targetQ.QuestionId && me.EffectiveType() == models.QuestionRelationEdgeTypePrerequisite {
			if dIdx, ok := snap.QuestionDenseByQID[me.FromQuestionID]; ok {
				appendStepping(snap.Questions[dIdx], "教研精选前置过渡题，建议先完成本题打牢基础")
			}
		}
	}
	for _, me := range manualEdges {
		if me.EdgeType == models.QuestionRelationEdgeTypeSimilar {
			otherQID := me.ToQuestionID
			if otherQID == targetQ.QuestionId {
				otherQID = me.FromQuestionID
			}
			if dIdx, ok := snap.QuestionDenseByQID[otherQID]; ok {
				appendVariant(snap.Questions[dIdx], 1.0, "教研精选同套路孪生变式题，趁热打铁强化迁移")
			}
		}
	}
	for _, me := range manualEdges {
		if me.FromQuestionID == targetQ.QuestionId && me.EffectiveType() == models.QuestionRelationEdgeTypePrerequisite {
			if dIdx, ok := snap.QuestionDenseByQID[me.ToQuestionID]; ok {
				appendChallenge(snap.Questions[dIdx], "教研精选下一关进阶挑战题")
			}
		}
	}

	// ==================== A. 构建「卡壳垫脚石（stepping_stones）」 ====================
	// A1. 跨概念补短板：收集辅助依赖概念（requires）与主概念的先修概念（排除当前题自身已包含的主概念）
	type gapConcept struct {
		conceptID uint
		name      string
		mastery   float64
		isReq     bool
	}
	var gaps []gapConcept
	seenGap := map[uint]bool{}
	for _, reqID := range curCompact.RequiresConceptIDs {
		if primarySet[reqID] {
			continue
		}
		if idx, ok := snap.NodeIndexByID[reqID]; ok && !seenGap[reqID] {
			seenGap[reqID] = true
			m := 0.0
			if prog != nil {
				m = EffectiveMastery(prog.SkillStates[reqID], now)
			}
			if prog == nil || m < 0.65 {
				gaps = append(gaps, gapConcept{conceptID: reqID, name: snap.Nodes[idx].Concept.Name, mastery: m, isReq: true})
			}
		}
	}
	for _, cid := range curCompact.PrimaryConceptIDs {
		if idx, ok := snap.NodeIndexByID[cid]; ok {
			for _, preID := range snap.Nodes[idx].PrerequisiteIDs {
				// 排除当前题自身已经包含的主概念，避免绕回当前概念抓取同难度题
				if primarySet[preID] {
					continue
				}
				if pIdx, ok2 := snap.NodeIndexByID[preID]; ok2 && !seenGap[preID] {
					seenGap[preID] = true
					m := 0.0
					if prog != nil {
						m = EffectiveMastery(prog.SkillStates[preID], now)
					}
					if prog == nil || m < 0.60 {
						gaps = append(gaps, gapConcept{conceptID: preID, name: snap.Nodes[pIdx].Concept.Name, mastery: m, isReq: false})
					}
				}
			}
		}
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i].mastery < gaps[j].mastery })

	for _, g := range gaps {
		if len(stepping) >= limit {
			break
		}
		cEntry := snap.Nodes[snap.NodeIndexByID[g.conceptID]]
		for _, dIdx := range cEntry.OrderedBranchDense {
			cq := snap.Questions[dIdx]
			if usedGlobal[cq.ID] {
				continue
			}
			if cq.Stage > 2 || cq.CalibratedDifficulty > curCompact.CalibratedDifficulty {
				continue
			}
			// 若候选题同时包含当前题主概念且未严格降阶，保留给相似变式而不作为跨概念垫脚石
			if hasSharedPrimary(cq) && !(cq.Stage < curCompact.Stage || cq.CalibratedDifficulty <= curCompact.CalibratedDifficulty-0.10) {
				continue
			}
			reason := fmt.Sprintf("先退回前置概念「%s」完成%s，扫清本题先修盲区", g.name, cq.StageLabel)
			if g.isReq {
				reason = fmt.Sprintf("本题依赖辅助工具「%s」，建议先通过这道纯净模板题熟悉写法", g.name)
			}
			if appendStepping(cq, reason) {
				break
			}
		}
	}

	// A2. 同概念严格降阶：阶梯更低、难度低至少 0.10，或复合题退回单概念第一阶纯净破冰题
	for _, cid := range curCompact.PrimaryConceptIDs {
		if len(stepping) >= limit {
			break
		}
		idx, ok := snap.NodeIndexByID[cid]
		if !ok {
			continue
		}
		cEntry := snap.Nodes[idx]
		for _, dIdx := range cEntry.OrderedBranchDense {
			cq := snap.Questions[dIdx]
			if usedGlobal[cq.ID] {
				continue
			}
			strictlyEasier := cq.Stage < curCompact.Stage ||
				cq.CalibratedDifficulty <= curCompact.CalibratedDifficulty-0.10 ||
				(curCompact.Purity < 0.90 && cq.Purity >= 0.99 && cq.Stage == 1 && cq.CalibratedDifficulty <= curCompact.CalibratedDifficulty)
			if strictlyEasier {
				appendStepping(cq, fmt.Sprintf("同属「%s」但考点更基础的%s，适合作为攻克本题的垫脚石", cEntry.Concept.Name, cq.StageLabel))
				if len(stepping) >= limit {
					break
				}
			}
		}
	}

	// ==================== B. 构建「通关下一步 · 进阶与融合挑战（next_challenges）」 ====================
	// B1. 同概念严格升阶：阶梯更高或难度高至少 0.08
	for _, cid := range curCompact.PrimaryConceptIDs {
		if len(challenges) >= limit {
			break
		}
		idx, ok := snap.NodeIndexByID[cid]
		if !ok {
			continue
		}
		cEntry := snap.Nodes[idx]
		for _, dIdx := range cEntry.OrderedBranchDense {
			cq := snap.Questions[dIdx]
			if usedGlobal[cq.ID] {
				continue
			}
			if cq.Stage > curCompact.Stage || cq.CalibratedDifficulty >= curCompact.CalibratedDifficulty+0.08 {
				if appendChallenge(cq, fmt.Sprintf("向「%s」更高一阶（%s）爬坡，深化边界与变形处理", cEntry.Concept.Name, cq.StageLabel)) {
					break
				}
			}
		}
	}

	// B2. 位图交集秒级发现「双技能融合桥接真题」：必须包含至少 1 个当前题尚未涉及的其他技能概念
	if len(curCompact.PrimaryConceptIDs) > 0 && len(challenges) < limit {
		curCID := curCompact.PrimaryConceptIDs[0]
		if curIdx, ok := snap.NodeIndexByID[curCID]; ok {
			curBits := snap.Nodes[curIdx].ClosureBits
			curName := snap.Nodes[curIdx].Concept.Name
			for _, otherEntry := range snap.Nodes {
				if len(challenges) >= limit {
					break
				}
				if primarySet[otherEntry.Concept.ID] || otherEntry.Concept.Kind != "skill" || otherEntry.ClosureCount == 0 {
					continue
				}
				if prog != nil {
					st := prog.SkillStates[otherEntry.Concept.ID]
					if st.Mastery < 0.20 && st.SolvedCount == 0 {
						continue
					}
				}
				addedForOther := false
				for w := 0; w < snap.BitWords && !addedForOther; w++ {
					inter := curBits[w] & otherEntry.ClosureBits[w]
					if prog != nil {
						inter &^= prog.SolvedBits[w]
					}
					for inter != 0 {
						bit := bits.TrailingZeros64(inter)
						inter &= inter - 1
						dIdx := (w << 6) + bit
						if dIdx >= len(snap.Questions) {
							continue
						}
						cq := snap.Questions[dIdx]
						if usedGlobal[cq.ID] || !hasUnseenPrimary(cq) {
							continue
						}
						// 要求考察面更综合或难度不低于当前题，避免将更简单的综合题错放到进阶挑战
						moreComprehensive := len(cq.PrimaryConceptIDs) > len(curCompact.PrimaryConceptIDs)
						if !moreComprehensive && cq.CalibratedDifficulty < curCompact.CalibratedDifficulty {
							continue
						}
						if appendChallenge(cq, fmt.Sprintf("双技能融合试炼：综合运用「%s」与「%s」解决实战真题", curName, otherEntry.Concept.Name)) {
							addedForOther = true
							break
						}
					}
				}
			}
		}
	}

	// B3. 沿 PREREQUISITE 先修边解锁当前题未涉及的真正下游新概念破冰题
	for _, cid := range curCompact.PrimaryConceptIDs {
		if len(challenges) >= limit {
			break
		}
		idx, ok := snap.NodeIndexByID[cid]
		if !ok {
			continue
		}
		curName := snap.Nodes[idx].Concept.Name
		for _, depID := range snap.Nodes[idx].DependentIDs {
			if len(challenges) >= limit {
				break
			}
			// 排除当前题自身已经拥有的主概念（如同时拥有「递归」与「DFS」时，不可顺着 递归->DFS 绕回 DFS）
			if primarySet[depID] {
				continue
			}
			depIdx, ok2 := snap.NodeIndexByID[depID]
			if !ok2 {
				continue
			}
			depEntry := snap.Nodes[depIdx]
			for _, dIdx := range depEntry.OrderedBranchDense {
				cq := snap.Questions[dIdx]
				if usedGlobal[cq.ID] {
					continue
				}
				// 下游新概念破冰题也应排除与当前题同主概念且同层同难度的兄弟题
				if hasSharedPrimary(cq) && cq.Stage == curCompact.Stage && math.Abs(cq.CalibratedDifficulty-curCompact.CalibratedDifficulty) < 0.08 {
					continue
				}
				if appendChallenge(cq, fmt.Sprintf("以「%s」为基石，解锁后续高阶技能「%s」的破冰首题", curName, depEntry.Concept.Name)) {
					break
				}
			}
		}
	}

	// ==================== C. 构建「同级巩固 · 孪生变式题（similar_variants）」 ====================
	// 经过严格降阶/升阶边界过滤后，同概念且同 Stage 且难度接近（|Δd| < 0.08）的兄弟题自然保留至此，
	// 结合特征指纹余弦相似度优先选出最贴近当前题训练层级的变式练习
	type simCandidate struct {
		cq    CompactQuestion
		score float64
		sim   float64
	}
	simPool := map[int]simCandidate{}
	for _, cid := range curCompact.PrimaryConceptIDs {
		idx, ok := snap.NodeIndexByID[cid]
		if !ok {
			continue
		}
		for _, dIdx := range snap.Nodes[idx].OrderedBranchDense {
			cq := snap.Questions[dIdx]
			if usedGlobal[cq.ID] {
				continue
			}
			if _, solved := isSolved(cq.ID, cq.DenseIdx); solved {
				continue
			}
			if _, exists := simPool[cq.ID]; exists {
				continue
			}
			diffGap := math.Abs(cq.CalibratedDifficulty - curCompact.CalibratedDifficulty)
			if diffGap > 0.25 && cq.Stage != curCompact.Stage {
				continue
			}
			if diffGap > 0.32 {
				continue
			}
			cos := sparseCosine(curCompact.Fingerprint, cq.Fingerprint)
			closeness := math.Exp(-(diffGap * diffGap) / 0.04)
			stageBonus := 0.0
			if cq.Stage == curCompact.Stage {
				stageBonus = 0.10
			}
			score := 0.60*cos + 0.30*closeness + stageBonus
			simPool[cq.ID] = simCandidate{cq: cq, score: score, sim: cos}
		}
	}
	simList := make([]simCandidate, 0, len(simPool))
	for _, cand := range simPool {
		simList = append(simList, cand)
	}
	sort.Slice(simList, func(i, j int) bool {
		if math.Abs(simList[i].score-simList[j].score) > 1e-6 {
			return simList[i].score > simList[j].score
		}
		return simList[i].cq.ID < simList[j].cq.ID
	})

	for _, cand := range simList {
		if len(variants) >= limit {
			break
		}
		pct := int(math.Round(math.Max(0.55, cand.sim) * 100))
		reason := fmt.Sprintf("考点与模型特征高度相近（匹配度 %d%%）的同层变式练习", pct)
		appendVariant(cand.cq, cand.sim, reason)
	}

	// 3. 智能判定当前用户最应该默认展开的导航页签 recommended_mode
	recMode := "similar_variants"
	_, curSolved := isSolved(targetQ.Id, curCompact.DenseIdx)
	if curSolved {
		if len(challenges) > 0 {
			recMode = "next_challenges"
		}
	} else if prog != nil {
		// 检查用户在本题是否多次提交未通过，或是否存在明显先修缺口
		var failedAttempts int64
		_ = s.db.Model(&models.Submission{}).
			Where("user_id = ? AND question_id = ? AND status = 'completed' AND verdict <> 'AC'", strings.TrimSpace(userUUID), targetQ.Id).
			Count(&failedAttempts).Error
		if (failedAttempts >= 2 || len(gaps) > 0) && len(stepping) > 0 {
			recMode = "stepping_stones"
		}
	}
	// 若默认页签恰好无候选题目，自动切到有数据的页签避免空白
	if recMode == "similar_variants" && len(variants) == 0 {
		if len(stepping) > 0 {
			recMode = "stepping_stones"
		} else if len(challenges) > 0 {
			recMode = "next_challenges"
		}
	} else if recMode == "next_challenges" && len(challenges) == 0 {
		if len(variants) > 0 {
			recMode = "similar_variants"
		} else if len(stepping) > 0 {
			recMode = "stepping_stones"
		}
	}

	return &QuestionNavigationResult{
		QuestionPK:           targetQ.Id,
		QuestionID:           targetQ.QuestionId,
		Stage:                curCompact.Stage,
		StageLabel:           curCompact.StageLabel,
		CalibratedDifficulty: curCompact.CalibratedDifficulty,
		Signals:              curCompact.Signals,
		Concepts:             conceptBriefs,
		RecommendedMode:      recMode,
		SteppingStones:       stepping,
		SimilarVariants:      variants,
		NextChallenges:       challenges,
	}, nil
}

func hasAnySolvedInConcept(entry ConceptSnapshotEntry, prog *UserProgressEntry) bool {
	if prog == nil {
		return false
	}
	return popCountAnd(entry.ClosureBits, prog.SolvedBits) > 0
}

func sparseCosine(a, b map[string]float64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0.5
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	dot := 0.0
	for k, va := range a {
		if vb, ok := b[k]; ok {
			dot += va * vb
		}
	}
	return clampFloat(dot, 0, 1)
}

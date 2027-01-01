package models

import (
	"fmt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The built-in dictionary is installed once. Later administrator changes win.
var practiceCatalog = []struct {
	kind, parent, key string
	names             []string
}{
	{"domain", "", "graph", []string{"图论", "graph"}},
	{"domain", "", "data-structure", []string{"数据结构", "data-structure"}},
	{"domain", "", "dp", []string{"动态规划", "DP", "dp"}},
	{"domain", "", "fundamentals", []string{"基础算法", "fundamentals"}},
	{"domain", "", "math", []string{"数学", "math"}},
	{"domain", "", "strings", []string{"字符串", "strings"}},
	{"family", "graph", "graph-traversal", []string{"图遍历", "graph-traversal"}},
	{"family", "graph", "shortest-path", []string{"最短路径", "最短路", "shortest-path"}},
	{"family", "graph", "spanning-tree", []string{"最小生成树", "spanning-tree"}},
	{"family", "data-structure", "linear-structure", []string{"线性结构", "linear-structure"}},
	{"family", "data-structure", "tree-structure", []string{"树", "树形结构", "tree-structure"}},
	{"family", "data-structure", "range-query", []string{"区间查询", "range-query"}},
	{"family", "dp", "linear-dp", []string{"线性动态规划", "linear-dp"}},
	{"family", "dp", "knapsack", []string{"背包问题", "背包", "knapsack"}},
	{"family", "fundamentals", "binary-search", []string{"二分查找", "binary-search"}},
	{"family", "math", "number-theory", []string{"初等数论", "数论", "number-theory"}},
	{"family", "math", "combinatorics", []string{"组合计数", "组合数学", "combinatorics"}},
	{"family", "fundamentals", "search", []string{"搜索", "search"}},
	{"family", "fundamentals", "greedy", []string{"贪心", "greedy"}},
	{"family", "fundamentals", "sorting", []string{"排序", "sorting"}},
	{"family", "fundamentals", "sequence-techniques", []string{"序列处理", "sequence-techniques"}},
	{"family", "graph", "network-flow", []string{"网络流", "network-flow"}},
	{"family", "math", "geometry", []string{"几何", "geometry"}},
	{"family", "strings", "string-matching", []string{"字符串匹配", "string-matching"}},
	{"skill", "graph-traversal", "bfs", []string{"BFS", "广度优先搜索", "breadth-first search", "bfs"}},
	{"skill", "graph-traversal", "dfs", []string{"DFS", "深度优先搜索", "dfs"}},
	{"skill", "shortest-path", "dijkstra", []string{"Dijkstra", "迪杰斯特拉", "dijkstra"}},
	{"skill", "shortest-path", "bellman-ford", []string{"Bellman–Ford", "bellman-ford"}},
	{"skill", "spanning-tree", "kruskal", []string{"Kruskal", "kruskal"}},
	{"skill", "linear-structure", "queue", []string{"队列", "queue"}},
	{"skill", "linear-structure", "stack", []string{"栈", "stack"}},
	{"skill", "tree-structure", "heap", []string{"堆", "heap"}},
	{"skill", "tree-structure", "dsu", []string{"并查集", "dsu"}},
	{"skill", "range-query", "segment-tree", []string{"线段树", "segment-tree"}},
	{"skill", "range-query", "prefix-sum", []string{"前缀和", "prefix-sum"}},
	{"skill", "linear-dp", "lis", []string{"最长递增子序列", "lis"}},
	{"skill", "linear-dp", "sequence-dp", []string{"序列递推", "sequence-dp"}},
	{"skill", "knapsack", "knapsack-01", []string{"0/1 背包", "01背包", "knapsack-01"}},
	{"skill", "knapsack", "knapsack-complete", []string{"完全背包", "knapsack-complete"}},
	{"skill", "binary-search", "binary-answer", []string{"二分答案", "binary-answer"}},
	{"skill", "binary-search", "binary-position", []string{"有序定位", "binary-position"}},
	{"skill", "greedy", "interval-greedy", []string{"区间贪心", "interval-greedy"}},
	{"skill", "sequence-techniques", "two-pointers", []string{"双指针", "two-pointers"}},
	{"skill", "number-theory", "gcd", []string{"欧几里得算法", "gcd", "辗转相除法"}},
	{"skill", "number-theory", "sieve", []string{"素数筛", "sieve"}},
	{"skill", "number-theory", "modular-power", []string{"模快速幂", "modular-power"}},
	{"skill", "combinatorics", "combination", []string{"组合数", "combination"}},
	{"skill", "fundamentals", "simulation", []string{"模拟", "simulation"}},
	{"skill", "fundamentals", "enumeration", []string{"枚举", "enumeration"}},
	{"skill", "sequence-techniques", "sliding-window", []string{"滑动窗口", "sliding-window"}},
	{"skill", "linear-structure", "array", []string{"数组", "array"}},
	{"skill", "linear-structure", "monotonic-stack", []string{"单调栈", "monotonic-stack"}},
	{"skill", "data-structure", "hash-table", []string{"哈希表", "hash-table"}},
	{"skill", "data-structure", "set", []string{"集合", "set"}},
	{"skill", "shortest-path", "floyd", []string{"Floyd", "Floyd-Warshall", "floyd"}},
	{"skill", "spanning-tree", "prim", []string{"Prim", "prim"}},
	{"skill", "math", "matrix-power", []string{"矩阵快速幂", "matrix-power"}},
	{"skill", "string-matching", "kmp", []string{"KMP", "kmp"}},
	{"skill", "fundamentals", "基础", []string{"基础"}},
	{"skill", "fundamentals", "输入输出", []string{"输入输出"}},
	{"skill", "math", "矩阵", []string{"矩阵"}},
	{"skill", "fundamentals", "递归", []string{"递归"}},
	{"skill", "graph", "拓扑排序", []string{"拓扑排序"}},
	{"skill", "dp", "状态压缩", []string{"状态压缩"}},
}

func InstallPracticeMap(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		marker := KnowledgeMigration{Key: "practice-map-v2"}
		var count int64
		if err := tx.Model(&marker).Where("`key` = ?", marker.Key).Count(&count).Error; err != nil || count > 0 {
			return err
		}
		if err := tx.Create(&marker).Error; err != nil {
			return err
		}
		ids := map[string]uint{}
		for i, row := range practiceCatalog {
			names := make([]string, 0, len(row.names))
			for _, name := range row.names {
				names = append(names, NormalizeSkill(name))
			}
			var matches []KnowledgeConcept
			aliases := tx.Model(&KnowledgeConceptAlias{}).Select("concept_id").Where("name IN ?", names)
			if err := tx.Where("`key` IN ? OR LOWER(name) IN ? OR id IN (?)", names, names, aliases).Find(&matches).Error; err != nil {
				return err
			}
			if len(matches) > 1 {
				return fmt.Errorf("ambiguous knowledge aliases: %s", row.key)
			}
			c := KnowledgeConcept{Key: row.key, Name: row.names[0]}
			if len(matches) > 0 {
				c = matches[0]
			}
			if c.ReviewStatus == "rejected" {
				continue
			}
			if c.ReviewStatus != "approved" {
				c.Kind = row.kind
				c.SortOrder = i + 1
				c.ReviewStatus = "approved"
				if err := tx.Save(&c).Error; err != nil {
					return err
				}
			}
			ids[row.key] = c.ID
			for _, name := range names {
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&KnowledgeConceptAlias{Name: name, ConceptID: c.ID}).Error; err != nil {
					return err
				}
			}
		}
		var edges []KnowledgeConceptEdge
		if err := tx.Where("edge_type='BROADER'").Find(&edges).Error; err != nil {
			return err
		}
		// Existing parent choices are authoritative, including previously withdrawn edges.
		hasParent := map[uint]bool{}
		for _, e := range edges {
			hasParent[e.FromConceptID] = true
		}
		for _, row := range practiceCatalog {
			child, parent := ids[row.key], ids[row.parent]
			if child == 0 || parent == 0 || hasParent[child] {
				continue
			}
			edge := KnowledgeConceptEdge{FromConceptID: child, ToConceptID: parent, EdgeType: "BROADER", Source: "manual", Confidence: 1, ReviewStatus: "approved"}
			if err := tx.Create(&edge).Error; err != nil {
				return err
			}
			edges = append(edges, edge)
		}
		if !Acyclic(edges) {
			return fmt.Errorf("cycle in practice catalog")
		}
		var questions []Question
		if err := tx.Select("id,tags,status,manual_concepts").Find(&questions).Error; err != nil {
			return err
		}
		for _, q := range questions {
			if err := SyncQuestionConcepts(tx, q); err != nil {
				return err
			}
		}
		return EnqueueKnowledgeProjection(tx)
	})
}

func Acyclic(edges []KnowledgeConceptEdge) bool {
	adj := map[uint][]uint{}
	for _, e := range edges {
		if e.ReviewStatus == "approved" {
			adj[e.FromConceptID] = append(adj[e.FromConceptID], e.ToConceptID)
		}
	}
	state := map[uint]int{}
	var visit func(uint) bool
	visit = func(id uint) bool {
		if state[id] != 0 {
			return state[id] == 2
		}
		state[id] = 1
		for _, p := range adj[id] {
			if !visit(p) {
				return false
			}
		}
		state[id] = 2
		return true
	}
	for id := range adj {
		if !visit(id) {
			return false
		}
	}
	return true
}

// 竞赛与蓝桥杯高频扩展概念种子（通过独立迁移标记增量补充，不影响旧目录测试）
var extendedPracticeCatalog = []struct {
	kind, parent, key string
	names             []string
}{
	{"skill", "range-query", "difference-array", []string{"差分", "差分数组", "difference-array"}},
	{"skill", "range-query", "fenwick-tree", []string{"树状数组", "BIT", "fenwick-tree"}},
	{"skill", "linear-structure", "monotonic-queue", []string{"单调队列", "monotonic-queue"}},
	{"skill", "dp", "interval-dp", []string{"区间 DP", "区间动态规划", "区间dp", "interval-dp"}},
	{"skill", "dp", "tree-dp", []string{"树形 DP", "树形动态规划", "树形dp", "tree-dp"}},
	{"skill", "dp", "digit-dp", []string{"数位 DP", "数位动态规划", "数位dp", "digit-dp"}},
	{"skill", "string-matching", "trie", []string{"字典树", "Trie", "前缀树", "trie"}},
	{"skill", "string-matching", "string-hash", []string{"字符串哈希", "string-hash"}},
	{"skill", "tree-structure", "lca", []string{"最近公共祖先", "LCA", "倍增LCA", "lca"}},
}

// 补充高频中文同义别名，提升历史与导入题包标签自动命中率
var extendedConceptAliases = []struct {
	conceptKey string
	aliases    []string
}{
	{"modular-power", []string{"快速幂", "qpow"}},
	{"状态压缩", []string{"状压dp", "状态压缩dp", "状态压缩动态规划"}},
	{"bellman-ford", []string{"spfa"}},
	{"two-pointers", []string{"尺取法"}},
	{"dsu", []string{"union-find"}},
}

// 默认权威先修依赖边种子（FromKey 为前置先修概念，ToKey 为后继解锁概念）
var defaultPrerequisiteSeeds = [][2]string{
	{"array", "prefix-sum"},
	{"prefix-sum", "difference-array"},
	{"prefix-sum", "fenwick-tree"},
	{"fenwick-tree", "segment-tree"},
	{"sorting", "binary-position"},
	{"binary-position", "binary-answer"},
	{"prefix-sum", "binary-answer"},
	{"array", "two-pointers"},
	{"two-pointers", "sliding-window"},
	{"stack", "monotonic-stack"},
	{"queue", "monotonic-queue"},
	{"sliding-window", "monotonic-queue"},
	{"queue", "bfs"},
	{"递归", "dfs"},
	{"dfs", "拓扑排序"},
	{"bfs", "拓扑排序"},
	{"dfs", "tree-dp"},
	{"dfs", "lca"},
	{"sequence-dp", "lis"},
	{"sequence-dp", "knapsack-01"},
	{"knapsack-01", "knapsack-complete"},
	{"sequence-dp", "interval-dp"},
	{"状态压缩", "digit-dp"},
	{"monotonic-queue", "interval-dp"},
	{"bfs", "dijkstra"},
	{"heap", "dijkstra"},
	{"dsu", "kruskal"},
	{"sorting", "kruskal"},
	{"sorting", "interval-greedy"},
	{"gcd", "combination"},
	{"modular-power", "combination"},
	{"modular-power", "matrix-power"},
	{"矩阵", "matrix-power"},
	{"string-hash", "kmp"},
}

// InstallPrerequisiteSeeds 幂等安装竞赛高频扩展概念与默认先修依赖关系网络
func InstallPrerequisiteSeeds(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		marker := KnowledgeMigration{Key: "practice-prereq-v1"}
		var count int64
		if err := tx.Model(&marker).Where("`key` = ?", marker.Key).Count(&count).Error; err != nil || count > 0 {
			return err
		}
		if err := tx.Create(&marker).Error; err != nil {
			return err
		}

		// 读取已有概念建立 key -> ID 映射
		var existing []KnowledgeConcept
		if err := tx.Find(&existing).Error; err != nil {
			return err
		}
		byKey := map[string]KnowledgeConcept{}
		maxOrder := len(existing)
		for _, c := range existing {
			byKey[c.Key] = c
			if c.SortOrder > maxOrder {
				maxOrder = c.SortOrder
			}
		}

		// 1. 增量补充高频概念与上级 BROADER 边
		for i, row := range extendedPracticeCatalog {
			c, found := byKey[row.key]
			if !found {
				names := make([]string, 0, len(row.names))
				for _, n := range row.names {
					names = append(names, NormalizeSkill(n))
				}
				var matches []KnowledgeConcept
				aliasSub := tx.Model(&KnowledgeConceptAlias{}).Select("concept_id").Where("name IN ?", names)
				if err := tx.Where("`key` IN ? OR LOWER(name) IN ? OR id IN (?)", names, names, aliasSub).Find(&matches).Error; err != nil {
					return err
				}
				if len(matches) == 1 {
					c = matches[0]
					found = true
				} else if len(matches) == 0 {
					c = KnowledgeConcept{
						Key:          row.key,
						Name:         row.names[0],
						Kind:         row.kind,
						SortOrder:    maxOrder + i + 1,
						ReviewStatus: "approved",
					}
					if err := tx.Create(&c).Error; err != nil {
						return err
					}
					found = true
				}
			}
			if !found || c.ID == 0 || c.ReviewStatus != "approved" {
				continue
			}
			byKey[row.key] = c
			for _, rawAlias := range row.names {
				norm := NormalizeSkill(rawAlias)
				if norm == "" {
					continue
				}
				_ = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&KnowledgeConceptAlias{
					ConceptID: c.ID,
					Name:      norm,
				}).Error
			}
			if parent, ok := byKey[row.parent]; ok && parent.ID != 0 && parent.ReviewStatus == "approved" {
				var cnt int64
				_ = tx.Model(&KnowledgeConceptEdge{}).Where("from_concept_id = ? AND edge_type = 'BROADER'", c.ID).Count(&cnt).Error
				if cnt == 0 {
					_ = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&KnowledgeConceptEdge{
						FromConceptID: c.ID,
						ToConceptID:   parent.ID,
						EdgeType:      "BROADER",
						Source:        "manual",
						Confidence:    1,
						ReviewStatus:  "approved",
					}).Error
				}
			}
		}

		// 2. 补充常用同义词别名
		for _, item := range extendedConceptAliases {
			c, ok := byKey[item.conceptKey]
			if !ok || c.ID == 0 || c.ReviewStatus != "approved" {
				continue
			}
			for _, rawAlias := range item.aliases {
				norm := NormalizeSkill(rawAlias)
				if norm == "" {
					continue
				}
				_ = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&KnowledgeConceptAlias{
					ConceptID: c.ID,
					Name:      norm,
				}).Error
			}
		}

		// 3. 安全写入无环 PREREQUISITE 先修边（绝不覆盖管理员已手动配置或已撤回的记录）
		var prereqEdges []KnowledgeConceptEdge
		if err := tx.Where("edge_type = 'PREREQUISITE'").Find(&prereqEdges).Error; err != nil {
			return err
		}
		existingPairs := map[[2]uint]bool{}
		approvedPrereqs := make([]KnowledgeConceptEdge, 0, len(prereqEdges))
		for _, e := range prereqEdges {
			existingPairs[[2]uint{e.FromConceptID, e.ToConceptID}] = true
			if e.ReviewStatus == "approved" {
				approvedPrereqs = append(approvedPrereqs, e)
			}
		}
		for _, pair := range defaultPrerequisiteSeeds {
			fromC, ok1 := byKey[pair[0]]
			toC, ok2 := byKey[pair[1]]
			if !ok1 || !ok2 || fromC.ID == 0 || toC.ID == 0 || fromC.ID == toC.ID {
				continue
			}
			if fromC.ReviewStatus != "approved" || toC.ReviewStatus != "approved" {
				continue
			}
			key := [2]uint{fromC.ID, toC.ID}
			if existingPairs[key] {
				continue
			}
			candidate := KnowledgeConceptEdge{
				FromConceptID: fromC.ID,
				ToConceptID:   toC.ID,
				EdgeType:      "PREREQUISITE",
				Source:        "manual",
				Confidence:    1,
				ReviewStatus:  "approved",
			}
			if !Acyclic(append(approvedPrereqs, candidate)) {
				continue
			}
			if err := tx.Create(&candidate).Error; err != nil {
				return err
			}
			existingPairs[key] = true
			approvedPrereqs = append(approvedPrereqs, candidate)
		}

		// 重新为已有题目同步新增别名命中的概念
		var questions []Question
		if err := tx.Select("id,tags,status,manual_concepts").Find(&questions).Error; err != nil {
			return err
		}
		for _, q := range questions {
			if err := SyncQuestionConcepts(tx, q); err != nil {
				return err
			}
		}
		BumpKnowledgeTopoEpoch()
		return EnqueueKnowledgeProjection(tx)
	})
}

// 蓝桥杯高频增量知识点种子（v2 增量迁移，已跑过 v1 的库重启即自动平滑升级）
var extendedPracticeCatalogV2 = []struct {
	kind, parent, key string
	names             []string
}{
	{"skill", "fundamentals", "bit-manipulation", []string{"位运算", "位集", "bitset", "异或", "bit-manipulation"}},
	{"skill", "math", "game-theory", []string{"博弈论", "sg函数", "nim博弈", "博弈", "game-theory"}},
	{"skill", "fundamentals", "big-integer", []string{"高精度", "大整数", "big-integer"}},
}

// 蓝桥杯高频中文与英文别名增量补充表
var extendedConceptAliasesV2 = []struct {
	conceptKey string
	aliases    []string
}{
	{"dfs", []string{"深搜", "回溯", "深度优先"}},
	{"bfs", []string{"广搜", "宽搜", "广度优先", "0/1 bfs", "01bfs"}},
	{"geometry", []string{"计算几何"}},
	{"gcd", []string{"最大公约数", "lcm", "最小公倍数", "辗转相除"}},
	{"modular-power", []string{"逆元", "乘法逆元"}},
	{"binary-search", []string{"二分"}},
	{"segment-tree", []string{"持久化线段树", "主席树"}},
	{"dp", []string{"环形动态规划", "环形dp"}},
	{"combinatorics", []string{"计数"}},
}

// InstallExtendedCatalogV2 幂等增量补充蓝桥杯高频知识点与别名（迁移标记 practice-prereq-v2）
func InstallExtendedCatalogV2(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		marker := KnowledgeMigration{Key: "practice-prereq-v2"}
		var count int64
		if err := tx.Model(&marker).Where("`key` = ?", marker.Key).Count(&count).Error; err != nil || count > 0 {
			return err
		}
		if err := tx.Create(&marker).Error; err != nil {
			return err
		}

		var existing []KnowledgeConcept
		if err := tx.Find(&existing).Error; err != nil {
			return err
		}
		byKey := map[string]KnowledgeConcept{}
		maxOrder := len(existing)
		for _, c := range existing {
			byKey[c.Key] = c
			if c.SortOrder > maxOrder {
				maxOrder = c.SortOrder
			}
		}

		// 1. 幂等新增蓝桥杯高频扩展知识点及上级 BROADER 边
		for i, row := range extendedPracticeCatalogV2 {
			c, found := byKey[row.key]
			if !found {
				names := make([]string, 0, len(row.names))
				for _, n := range row.names {
					names = append(names, NormalizeSkill(n))
				}
				var matches []KnowledgeConcept
				aliasSub := tx.Model(&KnowledgeConceptAlias{}).Select("concept_id").Where("name IN ?", names)
				if err := tx.Where("`key` IN ? OR LOWER(name) IN ? OR id IN (?)", names, names, aliasSub).Find(&matches).Error; err != nil {
					return err
				}
				if len(matches) == 1 {
					c = matches[0]
					found = true
				} else if len(matches) == 0 {
					c = KnowledgeConcept{
						Key:          row.key,
						Name:         row.names[0],
						Kind:         row.kind,
						SortOrder:    maxOrder + i + 1,
						ReviewStatus: "approved",
					}
					if err := tx.Create(&c).Error; err != nil {
						return err
					}
					found = true
				}
			}
			if !found || c.ID == 0 || c.ReviewStatus != "approved" {
				continue
			}
			byKey[row.key] = c
			for _, rawAlias := range row.names {
				norm := NormalizeSkill(rawAlias)
				if norm == "" {
					continue
				}
				_ = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&KnowledgeConceptAlias{
					ConceptID: c.ID,
					Name:      norm,
				}).Error
			}
			if parent, ok := byKey[row.parent]; ok && parent.ID != 0 && parent.ReviewStatus == "approved" {
				var cnt int64
				_ = tx.Model(&KnowledgeConceptEdge{}).Where("from_concept_id = ? AND edge_type = 'BROADER'", c.ID).Count(&cnt).Error
				if cnt == 0 {
					_ = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&KnowledgeConceptEdge{
						FromConceptID: c.ID,
						ToConceptID:   parent.ID,
						EdgeType:      "BROADER",
						Source:        "manual",
						Confidence:    1,
						ReviewStatus:  "approved",
					}).Error
				}
			}
		}

		// 2. 为已有知识点补充高频中文与竞赛同义别名
		for _, item := range extendedConceptAliasesV2 {
			c, ok := byKey[item.conceptKey]
			if !ok || c.ID == 0 || c.ReviewStatus != "approved" {
				continue
			}
			for _, rawAlias := range item.aliases {
				norm := NormalizeSkill(rawAlias)
				if norm == "" {
					continue
				}
				_ = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&KnowledgeConceptAlias{
					ConceptID: c.ID,
					Name:      norm,
				}).Error
			}
		}

		// 3. 重新为已有自动归类题目同步新增别名命中的概念
		var questions []Question
		if err := tx.Select("id,tags,status,manual_concepts").Find(&questions).Error; err != nil {
			return err
		}
		for _, q := range questions {
			if err := SyncQuestionConcepts(tx, q); err != nil {
				return err
			}
		}
		BumpKnowledgeTopoEpoch()
		return EnqueueKnowledgeProjection(tx)
	})
}

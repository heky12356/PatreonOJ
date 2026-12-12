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

package models

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CoordinateRebuildSummary 汇总全库四维坐标重建结果
type CoordinateRebuildSummary struct {
	ProcessedQuestions    int `json:"processed_questions"`
	AutoLinkedQuestions   int `json:"auto_linked_questions"`
	ReviewNeededQuestions int `json:"review_needed_questions"`
}

// DetectedConceptSignal 表示提取器识别出的单个概念候选及其权重与角色
type DetectedConceptSignal struct {
	ConceptID  uint
	Key        string
	Name       string
	Role       string
	Weight     float64
	Confidence float64
	Source     string
	Signal     string
}

// CoordinateAnalysisResult 保存单题三源融合分析出的四维坐标与自动概念候选
type CoordinateAnalysisResult struct {
	Coordinate   QuestionCoordinate
	AutoConcepts []DetectedConceptSignal
}

// CatalogMatcher 缓存当前已审核概念与别名的内存索引，支撑批量高速匹配
type CatalogMatcher struct {
	ByID    map[uint]KnowledgeConcept
	ByKey   map[string]KnowledgeConcept
	ByAlias map[string]KnowledgeConcept
}

// LoadCatalogMatcher 从数据库读取所有已审核通过的概念与别名构建内存匹配器
func LoadCatalogMatcher(tx *gorm.DB) (*CatalogMatcher, error) {
	m := &CatalogMatcher{
		ByID:    map[uint]KnowledgeConcept{},
		ByKey:   map[string]KnowledgeConcept{},
		ByAlias: map[string]KnowledgeConcept{},
	}
	var concepts []KnowledgeConcept
	if err := tx.Where("review_status = ?", "approved").Find(&concepts).Error; err != nil {
		if isMissingTableError(err) {
			return m, nil
		}
		return nil, err
	}
	for _, c := range concepts {
		m.ByID[c.ID] = c
		m.ByKey[NormalizeSkill(c.Key)] = c
		m.ByAlias[NormalizeSkill(c.Name)] = c
	}
	if len(concepts) == 0 {
		return m, nil
	}
	var aliases []KnowledgeConceptAlias
	if err := tx.Find(&aliases).Error; err != nil {
		if isMissingTableError(err) {
			return m, nil
		}
		return nil, err
	}
	for _, a := range aliases {
		if c, ok := m.ByID[a.ConceptID]; ok {
			m.ByAlias[NormalizeSkill(a.Name)] = c
		}
	}
	return m, nil
}

// Lookup 依次按标准键名与别名候选查找已审核概念
func (m *CatalogMatcher) Lookup(candidates ...string) (KnowledgeConcept, bool) {
	if m == nil {
		return KnowledgeConcept{}, false
	}
	for _, raw := range candidates {
		k := NormalizeSkill(raw)
		if k == "" {
			continue
		}
		if c, ok := m.ByKey[k]; ok {
			return c, true
		}
		if c, ok := m.ByAlias[k]; ok {
			return c, true
		}
	}
	return KnowledgeConcept{}, false
}

// 预编译代码清理与静态结构特征正则表达式，保证单题扫描耗时在亚毫秒级
var (
	reBlockComment  = regexp.MustCompile(`(?s)/\*.*?\*/`)
	reLineComment   = regexp.MustCompile(`(?m)//.*$`)
	rePyComment     = regexp.MustCompile(`(?m)#.*$`)
	reStringLiteral = regexp.MustCompile(`"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'`)

	reLowbit        = regexp.MustCompile(`\blowbit\b|[a-zA-Z_]\w*\s*&\s*-\s*[a-zA-Z_]\w*`)
	reSegTreeFn     = regexp.MustCompile(`\b(pushup|push_up|pushdown|push_down|lazy_tag|lazy)\b`)
	reSegTreeShift  = regexp.MustCompile(`(<<\s*1|\*\s*2)\b`)
	reSegTreeBuild  = regexp.MustCompile(`\b(build|modify|update|query)\s*\(`)
	reDSUFind       = regexp.MustCompile(`\b(find|find_set|getf|findRoot)\s*\(`)
	reDSUCompress   = regexp.MustCompile(`\b(fa|p|parent|par|f|root)\s*\[[^\]]+\]\s*=\s*(find|find_set|getf|findRoot)\s*\(`)
	reSortCall      = regexp.MustCompile(`\b(sort|qsort|Arrays\.sort|Collections\.sort)\s*\(|\.sort\s*\(`)
	reEdgeStruct    = regexp.MustCompile(`\b(Edge|edge|edges)\b|\.(w|weight|cost|len)\b`)
	reHeapType      = regexp.MustCompile(`\b(priority_queue|heapq|PriorityQueue|heappush|heappop)\b`)
	reDistArray     = regexp.MustCompile(`\b(dist|dis)\s*\[`)
	reFloydRelax    = regexp.MustCompile(`\[\s*i\s*\]\s*\[\s*k\s*\]\s*\+\s*\w+\s*\[\s*k\s*\]\s*\[\s*j\s*\]`)
	reSPFAInQueue   = regexp.MustCompile(`\b(inq|in_queue|inqueue|vis_q)\s*\[`)
	reTopoIndeg     = regexp.MustCompile(`\b(indeg|in_degree|indegree|din|inDeg)\s*\[`)
	reQueueType     = regexp.MustCompile(`\b(queue|deque|ArrayDeque|LinkedList|q\.push|q\.pop|popleft)\b`)
	reLCATable      = regexp.MustCompile(`\b(fa|up|anc|parent)\s*\[[^\]]+\]\s*\[\s*(\d+|[a-zA-Z_]\w*)\s*\]`)
	reLCADepth      = regexp.MustCompile(`\b(dep|depth)\s*\[`)
	reBinaryLoop    = regexp.MustCompile(`\bwhile\s*\(?\s*(l|left|lo|low|L)\s*(<|<=)\s*(r|right|hi|high|R)\b`)
	reMidCalc       = regexp.MustCompile(`\b(mid|m)\s*=\s*`)
	reBinaryCheck   = regexp.MustCompile(`\b(check|ok|valid|feasible|judge|can|possible)\s*\(\s*(mid|m)\b`)
	reBinaryBound   = regexp.MustCompile(`\b(lower_bound|upper_bound|bisect_left|bisect_right|bisect|binarySearch|sort\.Search)\b`)
	reShiftHalf     = regexp.MustCompile(`>>=\s*1\b|>>\s*1\b|//=\s*2\b`)
	reBitOdd        = regexp.MustCompile(`&\s*1\b|%\s*2\s*==\s*1`)
	reMatrixMul     = regexp.MustCompile(`\[\s*i\s*\]\s*\[\s*k\s*\]\s*\*\s*[^;\n]+\[\s*k\s*\]\s*\[\s*j\s*\]`)
	reFastPowName   = regexp.MustCompile(`\b(qpow|fast_pow|quick_pow|ksm|mod_pow|fp|pow_mod)\s*\(|\bpow\s*\([^,\n]+,[^,\n]+,[^)\n]+\)`)
	reGCDCall       = regexp.MustCompile(`\b(__gcd|std::gcd|math\.gcd|gcd)\s*\(`)
	reSieveMark     = regexp.MustCompile(`\b(is_prime|not_prime|isPrime|primes|prime)\b`)
	reSieveMult     = regexp.MustCompile(`\bprimes\s*\[\s*j\s*\]|\bi\s*\*\s*i\b`)
	reCombFact      = regexp.MustCompile(`\b(fact|fac)\s*\[[^\]]+\].*\b(inv|infac|inv_fact)\b|(?s)\b(fact|fac)\s*\[.*?\b(inv|infac|inv_fact)\s*\[`)
	reCombPascal    = regexp.MustCompile(`\b[Cc]\s*\[\s*i\s*-\s*1\s*\]\s*\[\s*j\s*-\s*1\s*\]\s*\+\s*[Cc]\s*\[\s*i\s*-\s*1\s*\]\s*\[\s*j\s*\]`)
	reKMPNext       = regexp.MustCompile(`\b(ne|nxt|next|pi|fail)\s*\[\s*j\b`)
	reTrieNode      = regexp.MustCompile(`\b(trie|son|ch)\s*\[[^\]]+\]\s*\[\s*(26|[a-zA-Z_]\w*\s*-\s*'a'|c)\s*\]`)
	reStringHash    = regexp.MustCompile(`\b(131|13331|13131)\b`)
	reDigitDP       = regexp.MustCompile(`\bdfs\s*\([^)\n]*(limit|tight|is_limit|lead|is_num)`)
	reBitmaskShift  = regexp.MustCompile(`1\s*<<\s*(n|m|k|N|M|K)\b|\bmask\b`)
	reDPArray       = regexp.MustCompile(`\b(dp|f)\s*\[`)
	reIntervalDP    = regexp.MustCompile(`\bfor\s*\([^;\n]*\b(len|length)\s*=\s*2\b|\[\s*(i|l)\s*\]\s*\[\s*k\s*\]\s*\+\s*(dp|f)\s*\[\s*k\s*\+\s*1\s*\]\s*\[\s*(j|r)\s*\]`)
	reTreeDP        = regexp.MustCompile(`\b(void|int|long\s+long|def)\s+dfs\s*\([^)\n]*,\s*(int\s+)?(fa|p|parent|par)\b`)
	reTreeDPState   = regexp.MustCompile(`\b(dp|f)\s*\[\s*u\s*\]`)
	reKnapsack01    = regexp.MustCompile(`\bfor\s*\([^;\n]*;\s*[a-zA-Z_]\w*\s*>=\s*[a-zA-Z_]\w*[^;\n]*;\s*(--[a-zA-Z_]\w*|[a-zA-Z_]\w*--)`)
	reKnapsackSub   = regexp.MustCompile(`\b(dp|f)\s*\[\s*j\s*-\s*`)
	reMonoQueueHand = regexp.MustCompile(`\b(hh|head)\s*<=\s*(tt|tail)\b`)
	reDequeOps      = regexp.MustCompile(`\b(pop_back|pop)\s*\(.*\bpop_front\s*\(|(?s)\bpop_front\b.*?\bpop_back\b|(?s)\bpopleft\b.*?\bpop\s*\(`)
	reStackOps      = regexp.MustCompile(`\bstack\s*<|\.top\s*\(\)|st\s*\[\s*top\b`)
	reMonoWhile     = regexp.MustCompile(`\bwhile\s*\([^)\n]*(empty\s*\(\)|top\s*>\s*0|len\s*\()`)
	reDiffUpdate    = regexp.MustCompile(`\b(diff|b|d)\s*\[[^\]]+\]\s*\+=.*\b(diff|b|d)\s*\[[^\]]*\+\s*1\s*\]\s*-=|(?s)\b(diff|b)\s*\[\s*l\s*\]\s*\+=[^\n;]{0,60};\s*(diff|b)\s*\[\s*r\s*\+\s*1\s*\]\s*-=`)
	rePrefixSum     = regexp.MustCompile(`\b(s|pre|sum|pref|prefix)\s*\[\s*i\s*\]\s*=\s*(s|pre|sum|pref|prefix)\s*\[\s*i\s*-\s*1\s*\]\s*\+|\b(s|pre|sum|pref|prefix)\s*\[\s*i\s*\+\s*1\s*\]\s*=\s*(s|pre|sum|pref|prefix)\s*\[\s*i\s*\]\s*\+`)
	reDFSFunc       = regexp.MustCompile(`\b(?:void|bool|int|long\s+long|auto|def)\s+(?:dfs\w*|backtrack\w*)\s*\(`)
	reVisArray      = regexp.MustCompile(`\b(vis|visited|used|st)\s*\[`)
	reQueuePop      = regexp.MustCompile(`\.(front|pop|popleft|poll|dequeue)\s*\(\)`)
	reStateDistMap  = regexp.MustCompile(`\b(unordered_map|unordered_set|visited|seen)\b|\b(map|set)\s*<|\b(dist|dis)\s*\[|\bdist\b`)
	reFuncDef       = regexp.MustCompile(`(?m)^\s*(?:(?:static|inline|private|public|protected)\s+)*(?:(?:const\s+)?(?:void|bool|int|long\s+long|long|double|string|std::string|char|auto)\s+|def\s+|func\s+)([a-zA-Z_]\w*)\s*\(`)
	reDateMonthArr  = regexp.MustCompile(`31\s*,\s*28\s*,\s*31\s*,\s*30`)
	reLeapYearCond  = regexp.MustCompile(`%\s*400\s*==\s*0`)
	reGridDirArr    = regexp.MustCompile(`(?s)\b(dx|dirx|dr)\s*\[[^\]]*\]\s*=.*\b(dy|diry|dc)\s*\[[^\]]*\]\s*=`)
	reSlidingWhile  = regexp.MustCompile(`(?s)\bfor\s*\([^)\n]*(r|right|j)\b.*?\bwhile\s*\([^)\n]*(\+\+\s*(l|left)|(l|left)\s*\+\+|(l|left)\s*\+=\s*1)`)

	reScale1e18  = regexp.MustCompile(`10\s*\^\s*\{?\s*1[5-8]\s*\}?|1e1[5-8]\b`)
	reScale1e9   = regexp.MustCompile(`10\s*\^\s*\{?\s*(8|9|1[0-2])\s*\}?|1e(8|9|1[0-2])\b|1000000000\b`)
	reScale1e6   = regexp.MustCompile(`10\s*\^\s*\{?\s*6\s*\}?|1e6\b|1000000\b`)
	reScale1e5   = regexp.MustCompile(`10\s*\^\s*\{?\s*5\s*\}?|[1-5]\s*[*×\\times]+\s*10\s*\^\s*\{?\s*5\s*\}?|[1-5]?e5\b|[1-5]00000\b`)
	reScaleSmall = regexp.MustCompile(`(?i)\b[nm]\s*(<=|\\le|≤)\s*(1[0-9]|2[0-4])\b`)
	reScale500   = regexp.MustCompile(`(?i)\b[nm]\s*(<=|\\le|≤)\s*([1-5]00)\b`)
	reScale5000  = regexp.MustCompile(`(?i)\b[nm]\s*(<=|\\le|≤)\s*([1-5]000)\b`)
)

// 复合短语标签的高特异性多字专有算法词典（严禁收录“数组”“树”“图”“集”“栈”等易引发复合词误判的单字或短词）
var tagPhraseExplicitPatterns = []struct {
	keywords   []string
	candidates []string
	label      string
}{
	{[]string{"树状数组", "fenwick"}, []string{"fenwick-tree", "树状数组"}, "树状数组"},
	{[]string{"持久化线段树", "主席树", "线段树"}, []string{"segment-tree", "线段树"}, "线段树"},
	{[]string{"并查集"}, []string{"dsu", "并查集"}, "并查集"},
	{[]string{"二分答案", "二分判定"}, []string{"binary-answer", "二分答案"}, "二分答案"},
	{[]string{"二分查找", "有序定位"}, []string{"binary-search", "binary-position", "二分查找"}, "二分查找"},
	{[]string{"单调队列"}, []string{"monotonic-queue", "单调队列"}, "单调队列"},
	{[]string{"单调栈"}, []string{"monotonic-stack", "单调栈"}, "单调栈"},
	{[]string{"滑动窗口"}, []string{"sliding-window", "滑动窗口"}, "滑动窗口"},
	{[]string{"双指针", "尺取"}, []string{"two-pointers", "双指针"}, "双指针"},
	{[]string{"前缀和"}, []string{"prefix-sum", "前缀和"}, "前缀和"},
	{[]string{"差分"}, []string{"difference-array", "差分"}, "差分"},
	{[]string{"dijkstra", "迪杰斯特拉"}, []string{"dijkstra", "Dijkstra"}, "Dijkstra"},
	{[]string{"floyd"}, []string{"floyd", "Floyd"}, "Floyd"},
	{[]string{"bellman-ford", "spfa"}, []string{"bellman-ford", "Bellman–Ford"}, "Bellman-Ford"},
	{[]string{"最短路", "最短路径"}, []string{"shortest-path", "最短路径"}, "最短路径"},
	{[]string{"kruskal"}, []string{"kruskal", "Kruskal"}, "Kruskal"},
	{[]string{"最小生成树"}, []string{"spanning-tree", "最小生成树"}, "最小生成树"},
	{[]string{"拓扑排序"}, []string{"拓扑排序"}, "拓扑排序"},
	{[]string{"最近公共祖先", "倍增lca"}, []string{"lca", "最近公共祖先"}, "最近公共祖先"},
	{[]string{"数位dp", "数位 dp", "数位动态规划"}, []string{"digit-dp", "数位 DP"}, "数位DP"},
	{[]string{"区间dp", "区间 dp", "区间动态规划"}, []string{"interval-dp", "区间 DP"}, "区间DP"},
	{[]string{"树形dp", "树形 dp", "树形动态规划"}, []string{"tree-dp", "树形 DP"}, "树形DP"},
	{[]string{"状态压缩", "状压"}, []string{"状态压缩"}, "状态压缩"},
	{[]string{"0/1 背包", "0/1背包", "01背包", "0-1背包"}, []string{"knapsack-01", "0/1 背包"}, "0/1背包"},
	{[]string{"完全背包"}, []string{"knapsack-complete", "完全背包"}, "完全背包"},
	{[]string{"背包"}, []string{"knapsack", "背包问题"}, "背包问题"},
	{[]string{"环形动态规划", "环形dp", "动态规划"}, []string{"dp", "动态规划"}, "动态规划"},
	{[]string{"矩阵快速幂"}, []string{"matrix-power", "矩阵快速幂"}, "矩阵快速幂"},
	{[]string{"快速幂", "乘法逆元", "逆元"}, []string{"modular-power", "模快速幂"}, "快速幂/逆元"},
	{[]string{"素数筛", "欧拉筛", "埃氏筛", "线性筛"}, []string{"sieve", "素数筛"}, "素数筛"},
	{[]string{"最大公约数", "最小公倍数", "辗转相除"}, []string{"gcd", "欧几里得算法"}, "最大公约数"},
	{[]string{"组合计数", "组合数学", "组合数"}, []string{"combinatorics", "combination", "组合计数"}, "组合计数"},
	{[]string{"计算几何"}, []string{"geometry", "几何"}, "计算几何"},
	{[]string{"博弈论", "sg函数", "nim博弈", "博弈"}, []string{"game-theory", "博弈论"}, "博弈论"},
	{[]string{"高精度", "大整数"}, []string{"big-integer", "高精度"}, "高精度"},
	{[]string{"位运算", "位集", "bitset"}, []string{"bit-manipulation", "位运算"}, "位运算"},
	{[]string{"字符串哈希"}, []string{"string-hash", "字符串哈希"}, "字符串哈希"},
	{[]string{"字典树", "trie"}, []string{"trie", "字典树"}, "字典树"},
	{[]string{"kmp"}, []string{"kmp", "KMP"}, "KMP"},
	{[]string{"0/1 bfs", "0/1bfs", "01bfs", "广度优先", "状态搜索"}, []string{"bfs", "BFS"}, "广度优先搜索"},
	{[]string{"深度优先", "图着色", "回溯", "剪枝"}, []string{"dfs", "DFS"}, "深度优先搜索"},
	{[]string{"递归下降"}, []string{"递归"}, "递归"},
	{[]string{"字符串解析"}, []string{"strings", "字符串"}, "字符串"},
	{[]string{"模拟"}, []string{"simulation", "模拟"}, "模拟"},
	{[]string{"贪心"}, []string{"greedy", "贪心"}, "贪心"},
}

// 题解显式高特异性算法词典（仅用于题解文本扫描，避免普通题面词汇误报）
var editorialExplicitPatterns = []struct {
	keywords   []string
	candidates []string
	label      string
}{
	{[]string{"树状数组", "fenwick"}, []string{"fenwick-tree", "树状数组"}, "树状数组"},
	{[]string{"线段树"}, []string{"segment-tree", "线段树"}, "线段树"},
	{[]string{"并查集"}, []string{"dsu", "并查集"}, "并查集"},
	{[]string{"二分答案", "二分判定"}, []string{"binary-answer", "二分答案"}, "二分答案"},
	{[]string{"lower_bound", "upper_bound", "有序定位"}, []string{"binary-position", "有序定位"}, "有序定位"},
	{[]string{"单调队列"}, []string{"monotonic-queue", "单调队列"}, "单调队列"},
	{[]string{"单调栈"}, []string{"monotonic-stack", "单调栈"}, "单调栈"},
	{[]string{"滑动窗口"}, []string{"sliding-window", "滑动窗口"}, "滑动窗口"},
	{[]string{"双指针", "尺取法"}, []string{"two-pointers", "双指针"}, "双指针"},
	{[]string{"差分数组", "一维差分", "二维差分"}, []string{"difference-array", "差分"}, "差分"},
	{[]string{"前缀和"}, []string{"prefix-sum", "前缀和"}, "前缀和"},
	{[]string{"dijkstra", "迪杰斯特拉"}, []string{"dijkstra", "Dijkstra"}, "Dijkstra"},
	{[]string{"floyd"}, []string{"floyd", "Floyd"}, "Floyd"},
	{[]string{"bellman-ford", "spfa"}, []string{"bellman-ford", "Bellman–Ford"}, "Bellman-Ford"},
	{[]string{"kruskal"}, []string{"kruskal", "Kruskal"}, "Kruskal"},
	{[]string{"拓扑排序"}, []string{"拓扑排序"}, "拓扑排序"},
	{[]string{"最近公共祖先", "倍增lca"}, []string{"lca", "最近公共祖先"}, "最近公共祖先"},
	{[]string{"数位dp", "数位 dp", "数位动态规划"}, []string{"digit-dp", "数位 DP"}, "数位DP"},
	{[]string{"区间dp", "区间 dp", "区间动态规划"}, []string{"interval-dp", "区间 DP"}, "区间DP"},
	{[]string{"树形dp", "树形 dp", "树形动态规划"}, []string{"tree-dp", "树形 DP"}, "树形DP"},
	{[]string{"状态压缩", "状压dp", "状压 dp"}, []string{"状态压缩"}, "状态压缩"},
	{[]string{"0/1 背包", "01背包", "0-1背包"}, []string{"knapsack-01", "0/1 背包"}, "0/1背包"},
	{[]string{"完全背包"}, []string{"knapsack-complete", "完全背包"}, "完全背包"},
	{[]string{"最长递增子序列", "最长上升子序列"}, []string{"lis", "最长递增子序列"}, "最长递增子序列"},
	{[]string{"矩阵快速幂"}, []string{"matrix-power", "矩阵快速幂"}, "矩阵快速幂"},
	{[]string{"快速幂"}, []string{"modular-power", "模快速幂"}, "快速幂"},
	{[]string{"素数筛", "欧拉筛", "埃氏筛", "线性筛"}, []string{"sieve", "素数筛"}, "素数筛"},
	{[]string{"kmp"}, []string{"kmp", "KMP"}, "KMP"},
	{[]string{"字典树", "trie"}, []string{"trie", "字典树"}, "字典树"},
	{[]string{"字符串哈希"}, []string{"string-hash", "字符串哈希"}, "字符串哈希"},
}

// 题面问题模型特征词，用于构建稀疏指纹计算题目间余弦相似度
var statementFeatureKeywords = []string{
	"区间", "子数组", "子串", "子序列", "连续", "最短", "最长", "最大值最小", "最小值最大",
	"网格", "迷宫", "棋盘", "连通", "树", "根节点", "子树", "路径", "边权", "有向图", "无向图",
	"背包", "体积", "价值", "方案数", "取模", "998244353", "1000000007", "回文", "前缀", "后缀",
	"单调", "滑动", "窗口", "贪心", "排序", "异或", "位运算", "二进制", "矩阵", "质数", "素数",
	"约数", "最大公约数", "组合", "排列", "概率", "期望", "博弈", "括号", "栈", "队列",
}

type rawASTDetection struct {
	candidates []string
	token      string
	label      string
	confidence float64
	isTool     bool // 是否可作为高阶主算法下的辅助工具概念（如前缀和、差分）
}

// stripCodeNoise 剥离源码中的注释与字符串字面量，并统计有效代码行数与最大块嵌套深度
func stripCodeNoise(code, lang string) (cleaned string, lines int, maxDepth int) {
	if strings.TrimSpace(code) == "" {
		return "", 0, 0
	}
	s := reStringLiteral.ReplaceAllString(code, `""`)
	s = reBlockComment.ReplaceAllString(s, "")
	if strings.Contains(strings.ToLower(lang), "py") {
		s = rePyComment.ReplaceAllString(s, "")
	} else {
		s = reLineComment.ReplaceAllString(s, "")
	}
	depth := 0
	for _, rawLine := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		// 跳过纯头文件引入行，更准确地衡量核心逻辑代码规模
		if !strings.HasPrefix(trimmed, "#include") && !strings.HasPrefix(trimmed, "using namespace") && !strings.HasPrefix(trimmed, "import ") {
			lines++
		}
		if strings.Contains(strings.ToLower(lang), "py") {
			indent := 0
			for _, ch := range rawLine {
				if ch == ' ' {
					indent++
				} else if ch == '\t' {
					indent += 4
				} else {
					break
				}
			}
			if indent/4 > maxDepth {
				maxDepth = indent / 4
			}
		} else {
			for _, ch := range trimmed {
				if ch == '{' {
					depth++
					if depth > maxDepth {
						maxDepth = depth
					}
				} else if ch == '}' && depth > 0 {
					depth--
				}
			}
		}
	}
	return s, lines, maxDepth
}

// scanSolutionAST 扫描参考标程源码，识别确定性竞赛算法结构指纹
func scanSolutionAST(cleaned string) []rawASTDetection {
	if cleaned == "" {
		return nil
	}
	var hits []rawASTDetection
	seenToken := map[string]bool{}
	add := func(token, label string, conf float64, isTool bool, candidates ...string) {
		if seenToken[token] {
			return
		}
		seenToken[token] = true
		hits = append(hits, rawASTDetection{
			candidates: candidates,
			token:      token,
			label:      label,
			confidence: conf,
			isTool:     isTool,
		})
	}

	// 1. 数据结构：树状数组、线段树、并查集、Kruskal
	if reLowbit.MatchString(cleaned) {
		add("fenwick", "树状数组(lowbit)", 0.96, false, "fenwick-tree", "树状数组")
	}
	hasSegTree := reSegTreeFn.MatchString(cleaned) || (reSegTreeShift.MatchString(cleaned) && reSegTreeBuild.MatchString(cleaned) && reMidCalc.MatchString(cleaned))
	if hasSegTree {
		add("segtree", "线段树(区间维护)", 0.96, false, "segment-tree", "线段树")
	}
	hasDSU := reDSUFind.MatchString(cleaned) && reDSUCompress.MatchString(cleaned)
	hasKruskal := hasDSU && reSortCall.MatchString(cleaned) && reEdgeStruct.MatchString(cleaned)
	if hasKruskal {
		add("kruskal", "Kruskal(边排序+并查集)", 0.95, false, "kruskal", "Kruskal")
		add("dsu", "并查集(路径压缩)", 0.92, true, "dsu", "并查集")
	} else if hasDSU {
		add("dsu", "并查集(路径压缩)", 0.95, false, "dsu", "并查集")
	}

	// 2. 图论：Dijkstra、Floyd、Bellman-Ford/SPFA、拓扑排序、LCA
	hasDijkstra := reHeapType.MatchString(cleaned) && reDistArray.MatchString(cleaned)
	if hasDijkstra {
		add("dijkstra", "Dijkstra(堆优化松弛)", 0.95, false, "dijkstra", "Dijkstra")
	}
	if reFloydRelax.MatchString(cleaned) {
		add("floyd", "Floyd(三重状态松弛)", 0.95, false, "floyd", "Floyd")
	}
	hasSPFA := !hasDijkstra && reSPFAInQueue.MatchString(cleaned) && reDistArray.MatchString(cleaned)
	if hasSPFA {
		add("spfa", "Bellman-Ford/SPFA(队列松弛)", 0.92, false, "bellman-ford", "Bellman–Ford")
	}
	hasTopo := reTopoIndeg.MatchString(cleaned) && reQueueType.MatchString(cleaned)
	if hasTopo {
		add("toposort", "拓扑排序(入度队列)", 0.95, false, "拓扑排序")
	}
	hasLCA := reLCATable.MatchString(cleaned) && reLCADepth.MatchString(cleaned)
	if hasLCA {
		add("lca", "LCA(倍增祖先)", 0.94, false, "lca", "最近公共祖先")
	}

	// 3. 二分查找：二分答案 vs 有序定位
	hasBinLoop := reBinaryLoop.MatchString(cleaned) && reMidCalc.MatchString(cleaned)
	if hasBinLoop && reBinaryCheck.MatchString(cleaned) {
		add("binary_answer", "二分判定(check)", 0.96, false, "binary-answer", "二分答案")
	} else if reBinaryBound.MatchString(cleaned) || hasBinLoop {
		add("binary_position", "二分有序定位", 0.90, false, "binary-position", "有序定位")
	}

	// 4. 数论与线性代数：矩阵快速幂、模快速幂、GCD、素数筛、组合数
	hasPowLoop := (reShiftHalf.MatchString(cleaned) && reBitOdd.MatchString(cleaned)) || reFastPowName.MatchString(cleaned)
	if hasPowLoop && reMatrixMul.MatchString(cleaned) {
		add("matrix_pow", "矩阵快速幂", 0.96, false, "matrix-power", "矩阵快速幂")
	} else if hasPowLoop && strings.Contains(cleaned, "%") {
		add("mod_pow", "快速幂取模", 0.93, true, "modular-power", "模快速幂")
	}
	if reGCDCall.MatchString(cleaned) {
		add("gcd", "欧几里得算法(gcd)", 0.92, true, "gcd", "欧几里得算法")
	}
	if reSieveMark.MatchString(cleaned) && reSieveMult.MatchString(cleaned) {
		add("sieve", "素数筛法", 0.94, false, "sieve", "素数筛")
	}
	if reCombFact.MatchString(cleaned) || reCombPascal.MatchString(cleaned) {
		add("combination", "组合数计算", 0.93, false, "combination", "组合数")
	}

	// 5. 字符串：KMP、字典树、字符串哈希
	if reKMPNext.MatchString(cleaned) {
		add("kmp", "KMP(失配指针)", 0.95, false, "kmp", "KMP")
	}
	if reTrieNode.MatchString(cleaned) {
		add("trie", "字典树(Trie)", 0.95, false, "trie", "字典树")
	}
	if reStringHash.MatchString(cleaned) {
		add("string_hash", "字符串多项式哈希", 0.93, false, "string-hash", "字符串哈希")
	}

	// 6. 动态规划专项：数位 DP、状态压缩 DP、区间 DP、树形 DP、背包、线性 DP
	specificDP := false
	hasDigitDP := reDigitDP.MatchString(cleaned)
	if hasDigitDP {
		specificDP = true
		add("digit_dp", "数位DP(记忆化搜索)", 0.96, false, "digit-dp", "数位 DP")
	}
	if reBitmaskShift.MatchString(cleaned) && reDPArray.MatchString(cleaned) {
		specificDP = true
		add("bitmask_dp", "状态压缩DP(位掩码)", 0.94, false, "状态压缩")
	}
	if reIntervalDP.MatchString(cleaned) && reDPArray.MatchString(cleaned) {
		specificDP = true
		add("interval_dp", "区间DP(长度枚举)", 0.95, false, "interval-dp", "区间 DP")
	}
	hasTreeDP := reTreeDP.MatchString(cleaned) && reTreeDPState.MatchString(cleaned)
	if hasTreeDP {
		specificDP = true
		add("tree_dp", "树形DP(子树状态合并)", 0.94, false, "tree-dp", "树形 DP")
	}
	if reKnapsackSub.MatchString(cleaned) {
		specificDP = true
		if reKnapsack01.MatchString(cleaned) {
			add("knapsack_01", "0/1背包(逆序容量)", 0.94, false, "knapsack-01", "0/1 背包")
		} else {
			add("knapsack_complete", "完全背包(正序容量)", 0.90, false, "knapsack-complete", "完全背包")
		}
	}
	if !specificDP && !hasSegTree && reDPArray.MatchString(cleaned) && (strings.Contains(cleaned, "max(") || strings.Contains(cleaned, "min(") || strings.Contains(cleaned, "+=")) {
		add("sequence_dp", "动态规划递推", 0.86, false, "sequence-dp", "序列递推", "dp")
	}

	// 7. 单调结构与滑窗双指针
	hasMonoQ := reMonoQueueHand.MatchString(cleaned) || (reDequeOps.MatchString(cleaned) && reMonoWhile.MatchString(cleaned))
	if hasMonoQ {
		add("monotonic_queue", "单调队列", 0.94, false, "monotonic-queue", "单调队列")
	} else if reStackOps.MatchString(cleaned) && reMonoWhile.MatchString(cleaned) {
		add("monotonic_stack", "单调栈", 0.93, false, "monotonic-stack", "单调栈")
	} else if reSlidingWhile.MatchString(cleaned) {
		add("sliding_window", "滑动窗口(双指针收缩)", 0.89, false, "sliding-window", "滑动窗口", "two-pointers")
	}

	// 8. 搜索与递归：BFS（含状态哈希表广搜）、DFS（含 dfsXxx/backtrack 命名）与一般自/互递归
	hasBFS := false
	if !hasDijkstra && !hasSPFA && !hasTopo && !hasMonoQ && reQueueType.MatchString(cleaned) {
		if reVisArray.MatchString(cleaned) {
			hasBFS = true
			add("bfs", "广度优先搜索(队列层序)", 0.90, false, "bfs", "BFS")
		} else if reQueuePop.MatchString(cleaned) && reStateDistMap.MatchString(cleaned) {
			hasBFS = true
			add("bfs", "广度优先搜索(状态队列)", 0.91, false, "bfs", "BFS")
		}
	}
	hasDFS := false
	if !hasDigitDP && !hasTreeDP && !hasLCA && !hasSegTree && reDFSFunc.MatchString(cleaned) {
		hasDFS = true
		add("dfs", "深度优先搜索(递归)", 0.88, false, "dfs", "DFS")
	}
	if !hasDigitDP && !hasTreeDP && !hasLCA && !hasSegTree && !hasDFS && !hasBFS && detectGeneralRecursion(cleaned) {
		add("recursion", "递归求解(自/互递归)", 0.87, false, "递归")
	}

	// 9. 序列基础工具：差分与前缀和（在存在高阶主算法时自动转为 requires 辅助依赖角色）
	if reDiffUpdate.MatchString(cleaned) {
		add("difference_array", "差分", 0.93, true, "difference-array", "差分")
	}
	if rePrefixSum.MatchString(cleaned) {
		add("prefix_sum", "前缀和", 0.93, true, "prefix-sum", "前缀和")
	}

	return hits
}

// detectGeneralRecursion 检测参考标程中一般自定义函数的自递归或互递归调用（如递归下降解析）
func detectGeneralRecursion(cleaned string) bool {
	locs := reFuncDef.FindAllStringSubmatchIndex(cleaned, -1)
	if len(locs) == 0 {
		return false
	}
	ignored := map[string]bool{
		"main": true, "solve": true, "check": true, "valid": true, "init": true,
		"read": true, "print": true, "cmp": true, "gcd": true, "lcm": true,
		"find": true, "merge": true, "unite": true, "pushup": true, "pushdown": true,
		"build": true, "update": true, "query": true, "modify": true,
	}
	type fnSlice struct {
		name string
		body string
	}
	fns := make([]fnSlice, 0, len(locs))
	nameSet := map[string]bool{}
	for i, loc := range locs {
		name := cleaned[loc[2]:loc[3]]
		if ignored[strings.ToLower(name)] || len(name) < 2 {
			continue
		}
		start := loc[1]
		end := len(cleaned)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		if start < end {
			fns = append(fns, fnSlice{name: name, body: cleaned[start:end]})
			nameSet[name] = true
		}
	}
	if len(fns) == 0 {
		return false
	}
	// 构建自定义函数间的调用邻接表，识别直接自递归或两函数互递归
	calls := make(map[string]map[string]bool, len(fns))
	for _, fn := range fns {
		if calls[fn.name] == nil {
			calls[fn.name] = map[string]bool{}
		}
		for target := range nameSet {
			reCall, err := regexp.Compile(`\b` + regexp.QuoteMeta(target) + `\s*\(`)
			if err != nil {
				continue
			}
			if reCall.MatchString(fn.body) {
				if target == fn.name {
					return true
				}
				calls[fn.name][target] = true
			}
		}
	}
	for a, outs := range calls {
		for b := range outs {
			if calls[b][a] {
				return true
			}
		}
	}
	return false
}

// extractTagPhraseConcepts 对未精确命中的复合标签和描述性短语标签进行安全切分与高特异性专有词提取
func extractTagPhraseConcepts(rawTags string, matcher *CatalogMatcher, tagMatchedIDs map[uint]bool) ([]DetectedConceptSignal, []string) {
	if matcher == nil || strings.TrimSpace(rawTags) == "" {
		return nil, nil
	}
	specialExact := map[string][]string{
		"0/1 背包":  {"knapsack-01", "0/1 背包"},
		"0/1背包":   {"knapsack-01", "0/1 背包"},
		"0/1 bfs": {"bfs", "BFS"},
		"0/1bfs":  {"bfs", "BFS"},
	}

	var out []DetectedConceptSignal
	var labels []string
	seenCID := map[uint]bool{}
	addConcept := func(c KnowledgeConcept, conf float64, signal string) {
		if tagMatchedIDs[c.ID] || seenCID[c.ID] {
			return
		}
		seenCID[c.ID] = true
		out = append(out, DetectedConceptSignal{
			ConceptID:  c.ID,
			Key:        c.Key,
			Name:       c.Name,
			Role:       "practice",
			Weight:     0.92,
			Confidence: conf,
			Source:     "code_ast",
			Signal:     signal,
		})
		labels = append(labels, c.Name)
	}

	for _, tag := range QuestionTags(rawTags) {
		if c, ok := matcher.Lookup(tag); ok && tagMatchedIDs[c.ID] {
			continue
		}
		lowerTag := strings.ToLower(strings.TrimSpace(tag))
		if lowerTag == "" {
			continue
		}

		// A. 保留含斜杠的专有特例，避免把 0/1 背包、0/1 BFS 拆碎
		if cands, ok := specialExact[lowerTag]; ok {
			if c, found := matcher.Lookup(cands...); found {
				addConcept(c, 0.94, "复合标签("+c.Name+")")
			}
			continue
		}

		// B. 安全子词切分：仅按斜杠、加号、连接符与中文连词切分独立子词，且要求切出子词精确命中字典
		replaced := strings.NewReplacer(
			"与", " ",
			"和", " ",
			"及", " ",
			"/", " ",
			"+", " ",
			"&", " ",
			"（", " ",
			"）", " ",
			"(", " ",
			")", " ",
		).Replace(lowerTag)
		subTokens := strings.Fields(replaced)
		if len(subTokens) > 1 {
			for _, tok := range subTokens {
				normTok := NormalizeSkill(tok)
				if normTok == "" {
					continue
				}
				if c, ok := matcher.Lookup(normTok); ok {
					addConcept(c, 0.92, "复合标签切分("+c.Name+")")
				}
			}
		}

		// C. 高特异性多字专有算法短语表扫描（排除易误判的单字与短词）
		matchedSpecificDP := false
		matchedSpecificKnapsack := false
		matchedMatrixPow := false
		for _, pat := range tagPhraseExplicitPatterns {
			hit := false
			for _, kw := range pat.keywords {
				if strings.Contains(lowerTag, strings.ToLower(kw)) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
			// 若已命中更具体的专有子概念，避免再额外挂载泛化父概念
			if pat.label == "背包问题" && matchedSpecificKnapsack {
				continue
			}
			if pat.label == "动态规划" && matchedSpecificDP {
				continue
			}
			if pat.label == "快速幂/逆元" && matchedMatrixPow {
				continue
			}
			if c, ok := matcher.Lookup(pat.candidates...); ok {
				addConcept(c, 0.90, "短语标签("+pat.label+")")
				switch pat.label {
				case "数位DP", "区间DP", "树形DP", "状态压缩":
					matchedSpecificDP = true
				case "0/1背包", "完全背包":
					matchedSpecificKnapsack = true
				case "矩阵快速幂":
					matchedMatrixPow = true
				}
			}
		}
	}
	return out, labels
}

// isSimulationFallbackQuestion 在未命中其他专项算法时，依据日期/规则模拟特征做兜底识别
func isSimulationFallbackQuestion(q Question, cleanedCode string) bool {
	if cleanedCode != "" {
		if reDateMonthArr.MatchString(cleanedCode) || reLeapYearCond.MatchString(cleanedCode) || reGridDirArr.MatchString(cleanedCode) {
			return true
		}
	}
	titleAndTags := strings.ToLower(q.Title + " " + q.Tags)
	for _, kw := range []string{"日期", "日历", "钟表", "时间差", "excel", "拉马车", "报数", "牌局", "模拟"} {
		if strings.Contains(titleAndTags, kw) {
			return true
		}
	}
	return false
}

// extractDataScaleTokens 从题面中识别数据规模分桶标签
func extractDataScaleTokens(statement string) (tokens []string, labels []string) {
	if strings.TrimSpace(statement) == "" {
		return nil, nil
	}
	add := func(tok, label string) {
		tokens = append(tokens, tok)
		labels = append(labels, label)
	}
	if reScale1e18.MatchString(statement) {
		add("scale:1e18", "1e18")
	}
	if reScale1e9.MatchString(statement) {
		add("scale:1e9", "1e9")
	}
	if reScale1e6.MatchString(statement) {
		add("scale:1e6", "1e6")
	} else if reScale1e5.MatchString(statement) {
		add("scale:1e5", "1e5")
	}
	if reScaleSmall.MatchString(statement) {
		add("scale:n<=20", "n<=20")
	} else if reScale500.MatchString(statement) {
		add("scale:n<=500", "n<=500")
	} else if reScale5000.MatchString(statement) {
		add("scale:n<=5000", "n<=5000")
	}
	return tokens, labels
}

// AnalyzeQuestionCoordinate 执行三源特征融合分析，计算题目的四维坐标与自动概念关联候选
func AnalyzeQuestionCoordinate(q Question, ref *QuestionReference, existingLinks []QuestionConcept, matcher *CatalogMatcher) CoordinateAnalysisResult {
	var editorial, solCode, solLang string
	if ref != nil {
		editorial = ref.Editorial
		solCode = ref.SolutionCode
		solLang = ref.SolutionLang
	}

	fingerprint := map[string]float64{}
	var tagSignalNames []string
	var astSignalNames []string
	var editorialSignalNames []string

	// 1. 记录已有非 code_ast 的有效概念（如人工指定或已同步的标签概念）
	existingConceptIDs := map[uint]string{}
	tagMatchedIDs := map[uint]bool{}
	for _, link := range existingLinks {
		if link.ReviewStatus == "approved" && link.Source != "code_ast" {
			existingConceptIDs[link.ConceptID] = link.Role
		}
	}
	for _, tag := range QuestionTags(q.Tags) {
		if c, ok := matcher.Lookup(tag); ok {
			tagMatchedIDs[c.ID] = true
			tagSignalNames = append(tagSignalNames, c.Name)
			fingerprint["concept:"+c.Key] = 1.0
		}
	}

	// 2. 扫描参考标程静态算法结构特征
	cleanedCode, codeLines, maxDepth := stripCodeNoise(solCode, solLang)
	astHits := scanSolutionAST(cleanedCode)

	// 判断是否同时命中了非辅助工具类的核心主算法（决定前缀和/差分等是否降级为 requires）
	hasPrimaryAlgorithm := false
	for cid, role := range existingConceptIDs {
		if role == "practice" || role == "assesses" {
			if c, ok := matcher.ByID[cid]; ok && c.Key != "prefix-sum" && c.Key != "difference-array" && c.Key != "gcd" && c.Key != "modular-power" {
				hasPrimaryAlgorithm = true
			}
		}
	}
	for _, h := range astHits {
		fingerprint["ast:"+h.token] = 0.65
		astSignalNames = append(astSignalNames, h.label)
		if !h.isTool {
			if _, ok := matcher.Lookup(h.candidates...); ok {
				hasPrimaryAlgorithm = true
			}
		}
	}

	// 2.5 解析复合标签与蓝桥杯描述性短语标签（严守精确切分与高特异性专有短语规则）
	phraseHits, phraseSignalNames := extractTagPhraseConcepts(q.Tags, matcher, tagMatchedIDs)
	if len(phraseSignalNames) > 0 {
		tagSignalNames = append(tagSignalNames, phraseSignalNames...)
	}

	// 3. 构建 code_ast 自动概念关联候选（含复合短语标签、标程 AST 指纹与私有题解显式专有术语）
	autoMap := map[uint]DetectedConceptSignal{}
	for _, sig := range phraseHits {
		if sig.Key != "prefix-sum" && sig.Key != "difference-array" && sig.Key != "gcd" && sig.Key != "modular-power" {
			hasPrimaryAlgorithm = true
		}
		if fingerprint["concept:"+sig.Key] < sig.Weight {
			fingerprint["concept:"+sig.Key] = sig.Weight
		}
		autoMap[sig.ConceptID] = sig
	}
	for _, h := range astHits {
		c, ok := matcher.Lookup(h.candidates...)
		if !ok {
			continue
		}
		role := "practice"
		weight := 1.0
		if h.isTool && hasPrimaryAlgorithm && !tagMatchedIDs[c.ID] {
			role = "requires"
			weight = 0.35
		} else if hasPrimaryAlgorithm && len(astHits) > 1 {
			weight = 0.90
		}
		if role == "requires" {
			if fingerprint["concept:"+c.Key] < 0.45 {
				fingerprint["concept:"+c.Key] = 0.45
			}
		} else {
			fingerprint["concept:"+c.Key] = 1.0
		}
		if prev, exists := autoMap[c.ID]; !exists || (prev.Role == "requires" && role == "practice") {
			autoMap[c.ID] = DetectedConceptSignal{
				ConceptID:  c.ID,
				Key:        c.Key,
				Name:       c.Name,
				Role:       role,
				Weight:     weight,
				Confidence: h.confidence,
				Source:     "code_ast",
				Signal:     h.label,
			}
		}
	}

	if strings.TrimSpace(editorial) != "" {
		lowerEd := strings.ToLower(editorial)
		var edHits []KnowledgeConcept
		for _, pat := range editorialExplicitPatterns {
			matched := false
			for _, kw := range pat.keywords {
				if strings.Contains(lowerEd, strings.ToLower(kw)) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			if c, ok := matcher.Lookup(pat.candidates...); ok {
				edHits = append(edHits, c)
				editorialSignalNames = append(editorialSignalNames, pat.label)
			}
		}
		for _, c := range edHits {
			if c.Key != "prefix-sum" && c.Key != "difference-array" {
				hasPrimaryAlgorithm = true
			}
		}
		for _, c := range edHits {
			if _, already := autoMap[c.ID]; already {
				continue
			}
			role := "practice"
			weight := 0.90
			if (c.Key == "prefix-sum" || c.Key == "difference-array") && hasPrimaryAlgorithm && !tagMatchedIDs[c.ID] {
				role = "requires"
				weight = 0.35
			} else if len(edHits) == 1 && len(autoMap) == 0 {
				weight = 1.0
			}
			if fingerprint["concept:"+c.Key] < weight {
				fingerprint["concept:"+c.Key] = weight
			}
			autoMap[c.ID] = DetectedConceptSignal{
				ConceptID:  c.ID,
				Key:        c.Key,
				Name:       c.Name,
				Role:       role,
				Weight:     weight,
				Confidence: 0.88,
				Source:     "code_ast",
				Signal:     "题解术语(" + c.Name + ")",
			}
		}
	}

	// 3.5 模拟题特征兜底识别：仅在未识别出任何其他主算法概念时，对典型日期/规则模拟题自动归入「模拟」
	if len(existingConceptIDs) == 0 && len(autoMap) == 0 && isSimulationFallbackQuestion(q, cleanedCode) {
		if simConcept, ok := matcher.Lookup("simulation", "模拟"); ok {
			fingerprint["concept:"+simConcept.Key] = 0.85
			autoMap[simConcept.ID] = DetectedConceptSignal{
				ConceptID:  simConcept.ID,
				Key:        simConcept.Key,
				Name:       simConcept.Name,
				Role:       "practice",
				Weight:     0.85,
				Confidence: 0.84,
				Source:     "code_ast",
				Signal:     "模拟特征(日期/规则模拟)",
			}
			astSignalNames = append(astSignalNames, "模拟特征(日期/规则模拟)")
		}
	}

	// 汇总最终生效的主概念数 K 与辅助概念数 R
	primarySet := map[uint]bool{}
	requiresSet := map[uint]bool{}
	for cid, role := range existingConceptIDs {
		if c, ok := matcher.ByID[cid]; ok {
			if role == "requires" {
				requiresSet[cid] = true
				if fingerprint["concept:"+c.Key] < 0.45 {
					fingerprint["concept:"+c.Key] = 0.45
				}
			} else {
				primarySet[cid] = true
				fingerprint["concept:"+c.Key] = 1.0
			}
		}
	}

	autoList := make([]DetectedConceptSignal, 0, len(autoMap))
	for cid, sig := range autoMap {
		if _, exists := existingConceptIDs[cid]; exists {
			continue
		}
		autoList = append(autoList, sig)
		if !q.ManualConcepts {
			if sig.Role == "requires" {
				requiresSet[cid] = true
			} else {
				primarySet[cid] = true
			}
		}
	}
	sort.Slice(autoList, func(i, j int) bool {
		if autoList[i].Role != autoList[j].Role {
			return autoList[i].Role < autoList[j].Role
		}
		return autoList[i].ConceptID < autoList[j].ConceptID
	})

	// 4. 提取题面数据规模与核心特征词袋
	fullText := q.Title + "\n" + q.Content
	scaleTokens, scaleLabels := extractDataScaleTokens(fullText)
	for _, tok := range scaleTokens {
		fingerprint[tok] = 0.35
	}
	lowerText := strings.ToLower(fullText)
	for _, kw := range statementFeatureKeywords {
		if strings.Contains(lowerText, kw) {
			fingerprint["kw:"+kw] = 0.25
		}
	}
	if codeLines > 0 {
		switch {
		case codeLines <= 30:
			fingerprint["code:short"] = 0.20
		case codeLines <= 75:
			fingerprint["code:medium"] = 0.20
		default:
			fingerprint["code:long"] = 0.25
		}
	}
	normalizeSparseVector(fingerprint)
	fpBytes, _ := json.Marshal(fingerprint)

	// 5. 计算纯净度 Purity、教学阶梯 Stage 与先验难度 PriorDifficulty
	kPrimary := len(primarySet)
	rAux := len(requiresSet)
	purity := 1.0
	if kPrimary > 1 {
		purity = math.Round((1.0/math.Sqrt(float64(kPrimary)))*100) / 100
	}

	diffBucket := classifyDifficultyBucket(q.Difficulty)
	stage := 2
	switch {
	case diffBucket == "hard" || (kPrimary >= 2 && rAux >= 1) || kPrimary >= 3 || codeLines >= 95 || maxDepth >= 6:
		stage = 3
	case kPrimary <= 1 && rAux == 0 && (diffBucket == "easy" || (diffBucket == "unknown" && (codeLines == 0 || codeLines <= 45))):
		stage = 1
	default:
		stage = 2
	}

	baseDiff := 0.48
	switch diffBucket {
	case "easy":
		baseDiff = 0.25
	case "medium":
		baseDiff = 0.55
	case "hard":
		baseDiff = 0.82
	}
	adj := 0.0
	if kPrimary > 1 {
		adj += 0.06 * float64(kPrimary-1)
	}
	if rAux > 0 {
		adj += 0.04 * float64(rAux)
	}
	if codeLines > 50 {
		adj += math.Min(0.10, float64(codeLines-50)*0.0015)
	} else if codeLines > 0 && codeLines < 25 {
		adj -= 0.03
	}
	priorDiff := math.Round(clampRange(baseDiff+adj, 0.10, 0.95)*100) / 100

	// 6. 生成中文可解释识别依据
	var signalParts []string
	if len(tagSignalNames) > 0 {
		signalParts = append(signalParts, "标签匹配: "+strings.Join(uniqueStrings(tagSignalNames), "+"))
	}
	if len(astSignalNames) > 0 {
		signalParts = append(signalParts, "标程特征: "+strings.Join(uniqueStrings(astSignalNames), "+"))
	}
	if len(astSignalNames) == 0 && len(editorialSignalNames) > 0 {
		signalParts = append(signalParts, "题解特征: "+strings.Join(uniqueStrings(editorialSignalNames), "+"))
	}
	if len(scaleLabels) > 0 {
		signalParts = append(signalParts, "数据规模: "+strings.Join(uniqueStrings(scaleLabels), "/"))
	}
	if len(signalParts) == 0 && kPrimary > 0 {
		signalParts = append(signalParts, "人工概念归类")
	}
	if len(signalParts) == 0 {
		signalParts = append(signalParts, "待补充算法特征")
	}
	signals := strings.Join(signalParts, "；")
	if len([]rune(signals)) > 240 {
		runes := []rune(signals)
		signals = string(runes[:240])
	}

	reviewNeeded := (kPrimary + rAux) == 0

	return CoordinateAnalysisResult{
		Coordinate: QuestionCoordinate{
			QuestionID:      q.Id,
			Stage:           stage,
			PriorDifficulty: priorDiff,
			Purity:          purity,
			FingerprintJSON: string(fpBytes),
			DetectedSignals: signals,
			ReviewNeeded:    reviewNeeded,
			UpdatedAt:       time.Now(),
		},
		AutoConcepts: autoList,
	}
}

func classifyDifficultyBucket(difficulty string) string {
	switch strings.ToLower(strings.TrimSpace(difficulty)) {
	case "简单", "easy", "simple":
		return "easy"
	case "中等", "medium":
		return "medium"
	case "困难", "hard":
		return "hard"
	default:
		return "unknown"
	}
}

func normalizeSparseVector(vec map[string]float64) {
	if len(vec) == 0 {
		return
	}
	sumSq := 0.0
	for _, v := range vec {
		sumSq += v * v
	}
	if sumSq <= 1e-12 {
		return
	}
	norm := math.Sqrt(sumSq)
	for k, v := range vec {
		vec[k] = math.Round((v/norm)*10000) / 10000
	}
}

func clampRange(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func isMissingTableError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "doesn't exist")
}

// SyncQuestionCoordinateOnSave 在题目保存钩子中自动读取既有参考标程并同步四维坐标
func SyncQuestionCoordinateOnSave(tx *gorm.DB, q Question) error {
	if q.Id <= 0 {
		return nil
	}
	sqlDB, _ := tx.DB()
	var ref *QuestionReference
	if !IsMissingRefTable(sqlDB) {
		var row QuestionReference
		err := tx.Where("question_id = ?", q.Id).Limit(1).Find(&row).Error
		if err != nil {
			if isMissingTableError(err) {
				MarkMissingRefTable(sqlDB)
			} else {
				return err
			}
		} else if row.QuestionID != 0 {
			ref = &row
		}
	}
	_, err := SyncQuestionCoordinate(tx, q, ref)
	return err
}

// SyncQuestionCoordinate 根据题目、题解与标程同步落库 code_ast 自动概念关联和四维知识坐标
func SyncQuestionCoordinate(tx *gorm.DB, q Question, ref *QuestionReference) (*QuestionCoordinate, error) {
	if q.Id <= 0 {
		return nil, nil
	}
	matcher, err := LoadCatalogMatcher(tx)
	if err != nil {
		return nil, err
	}
	var existingLinks []QuestionConcept
	if err := tx.Where("question_id = ?", q.Id).Find(&existingLinks).Error; err != nil {
		if !isMissingTableError(err) {
			return nil, err
		}
	}

	res := AnalyzeQuestionCoordinate(q, ref, existingLinks, matcher)

	// 仅在非人工冻结模式下自动维护 code_ast 概念关联
	if !q.ManualConcepts {
		if err := tx.Where("question_id = ? AND source = ?", q.Id, "code_ast").Delete(&QuestionConcept{}).Error; err != nil && !isMissingTableError(err) {
			return nil, err
		}
		if len(res.AutoConcepts) > 0 {
			records := make([]QuestionConcept, 0, len(res.AutoConcepts))
			for _, sig := range res.AutoConcepts {
				records = append(records, QuestionConcept{
					QuestionID:   q.Id,
					ConceptID:    sig.ConceptID,
					Role:         sig.Role,
					Weight:       sig.Weight,
					Source:       "code_ast",
					Confidence:   sig.Confidence,
					ReviewStatus: "approved",
					Stage:        res.Coordinate.Stage,
				})
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&records).Error; err != nil && !isMissingTableError(err) {
				return nil, err
			}
		}
	}

	sqlDB, _ := tx.DB()
	if !IsMissingCoordTable(sqlDB) {
		err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "question_id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"stage", "prior_difficulty", "purity", "fingerprint_json",
				"detected_signals", "review_needed", "updated_at",
			}),
		}).Create(&res.Coordinate).Error
		if err != nil {
			if isMissingTableError(err) {
				MarkMissingCoordTable(sqlDB)
			} else {
				return nil, err
			}
		}
	}
	BumpKnowledgeTopoEpoch()
	return &res.Coordinate, nil
}

// RebuildAllQuestionCoordinates 扫描全库题目及参考标程，批量重算四维坐标与自动概念关联
func RebuildAllQuestionCoordinates(db *gorm.DB) (*CoordinateRebuildSummary, error) {
	summary := &CoordinateRebuildSummary{}
	err := db.Transaction(func(tx *gorm.DB) error {
		matcher, err := LoadCatalogMatcher(tx)
		if err != nil {
			return err
		}
		var questions []Question
		if err := tx.Order("id ASC").Find(&questions).Error; err != nil {
			return err
		}
		var refs []QuestionReference
		if err := tx.Find(&refs).Error; err != nil && !isMissingTableError(err) {
			return err
		}
		refMap := make(map[int]*QuestionReference, len(refs))
		for i := range refs {
			r := refs[i]
			refMap[r.QuestionID] = &r
		}

		// 可选读取全局历史提交统计对先验难度进行贝叶斯平滑微调
		type subStat struct {
			QuestionID int
			TotalUsers int64
			SolvedCnt  int64
		}
		statMap := map[int]subStat{}
		if tx.Migrator().HasTable(&Submission{}) {
			var stats []subStat
			_ = tx.Model(&Submission{}).
				Select("question_id, COUNT(DISTINCT user_id) AS total_users, COUNT(DISTINCT CASE WHEN verdict = 'AC' THEN user_id END) AS solved_cnt").
				Where("status = 'completed'").
				Group("question_id").
				Scan(&stats).Error
			for _, st := range stats {
				statMap[st.QuestionID] = st
			}
		}

		// 预读取现有四维坐标记录，用于区分教研人工定稿与旧导入占位残留
		var existingCoords []QuestionCoordinate
		if err := tx.Find(&existingCoords).Error; err != nil && !isMissingTableError(err) {
			return err
		}
		coordMap := make(map[int]QuestionCoordinate, len(existingCoords))
		for _, ec := range existingCoords {
			coordMap[ec.QuestionID] = ec
		}

		for _, q := range questions {
			var links []QuestionConcept
			if err := tx.Where("question_id = ?", q.Id).Find(&links).Error; err != nil {
				return err
			}

			// 安全修复旧异步导入流程残留的 manual_concepts=true 占位状态：
			// 若题目没有任何 source='manual' 的人工概念，且未在收件箱被教研手动确认定稿，则恢复自动扫描模式
			if q.ManualConcepts {
				hasManualLink := false
				for _, l := range links {
					if l.Source == "manual" {
						hasManualLink = true
						break
					}
				}
				confirmedByStudio := strings.Contains(coordMap[q.Id].DetectedSignals, "教研已确认")
				if !hasManualLink && !confirmedByStudio {
					if err := tx.Model(&Question{}).Where("id = ?", q.Id).Update("manual_concepts", false).Error; err != nil {
						return err
					}
					q.ManualConcepts = false
				}
			}

			if !q.ManualConcepts {
				if err := SyncQuestionConcepts(tx, q); err != nil {
					return err
				}
				if err := tx.Where("question_id = ?", q.Id).Find(&links).Error; err != nil {
					return err
				}
			}
			res := AnalyzeQuestionCoordinate(q, refMap[q.Id], links, matcher)
			if st, ok := statMap[q.Id]; ok && st.TotalUsers >= 3 {
				empDiff := 1.0 - float64(st.SolvedCnt)/float64(st.TotalUsers)
				calibrated := (5.0*res.Coordinate.PriorDifficulty + float64(st.TotalUsers)*empDiff) / (5.0 + float64(st.TotalUsers))
				res.Coordinate.PriorDifficulty = math.Round(clampRange(calibrated, 0.10, 0.95)*100) / 100
			}

			if !q.ManualConcepts {
				if err := tx.Where("question_id = ? AND source = ?", q.Id, "code_ast").Delete(&QuestionConcept{}).Error; err != nil {
					return err
				}
				if len(res.AutoConcepts) > 0 {
					records := make([]QuestionConcept, 0, len(res.AutoConcepts))
					for _, sig := range res.AutoConcepts {
						records = append(records, QuestionConcept{
							QuestionID:   q.Id,
							ConceptID:    sig.ConceptID,
							Role:         sig.Role,
							Weight:       sig.Weight,
							Source:       "code_ast",
							Confidence:   sig.Confidence,
							ReviewStatus: "approved",
							Stage:        res.Coordinate.Stage,
						})
					}
					if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&records).Error; err != nil {
						return err
					}
					summary.AutoLinkedQuestions++
				}
			}

			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "question_id"}},
				DoUpdates: clause.AssignmentColumns([]string{
					"stage", "prior_difficulty", "purity", "fingerprint_json",
					"detected_signals", "review_needed", "updated_at",
				}),
			}).Create(&res.Coordinate).Error; err != nil {
				return err
			}

			summary.ProcessedQuestions++
			if res.Coordinate.ReviewNeeded {
				summary.ReviewNeededQuestions++
			}
		}
		if len(questions) > 0 {
			if err := EnqueueKnowledgeProjection(tx); err != nil && !isMissingTableError(err) {
				return err
			}
		}
		return nil
	})
	if err == nil {
		BumpKnowledgeTopoEpoch()
	}
	return summary, err
}

// EnsureInitialCoordinates 在服务启动时幂等初始化全库历史题目的四维坐标
func EnsureInitialCoordinates(db *gorm.DB) error {
	var count int64
	marker := KnowledgeMigration{Key: "question-coordinates-v1"}
	if err := db.Model(&marker).Where("`key` = ?", marker.Key).Count(&count).Error; err != nil || count > 0 {
		return err
	}
	if _, err := RebuildAllQuestionCoordinates(db); err != nil {
		return err
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&marker).Error; err != nil {
		return fmt.Errorf("写入四维坐标迁移标记失败: %w", err)
	}
	return nil
}

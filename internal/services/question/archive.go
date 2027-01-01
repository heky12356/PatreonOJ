package question

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"patreonoj/internal/config"
	"patreonoj/internal/models"
)

const (
	// MaxArchiveSize 为 v1 题包单文件压缩包上限（32 MiB）
	MaxArchiveSize = 32 << 20
	// MaxArchiveSizeV2 为 v2 题包单文件压缩包默认上限（256 MiB，可通过配置文件 import.max_archive_mb 调整）
	MaxArchiveSizeV2 = config.DefaultImportMaxArchiveMB << 20
	// MaxProblemsV2 为 v2 题包单次最多包含的题目数量
	MaxProblemsV2 = 100

	maxExpandedSize      = 64 << 20
	maxExpandedSizeV2    = config.DefaultImportMaxExpandedMB << 20
	maxArchiveEntriesV1  = 1000
	maxArchiveEntriesV2  = 4000
	maxProblemsV1        = 50
	maxProblemsV2        = MaxProblemsV2
	maxStatementSizeV1   = 65535
	maxStatementSizeV2   = 512 << 10
	maxAssetSizeV2       = 8 << 20
	maxSolutionSizeV2    = 256 << 10
	maxProblemIOBytesV2  = config.DefaultImportMaxProblemIOMB << 20
	maxTestCaseSizeV1    = 16 << 20
	maxTestCaseSizeV2    = config.DefaultImportMaxSingleCaseMB << 20
	maxAssetDimension    = 12000
	maxAssetTotalPixels  = 40000000
	maxCasesMetaSizeV2   = 512 << 10
	maxMetadataFileBytes = 64 << 10
)

// CurrentMaxArchiveSizeV2 返回当前生效的 v2 题包压缩包上限字节数（读取后端配置并自动回退默认值）
func CurrentMaxArchiveSizeV2() int64 {
	return config.GetImportConfig().MaxArchiveBytes()
}

// CurrentMaxArchiveMBV2 返回当前生效的 v2 题包压缩包上限（单位：MiB）
func CurrentMaxArchiveMBV2() int {
	return config.GetImportConfig().MaxArchiveMB
}

var packageID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// PackageSummary 为题包预览与异步导入报告的单题摘要，刻意不包含测试数据正文、对象键与私有题解
type PackageSummary struct {
	ID                  int      `json:"id,omitempty"`
	QuestionID          string   `json:"question_id"`
	Title               string   `json:"title"`
	Difficulty          string   `json:"difficulty"`
	TimeLimit           int      `json:"time_limit"`
	MemoryLimit         int      `json:"memory_limit"`
	Tags                []string `json:"tags"`
	Concepts            []string `json:"concepts"`
	AutoConcepts        bool     `json:"auto_concepts"`
	Samples             int      `json:"samples"`
	Hidden              int      `json:"hidden"`
	Assets              int      `json:"assets"`
	HasEditorial        bool     `json:"has_editorial"`
	HasSolution         bool     `json:"has_solution"`
	SolutionLang        string   `json:"solution_lang,omitempty"`
	ExistingPublishedID int      `json:"existing_published_id,omitempty"`
	ExistingDraftCount  int      `json:"existing_draft_count,omitempty"`
	Action              string   `json:"action,omitempty"`
	Verdict             string   `json:"verdict,omitempty"`
	PassedCases         int      `json:"passed_cases,omitempty"`
	TotalCases          int      `json:"total_cases,omitempty"`
	Message             string   `json:"message,omitempty"`
	Statement           string   `json:"statement,omitempty"`
}

type packageMeta struct {
	FormatVersion  int            `json:"format_version"`
	QuestionID     string         `json:"question_id"`
	Title          string         `json:"title"`
	Difficulty     string         `json:"difficulty"`
	TimeLimit      int            `json:"time_limit"`
	MemoryLimit    int            `json:"memory_limit"`
	Tags           []string       `json:"tags"`
	Concepts       []string       `json:"concepts"`
	AutoConcepts   *bool          `json:"auto_concepts"`
	VerifySolution string         `json:"verify_solution"`
	Source         map[string]any `json:"source"`
}

type packageEdge struct {
	From string                          `json:"from"`
	To   string                          `json:"to"`
	Type models.QuestionRelationEdgeType `json:"type"`
}

type packageManifest struct {
	FormatVersion int           `json:"format_version"`
	PackID        string        `json:"pack_id"`
	DefaultTags   []string      `json:"default_tags"`
	Edges         []packageEdge `json:"edges"`
}

type packageCaseMeta struct {
	Name    string `json:"name"`
	Note    string `json:"note"`
	Purpose string `json:"purpose"`
}

type packageCase struct {
	input, output []byte
	hidden        bool
	ordinal       int
	name          string
	note          string
}

type packageAsset struct {
	fileName    string
	objectName  string
	objectKey   string
	contentType string
	data        []byte
}

type packageProblem struct {
	summary      PackageSummary
	editorial    string
	cases        []packageCase
	assets       []packageAsset
	solutionCode string
	solutionLang string
	rawConcepts  []string
	ids          models.IDSelection
}

type parsedPackage struct {
	FormatVersion int
	Manifest      *packageManifest
	Problems      []packageProblem
}

type zipEntryInfo struct {
	file *zip.File
	name string
}

// readPackage 保持对既有单测的兼容入口，直接返回解析后的题目切片
func readPackage(src io.ReaderAt, size int64) ([]packageProblem, error) {
	pkg, err := readPackageArchive(src, size)
	if err != nil {
		return nil, err
	}
	return pkg.Problems, nil
}

// readPackageArchive 直接从 ZIP 只读流解析 v1/v2 题包，绝不落盘解包或执行包内任何文件
func readPackageArchive(src io.ReaderAt, size int64) (*parsedPackage, error) {
	return parsePackageArchive(src, size, true)
}

// readPackageArchiveMetaOnly 完整校验 ZIP 题包与全部测试点内容，但在单题校验完成后立即释放测试数据与插图字节切片以降低预览阶段内存峰值
func readPackageArchiveMetaOnly(src io.ReaderAt, size int64) (*parsedPackage, error) {
	return parsePackageArchive(src, size, false)
}

// parsePackageArchive 按当前生效的容量配置流式校验并解析 v1/v2 题包；keepPayloads 为 false 时仅保留摘要元数据
func parsePackageArchive(src io.ReaderAt, size int64, keepPayloads bool) (*parsedPackage, error) {
	impCfg := config.GetImportConfig()
	maxArchiveV2 := impCfg.MaxArchiveBytes()
	if size <= 0 || size > maxArchiveV2 {
		return nil, fmt.Errorf("ZIP 文件为空或超过 %d MiB", impCfg.MaxArchiveMB)
	}
	z, err := zip.NewReader(src, size)
	if err != nil {
		return nil, errors.New("无法读取 ZIP，请检查压缩包是否完整、未加密")
	}
	if len(z.File) > maxArchiveEntriesV2 {
		return nil, fmt.Errorf("ZIP 内条目不能超过 %d 个", maxArchiveEntriesV2)
	}

	seenNames := make(map[string]struct{}, len(z.File))
	entries := make([]zipEntryInfo, 0, len(z.File))
	var roots []string
	var manifestEntries []zipEntryInfo

	for _, f := range z.File {
		name := strings.TrimSuffix(f.Name, "/")
		if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") || len(name) > 512 || f.Flags&1 != 0 || f.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("ZIP 含不安全的路径、链接或加密文件")
		}
		if f.FileInfo().IsDir() || strings.HasPrefix(name, "__MACOSX/") || path.Base(name) == ".DS_Store" {
			continue
		}
		if !f.Mode().IsRegular() {
			return nil, fmt.Errorf("%s 不是普通文件", name)
		}
		if _, dup := seenNames[name]; dup {
			return nil, fmt.Errorf("重复文件 %s", name)
		}
		seenNames[name] = struct{}{}
		entry := zipEntryInfo{file: f, name: name}
		entries = append(entries, entry)
		switch path.Base(name) {
		case "problem.json":
			roots = append(roots, strings.TrimSuffix(name, "problem.json"))
		case "package.json":
			manifestEntries = append(manifestEntries, entry)
		}
	}

	if len(roots) == 0 {
		return nil, errors.New("题包须包含至少 1 个 problem.json，每题一个目录")
	}
	if len(manifestEntries) > 1 {
		return nil, errors.New("题包最多只能包含一个顶层 package.json")
	}
	sort.Strings(roots)

	// 第一阶段：先轻量读取 package.json 与所有 problem.json，确定题包规范版本（v1 或 v2）
	formatVersion := 1
	var manifest *packageManifest
	manifestName := ""
	var manifestSize int64
	if len(manifestEntries) == 1 {
		manifestName = manifestEntries[0].name
		pkgRoot := strings.TrimSuffix(manifestName, "package.json")
		for _, root := range roots {
			if !strings.HasPrefix(root, pkgRoot) {
				return nil, fmt.Errorf("package.json 所在路径 %s 必须位于所有题目目录的公共顶层", manifestName)
			}
		}
		raw, err := readUTF8ZipFile(manifestEntries[0].file, manifestName, maxMetadataFileBytes)
		if err != nil {
			return nil, err
		}
		m, err := parsePackageManifest(raw)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", manifestName, err)
		}
		manifest = m
		manifestSize = int64(len(raw))
		if m.FormatVersion == 2 {
			formatVersion = 2
		}
	}

	problemVersions := make(map[string]int, len(roots))
	metaFiles := make(map[string][]byte, len(roots))
	for _, entry := range entries {
		if path.Base(entry.name) != "problem.json" {
			continue
		}
		raw, err := readUTF8ZipFile(entry.file, entry.name, maxMetadataFileBytes)
		if err != nil {
			return nil, err
		}
		var ver struct {
			FormatVersion int `json:"format_version"`
		}
		if err := json.Unmarshal(trimUTF8BOM(raw), &ver); err != nil {
			return nil, fmt.Errorf("%s：元数据格式错误：%w", entry.name, err)
		}
		if ver.FormatVersion != 0 && ver.FormatVersion != 1 && ver.FormatVersion != 2 {
			return nil, fmt.Errorf("%s：不支持的 format_version=%d", entry.name, ver.FormatVersion)
		}
		if ver.FormatVersion == 2 {
			formatVersion = 2
		}
		problemVersions[entry.name] = ver.FormatVersion
		metaFiles[entry.name] = raw
	}

	// 按识别出的版本校验整包硬限制
	if formatVersion == 1 {
		if size > MaxArchiveSize {
			return nil, errors.New("ZIP 文件为空或超过 32 MiB")
		}
		if len(z.File) > maxArchiveEntriesV1 {
			return nil, errors.New("ZIP 内条目不能超过 1000 个")
		}
		if len(roots) > maxProblemsV1 {
			return nil, errors.New("题包须包含 1 至 50 个 problem.json，每题一个目录")
		}
		if manifest != nil {
			return nil, errors.New("包含 package.json 的题包须设置 format_version 为 2")
		}
	} else {
		if len(roots) > maxProblemsV2 {
			return nil, fmt.Errorf("v2 题包单次最多包含 %d 道题目", maxProblemsV2)
		}
	}

	// 构建题目目录前缀集合（按路径长度倒序匹配，避免嵌套误判）
	sortedRootsDesc := append([]string(nil), roots...)
	sort.Slice(sortedRootsDesc, func(i, j int) bool {
		return len(sortedRootsDesc[i]) > len(sortedRootsDesc[j])
	})
	matchRoot := func(name string) (string, string, bool) {
		for _, r := range sortedRootsDesc {
			if strings.HasPrefix(name, r) {
				return r, strings.TrimPrefix(name, r), true
			}
		}
		return "", "", false
	}

	// 先按题目目录归组全部条目，确保任何孤立未识别文件在解压大测试点前即被拦截
	problemEntries := make(map[string][]zipEntryInfo, len(roots))
	for _, entry := range entries {
		if entry.name == manifestName {
			continue
		}
		root, _, matched := matchRoot(entry.name)
		if !matched {
			return nil, fmt.Errorf("未识别的文件 %s，请按模板整理目录", entry.name)
		}
		problemEntries[root] = append(problemEntries[root], entry)
	}

	// 第二阶段：按对应版本的单文件上限与内容类型逐题读取并校验，避免在预览阶段同时驻留整包大测试点
	remaining := int64(maxExpandedSize)
	statementLimit := int64(maxStatementSizeV1)
	singleCaseLimit := int64(maxTestCaseSizeV1)
	if formatVersion == 2 {
		remaining = impCfg.MaxExpandedBytes()
		statementLimit = maxStatementSizeV2
		singleCaseLimit = impCfg.MaxSingleCaseBytes()
	}
	if manifestSize > 0 {
		if manifestSize > remaining {
			return nil, fmt.Errorf("%s 超出解压总量限制", manifestName)
		}
		remaining -= manifestSize
	}

	ids := make(map[string]bool, len(roots))
	problems := make([]packageProblem, 0, len(roots))
	for _, root := range roots {
		rootEntries := problemEntries[root]
		textFiles := make(map[string][]byte, len(rootEntries))
		binaryAssets := make(map[string][]byte)
		for _, entry := range rootEntries {
			name := entry.name
			if raw, ok := metaFiles[name]; ok {
				if int64(len(raw)) > remaining {
					return nil, fmt.Errorf("%s 超出解压总量限制", name)
				}
				remaining -= int64(len(raw))
				textFiles[name] = raw
				continue
			}

			rel := strings.TrimPrefix(name, root)
			if formatVersion == 2 && strings.HasPrefix(rel, "assets/") {
				sub := strings.TrimPrefix(rel, "assets/")
				if sub == "" || strings.Contains(sub, "/") {
					return nil, fmt.Errorf("插图路径 %s 不支持多级子目录", name)
				}
				ext := strings.ToLower(path.Ext(sub))
				if ext != ".png" && ext != ".jpg" && ext != ".jpeg" && ext != ".gif" {
					return nil, fmt.Errorf("题面插图 %s 格式不受支持，仅允许 PNG、JPG、JPEG、GIF", name)
				}
				limit := min(remaining, int64(maxAssetSizeV2))
				if entry.file.UncompressedSize64 > uint64(limit) {
					return nil, fmt.Errorf("插图 %s 超出 8 MiB 单图限制或整包解压上限", name)
				}
				data, err := readRawZipFile(entry.file, name, limit)
				if err != nil {
					return nil, err
				}
				remaining -= int64(len(data))
				binaryAssets[name] = data
				continue
			}

			limit := min(remaining, singleCaseLimit)
			switch rel {
			case "statement.md", "editorial.md":
				limit = min(limit, statementLimit)
			case "tests/cases.json":
				if formatVersion == 2 {
					limit = min(limit, maxCasesMetaSizeV2)
				}
			default:
				if formatVersion == 2 && strings.HasPrefix(rel, "solutions/") {
					limit = min(limit, maxSolutionSizeV2)
				}
			}
			if entry.file.UncompressedSize64 > uint64(limit) {
				if formatVersion == 1 {
					return nil, fmt.Errorf("%s 超出单文件限制或解压总量超过 64 MiB", name)
				}
				return nil, fmt.Errorf("%s 超出单文件（%d MiB）限制或解压总量超过 %d MiB", name, impCfg.MaxSingleCaseMB, impCfg.MaxExpandedMB)
			}
			data, err := readUTF8ZipFile(entry.file, name, limit)
			if err != nil {
				return nil, err
			}
			remaining -= int64(len(data))
			textFiles[name] = data
		}

		p, err := readProblem(textFiles, binaryAssets, root, formatVersion, manifest, impCfg)
		if err != nil {
			return nil, fmt.Errorf("%sproblem.json 所在目录：%w", root, err)
		}
		if len(textFiles) > 0 {
			for name := range textFiles {
				return nil, fmt.Errorf("未识别的文件 %s，请按模板整理目录", name)
			}
		}
		if len(binaryAssets) > 0 {
			for name := range binaryAssets {
				return nil, fmt.Errorf("未识别的插图文件 %s，请按模板整理目录", name)
			}
		}
		key := strings.ToLower(p.summary.QuestionID)
		if ids[key] {
			return nil, fmt.Errorf("题包内题号重复：%s", p.summary.QuestionID)
		}
		ids[key] = true
		if !keepPayloads {
			// 预览模式已完成全量安全与容量校验，释放大测试点与插图字节切片以降低内存峰值
			p.cases = nil
			p.assets = nil
			p.editorial = ""
			p.solutionCode = ""
		}
		problems = append(problems, p)
	}

	return &parsedPackage{
		FormatVersion: formatVersion,
		Manifest:      manifest,
		Problems:      problems,
	}, nil
}

func readRawZipFile(f *zip.File, name string, limit int64) ([]byte, error) {
	if limit < 0 {
		return nil, fmt.Errorf("%s 超出整包解压上限", name)
	}
	r, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("无法打开 %s", name)
	}
	data, readErr := io.ReadAll(io.LimitReader(r, limit+1))
	r.Close()
	if readErr != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("%s 损坏或超出大小限制", name)
	}
	return data, nil
}

func readUTF8ZipFile(f *zip.File, name string, limit int64) ([]byte, error) {
	data, err := readRawZipFile(f, name, limit)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("%s 损坏、过大或不是 UTF-8 文本", name)
	}
	return data, nil
}

func trimUTF8BOM(data []byte) []byte {
	return bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
}

func parsePackageManifest(raw []byte) (*packageManifest, error) {
	var m packageManifest
	dec := json.NewDecoder(bytes.NewReader(trimUTF8BOM(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("package.json 格式错误：%w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("package.json 只能包含一个 JSON 对象")
	}
	if m.FormatVersion != 0 && m.FormatVersion != 2 {
		return nil, fmt.Errorf("package.json 的 format_version 必须为 2（收到 %d）", m.FormatVersion)
	}
	if m.FormatVersion == 0 {
		m.FormatVersion = 2
	}
	if len(m.DefaultTags) > 100 {
		return nil, errors.New("package.json 的 default_tags 不能超过 100 个")
	}
	for _, tag := range m.DefaultTags {
		if tag != strings.TrimSpace(tag) || len(models.QuestionTags(tag)) != 1 || strings.ContainsAny(tag, ",，;；|、\r\n\\") {
			return nil, errors.New("default_tags 每项须为 1 至 128 个字符的独立标签")
		}
	}
	if len(m.Edges) > 1000 {
		return nil, errors.New("package.json 的 edges 不能超过 1000 条")
	}
	for _, edge := range m.Edges {
		if !packageID.MatchString(edge.From) || !packageID.MatchString(edge.To) || edge.From == edge.To {
			return nil, fmt.Errorf("关系边题号无效：%s -> %s", edge.From, edge.To)
		}
		if !edge.Type.Valid() {
			return nil, fmt.Errorf("关系边类型无效：%s", edge.Type)
		}
	}
	return &m, nil
}

func readProblem(files map[string][]byte, binaryAssets map[string][]byte, root string, formatVersion int, manifest *packageManifest, impCfg config.ImportConfig) (packageProblem, error) {
	var p packageProblem
	take := func(name string) []byte {
		data := files[root+name]
		delete(files, root+name)
		return trimUTF8BOM(data)
	}
	meta := packageMeta{TimeLimit: 2000, MemoryLimit: 256, Difficulty: "简单", Tags: []string{}, Concepts: []string{}}
	dec := json.NewDecoder(bytes.NewReader(take("problem.json")))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&meta); err != nil {
		return p, fmt.Errorf("元数据格式错误：%w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return p, errors.New("元数据只能包含一个 JSON 对象")
	}
	if formatVersion == 1 && (meta.AutoConcepts != nil || strings.TrimSpace(meta.VerifySolution) != "" || meta.Source != nil) {
		return p, errors.New("v1 题包不支持 v2 扩展字段，请设置 format_version 为 2")
	}
	meta.Title = strings.TrimSpace(meta.Title)
	if !packageID.MatchString(meta.QuestionID) {
		return p, errors.New("question_id 须为 1 至 64 位字母、数字、下划线或连字符，以字母或数字开头")
	}
	if meta.Title == "" || len([]rune(meta.Title)) > 200 {
		return p, errors.New("title 须为 1 至 200 个字符")
	}
	if meta.Difficulty != "简单" && meta.Difficulty != "中等" && meta.Difficulty != "困难" {
		return p, errors.New("difficulty 须为简单、中等或困难")
	}
	if meta.TimeLimit < 1 || meta.TimeLimit > 600000 || meta.MemoryLimit < 1 || meta.MemoryLimit > 8192 {
		return p, errors.New("时间限制须为 1–600000 ms，内存限制须为 1–8192 MB")
	}
	if len(meta.Concepts) > 100 || len(meta.Tags) > 100 {
		return p, errors.New("分类和标签各不能超过 100 个")
	}

	mergedTags := make([]string, 0, len(meta.Tags))
	seenTags := make(map[string]struct{}, len(meta.Tags))
	addTag := func(tag string) error {
		if tag != strings.TrimSpace(tag) || len(models.QuestionTags(tag)) != 1 || strings.ContainsAny(tag, ",，;；|、\r\n\\") {
			return errors.New("tags 每项须为 1 至 128 个字符的独立标签")
		}
		norm := models.NormalizeSkill(tag)
		if _, ok := seenTags[norm]; !ok {
			seenTags[norm] = struct{}{}
			mergedTags = append(mergedTags, tag)
		}
		return nil
	}
	if manifest != nil {
		for _, tag := range manifest.DefaultTags {
			if err := addTag(tag); err != nil {
				return p, err
			}
		}
	}
	for _, tag := range meta.Tags {
		if err := addTag(tag); err != nil {
			return p, err
		}
	}
	for _, name := range meta.Concepts {
		if strings.TrimSpace(name) == "" || len([]rune(name)) > 128 {
			return p, errors.New("concepts 中的分类名称须为 1 至 128 个字符")
		}
	}

	autoConcepts := false
	if formatVersion == 2 {
		autoConcepts = true
		if meta.AutoConcepts != nil {
			autoConcepts = *meta.AutoConcepts
		}
	}

	statement := string(take("statement.md"))
	if strings.TrimSpace(statement) == "" {
		return p, errors.New("缺少 statement.md 或题面为空")
	}
	p.editorial = string(take("editorial.md"))
	p.rawConcepts = append([]string(nil), meta.Concepts...)
	p.summary = PackageSummary{
		QuestionID:   meta.QuestionID,
		Title:        meta.Title,
		Difficulty:   meta.Difficulty,
		TimeLimit:    meta.TimeLimit,
		MemoryLimit:  meta.MemoryLimit,
		Tags:         mergedTags,
		Concepts:     append([]string(nil), meta.Concepts...),
		AutoConcepts: autoConcepts,
		Statement:    statement,
		HasEditorial: strings.TrimSpace(p.editorial) != "",
	}

	// v2 支持解析 tests/cases.json 测试点说明元数据
	caseNotes := map[string]string{}
	if formatVersion == 2 {
		if rawCasesMeta, ok := files[root+"tests/cases.json"]; ok {
			delete(files, root+"tests/cases.json")
			var items []packageCaseMeta
			if err := json.Unmarshal(trimUTF8BOM(rawCasesMeta), &items); err != nil {
				return p, fmt.Errorf("tests/cases.json 格式错误：%w", err)
			}
			for _, item := range items {
				key := strings.TrimSpace(item.Name)
				if key == "" {
					continue
				}
				note := strings.TrimSpace(item.Note)
				if note == "" {
					note = strings.TrimSpace(item.Purpose)
				}
				note = truncateRunes(note, 255)
				caseNotes[key] = note
				trimmed := strings.TrimSuffix(strings.TrimPrefix(key, "tests/"), ".in")
				if trimmed != "" {
					caseNotes[trimmed] = note
				}
			}
		}
	}

	var totalProblemIO int64
	for _, dir := range []string{"samples/", "tests/"} {
		prefix := root + dir
		var names []string
		for name := range files {
			if strings.HasPrefix(name, prefix) && !strings.Contains(strings.TrimPrefix(name, prefix), "/") {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			if !strings.HasSuffix(name, ".in") {
				continue
			}
			base, ok := strings.CutSuffix(name, ".in")
			if !ok || base == prefix {
				return p, fmt.Errorf("%s 缺少同名 .in 或文件名无效", name)
			}
			out := base + ".out"
			if _, ok := files[out]; !ok {
				out = base + ".ans"
			} else if _, ok := files[base+".ans"]; ok {
				return p, fmt.Errorf("%s 同时存在 .out 和 .ans", name)
			}
			if len(bytes.TrimSpace(files[out])) == 0 {
				return p, fmt.Errorf("%s 缺少非空的同名 .out 或 .ans", name)
			}
			inData := files[name]
			outData := files[out]
			if formatVersion == 2 {
				// 仅在包含 CRLF 时执行替换，避免对已规范化的大测试点重复拷贝整段字节切片
				if bytes.Contains(inData, []byte("\r\n")) {
					inData = bytes.ReplaceAll(inData, []byte("\r\n"), []byte("\n"))
				}
				if bytes.Contains(outData, []byte("\r\n")) {
					outData = bytes.ReplaceAll(outData, []byte("\r\n"), []byte("\n"))
				}
			}
			hidden := dir == "tests/"
			if hidden {
				p.summary.Hidden++
			} else {
				if len(inData) > 64<<10 || len(outData) > 64<<10 {
					return p, fmt.Errorf("公开样例 %s 的输入和输出各不能超过 64 KiB", name)
				}
				p.summary.Samples++
			}
			totalProblemIO += int64(len(inData)) + int64(len(outData))
			if formatVersion == 2 && totalProblemIO > impCfg.MaxProblemIOBytes() {
				return p, fmt.Errorf("单题所有测试用例输入输出总大小不能超过 %d MiB", impCfg.MaxProblemIOMB)
			}
			stem := strings.TrimPrefix(base, prefix)
			note := ""
			if hidden {
				if n, ok := caseNotes[stem]; ok {
					note = n
				} else if n, ok := caseNotes[stem+".in"]; ok {
					note = n
				}
			}
			p.cases = append(p.cases, packageCase{
				input:   inData,
				output:  outData,
				hidden:  hidden,
				ordinal: len(p.cases) + 1,
				name:    truncateRunes(stem, 64),
				note:    note,
			})
			delete(files, name)
			delete(files, out)
		}
		for _, name := range names {
			if _, ok := files[name]; ok {
				return p, fmt.Errorf("%s 缺少同名输入文件或扩展名无效", name)
			}
		}
	}
	if p.summary.Samples == 0 || p.summary.Hidden == 0 || len(p.cases) > 100 {
		return p, errors.New("每题须有 samples/ 公开样例和 tests/ 隐藏测试各至少一组，共不超过 100 组")
	}

	// v2 支持解析 assets/ 插图与 solutions/ 参考标程
	if formatVersion == 2 {
		assetPrefix := root + "assets/"
		var assetNames []string
		for name := range binaryAssets {
			if strings.HasPrefix(name, assetPrefix) {
				assetNames = append(assetNames, name)
			}
		}
		sort.Strings(assetNames)
		for _, fullName := range assetNames {
			raw := binaryAssets[fullName]
			delete(binaryAssets, fullName)
			fileName := strings.TrimPrefix(fullName, assetPrefix)
			asset, err := decodeAndVerifyAsset(fileName, raw)
			if err != nil {
				return p, fmt.Errorf("插图 %s 校验失败：%w", fullName, err)
			}
			p.assets = append(p.assets, asset)
		}
		p.summary.Assets = len(p.assets)

		solPrefix := root + "solutions/"
		var solNames []string
		for name := range files {
			if strings.HasPrefix(name, solPrefix) && !strings.Contains(strings.TrimPrefix(name, solPrefix), "/") {
				solNames = append(solNames, name)
			}
		}
		sort.Strings(solNames)
		solMap := make(map[string]struct {
			code string
			lang string
		}, len(solNames))
		var firstSolRel string
		for _, fullName := range solNames {
			rel := strings.TrimPrefix(fullName, root)
			lang := solutionExtToLang(path.Ext(fullName))
			if lang == "" {
				return p, fmt.Errorf("标程文件 %s 扩展名不受支持，仅允许 .cpp/.cc/.py/.java/.go", fullName)
			}
			code := string(trimUTF8BOM(files[fullName]))
			delete(files, fullName)
			if strings.TrimSpace(code) == "" {
				return p, fmt.Errorf("标程文件 %s 内容不能为空", fullName)
			}
			solMap[rel] = struct {
				code string
				lang string
			}{code: code, lang: lang}
			if firstSolRel == "" {
				firstSolRel = rel
			}
		}

		verifyTarget := strings.TrimPrefix(strings.TrimSpace(meta.VerifySolution), "./")
		if verifyTarget != "" {
			sol, ok := solMap[verifyTarget]
			if !ok {
				return p, fmt.Errorf("verify_solution 指定的标程 %s 不存在或不受支持", meta.VerifySolution)
			}
			p.solutionCode = sol.code
			p.solutionLang = sol.lang
			p.summary.HasSolution = true
			p.summary.SolutionLang = sol.lang
		} else if firstSolRel != "" {
			sol := solMap[firstSolRel]
			p.solutionCode = sol.code
			p.solutionLang = sol.lang
			p.summary.HasSolution = true
			p.summary.SolutionLang = sol.lang
		}
	}

	return p, nil
}

func decodeAndVerifyAsset(fileName string, raw []byte) (packageAsset, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	ext := map[string]string{
		"jpeg": "jpg",
		"png":  "png",
		"gif":  "gif",
	}[format]
	if err != nil || ext == "" {
		return packageAsset{}, errors.New("图片内容损坏或不是有效的 PNG/JPG/GIF")
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxAssetDimension || cfg.Height > maxAssetDimension || int64(cfg.Width)*int64(cfg.Height) > maxAssetTotalPixels {
		return packageAsset{}, fmt.Errorf("图片尺寸（%dx%d）超出允许范围", cfg.Width, cfg.Height)
	}
	sum := sha256.Sum256(raw)
	hex32 := hex.EncodeToString(sum[:])[:32]
	objectName := hex32 + "." + ext
	contentType := map[string]string{
		"jpg": "image/jpeg",
		"png": "image/png",
		"gif": "image/gif",
	}[ext]
	return packageAsset{
		fileName:    fileName,
		objectName:  objectName,
		objectKey:   "problem-assets/" + objectName,
		contentType: contentType,
		data:        raw,
	}, nil
}

func solutionExtToLang(ext string) string {
	switch strings.ToLower(ext) {
	case ".cpp", ".cc":
		return "cpp"
	case ".py":
		return "python"
	case ".java":
		return "java"
	case ".go":
		return "go"
	default:
		return ""
	}
}

func truncateRunes(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen])
}

// rewriteStatementAssets 将题面 Markdown 中引用的本地相对插图路径重写为受控代理 URL
func rewriteStatementAssets(statement string, questionPK int, assets []packageAsset) string {
	if len(assets) == 0 || questionPK <= 0 || statement == "" {
		return statement
	}
	ordered := append([]packageAsset(nil), assets...)
	sort.Slice(ordered, func(i, j int) bool {
		return len(ordered[i].fileName) > len(ordered[j].fileName)
	})
	out := statement
	for _, asset := range ordered {
		targetURL := fmt.Sprintf("/api/question/%d/assets/%s", questionPK, asset.objectName)
		variants := []string{asset.fileName}
		if escaped := url.PathEscape(asset.fileName); escaped != asset.fileName {
			variants = append(variants, escaped)
		}
		for _, v := range variants {
			pattern := regexp.MustCompile(`(^|[\s("'=<\[])(?:\./)?assets/` + regexp.QuoteMeta(v) + `($|[\s)"'>#?])`)
			out = pattern.ReplaceAllString(out, "${1}"+targetURL+"${2}")
		}
	}
	return out
}

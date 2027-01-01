package config

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

// Config 全局配置结构体
type Config struct {
	Database      DatabaseConfig      `mapstructure:"database"`
	GraphDatabase GraphDatabaseConfig `mapstructure:"graph_database"`
	Server        ServerConfig        `mapstructure:"server"`
	Judge         JudgeConfig         `mapstructure:"judge"`
	Import        ImportConfig        `mapstructure:"import"`
	OSS           OSSConfig           `mapstructure:"oss"`
	Avatar        AvatarConfig        `mapstructure:"avatar"`
	AI            AIConfig            `mapstructure:"ai"`
}

const (
	// DefaultImportMaxArchiveMB 为 v2 题包单个压缩包默认大小上限（MiB）
	DefaultImportMaxArchiveMB = 256
	// DefaultImportMaxExpandedMB 为 v2 题包解压后总大小默认上限（MiB）
	DefaultImportMaxExpandedMB = 512
	// DefaultImportMaxProblemIOMB 为单题所有测试用例输入输出总大小默认上限（MiB）
	DefaultImportMaxProblemIOMB = 256
	// DefaultImportMaxSingleCaseMB 为单个测试点输入或输出文件默认大小上限（MiB）
	DefaultImportMaxSingleCaseMB = 64
)

// ImportConfig 题包导入与评测测试数据容量上限配置（单位：MiB）
type ImportConfig struct {
	MaxArchiveMB    int `mapstructure:"max_archive_mb"`
	MaxExpandedMB   int `mapstructure:"max_expanded_mb"`
	MaxProblemIOMB  int `mapstructure:"max_problem_io_mb"`
	MaxSingleCaseMB int `mapstructure:"max_single_case_mb"`
}

// Normalized 返回经过默认值回退处理后的题包导入容量配置，保证各上限均为正数
func (c ImportConfig) Normalized() ImportConfig {
	if c.MaxArchiveMB <= 0 {
		c.MaxArchiveMB = DefaultImportMaxArchiveMB
	}
	if c.MaxExpandedMB <= 0 {
		c.MaxExpandedMB = DefaultImportMaxExpandedMB
	}
	if c.MaxProblemIOMB <= 0 {
		c.MaxProblemIOMB = DefaultImportMaxProblemIOMB
	}
	if c.MaxSingleCaseMB <= 0 {
		c.MaxSingleCaseMB = DefaultImportMaxSingleCaseMB
	}
	return c
}

// MaxArchiveBytes 返回 v2 题包单个压缩包上限字节数
func (c ImportConfig) MaxArchiveBytes() int64 {
	return int64(c.Normalized().MaxArchiveMB) << 20
}

// MaxExpandedBytes 返回 v2 题包解压后总大小上限字节数
func (c ImportConfig) MaxExpandedBytes() int64 {
	return int64(c.Normalized().MaxExpandedMB) << 20
}

// MaxProblemIOBytes 返回单题所有测试用例输入输出总大小上限字节数
func (c ImportConfig) MaxProblemIOBytes() int64 {
	return int64(c.Normalized().MaxProblemIOMB) << 20
}

// MaxSingleCaseBytes 返回单个测试点输入或输出文件上限字节数
func (c ImportConfig) MaxSingleCaseBytes() int64 {
	return int64(c.Normalized().MaxSingleCaseMB) << 20
}

// GetImportConfig 读取当前生效的题包导入容量配置；当全局配置未初始化或字段为 0 时自动回退到默认值
func GetImportConfig() ImportConfig {
	configFileMu.Lock()
	cfg := GlobalConfig
	configFileMu.Unlock()
	if cfg == nil {
		return (ImportConfig{}).Normalized()
	}
	return cfg.Import.Normalized()
}

// AvatarConfig 头像缓存与上游服务配置
type AvatarConfig struct {
	CachePrefix string         `mapstructure:"cache_prefix"`
	Gravatar    GravatarConfig `mapstructure:"gravatar"`
}

// GravatarConfig Gravatar 拉取、代理、算法与缓存策略配置
type GravatarConfig struct {
	BaseURL        string `mapstructure:"base_url"`
	ProxyURL       string `mapstructure:"proxy_url"`
	HashAlgorithm  string `mapstructure:"hash_algorithm"`
	FallbackToMD5  bool   `mapstructure:"fallback_to_md5"`
	TimeoutSeconds int    `mapstructure:"timeout_seconds"`
	Rating         string `mapstructure:"rating"`
	FreshTTL       int    `mapstructure:"fresh_ttl"`
	StaleTTL       int    `mapstructure:"stale_ttl"`
	ErrorTTL       int    `mapstructure:"error_ttl"`
}

// AIConfig AI服务配置
type AIConfig struct {
	Enabled     bool    `mapstructure:"enabled"`
	APIKey      string  `mapstructure:"api_key"`
	BaseURL     string  `mapstructure:"base_url"`
	Model       string  `mapstructure:"model"`
	Temperature float64 `mapstructure:"temperature"`
}

// OSSConfig OSS配置
type OSSConfig struct {
	Address            string   `mapstructure:"address"`
	PublicAddress      string   `mapstructure:"public_address"`
	PublicPathPrefix   string   `mapstructure:"public_path_prefix"`
	PublicReadPrefixes []string `mapstructure:"public_read_prefixes"`
	AccessKey          string   `mapstructure:"access_key"`
	SecretKey          string   `mapstructure:"secret_key"`
	BucketName         string   `mapstructure:"bucket_name"`
}

// DatabaseConfig 数据库配置
type DatabaseConfig struct {
	Type   string       `mapstructure:"type"`
	MySQL  MySQLConfig  `mapstructure:"mysql"`
	SQLite SQLiteConfig `mapstructure:"sqlite"`
}

// MySQLConfig MySQL配置
type MySQLConfig struct {
	Host      string `mapstructure:"host"`
	Port      int    `mapstructure:"port"`
	Username  string `mapstructure:"username"`
	Password  string `mapstructure:"password"`
	DBName    string `mapstructure:"dbname"`
	Charset   string `mapstructure:"charset"`
	ParseTime bool   `mapstructure:"parseTime"`
	Loc       string `mapstructure:"loc"`
}

// SQLiteConfig SQLite配置
type SQLiteConfig struct {
	Path string `mapstructure:"path"`
}

// GraphDatabaseConfig 图数据库配置
type GraphDatabaseConfig struct {
	Enabled bool        `mapstructure:"enabled"`
	Neo4j   Neo4jConfig `mapstructure:"neo4j"`
}

// Neo4jConfig Neo4j配置
type Neo4jConfig struct {
	URI      string `mapstructure:"uri"`
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
	Database string `mapstructure:"database"`
}

// ServerConfig 服务器配置
type ServerConfig struct {
	Host                  string   `mapstructure:"host"`
	Port                  int      `mapstructure:"port"`
	Mode                  string   `mapstructure:"mode"`
	SecureCookies         bool     `mapstructure:"secure_cookies"`
	TrustedProxies        []string `mapstructure:"trusted_proxies"`
	AuthMaxConcurrent     int      `mapstructure:"auth_max_concurrent"`
	AuthRequestsPerMinute int      `mapstructure:"auth_requests_per_minute"`
}

// JudgeConfig 评测服务配置
type JudgeConfig struct {
	Mode      string           `mapstructure:"mode"`
	Timeout   int              `mapstructure:"timeout"`
	QueueSize int              `mapstructure:"queue_size"`
	Local     LocalJudgeConfig `mapstructure:"local"`
	GoJudge   GoJudgeConfig    `mapstructure:"go_judge"`
}

type GoJudgeConfig struct {
	Enabled   bool   `mapstructure:"enabled"`
	APIURL    string `mapstructure:"api_url"`
	Token     string `mapstructure:"token"`
	MaxMemory int    `mapstructure:"max_memory"`
	MaxTime   int    `mapstructure:"max_time"`
}

// LocalJudgeConfig 本地评测配置
type LocalJudgeConfig struct {
	Enabled            bool     `mapstructure:"enabled"`
	SandboxDir         string   `mapstructure:"sandbox_dir"`
	MaxMemory          int      `mapstructure:"max_memory"`
	MaxTime            int      `mapstructure:"max_time"`
	MaxOutputSize      int      `mapstructure:"max_output_size"`
	MaxWorkSize        int      `mapstructure:"max_work_size"` // MiB, bounded tmpfs
	SupportedLanguages []string `mapstructure:"supported_languages"`

	Executor string `mapstructure:"executor"` // host/docker

	DockerImageGo     string `mapstructure:"docker_image_go"`
	DockerImageCpp    string `mapstructure:"docker_image_cpp"`
	DockerImagePython string `mapstructure:"docker_image_python"`
	DockerImageJava   string `mapstructure:"docker_image_java"`
}

var (
	GlobalConfig   *Config
	configFileMu   sync.Mutex
	configFilePath string
)

// InitConfig 初始化配置
func InitConfig(configPath string) error {
	v := viper.New()
	v.SetConfigFile(configPath)
	v.SetConfigType("yaml")

	// 设置默认值
	setDefaults(v)
	v.SetEnvPrefix("PATREONOJ")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	// 读取配置文件
	if err := v.ReadInConfig(); err != nil {
		return fmt.Errorf("读取配置文件失败: %w", err)
	}

	// 解析配置到结构体
	cfg := &Config{}
	if err := v.Unmarshal(cfg); err != nil {
		return fmt.Errorf("解析配置文件失败: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	configFileMu.Lock()
	GlobalConfig = cfg
	configFilePath = configPath
	configFileMu.Unlock()

	log.Printf("配置文件加载成功: %s", configPath)
	return nil
}

// setDefaults 设置默认配置值
func setDefaults(v *viper.Viper) {
	// 数据库默认配置
	v.SetDefault("database.type", "mysql")
	v.SetDefault("database.mysql.host", "localhost")
	v.SetDefault("database.mysql.port", 3306)
	v.SetDefault("database.mysql.charset", "utf8mb4")
	v.SetDefault("database.mysql.parseTime", true)
	v.SetDefault("database.mysql.loc", "Local")
	v.SetDefault("database.sqlite.path", "./data/patreon.db")

	// 服务器默认配置
	v.SetDefault("server.port", 8080)
	v.SetDefault("server.host", "127.0.0.1")
	v.SetDefault("server.secure_cookies", false)
	v.SetDefault("server.trusted_proxies", []string{})
	v.SetDefault("server.auth_max_concurrent", 2)
	v.SetDefault("server.auth_requests_per_minute", 20)
	v.SetDefault("server.mode", "debug")

	// 评测服务默认配置
	v.SetDefault("judge.mode", "local")
	v.SetDefault("judge.timeout", 15)
	v.SetDefault("judge.queue_size", 100)
	v.SetDefault("judge.local.enabled", true)
	v.SetDefault("judge.local.sandbox_dir", "./sandbox")
	v.SetDefault("judge.local.max_memory", 128)
	v.SetDefault("judge.local.max_time", 5000)
	v.SetDefault("judge.local.max_output_size", 65536)
	v.SetDefault("judge.local.max_work_size", 256)
	v.SetDefault("judge.local.supported_languages", []string{"go", "python", "cpp", "java"})

	// 题包导入与测试数据容量默认配置（单位：MiB）
	v.SetDefault("import.max_archive_mb", DefaultImportMaxArchiveMB)
	v.SetDefault("import.max_expanded_mb", DefaultImportMaxExpandedMB)
	v.SetDefault("import.max_problem_io_mb", DefaultImportMaxProblemIOMB)
	v.SetDefault("import.max_single_case_mb", DefaultImportMaxSingleCaseMB)

	v.SetDefault("judge.go_judge.max_memory", 256)
	v.SetDefault("judge.go_judge.max_time", 5000)
	v.SetDefault("judge.local.executor", "docker")
	v.SetDefault("judge.local.docker_image_go", "golang:1.22-bookworm")
	v.SetDefault("judge.local.docker_image_cpp", "gcc:13-bookworm")
	v.SetDefault("judge.local.docker_image_python", "python:3.12-bookworm")
	v.SetDefault("judge.local.docker_image_java", "eclipse-temurin:21-jdk")

	// Oss默认公开读取前缀
	v.SetDefault("oss.public_read_prefixes", []string{})

	// 头像与 Gravatar 默认配置
	v.SetDefault("avatar.cache_prefix", "avatar_cache/")
	v.SetDefault("avatar.gravatar.base_url", "https://gravatar.com/avatar")
	v.SetDefault("avatar.gravatar.proxy_url", "")
	v.SetDefault("avatar.gravatar.hash_algorithm", "sha256")
	v.SetDefault("avatar.gravatar.fallback_to_md5", true)
	v.SetDefault("avatar.gravatar.timeout_seconds", 5)
	v.SetDefault("avatar.gravatar.rating", "g")
	v.SetDefault("avatar.gravatar.fresh_ttl", 3600)
	v.SetDefault("avatar.gravatar.stale_ttl", 86400)
	v.SetDefault("avatar.gravatar.error_ttl", 60)

	// 图数据库默认配置
	v.SetDefault("graph_database.enabled", false)
	v.SetDefault("graph_database.neo4j.uri", "bolt://localhost:7687")
	v.SetDefault("graph_database.neo4j.username", "neo4j")
	v.SetDefault("graph_database.neo4j.password", "password")
	v.SetDefault("graph_database.neo4j.database", "neo4j")

	// AI服务默认配置
	v.SetDefault("ai.enabled", false)
	v.SetDefault("ai.base_url", "https://api.openai.com/v1") // 默认OpenAI地址
	v.SetDefault("ai.model", "gpt-3.5-turbo")
	v.SetDefault("ai.temperature", 0.7)
}

// GetDatabaseDSN 根据配置类型获取数据库连接字符串
func (c *Config) GetDatabaseDSN() string {
	switch c.Database.Type {
	case "mysql":
		cfg := mysqldriver.NewConfig()
		cfg.User, cfg.Passwd = c.Database.MySQL.Username, c.Database.MySQL.Password
		cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(c.Database.MySQL.Host, strconv.Itoa(c.Database.MySQL.Port))
		cfg.DBName, cfg.ParseTime = c.Database.MySQL.DBName, c.Database.MySQL.ParseTime
		cfg.Loc, _ = time.LoadLocation(c.Database.MySQL.Loc)
		if cfg.Loc == nil {
			cfg.Loc = time.Local
		}
		cfg.Params = map[string]string{"charset": c.Database.MySQL.Charset}
		cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 5*time.Second, 10*time.Second, 10*time.Second
		return cfg.FormatDSN()
	case "sqlite":
		return c.Database.SQLite.Path
	default:
		return ""
	}
}

func (c *Config) Validate() error {
	c.Database.Type = strings.ToLower(strings.TrimSpace(c.Database.Type))
	if c.Database.Type != "mysql" && c.Database.Type != "sqlite" {
		return fmt.Errorf("不支持的数据库类型: %s", c.Database.Type)
	}
	if c.Database.Type == "mysql" {
		if _, err := time.LoadLocation(c.Database.MySQL.Loc); err != nil {
			return fmt.Errorf("数据库时区配置错误: %w", err)
		}
	}
	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535")
	}
	if c.Server.AuthMaxConcurrent < 1 || c.Server.AuthMaxConcurrent > 8 || c.Server.AuthRequestsPerMinute < 1 {
		return fmt.Errorf("server.auth_max_concurrent must be between 1 and 8; auth_requests_per_minute must be positive")
	}
	if c.Judge.Local.MaxWorkSize < 16 || c.Judge.Local.MaxWorkSize > 1024 {
		return fmt.Errorf("judge.local.max_work_size must be between 16 and 1024 MiB")
	}
	if c.Server.Mode != "debug" && c.Server.Mode != "release" && c.Server.Mode != "test" {
		return fmt.Errorf("server.mode must be debug, release or test")
	}
	c.Judge.Mode = strings.ToLower(strings.TrimSpace(c.Judge.Mode))
	if c.Judge.Mode != "local" && c.Judge.Mode != "remote" {
		return fmt.Errorf("judge.mode must be local or remote")
	}
	if c.Judge.Timeout <= 0 || c.Judge.QueueSize <= 0 {
		return fmt.Errorf("judge.timeout and judge.queue_size must be positive")
	}
	if c.Judge.Local.MaxTime <= 0 || c.Judge.Local.MaxMemory <= 0 || c.Judge.Local.MaxOutputSize <= 0 || c.Judge.GoJudge.MaxTime <= 0 || c.Judge.GoJudge.MaxMemory <= 0 {
		return fmt.Errorf("judge limits must be positive")
	}
	if c.Judge.Mode == "local" && (!c.Judge.Local.Enabled || strings.ToLower(strings.TrimSpace(c.Judge.Local.Executor)) != "docker") {
		return fmt.Errorf("local judge requires enabled=true and executor=docker")
	}
	if c.Judge.Mode == "remote" && (!c.Judge.GoJudge.Enabled || strings.TrimSpace(c.Judge.GoJudge.APIURL) == "") {
		return fmt.Errorf("remote judge requires go_judge.enabled=true and a valid api_url")
	}
	if err := c.validateImport(); err != nil {
		return err
	}
	if err := c.validateAvatar(); err != nil {
		return err
	}
	return nil
}

// validateImport 校验并补齐题包导入与测试数据容量配置，未填写（0）时自动回退至默认值
func (c *Config) validateImport() error {
	imp := &c.Import
	if imp.MaxArchiveMB < 0 {
		return fmt.Errorf("import.max_archive_mb 不能为负数")
	}
	if imp.MaxArchiveMB == 0 {
		imp.MaxArchiveMB = DefaultImportMaxArchiveMB
	}
	if imp.MaxExpandedMB < 0 {
		return fmt.Errorf("import.max_expanded_mb 不能为负数")
	}
	if imp.MaxExpandedMB == 0 {
		imp.MaxExpandedMB = DefaultImportMaxExpandedMB
	}
	if imp.MaxProblemIOMB < 0 {
		return fmt.Errorf("import.max_problem_io_mb 不能为负数")
	}
	if imp.MaxProblemIOMB == 0 {
		imp.MaxProblemIOMB = DefaultImportMaxProblemIOMB
	}
	if imp.MaxSingleCaseMB < 0 {
		return fmt.Errorf("import.max_single_case_mb 不能为负数")
	}
	if imp.MaxSingleCaseMB == 0 {
		imp.MaxSingleCaseMB = DefaultImportMaxSingleCaseMB
	}
	return nil
}

func (c *Config) validateAvatar() error {
	prefix := strings.TrimSpace(c.Avatar.CachePrefix)
	prefix = strings.TrimPrefix(prefix, "/")
	if prefix == "" {
		prefix = "avatar_cache/"
	}
	if strings.Contains(prefix, "..") || strings.ContainsAny(prefix, "\\\x00") {
		return fmt.Errorf("avatar.cache_prefix 路径无效")
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	c.Avatar.CachePrefix = prefix
	g := &c.Avatar.Gravatar
	g.BaseURL = strings.TrimRight(strings.TrimSpace(g.BaseURL), "/")
	if g.BaseURL == "" {
		g.BaseURL = "https://gravatar.com/avatar"
	}
	parsedBase, err := url.Parse(g.BaseURL)
	if err != nil || parsedBase.Scheme != "https" || parsedBase.Host == "" {
		return fmt.Errorf("avatar.gravatar.base_url 必须是合法的 https 地址")
	}
	g.ProxyURL = strings.TrimSpace(g.ProxyURL)
	if g.ProxyURL != "" {
		parsedProxy, err := url.Parse(g.ProxyURL)
		if err != nil || parsedProxy.Host == "" {
			return fmt.Errorf("avatar.gravatar.proxy_url 格式无效")
		}
		switch strings.ToLower(parsedProxy.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return fmt.Errorf("avatar.gravatar.proxy_url 仅支持 http/https/socks5/socks5h 代理")
		}
	}
	g.HashAlgorithm = strings.ToLower(strings.TrimSpace(g.HashAlgorithm))
	if g.HashAlgorithm == "" {
		g.HashAlgorithm = "sha256"
	}
	if g.HashAlgorithm != "sha256" && g.HashAlgorithm != "md5" {
		return fmt.Errorf("avatar.gravatar.hash_algorithm 仅支持 sha256 或 md5")
	}
	g.Rating = strings.ToLower(strings.TrimSpace(g.Rating))
	if g.Rating == "" {
		g.Rating = "g"
	}
	switch g.Rating {
	case "g", "pg", "r", "x":
	default:
		return fmt.Errorf("avatar.gravatar.rating 仅支持 g、pg、r 或 x")
	}
	if g.TimeoutSeconds < 1 || g.TimeoutSeconds > 60 {
		return fmt.Errorf("avatar.gravatar.timeout_seconds 必须在 1 到 60 秒之间")
	}
	if g.FreshTTL < 1 {
		return fmt.Errorf("avatar.gravatar.fresh_ttl 必须大于 0")
	}
	if g.StaleTTL < g.FreshTTL {
		return fmt.Errorf("avatar.gravatar.stale_ttl 不能小于 fresh_ttl")
	}
	if g.ErrorTTL < 1 {
		return fmt.Errorf("avatar.gravatar.error_ttl 必须大于 0")
	}
	return nil
}

// UpdateGravatarHashAlgorithm 更新内存与当前配置文件中的 Gravatar 哈希算法。
func UpdateGravatarHashAlgorithm(algorithm string) error {
	alg := strings.ToLower(strings.TrimSpace(algorithm))
	if alg != "sha256" && alg != "md5" {
		return fmt.Errorf("不支持的 Gravatar 哈希算法: %s", algorithm)
	}
	configFileMu.Lock()
	defer configFileMu.Unlock()
	if GlobalConfig != nil {
		GlobalConfig.Avatar.Gravatar.HashAlgorithm = alg
	}
	if configFilePath == "" {
		return nil
	}
	return updateGravatarHashAlgorithmFile(configFilePath, alg)
}

// UpdateGravatarHashAlgorithmInFile 仅修改指定 YAML 文件中的 avatar.gravatar.hash_algorithm 字段，保留其余内容与注释。
func UpdateGravatarHashAlgorithmInFile(path, algorithm string) error {
	alg := strings.ToLower(strings.TrimSpace(algorithm))
	if alg != "sha256" && alg != "md5" {
		return fmt.Errorf("不支持的 Gravatar 哈希算法: %s", algorithm)
	}
	configFileMu.Lock()
	defer configFileMu.Unlock()
	return updateGravatarHashAlgorithmFile(path, alg)
}

func updateGravatarHashAlgorithmFile(path, algorithm string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取配置文件失败: %w", err)
	}
	perm := os.FileMode(0o600)
	if info, statErr := os.Stat(path); statErr == nil {
		perm = info.Mode().Perm()
	}

	var doc yaml.Node
	if len(bytes.TrimSpace(raw)) == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	} else {
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("解析配置文件 YAML 失败: %w", err)
		}
		if doc.Kind == 0 || len(doc.Content) == 0 {
			doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
		}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("配置文件根节点不是映射结构")
	}
	avatarNode := ensureYAMLMappingKey(root, "avatar")
	gravatarNode := ensureYAMLMappingKey(avatarNode, "gravatar")
	setYAMLScalarKey(gravatarNode, "hash_algorithm", algorithm)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		return fmt.Errorf("序列化配置文件 YAML 失败: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("关闭 YAML 编码器失败: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.yaml.tmp")
	if err != nil {
		return fmt.Errorf("创建临时配置文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入临时配置文件失败: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置临时配置文件权限失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭临时配置文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("替换配置文件失败: %w", err)
	}
	cleanup = false
	return nil
}

func ensureYAMLMappingKey(parent *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			if parent.Content[i+1].Kind != yaml.MappingNode {
				parent.Content[i+1] = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			}
			return parent.Content[i+1]
		}
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	valNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	parent.Content = append(parent.Content, keyNode, valNode)
	return valNode
}

func setYAMLScalarKey(parent *yaml.Node, key, value string) {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			parent.Content[i+1].Kind = yaml.ScalarNode
			parent.Content[i+1].Tag = "!!str"
			parent.Content[i+1].Value = value
			return
		}
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	valNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	parent.Content = append(parent.Content, keyNode, valNode)
}

// GetServerAddr 获取服务器地址
func (c *Config) GetServerAddr() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(c.Server.Port))
}

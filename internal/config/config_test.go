package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigDefaultsAndEnvironmentOverrides(t *testing.T) {
	previous := GlobalConfig
	previousPath := configFilePath
	t.Cleanup(func() {
		configFileMu.Lock()
		GlobalConfig = previous
		configFilePath = previousPath
		configFileMu.Unlock()
	})
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("database:\n  type: sqlite\nserver:\n  mode: test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATREONOJ_SERVER_SECURE_COOKIES", "true")
	t.Setenv("PATREONOJ_SERVER_AUTH_MAX_CONCURRENT", "1")
	t.Setenv("PATREONOJ_GRAPH_DATABASE_ENABLED", "true")
	if err := InitConfig(path); err != nil {
		t.Fatal(err)
	}
	if !GlobalConfig.Server.SecureCookies || GlobalConfig.Server.AuthMaxConcurrent != 1 || GlobalConfig.Judge.Local.MaxWorkSize != 256 || !GlobalConfig.GraphDatabase.Enabled {
		t.Fatal("配置默认值或环境变量覆盖未生效")
	}
	if GlobalConfig.GetServerAddr() != "127.0.0.1:8080" {
		t.Fatal(GlobalConfig.GetServerAddr())
	}

	// 验证 avatar 与 gravatar 默认配置值
	if GlobalConfig.Avatar.CachePrefix != "avatar_cache/" {
		t.Fatalf("期望 avatar.cache_prefix 默认值为 avatar_cache/，实际为 %q", GlobalConfig.Avatar.CachePrefix)
	}
	// 验证未配置 import 节点时默认回退到放大后的容量上限（256/512/256/64 MiB）
	imp := GlobalConfig.Import
	if imp.MaxArchiveMB != 256 || imp.MaxExpandedMB != 512 || imp.MaxProblemIOMB != 256 || imp.MaxSingleCaseMB != 64 {
		t.Fatalf("import 默认容量上限不符合预期: %+v", imp)
	}
	g := GlobalConfig.Avatar.Gravatar
	if g.BaseURL != "https://gravatar.com/avatar" ||
		g.ProxyURL != "" ||
		g.HashAlgorithm != "sha256" ||
		!g.FallbackToMD5 ||
		g.TimeoutSeconds != 5 ||
		g.Rating != "g" ||
		g.FreshTTL != 3600 ||
		g.StaleTTL != 86400 ||
		g.ErrorTTL != 60 {
		t.Fatalf("avatar.gravatar 默认配置不符合预期: %+v", g)
	}
}

func TestAvatarConfigEnvironmentOverrides(t *testing.T) {
	previous := GlobalConfig
	previousPath := configFilePath
	t.Cleanup(func() {
		configFileMu.Lock()
		GlobalConfig = previous
		configFilePath = previousPath
		configFileMu.Unlock()
	})
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("database:\n  type: sqlite\nserver:\n  mode: test\n"), 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATREONOJ_AVATAR_CACHE_PREFIX", "/custom_avatars")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_BASE_URL", "https://cravatar.cn/avatar/")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_PROXY_URL", "socks5h://127.0.0.1:1080")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_HASH_ALGORITHM", "MD5")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_FALLBACK_TO_MD5", "false")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_TIMEOUT_SECONDS", "12")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_RATING", "PG")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_FRESH_TTL", "600")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_STALE_TTL", "7200")
	t.Setenv("PATREONOJ_AVATAR_GRAVATAR_ERROR_TTL", "30")

	if err := InitConfig(path); err != nil {
		t.Fatalf("加载环境变量覆盖配置失败: %v", err)
	}
	if GlobalConfig.Avatar.CachePrefix != "custom_avatars/" {
		t.Fatalf("期望规范化后的 cache_prefix 为 custom_avatars/，实际为 %q", GlobalConfig.Avatar.CachePrefix)
	}
	g := GlobalConfig.Avatar.Gravatar
	if g.BaseURL != "https://cravatar.cn/avatar" ||
		g.ProxyURL != "socks5h://127.0.0.1:1080" ||
		g.HashAlgorithm != "md5" ||
		g.FallbackToMD5 ||
		g.TimeoutSeconds != 12 ||
		g.Rating != "pg" ||
		g.FreshTTL != 600 ||
		g.StaleTTL != 7200 ||
		g.ErrorTTL != 30 {
		t.Fatalf("avatar.gravatar 环境变量覆盖结果不符合预期: %+v", g)
	}
}

func TestAvatarConfigValidationRejectsInvalidValues(t *testing.T) {
	newValidConfig := func() *Config {
		return &Config{
			Database: DatabaseConfig{Type: "sqlite", SQLite: SQLiteConfig{Path: "./data/patreon.db"}},
			Server: ServerConfig{
				Host:                  "127.0.0.1",
				Port:                  8080,
				Mode:                  "test",
				AuthMaxConcurrent:     2,
				AuthRequestsPerMinute: 20,
			},
			Judge: JudgeConfig{
				Mode:      "local",
				Timeout:   15,
				QueueSize: 100,
				Local: LocalJudgeConfig{
					Enabled:       true,
					Executor:      "docker",
					MaxMemory:     128,
					MaxTime:       5000,
					MaxOutputSize: 1024,
					MaxWorkSize:   256,
				},
				GoJudge: GoJudgeConfig{
					MaxMemory: 256,
					MaxTime:   5000,
				},
			},
			Avatar: AvatarConfig{
				CachePrefix: "avatar_cache/",
				Gravatar: GravatarConfig{
					BaseURL:        "https://gravatar.com/avatar",
					HashAlgorithm:  "sha256",
					FallbackToMD5:  true,
					TimeoutSeconds: 5,
					Rating:         "g",
					FreshTTL:       3600,
					StaleTTL:       86400,
					ErrorTTL:       60,
				},
			},
		}
	}

	// 基线配置应当合法
	if err := newValidConfig().Validate(); err != nil {
		t.Fatalf("合法基线配置校验失败: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name: "非 https 的 base_url",
			mutate: func(c *Config) {
				c.Avatar.Gravatar.BaseURL = "http://gravatar.com/avatar"
			},
		},
		{
			name: "缺少主机的 base_url",
			mutate: func(c *Config) {
				c.Avatar.Gravatar.BaseURL = "https:///avatar"
			},
		},
		{
			name: "非法 hash_algorithm",
			mutate: func(c *Config) {
				c.Avatar.Gravatar.HashAlgorithm = "sha1"
			},
		},
		{
			name: "stale_ttl 小于 fresh_ttl",
			mutate: func(c *Config) {
				c.Avatar.Gravatar.FreshTTL = 3600
				c.Avatar.Gravatar.StaleTTL = 1800
			},
		},
		{
			name: "不支持协议的 proxy_url",
			mutate: func(c *Config) {
				c.Avatar.Gravatar.ProxyURL = "ftp://127.0.0.1:21"
			},
		},
		{
			name: "语法非法的 proxy_url",
			mutate: func(c *Config) {
				c.Avatar.Gravatar.ProxyURL = "://invalid-proxy"
			},
		},
		{
			name: "包含路径穿越的 cache_prefix",
			mutate: func(c *Config) {
				c.Avatar.CachePrefix = "../escape"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newValidConfig()
			tc.mutate(cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("期望非法配置 %q 被 Validate() 拒绝，但实际返回 nil", tc.name)
			}
		})
	}
}

func TestUpdateGravatarHashAlgorithmInFilePreservesComments(t *testing.T) {
	t.Run("修改已有 hash_algorithm 并保留注释与其他配置", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		initial := `# 顶部配置文件注释
database:
  # 数据库类型说明
  type: sqlite
server:
  mode: test # 运行模式注释
avatar:
  # 头像缓存目录前缀
  cache_prefix: avatar_cache/
  gravatar:
    base_url: https://cravatar.cn/avatar # 镜像源地址
    hash_algorithm: sha256 # 当前算法注释
    fallback_to_md5: true
`
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}

		if err := UpdateGravatarHashAlgorithmInFile(path, "md5"); err != nil {
			t.Fatalf("更新 hash_algorithm 失败: %v", err)
		}

		updatedBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		updated := string(updatedBytes)
		for _, want := range []string{
			"# 顶部配置文件注释",
			"# 数据库类型说明",
			"# 运行模式注释",
			"# 头像缓存目录前缀",
			"# 镜像源地址",
			"# 当前算法注释",
			"type: sqlite",
			"cache_prefix: avatar_cache/",
			"base_url: https://cravatar.cn/avatar",
			"fallback_to_md5: true",
			"hash_algorithm: md5",
		} {
			if !strings.Contains(updated, want) {
				t.Fatalf("更新后的 YAML 缺少预期内容 %q:\n%s", want, updated)
			}
		}
		if strings.Contains(updated, "hash_algorithm: sha256") {
			t.Fatalf("旧算法 sha256 未被替换:\n%s", updated)
		}
	})

	t.Run("新增缺失的 avatar.gravatar.hash_algorithm 并保留原注释", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		initial := `# 极简配置注释
database:
  type: sqlite
# 服务器配置注释
server:
  mode: test
`
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}

		if err := UpdateGravatarHashAlgorithmInFile(path, "md5"); err != nil {
			t.Fatalf("新增 hash_algorithm 失败: %v", err)
		}

		updatedBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		updated := string(updatedBytes)
		for _, want := range []string{
			"# 极简配置注释",
			"# 服务器配置注释",
			"type: sqlite",
			"mode: test",
			"avatar:",
			"gravatar:",
			"hash_algorithm: md5",
		} {
			if !strings.Contains(updated, want) {
				t.Fatalf("新增字段后的 YAML 缺少预期内容 %q:\n%s", want, updated)
			}
		}
	})

	t.Run("拒绝非法算法值", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("database:\n  type: sqlite\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := UpdateGravatarHashAlgorithmInFile(path, "sha1"); err == nil {
			t.Fatal("期望非法算法被拒绝，但实际返回 nil")
		}
	})
}

func TestImportConfigOverridesFallbackAndValidation(t *testing.T) {
	previous := GlobalConfig
	previousPath := configFilePath
	t.Cleanup(func() {
		configFileMu.Lock()
		GlobalConfig = previous
		configFilePath = previousPath
		configFileMu.Unlock()
	})

	// 全局配置为空时自动回退默认值
	configFileMu.Lock()
	GlobalConfig = nil
	configFileMu.Unlock()
	fallback := GetImportConfig()
	if fallback.MaxArchiveMB != 256 || fallback.MaxExpandedMB != 512 || fallback.MaxProblemIOMB != 256 || fallback.MaxSingleCaseMB != 64 {
		t.Fatalf("全局配置为空时的默认回退值异常: %+v", fallback)
	}

	// 支持通过配置文件与环境变量自定义容量上限
	t.Run("配置文件与环境变量覆盖", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		raw := `database:
  type: sqlite
server:
  mode: test
import:
  max_archive_mb: 320
  max_expanded_mb: 640
  max_problem_io_mb: 300
  max_single_case_mb: 96
`
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATREONOJ_IMPORT_MAX_PROBLEM_IO_MB", "384")
		if err := InitConfig(path); err != nil {
			t.Fatalf("加载自定义 import 配置失败: %v", err)
		}
		got := GetImportConfig()
		if got.MaxArchiveMB != 320 || got.MaxExpandedMB != 640 || got.MaxProblemIOMB != 384 || got.MaxSingleCaseMB != 96 {
			t.Fatalf("自定义 import 配置或环境变量覆盖未生效: %+v", got)
		}
		if got.MaxProblemIOBytes() != 384<<20 || got.MaxSingleCaseBytes() != 96<<20 {
			t.Fatalf("字节换算不符合预期: io=%d single=%d", got.MaxProblemIOBytes(), got.MaxSingleCaseBytes())
		}
	})

	// 校验负数配置应被拒绝
	t.Run("拒绝负数容量上限", func(t *testing.T) {
		badPath := filepath.Join(t.TempDir(), "bad.yaml")
		if err := os.WriteFile(badPath, []byte("database:\n  type: sqlite\nserver:\n  mode: test\nimport:\n  max_problem_io_mb: -1\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := InitConfig(badPath); err == nil {
			t.Fatal("期望负数 import.max_problem_io_mb 被校验拒绝")
		}
	})
}

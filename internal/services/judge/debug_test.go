package judge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"patreonoj/internal/config"
)

func TestDebugPreservesOutputErrorsAndEmptyInput(t *testing.T) {
	for _, test := range []struct {
		status          string
		exit            int
		stdout, verdict string
	}{{"Accepted", 0, "3\n", "OK"}, {"Accepted", 7, "before crash\n", "RE"}, {"Time Limit Exceeded", 0, "partial\n", "TLE"}} {
		t.Run(test.verdict, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Cmd []CmdRequest `json:"cmd"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if len(body.Cmd) != 1 || body.Cmd[0].Files[0].Content == nil || *body.Cmd[0].Files[0].Content != "" {
					t.Error("empty custom input was not preserved")
				}
				json.NewEncoder(w).Encode([]CmdResponse{{Status: test.status, ExitStatus: test.exit, Files: map[string]string{"stdout": test.stdout, "stderr": "diagnostic"}, Time: 2000000, Memory: 4096}})
			}))
			defer server.Close()
			client := NewGoJudgeClient(server.URL, 2)
			expected := "3\n"
			result, err := client.DebugContext(context.Background(), "print(3)", "python", "", &expected, 1000, 128)
			if err != nil || result.Verdict != test.verdict || result.Stdout != test.stdout || result.Stderr != "diagnostic" || result.ExitCode != test.exit {
				t.Fatalf("result: %+v %v", result, err)
			}
			if test.verdict == "OK" && result.Comparison != "match" {
				t.Fatal("expected-output comparison missing")
			}
		})
	}
}

func TestNewDebugRunnerSelectsByMode(t *testing.T) {
	t.Run("local模式即使开启go_judge也使用本地Docker沙箱", func(t *testing.T) {
		cfg := &config.JudgeConfig{
			Mode: "local",
			Local: config.LocalJudgeConfig{
				Enabled:  true,
				Executor: "docker",
			},
			GoJudge: config.GoJudgeConfig{
				Enabled: true,
				APIURL:  "http://localhost:5050/run",
			},
		}
		runner := NewDebugRunner(cfg)
		if _, ok := runner.(*LocalJudgeService); !ok {
			t.Fatalf("期望返回 *LocalJudgeService，实际为 %T", runner)
		}
	})

	t.Run("local模式禁止非docker执行器", func(t *testing.T) {
		cfg := &config.JudgeConfig{
			Mode: "local",
			Local: config.LocalJudgeConfig{
				Enabled:  true,
				Executor: "host",
			},
		}
		if runner := NewDebugRunner(cfg); runner != nil {
			t.Fatalf("期望非 docker 执行器返回 nil，实际为 %T", runner)
		}
	})

	t.Run("remote模式使用go_judge并保证至少120秒超时", func(t *testing.T) {
		cfg := &config.JudgeConfig{
			Mode:    "remote",
			Timeout: 15,
			Local: config.LocalJudgeConfig{
				Enabled:  true,
				Executor: "docker",
			},
			GoJudge: config.GoJudgeConfig{
				Enabled: true,
				APIURL:  "http://localhost:5050/run",
				Token:   "secret-token",
			},
		}
		runner := NewDebugRunner(cfg)
		client, ok := runner.(*GoJudgeClient)
		if !ok {
			t.Fatalf("期望返回 *GoJudgeClient，实际为 %T", runner)
		}
		if client.Token != "secret-token" || client.HTTPClient.Timeout != 120*time.Second {
			t.Fatalf("GoJudgeClient 配置不符合预期: token=%q timeout=%v", client.Token, client.HTTPClient.Timeout)
		}
	})

	t.Run("未配置或空指针返回nil", func(t *testing.T) {
		if NewDebugRunner(nil) != nil {
			t.Fatal("期望 nil 配置返回 nil")
		}
		if NewDebugRunner(&config.JudgeConfig{Mode: "remote"}) != nil {
			t.Fatal("期望未启用远程沙箱时返回 nil")
		}
	})
}

func TestParseLocalDebugResult(t *testing.T) {
	expected := "3\n"
	mismatch := "4\n"

	t.Run("正常运行并匹配预期输出", func(t *testing.T) {
		res := parseLocalDebugResult(dockerCaseExecution{
			stdout:    "3\r\n",
			stderr:    "warn",
			runtimeMS: 12,
			exitCode:  0,
		}, &expected)
		if res.Verdict != "OK" || res.Stdout != "3\r\n" || res.Stderr != "warn" || res.RuntimeMS != 12 || res.ExitCode != 0 || res.Comparison != "match" {
			t.Fatalf("结果不符合预期: %+v", res)
		}
	})

	t.Run("正常运行但输出不匹配", func(t *testing.T) {
		res := parseLocalDebugResult(dockerCaseExecution{stdout: "3\n"}, &mismatch)
		if res.Verdict != "OK" || res.Comparison != "mismatch" {
			t.Fatalf("结果不符合预期: %+v", res)
		}
	})

	t.Run("非零退出码保留标准输出和错误输出", func(t *testing.T) {
		res := parseLocalDebugResult(dockerCaseExecution{
			stdout:   "before crash\n",
			stderr:   "traceback",
			exitCode: 7,
			err:      errors.New("exit status 7"),
		}, &expected)
		if res.Verdict != "RE" || res.ExitCode != 7 || res.Stdout != "before crash\n" || res.Stderr != "traceback" || res.Comparison != "" {
			t.Fatalf("结果不符合预期: %+v", res)
		}
	})

	t.Run("超时判定为TLE", func(t *testing.T) {
		res := parseLocalDebugResult(dockerCaseExecution{
			stdout:   "partial\n",
			exitCode: 124,
			err:      errors.New("exit status 124"),
		}, &expected)
		if res.Verdict != "TLE" || res.Stdout != "partial\n" || res.Comparison != "" {
			t.Fatalf("结果不符合预期: %+v", res)
		}
	})

	t.Run("输出超限优先判定为OLE", func(t *testing.T) {
		res := parseLocalDebugResult(dockerCaseExecution{
			stdout:   "flood",
			overflow: true,
			deadline: true,
			exitCode: 137,
			err:      errors.New("killed"),
		}, &expected)
		if res.Verdict != "OLE" || res.Stdout != "flood" || res.Comparison != "" {
			t.Fatalf("结果不符合预期: %+v", res)
		}
	})
}

func TestLocalJudgeDebugValidation(t *testing.T) {
	ljs := NewLocalJudgeService(&config.LocalJudgeConfig{Enabled: true, Executor: "docker"})

	if _, err := ljs.DebugContext(context.Background(), "print(1)", "python", "", nil, 0, 128); err == nil {
		t.Fatal("期望非法时间限制返回错误")
	}
	if _, err := ljs.DebugContext(context.Background(), "print(1)", "bash", "", nil, 1000, 128); err == nil {
		t.Fatal("期望不支持的语言返回错误")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ljs.DebugContext(canceled, "print(1)", "python", "", nil, 1000, 128); !errors.Is(err, context.Canceled) {
		t.Fatalf("期望返回 context.Canceled，实际为 %v", err)
	}

	hostJudge := NewLocalJudgeService(&config.LocalJudgeConfig{Enabled: true, Executor: "host"})
	if _, err := hostJudge.DebugContext(context.Background(), "print(1)", "python", "", nil, 1000, 128); err == nil || !strings.Contains(err.Error(), "host judge is disabled") {
		t.Fatalf("期望拒绝宿主机裸跑，实际为 %v", err)
	}
}

func TestJudgeServiceDebugContextDelegatesByMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]CmdResponse{{Status: "Accepted", ExitStatus: 0, Files: map[string]string{"stdout": "42\n"}, Time: 1000000, Memory: 2048}})
	}))
	defer server.Close()

	remoteSvc := NewJudgeService(&config.JudgeConfig{
		Mode:    "remote",
		Timeout: 10,
		GoJudge: config.GoJudgeConfig{Enabled: true, APIURL: server.URL},
	}, nil, nil, "", nil)
	expected := "42\n"
	res, err := remoteSvc.DebugContext(context.Background(), "print(42)", "python", "", &expected, 1000, 128)
	if err != nil || res.Verdict != "OK" || res.Comparison != "match" {
		t.Fatalf("remote 委托结果不符合预期: %+v %v", res, err)
	}

	localSvc := NewJudgeService(&config.JudgeConfig{
		Mode:  "local",
		Local: config.LocalJudgeConfig{Enabled: true, Executor: "host"},
	}, nil, nil, "", nil)
	if _, err := localSvc.DebugContext(context.Background(), "print(42)", "python", "", &expected, 1000, 128); err == nil || !strings.Contains(err.Error(), "host judge is disabled") {
		t.Fatalf("local 委托未走到 LocalJudgeService 校验: %v", err)
	}
}

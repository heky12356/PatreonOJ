package judge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"patreonoj/internal/config"
)

func TestExecutionVerdictDoesNotDependOnUserStdout(t *testing.T) {
	for _, tc := range []struct {
		status string
		exit   int
		want   string
	}{
		{"Accepted", 0, "AC"}, {"Accepted", 1, "RE"}, {"Time Limit Exceeded", 0, "TLE"}, {"Memory Limit Exceeded", 0, "MLE"}, {"Output Limit Exceeded", 0, "OLE"}, {"Signalled", 0, "RE"}, {"Internal Error", 0, "SE"},
	} {
		result := parseResult(CmdResponse{Status: tc.status, ExitStatus: tc.exit, Files: map[string]string{"stdout": "Time Limit Exceeded"}}, "")
		if result.Verdict != tc.want {
			t.Fatalf("%s exit %d: got %s want %s", tc.status, tc.exit, result.Verdict, tc.want)
		}
	}
}

// TestJudgeService_RemoteModeDoesNotFallbackToLocal 确保显式配置 remote 模式时不会私自回退到本地 Docker 判题并掩盖远程报错
func TestJudgeService_RemoteModeDoesNotFallbackToLocal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	cfg := &config.JudgeConfig{
		Mode:    "remote",
		Timeout: 5,
		GoJudge: config.GoJudgeConfig{
			Enabled: true,
			APIURL:  srv.URL + "/run",
		},
		Local: config.LocalJudgeConfig{
			Enabled:  true,
			Executor: "docker",
		},
	}
	js := NewJudgeService(cfg, nil, nil, "", nil)
	if js.LocalJudgeService != nil {
		t.Fatal("remote 模式下不应初始化 LocalJudgeService")
	}
	_, err := js.executeJudgement(context.Background(), "int main(){return 0;}", "cpp", []string{"1\n"}, 1000, 128)
	if err == nil {
		t.Fatal("预期远程返回 502 时报错")
	}
	if strings.Contains(err.Error(), "docker") {
		t.Fatalf("remote 模式不应回退到本地 docker: %v", err)
	}
	if !strings.Contains(err.Error(), "go-judge") {
		t.Fatalf("应直接暴露真实的 go-judge 错误，实际: %v", err)
	}
}

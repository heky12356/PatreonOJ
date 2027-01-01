package judge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"patreonoj/internal/config"
	"patreonoj/internal/models"
)

const defaultJudgeEnv = "PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

type GoJudgeClient struct {
	APIURL     string
	Token      string
	HTTPClient *http.Client
}

func NewGoJudgeClient(apiURL string, timeout int) *GoJudgeClient {
	if timeout <= 0 {
		timeout = 15
	}
	return &GoJudgeClient{APIURL: apiURL, HTTPClient: &http.Client{Timeout: time.Duration(timeout) * time.Second}}
}

type CmdRequest struct {
	Args          []string           `json:"args"`
	Env           []string           `json:"env,omitempty"`
	Files         []*CmdFile         `json:"files,omitempty"`
	CPULimit      uint64             `json:"cpuLimit,omitempty"`
	ClockLimit    uint64             `json:"clockLimit,omitempty"`
	MemoryLimit   uint64             `json:"memoryLimit,omitempty"`
	ProcLimit     uint64             `json:"procLimit,omitempty"`
	StackLimit    uint64             `json:"stackLimit,omitempty"`
	CopyIn        map[string]CmdFile `json:"copyIn,omitempty"`
	CopyOut       []string           `json:"copyOut,omitempty"`
	CopyOutCached []string           `json:"copyOutCached,omitempty"`
	CopyOutDir    string             `json:"copyOutDir,omitempty"`
}

type CmdFile struct {
	Name    string  `json:"name,omitempty"`
	Content *string `json:"content,omitempty"`
	Src     *string `json:"src,omitempty"`
	FileID  *string `json:"fileId,omitempty"`
	Max     int64   `json:"max,omitempty"`
}

type CmdResponse struct {
	Status     string            `json:"status"`
	ExitStatus int               `json:"exitStatus"`
	Error      string            `json:"error"`
	Time       uint64            `json:"time"`
	Memory     uint64            `json:"memory"`
	RunTime    uint64            `json:"runTime"`
	Files      map[string]string `json:"files"`
	FileIds    map[string]string `json:"fileIds"`
}

// CompileError is a user-code failure, so it must not trigger a second compilation locally.
type CompileError struct{ Message string }

func (e *CompileError) Error() string { return "Compile Error: " + e.Message }

func (c *GoJudgeClient) Run(code, language string, inputs []string, timeLimitMs, memoryLimitMB int64) ([]models.TestCaseResult, error) {
	return c.RunContext(context.Background(), code, language, inputs, timeLimitMs, memoryLimitMB)
}

func (c *GoJudgeClient) RunContext(ctx context.Context, code, language string, inputs []string, timeLimitMs, memoryLimitMB int64) ([]models.TestCaseResult, error) {
	// 正式判题与标程自检按配置的单个测试点上限设置标准输出捕获大小，避免大输出测试点被误判为 OLE
	maxStdoutBytes := config.GetImportConfig().MaxSingleCaseBytes()
	responses, err := c.execute(ctx, code, language, inputs, timeLimitMs, memoryLimitMB, maxStdoutBytes)
	if err != nil {
		return nil, err
	}
	results := make([]models.TestCaseResult, len(inputs))
	for i, response := range responses {
		results[i] = parseResult(response, inputs[i])
	}
	return results, nil
}

func (c *GoJudgeClient) execute(ctx context.Context, code, language string, inputs []string, timeLimitMs, memoryLimitMB, maxStdoutBytes int64) ([]CmdResponse, error) {
	if len(inputs) == 0 {
		return nil, errors.New("no test cases supplied")
	}
	if timeLimitMs <= 0 || memoryLimitMB <= 0 || timeLimitMs > 86_400_000 || memoryLimitMB > 1_048_576 {
		return nil, errors.New("invalid judge resource limits")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cpu, clock, memory := uint64(timeLimitMs)*1_000_000, uint64(timeLimitMs)*3_000_000, uint64(memoryLimitMB)*1024*1024
	var artifact, artifactID string
	switch language {
	case "cpp", "go", "java":
		var err error
		artifact, artifactID, err = c.compile(ctx, code, language)
		if err != nil {
			return nil, err
		}
		defer c.deleteCachedFile(artifactID)
	case "python":
	default:
		return nil, fmt.Errorf("unsupported language for go-judge: %s", language)
	}
	cmds := make([]CmdRequest, 0, len(inputs))
	for _, input := range inputs {
		in := input
		cmd := CmdRequest{Env: []string{defaultJudgeEnv, "PYTHONIOENCODING=utf-8"}, Files: judgeFiles(&in, maxStdoutBytes), CPULimit: cpu, ClockLimit: clock, MemoryLimit: memory, ProcLimit: 64}
		switch language {
		case "python":
			cmd.Args = []string{"python3", "main.py"}
			cmd.CopyIn = map[string]CmdFile{"main.py": {Content: &code}}
		case "java":
			cmd.Args = []string{"java", "-XX:+UseSerialGC", fmt.Sprintf("-Xmx%dm", max(int64(16), memoryLimitMB/2)), "-cp", "main.jar", "Main"}
			cmd.CopyIn = map[string]CmdFile{artifact: {FileID: &artifactID}}
		default:
			cmd.Args = []string{"./" + artifact}
			cmd.CopyIn = map[string]CmdFile{artifact: {FileID: &artifactID}}
		}
		cmds = append(cmds, cmd)
	}
	responses, err := c.request(ctx, cmds)
	if err != nil {
		return nil, err
	}
	for _, response := range responses {
		if response.Status == "Internal Error" || response.Status == "File Error" {
			return nil, fmt.Errorf("go-judge service error: %s %s", response.Status, response.Error)
		}
	}
	return responses, nil
}

type DebugResult struct {
	Verdict    string `json:"verdict"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	RuntimeMS  int64  `json:"runtime_ms"`
	MemoryKB   int64  `json:"memory_kb"`
	ExitCode   int    `json:"exit_code"`
	Comparison string `json:"comparison,omitempty"`
}

// DebugContext 仅使用用户自定义输入执行在线自测，不读取题库隐藏测试数据，也不改动解题进度
func (c *GoJudgeClient) DebugContext(ctx context.Context, code, language, input string, expected *string, timeMS, memoryMB int64) (*DebugResult, error) {
	responses, err := c.execute(ctx, code, language, []string{input}, timeMS, memoryMB, 1024*1024)
	if err != nil {
		return nil, err
	}
	r := responses[0]
	verdict := parseResult(r, input).Verdict
	if verdict == "AC" {
		verdict = "OK"
	}
	result := &DebugResult{Verdict: verdict, Stdout: r.Files["stdout"], Stderr: r.Files["stderr"], RuntimeMS: int64(r.Time / 1000000), MemoryKB: int64(r.Memory / 1024), ExitCode: r.ExitStatus}
	applyDebugComparison(result, expected)
	return result, nil
}

// applyDebugComparison 在自测运行正常且提供预期输出时计算输出比对结果。
func applyDebugComparison(result *DebugResult, expected *string) {
	if result == nil || expected == nil || result.Verdict != "OK" {
		return
	}
	result.Comparison = "mismatch"
	if normalizeOutput(result.Stdout) == normalizeOutput(*expected) {
		result.Comparison = "match"
	}
}

func judgeFiles(input *string, maxStdout int64) []*CmdFile {
	if maxStdout <= 0 {
		maxStdout = 1024 * 1024
	}
	return []*CmdFile{{Content: input}, {Name: "stdout", Max: maxStdout}, {Name: "stderr", Max: 64 * 1024}}
}

func (c *GoJudgeClient) compile(ctx context.Context, code, language string) (string, string, error) {
	artifact := "main"
	cmd := CmdRequest{Env: []string{defaultJudgeEnv}, Files: judgeFiles(new(string), 1024*1024), CPULimit: 10_000_000_000, ClockLimit: 15_000_000_000, MemoryLimit: 512 * 1024 * 1024, ProcLimit: 64}
	switch language {
	case "cpp":
		cmd.Args = []string{"g++", "main.cpp", "-o", artifact, "-O2", "-std=c++17"}
		cmd.CopyIn = map[string]CmdFile{"main.cpp": {Content: &code}}
	case "go":
		// Cold Go builds also compile the standard library. This budget is
		// separate from the problem's execution limit and remains bounded.
		cmd.CPULimit, cmd.ClockLimit = 45_000_000_000, 90_000_000_000
		cmd.Args = []string{"go", "build", "-p", "2", "-o", artifact, "main.go"}
		cmd.Env = append(cmd.Env, "GOCACHE=/tmp/go-cache", "GOMODCACHE=/tmp/go-mod", "GO111MODULE=off", "GOTOOLCHAIN=local", "GOMAXPROCS=2")
		cmd.CopyIn = map[string]CmdFile{"main.go": {Content: &code}}
	case "java":
		artifact = "main.jar"
		// /tmp and /w are separate sandbox mounts. Keep jar's temporary archive
		// in the work directory so packaging does not require a cross-mount move.
		cmd.Args = []string{"sh", "-c", "mkdir -p classes && javac -d classes Main.java && jar -J-Djava.io.tmpdir=. cf main.jar -C classes ."}
		cmd.CopyIn = map[string]CmdFile{"Main.java": {Content: &code}}
	}
	cmd.CopyOutCached = []string{artifact + "?"}
	responses, err := c.request(ctx, []CmdRequest{cmd})
	if err != nil {
		return "", "", fmt.Errorf("go-judge execution request failed: %w", err)
	}
	response := responses[0]
	if response.Status == "Internal Error" || response.Status == "File Error" {
		return "", "", fmt.Errorf("go-judge service error: %s %s", response.Status, response.Error)
	}
	if response.Status != "Accepted" || response.ExitStatus != 0 {
		for _, id := range response.FileIds {
			c.deleteCachedFile(id)
		}
		return "", "", &CompileError{Message: strings.TrimSpace(response.Status + " " + response.Error + " " + response.Files["stderr"])}
	}
	id := response.FileIds[artifact]
	if id == "" {
		id = response.FileIds[artifact+"?"]
	}
	if id == "" {
		return "", "", errors.New("go-judge invalid response: no executable fileId returned")
	}
	return artifact, id, nil
}

func (c *GoJudgeClient) request(ctx context.Context, cmds []CmdRequest) ([]CmdResponse, error) {
	body, err := json.Marshal(map[string]interface{}{"cmd": cmds})
	if err != nil {
		return nil, err
	}
	results, status, err := c.post(ctx, c.APIURL, body)
	if err == nil && status == http.StatusNotFound {
		if fallback, ok := fallbackGoJudgeURL(c.APIURL, status); ok {
			results, status, err = c.post(ctx, fallback, body)
		}
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("go-judge api error: %d", status)
	}
	if len(results) != len(cmds) {
		return nil, fmt.Errorf("go-judge response count mismatch: got=%d want=%d", len(results), len(cmds))
	}
	return results, nil
}

func (c *GoJudgeClient) post(ctx context.Context, address string, body []byte) ([]CmdResponse, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	response, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
		return nil, response.StatusCode, nil
	}
	// 按当前单题测试数据上限并预留 JSON 转义冗余限制上游响应体大小，防止大输出题目被截断或无界缓冲
	maxRespBytes := config.GetImportConfig().MaxProblemIOBytes() + (64 << 20)
	data, err := io.ReadAll(io.LimitReader(response.Body, maxRespBytes+1))
	if err != nil {
		return nil, response.StatusCode, err
	}
	if int64(len(data)) > maxRespBytes {
		return nil, response.StatusCode, errors.New("go-judge 响应体超出大小上限")
	}
	var results []CmdResponse
	if err := json.Unmarshal(data, &results); err != nil {
		return nil, response.StatusCode, fmt.Errorf("invalid go-judge response: %w", err)
	}
	return results, response.StatusCode, nil
}

func (c *GoJudgeClient) deleteCachedFile(id string) {
	if id == "" {
		return
	}
	address, err := url.Parse(strings.TrimRight(c.APIURL, "/"))
	if err != nil {
		return
	}
	address.Path = strings.TrimSuffix(address.Path, "/run") + "/file/" + url.PathEscape(id)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, address.String(), nil)
	if err != nil {
		return
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	response, err := c.HTTPClient.Do(req)
	if err != nil {
		log.Printf("go-judge cached file cleanup failed: %v", err)
		return
	}
	defer response.Body.Close()
	io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode >= 300 && response.StatusCode != 404 {
		log.Printf("go-judge cached file cleanup status: %d", response.StatusCode)
	}
}

func fallbackGoJudgeURL(apiURL string, statusCode int) (string, bool) {
	if statusCode != http.StatusNotFound {
		return "", false
	}
	trimmed := strings.TrimSpace(apiURL)
	if strings.HasSuffix(trimmed, "/run") {
		return strings.TrimSuffix(trimmed, "/run"), true
	}
	return "", false
}

func parseResult(resp CmdResponse, input string) models.TestCaseResult {
	r := models.TestCaseResult{Verdict: "SE", Input: input, Runtime: int64(resp.Time / 1_000_000), MemoryUsage: int64(resp.Memory / 1024), ActualOutput: resp.Files["stdout"]}
	switch resp.Status {
	case "Accepted":
		r.Verdict = "AC"
		r.IsCorrect = resp.ExitStatus == 0
		if !r.IsCorrect {
			r.Verdict = "RE"
			r.ActualOutput = "Runtime Error (Non Zero Exit)"
		}
	case "Time Limit Exceeded", "Memory Limit Exceeded", "Output Limit Exceeded":
		r.Verdict = map[string]string{"Time Limit Exceeded": "TLE", "Memory Limit Exceeded": "MLE", "Output Limit Exceeded": "OLE"}[resp.Status]
		r.ActualOutput = resp.Status
	case "Signalled", "Nonzero Exit Status", "Non Zero Exit Status", "Dangerous Syscall":
		r.Verdict = "RE"
		r.ActualOutput = "Runtime Error: " + resp.Status
	default:
		r.ActualOutput = "Error: " + resp.Status
	}
	return r
}

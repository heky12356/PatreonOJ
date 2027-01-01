package judge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"patreonoj/internal/config"
	"patreonoj/internal/models"
)

type LocalJudgeService struct {
	Config     *config.LocalJudgeConfig
	SandboxDir string
}

func NewLocalJudgeService(cfg *config.LocalJudgeConfig) *LocalJudgeService {
	return &LocalJudgeService{Config: cfg, SandboxDir: cfg.SandboxDir}
}

func (ljs *LocalJudgeService) JudgeBatch(code string, inputs []string, language string) ([]models.TestCaseResult, error) {
	return ljs.JudgeBatchContext(context.Background(), code, inputs, language)
}

func (ljs *LocalJudgeService) JudgeBatchContext(ctx context.Context, code string, inputs []string, language string) ([]models.TestCaseResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ljs == nil || ljs.Config == nil {
		return nil, errors.New("local judge is not configured")
	}
	if strings.ToLower(strings.TrimSpace(ljs.Config.Executor)) != "docker" {
		return nil, errors.New("host judge is disabled: configure the docker executor or go-judge to isolate untrusted code")
	}
	if len(inputs) == 0 {
		return nil, errors.New("no test cases supplied")
	}
	if !ljs.IsLanguageSupported(language) {
		return nil, fmt.Errorf("unsupported language: %s", language)
	}
	return ljs.judgeBatchDocker(ctx, code, inputs, language)
}

func (ljs *LocalJudgeService) JudgeCode(code, input, language string) (*models.TestCaseResult, error) {
	results, err := ljs.JudgeBatch(code, []string{input}, language)
	if err != nil {
		return nil, err
	}
	return &results[0], nil
}

func (ljs *LocalJudgeService) dockerImageForLanguage(language string) string {
	switch language {
	case "go":
		if ljs.Config.DockerImageGo != "" {
			return ljs.Config.DockerImageGo
		}
		return "golang:1.22-bookworm"
	case "cpp":
		if ljs.Config.DockerImageCpp != "" {
			return ljs.Config.DockerImageCpp
		}
		return "gcc:13-bookworm"
	case "python":
		if ljs.Config.DockerImagePython != "" {
			return ljs.Config.DockerImagePython
		}
		return "python:3.12-bookworm"
	case "java":
		if ljs.Config.DockerImageJava != "" {
			return ljs.Config.DockerImageJava
		}
		return "eclipse-temurin:21-jdk"
	}
	return ""
}

type dockerCaseExecution struct {
	stdout    string
	stderr    string
	overflow  bool
	deadline  bool
	runtimeMS int64
	exitCode  int
	err       error
}

// DebugContext 使用本地 Docker 隔离容器执行单次自测，与远程沙箱保持一致的接口语义。
func (ljs *LocalJudgeService) DebugContext(ctx context.Context, code, language, input string, expected *string, timeMS, memoryMB int64) (*DebugResult, error) {
	if timeMS <= 0 || memoryMB <= 0 || timeMS > 86_400_000 || memoryMB > 1_048_576 {
		return nil, errors.New("invalid judge resource limits")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ljs == nil || ljs.Config == nil {
		return nil, errors.New("local judge is not configured")
	}
	if strings.ToLower(strings.TrimSpace(ljs.Config.Executor)) != "docker" {
		return nil, errors.New("host judge is disabled: configure the docker executor or go-judge to isolate untrusted code")
	}
	if !ljs.IsLanguageSupported(language) {
		return nil, fmt.Errorf("unsupported language: %s", language)
	}
	memory := int(memoryMB)
	container, filename, cleanup, err := ljs.prepareDockerSandbox(ctx, code, language, memory)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	// 在线自测场景将单次输出收敛在 1 MiB 以内，避免大输出拖垮页面展示
	outputLimit := ljs.Config.MaxOutputSize
	if outputLimit <= 0 || outputLimit > 1024 {
		outputLimit = 1024
	}
	execRes, err := ljs.runDockerCase(ctx, container, filename, language, input, time.Duration(timeMS)*time.Millisecond, memory, outputLimit)
	if err != nil {
		return nil, err
	}
	return parseLocalDebugResult(execRes, expected), nil
}

// parseLocalDebugResult 将本地 Docker 单次执行结果转换为统一的自测响应结构。
func parseLocalDebugResult(execRes dockerCaseExecution, expected *string) *DebugResult {
	result := &DebugResult{
		Verdict:   "OK",
		Stdout:    execRes.stdout,
		Stderr:    execRes.stderr,
		RuntimeMS: execRes.runtimeMS,
		MemoryKB:  0,
		ExitCode:  execRes.exitCode,
	}
	switch {
	case execRes.overflow:
		result.Verdict = "OLE"
	case execRes.deadline || execRes.exitCode == 124 || execRes.exitCode == 137:
		result.Verdict = "TLE"
	case execRes.err != nil || execRes.exitCode != 0:
		result.Verdict = "RE"
		var exitErr *exec.ExitError
		if result.Stderr == "" && execRes.err != nil && !errors.As(execRes.err, &exitErr) {
			result.Stderr = execRes.err.Error()
		}
	}
	applyDebugComparison(result, expected)
	return result
}

func (ljs *LocalJudgeService) prepareDockerSandbox(ctx context.Context, code, language string, memory int) (string, string, func(), error) {
	filename := map[string]string{"go": "main.go", "cpp": "main.cpp", "python": "main.py", "java": "Main.java"}[language]
	container := "oj_" + uuid.NewString()
	if memory <= 0 {
		memory = 256
	}
	compileMemory := max(memory, 512)
	workSize := ljs.Config.MaxWorkSize
	if workSize <= 0 {
		workSize = 256
	}
	args := []string{
		"run", "-d", "--rm", "--name", container,
		"--network", "none",
		"--cpus", "1",
		"--memory", strconv.Itoa(compileMemory) + "m",
		"--memory-swap", strconv.Itoa(compileMemory) + "m",
		"--pids-limit", "64",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--user", "65534:65534",
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=256m,mode=1777",
		"--tmpfs", fmt.Sprintf("/work:rw,exec,nosuid,nodev,size=%dm,mode=1777", workSize),
		"-w", "/work",
		"-e", "HOME=/tmp",
		"-e", "PYTHONIOENCODING=utf-8",
		"-e", "GOCACHE=/tmp/go-build",
		"-e", "GOMODCACHE=/tmp/go-mod",
		"-e", "GO111MODULE=off",
		"-e", "GOTOOLCHAIN=local",
		"-e", "GOMAXPROCS=2",
		"--entrypoint", "sh",
		ljs.dockerImageForLanguage(language),
		"-c", "while true; do sleep 3600; done",
	}
	// 创建容器前先准备清理函数，防止命令中途取消后残留孤立容器。
	cleanup := func() { ljs.removeContainer(container) }
	createCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	out, stderr, _, err := runBoundedCommand(createCtx, "", nil, 64*1024, "docker", args...)
	cancel()
	if err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("docker run failed: %w: %s%s", err, out, stderr)
	}
	// 源码通过标准输入写入受限 tmpfs，不挂载任何宿主机目录。
	copyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, stderr, _, err = ljs.dockerExec(copyCtx, container, code, 4096, "sh", "-c", "cat > "+filename)
	cancel()
	if err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("copy source into sandbox: %w: %s", err, stderr)
	}
	var compileArgs []string
	compileTimeout := 30 * time.Second
	switch language {
	case "go":
		compileArgs = []string{"go", "build", "-o", "main", filename}
		compileTimeout = 90 * time.Second
	case "cpp":
		compileArgs = []string{"g++", "-O2", "-std=c++17", "-o", "main", filename}
	case "java":
		compileArgs = []string{"javac", filename}
	}
	if len(compileArgs) > 0 {
		compileCtx, cancel := context.WithTimeout(ctx, compileTimeout)
		_, stderr, overflow, compileErr := ljs.dockerExec(compileCtx, container, "", 64*1024, compileArgs...)
		cancel()
		if ctx.Err() != nil {
			cleanup()
			return "", "", nil, ctx.Err()
		}
		if compileErr != nil || overflow {
			cleanup()
			return "", "", nil, &CompileError{Message: strings.TrimSpace(fmt.Sprint(compileErr) + " " + stderr)}
		}
	}
	// 编译完成后清理编译缓存，再将容器内存配额下调至实际执行限制。
	cleanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, stderr, _, err = ljs.dockerExec(cleanCtx, container, "", 4096, "sh", "-c", "rm -rf /tmp/go-build /tmp/go-mod")
	cancel()
	if err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("clear compiler cache: %w: %s", err, stderr)
	}
	updateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, stderr, _, err = runBoundedCommand(updateCtx, "", nil, 64*1024, "docker", "update", "--memory", strconv.Itoa(memory)+"m", "--memory-swap", strconv.Itoa(memory)+"m", container)
	cancel()
	if err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("set judge memory limit: %w: %s", err, stderr)
	}
	return container, filename, cleanup, nil
}

func (ljs *LocalJudgeService) runDockerCase(ctx context.Context, container, filename, language, input string, timeLimit time.Duration, memory, outputLimitKB int) (dockerCaseExecution, error) {
	if err := ctx.Err(); err != nil {
		return dockerCaseExecution{}, err
	}
	runArgs := []string{"timeout", "-k", "1s", fmt.Sprintf("%.3fs", timeLimit.Seconds())}
	switch language {
	case "go", "cpp":
		runArgs = append(runArgs, "./main")
	case "python":
		runArgs = append(runArgs, "python3", "-u", filename)
	case "java":
		runArgs = append(runArgs, "java", "-XX:+UseSerialGC", fmt.Sprintf("-Xmx%dm", max(16, memory/2)), "-cp", ".", "Main")
	}
	runCtx, cancel := context.WithTimeout(ctx, timeLimit+2*time.Second)
	start := time.Now()
	stdout, stderr, overflow, runErr := ljs.dockerExec(runCtx, container, input, outputLimitKB*1024, runArgs...)
	deadline := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	cancel()
	if ctx.Err() != nil {
		return dockerCaseExecution{}, ctx.Err()
	}
	exitCode := 0
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	return dockerCaseExecution{
		stdout:    stdout,
		stderr:    stderr,
		overflow:  overflow,
		deadline:  deadline,
		runtimeMS: time.Since(start).Milliseconds(),
		exitCode:  exitCode,
		err:       runErr,
	}, nil
}

func (ljs *LocalJudgeService) judgeBatchDocker(ctx context.Context, code string, inputs []string, language string) ([]models.TestCaseResult, error) {
	memory := ljs.Config.MaxMemory
	if memory <= 0 {
		memory = 256
	}
	container, filename, cleanup, err := ljs.prepareDockerSandbox(ctx, code, language, memory)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	timeLimit := ljs.caseTimeLimit()
	outputLimit := ljs.Config.MaxOutputSize
	if outputLimit <= 0 {
		outputLimit = config.GetImportConfig().MaxSingleCaseMB * 1024
	}
	results := make([]models.TestCaseResult, 0, len(inputs))
	for _, input := range inputs {
		execRes, err := ljs.runDockerCase(ctx, container, filename, language, input, timeLimit, memory, outputLimit)
		if err != nil {
			return nil, err
		}
		result := models.TestCaseResult{Verdict: "AC", Input: input, ActualOutput: strings.TrimSpace(execRes.stdout), Runtime: execRes.runtimeMS, IsCorrect: execRes.err == nil && !execRes.overflow}
		if execRes.overflow {
			result.Verdict = "OLE"
			result.ActualOutput = "Output Limit Exceeded"
			results = append(results, result)
			// 触发输出超限时立即中止本轮并销毁容器，避免失控输出继续消耗资源。
			for len(results) < len(inputs) {
				results = append(results, models.TestCaseResult{Verdict: "OLE", ActualOutput: "Output Limit Exceeded"})
			}
			return results, nil
		}
		if execRes.err != nil {
			if execRes.deadline || execRes.exitCode == 124 || execRes.exitCode == 137 {
				result.ActualOutput = "Time Limit Exceeded"
				result.Verdict = "TLE"
			} else {
				result.ActualOutput = "Runtime Error: " + strings.TrimSpace(fmt.Sprint(execRes.err)+" "+execRes.stderr)
				result.Verdict = "RE"
			}
		}
		results = append(results, result)
	}
	return results, nil
}

func (ljs *LocalJudgeService) caseTimeLimit() time.Duration {
	ms := ljs.Config.MaxTime
	if ms <= 0 {
		ms = 5000
	}
	return time.Duration(ms) * time.Millisecond
}

func (ljs *LocalJudgeService) dockerExec(ctx context.Context, container, input string, limit int, args ...string) (string, string, bool, error) {
	cli := append([]string{"exec", "-i", container}, args...)
	return runBoundedCommand(ctx, "", strings.NewReader(input), limit, "docker", cli...)
}

func (ljs *LocalJudgeService) removeContainer(container string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _, _ = runBoundedCommand(ctx, "", nil, 4096, "docker", "rm", "-f", container)
}

// limitedBuffer cancels execution as soon as the capture limit is exceeded.
type limitedBuffer struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	limit    int
	overflow bool
	cancel   context.CancelFunc
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	remaining := max(0, b.limit-b.buffer.Len())
	if n > remaining {
		b.buffer.Write(p[:remaining])
		b.overflow = true
		b.cancel()
	} else {
		b.buffer.Write(p)
	}
	return n, nil
}

func runBoundedCommand(parent context.Context, dir string, stdin interface{ Read([]byte) (int, error) }, limit int, program string, args ...string) (string, string, bool, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stdout := &limitedBuffer{limit: limit, cancel: cancel}
	stderr := &limitedBuffer{limit: min(limit, 64*1024), cancel: cancel}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	return stdout.buffer.String(), stderr.buffer.String(), stdout.overflow || stderr.overflow, err
}

func (ljs *LocalJudgeService) IsLanguageSupported(language string) bool {
	if len(ljs.Config.SupportedLanguages) == 0 {
		return language == "go" || language == "cpp" || language == "python" || language == "java"
	}
	for _, allowed := range ljs.Config.SupportedLanguages {
		if allowed == language {
			return true
		}
	}
	return false
}

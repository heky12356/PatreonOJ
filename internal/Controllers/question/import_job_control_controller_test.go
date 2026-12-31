package question

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"patreonoj/internal/models"
	questionsvc "patreonoj/internal/services/question"

	"github.com/gin-gonic/gin"
)

// controllableControllerVerifier 用于控制器层精确验证暂停、继续与分步取消接口的并发行为
type controllableControllerVerifier struct {
	mu      sync.Mutex
	calls   int
	entered chan int
	release chan struct{}
}

func newControllableControllerVerifier() *controllableControllerVerifier {
	return &controllableControllerVerifier{
		entered: make(chan int, 16),
		release: make(chan struct{}, 16),
	}
}

func (v *controllableControllerVerifier) VerifySolution(ctx context.Context, _ string, _ int, _, _ string) (questionsvc.SolutionVerifyResult, error) {
	v.mu.Lock()
	v.calls++
	idx := v.calls
	v.mu.Unlock()
	v.entered <- idx
	select {
	case <-v.release:
		return questionsvc.SolutionVerifyResult{Verdict: "AC", PassedCases: 2, TotalCases: 2}, nil
	case <-ctx.Done():
		return questionsvc.SolutionVerifyResult{Verdict: "SE", Message: "已取消"}, ctx.Err()
	}
}

func TestController_ImportJobPauseResumeAndCancelEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newControllerV2DB(t)
	if err := db.AutoMigrate(&models.QuestionTag{}, &models.Submission{}); err != nil {
		t.Fatal(err)
	}
	store := &controllerMemoryStore{objects: make(map[string][]byte)}
	verifier := newControllableControllerVerifier()
	jobSvc := questionsvc.NewImportJobService(db, store, "bucket", verifier)
	jobSvc.SetStagingDir(t.TempDir())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = jobSvc.Shutdown(ctx)
	}()

	ctrl := NewQuestionController(db, nil)
	adminUser := models.User{UUID: "admin-ctrl", Username: "admin", Permissions: "admin"}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("currentUser", adminUser)
		c.Next()
	})
	r.POST("/question/import/preview", ctrl.PreviewImportHandler(jobSvc))
	r.POST("/question/import/jobs", ctrl.StartImportJobHandler(jobSvc))
	r.GET("/question/import/jobs/:id", ctrl.GetImportJobHandler(jobSvc))
	r.POST("/question/import/jobs/:id/pause", ctrl.PauseImportJobHandler(jobSvc))
	r.POST("/question/import/jobs/:id/resume", ctrl.ResumeImportJobHandler(jobSvc))
	r.POST("/question/import/jobs/:id/cancel", ctrl.CancelImportJobHandler(jobSvc))

	zipBytes := buildTestZip(t, map[string][]byte{
		"A/problem.json":     []byte(`{"format_version":2,"question_id":"HTTP001","title":"接口控制题1","difficulty":"简单"}`),
		"A/statement.md":     []byte("题面 1"),
		"A/samples/01.in":    []byte("1\n"),
		"A/samples/01.out":   []byte("1\n"),
		"A/tests/01.in":      []byte("2\n"),
		"A/tests/01.out":     []byte("2\n"),
		"A/solutions/ac.cpp": []byte("int main(){return 0;}"),

		"B/problem.json":     []byte(`{"format_version":2,"question_id":"HTTP002","title":"接口控制题2","difficulty":"中等"}`),
		"B/statement.md":     []byte("题面 2"),
		"B/samples/01.in":    []byte("1\n"),
		"B/samples/01.out":   []byte("1\n"),
		"B/tests/01.in":      []byte("2\n"),
		"B/tests/01.out":     []byte("2\n"),
		"B/solutions/ac.cpp": []byte("int main(){return 0;}"),

		"C/problem.json":     []byte(`{"format_version":2,"question_id":"HTTP003","title":"接口控制题3","difficulty":"困难"}`),
		"C/statement.md":     []byte("题面 3"),
		"C/samples/01.in":    []byte("1\n"),
		"C/samples/01.out":   []byte("1\n"),
		"C/tests/01.in":      []byte("2\n"),
		"C/tests/01.out":     []byte("2\n"),
		"C/solutions/ac.cpp": []byte("int main(){return 0;}"),
	})

	uploadPreview := func() string {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "ctrl-3.zip")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(zipBytes); err != nil {
			t.Fatal(err)
		}
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/question/import/preview", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("预览接口失败: %d %s", w.Code, w.Body.String())
		}
		var resp struct {
			Data struct {
				PreviewToken string `json:"preview_token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data.PreviewToken
	}

	pollUntil := func(jobID, wantState string) (models.QuestionImportJob, []questionsvc.PackageSummary) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/question/import/jobs/"+jobID, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("查询任务接口失败: %d %s", w.Code, w.Body.String())
			}
			var resp struct {
				Data struct {
					Job      models.QuestionImportJob     `json:"job"`
					Problems []questionsvc.PackageSummary `json:"problems"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Data.Job.State == wantState {
				return resp.Data.Job, resp.Data.Problems
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("等待任务 %s 进入状态 %s 超时", jobID, wantState)
		return models.QuestionImportJob{}, nil
	}

	// 1. 上传预览并启动任务
	token := uploadPreview()
	startReq := httptest.NewRequest(http.MethodPost, "/question/import/jobs", strings.NewReader(fmt.Sprintf(
		`{"preview_token":"%s","target_status":"draft","duplicate_policy":"draft","verify_solution":true}`, token,
	)))
	startReq.Header.Set("Content-Type", "application/json")
	sw := httptest.NewRecorder()
	r.ServeHTTP(sw, startReq)
	if sw.Code != http.StatusAccepted {
		t.Fatalf("启动任务失败: %d %s", sw.Code, sw.Body.String())
	}

	// 2. 第 1 题进入自检时调用 POST /pause -> 放行第 1 题 -> 精准停在 paused
	<-verifier.entered
	pw := httptest.NewRecorder()
	r.ServeHTTP(pw, httptest.NewRequest(http.MethodPost, "/question/import/jobs/"+token+"/pause", nil))
	if pw.Code != http.StatusOK {
		t.Fatalf("暂停接口失败: %d %s", pw.Code, pw.Body.String())
	}
	verifier.release <- struct{}{}
	pausedJob, pausedProblems := pollUntil(token, "paused")
	if pausedJob.ProcessedProblems != 1 || len(pausedProblems) != 1 {
		t.Fatalf("暂停断点异常: job=%+v problems=%+v", pausedJob, pausedProblems)
	}

	// 3. 在 paused 状态下调用 POST /cancel（退回预览 + 回滚已创建题目）
	cancelReq := httptest.NewRequest(http.MethodPost, "/question/import/jobs/"+token+"/cancel", strings.NewReader(
		`{"return_to":"preview","rollback_created":true}`,
	))
	cancelReq.Header.Set("Content-Type", "application/json")
	cw := httptest.NewRecorder()
	r.ServeHTTP(cw, cancelReq)
	if cw.Code != http.StatusOK {
		t.Fatalf("取消退回预览接口失败: %d %s", cw.Code, cw.Body.String())
	}
	var cancelResp struct {
		Data struct {
			Job      models.QuestionImportJob         `json:"job"`
			Problems []questionsvc.PackageSummary     `json:"problems"`
			Preview  *questionsvc.PreviewImportResult `json:"preview"`
		} `json:"data"`
	}
	if err := json.Unmarshal(cw.Body.Bytes(), &cancelResp); err != nil {
		t.Fatal(err)
	}
	if cancelResp.Data.Job.State != "previewed" || cancelResp.Data.Preview == nil || cancelResp.Data.Preview.PreviewToken != token || len(cancelResp.Data.Preview.Problems) != 3 {
		t.Fatalf("取消退回预览响应不符合契约: %+v", cancelResp.Data)
	}
	var qCount int64
	_ = db.Model(&models.Question{}).Count(&qCount).Error
	if qCount != 0 {
		t.Fatalf("回滚后库内题目应为 0，实际 %d", qCount)
	}

	// 4. 直接拿退回预览的 preview_token 重新启动导入，中途暂停再调用 POST /resume（空体/改配置）续跑完成
	reStartReq := httptest.NewRequest(http.MethodPost, "/question/import/jobs", strings.NewReader(fmt.Sprintf(
		`{"preview_token":"%s","target_status":"draft","duplicate_policy":"draft","verify_solution":true}`, token,
	)))
	reStartReq.Header.Set("Content-Type", "application/json")
	rsw := httptest.NewRecorder()
	r.ServeHTTP(rsw, reStartReq)
	if rsw.Code != http.StatusAccepted {
		t.Fatalf("退回预览后再次启动失败: %d %s", rsw.Code, rsw.Body.String())
	}

	<-verifier.entered
	pw2 := httptest.NewRecorder()
	r.ServeHTTP(pw2, httptest.NewRequest(http.MethodPost, "/question/import/jobs/"+token+"/pause", nil))
	if pw2.Code != http.StatusOK {
		t.Fatalf("第二次暂停失败: %d %s", pw2.Code, pw2.Body.String())
	}
	verifier.release <- struct{}{}
	pollUntil(token, "paused")

	resumeReq := httptest.NewRequest(http.MethodPost, "/question/import/jobs/"+token+"/resume", strings.NewReader(
		`{"target_status":"published","verify_solution":false}`,
	))
	resumeReq.Header.Set("Content-Type", "application/json")
	rw := httptest.NewRecorder()
	r.ServeHTTP(rw, resumeReq)
	if rw.Code != http.StatusOK {
		t.Fatalf("继续导入接口失败: %d %s", rw.Code, rw.Body.String())
	}
	doneJob, doneProblems := pollUntil(token, "completed")
	if doneJob.CreatedCount != 3 || doneJob.DraftCount != 1 || doneJob.PublishedCount != 2 || len(doneProblems) != 3 {
		t.Fatalf("续跑完成结果异常: job=%+v problems=%+v", doneJob, doneProblems)
	}

	// 5. 预览阶段直接调用 POST /cancel（空体默认 discard）
	token2 := uploadPreview()
	cw2 := httptest.NewRecorder()
	r.ServeHTTP(cw2, httptest.NewRequest(http.MethodPost, "/question/import/jobs/"+token2+"/cancel", nil))
	if cw2.Code != http.StatusOK {
		t.Fatalf("预览阶段取消接口失败: %d %s", cw2.Code, cw2.Body.String())
	}
	var cancelResp2 struct {
		Data struct {
			Job     models.QuestionImportJob         `json:"job"`
			Preview *questionsvc.PreviewImportResult `json:"preview"`
		} `json:"data"`
	}
	if err := json.Unmarshal(cw2.Body.Bytes(), &cancelResp2); err != nil {
		t.Fatal(err)
	}
	if cancelResp2.Data.Job.State != "canceled" || cancelResp2.Data.Preview != nil {
		t.Fatalf("预览阶段取消响应异常: %+v", cancelResp2.Data)
	}
}

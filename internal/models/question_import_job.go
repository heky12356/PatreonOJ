package models

import "time"

// QuestionImportJob 记录题包预览暂存与后台异步导入任务的状态和统计结果
type QuestionImportJob struct {
	ID                string    `gorm:"type:varchar(64);primaryKey" json:"id"`
	CreatedBy         string    `gorm:"type:varchar(64);index" json:"created_by"`
	Filename          string    `gorm:"type:varchar(255)" json:"filename"`
	ArchivePath       string    `gorm:"type:varchar(512)" json:"-"`
	FormatVersion     int       `json:"format_version"`
	State             string    `gorm:"type:varchar(32);index" json:"state"`      // 任务状态：previewed、queued、running、pausing、paused、canceled、completed、failed
	TargetStatus      string    `gorm:"type:varchar(32)" json:"target_status"`    // 目标状态：draft、published
	DuplicatePolicy   string    `gorm:"type:varchar(32)" json:"duplicate_policy"` // 重号处理策略：draft、skip、abort
	VerifySolution    bool      `json:"verify_solution"`
	TotalProblems     int       `json:"total_problems"`
	ProcessedProblems int       `json:"processed_problems"`
	CreatedCount      int       `json:"created_count"`
	PublishedCount    int       `json:"published_count"`
	DraftCount        int       `json:"draft_count"`
	SkippedCount      int       `json:"skipped_count"`
	FailedCount       int       `json:"failed_count"`
	CurrentProblem    string    `gorm:"type:varchar(255)" json:"current_problem"`
	ErrorMessage      string    `gorm:"type:text" json:"error_message,omitempty"`
	SummaryJSON       string    `gorm:"type:longtext" json:"-"`
	ExpiresAt         time.Time `gorm:"index" json:"expires_at"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

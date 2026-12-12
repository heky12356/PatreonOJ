package models

import (
	"gorm.io/gorm"
	"time"
)

// Outbox rows are committed with the authoritative SQL mutation. The optional
// projector removes them only after Neo4j has committed an idempotent snapshot.
type KnowledgeOutbox struct {
	ID        uint64 `gorm:"primaryKey;autoIncrement"`
	CreatedAt time.Time
}

type KnowledgeProjectionLock struct {
	ID uint `gorm:"primaryKey;autoIncrement:false"`
}

func EnqueueKnowledgeProjection(tx *gorm.DB) error { return tx.Create(&KnowledgeOutbox{}).Error }

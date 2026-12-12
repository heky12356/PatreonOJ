package graph

import (
	"context"
	"log"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"patreonoj/internal/models"
)

// Snapshot contains only public curriculum facts. Personal learning evidence
// remains in SQL. At the present scale a full atomic snapshot is inexpensive.
type KnowledgeSnapshot struct {
	Concepts   []models.KnowledgeConcept
	Aliases    []models.KnowledgeConceptAlias
	Questions  []models.Question
	Alignments []models.QuestionConcept
	Edges      []models.KnowledgeConceptEdge
}

func DrainKnowledgeProjection(ctx context.Context, db *gorm.DB, publish func(context.Context, KnowledgeSnapshot) error) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		guard := models.KnowledgeProjectionLock{ID: 1}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&guard).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&guard, 1).Error; err != nil {
			return err
		}
		var events []models.KnowledgeOutbox
		if err := tx.Order("id ASC").Limit(500).Find(&events).Error; err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		var snapshot KnowledgeSnapshot
		if err := tx.Where("review_status = ?", "approved").Find(&snapshot.Concepts).Error; err != nil {
			return err
		}
		if err := tx.Find(&snapshot.Aliases).Error; err != nil {
			return err
		}
		if err := tx.Select("id, question_id, title, difficulty, tags, status").Where("status = ?", "published").Find(&snapshot.Questions).Error; err != nil {
			return err
		}
		published := tx.Model(&models.Question{}).Select("id").Where("status = ?", "published")
		if err := tx.Where("review_status = ? AND question_id IN (?)", "approved", published).Find(&snapshot.Alignments).Error; err != nil {
			return err
		}
		if err := tx.Where("review_status <> ? AND (edge_type <> ? OR (source = ? AND review_status = ?))", "rejected", "PREREQUISITE", "manual", "approved").Find(&snapshot.Edges).Error; err != nil {
			return err
		}
		if err := publish(ctx, snapshot); err != nil {
			return err
		}
		ids := make([]uint64, 0, len(events))
		for _, e := range events {
			ids = append(ids, e.ID)
		}
		// Delete these exact events. An auto-increment watermark could lose an event
		// allocated by an earlier, still-uncommitted SQL transaction.
		return tx.Where("id IN ?", ids).Delete(&models.KnowledgeOutbox{}).Error
	})
}

func (c *Neo4jClient) PublishKnowledge(ctx context.Context, s KnowledgeSnapshot) error {
	concepts := make([]map[string]interface{}, 0, len(s.Concepts))
	for _, v := range s.Concepts {
		concepts = append(concepts, map[string]interface{}{"id": int64(v.ID), "key": v.Key, "name": v.Name, "definition": v.Definition, "review_status": v.ReviewStatus})
	}
	questions := make([]map[string]interface{}, 0, len(s.Questions))
	for _, v := range s.Questions {
		questions = append(questions, map[string]interface{}{"id": v.Id, "question_id": v.QuestionId, "title": v.Title, "difficulty": v.Difficulty})
	}
	aliases := make([]map[string]interface{}, 0, len(s.Aliases))
	for _, v := range s.Aliases {
		aliases = append(aliases, map[string]interface{}{"concept_id": int64(v.ConceptID), "name": v.Name})
	}
	alignments := make([]map[string]interface{}, 0, len(s.Alignments))
	for _, v := range s.Alignments {
		alignments = append(alignments, map[string]interface{}{"question_id": v.QuestionID, "concept_id": int64(v.ConceptID), "role": v.Role, "weight": v.Weight, "source": v.Source, "confidence": v.Confidence, "review_status": v.ReviewStatus})
	}
	_, err := c.ExecuteWrite(ctx, func(tx neo4j.ManagedTransaction) (interface{}, error) {
		run := func(query string, params map[string]interface{}) error {
			r, err := tx.Run(ctx, query, params)
			if err != nil {
				return err
			}
			_, err = r.Consume(ctx)
			return err
		}
		if err := run("MATCH (n:OJKnowledgeProjection) DETACH DELETE n", nil); err != nil {
			return nil, err
		}
		if err := run("UNWIND $rows AS row CREATE (c:OJKnowledgeProjection:OJConcept) SET c = row", map[string]interface{}{"rows": concepts}); err != nil {
			return nil, err
		}
		if err := run("UNWIND $rows AS row CREATE (q:OJKnowledgeProjection:OJQuestion) SET q = row", map[string]interface{}{"rows": questions}); err != nil {
			return nil, err
		}
		if err := run("UNWIND $rows AS row MATCH (c:OJConcept {id: row.concept_id}) SET c.aliases = coalesce(c.aliases, []) + row.name", map[string]interface{}{"rows": aliases}); err != nil {
			return nil, err
		}
		if err := run("UNWIND $rows AS row MATCH (q:OJQuestion {id: row.question_id}), (c:OJConcept {id: row.concept_id}) CREATE (q)-[r:ALIGNED_WITH]->(c) SET r = row", map[string]interface{}{"rows": alignments}); err != nil {
			return nil, err
		}
		// Relationship names are a static allowlist, never user-provided Cypher.
		for _, kind := range []string{"BROADER", "PART_OF", "RELATED", "PREREQUISITE"} {
			rows := []map[string]interface{}{}
			for _, v := range s.Edges {
				if v.EdgeType == kind {
					rows = append(rows, map[string]interface{}{"from": int64(v.FromConceptID), "to": int64(v.ToConceptID), "source": v.Source, "confidence": v.Confidence, "review_status": v.ReviewStatus})
				}
			}
			if err := run("UNWIND $rows AS row MATCH (a:OJConcept {id: row.from}), (b:OJConcept {id: row.to}) CREATE (a)-[r:"+kind+"]->(b) SET r = row", map[string]interface{}{"rows": rows}); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	return err
}

func StartKnowledgeProjection(db *gorm.DB, c *Neo4jClient) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			attempt, stop := context.WithTimeout(ctx, 30*time.Second)
			err := DrainKnowledgeProjection(attempt, db, c.PublishKnowledge)
			stop()
			if err != nil && ctx.Err() == nil {
				log.Printf("knowledge projection will retry: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

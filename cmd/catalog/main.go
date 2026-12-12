package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"os"
	"patreonoj/internal/models"
	"patreonoj/internal/services/learning"
)

func main() {
	path := flag.String("db", "", "existing local SQLite COPY only")
	file := flag.String("catalog", "", "reviewed JSON catalog")
	apply := flag.Bool("apply", false, "commit local copy migration; default rolls back")
	flag.Parse()
	if *path == "" || *file == "" {
		panic("-db and -catalog required")
	}
	if _, err := os.Stat(*path); err != nil {
		panic(err)
	}
	var input struct {
		Version string `json:"version"`
		Status  string `json:"status"`
		Nodes   []struct {
			Key, Name, Kind, Definition string
			ParentKey                   string `json:"parent_key"`
			Aliases                     []string
		}
	}
	b, err := os.ReadFile(*file)
	if err != nil {
		panic(err)
	}
	if err = json.Unmarshal(b, &input); err != nil {
		panic(err)
	}
	if input.Status != "approved" || input.Version == "" {
		panic("draft catalog cannot be published")
	}
	db, err := gorm.Open(sqlite.Open(*path), &gorm.Config{})
	if err != nil {
		panic(err)
	}
	if err := db.AutoMigrate(&models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.KnowledgeConceptEdge{}, &models.KnowledgeOutbox{}); err != nil {
		panic(err)
	}
	preview := errors.New("preview")
	ids := map[string]uint{}
	err = db.Transaction(func(tx *gorm.DB) error {
		s := learning.NewLearningService(tx)
		for i, n := range input.Nodes {
			if _, ok := ids[n.Key]; ok {
				return errors.New("duplicate catalog key")
			}
			c, err := models.ResolveConcept(tx, n.Key)
			if err != nil {
				return err
			}
			if _, err = s.SaveConcept(c.ID, learning.ConceptInput{Name: n.Name, Definition: n.Definition, Aliases: n.Aliases, Kind: &n.Kind, CatalogVersion: &input.Version, SortOrder: &i}); err != nil {
				return err
			}
			ids[n.Key] = c.ID
		}
		for _, n := range input.Nodes {
			if n.ParentKey != "" {
				if ids[n.ParentKey] == 0 {
					return errors.New("missing parent")
				}
				if err := s.SaveConceptEdge(models.KnowledgeConceptEdge{FromConceptID: ids[n.Key], ToConceptID: ids[n.ParentKey], EdgeType: "BROADER", Source: "manual", ReviewStatus: "approved", Confidence: 1}); err != nil {
					return err
				}
			}
		}
		if !*apply {
			return preview
		}
		return nil
	})
	if err != nil && !errors.Is(err, preview) {
		panic(err)
	}
	fmt.Printf("catalog nodes=%d applied=%t; stable IDs and existing history preserved\n", len(ids), *apply)
}

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type missingObject struct {
	ID          uuid.UUID `json:"fileId"`
	Occurrences int       `json:"occurrences"`
	Problems    []string  `json:"problems"`
	Locations   []string  `json:"locations"`
}

// A complete bounded scan reports all missing UUID references together. This
// avoids a repeated stop/recover/retry cycle for each old problem and file.
func inventoryObjectReferences(ctx context.Context, src pgx.Tx, model *legacyModel, result *report) error {
	slugs := map[string]string{}
	for _, p := range model.Problems {
		slugs[p.Problem.ID.String()] = p.Problem.Slug
	}
	missing := map[uuid.UUID]*missingObject{}
	ids := []string{}
	for id := range slugs {
		ids = append(ids, id)
	}
	for _, table := range []string{"problem.revisions", "problem.drafts", "problem.testdata"} {
		rows, err := src.Query(ctx, `SELECT parent_id,id,data FROM `+qualified(table).Sanitize()+` WHERE parent_id=ANY($1::text[]) ORDER BY parent_id,id`, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var parent, id string
			var raw []byte
			if err := rows.Scan(&parent, &id, &raw); err != nil {
				rows.Close()
				return err
			}
			var value any
			if err := json.Unmarshal(raw, &value); err != nil {
				rows.Close()
				return fmt.Errorf("malformed source JSON in %s/%s", table, id)
			}
			var walk func(any, string) error
			walk = func(value any, path string) error {
				switch v := value.(type) {
				case map[string]any:
					for key, child := range v {
						location := key
						if path != "" {
							location = path + "." + key
						}
						if key == "fileId" || key == "pdfFileId" {
							if text, ok := child.(string); ok && text != "" && text != uuid.Nil.String() {
								fileID, err := uuid.Parse(text)
								if err != nil {
									return fmt.Errorf("invalid file UUID in %s/%s", table, id)
								}
								if !model.Files[fileID] {
									entry := missing[fileID]
									if entry == nil {
										entry = &missingObject{ID: fileID, Problems: []string{}, Locations: []string{}}
										missing[fileID] = entry
									}
									entry.Occurrences++
									slug := slugs[parent]
									if slug == "" {
										slug = parent
									}
									if !contains(entry.Problems, slug) {
										entry.Problems = append(entry.Problems, slug)
									}
									label := table + ":" + location
									if !contains(entry.Locations, label) {
										entry.Locations = append(entry.Locations, label)
									}
								}
							}
						}
						if err := walk(child, location); err != nil {
							return err
						}
					}
				case []any:
					for _, child := range v {
						if err := walk(child, path+"[]"); err != nil {
							return err
						}
					}
				}
				return nil
			}
			if err := walk(value, ""); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	for _, entry := range missing {
		sort.Strings(entry.Problems)
		sort.Strings(entry.Locations)
		result.MissingObjects = append(result.MissingObjects, *entry)
	}
	sort.Slice(result.MissingObjects, func(i, j int) bool {
		return strings.Compare(result.MissingObjects[i].ID.String(), result.MissingObjects[j].ID.String()) < 0
	})
	if len(missing) > 0 {
		return fmt.Errorf("%d referenced file UUIDs have no source registry record; see missingObjects in the private report", len(missing))
	}
	return nil
}
func contains(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"hsoj/internal/auth"
)

func mergePersonalProfile(id uuid.UUID, profile, personal map[string]any) error {
	description, _ := personal["Description"].(string)
	if description == "" {
		description, _ = personal["description"].(string)
	}
	bio, _ := profile["bio"].(string)
	if strings.TrimSpace(description) != "" && bio != description {
		if bio != "" {
			bio += "\n\n"
		}
		bio += description
		if len(bio) > 4096 {
			return fmt.Errorf("personal profile %s exceeds the new biography limit", id)
		}
		profile["bio"] = bio
	}
	icon, _ := personal["IconURL"].(string)
	if icon == "" {
		icon, _ = personal["iconUrl"].(string)
	}
	if current, _ := profile["avatarUrl"].(string); current == "" && icon != "" {
		profile["avatarUrl"] = icon
	}
	return nil
}

// The old profile histories are retained. A merge becomes an additional revision
// so the current public profile never silently differs from its latest history.
func recordMergedProfiles(ctx context.Context, dst pgx.Tx, model *legacyModel) error {
	for id := range model.PersonalProfiles {
		var raw []byte
		if err := dst.QueryRow(ctx, `SELECT profile FROM auth.users WHERE id=$1`, id).Scan(&raw); err != nil {
			return err
		}
		var current auth.PublicProfile
		if err := json.Unmarshal(raw, &current); err != nil {
			return err
		}
		var number int
		var previous []byte
		err := dst.QueryRow(ctx, `SELECT revision_no,data->'profile' FROM auth.profile_revisions WHERE user_id=$1 ORDER BY revision_no DESC LIMIT 1`, id).Scan(&number, &previous)
		if err != nil && err != pgx.ErrNoRows {
			return err
		}
		var last auth.PublicProfile
		if len(previous) != 0 {
			if err := json.Unmarshal(previous, &last); err != nil {
				return err
			}
		}
		if err == nil && bytes.Equal(jsonBytes(last), jsonBytes(current)) {
			continue
		}
		revision := auth.ProfileRevision{ID: uuid.New(), RevisionNo: number + 1, Profile: current, ChangedBy: id, Reason: "Merge personal domain profile", CreatedAt: time.Now().UTC()}
		if _, err := dst.Exec(ctx, `INSERT INTO auth.profile_revisions(id,user_id,revision_no,data) VALUES($1,$2,$3,$4)`, revision.ID, id, revision.RevisionNo, jsonBytes(revision)); err != nil {
			return err
		}
	}
	return nil
}

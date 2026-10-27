package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"hsoj/internal/problem"
)

type convertedComponent struct {
	ID     uuid.UUID
	Draft  legacyDraft
	Judged *problem.TestDataRevision
}
type convertedRevision struct {
	ID        uuid.UUID
	Number    int
	Document  map[string]any
	Data      uuid.UUID
	Files     uuid.UUID
	Action    string
	Operation uuid.UUID
	State     problem.State
	Actor     uuid.UUID
	Reason    string
	At        time.Time
	Published *time.Time
}
type convertedProblem struct {
	Source     legacyProblem
	Revisions  []convertedRevision
	Components map[uuid.UUID]convertedComponent
	Grants     []problem.Grant
	ACLs       []problem.ACLRevision
	Head       uuid.UUID
	Published  uuid.UUID
}

func stable(id uuid.UUID, name string) uuid.UUID {
	sum := sha256.Sum256(append(append([]byte{}, id[:]...), []byte(name)...))
	var out uuid.UUID
	copy(out[:], sum[:16])
	out[6] = (out[6] & 15) | 128
	out[8] = (out[8] & 63) | 128
	return out
}
func nullable(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}
func snapshotDocument(p legacyProblem, r legacyRevision) map[string]any {
	metadata := r.Metadata
	if metadata == nil && p.PublishedBaseline.RevisionID == r.ID {
		metadata = p.PublishedBaseline.Metadata
	}
	if metadata == nil {
		metadata = map[string]any{"meta": p.Meta, "languages": p.Problem.Languages}
	}
	raw := jsonBytes(metadata)
	metadata = map[string]any{}
	_ = json.Unmarshal(raw, &metadata)
	meta, ok := metadata["meta"].(map[string]any)
	if !ok {
		meta = map[string]any{}
		metadata["meta"] = meta
	}
	if meta["tagNames"] == nil {
		meta["tagNames"] = []string{}
	}
	if meta["difficulty"] == nil {
		meta["difficulty"] = 0
	}
	if metadata["languages"] == nil {
		metadata["languages"] = []problem.ProblemLanguage{}
	}
	config := r.TypeConfig
	if config == nil {
		config = map[string]any{}
	}
	return map[string]any{"branches": r.Branches, "typeCode": r.TypeCode, "typeConfig": config, "timeLimitMs": r.TimeLimitMS, "memoryLimitKb": r.MemoryLimitKB, "metadata": metadata}
}
func summarized(document map[string]any) map[string]any {
	copy := map[string]any{}
	_ = json.Unmarshal(jsonBytes(document), &copy)
	copy["typeConfig"] = map[string]any{}
	if branches, ok := copy["branches"].([]any); ok {
		out := []any{}
		for _, raw := range branches {
			b, _ := raw.(map[string]any)
			out = append(out, map[string]any{"branch": b["branch"], "language": b["language"], "title": b["title"]})
		}
		copy["branches"] = out
	}
	if meta, ok := copy["metadata"].(map[string]any); ok {
		if languages, ok := meta["languages"].([]any); ok {
			for _, raw := range languages {
				if language, ok := raw.(map[string]any); ok {
					delete(language, "template")
				}
			}
		}
	}
	return copy
}
func draftFromJudged(data problem.TestDataRevision) legacyDraft {
	out := legacyDraft{TypeCode: "traditional", SubtaskMode: len(data.Groups) > 1, Groups: []problem.DraftGroup{}, Reason: data.Reason, UpdatedAt: data.CreatedAt, UpdatedBy: data.CreatedBy}
	names := map[uuid.UUID]string{}
	for _, g := range data.Groups {
		names[g.ID] = g.Name
	}
	for _, g := range data.Groups {
		group := problem.DraftGroup{Name: g.Name, Ordinal: g.Ordinal, ScoringType: g.ScoringType, Score: g.Score, TimeLimitMS: g.TimeLimitMS, MemoryLimitKB: g.MemoryLimitKB, Cases: []problem.DraftCase{}}
		for _, id := range g.DependencyGroupIDs {
			if name, ok := names[id]; ok {
				group.DependencyGroupNames = append(group.DependencyGroupNames, name)
			}
		}
		for _, c := range g.Cases {
			out.TypeCode = c.Type
			group.Cases = append(group.Cases, problem.DraftCase{Type: c.Type, Input: c.Input, ExpectedOutput: c.ExpectedOutput, Config: c.Config})
		}
		out.Groups = append(out.Groups, group)
	}
	return out
}
func buildProblem(p legacyProblem, source problemSource, model *legacyModel, now time.Time) (convertedProblem, error) {
	out := convertedProblem{Source: p, Components: map[uuid.UUID]convertedComponent{}, Grants: append([]problem.Grant{}, source.Grants...)}
	sort.Slice(source.Revisions, func(i, j int) bool {
		if source.Revisions[i].CreatedAt.Equal(source.Revisions[j].CreatedAt) {
			return source.Revisions[i].RevisionNo < source.Revisions[j].RevisionNo
		}
		return source.Revisions[i].CreatedAt.Before(source.Revisions[j].CreatedAt)
	})
	var current, published *legacyRevision
	for i := range source.Revisions {
		r := &source.Revisions[i]
		if r.ProblemID != p.Problem.ID {
			return out, fmt.Errorf("revision problem reference differs")
		}
		if r.ID == p.Problem.CurrentRevisionID {
			current = r
		}
		if r.State == problem.StateActive && r.PublishedAt != nil && (published == nil || r.RevisionNo > published.RevisionNo) {
			published = r
		}
	}
	if current == nil {
		return out, fmt.Errorf("current revision is missing")
	}
	for _, b := range current.Branches {
		if len(bytes.TrimSpace([]byte(b.Title))) == 0 {
			return out, fmt.Errorf("current branch title is blank")
		}
	}
	if published != nil && published.Visibility == "public" {
		subject := p.Problem.DomainID
		if p.Problem.Exposed {
			subject = uuid.Nil
		}
		if domainIsPersonal(subject, model) {
			subject = p.Problem.OwnerID
			out.Grants = append(out.Grants, problem.Grant{ID: stable(p.Problem.ID, "implicit-owner-view"), ProblemID: p.Problem.ID, Subject: problem.SubjectUser, SubjectID: subject, Permission: problem.PermissionView, Effect: problem.EffectAllow, CreatedBy: p.Problem.OwnerID, CreatedAt: now})
		} else {
			out.Grants = append(out.Grants, problem.Grant{ID: stable(p.Problem.ID, "implicit-domain-view"), ProblemID: p.Problem.ID, Subject: problem.SubjectDomain, SubjectID: subject, Permission: problem.PermissionView, Effect: problem.EffectAllow, CreatedBy: p.Problem.OwnerID, CreatedAt: now})
		}
	}
	// Each original immutable testdata UUID stays valid for historical jobs.
	for _, data := range source.Testdata {
		if data.ProblemID != p.Problem.ID {
			return out, fmt.Errorf("testdata problem reference differs")
		}
		d := data
		out.Components[d.ID] = convertedComponent{d.ID, draftFromJudged(d), &d}
	}
	drafts := append([]legacyDraft{}, source.Drafts...)
	sort.SliceStable(drafts, func(i, j int) bool { return drafts[i].UpdatedAt.Before(drafts[j].UpdatedAt) })
	for i, d := range drafts {
		id := stable(p.Problem.ID, fmt.Sprintf("draft:%d:%s", i, d.UpdatedAt.Format(time.RFC3339Nano)))
		out.Components[id] = convertedComponent{id, d, nil}
	}
	contentAt := func(at time.Time) legacyRevision {
		selected := source.Revisions[0]
		for _, r := range source.Revisions {
			if !r.CreatedAt.After(at) {
				selected = r
			}
		}
		return selected
	}
	dataAt := func(at time.Time, publishedOnly bool) uuid.UUID {
		var selected uuid.UUID
		var latest time.Time
		for _, d := range source.Testdata {
			if d.PublishedAt == nil || d.PublishedAt.After(at) {
				continue
			}
			if selected == uuid.Nil || d.PublishedAt.After(latest) {
				selected = d.ID
				latest = *d.PublishedAt
			}
		}
		if !publishedOnly {
			for i, d := range drafts {
				if !d.UpdatedAt.After(at) && (selected == uuid.Nil || !d.UpdatedAt.Before(latest)) {
					selected = stable(p.Problem.ID, fmt.Sprintf("draft:%d:%s", i, d.UpdatedAt.Format(time.RFC3339Nano)))
					latest = d.UpdatedAt
				}
			}
		}
		return selected
	}
	filesAt := func(at time.Time) uuid.UUID {
		var id uuid.UUID
		for _, f := range source.Files {
			if !f.CreatedAt.After(at) {
				id = f.ID
			}
		}
		return id
	}
	for _, r := range source.Revisions {
		out.Revisions = append(out.Revisions, convertedRevision{ID: r.ID, Document: snapshotDocument(p, r), Data: dataAt(r.CreatedAt, r.State == problem.StateActive), Files: filesAt(r.CreatedAt), Action: "edit", Operation: r.ID, State: r.State, Actor: r.CreatedBy, Reason: r.Reason, At: r.CreatedAt, Published: r.PublishedAt})
		if r.PublishedAt != nil {
			out.Revisions[len(out.Revisions)-1].Action = "publish"
		}
	}
	for i, d := range drafts {
		id := stable(p.Problem.ID, fmt.Sprintf("draft:%d:%s", i, d.UpdatedAt.Format(time.RFC3339Nano)))
		out.Revisions = append(out.Revisions, convertedRevision{ID: stable(id, "revision"), Document: snapshotDocument(p, contentAt(d.UpdatedAt)), Data: id, Files: filesAt(d.UpdatedAt), Action: "edit_testdata", Operation: stable(id, "operation"), State: problem.StateDraft, Actor: d.UpdatedBy, Reason: d.Reason, At: d.UpdatedAt})
	}
	for _, d := range source.Testdata {
		if d.PublishedAt == nil {
			continue
		}
		at := *d.PublishedAt
		out.Revisions = append(out.Revisions, convertedRevision{ID: stable(d.ID, "dataset-publication"), Document: snapshotDocument(p, contentAt(at)), Data: d.ID, Files: filesAt(at), Action: "publish_testdata", Operation: stable(d.ID, "dataset-operation"), State: problem.StateActive, Actor: d.CreatedBy, Reason: d.Reason, At: at, Published: &at})
	}
	for _, f := range source.Files {
		out.Revisions = append(out.Revisions, convertedRevision{ID: stable(f.ID, "whole-problem-revision"), Document: snapshotDocument(p, contentAt(f.CreatedAt)), Data: dataAt(f.CreatedAt, false), Files: f.ID, Action: "files_" + f.Action, Operation: f.Operation, State: problem.StateDraft, Actor: f.Actor, Reason: f.Reason, At: f.CreatedAt})
	}
	sort.SliceStable(out.Revisions, func(i, j int) bool {
		if out.Revisions[i].At.Equal(out.Revisions[j].At) {
			return out.Revisions[i].ID.String() < out.Revisions[j].ID.String()
		}
		return out.Revisions[i].At.Before(out.Revisions[j].At)
	})
	// The former modules could publish independently. Capture their effective
	// final published combination before constructing the independent draft.
	if published != nil {
		r := convertedRevision{ID: stable(p.Problem.ID, "migrated-published"), Document: snapshotDocument(p, *published), Data: dataAt(now, true), Files: filesAt(now), Action: "publish", Operation: stable(p.Problem.ID, "migration-publish"), State: problem.StateActive, Actor: p.Problem.OwnerID, Reason: "迁移原有发布内容与评测数据", At: now, Published: &now}
		if original, ok := out.Components[r.Data]; ok && original.Judged != nil {
			copied := *original.Judged
			copied.ID = stable(p.Problem.ID, "migrated-published-testdata")
			copied.ProblemRevisionID = r.ID
			out.Components[copied.ID] = convertedComponent{copied.ID, original.Draft, &copied}
			r.Data = copied.ID
		}
		out.Revisions = append(out.Revisions, r)
		out.Published = r.ID
		out.Head = r.ID
	}
	head := convertedRevision{ID: stable(p.Problem.ID, "migrated-draft"), Document: snapshotDocument(p, *current), Data: dataAt(now, false), Files: filesAt(now), Action: "edit", Operation: stable(p.Problem.ID, "migration-draft"), State: problem.StateDraft, Actor: p.Problem.OwnerID, Reason: "迁移当前整题草稿", At: now.Add(time.Nanosecond)}
	if p.Problem.DeletedAt != nil {
		head.State = problem.StateRetracted
	}
	same := false
	if out.Published != uuid.Nil {
		last := out.Revisions[len(out.Revisions)-1]
		same = bytes.Equal(jsonBytes(last.Document), jsonBytes(head.Document)) && last.Data == head.Data && last.Files == head.Files && p.Problem.DeletedAt == nil
	}
	if !same {
		out.Revisions = append(out.Revisions, head)
		out.Head = head.ID
	}
	for i := range out.Revisions {
		out.Revisions[i].Number = i + 1
		if out.Revisions[i].Operation == uuid.Nil {
			out.Revisions[i].Operation = out.Revisions[i].ID
		}
		if out.Revisions[i].Actor != uuid.Nil {
			if _, ok := model.Users[out.Revisions[i].Actor]; !ok {
				return out, fmt.Errorf("unknown operation actor %s", out.Revisions[i].Actor)
			}
		}
	}
	// Reconstruct business ACL snapshots while retaining the original audit rows
	// verbatim as evidence. Reversals traverse complete historical operations.
	currentGrants := map[uuid.UUID]problem.Grant{}
	for _, g := range source.Grants {
		currentGrants[g.ID] = g
	}
	implicit := append([]problem.Grant{}, out.Grants[len(source.Grants):]...)
	snapshot := func() []problem.Grant {
		items := append([]problem.Grant{}, implicit...)
		for _, g := range currentGrants {
			items = append(items, g)
		}
		sort.Slice(items, func(i, j int) bool { return items[i].ID.String() < items[j].ID.String() })
		return items
	}
	reversed := []problem.ACLRevision{}
	for _, c := range source.ACLChanges {
		reversed = append(reversed, problem.ACLRevision{ID: stable(c.ID, "problem-acl:"+p.Problem.ID.String()), Items: snapshot(), ChangedBy: c.Actor, Reason: c.Reason, CreatedAt: c.At})
		for _, row := range c.Rows {
			if row.Before != nil {
				currentGrants[row.ID] = *row.Before
			} else {
				delete(currentGrants, row.ID)
			}
		}
	}
	if len(reversed) > 0 {
		out.ACLs = append(out.ACLs, problem.ACLRevision{ID: stable(p.Problem.ID, "original-acl-baseline"), Items: snapshot(), ChangedBy: p.Problem.OwnerID, Reason: "原授权历史起点", CreatedAt: p.Problem.CreatedAt})
	}
	for i := len(reversed) - 1; i >= 0; i-- {
		out.ACLs = append(out.ACLs, reversed[i])
	}
	out.ACLs = append(out.ACLs, problem.ACLRevision{ID: stable(p.Problem.ID, "migrated-acl"), Items: out.Grants, ChangedBy: p.Problem.OwnerID, Reason: "迁移题目授权", CreatedAt: now})
	for i := range out.ACLs {
		out.ACLs[i].RevisionNo = i + 1
		for _, g := range out.ACLs[i].Items {
			if g.Subject == problem.SubjectUser {
				if _, ok := model.Users[g.SubjectID]; !ok {
					return out, fmt.Errorf("historical ACL user %s is unknown", g.SubjectID)
				}
			} else if !model.Domains[g.SubjectID] {
				return out, fmt.Errorf("historical ACL domain %s is unknown", g.SubjectID)
			}
		}
	}
	return out, nil
}

func convertProblems(ctx context.Context, src, dst pgx.Tx, model *legacyModel, result *report) error {
	now := time.Now().UTC()
	for _, p := range model.Problems {
		source, err := readProblemSource(ctx, src, p, model)
		if err != nil {
			return err
		}
		converted, err := buildProblem(p, source, model, now)
		if err != nil {
			return err
		}
		if _, err := dst.Exec(ctx, `INSERT INTO problem.problems(id,slug,owner_id,bank_id,created_at,updated_at,deleted_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, p.Problem.ID, p.Problem.Slug, p.Problem.OwnerID, p.Problem.BankID.String(), p.Problem.CreatedAt, p.Problem.UpdatedAt, p.Problem.DeletedAt); err != nil {
			return err
		}
		for _, d := range converted.Components {
			var judged any
			if d.Judged != nil {
				judged = jsonBytes(d.Judged)
			}
			if _, err := dst.Exec(ctx, `INSERT INTO problem.testdata(id,problem_id,draft,judge_data) VALUES($1,$2,$3,$4)`, d.ID, p.Problem.ID, jsonBytes(d.Draft), judged); err != nil {
				return err
			}
			result.Components++
		}
		contentIDs := map[uuid.UUID]bool{}
		for _, r := range converted.Revisions {
			content := stable(p.Problem.ID, "content:"+string(jsonBytes(r.Document)))
			if !contentIDs[content] {
				if _, err := dst.Exec(ctx, `INSERT INTO problem.content_versions(id,problem_id,data,summary) VALUES($1,$2,$3,$4)`, content, p.Problem.ID, jsonBytes(r.Document), jsonBytes(summarized(r.Document))); err != nil {
					return err
				}
				contentIDs[content] = true
			}
			if _, err := dst.Exec(ctx, `INSERT INTO problem.revisions(id,problem_id,revision_no,content_id,testdata_id,file_manifest_id,action,operation_id,state,created_by,reason,created_at,published_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, r.ID, p.Problem.ID, r.Number, content, nullable(r.Data), nullable(r.Files), r.Action, r.Operation, r.State, nullable(r.Actor), r.Reason, r.At, r.Published); err != nil {
				return err
			}
			result.Revisions++
		}
		aclID := stable(p.Problem.ID, "migrated-acl")
		for _, entry := range converted.ACLs {
			if _, err := dst.Exec(ctx, `INSERT INTO problem.acl_revisions(id,problem_id,revision_no,created_by,reason,created_at) VALUES($1,$2,$3,$4,$5,$6)`, entry.ID, p.Problem.ID, entry.RevisionNo, nullable(entry.ChangedBy), entry.Reason, entry.CreatedAt); err != nil {
				return err
			}
			for _, g := range entry.Items {
				var user, group any
				if g.Subject == problem.SubjectUser {
					user = g.SubjectID
				} else {
					group = g.SubjectID.String()
				}
				roles := []string{}
				for _, role := range g.DomainRoles {
					roles = append(roles, string(role))
				}
				if _, err := dst.Exec(ctx, `INSERT INTO problem.acl_entries(revision_id,id,user_id,domain_id,domain_roles,permission,effect,expires_at,created_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, entry.ID, g.ID, user, group, roles, g.Permission, g.Effect, g.ExpiresAt, nullable(g.CreatedBy), g.CreatedAt); err != nil {
					return err
				}
			}
			result.ACLs++
		}
		if _, err := dst.Exec(ctx, `UPDATE problem.problems SET current_revision_id=$2,published_revision_id=$3,acl_revision_id=$4 WHERE id=$1`, p.Problem.ID, converted.Head, nullable(converted.Published), aclID); err != nil {
			return err
		}
	}
	return nil
}

func validateDestination(ctx context.Context, dst pgx.Tx, model *legacyModel, result *report) error {
	var count int
	if err := dst.QueryRow(ctx, `SELECT count(*) FROM problem.problems`).Scan(&count); err != nil {
		return err
	}
	if count != len(model.Problems) {
		return fmt.Errorf("problem count differs")
	}
	for _, table := range []string{"auth.users", "auth.sessions", "judge.submissions", "judge.revisions", "storage.files", "storage.file_versions", "storage.problem_file_entries", "audit.events", "audit.row_history"} {
		if expected, ok := result.SourceTables[table]; ok {
			var actual int64
			if err := dst.QueryRow(ctx, `SELECT count(*) FROM `+qualified(table).Sanitize()).Scan(&actual); err != nil {
				return err
			}
			if actual != expected {
				return fmt.Errorf("retained table %s count differs", table)
			}
		}
	}
	if err := dst.QueryRow(ctx, `SELECT count(*) FROM problem.problems p WHERE NOT EXISTS(SELECT 1 FROM problem.revisions r WHERE r.id=p.current_revision_id AND r.problem_id=p.id)`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("current revision references are incomplete")
	}
	return nil
}

package judge

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

type listProblemKey struct {
	actor uuid.UUID
	slug  string
}
type listProblemPermissionKey struct {
	actor      uuid.UUID
	problemID  uuid.UUID
	permission problem.Permission
}
type listProblemResult struct {
	detail problem.ProblemDetail
	err    error
}
type listProblemStore struct {
	ProblemStore
	details         map[listProblemKey]listProblemResult
	permissions     map[string]bool
	permissionsByID map[listProblemPermissionKey]bool
}

type listContestAccessKey struct {
	actor   uuid.UUID
	contest uuid.UUID
	virtual uuid.UUID
}

// listContestPolicy holds contest authorization facts only for the detached
// service used by one database-backed ListPaged call.
type listContestPolicy struct {
	ContestVisibilitySource
	contestResultPolicy
	virtualPolicy virtualContestResultPolicy
	decisions     map[listContestAccessKey][5]bool
}

func (p *listContestPolicy) ContestSubmissionAccess(actor, contest uuid.UUID, now time.Time) (manage, results, shared, caseFiles, caseDetails bool) {
	key := listContestAccessKey{actor: actor, contest: contest}
	if decision, ok := p.decisions[key]; ok {
		return decision[0], decision[1], decision[2], decision[3], decision[4]
	}
	manage, results, shared, caseFiles, caseDetails = p.contestResultPolicy.ContestSubmissionAccess(actor, contest, now)
	p.decisions[key] = [5]bool{manage, results, shared, caseFiles, caseDetails}
	return
}

func (p *listContestPolicy) VirtualContestSubmissionAccess(actor, contest, virtual uuid.UUID, now time.Time) (manage, results, shared, caseFiles, caseDetails bool) {
	key := listContestAccessKey{actor: actor, contest: contest, virtual: virtual}
	if decision, ok := p.decisions[key]; ok {
		return decision[0], decision[1], decision[2], decision[3], decision[4]
	}
	if p.virtualPolicy != nil {
		manage, results, shared, caseFiles, caseDetails = p.virtualPolicy.VirtualContestSubmissionAccess(actor, contest, virtual, now)
	}
	p.decisions[key] = [5]bool{manage, results, shared, caseFiles, caseDetails}
	return
}

func (p *listProblemStore) Problem(actor uuid.UUID, slug string) (problem.ProblemDetail, error) {
	key := listProblemKey{actor, slug}
	if value, ok := p.details[key]; ok {
		return value.detail, value.err
	}
	detail, err := p.ProblemStore.Problem(actor, slug)
	p.details[key] = listProblemResult{detail, err}
	return detail, err
}
func (p *listProblemStore) Can(actor uuid.UUID, slug string, permission problem.Permission) bool {
	key := actor.String() + ":" + slug + ":" + string(permission)
	if value, ok := p.permissions[key]; ok {
		return value
	}
	value := p.ProblemStore.Can(actor, slug, permission)
	p.permissions[key] = value
	return value
}

func (p *listProblemStore) CanID(actor, problemID uuid.UUID, permission problem.Permission) bool {
	key := listProblemPermissionKey{actor: actor, problemID: problemID, permission: permission}
	if value, ok := p.permissionsByID[key]; ok {
		return value
	}
	value := p.ProblemStore.CanID(actor, problemID, permission)
	p.permissionsByID[key] = value
	return value
}

func (p *listProblemStore) CanDownloadSubmissionTestdataIDTx(tx *sql.Tx, actor, problemID uuid.UUID) bool {
	key := listProblemPermissionKey{actor: actor, problemID: problemID, permission: "testdata-download"}
	if value, ok := p.permissionsByID[key]; ok {
		return value
	}
	value := p.ProblemStore.CanDownloadSubmissionTestdataIDTx(tx, actor, problemID)
	p.permissionsByID[key] = value
	return value
}

// Read only filtered submission headers and their current metrics. Histories,
// sources, case files and score snapshots are not needed to select a list page.
func (s *Service) listDatabase(actor uuid.UUID, query SubmissionQuery) ([]SubmissionView, int, error) {
	if query.Scope == "team" && (query.TeamID == uuid.Nil || s.teamAccess == nil || !s.teamAccess.MayViewTeamSubmissions(query.TeamID, actor)) {
		return nil, 0, ErrSubmissionForbidden
	}
	args := []any{}
	where := []string{"s.deleted_at IS NULL", "s.data->'submission'->>'batchId' IS NULL"}
	param := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	store := &listProblemStore{ProblemStore: s.problems, details: map[listProblemKey]listProblemResult{}, permissions: map[string]bool{}, permissionsByID: map[listProblemPermissionKey]bool{}}
	next := NewService(store, s.identities)
	next.contestVisibility = s.contestVisibility
	if policy, ok := s.contestVisibility.(contestResultPolicy); ok {
		vPolicy, _ := s.contestVisibility.(virtualContestResultPolicy)
		next.contestVisibility = &listContestPolicy{ContestVisibilitySource: s.contestVisibility, contestResultPolicy: policy, virtualPolicy: vPolicy, decisions: map[listContestAccessKey][5]bool{}}
	}
	manageContest, sharedContest := false, false
	if query.ContestID != uuid.Nil {
		manageContest, _, sharedContest, _, _ = next.submissionContestAccess(actor, query.ContestID, query.VirtualParticipationID)
	}
	if query.Scope == "mine" && (query.ContestID == uuid.Nil || !manageContest && !sharedContest) {
		where = append(where, "s.data->'submission'->>'userId'="+param(actor.String()))
	}
	if query.Scope == "public" {
		where = append(where, "COALESCE((s.data->'submission'->'sharing'->>'isPublic')::boolean,false)")
	}
	if query.ProblemSlug != "" {
		where = append(where, "s.data->'submission'->>'problemId'=(SELECT id::text FROM problem.problems WHERE slug="+param(strings.ToLower(strings.TrimSpace(query.ProblemSlug)))+")")
	}
	if query.CreatedFrom != nil {
		where = append(where, "(s.data->'submission'->>'createdAt')::timestamptz >= "+param(query.CreatedFrom.UTC()))
	}
	if query.CreatedBefore != nil {
		where = append(where, "(s.data->'submission'->>'createdAt')::timestamptz < "+param(query.CreatedBefore.UTC()))
	}
	if len(query.Languages) > 0 {
		where = append(where, "s.data->'submission'->>'language'=ANY("+param(query.Languages)+"::text[])")
	}
	if text := strings.ToLower(strings.TrimSpace(query.Q)); text != "" {
		value := param(text)
		where = append(where, "(strpos(lower(COALESCE(p.slug,s.data->'submission'->>'problemSlug')),"+value+")>0 OR strpos(lower(COALESCE(s.data->'submission'->>'problemTitle','')),"+value+")>0 OR starts_with(s.id,"+value+"))")
	}
	if len(query.UserIDs) > 0 {
		ids := []string{}
		for _, id := range query.UserIDs {
			ids = append(ids, id.String())
		}
		where = append(where, "s.data->'submission'->>'userId'=ANY("+param(ids)+"::text[])")
	}
	if query.ContestID != uuid.Nil {
		where = append(where, "s.data->'submission'->>'contestId'="+param(query.ContestID.String()))
	}
	if query.VirtualParticipationID != uuid.Nil {
		where = append(where, "s.data->'submission'->>'virtualParticipationId'="+param(query.VirtualParticipationID.String()))
	} else if query.ContestID != uuid.Nil {
		where = append(where, "COALESCE(s.data->'submission'->>'virtualParticipationId','')=''")
	}
	if query.TeamID != uuid.Nil && query.Scope != "team" {
		where = append(where, "s.data->'submission'->>'teamId'="+param(query.TeamID.String()))
	}
	if query.Scope == "public" || query.Scope == "team" {
		where = append(where, "NOT COALESCE((s.data->'submission'->>'temporary')::bool,false)")
	}
	if query.Scope == "team" {
		team := param(query.TeamID.String())
		where = append(where, `(s.data->'submission'->>'teamId'=`+team+` OR (s.data->'submission'->>'teamId' IS NULL AND EXISTS(SELECT 1 FROM team.members m WHERE m.parent_id=`+team+` AND m.id=s.data->'submission'->>'userId' AND m.deleted_at IS NULL)))`)
		if query.Subject == "personal" {
			where = append(where, "s.data->'submission'->>'teamId' IS NULL")
		}
		if query.Subject == "team" {
			where = append(where, "s.data->'submission'->>'teamId'="+team)
		}
	}
	rows, err := s.db.Query(`SELECT (s.data->'submission')||jsonb_build_object('problemSlug',COALESCE(p.slug,s.data->'submission'->>'problemSlug'),'codeBytes',COALESCE(NULLIF((s.data->'submission'->>'codeBytes')::bigint,0),octet_length(COALESCE(s.data->>'source',''))+octet_length(COALESCE(s.data->>'partnerSource',''))+COALESCE((SELECT sum((a->>'bytes')::bigint) FROM jsonb_array_elements(CASE WHEN jsonb_typeof(s.data->'answers')='array' THEN s.data->'answers' ELSE '[]'::jsonb END) a),0))),
 (r.data->'revision')-'cases'-'compileOutput'-'progress' || jsonb_build_object('cases','[]'::jsonb,'maxTimeMs',COALESCE((SELECT max((c->>'timeMs')::bigint) FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) c),0))
 FROM judge.submissions s LEFT JOIN problem.problems p ON p.id=(s.data->'submission'->>'problemId')::uuid JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL WHERE `+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, 0, err
	}
	next.teamAccess = s.teamAccess
	for rows.Next() {
		var rawSubmission, rawRevision []byte
		var submission Submission
		var revision SubmissionRevision
		if err := rows.Scan(&rawSubmission, &rawRevision); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if err := json.Unmarshal(rawSubmission, &submission); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if err := json.Unmarshal(rawRevision, &revision); err != nil {
			rows.Close()
			return nil, 0, err
		}
		next.items[submission.ID] = &StoredSubmission{Submission: submission, revisions: []SubmissionRevision{revision}}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	// Team membership selection is already expressed in SQL and authorized above.
	// Per-submission visibility and contest result projection still run normally.
	if query.Scope == "team" {
		query.Scope = ""
		query.TeamID = uuid.Nil
		query.Subject = ""
	}
	if query.Scope == "all" {
		query.Scope = ""
	}
	return next.ListPaged(actor, query)
}

// The scoreboard needs current metrics only, never source or testcase artifacts.
func (s *Service) contestSubmissionsDatabase(id uuid.UUID) ([]ContestSubmission, error) {
	return contestSubmissionsQuery(s.db, id, uuid.Nil)
}

func (s *Service) virtualContestSubmissionsDatabase(contestID, virtualID uuid.UUID) ([]ContestSubmission, error) {
	return contestSubmissionsQuery(s.db, contestID, virtualID)
}

// ContestSubmissionsInTransaction keeps scoreboard reads on their caller's connection.
func (s *Service) ContestSubmissionsInTransaction(tx *sql.Tx, id uuid.UUID) ([]ContestSubmission, error) {
	return contestSubmissionsQuery(tx, id, uuid.Nil)
}

// VirtualContestSubmissionsInTransaction keeps virtual scoreboard reads on their caller's connection.
func (s *Service) VirtualContestSubmissionsInTransaction(tx *sql.Tx, contestID, virtualID uuid.UUID) ([]ContestSubmission, error) {
	return contestSubmissionsQuery(tx, contestID, virtualID)
}

func contestSubmissionsQuery(query interface {
	Query(string, ...any) (*sql.Rows, error)
}, id, virtualID uuid.UUID) ([]ContestSubmission, error) {
	args := []any{id.String()}
	virtualClause := " AND COALESCE(s.data->'submission'->>'virtualParticipationId','')=''"
	if virtualID != uuid.Nil {
		args = append(args, virtualID.String())
		virtualClause = " AND s.data->'submission'->>'virtualParticipationId'=$2"
	}
	rows, err := query.Query(`SELECT s.id, s.data->'submission'->>'userId', COALESCE(p.slug,s.data->'submission'->>'problemSlug'), s.data->'submission'->>'createdAt',
 r.data->'revision'->>'status', r.data->'revision'->>'verdict', COALESCE((r.data->'revision'->>'score')::float8,0), COALESCE((r.data->'revision'->>'totalTimeMs')::bigint,0), r.data->'revision'->>'finishedAt'
 FROM judge.submissions s JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL
 LEFT JOIN problem.problems p ON p.id=(s.data->'submission'->>'problemId')::uuid
 WHERE s.deleted_at IS NULL AND s.data->'submission'->>'batchId' IS NULL AND s.data->'submission'->>'contestId'=$1`+virtualClause+` ORDER BY s.data->'submission'->>'createdAt',s.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ContestSubmission{}
	for rows.Next() {
		var item ContestSubmission
		var created string
		var finished *string
		if err := rows.Scan(&item.ID, &item.UserID, &item.ProblemSlug, &created, &item.Status, &item.Verdict, &item.Score, &item.TotalTimeMS, &finished); err != nil {
			return nil, err
		}
		item.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, err
		}
		if finished != nil {
			t, e := time.Parse(time.RFC3339Nano, *finished)
			if e != nil {
				return nil, e
			}
			item.FinishedAt = &t
		}
		item.VerdictCode = VerdictCode(item.Verdict)
		items = append(items, item)
	}
	return items, rows.Err()
}

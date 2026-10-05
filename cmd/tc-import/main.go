// Command tc-import converts the legacy (September model) TopCoder bank in
// an old database into the current problem model — branch statements, group
// scoring with explicit scores, file-id assets — and writes it into the
// current database through the live problem.Service APIs, so every
// validation and derived index runs exactly as it would in production.
//
// Legacy → current mapping:
//
//	revisions[].locales[]{locale,statementMode,sections} → Branches[]{Branch=locale,Language=locale,...}
//	testdata groups {ordinal,scoreWeight,scoringType,cases[]{weight,...}} → DraftGroup{Ordinal,Score=scoreWeight,ScoringType,Cases}
//	case/wrap assets {fileId} stay {fileId} (MinIO objects keep their keys)
//	owner/createdBy → -admin (a real account in the current database)
//
// The referenced storage.files rows are copied from the old database with
// owner remapped to -admin.  Run it while the API is stopped; the API picks
// everything up on the next boot.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"hsoj/internal/problem"
	"hsoj/internal/store"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type adminIdentity struct{ id uuid.UUID }

func (a adminIdentity) IsAdmin(user uuid.UUID) bool          { return user == a.id }
func (a adminIdentity) TeamIDsForUser(uuid.UUID) []uuid.UUID { return nil }

type legacyProblem struct {
	Slug       string
	Reason     string
	Tags       []string
	Difficulty int
	Languages  []problem.ProblemLanguage
	TypeConfig map[string]any
	TimeMS     int
	MemKB      int
	Branches   []problem.LocalizedContent
	Groups     []problem.DraftGroup
	FileIDs    []uuid.UUID
}

type legacyGroup struct {
	Name        string `json:"name"`
	ScoringType string `json:"scoringType"`
	ScoreWeight any    `json:"scoreWeight"`
	Cases       []struct {
		Type           string          `json:"type"`
		Input          json.RawMessage `json:"input"`
		ExpectedOutput json.RawMessage `json:"expectedOutput"`
	} `json:"cases"`
}

func main() {
	oldDSN := flag.String("old-dsn", "", "legacy database URL (restored Sep-27 backup)")
	dsn := flag.String("dsn", "", "current database URL")
	admin := flag.String("admin", "", "admin user id in the current database (import owner)")
	minioEndpoint := flag.String("minio-endpoint", "", "MinIO endpoint host:port")
	minioAccess := flag.String("minio-access", "", "MinIO access key")
	minioSecret := flag.String("minio-secret", "", "MinIO secret key")
	bucket := flag.String("bucket", "hsoj-files", "MinIO bucket")
	limit := flag.Int("limit", 0, "import at most N problems (0 = all)")
	dryRun := flag.Bool("dry-run", false, "convert and validate only; write nothing")
	flag.Parse()
	if *oldDSN == "" || *dsn == "" || *admin == "" {
		log.Fatal("-old-dsn, -dsn and -admin are required")
	}
	adminID := uuid.MustParse(*admin)
	ctx := context.Background()

	legacy, err := loadLegacyProblems(*oldDSN, *limit)
	if err != nil {
		log.Fatalf("load legacy problems: %v", err)
	}
	log.Printf("legacy problems loaded: %d", len(legacy))
	if err := verifyObjectsSample(*minioEndpoint, *minioAccess, *minioSecret, *bucket, legacy); err != nil {
		log.Fatalf("object verification failed: %v", err)
	}

	stateStore, err := store.Open(*dsn)
	if err != nil {
		log.Fatalf("open current database: %v", err)
	}
	defer stateStore.DB.Close()
	svc := problem.NewService(adminIdentity{id: adminID})
	if err := restoreExisting(ctx, stateStore, svc); err != nil {
		log.Fatalf("restore current state: %v", err)
	}

	imported, failed := 0, 0
	for i, lp := range legacy {
		input := problem.ProblemInput{
			Slug: lp.Slug, TypeCode: "traditional", TypeConfig: lp.TypeConfig,
			Visibility: problem.VisibilityPublic, Tags: lp.Tags,
			Languages: lp.Languages, TimeLimitMS: lp.TimeMS, MemoryLimitKB: lp.MemKB,
			Branches: lp.Branches, Reason: lp.Reason,
		}
		if lp.Difficulty > 0 {
			d := problem.Difficulty(lp.Difficulty)
			input.Difficulty = &d
		}
		detail, err := svc.CreateProblem(adminID, input)
		if err != nil {
			log.Printf("%s: create: %v", lp.Slug, err)
			failed++
			continue
		}
		if _, err := svc.PublishRevision(adminID, lp.Slug, detail.CurrentRevisionID, lp.Reason); err != nil {
			log.Printf("%s: publish revision: %v", lp.Slug, err)
			failed++
			continue
		}
		if _, err := svc.PublishTestdataDraft(adminID, lp.Slug, problem.DraftInput{
			TypeCode: "traditional", SubtaskMode: false, Groups: lp.Groups,
			Reason: "TopCoder import: converted to the group-scoring model",
		}); err != nil {
			log.Printf("%s: publish testdata: %v", lp.Slug, err)
			failed++
			continue
		}
		imported++
		if (i+1)%500 == 0 {
			log.Printf("progress: %d/%d", i+1, len(legacy))
		}
	}
	log.Printf("converted: %d, failed: %d", imported, failed)
	if failed > 0 {
		log.Fatal("refusing to persist: some problems failed to convert")
	}
	if *dryRun {
		log.Print("dry run: nothing written")
		return
	}

	if err := copyFileRows(stateStore.DB, *oldDSN, adminID, legacy); err != nil {
		log.Fatalf("copy file rows: %v", err)
	}
	if err := flushEntities(ctx, stateStore, svc); err != nil {
		log.Fatalf("flush entities: %v", err)
	}
	log.Print("import complete")
}

// restoreExisting loads the current database's problem entities so the
// import merges with (never replaces) what is already there.
func restoreExisting(ctx context.Context, stateStore *store.Store, svc *problem.Service) error {
	rows, err := stateStore.LoadEntities(ctx, "problem")
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := svc.RestoreEntity(row.Type, row.ID, row.Raw); err != nil {
			return fmt.Errorf("restore %s %s: %w", row.Type, row.ID, err)
		}
	}
	return svc.RestoreFinalize()
}

func flushEntities(ctx context.Context, stateStore *store.Store, svc *problem.Service) error {
	records := svc.TakeDirtyEntities()
	if len(records) == 0 {
		return nil
	}
	log.Printf("flushing %d entity rows", len(records))
	return stateStore.SaveEntities(ctx, "problem", records)
}

func loadLegacyProblems(dsn string, limit int) ([]legacyProblem, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	problems := map[string]*legacyProblem{}
	order := []string{}
	rows, err := db.Query(`SELECT data FROM state.entities
		WHERE service='problem' AND entity_type='problem' AND data->'problem'->>'slug' LIKE 'tc%'
		ORDER BY data->'problem'->>'slug'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		lp, err := convertProblem(raw)
		if err != nil {
			return nil, fmt.Errorf("convert %s: %w", lpSlug(raw), err)
		}
		problems[lp.Slug] = &lp
		order = append(order, lp.Slug)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Current published testdata per problem: the query orders by revisionNo
	// ascending, so the last row seen wins.
	slugByProblem := map[string]string{}
	testdata, err := db.Query(`SELECT data FROM state.entities
		WHERE service='problem' AND entity_type='testdata' ORDER BY (data->>'revisionNo')::int`)
	if err != nil {
		return nil, err
	}
	defer testdata.Close()
	for testdata.Next() {
		var raw json.RawMessage
		if err := testdata.Scan(&raw); err != nil {
			return nil, err
		}
		var doc struct {
			ProblemID string        `json:"problemId"`
			Groups    []legacyGroup `json:"groups"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, err
		}
		slug, ok := slugByProblem[doc.ProblemID]
		if !ok {
			if slug, ok = problemsByEntityID(db, doc.ProblemID); !ok {
				continue
			}
			slugByProblem[doc.ProblemID] = slug
		}
		lp, ok := problems[slug]
		if !ok || len(lp.Groups) > 0 {
			continue
		}
		groups, ids := convertGroups(doc.Groups)
		lp.Groups, lp.FileIDs = groups, append(lp.FileIDs, ids...)
	}
	if err := testdata.Err(); err != nil {
		return nil, err
	}
	out := make([]legacyProblem, 0, len(order))
	missing := 0
	for _, slug := range order {
		lp := problems[slug]
		if len(lp.Groups) == 0 {
			missing++
			continue
		}
		out = append(out, *lp)
	}
	if missing > 0 {
		log.Printf("skipped %d problems without published testdata", missing)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

var entityIDSlug = map[string]string{}

func problemsByEntityID(db *sql.DB, problemID string) (string, bool) {
	if slug, ok := entityIDSlug[problemID]; ok {
		return slug, true
	}
	var slug string
	if err := db.QueryRow(`SELECT data->'problem'->>'slug' FROM state.entities
		WHERE service='problem' AND entity_type='problem' AND entity_id=$1`, problemID).Scan(&slug); err != nil {
		return "", false
	}
	entityIDSlug[problemID] = slug
	return slug, true
}

func lpSlug(raw json.RawMessage) string {
	var doc struct {
		Problem struct {
			Slug string `json:"slug"`
		} `json:"problem"`
	}
	_ = json.Unmarshal(raw, &doc)
	return doc.Problem.Slug
}

func convertProblem(raw json.RawMessage) (legacyProblem, error) {
	var doc struct {
		Meta struct {
			TagNames   []string `json:"tagNames"`
			Difficulty int      `json:"difficulty"`
		} `json:"meta"`
		Problem struct {
			Slug              string                    `json:"slug"`
			Languages         []problem.ProblemLanguage `json:"languages"`
			CurrentRevisionID uuid.UUID                 `json:"currentRevisionId"`
		} `json:"problem"`
		Revisions []legacyRevision `json:"revisions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return legacyProblem{}, err
	}
	if doc.Problem.Slug == "" {
		return legacyProblem{}, fmt.Errorf("empty slug")
	}
	current := -1
	for i, rev := range doc.Revisions {
		if rev.ID == doc.Problem.CurrentRevisionID {
			current = i
		}
	}
	if current < 0 {
		for i := range doc.Revisions {
			if doc.Revisions[i].State == "active" {
				current = i
			}
		}
	}
	if current < 0 && len(doc.Revisions) > 0 {
		current = len(doc.Revisions) - 1
	}
	if current < 0 {
		return legacyProblem{}, fmt.Errorf("no revisions")
	}
	rev := doc.Revisions[current]
	if len(rev.Locales) == 0 {
		return legacyProblem{}, fmt.Errorf("no locales in current revision")
	}
	branches := make([]problem.LocalizedContent, 0, len(rev.Locales))
	for _, locale := range rev.Locales {
		name := locale.Locale
		if name == "" {
			name = "en-US"
		}
		content := locale.LocalizedContent
		content.Branch = name
		content.Language = name
		branches = append(branches, content)
	}
	lp := legacyProblem{
		Slug: doc.Problem.Slug, Reason: rev.Reason, Tags: doc.Meta.TagNames,
		Difficulty: doc.Meta.Difficulty, Languages: doc.Problem.Languages,
		TypeConfig: rev.TypeConfig, TimeMS: rev.TimeLimitMs, MemKB: rev.MemoryLimitKb,
		Branches: branches,
	}
	if lp.Reason == "" {
		lp.Reason = "TopCoder import"
	}
	// Wrap fragments referenced by the judge config ride along as file ids.
	wrap, _ := rev.TypeConfig["wrap"].(map[string]any)
	for _, side := range []string{"prepend", "append"} {
		if fragment, ok := wrap[side].(map[string]any); ok {
			if id, err := uuid.Parse(fmt.Sprint(fragment["fileId"])); err == nil {
				lp.FileIDs = append(lp.FileIDs, id)
			}
		}
	}
	return lp, nil
}

// legacyRevision keeps the statement payload raw so the legacy `locale` key
// can be lifted into the current Branch/Language fields.
type legacyRevision struct {
	ID            uuid.UUID      `json:"id"`
	State         string         `json:"state"`
	Reason        string         `json:"reason"`
	Locales       []legacyLocale `json:"locales"`
	TypeCode      string         `json:"typeCode"`
	TypeConfig    map[string]any `json:"typeConfig"`
	Visibility    string         `json:"visibility"`
	TimeLimitMs   int            `json:"timeLimitMs"`
	MemoryLimitKb int            `json:"memoryLimitKb"`
}

type legacyLocale struct {
	Locale string `json:"locale"`
	problem.LocalizedContent
}

func convertGroups(groups []legacyGroup) ([]problem.DraftGroup, []uuid.UUID) {
	out := make([]problem.DraftGroup, 0, len(groups))
	var ids []uuid.UUID
	for gi, group := range groups {
		draft := problem.DraftGroup{
			Name: group.Name, Ordinal: gi + 1,
			ScoringType: group.ScoringType, Score: 100,
		}
		if weight, ok := group.ScoreWeight.(float64); ok && weight > 0 {
			draft.Score = weight
		}
		for _, testCase := range group.Cases {
			cases := problem.DraftCase{Type: testCase.Type}
			cases.Input, _ = legacyAsset(testCase.Input)
			cases.ExpectedOutput, _ = legacyAsset(testCase.ExpectedOutput)
			if cases.Input.FileID != uuid.Nil {
				ids = append(ids, cases.Input.FileID)
			}
			if cases.ExpectedOutput.FileID != uuid.Nil {
				ids = append(ids, cases.ExpectedOutput.FileID)
			}
			draft.Cases = append(draft.Cases, cases)
		}
		out = append(out, draft)
	}
	return out, ids
}

func legacyAsset(raw json.RawMessage) (problem.Asset, error) {
	if len(raw) == 0 {
		return problem.Asset{}, nil
	}
	var asset struct {
		FileID uuid.UUID `json:"fileId"`
		Text   string    `json:"text"`
	}
	err := json.Unmarshal(raw, &asset)
	return problem.Asset{FileID: asset.FileID, Text: asset.Text}, err
}

func copyFileRows(current *sql.DB, oldDSN string, adminID uuid.UUID, legacy []legacyProblem) error {
	idset := map[uuid.UUID]struct{}{}
	for _, lp := range legacy {
		for _, id := range lp.FileIDs {
			idset[id] = struct{}{}
		}
	}
	ids := make([]string, 0, len(idset))
	for id := range idset {
		ids = append(ids, id.String())
	}
	log.Printf("referenced file rows: %d", len(ids))
	old, err := sql.Open("pgx", oldDSN)
	if err != nil {
		return err
	}
	defer old.Close()
	const chunk = 500
	copied := 0
	for start := 0; start < len(ids); start += chunk {
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		rows, err := old.Query(`SELECT id, category, problem_slug, path, object_key, content_type,
			size_bytes, checksum_sha256, created_at, updated_at, deleted_at
			FROM storage.files WHERE id = ANY($1::uuid[])`, pqArray(ids[start:end]))
		if err != nil {
			return err
		}
		tx, err := current.Begin()
		if err != nil {
			rows.Close()
			return err
		}
		stmt, err := tx.Prepare(`INSERT INTO storage.files
			(id, category, owner_id, problem_slug, path, object_key, content_type,
			 size_bytes, checksum_sha256, created_by, created_at, updated_at, deleted_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT (id) DO NOTHING`)
		if err != nil {
			rows.Close()
			tx.Rollback()
			return err
		}
		for rows.Next() {
			var id, category, problemSlug, path, objectKey, contentType string
			var size int64
			var checksum sql.NullString
			var createdAt, updatedAt time.Time
			var deletedAt sql.NullTime
			if err := rows.Scan(&id, &category, &problemSlug, &path, &objectKey, &contentType,
				&size, &checksum, &createdAt, &updatedAt, &deletedAt); err != nil {
				rows.Close()
				tx.Rollback()
				return err
			}
			// owner/created_by are remapped to the importing admin so the
			// auth.users foreign keys hold in the current database.
			if _, err := stmt.Exec(id, category, adminID, problemSlug, path, objectKey, contentType,
				size, checksum, adminID, createdAt, updatedAt, deletedAt); err != nil {
				rows.Close()
				tx.Rollback()
				return err
			}
			copied++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	log.Printf("file rows copied: %d", copied)
	return nil
}

// pqArray builds a Postgres array literal (uuid[]); uuids are hex+dashes,
// so bare elements need no quoting.
func pqArray(ids []string) string {
	return "{" + strings.Join(ids, ",") + "}"
}

func verifyObjectsSample(endpoint, access, secret, bucket string, legacy []legacyProblem) error {
	if endpoint == "" {
		log.Print("object verification skipped (no -minio-endpoint)")
		return nil
	}
	client, err := minio.New(endpoint, &minio.Options{
		Creds: credentials.NewStaticV4(access, secret, ""), Secure: false,
	})
	if err != nil {
		return err
	}
	ids := []uuid.UUID{}
	for _, lp := range legacy {
		ids = append(ids, lp.FileIDs...)
	}
	rand.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	if len(ids) > 400 {
		ids = ids[:400]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	missing := 0
	for _, id := range ids {
		// The legacy bank stored objects under registry/; the current
		// convention is testdata/.  Either prefix backing the id is fine.
		_, testdataErr := client.StatObject(ctx, bucket, "testdata/"+id.String(), minio.StatObjectOptions{})
		_, registryErr := client.StatObject(ctx, bucket, "registry/"+id.String(), minio.StatObjectOptions{})
		if testdataErr != nil && registryErr != nil {
			missing++
			if missing <= 5 {
				log.Printf("missing object for file %s (neither prefix)", id)
			}
		}
	}
	if missing > len(ids)/10 {
		return fmt.Errorf("%d/%d sampled file ids have no object — bucket content does not back the import", missing, len(ids))
	}
	log.Printf("object sample verified: %d missing out of %d", missing, len(ids))
	return nil
}

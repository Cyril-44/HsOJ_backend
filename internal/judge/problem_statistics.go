package judge

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

type ProblemStatisticsSummary struct {
	SubmissionCount  int     `json:"submissionCount"`
	AcceptedCount    int     `json:"acceptedCount"`
	AcceptanceRate   float64 `json:"acceptanceRate"`
	AttemptedUsers   int     `json:"attemptedUsers"`
	SolvedUsers      int     `json:"solvedUsers"`
	UserSolveRate    float64 `json:"userSolveRate"`
	AverageScore     float64 `json:"averageScore"`
	MedianScore      float64 `json:"medianScore"`
	MaxPossibleScore float64 `json:"maxPossibleScore"`
}

type ProblemScoreBucket struct {
	Key             string  `json:"key"`
	Label           string  `json:"label"`
	MinPercent      float64 `json:"minPercent"`
	MaxPercent      float64 `json:"maxPercent"`
	SubmissionCount int     `json:"submissionCount"`
	UserBestCount   int     `json:"userBestCount"`
}

type ProblemExactScore struct {
	Score           float64 `json:"score"`
	SubmissionCount int     `json:"submissionCount"`
	UserBestCount   int     `json:"userBestCount"`
}

type ProblemVerdictStat struct {
	VerdictCode string `json:"verdictCode"`
	Count       int    `json:"count"`
}

type ProblemLanguageStat struct {
	Language        string  `json:"language"`
	SubmissionCount int     `json:"submissionCount"`
	AcceptedCount   int     `json:"acceptedCount"`
	AverageScore    float64 `json:"averageScore"`
}

type NumericMetricSummary struct {
	Count   int     `json:"count"`
	Min     float64 `json:"min"`
	Median  float64 `json:"median"`
	P90     float64 `json:"p90"`
	Max     float64 `json:"max"`
	Average float64 `json:"average"`
}

type ProblemStatistics struct {
	ProblemID       uuid.UUID                `json:"problemId"`
	ProblemSlug     string                   `json:"problemSlug"`
	GeneratedAt     time.Time                `json:"generatedAt"`
	Summary         ProblemStatisticsSummary `json:"summary"`
	ScoreBuckets    []ProblemScoreBucket     `json:"scoreBuckets"`
	ExactScores     []ProblemExactScore      `json:"exactScores"`
	Verdicts        []ProblemVerdictStat     `json:"verdicts"`
	Languages       []ProblemLanguageStat    `json:"languages"`
	AcceptedRuntime NumericMetricSummary     `json:"acceptedRuntime"`
	AcceptedMemory  NumericMetricSummary     `json:"acceptedMemory"`
}

type statSubmissionRow struct {
	UserID       uuid.UUID
	Language     string
	VerdictCode  string
	Score        float64
	HasMaxScore  bool
	MaxScore     float64
	TotalTimeMS  float64
	PeakMemoryKB float64
}

func roundStatFloat(v float64) float64 {
	return math.Round(v*100) / 100
}

func defaultProblemBuckets() []ProblemScoreBucket {
	buckets := make([]ProblemScoreBucket, 0, 12)
	buckets = append(buckets, ProblemScoreBucket{
		Key: "0", Label: "0%", MinPercent: 0, MaxPercent: 0,
	})
	for i := 0; i < 10; i++ {
		low := i * 10
		if i == 0 {
			buckets = append(buckets, ProblemScoreBucket{
				Key: "1-9", Label: "1-9%", MinPercent: 1, MaxPercent: 9,
			})
			continue
		}
		high := low + 9
		key := fmt.Sprintf("%d-%d", low, high)
		buckets = append(buckets, ProblemScoreBucket{
			Key: key, Label: key + "%", MinPercent: float64(low), MaxPercent: float64(high),
		})
	}
	buckets = append(buckets, ProblemScoreBucket{
		Key: "100", Label: "100%", MinPercent: 100, MaxPercent: 100,
	})
	return buckets
}

func problemBucketIndex(pct float64) int {
	if pct <= 1e-9 {
		return 0
	}
	if pct >= 100-1e-9 {
		return 11
	}
	idx := int(math.Floor(pct)) / 10
	if idx < 0 {
		idx = 0
	}
	if idx > 9 {
		idx = 9
	}
	return idx + 1
}

func submissionPercent(score float64, hasMax bool, maxScore float64, verdict string) float64 {
	if hasMax && maxScore > 0 {
		pct := score / maxScore * 100
		if pct < 0 {
			return 0
		}
		if pct > 100 {
			return 100
		}
		return pct
	}
	if verdict == "accepted" {
		return 100
	}
	if score > 0 {
		if score > 100 {
			return 100
		}
		return score
	}
	return 0
}

func summarizeNumericMetric(values []float64) NumericMetricSummary {
	n := len(values)
	if n == 0 {
		return NumericMetricSummary{}
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	sum := 0.0
	for _, v := range sorted {
		sum += v
	}
	median := sorted[n/2]
	if n%2 == 0 {
		median = (sorted[n/2-1] + sorted[n/2]) / 2
	}
	p90Idx := int(math.Ceil(0.9*float64(n))) - 1
	if p90Idx < 0 {
		p90Idx = 0
	}
	if p90Idx >= n {
		p90Idx = n - 1
	}
	return NumericMetricSummary{
		Count:   n,
		Min:     roundStatFloat(sorted[0]),
		Median:  roundStatFloat(median),
		P90:     roundStatFloat(sorted[p90Idx]),
		Max:     roundStatFloat(sorted[n-1]),
		Average: roundStatFloat(sum / float64(n)),
	}
}

func buildProblemStatistics(problemID uuid.UUID, slug string, rows []statSubmissionRow) ProblemStatistics {
	buckets := defaultProblemBuckets()
	verdictCounts := map[string]int{}
	type langAccum struct {
		count    int
		accepted int
		scoreSum float64
	}
	langMap := map[string]*langAccum{}
	type exactAccum struct {
		subCount  int
		userCount int
	}
	exactMap := map[float64]*exactAccum{}
	type userBest struct {
		solved bool
		score  float64
		pct    float64
	}
	users := map[uuid.UUID]*userBest{}

	scores := make([]float64, 0, len(rows))
	acRuntimes := make([]float64, 0, len(rows))
	acMemories := make([]float64, 0, len(rows))
	scoreSum := 0.0
	maxPossible := 0.0
	acceptedCount := 0

	for _, row := range rows {
		verdict := strings.TrimSpace(row.VerdictCode)
		if verdict == "" {
			verdict = "unknown"
		}
		lang := strings.TrimSpace(row.Language)
		if lang == "" {
			lang = "output_only"
		}

		scores = append(scores, row.Score)
		scoreSum += row.Score
		if row.HasMaxScore && row.MaxScore > maxPossible {
			maxPossible = row.MaxScore
		}

		pct := submissionPercent(row.Score, row.HasMaxScore, row.MaxScore, verdict)
		buckets[problemBucketIndex(pct)].SubmissionCount++

		roundedScore := roundStatFloat(row.Score)
		exact := exactMap[roundedScore]
		if exact == nil {
			exact = &exactAccum{}
			exactMap[roundedScore] = exact
		}
		exact.subCount++

		verdictCounts[verdict]++

		la := langMap[lang]
		if la == nil {
			la = &langAccum{}
			langMap[lang] = la
		}
		la.count++
		la.scoreSum += row.Score

		if verdict == "accepted" {
			acceptedCount++
			la.accepted++
			acRuntimes = append(acRuntimes, row.TotalTimeMS)
			acMemories = append(acMemories, row.PeakMemoryKB)
		}

		if row.UserID != uuid.Nil {
			ub := users[row.UserID]
			if ub == nil {
				ub = &userBest{score: -1, pct: -1}
				users[row.UserID] = ub
			}
			if verdict == "accepted" {
				ub.solved = true
			}
			if row.Score > ub.score {
				ub.score = row.Score
			}
			if pct > ub.pct {
				ub.pct = pct
			}
		}
	}

	if maxPossible == 0 && len(rows) > 0 {
		maxPossible = 100
	}

	solvedUsers := 0
	for _, ub := range users {
		if ub.solved {
			solvedUsers++
		}
		buckets[problemBucketIndex(ub.pct)].UserBestCount++
		roundedBest := roundStatFloat(ub.score)
		exact := exactMap[roundedBest]
		if exact == nil {
			exact = &exactAccum{}
			exactMap[roundedBest] = exact
		}
		exact.userCount++
	}

	medianScore := 0.0
	avgScore := 0.0
	acceptanceRate := 0.0
	if len(scores) > 0 {
		sort.Float64s(scores)
		medianScore = scores[len(scores)/2]
		if len(scores)%2 == 0 {
			medianScore = (scores[len(scores)/2-1] + scores[len(scores)/2]) / 2
		}
		avgScore = scoreSum / float64(len(scores))
		acceptanceRate = float64(acceptedCount) / float64(len(scores)) * 100
	}
	userSolveRate := 0.0
	if len(users) > 0 {
		userSolveRate = float64(solvedUsers) / float64(len(users)) * 100
	}

	exactScores := make([]ProblemExactScore, 0, len(exactMap))
	for sc, item := range exactMap {
		exactScores = append(exactScores, ProblemExactScore{
			Score:           sc,
			SubmissionCount: item.subCount,
			UserBestCount:   item.userCount,
		})
	}
	sort.Slice(exactScores, func(i, j int) bool { return exactScores[i].Score < exactScores[j].Score })

	verdicts := make([]ProblemVerdictStat, 0, len(verdictCounts))
	for code, count := range verdictCounts {
		verdicts = append(verdicts, ProblemVerdictStat{VerdictCode: code, Count: count})
	}
	sort.Slice(verdicts, func(i, j int) bool {
		if verdicts[i].Count != verdicts[j].Count {
			return verdicts[i].Count > verdicts[j].Count
		}
		return verdicts[i].VerdictCode < verdicts[j].VerdictCode
	})

	languages := make([]ProblemLanguageStat, 0, len(langMap))
	for lang, item := range langMap {
		languages = append(languages, ProblemLanguageStat{
			Language:        lang,
			SubmissionCount: item.count,
			AcceptedCount:   item.accepted,
			AverageScore:    roundStatFloat(item.scoreSum / float64(item.count)),
		})
	}
	sort.Slice(languages, func(i, j int) bool {
		if languages[i].SubmissionCount != languages[j].SubmissionCount {
			return languages[i].SubmissionCount > languages[j].SubmissionCount
		}
		return languages[i].Language < languages[j].Language
	})

	return ProblemStatistics{
		ProblemID:   problemID,
		ProblemSlug: slug,
		GeneratedAt: time.Now().UTC(),
		Summary: ProblemStatisticsSummary{
			SubmissionCount:  len(rows),
			AcceptedCount:    acceptedCount,
			AcceptanceRate:   roundStatFloat(acceptanceRate),
			AttemptedUsers:   len(users),
			SolvedUsers:      solvedUsers,
			UserSolveRate:    roundStatFloat(userSolveRate),
			AverageScore:     roundStatFloat(avgScore),
			MedianScore:      roundStatFloat(medianScore),
			MaxPossibleScore: roundStatFloat(maxPossible),
		},
		ScoreBuckets:    buckets,
		ExactScores:     exactScores,
		Verdicts:        verdicts,
		Languages:       languages,
		AcceptedRuntime: summarizeNumericMetric(acRuntimes),
		AcceptedMemory:  summarizeNumericMetric(acMemories),
	}
}

type sqlStatsQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func (s *Service) sqlStatsConn() sqlStatsQueryer {
	if s.tx != nil {
		return s.tx
	}
	if s.db != nil {
		return s.db
	}
	return nil
}

// ProblemStatistics aggregates finished non-contest, non-temporary submissions
// for a single problem without reading source code or per-case test details.
func (s *Service) ProblemStatistics(problemID uuid.UUID, slug string) (ProblemStatistics, error) {
	if problemID == uuid.Nil {
		return ProblemStatistics{}, ErrInvalidSubmission
	}
	if q := s.sqlStatsConn(); q != nil {
		sqlRows, err := q.Query(
			`SELECT COALESCE(s.data->'submission'->>'userId','00000000-0000-0000-0000-000000000000'),
 COALESCE(s.data->'submission'->>'language',''),
 COALESCE(NULLIF(r.data->'revision'->>'verdictCode',''), COALESCE(r.data->'revision'->>'verdict','')),
 COALESCE((r.data->'revision'->>'score')::double precision, 0),
 (r.data->'revision'->>'maxScore')::double precision,
 COALESCE((r.data->'revision'->>'totalTimeMs')::double precision, 0),
 COALESCE((r.data->'revision'->>'peakMemoryKb')::double precision, 0)
 FROM judge.submissions s
 JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL
 WHERE s.deleted_at IS NULL
   AND NOT COALESCE((s.data->'submission'->>'temporary')::boolean,false)
   AND s.data->'submission'->>'batchId' IS NULL
   AND COALESCE(s.data->'submission'->>'contestId','00000000-0000-0000-0000-000000000000')='00000000-0000-0000-0000-000000000000'
   AND s.data->'submission'->>'problemId'=$1
   AND r.data->'revision'->>'status' IN ('done','failed')`,
			problemID.String(),
		)
		if err != nil {
			return ProblemStatistics{}, err
		}
		defer sqlRows.Close()
		var collected []statSubmissionRow
		for sqlRows.Next() {
			var userRaw string
			var row statSubmissionRow
			var maxScore sql.NullFloat64
			if err := sqlRows.Scan(&userRaw, &row.Language, &row.VerdictCode, &row.Score, &maxScore, &row.TotalTimeMS, &row.PeakMemoryKB); err != nil {
				return ProblemStatistics{}, err
			}
			row.UserID, _ = uuid.Parse(userRaw)
			if maxScore.Valid {
				row.HasMaxScore = true
				row.MaxScore = maxScore.Float64
			}
			collected = append(collected, row)
		}
		if err := sqlRows.Err(); err != nil {
			return ProblemStatistics{}, err
		}
		return buildProblemStatistics(problemID, slug, collected), nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var collected []statSubmissionRow
	for _, stored := range s.items {
		if stored.Temporary || stored.ContestID != uuid.Nil || stored.ProblemID != problemID {
			continue
		}
		rev := stored.currentRevision()
		if rev.Status != SubmissionStatusDone && rev.Status != SubmissionStatusFailed {
			continue
		}
		verdict := rev.VerdictCode
		if verdict == "" {
			verdict = rev.Verdict
		}
		row := statSubmissionRow{
			UserID:       stored.UserID,
			Language:     stored.Language,
			VerdictCode:  verdict,
			Score:        rev.Score,
			TotalTimeMS:  float64(rev.TotalTimeMS),
			PeakMemoryKB: float64(rev.PeakMemoryKB),
		}
		if rev.MaxScore != nil {
			row.HasMaxScore = true
			row.MaxScore = *rev.MaxScore
		}
		collected = append(collected, row)
	}
	return buildProblemStatistics(problemID, slug, collected), nil
}

// ContestLanguageStats returns aggregate language usage and accuracy across
// finished submissions within one contest.
func (s *Service) ContestLanguageStats(contestID uuid.UUID) ([]ProblemLanguageStat, error) {
	if contestID == uuid.Nil {
		return []ProblemLanguageStat{}, nil
	}
	if q := s.sqlStatsConn(); q != nil {
		sqlRows, err := q.Query(
			`SELECT COALESCE(NULLIF(s.data->'submission'->>'language',''),'output_only'),
 count(*),
 count(*) FILTER (WHERE COALESCE(NULLIF(r.data->'revision'->>'verdictCode',''), COALESCE(r.data->'revision'->>'verdict',''))='accepted'),
 AVG(COALESCE((r.data->'revision'->>'score')::double precision, 0))
 FROM judge.submissions s
 JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL
 WHERE s.deleted_at IS NULL
   AND COALESCE(s.data->'submission'->>'contestId','')=$1
   AND s.data->'submission'->>'batchId' IS NULL
   AND s.data->'submission'->>'virtualParticipationId'=$2
   AND r.data->'revision'->>'status' IN ('done','failed')
 GROUP BY 1`,
			contestID.String(), uuid.Nil.String(),
		)
		if err != nil {
			return nil, err
		}
		defer sqlRows.Close()
		out := []ProblemLanguageStat{}
		for sqlRows.Next() {
			var item ProblemLanguageStat
			if err := sqlRows.Scan(&item.Language, &item.SubmissionCount, &item.AcceptedCount, &item.AverageScore); err != nil {
				return nil, err
			}
			item.AverageScore = roundStatFloat(item.AverageScore)
			out = append(out, item)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].SubmissionCount != out[j].SubmissionCount {
				return out[i].SubmissionCount > out[j].SubmissionCount
			}
			return out[i].Language < out[j].Language
		})
		return out, sqlRows.Err()
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	type langAccum struct {
		count    int
		accepted int
		scoreSum float64
	}
	langMap := map[string]*langAccum{}
	for _, stored := range s.items {
		if stored.Temporary || stored.ContestID != contestID || stored.VirtualParticipationID != uuid.Nil {
			continue
		}
		rev := stored.currentRevision()
		if rev.Status != SubmissionStatusDone && rev.Status != SubmissionStatusFailed {
			continue
		}
		lang := strings.TrimSpace(stored.Language)
		if lang == "" {
			lang = "output_only"
		}
		item := langMap[lang]
		if item == nil {
			item = &langAccum{}
			langMap[lang] = item
		}
		item.count++
		item.scoreSum += rev.Score
		verdict := rev.VerdictCode
		if verdict == "" {
			verdict = rev.Verdict
		}
		if verdict == "accepted" {
			item.accepted++
		}
	}
	out := make([]ProblemLanguageStat, 0, len(langMap))
	for lang, item := range langMap {
		out = append(out, ProblemLanguageStat{
			Language:        lang,
			SubmissionCount: item.count,
			AcceptedCount:   item.accepted,
			AverageScore:    roundStatFloat(item.scoreSum / float64(item.count)),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SubmissionCount != out[j].SubmissionCount {
			return out[i].SubmissionCount > out[j].SubmissionCount
		}
		return out[i].Language < out[j].Language
	})
	return out, nil
}

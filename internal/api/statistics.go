package api

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	teamModel "hsoj/internal/team"
)

type ContestSummaryStatistics struct {
	ContestantCount int     `json:"contestantCount"`
	ProblemCount    int     `json:"problemCount"`
	MaxTotalScore   float64 `json:"maxTotalScore"`
	AverageScore    float64 `json:"averageScore"`
	MedianScore     float64 `json:"medianScore"`
	HighestScore    float64 `json:"highestScore"`
	LowestScore     float64 `json:"lowestScore"`
	StdDev          float64 `json:"stdDev"`
	FullScoreCount  int     `json:"fullScoreCount"`
	NonZeroCount    int     `json:"nonZeroCount"`
	P25             float64 `json:"p25"`
	P50             float64 `json:"p50"`
	P75             float64 `json:"p75"`
	P90             float64 `json:"p90"`
}

type ScorePrefixSuffixPoint struct {
	Score         float64 `json:"score"`
	Count         int     `json:"count"`
	Percent       float64 `json:"percent"`
	PrefixCount   int     `json:"prefixCount"`
	PrefixPercent float64 `json:"prefixPercent"`
	SuffixCount   int     `json:"suffixCount"`
	SuffixPercent float64 `json:"suffixPercent"`
}

type ContestScoreBucket struct {
	Key           string  `json:"key"`
	Label         string  `json:"label"`
	MinScore      float64 `json:"minScore"`
	MaxScore      float64 `json:"maxScore"`
	Count         int     `json:"count"`
	Percent       float64 `json:"percent"`
	PrefixCount   int     `json:"prefixCount"`
	PrefixPercent float64 `json:"prefixPercent"`
	SuffixCount   int     `json:"suffixCount"`
	SuffixPercent float64 `json:"suffixPercent"`
}

type ContestProblemStatistics struct {
	Label          string                   `json:"label"`
	ProblemSlug    string                   `json:"problemSlug,omitempty"`
	MaxScore       float64                  `json:"maxScore"`
	SubmittedCount int                      `json:"submittedCount"`
	SolvedCount    int                      `json:"solvedCount"`
	FullScoreCount int                      `json:"fullScoreCount"`
	NonZeroCount   int                      `json:"nonZeroCount"`
	AverageScore   float64                  `json:"averageScore"`
	MedianScore    float64                  `json:"medianScore"`
	HighestScore   float64                  `json:"highestScore"`
	LowestScore    float64                  `json:"lowestScore"`
	SolveRate      float64                  `json:"solveRate"`
	NonZeroRate    float64                  `json:"nonZeroRate"`
	PrefixSuffix   []ScorePrefixSuffixPoint `json:"prefixSuffix"`
	Buckets        []ContestScoreBucket     `json:"buckets"`
}

type ContestStatisticsCell struct {
	Label          string     `json:"label"`
	Score          float64    `json:"score"`
	MaxScore       float64    `json:"maxScore"`
	Status         string     `json:"status,omitempty"`
	Verdict        string     `json:"verdict,omitempty"`
	IsSolved       bool       `json:"isSolved"`
	Attempts       int        `json:"attempts,omitempty"`
	RuntimeMS      int64      `json:"runtimeMs,omitempty"`
	PenaltyMinutes int        `json:"penaltyMinutes,omitempty"`
	SubmissionID   *uuid.UUID `json:"submissionId,omitempty"`
	Frozen         bool       `json:"frozen,omitempty"`
}

type ContestStatisticsRow struct {
	Rank           int                     `json:"rank"`
	ContestantKey  string                  `json:"contestantKey"`
	UserID         *uuid.UUID              `json:"userId,omitempty"`
	DisplayName    string                  `json:"displayName"`
	TotalScore     float64                 `json:"totalScore"`
	SolvedCount    int                     `json:"solvedCount"`
	PenaltyMinutes int                     `json:"penaltyMinutes"`
	RuntimeMS      int64                   `json:"runtimeMs"`
	Problems       []ContestStatisticsCell `json:"problems"`
}

type ContestStatistics struct {
	ContestID         uuid.UUID                   `json:"contestId"`
	ContestName       string                      `json:"contestName"`
	Format            teamModel.ContestFormat     `json:"format"`
	Source            string                      `json:"source"`
	BatchID           *uuid.UUID                  `json:"batchId,omitempty"`
	BatchStatus       string                      `json:"batchStatus,omitempty"`
	GeneratedAt       time.Time                   `json:"generatedAt"`
	Freeze            *teamModel.FreezeInfo       `json:"freeze,omitempty"`
	Summary           ContestSummaryStatistics    `json:"summary"`
	Problems          []ContestProblemStatistics  `json:"problems"`
	Contestants       []ContestStatisticsRow      `json:"contestants"`
	TotalPrefixSuffix []ScorePrefixSuffixPoint    `json:"totalPrefixSuffix"`
	TotalBuckets      []ContestScoreBucket        `json:"totalBuckets"`
	Languages         []judge.ProblemLanguageStat `json:"languages"`
}

type contestStatProblemMeta struct {
	Label       string
	ProblemSlug string
	MaxScore    float64
}

func roundStat2(v float64) float64 {
	return math.Round(v*100) / 100
}

func statPercent(part, total int) float64 {
	if total <= 0 {
		return 0
	}
	return roundStat2(float64(part) / float64(total) * 100)
}

func statMedian(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return roundStat2(sorted[n/2])
	}
	return roundStat2((sorted[n/2-1] + sorted[n/2]) / 2)
}

func statQuantile(sorted []float64, q float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(q*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return roundStat2(sorted[idx])
}

func computeScorePrefixSuffix(scores []float64) []ScorePrefixSuffixPoint {
	total := len(scores)
	if total == 0 {
		return []ScorePrefixSuffixPoint{}
	}
	counts := map[float64]int{}
	for _, sc := range scores {
		counts[roundStat2(sc)]++
	}
	keys := make([]float64, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Float64s(keys)

	out := make([]ScorePrefixSuffixPoint, 0, len(keys))
	running := 0
	for _, score := range keys {
		c := counts[score]
		prefix := running + c
		suffix := total - running
		out = append(out, ScorePrefixSuffixPoint{
			Score:         score,
			Count:         c,
			Percent:       statPercent(c, total),
			PrefixCount:   prefix,
			PrefixPercent: statPercent(prefix, total),
			SuffixCount:   suffix,
			SuffixPercent: statPercent(suffix, total),
		})
		running += c
	}
	return out
}

func computeContestBuckets(scores []float64, maxScore float64) []ContestScoreBucket {
	type bucketDef struct {
		key      string
		label    string
		minRatio float64
		maxRatio float64
	}
	defs := make([]bucketDef, 0, 12)
	defs = append(defs, bucketDef{key: "0", label: "0%", minRatio: 0, maxRatio: 0})
	defs = append(defs, bucketDef{key: "1-9", label: "1-9%", minRatio: 0.01, maxRatio: 0.09})
	for i := 1; i < 10; i++ {
		low, high := i*10, i*10+9
		key := fmt.Sprintf("%d-%d", low, high)
		defs = append(defs, bucketDef{
			key:      key,
			label:    key + "%",
			minRatio: float64(low) / 100,
			maxRatio: float64(high) / 100,
		})
	}
	defs = append(defs, bucketDef{key: "100", label: "100%", minRatio: 1, maxRatio: 1})

	counts := make([]int, len(defs))
	denom := maxScore
	if denom <= 0 {
		denom = 100
	}
	for _, sc := range scores {
		pct := sc / denom * 100
		if pct < 0 {
			pct = 0
		} else if pct > 100 {
			pct = 100
		}
		var idx int
		if pct <= 1e-9 {
			idx = 0
		} else if pct >= 100-1e-9 {
			idx = len(defs) - 1
		} else {
			band := int(math.Floor(pct)) / 10
			if band < 0 {
				band = 0
			} else if band > 9 {
				band = 9
			}
			idx = band + 1
		}
		counts[idx]++
	}

	total := len(scores)
	out := make([]ContestScoreBucket, 0, len(defs))
	running := 0
	for i, def := range defs {
		c := counts[i]
		prefix := running + c
		suffix := total - running
		out = append(out, ContestScoreBucket{
			Key:           def.key,
			Label:         def.label,
			MinScore:      roundStat2(denom * def.minRatio),
			MaxScore:      roundStat2(denom * def.maxRatio),
			Count:         c,
			Percent:       statPercent(c, total),
			PrefixCount:   prefix,
			PrefixPercent: statPercent(prefix, total),
			SuffixCount:   suffix,
			SuffixPercent: statPercent(suffix, total),
		})
		running += c
	}
	return out
}

func summarizeScoreCohort(scores []float64, maxScore float64) (avg, median, highest, lowest, stdDev float64, fullCount, nonZeroCount int, p25, p50, p75, p90 float64) {
	n := len(scores)
	if n == 0 {
		return
	}
	sorted := make([]float64, n)
	sum := 0.0
	for i, sc := range scores {
		sorted[i] = roundStat2(sc)
		sum += sc
		if sc > 1e-9 {
			nonZeroCount++
		}
		if maxScore > 0 && sc >= maxScore-1e-9 {
			fullCount++
		}
	}
	sort.Float64s(sorted)
	mean := sum / float64(n)
	varSq := 0.0
	for _, sc := range scores {
		diff := sc - mean
		varSq += diff * diff
	}
	avg = roundStat2(mean)
	median = statMedian(sorted)
	highest = sorted[n-1]
	lowest = sorted[0]
	stdDev = roundStat2(math.Sqrt(varSq / float64(n)))
	p25 = statQuantile(sorted, 0.25)
	p50 = median
	p75 = statQuantile(sorted, 0.75)
	p90 = statQuantile(sorted, 0.90)
	return
}

func buildContestStatistics(
	contest teamModel.Contest,
	source string,
	batch *judge.ContestBatchView,
	freeze *teamModel.FreezeInfo,
	problemsMeta []contestStatProblemMeta,
	rows []ContestStatisticsRow,
	languages []judge.ProblemLanguageStat,
) ContestStatistics {
	if rows == nil {
		rows = []ContestStatisticsRow{}
	}
	if languages == nil {
		languages = []judge.ProblemLanguageStat{}
	}

	maxTotalScore := 0.0
	for _, meta := range problemsMeta {
		maxTotalScore += meta.MaxScore
	}

	totalScores := make([]float64, len(rows))
	for i, row := range rows {
		totalScores[i] = row.TotalScore
	}
	avg, median, highest, lowest, stdDev, fullCount, nonZeroCount, p25, p50, p75, p90 := summarizeScoreCohort(totalScores, maxTotalScore)

	problemStats := make([]ContestProblemStatistics, 0, len(problemsMeta))
	for pIdx, meta := range problemsMeta {
		pScores := make([]float64, len(rows))
		submitted := 0
		solved := 0
		for rIdx, row := range rows {
			if pIdx < len(row.Problems) {
				cell := row.Problems[pIdx]
				pScores[rIdx] = cell.Score
				if cell.Attempts > 0 || cell.SubmissionID != nil || cell.Status != "" {
					submitted++
				}
				if cell.IsSolved {
					solved++
				}
			}
		}
		pAvg, pMed, pHigh, pLow, _, pFull, pNonZero, _, _, _, _ := summarizeScoreCohort(pScores, meta.MaxScore)
		problemStats = append(problemStats, ContestProblemStatistics{
			Label:          meta.Label,
			ProblemSlug:    meta.ProblemSlug,
			MaxScore:       roundStat2(meta.MaxScore),
			SubmittedCount: submitted,
			SolvedCount:    solved,
			FullScoreCount: pFull,
			NonZeroCount:   pNonZero,
			AverageScore:   pAvg,
			MedianScore:    pMed,
			HighestScore:   pHigh,
			LowestScore:    pLow,
			SolveRate:      statPercent(solved, len(rows)),
			NonZeroRate:    statPercent(pNonZero, len(rows)),
			PrefixSuffix:   computeScorePrefixSuffix(pScores),
			Buckets:        computeContestBuckets(pScores, meta.MaxScore),
		})
	}

	out := ContestStatistics{
		ContestID:   contest.ID,
		ContestName: contest.Name,
		Format:      contest.Format,
		Source:      source,
		GeneratedAt: time.Now().UTC(),
		Freeze:      freeze,
		Summary: ContestSummaryStatistics{
			ContestantCount: len(rows),
			ProblemCount:    len(problemsMeta),
			MaxTotalScore:   roundStat2(maxTotalScore),
			AverageScore:    avg,
			MedianScore:     median,
			HighestScore:    highest,
			LowestScore:     lowest,
			StdDev:          stdDev,
			FullScoreCount:  fullCount,
			NonZeroCount:    nonZeroCount,
			P25:             p25,
			P50:             p50,
			P75:             p75,
			P90:             p90,
		},
		Problems:          problemStats,
		Contestants:       rows,
		TotalPrefixSuffix: computeScorePrefixSuffix(totalScores),
		TotalBuckets:      computeContestBuckets(totalScores, maxTotalScore),
		Languages:         languages,
	}
	if batch != nil {
		id := batch.ID
		out.BatchID = &id
		out.BatchStatus = batch.Status
	}
	return out
}

func buildBatchStatisticsInputs(
	contest teamModel.Contest,
	entries []judge.ContestBatchEntryResult,
) ([]contestStatProblemMeta, []ContestStatisticsRow) {
	byFold := make(map[string]contestStatProblemMeta, len(contest.Problems))
	orderedLabels := make([]string, 0, len(contest.Problems))
	maxObservedByFold := map[string]float64{}
	rawLabelByFold := map[string]string{}
	for _, entry := range entries {
		fold := strings.ToLower(entry.Label)
		if _, exists := rawLabelByFold[fold]; !exists {
			rawLabelByFold[fold] = entry.Label
		}
		if entry.MaxScore > maxObservedByFold[fold] {
			maxObservedByFold[fold] = entry.MaxScore
		}
	}

	for _, item := range contest.Problems {
		fold := strings.ToLower(item.Label)
		maxScore := item.Points
		if maxScore <= 0 {
			maxScore = maxObservedByFold[fold]
		}
		if maxScore <= 0 {
			maxScore = 100
		}
		byFold[fold] = contestStatProblemMeta{
			Label:       item.Label,
			ProblemSlug: item.ProblemSlug,
			MaxScore:    maxScore,
		}
		orderedLabels = append(orderedLabels, item.Label)
	}

	var extraLabels []string
	for fold, maxObs := range maxObservedByFold {
		if _, exists := byFold[fold]; exists {
			continue
		}
		rawLabel := rawLabelByFold[fold]
		maxScore := maxObs
		if maxScore <= 0 {
			maxScore = 100
		}
		byFold[fold] = contestStatProblemMeta{Label: rawLabel, MaxScore: maxScore}
		extraLabels = append(extraLabels, rawLabel)
	}
	sort.Strings(extraLabels)
	orderedLabels = append(orderedLabels, extraLabels...)

	problemsMeta := make([]contestStatProblemMeta, len(orderedLabels))
	labelIdx := make(map[string]int, len(orderedLabels)*2)
	for i, label := range orderedLabels {
		fold := strings.ToLower(label)
		problemsMeta[i] = byFold[fold]
		labelIdx[label] = i
		labelIdx[fold] = i
	}

	byContestant := map[string]*ContestStatisticsRow{}
	for _, entry := range entries {
		row := byContestant[entry.Contestant]
		if row == nil {
			cells := make([]ContestStatisticsCell, len(problemsMeta))
			for i, meta := range problemsMeta {
				cells[i] = ContestStatisticsCell{
					Label:    meta.Label,
					MaxScore: roundStat2(meta.MaxScore),
				}
			}
			row = &ContestStatisticsRow{
				ContestantKey: entry.Contestant,
				DisplayName:   entry.Contestant,
				Problems:      cells,
			}
			byContestant[entry.Contestant] = row
		}
		idx, ok := labelIdx[entry.Label]
		if !ok {
			idx, ok = labelIdx[strings.ToLower(entry.Label)]
		}
		if !ok {
			continue
		}
		maxScore := entry.MaxScore
		if maxScore <= 0 {
			maxScore = problemsMeta[idx].MaxScore
		}
		cell := &row.Problems[idx]
		cell.Score = roundStat2(entry.Score)
		cell.MaxScore = roundStat2(maxScore)
		cell.Status = entry.Status
		cell.Verdict = entry.Verdict
		cell.Attempts = 1
		cell.IsSolved = entry.Verdict == "accepted" || (maxScore > 0 && entry.Score >= maxScore-1e-9)
	}

	rows := make([]ContestStatisticsRow, 0, len(byContestant))
	for _, row := range byContestant {
		total := 0.0
		solved := 0
		for _, cell := range row.Problems {
			total += cell.Score
			if cell.IsSolved {
				solved++
			}
		}
		row.TotalScore = roundStat2(total)
		row.SolvedCount = solved
		rows = append(rows, *row)
	}

	sort.Slice(rows, func(i, j int) bool {
		if math.Abs(rows[i].TotalScore-rows[j].TotalScore) > 1e-9 {
			return rows[i].TotalScore > rows[j].TotalScore
		}
		if rows[i].SolvedCount != rows[j].SolvedCount {
			return rows[i].SolvedCount > rows[j].SolvedCount
		}
		return strings.ToLower(rows[i].DisplayName) < strings.ToLower(rows[j].DisplayName)
	})
	for i := range rows {
		if i > 0 && math.Abs(rows[i-1].TotalScore-rows[i].TotalScore) <= 1e-9 && rows[i-1].SolvedCount == rows[i].SolvedCount {
			rows[i].Rank = rows[i-1].Rank
		} else {
			rows[i].Rank = i + 1
		}
	}
	return problemsMeta, rows
}

func (s *Server) problemStatistics(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	detail, err := s.problemService.Problem(actor.ID, chi.URLParam(r, "slug"))
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	stats, err := s.judgeService.ProblemStatistics(detail.ID, detail.Slug)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, stats)
}

func (s *Server) contestStatistics(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil || contestID == uuid.Nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	rawBatchID := strings.TrimSpace(r.URL.Query().Get("batchId"))
	if rawBatchID != "" {
		batchID, err := uuid.Parse(rawBatchID)
		if err != nil || batchID == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid batch id", nil)
			return
		}
		contest, access, err := s.teamService.ContestBatchReadTarget(actor.ID, contestID, time.Now().UTC())
		if err != nil {
			s.writeContestBatchAccessError(w, r, err)
			return
		}
		batch, entries, err := s.judgeService.ContestBatchEntriesAll(r.Context(), actor.ID, contestID, batchID, access.Manage)
		if err != nil {
			s.writeContestBatchError(w, r, err)
			return
		}
		problemsMeta, rows := buildBatchStatisticsInputs(contest, entries)
		httpx.Write(w, r, http.StatusOK, buildContestStatistics(contest, "batch", &batch, nil, problemsMeta, rows, nil))
		return
	}

	board, err := s.teamService.Scoreboard(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	contest, ok := s.teamService.Contest(contestID)
	if !ok {
		s.writeTeamError(w, r, teamModel.ErrContestNotFound)
		return
	}

	problemsMeta := make([]contestStatProblemMeta, len(contest.Problems))
	for i, item := range contest.Problems {
		maxScore := item.Points
		if maxScore <= 0 {
			maxScore = 100
		}
		problemsMeta[i] = contestStatProblemMeta{
			Label:       item.Label,
			ProblemSlug: item.ProblemSlug,
			MaxScore:    maxScore,
		}
	}

	rows := make([]ContestStatisticsRow, 0, len(board.Entries))
	for _, entry := range board.Entries {
		uid := entry.UserID
		name := strings.TrimSpace(entry.DisplayName)
		if name == "" {
			name = entry.UserID.String()
		}
		cells := make([]ContestStatisticsCell, len(problemsMeta))
		byLabel := make(map[string]teamModel.ScoreboardProblemEntry, len(entry.Problems))
		for _, cell := range entry.Problems {
			byLabel[cell.Label] = cell
		}
		for i, meta := range problemsMeta {
			cell := byLabel[meta.Label]
			verdict := ""
			if cell.Frozen {
				verdict = "frozen"
			} else if cell.IsSolved {
				verdict = "accepted"
			}
			cells[i] = ContestStatisticsCell{
				Label:          meta.Label,
				Score:          roundStat2(cell.Score),
				MaxScore:       roundStat2(meta.MaxScore),
				Verdict:        verdict,
				IsSolved:       cell.IsSolved,
				Attempts:       cell.Attempts,
				RuntimeMS:      cell.RuntimeMS,
				PenaltyMinutes: cell.PenaltyMinutes,
				SubmissionID:   cell.SubmissionID,
				Frozen:         cell.Frozen,
			}
		}
		rows = append(rows, ContestStatisticsRow{
			Rank:           entry.Rank,
			ContestantKey:  entry.UserID.String(),
			UserID:         &uid,
			DisplayName:    name,
			TotalScore:     roundStat2(entry.TotalScore),
			SolvedCount:    entry.SolvedCount,
			PenaltyMinutes: entry.PenaltyMinutes,
			RuntimeMS:      entry.RuntimeMS,
			Problems:       cells,
		})
	}

	languages := []judge.ProblemLanguageStat{}
	if !board.Freeze.IsFrozen {
		if langs, langErr := s.judgeService.ContestLanguageStats(contestID); langErr == nil {
			languages = langs
		} else {
			s.writeJudgeError(w, r, langErr)
			return
		}
	}

	freezeCopy := board.Freeze
	httpx.Write(w, r, http.StatusOK, buildContestStatistics(contest, "official", nil, &freezeCopy, problemsMeta, rows, languages))
}

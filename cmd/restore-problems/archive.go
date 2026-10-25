package main

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/store"
)

// This is an offline reader, never a startup migration or a SQL dump executor.
type archive struct {
	Problems map[uuid.UUID]*legacyProblem
	Testdata map[uuid.UUID][]problem.TestDataRevision
	Banks    map[uuid.UUID]problem.Bank
	Tags     map[string]problem.Tag
	Hashes   map[string]string
}
type legacyProblem struct {
	Problem   problem.Problem  `json:"problem"`
	Meta      json.RawMessage  `json:"meta"`
	Revisions []legacyRevision `json:"revisions"`
	Drafts    []legacyDraft    `json:"draftHistory"`
	Grants    []problem.Grant  `json:"grants"`
}
type legacyRevision struct {
	problem.Revision
	Locales []legacyLocale `json:"locales"`
}
type legacyLocale struct {
	problem.LocalizedContent
	Locale string `json:"locale"`
}
type legacyDraft struct {
	TypeCode    string
	SubtaskMode bool
	Groups      []legacyDraftGroup
	Reason      string
	UpdatedAt   time.Time
	UpdatedBy   uuid.UUID
}
type legacyDraftGroup struct {
	problem.DraftGroup
	ScoreWeight float64           `json:"scoreWeight"`
	Cases       []legacyDraftCase `json:"cases"`
}
type legacyDraftCase struct {
	problem.DraftCase
	Weight float64 `json:"weight"`
}
type legacyTestdata struct {
	problem.TestDataRevision
	Groups []legacyGroup `json:"groups"`
}
type legacyGroup struct {
	problem.Group
	ScoreWeight float64      `json:"scoreWeight"`
	Cases       []legacyCase `json:"cases"`
}
type legacyCase struct {
	problem.Case
	Weight float64 `json:"weight"`
}

func copyText(s string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			out.WriteByte(s[i])
			continue
		}
		i++
		if i == len(s) {
			return "", fmt.Errorf("truncated COPY escape")
		}
		if s[i] >= '0' && s[i] <= '7' {
			start := i
			for i+1 < len(s) && i-start < 2 && s[i+1] >= '0' && s[i+1] <= '7' {
				i++
			}
			n, e := strconv.ParseUint(s[start:i+1], 8, 8)
			if e != nil {
				return "", e
			}
			out.WriteByte(byte(n))
			continue
		}
		if s[i] == 'x' {
			start := i + 1
			end := start
			for end < len(s) && end-start < 2 && strings.ContainsRune("0123456789abcdefABCDEF", rune(s[end])) {
				end++
			}
			if end > start {
				n, _ := strconv.ParseUint(s[start:end], 16, 8)
				out.WriteByte(byte(n))
				i = end - 1
				continue
			}
		}
		switch s[i] {
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'v':
			out.WriteByte('\v')
		default:
			out.WriteByte(s[i])
		}
	}
	return out.String(), nil
}
func readArchive(dirs []string) (*archive, error) {
	a := &archive{Problems: map[uuid.UUID]*legacyProblem{}, Testdata: map[uuid.UUID][]problem.TestDataRevision{}, Banks: map[uuid.UUID]problem.Bank{}, Tags: map[string]problem.Tag{}, Hashes: map[string]string{}}
	seenTests := map[uuid.UUID]bool{}
	for _, dir := range dirs {
		path := filepath.Join(dir, "entities.tsv.gz")
		f, e := os.Open(path)
		if e != nil {
			return nil, e
		}
		h := sha256.New()
		if _, e = io.Copy(h, f); e != nil {
			f.Close()
			return nil, e
		}
		sum := hex.EncodeToString(h.Sum(nil))
		f.Close()
		sums, e := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
		if e != nil {
			return nil, e
		}
		verified := false
		for _, line := range strings.Split(string(sums), "\n") {
			v := strings.Fields(line)
			if len(v) == 2 && strings.TrimPrefix(strings.TrimPrefix(v[1], "*"), "./") == "entities.tsv.gz" {
				verified = v[0] == sum
			}
		}
		if !verified {
			return nil, fmt.Errorf("backup checksum mismatch: %s", path)
		}
		a.Hashes[path] = sum
		f, e = os.Open(path)
		if e != nil {
			return nil, e
		}
		gz, e := gzip.NewReader(f)
		if e != nil {
			f.Close()
			return nil, e
		}
		scan := bufio.NewScanner(gz)
		scan.Buffer(make([]byte, 64*1024), 64*1024*1024)
		for scan.Scan() {
			fields := strings.Split(scan.Text(), "\t")
			if len(fields) != 5 {
				gz.Close()
				f.Close()
				return nil, fmt.Errorf("invalid entity COPY row")
			}
			if fields[0] != "problem" {
				continue
			}
			raw, e := copyText(fields[3])
			if e != nil {
				gz.Close()
				f.Close()
				return nil, e
			}
			switch fields[1] {
			case "problem":
				var p legacyProblem
				if e = json.Unmarshal([]byte(raw), &p); e != nil {
					return nil, e
				}
				if p.Problem.ID.String() != fields[2] {
					return nil, fmt.Errorf("problem identity mismatch")
				}
				if previous := a.Problems[p.Problem.ID]; previous != nil {
					return nil, fmt.Errorf("duplicate problem across backups: %s", p.Problem.Slug)
				}
				a.Problems[p.Problem.ID] = &p
			case "catalog":
				var c struct {
					Banks []problem.Bank         `json:"banks"`
					Tags  map[string]problem.Tag `json:"tags"`
				}
				if e = json.Unmarshal([]byte(raw), &c); e != nil {
					return nil, e
				}
				for _, b := range c.Banks {
					a.Banks[b.ID] = b
				}
				for k, t := range c.Tags {
					a.Tags[k] = t
				}
			case "testdata":
				var t legacyTestdata
				if e = json.Unmarshal([]byte(raw), &t); e != nil {
					return nil, e
				}
				if seenTests[t.ID] {
					return nil, fmt.Errorf("duplicate testdata identity")
				}
				seenTests[t.ID] = true
				next := t.TestDataRevision
				next.Groups = nil
				for _, g := range t.Groups {
					group := g.Group
					group.Score = g.ScoreWeight
					group.Cases = nil
					for _, c := range g.Cases {
						if c.Weight != 1 {
							return nil, fmt.Errorf("unequal legacy case weights require explicit conversion")
						}
						group.Cases = append(group.Cases, c.Case)
					}
					next.Groups = append(next.Groups, group)
				}
				a.Testdata[next.ProblemID] = append(a.Testdata[next.ProblemID], next)
			}
		}
		e = scan.Err()
		gz.Close()
		f.Close()
		if e != nil {
			return nil, e
		}
	}
	for id := range a.Testdata {
		if a.Problems[id] == nil {
			return nil, fmt.Errorf("orphan testdata")
		}
	}
	return a, nil
}

func convertBranches(revs []legacyRevision) error {
	sort.Slice(revs, func(i, j int) bool { return revs[i].RevisionNo < revs[j].RevisionNo })
	aiBranch := ""
	for i := range revs {
		r := &revs[i]
		english, chinese := false, false
		for _, l := range r.Locales {
			english = english || strings.EqualFold(l.Locale, "en-US")
			chinese = chinese || strings.EqualFold(l.Locale, "zh-CN")
		}
		if english && chinese && aiBranch == "" {
			aiBranch = "AI-英译中-" + r.CreatedAt.In(time.FixedZone("Asia/Shanghai", 8*60*60)).Format("20060102")
		}
		r.Branches = nil
		locales := append([]legacyLocale(nil), r.Locales...)
		sort.SliceStable(locales, func(i, j int) bool {
			return strings.EqualFold(locales[i].Locale, "en-US") && !strings.EqualFold(locales[j].Locale, "en-US")
		})
		for _, l := range locales {
			b := l.LocalizedContent
			b.Title = strings.TrimSpace(b.Title)
			if b.Title == "" {
				return fmt.Errorf("empty title in revision %s", r.ID)
			}
			switch strings.ToLower(l.Locale) {
			case "en-us":
				b.Language = "en-US"
				b.Branch = "Default"
			case "zh-cn":
				b.Language = "zh-CN"
				b.Branch = "Default"
				if english {
					b.Branch = aiBranch
				}
			default:
				return fmt.Errorf("unsupported legacy locale: %s", l.Locale)
			}
			r.Branches = append(r.Branches, b)
		}
		if len(r.Branches) == 0 {
			return fmt.Errorf("revision has no branches")
		}
	}
	return nil
}

type restoredProblem struct {
	Slug                string    `json:"slug"`
	ID                  uuid.UUID `json:"id"`
	OriginalOwner       uuid.UUID `json:"originalOwner"`
	OriginalBank        uuid.UUID `json:"originalBank"`
	CurrentRevision     uuid.UUID `json:"currentRevision"`
	MissingFiles        int       `json:"missingFiles"`
	HistoricalRevisions int       `json:"historicalRevisions"`
	TestdataRevisions   int       `json:"testdataRevisions"`
	Cases               int       `json:"cases"`
}

func problemRows(p *legacyProblem, tests []problem.TestDataRevision, actor, bank uuid.UUID, available map[uuid.UUID]bool, now time.Time) ([]store.Row, restoredProblem, error) {
	working := *p
	working.Revisions = append([]legacyRevision(nil), p.Revisions...)
	p = &working
	report := restoredProblem{Slug: p.Problem.Slug, ID: p.Problem.ID, OriginalOwner: p.Problem.OwnerID, OriginalBank: p.Problem.BankID, HistoricalRevisions: len(p.Revisions), TestdataRevisions: len(tests)}
	if e := convertBranches(p.Revisions); e != nil {
		return nil, report, e
	}
	refs := map[uuid.UUID]bool{}
	collect := func(value any) error {
		b, e := json.Marshal(value)
		if e != nil {
			return e
		}
		var obj any
		if e = json.Unmarshal(b, &obj); e != nil {
			return e
		}
		var walk func(any)
		walk = func(v any) {
			switch t := v.(type) {
			case map[string]any:
				for k, v := range t {
					if k == "fileId" || k == "pdfFileId" {
						if s, ok := v.(string); ok {
							id, e := uuid.Parse(s)
							if e == nil && id != uuid.Nil {
								refs[id] = true
							}
						}
					}
					walk(v)
				}
			case []any:
				for _, v := range t {
					walk(v)
				}
			}
		}
		walk(obj)
		return nil
	}
	rows := []store.Row{}
	var current *problem.Revision
	maxNo := 0
	for i := range p.Revisions {
		r := p.Revisions[i].Revision
		if r.ProblemID != p.Problem.ID {
			return nil, report, fmt.Errorf("revision parent mismatch")
		}
		if r.RevisionNo > maxNo {
			maxNo = r.RevisionNo
		}
		if r.ID == p.Problem.CurrentRevisionID {
			v := r
			current = &v
		}
		if e := collect(r); e != nil {
			return nil, report, e
		}
		rows = append(rows, store.NewRow("problem.revisions", p.Problem.ID.String(), r.ID.String(), r))
	}
	if current == nil {
		return nil, report, fmt.Errorf("current revision is missing: %s", p.Problem.Slug)
	}
	for i, d := range p.Drafts {
		groups := []problem.DraftGroup{}
		for _, g := range d.Groups {
			next := g.DraftGroup
			next.Score = g.ScoreWeight
			next.Cases = nil
			for _, c := range g.Cases {
				if c.Weight != 1 {
					return nil, report, fmt.Errorf("unequal draft case weights")
				}
				next.Cases = append(next.Cases, c.DraftCase)
			}
			groups = append(groups, next)
		}
		d.Groups = nil
		next := struct {
			TypeCode    string
			SubtaskMode bool
			Groups      []problem.DraftGroup
			Reason      string
			UpdatedAt   time.Time
			UpdatedBy   uuid.UUID
		}{d.TypeCode, d.SubtaskMode, groups, d.Reason, d.UpdatedAt, d.UpdatedBy}
		if e := collect(next); e != nil {
			return nil, report, e
		}
		rows = append(rows, store.NewRow("problem.drafts", p.Problem.ID.String(), strconv.Itoa(i+1), next))
	}
	for _, t := range tests {
		if e := collect(t); e != nil {
			return nil, report, e
		}
		for _, g := range t.Groups {
			report.Cases += len(g.Cases)
		}
		rows = append(rows, store.NewRow("problem.testdata", p.Problem.ID.String(), t.ID.String(), t))
	}
	for id := range refs {
		if !available[id] {
			report.MissingFiles++
		}
	}
	reason := "从数据库备份恢复；旧语言转换为当前题面分支。"
	if report.MissingFiles > 0 {
		reason += fmt.Sprintf(" 缺少 %d 个原始文件，保留为草稿，补齐文件后方可发布评测。", report.MissingFiles)
		current.State = problem.StateDraft
		current.PublishedAt = nil
	}
	current.ID = uuid.New()
	current.RevisionNo = maxNo + 1
	current.CreatedBy = actor
	current.CreatedAt = now
	current.Reason = reason
	rows = append(rows, store.NewRow("problem.revisions", p.Problem.ID.String(), current.ID.String(), current))
	p.Problem.OwnerID = actor
	p.Problem.BankID = bank
	p.Problem.CurrentRevisionID = current.ID
	p.Problem.UpdatedAt = now
	// Meta remains authoritative; the service projects its tags/difficulty.
	rows = append(rows, store.NewRow("problem.problems", "", p.Problem.ID.String(), struct {
		Problem problem.Problem `json:"problem"`
		Meta    json.RawMessage `json:"meta"`
	}{p.Problem, p.Meta}))
	if len(p.Grants) > 0 {
		return nil, report, fmt.Errorf("legacy grants require explicit principal mapping")
	}
	report.CurrentRevision = current.ID
	return rows, report, nil
}

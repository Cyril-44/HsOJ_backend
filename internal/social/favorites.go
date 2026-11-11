package social

import (
	"context"
	"database/sql"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

var favoriteCategories = map[string]bool{
	"problem": true, "blog": true, "discussion": true, "contest": true,
	"team": true, "user": true, "submission": true, "other": true,
}

type Favorite struct {
	Path     string    `json:"path"`
	Title    string    `json:"title"`
	Category string    `json:"category"`
	SavedAt  time.Time `json:"savedAt"`
}

type FavoriteInput struct {
	Path     string `json:"path"`
	Title    string `json:"title"`
	Category string `json:"category"`
	Saved    bool   `json:"saved"`
}

type FavoriteOptions struct {
	Category string
	Query    string
	Sort     string
	Order    string
	Page     int
	PageSize int
}

var favoriteEncodedSlash = regexp.MustCompile(`(?i)%2f`)

func sensitiveFavoriteKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	key = strings.NewReplacer("_", "", "-", "", ".", "").Replace(key)
	for _, marker := range []string{"password", "passwd", "secret", "credential", "authorization", "token", "oauth", "session", "jwt"} {
		if strings.Contains(key, marker) {
			return true
		}
	}
	return key == "code" || strings.HasSuffix(key, "code") || key == "fork" || key == "auth"
}

func sensitiveFavoriteParams(params url.Values) bool {
	for key := range params {
		if sensitiveFavoriteKey(key) {
			return true
		}
	}
	return false
}

func sensitiveFavoriteFragment(fragment string) bool {
	if !strings.Contains(fragment, "=") {
		return false
	}
	params, err := url.ParseQuery(fragment)
	if err == nil && sensitiveFavoriteParams(params) {
		return true
	}
	if queryStart := strings.IndexByte(fragment, '?'); queryStart >= 0 {
		query := fragment[queryStart+1:]
		if hash := strings.IndexByte(query, '#'); hash >= 0 {
			query = query[:hash]
		}
		params, err = url.ParseQuery(query)
		return err == nil && sensitiveFavoriteParams(params)
	}
	return false
}

// CanonicalFavoritePath accepts only an in-app root-relative URL. It strips
// no route state: path, query and fragment are normalized consistently for
// reads and writes while rejecting routes whose URL commonly carries access.
func CanonicalFavoritePath(raw string) (string, error) {
	if raw == "" || len(raw) > 2048 || !utf8.ValidString(raw) || strings.ContainsAny(raw, "\\\x00\r\n\t") {
		return "", ErrInvalid
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", ErrInvalid
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, "\\") {
		return "", ErrInvalid
	}
	if favoriteEncodedSlash.MatchString(u.RawPath) {
		return "", ErrInvalid
	}
	for _, r := range u.Path {
		if r < 0x20 || r == 0x7f {
			return "", ErrInvalid
		}
	}
	pathLower := strings.ToLower(u.Path)
	for _, segment := range strings.Split(pathLower, "/") {
		if segment == "contest-invitations" {
			return "", ErrInvalid
		}
	}
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return "", ErrInvalid
		}
	}
	for _, r := range u.Fragment {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "", ErrInvalid
		}
	}
	if sensitiveFavoriteFragment(u.Fragment) {
		return "", ErrInvalid
	}
	for _, forbidden := range []string{"/file-shares", "/team-invitations", "/contest-invitations"} {
		if pathLower == forbidden || strings.HasPrefix(pathLower, forbidden+"/") {
			return "", ErrInvalid
		}
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", ErrInvalid
	}
	for key := range query {
		if sensitiveFavoriteKey(key) || isFavoriteRedirectKey(key) {
			return "", ErrInvalid
		}
	}
	for _, values := range query {
		for _, value := range values {
			for _, r := range value {
				if r < 0x20 || r == 0x7f {
					return "", ErrInvalid
				}
			}
		}
	}
	u.RawQuery = query.Encode()
	canonical := (&url.URL{Path: u.Path}).EscapedPath()
	if u.RawQuery != "" {
		canonical += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		canonical += "#" + (&url.URL{Fragment: u.Fragment}).EscapedFragment()
	}
	if len(canonical) > 2048 {
		return "", ErrInvalid
	}
	return canonical, nil
}

func isFavoriteRedirectKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	key = strings.NewReplacer("_", "", "-", "", ".", "").Replace(key)
	return strings.Contains(key, "redirect") || strings.Contains(key, "return") || strings.Contains(key, "next") || strings.Contains(key, "continue") || key == "url"
}

func ValidateFavoriteInput(in FavoriteInput) (FavoriteInput, error) {
	path, err := CanonicalFavoritePath(in.Path)
	if err != nil {
		return in, err
	}
	in.Path = path
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || !validText(in.Title, 512) || !favoriteCategories[in.Category] {
		return in, ErrInvalid
	}
	return in, nil
}

func (s *Service) FavoriteStatus(ctx context.Context, actor uuid.UUID, rawPath string) (bool, error) {
	path, err := CanonicalFavoritePath(rawPath)
	if err != nil {
		return false, err
	}
	var saved bool
	err = s.DB.QueryRowContext(ctx, `SELECT saved FROM community.favorites WHERE owner_id=$1 AND path=$2`, actor, path).Scan(&saved)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return saved, err
}

func (s *Service) Favorites(ctx context.Context, actor uuid.UUID, options FavoriteOptions) (Page[Favorite], error) {
	page, size := Bounds(options.Page, options.PageSize)
	options.Page, options.PageSize = page, size
	if options.Sort == "" {
		options.Sort = "time"
	}
	if options.Order == "" {
		options.Order = "desc"
	}
	options.Query = strings.TrimSpace(options.Query)
	if !utf8.ValidString(options.Query) || strings.ContainsRune(options.Query, 0) || utf8.RuneCountInString(options.Query) > 200 || (options.Sort != "title" && options.Sort != "time") || (options.Order != "asc" && options.Order != "desc") || (options.Category != "" && !favoriteCategories[options.Category]) {
		return Page[Favorite]{}, ErrInvalid
	}
	out := Page[Favorite]{Items: []Favorite{}, Page: page, PageSize: size}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	where := `owner_id=$1 AND saved AND ($2='' OR category=$2) AND ($3='' OR strpos(lower(title),lower($3))>0 OR strpos(lower(path),lower($3))>0)`
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM community.favorites WHERE `+where, actor, options.Category, options.Query).Scan(&out.Total); err != nil {
		return out, err
	}
	order := `saved_at DESC,path ASC`
	if options.Sort == "time" && options.Order == "asc" {
		order = `saved_at ASC,path ASC`
	}
	if options.Sort == "title" && options.Order == "asc" {
		order = `lower(title) ASC,path ASC`
	}
	if options.Sort == "title" && options.Order == "desc" {
		order = `lower(title) DESC,path ASC`
	}
	rows, err := tx.QueryContext(ctx, `SELECT path,title,category,saved_at FROM community.favorites WHERE `+where+` ORDER BY `+order+` LIMIT $4 OFFSET $5`, actor, options.Category, options.Query, size, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var item Favorite
		if err := rows.Scan(&item.Path, &item.Title, &item.Category, &item.SavedAt); err != nil {
			return out, err
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func (s *Service) SetFavorite(ctx context.Context, actor uuid.UUID, input FavoriteInput) (Favorite, bool, error) {
	in, err := ValidateFavoriteInput(input)
	if err != nil {
		return Favorite{}, false, err
	}
	if !in.Saved {
		var found bool
		if err = s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM community.favorites WHERE owner_id=$1 AND path=$2)`, actor, in.Path).Scan(&found); err != nil {
			return Favorite{}, false, err
		}
		if !found {
			return Favorite{}, false, nil
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Favorite{}, false, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	var oldTitle, oldCategory string
	var oldSaved bool
	var oldSavedAt sql.NullTime
	var revision int
	inserted := false
	if in.Saved {
		result, e := tx.ExecContext(ctx, `INSERT INTO community.favorites(owner_id,path,title,category,saved,saved_at,revision_no,updated_at) VALUES($1,$2,$3,$4,true,$5,1,$5) ON CONFLICT(owner_id,path) DO NOTHING`, actor, in.Path, in.Title, in.Category, now)
		if e != nil {
			return Favorite{}, false, e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return Favorite{}, false, e
		}
		inserted = n == 1
		if inserted {
			if _, err = tx.ExecContext(ctx, `INSERT INTO community.favorite_revisions(owner_id,path,revision_no,title,category,saved,saved_at,changed_at) VALUES($1,$2,1,$3,$4,true,$5,$5)`, actor, in.Path, in.Title, in.Category, now); err != nil {
				return Favorite{}, false, err
			}
		}
	}
	if !inserted {
		err = tx.QueryRowContext(ctx, `SELECT title,category,saved,saved_at,revision_no FROM community.favorites WHERE owner_id=$1 AND path=$2 FOR UPDATE`, actor, in.Path).Scan(&oldTitle, &oldCategory, &oldSaved, &oldSavedAt, &revision)
		if err == sql.ErrNoRows {
			return Favorite{}, false, nil
		}
		if err != nil {
			return Favorite{}, false, err
		}
		nextTitle, nextCategory := in.Title, in.Category
		if !in.Saved {
			// Removing a favorite only changes visibility; route metadata supplied
			// by a duplicate remove request must never overwrite its snapshot.
			nextTitle, nextCategory = oldTitle, oldCategory
		}
		changed := oldSaved != in.Saved || (in.Saved && (oldTitle != in.Title || oldCategory != in.Category))
		if changed {
			revision++
			savedAt := any(nil)
			if in.Saved {
				if oldSaved && oldSavedAt.Valid {
					savedAt = oldSavedAt.Time
				} else {
					savedAt = now
				}
			}
			if _, err = tx.ExecContext(ctx, `UPDATE community.favorites SET title=$3,category=$4,saved=$5,saved_at=$6,revision_no=$7,updated_at=$8 WHERE owner_id=$1 AND path=$2`, actor, in.Path, nextTitle, nextCategory, in.Saved, savedAt, revision, now); err != nil {
				return Favorite{}, false, err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO community.favorite_revisions(owner_id,path,revision_no,title,category,saved,saved_at,changed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, actor, in.Path, revision, nextTitle, nextCategory, in.Saved, savedAt, now); err != nil {
				return Favorite{}, false, err
			}
			oldTitle, oldCategory, oldSaved = nextTitle, nextCategory, in.Saved
			oldSavedAt = sql.NullTime{Time: now, Valid: in.Saved}
		}
	}
	var item Favorite
	var saved bool
	var savedAt sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT path,title,category,saved_at,saved FROM community.favorites WHERE owner_id=$1 AND path=$2`, actor, in.Path).Scan(&item.Path, &item.Title, &item.Category, &savedAt, &saved)
	if err != nil {
		return Favorite{}, false, err
	}
	if savedAt.Valid {
		item.SavedAt = savedAt.Time
	}
	if err = tx.Commit(); err != nil {
		return Favorite{}, false, err
	}
	return item, saved, nil
}

package auth

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func (s *Service) sqlAdminUsers(query, role string, active *bool, page, pageSize int) ([]AdminUser, int) {
	where := `WHERE ($1='' OR strpos(lower(email),$1)>0 OR strpos(lower(display_name),$1)>0) AND ($2='' OR role::text=$2) AND ($3::boolean IS NULL OR is_active=$3)`
	query = strings.ToLower(strings.TrimSpace(query))
	var total int
	if err := s.db.QueryRow(`SELECT count(*) FROM auth.users `+where, query, role, active).Scan(&total); err != nil {
		panic(err)
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	rows, err := s.db.Query(`SELECT id,email,display_name,role::text,to_json(tags),is_active,created_at FROM auth.users `+where+` ORDER BY created_at,id LIMIT $4 OFFSET $5`, query, role, active, pageSize, (page-1)*pageSize)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := []AdminUser{}
	for rows.Next() {
		var u AdminUser
		var tagsRaw []byte
		if err := rows.Scan(&u.ID, &u.Email, &u.Username, &u.Role, &tagsRaw, &u.IsActive, &u.CreatedAt); err != nil {
			panic(err)
		}
		if len(tagsRaw) > 0 {
			if err := json.Unmarshal(tagsRaw, &u.Tags); err != nil {
				panic(err)
			}
		}
		u.Tags = cloneTags(u.Tags)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out, total
}

func (s *Service) sqlSearchUsers(query string, limit int) []UserSearchHit {
	query = strings.TrimSpace(query)
	if query == "" {
		return []UserSearchHit{}
	}
	if limit < 1 || limit > 50 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT id,display_name,COALESCE(profile->>'signature',''),role::text,to_json(tags),CASE WHEN lower(email)=lower($1) THEN email ELSE '' END FROM auth.users WHERE lower(email)=lower($1) OR strpos(lower(display_name),lower($1))>0 ORDER BY CASE WHEN lower(email)=lower($1) THEN 0 WHEN strpos(lower(display_name),lower($1))=1 THEN 1 ELSE 2 END,created_at DESC,id LIMIT $2`, query, limit)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := []UserSearchHit{}
	for rows.Next() {
		var u UserSearchHit
		var tagsRaw []byte
		if err := rows.Scan(&u.ID, &u.DisplayName, &u.Signature, &u.Role, &tagsRaw, &u.Email); err != nil {
			panic(err)
		}
		if len(tagsRaw) > 0 {
			if err := json.Unmarshal(tagsRaw, &u.Tags); err != nil {
				panic(err)
			}
		}
		u.Tags = cloneTags(u.Tags)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out
}

func (s *Service) sqlPublicUsers(query, cursor string, limit int) PublicUserPage {
	query = strings.ToLower(strings.TrimSpace(query))
	offset := 0
	if raw, err := base64.URLEncoding.DecodeString(cursor); err == nil {
		if value, err := strconv.Atoi(string(raw)); err == nil && value >= 0 {
			offset = value
		}
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	where := `WHERE ($1='' OR strpos(lower(display_name),$1)>0 OR strpos(lower(COALESCE(profile->>'signature','')),$1)>0)`
	p := PublicUserPage{Items: []PublicUserSummary{}}
	if err := s.db.QueryRow(`SELECT count(*) FROM auth.users `+where, query).Scan(&p.Total); err != nil {
		panic(err)
	}
	rows, err := s.db.Query(`SELECT id,display_name,COALESCE(profile->>'signature',''),role::text,to_json(tags),is_active,created_at FROM auth.users `+where+` ORDER BY created_at DESC,id LIMIT $2 OFFSET $3`, query, limit, offset)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	for rows.Next() {
		var u PublicUserSummary
		var tagsRaw []byte
		if err := rows.Scan(&u.ID, &u.DisplayName, &u.Signature, &u.Role, &tagsRaw, &u.IsActive, &u.CreatedAt); err != nil {
			panic(err)
		}
		if len(tagsRaw) > 0 {
			if err := json.Unmarshal(tagsRaw, &u.Tags); err != nil {
				panic(err)
			}
		}
		u.Tags = cloneTags(u.Tags)
		p.Items = append(p.Items, u)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	if offset+len(p.Items) < p.Total {
		p.NextCursor = base64.URLEncoding.EncodeToString([]byte(strconv.Itoa(offset + len(p.Items))))
	}
	return p
}

func (s *Service) sqlProfile(id uuid.UUID) (PublicProfile, bool) {
	var raw, tagsRaw []byte
	var role string
	err := s.db.QueryRow(`SELECT profile,role::text,to_json(tags) FROM auth.users WHERE id=$1`, id).Scan(&raw, &role, &tagsRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return PublicProfile{}, false
	}
	if err != nil {
		panic(err)
	}
	var p PublicProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		panic(err)
	}
	p.Role = role
	if len(tagsRaw) > 0 {
		if err := json.Unmarshal(tagsRaw, &p.Tags); err != nil {
			panic(err)
		}
	}
	p.Tags = cloneTags(p.Tags)
	return p, true
}

func (s *Service) sqlProfileHistory(id uuid.UUID) ([]ProfileRevision, bool) {
	if _, ok := s.sqlUser(id); !ok {
		return nil, false
	}
	rows, err := s.db.Query(`SELECT data FROM auth.profile_revisions WHERE user_id=$1 ORDER BY revision_no`, id)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := []ProfileRevision{}
	for rows.Next() {
		var raw []byte
		var r ProfileRevision
		if err := rows.Scan(&raw); err != nil {
			panic(err)
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			panic(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out, true
}

func (s *Service) sqlPreferencesHistory(id uuid.UUID) ([]PreferencesRevision, bool) {
	if _, ok := s.sqlUser(id); !ok {
		return nil, false
	}
	rows, err := s.db.Query(`SELECT data FROM auth.preference_revisions WHERE user_id=$1 ORDER BY revision_no`, id)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := []PreferencesRevision{}
	for rows.Next() {
		var raw []byte
		var revision PreferencesRevision
		if err := rows.Scan(&raw); err != nil {
			panic(err)
		}
		if err := json.Unmarshal(raw, &revision); err != nil {
			panic(err)
		}
		out = append(out, revision)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out, true
}

func (s *Service) sqlPreferenceHistoryDetail(id, revisionID uuid.UUID) (PreferencesRevision, bool) {
	var raw []byte
	err := s.db.QueryRow(`SELECT data FROM auth.preference_revisions WHERE user_id=$1 AND id=$2`, id, revisionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return PreferencesRevision{}, false
	}
	if err != nil {
		panic(err)
	}
	var revision PreferencesRevision
	if err := json.Unmarshal(raw, &revision); err != nil {
		panic(err)
	}
	return revision, true
}

func applyProfile(x *account, id uuid.UUID, input ProfileInput) error {
	next := x.profile
	if input.DisplayName != nil {
		next.DisplayName = strings.TrimSpace(*input.DisplayName)
	}
	if input.Bio != nil {
		next.Bio = strings.TrimSpace(*input.Bio)
	}
	if input.Signature != nil {
		next.Signature = strings.TrimSpace(*input.Signature)
	}
	if input.AvatarURL != nil {
		next.AvatarURL = strings.TrimSpace(*input.AvatarURL)
	}
	if next.DisplayName == "" || len(next.DisplayName) > 128 || len(next.Bio) > 4096 || len(next.Signature) > 512 || !validAvatarURL(next.AvatarURL) || !validRevisionReason(input.Reason) {
		return ErrInvalidProfile
	}
	if sameProfile(next, x.profile) {
		return nil
	}
	next.UserID = id
	next.UpdatedAt = time.Now().UTC()
	x.profile = next
	x.user.DisplayName = next.DisplayName
	x.revisions = append(x.revisions, ProfileRevision{ID: uuid.New(), RevisionNo: len(x.revisions) + 1, Profile: next, ChangedBy: id, Reason: strings.TrimSpace(input.Reason), CreatedAt: next.UpdatedAt})
	return nil
}

func (s *Service) sqlUpdateProfile(id uuid.UUID, input ProfileInput) (ProfileRevision, error) {
	x, err := s.sqlMutateAccount(id, func(x *account, _ *sql.Tx) error { return applyProfile(x, id, input) })
	if err != nil {
		return ProfileRevision{}, err
	}
	return x.revisions[len(x.revisions)-1], nil
}

func (s *Service) sqlRestoreProfile(id, revisionID uuid.UUID, reason string) (ProfileRevision, error) {
	x, err := s.sqlMutateAccount(id, func(x *account, _ *sql.Tx) error {
		if !validRevisionReason(reason) {
			return ErrInvalidProfile
		}
		for _, revision := range x.revisions {
			if revision.ID == revisionID {
				p := revision.Profile
				p.UpdatedAt = time.Now().UTC()
				x.profile = p
				x.user.DisplayName = p.DisplayName
				x.revisions = append(x.revisions, ProfileRevision{ID: uuid.New(), RevisionNo: len(x.revisions) + 1, Profile: p, ChangedBy: id, Reason: strings.TrimSpace(reason), CreatedAt: p.UpdatedAt})
				return nil
			}
		}
		return ErrInvalidProfile
	})
	if err != nil {
		return ProfileRevision{}, err
	}
	return x.revisions[len(x.revisions)-1], nil
}

func (s *Service) sqlRestorePreferences(id, revisionID uuid.UUID, reason string) (PreferencesRevision, error) {
	x, err := s.sqlMutateAccount(id, func(x *account, _ *sql.Tx) error {
		if !validRevisionReason(reason) {
			return ErrInvalidProfile
		}
		for _, revision := range x.preferenceRevisions {
			if revision.ID == revisionID {
				before := Preferences{PreferredLocale: x.user.PreferredLocale, DefaultCodeOpen: x.user.DefaultCodeOpen}
				x.user.PreferredLocale = revision.Preferences.PreferredLocale
				x.user.DefaultCodeOpen = revision.Preferences.DefaultCodeOpen
				appendPreferencesRevision(x, id, reason, before, true)
				return nil
			}
		}
		return ErrInvalidProfile
	})
	if err != nil {
		return PreferencesRevision{}, err
	}
	if len(x.preferenceRevisions) == 0 {
		return PreferencesRevision{}, ErrInvalidProfile
	}
	return x.preferenceRevisions[len(x.preferenceRevisions)-1], nil
}

func (s *Service) sqlPreferences(id uuid.UUID, input PreferencesInput) (User, error) {
	x, err := s.sqlMutateAccount(id, func(x *account, _ *sql.Tx) error {
		if !validRevisionReason(input.Reason) {
			return ErrInvalidProfile
		}
		before := Preferences{PreferredLocale: x.user.PreferredLocale, DefaultCodeOpen: x.user.DefaultCodeOpen}
		if input.PreferredLocale != nil {
			locale := strings.TrimSpace(*input.PreferredLocale)
			if !validLocale(locale) {
				return ErrInvalidProfile
			}
			x.user.PreferredLocale = locale
		}
		if input.DefaultCodeOpen != nil {
			x.user.DefaultCodeOpen = *input.DefaultCodeOpen
		}
		appendPreferencesRevision(x, id, input.Reason, before, false)
		return nil
	})
	if err != nil {
		return User{}, err
	}
	return x.user, nil
}

func (s *Service) sqlEmail(id uuid.UUID, password, email string) (User, error) {
	x, err := s.sqlMutateAccount(id, func(x *account, tx *sql.Tx) error {
		return applyEmailChange(x, tx, id, password, email)
	})
	if err != nil {
		return User{}, err
	}
	return x.user, nil
}

func (s *Service) sqlPassword(id uuid.UUID, current, next string) error {
	_, err := s.sqlMutateAccount(id, func(x *account, tx *sql.Tx) error {
		return applyPasswordChange(x, tx, id, current, next)
	})
	return err
}

func applyEmailChange(x *account, tx *sql.Tx, id uuid.UUID, password, email string) error {
	if bcrypt.CompareHashAndPassword(x.hash, []byte(password)) != nil {
		return ErrUnauthorized
	}
	normalized, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	if x.user.Email == normalized {
		return nil
	}
	x.user.Email = normalized
	return revokeUserSessions(tx, id)
}

func applyPasswordChange(x *account, tx *sql.Tx, id uuid.UUID, current, next string) error {
	if bcrypt.CompareHashAndPassword(x.hash, []byte(current)) != nil {
		return ErrUnauthorized
	}
	if err := validatePassword(next); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(next), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	x.hash = hash
	return revokeUserSessions(tx, id)
}

func (s *Service) sqlCaptcha(ctx context.Context, verification CaptchaVerification) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	verification.VerifiedAt = time.Now().UTC()
	raw, err := json.Marshal(verification)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO auth.captcha_verifications(data) VALUES($1)`, raw)
	return err
}

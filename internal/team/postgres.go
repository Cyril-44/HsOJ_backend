package team

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

func (s *Service) UseDatabase(db *sql.DB) error {
	s.db = db
	s.teams = nil
	s.members = nil
	s.blacklists = nil
	s.invites = nil
	s.joinRequests = nil
	s.globalOverrides = nil
	s.siteOverrides = nil
	s.teamOverrides = nil
	s.contests = nil
	s.bySlug = nil
	s.participants = nil
	return nil
}

const siteDatabaseScope = "site"

func databaseScope(teamID uuid.UUID) string {
	if teamID == uuid.Nil {
		return siteDatabaseScope
	}
	return teamID.String()
}

// Assemble only the rows needed for this operation. The indexes belong to
// this call and are discarded; the Service retains repositories and wiring.
func (s *Service) runDatabase(scope string, actor uuid.UUID, write bool, action, reason string, run func(*Service) error) error {
	u, err := store.BeginUnit(s.db, context.Background(), write, actor, action, reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	next := NewService(transactionIdentities{tx: u.Tx})
	next.submissions = s.submissions
	if source, ok := s.submissions.(interface {
		WithTransaction(*sql.Tx) SubmissionSource
	}); ok {
		next.submissions = source.WithTransaction(u.Tx)
	}
	load := func(table, scope string, decode func(store.Row) error) error {
		rows, err := u.Load(table, scope)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := decode(row); err != nil {
				return fmt.Errorf("decode %s: %w", table, err)
			}
		}
		return nil
	}
	loadTeam := func(row store.Row) error {
		d, err := store.DecodeRow[Team](row)
		if err != nil {
			return err
		}
		next.teams[d.ID] = &d
		return nil
	}
	if scope != siteDatabaseScope {
		if err := load("team.teams", scope, loadTeam); err != nil {
			return err
		}
		if err := load("contest.contests", scope, func(row store.Row) error {
			c, err := store.DecodeRow[Contest](row)
			if err != nil {
				return err
			}
			next.contests[c.ID] = &c
			next.bySlug[c.Slug] = c.ID
			return nil
		}); err != nil {
			return err
		}
		domainScopes := []string{scope}
		if scope != "" {
			if id, err := uuid.Parse(scope); err == nil {
				if c := next.contests[id]; c != nil && c.TeamID != uuid.Nil && c.TeamID.String() != scope {
					domainScopes = append(domainScopes, c.TeamID.String())
					if err := load("team.teams", c.TeamID.String(), loadTeam); err != nil {
						return err
					}
				}
			}
		}
		for _, domainScope := range domainScopes {
			for _, table := range []string{"team.members", "team.blacklists", "team.invites", "team.join_requests", "team.user_overrides"} {
				if err := load(table, domainScope, func(row store.Row) error {
					id, err := uuid.Parse(row.ID)
					if table != "team.invites" && err != nil {
						return err
					}
					parent := uuid.Nil
					if row.Parent != "" {
						parent, err = uuid.Parse(row.Parent)
						if err != nil {
							return err
						}
					}
					switch table {
					case "team.members":
						if next.members[parent] == nil {
							next.members[parent] = map[uuid.UUID]Role{}
						}
						value, err := store.DecodeRow[Role](row)
						if err != nil {
							return err
						}
						next.members[parent][id] = value
					case "team.blacklists":
						if next.blacklists[parent] == nil {
							next.blacklists[parent] = map[uuid.UUID]BlacklistEntry{}
						}
						value, err := store.DecodeRow[BlacklistEntry](row)
						if err != nil {
							return err
						}
						next.blacklists[parent][id] = value
					case "team.invites":
						if next.invites[parent] == nil {
							next.invites[parent] = map[string]struct{}{}
						}
						next.invites[parent][row.ID] = struct{}{}
					case "team.join_requests":
						if next.joinRequests[parent] == nil {
							next.joinRequests[parent] = map[uuid.UUID]*JoinRequest{}
						}
						value, err := store.DecodeRow[JoinRequest](row)
						if err != nil {
							return err
						}
						next.joinRequests[parent][id] = &value
					case "team.user_overrides":
						if next.teamOverrides[parent] == nil {
							next.teamOverrides[parent] = map[uuid.UUID]Override{}
						}
						value, err := store.DecodeRow[Override](row)
						if err != nil {
							return err
						}
						next.teamOverrides[parent][id] = value

					}
					return nil
				}); err != nil {
					return err
				}
			}
		}
	}
	if err := load("auth.user_overrides", "", func(row store.Row) error {
		id, err := uuid.Parse(row.ID)
		if err != nil {
			return err
		}
		value, err := store.DecodeRow[Override](row)
		if err != nil {
			return err
		}
		if row.Parent == "site" {
			next.siteOverrides[id] = value
		} else if row.Parent == "" {
			next.globalOverrides[id] = value
		}
		return nil
	}); err != nil {
		return err
	}
	if scope != siteDatabaseScope {
		participantScopes := []string{""}
		if scope != "" {
			participantScopes = nil
			for id := range next.contests {
				participantScopes = append(participantScopes, id.String())
			}
		}
		for _, participantScope := range participantScopes {
			if err := load("contest.participants", participantScope, func(row store.Row) error {
				id, err := uuid.Parse(row.ID)
				if err != nil {
					return err
				}
				parent, err := uuid.Parse(row.Parent)
				if err != nil {
					return err
				}
				value, err := store.DecodeRow[bool](row)
				if err != nil {
					return err
				}
				if next.participants[parent] == nil {
					next.participants[parent] = map[uuid.UUID]bool{}
				}
				next.participants[parent][id] = value
				return nil
			}); err != nil {
				return err
			}
		}
		if err := s.loadContestACL(u.Tx, next, actor); err != nil {
			return err
		}
	}
	if err := run(next); err != nil {
		return err
	}
	if !write {
		return nil
	}
	if err := u.SaveWithinTransaction(next.databaseRows()); err != nil {
		return err
	}
	if err := next.saveContestACL(context.Background(), u.Tx); err != nil {
		return err
	}
	if err := next.saveContestConfig(context.Background(), u.Tx); err != nil {
		return err
	}
	if err := next.saveTeamProfileHistory(context.Background(), u.Tx); err != nil {
		return err
	}
	return u.Tx.Commit()
}

func (s *Service) databaseRows() []store.Row {
	rows := []store.Row{}
	add := func(table, parent, id string, data any) {
		rows = append(rows, store.NewRow(table, parent, id, data))
	}
	for id, d := range s.teams {
		add("team.teams", "", id.String(), d)
	}
	for parent, values := range s.members {
		for id, value := range values {
			add("team.members", parent.String(), id.String(), value)
		}
	}
	for parent, values := range s.blacklists {
		for id, value := range values {
			add("team.blacklists", parent.String(), id.String(), value)
		}
	}
	for parent, values := range s.invites {
		for id := range values {
			add("team.invites", parent.String(), id, struct{}{})
		}
	}
	for parent, values := range s.joinRequests {
		for id, value := range values {
			add("team.join_requests", parent.String(), id.String(), value)
		}
	}
	for id, value := range s.globalOverrides {
		add("auth.user_overrides", "", id.String(), value)
	}
	for id, value := range s.siteOverrides {
		add("auth.user_overrides", "site", id.String(), value)
	}
	for parent, values := range s.teamOverrides {
		for id, value := range values {
			add("team.user_overrides", parent.String(), id.String(), value)
		}
	}

	for id, c := range s.contests {
		parent := ""
		if c.TeamID != uuid.Nil {
			parent = c.TeamID.String()
		}
		add("contest.contests", parent, id.String(), c)
	}
	for parent, values := range s.participants {
		for id, value := range values {
			add("contest.participants", parent.String(), id.String(), value)
		}
	}
	return rows
}

// Account reads share the operation's connection; nested pool acquisition can
// otherwise stall concurrent read transactions even without a writer.
type transactionIdentities struct{ tx *sql.Tx }

func (i transactionIdentities) IsAdmin(id uuid.UUID) bool {
	var yes bool
	err := i.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM auth.users WHERE id=$1 AND is_active AND role='admin')`, id).Scan(&yes)
	return err == nil && yes
}
func (i transactionIdentities) IsActiveUser(id uuid.UUID) bool {
	var yes bool
	err := i.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM auth.users WHERE id=$1 AND is_active)`, id).Scan(&yes)
	return err == nil && yes
}
func (i transactionIdentities) Role(id uuid.UUID) string {
	var role string
	_ = i.tx.QueryRow(`SELECT role::text FROM auth.users WHERE id=$1`, id).Scan(&role)
	return role
}
func (i transactionIdentities) DisplayName(id uuid.UUID) string {
	var name string
	_ = i.tx.QueryRow(`SELECT display_name FROM auth.users WHERE id=$1`, id).Scan(&name)
	return name
}

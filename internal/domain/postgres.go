package domain

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

func (s *Service) UseDatabase(db *sql.DB) error {
	u, err := store.BeginUnit(db, context.Background(), true, uuid.Nil, "initialize_domain", "structural root")
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	rows, err := u.Load("domain.domains", GlobalDomainID.String())
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		if err := u.Save([]store.Row{store.NewRow("domain.domains", "", GlobalDomainID.String(), s.domains[GlobalDomainID])}); err != nil {
			return err
		}
	}
	s.db = db
	s.domains = nil
	s.members = nil
	s.blacklists = nil
	s.invites = nil
	s.joinRequests = nil
	s.globalOverrides = nil
	s.domainOverrides = nil
	s.contests = nil
	s.bySlug = nil
	s.participants = nil
	return nil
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
	loadDomain := func(row store.Row) error {
		d, err := store.DecodeRow[Domain](row)
		if err != nil {
			return err
		}
		next.domains[d.ID] = &d
		return nil
	}
	if err := load("domain.domains", scope, loadDomain); err != nil {
		return err
	}
	if scope != "" && scope != GlobalDomainID.String() {
		if err := load("domain.domains", GlobalDomainID.String(), loadDomain); err != nil {
			return err
		}
	}
	if err := load("domain.contests", scope, func(row store.Row) error {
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
			if c := next.contests[id]; c != nil && c.DomainID.String() != scope {
				domainScopes = append(domainScopes, c.DomainID.String())
				if err := load("domain.domains", c.DomainID.String(), loadDomain); err != nil {
					return err
				}
			}
		}
	}
	for _, domainScope := range domainScopes {
		for _, table := range []string{"domain.members", "domain.blacklists", "domain.invites", "domain.join_requests", "domain.domain_overrides"} {
			if err := load(table, domainScope, func(row store.Row) error {
				id, err := uuid.Parse(row.ID)
				if table != "domain.invites" && err != nil {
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
				case "domain.members":
					if next.members[parent] == nil {
						next.members[parent] = map[uuid.UUID]Role{}
					}
					value, err := store.DecodeRow[Role](row)
					if err != nil {
						return err
					}
					next.members[parent][id] = value
				case "domain.blacklists":
					if next.blacklists[parent] == nil {
						next.blacklists[parent] = map[uuid.UUID]BlacklistEntry{}
					}
					value, err := store.DecodeRow[BlacklistEntry](row)
					if err != nil {
						return err
					}
					next.blacklists[parent][id] = value
				case "domain.invites":
					if next.invites[parent] == nil {
						next.invites[parent] = map[string]struct{}{}
					}
					next.invites[parent][row.ID] = struct{}{}
				case "domain.join_requests":
					if next.joinRequests[parent] == nil {
						next.joinRequests[parent] = map[uuid.UUID]*JoinRequest{}
					}
					value, err := store.DecodeRow[JoinRequest](row)
					if err != nil {
						return err
					}
					next.joinRequests[parent][id] = &value
				case "domain.domain_overrides":
					if next.domainOverrides[parent] == nil {
						next.domainOverrides[parent] = map[uuid.UUID]Override{}
					}
					value, err := store.DecodeRow[Override](row)
					if err != nil {
						return err
					}
					next.domainOverrides[parent][id] = value

				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	if err := load("domain.global_overrides", "", func(row store.Row) error {
		id, err := uuid.Parse(row.ID)
		if err != nil {
			return err
		}
		value, err := store.DecodeRow[Override](row)
		if err != nil {
			return err
		}
		next.globalOverrides[id] = value
		return nil
	}); err != nil {
		return err
	}
	participantScopes := []string{""}
	if scope != "" {
		participantScopes = nil
		for id := range next.contests {
			participantScopes = append(participantScopes, id.String())
		}
	}
	for _, participantScope := range participantScopes {
		if err := load("domain.participants", participantScope, func(row store.Row) error {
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
	if err := run(next); err != nil {
		return err
	}
	if !write {
		return nil
	}
	if err := next.saveContestACL(context.Background(), u.Tx); err != nil {
		return err
	}
	return u.Save(next.databaseRows())
}

func (s *Service) databaseRows() []store.Row {
	rows := []store.Row{}
	add := func(table, parent, id string, data any) {
		rows = append(rows, store.NewRow(table, parent, id, data))
	}
	for id, d := range s.domains {
		add("domain.domains", "", id.String(), d)
	}
	for parent, values := range s.members {
		for id, value := range values {
			add("domain.members", parent.String(), id.String(), value)
		}
	}
	for parent, values := range s.blacklists {
		for id, value := range values {
			add("domain.blacklists", parent.String(), id.String(), value)
		}
	}
	for parent, values := range s.invites {
		for id := range values {
			add("domain.invites", parent.String(), id, struct{}{})
		}
	}
	for parent, values := range s.joinRequests {
		for id, value := range values {
			add("domain.join_requests", parent.String(), id.String(), value)
		}
	}
	for id, value := range s.globalOverrides {
		add("domain.global_overrides", "", id.String(), value)
	}
	for parent, values := range s.domainOverrides {
		for id, value := range values {
			add("domain.domain_overrides", parent.String(), id.String(), value)
		}
	}

	for id, c := range s.contests {
		add("domain.contests", c.DomainID.String(), id.String(), c)
	}
	for parent, values := range s.participants {
		for id, value := range values {
			add("domain.participants", parent.String(), id.String(), value)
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
func (i transactionIdentities) DisplayName(id uuid.UUID) string {
	var name string
	_ = i.tx.QueryRow(`SELECT display_name FROM auth.users WHERE id=$1`, id).Scan(&name)
	return name
}

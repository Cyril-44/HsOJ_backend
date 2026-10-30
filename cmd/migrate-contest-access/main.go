package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/store"
)

type backup struct {
	Before []store.Row       `json:"before"`
	After  map[string]string `json:"after"`
}

func rowKey(r store.Row) string { return r.Table + "/" + r.Parent + "/" + r.ID }
func digest(v []byte) string {
	var value any
	if json.Unmarshal(v, &value) == nil {
		v, _ = json.Marshal(value)
	}
	h := sha256.Sum256(v)
	return hex.EncodeToString(h[:])
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	expectedDB := flag.String("expect-database", "", "refuse to operate on a different database name")
	apply := flag.Bool("apply", false, "apply to the stopped target API database")
	out := flag.String("backup", "", "private path for reversible migration evidence")
	rollback := flag.String("rollback", "", "restore the unchanged rows from a previous conversion backup")
	schema := flag.String("schema", "db/contest-acl.sql", "new contest ACL schema")
	flag.Parse()
	dsn := os.Getenv("MAINTENANCE_DATABASE_URL")
	if dsn == "" {
		return fmt.Errorf("set MAINTENANCE_DATABASE_URL; default is read-only preflight")
	}
	db, err := store.Open(dsn)
	if err != nil {
		return fmt.Errorf("cannot connect to maintenance database")
	}
	defer db.DB.Close()
	var database string
	if err = db.DB.QueryRow(`SELECT current_database()`).Scan(&database); err != nil {
		return err
	}
	if *expectedDB != "" && database != *expectedDB {
		return fmt.Errorf("database does not match --expect-database; operation stopped")
	}
	fmt.Printf("Target database: %q.\n", database)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if *rollback != "" {
		raw, err := os.ReadFile(*rollback)
		if err != nil {
			return err
		}
		var b backup
		if err = json.Unmarshal(raw, &b); err != nil {
			return err
		}
		u, err := store.BeginUnit(db.DB, ctx, true, uuid.Nil, "RollbackContestAccessMigration", "rollback unchanged contest conversion")
		if err != nil {
			return err
		}
		defer u.Tx.Rollback()
		u.EvidenceOnly = true
		for _, old := range b.Before {
			current, err := u.LoadOne(old.Table, old.Parent, old.ID)
			if err != nil {
				return err
			}
			if digest(current.Raw) != b.After[rowKey(old)] {
				return fmt.Errorf("converted row changed; rollback stopped: %s", rowKey(old))
			}
		}
		if err = u.Save(b.Before); err != nil {
			return err
		}
		fmt.Println("Contest conversion reverted through new audited writes; all ACL history retained.")
		return nil
	}
	rows, err := db.DB.QueryContext(ctx, `SELECT parent_id,id,data FROM domain.contests WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return err
	}
	var originals []store.Row
	for rows.Next() {
		var r store.Row
		r.Table = "domain.contests"
		if err = rows.Scan(&r.Parent, &r.ID, &r.Raw); err != nil {
			rows.Close()
			return err
		}
		originals = append(originals, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	pending := []store.Row{}
	for _, r := range originals {
		var c domain.Contest
		if err = json.Unmarshal(r.Raw, &c); err != nil {
			return fmt.Errorf("invalid contest %s", r.ID)
		}
		var exists bool
		if err = db.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth.users WHERE id=$1)`, c.CreatedBy).Scan(&exists); err != nil {
			return err
		}
		if !exists || c.ID.String() != r.ID || c.DomainID.String() != r.Parent {
			return fmt.Errorf("unresolved author or contest identity %s", r.ID)
		}
		if c.ACLRevisionID == uuid.Nil {
			var origin bool
			if err = db.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM domain.domains WHERE id=$1 AND deleted_at IS NULL)`, r.Parent).Scan(&origin); err != nil {
				return err
			}
			if !origin {
				return fmt.Errorf("unresolved creation domain for contest %s", r.ID)
			}
			var invalid int
			if err = db.DB.QueryRowContext(ctx, `SELECT count(*) FROM domain.participants p LEFT JOIN auth.users u ON u.id::text=p.id WHERE p.parent_id=$1 AND p.deleted_at IS NULL AND (u.id IS NULL OR p.data#>>'{}' NOT IN ('contestant','manager','observer'))`, r.ID).Scan(&invalid); err != nil {
				return err
			}
			if invalid > 0 {
				return fmt.Errorf("unresolved participant references for contest %s", r.ID)
			}
			pending = append(pending, r)
		}
	}
	fmt.Printf("Preflight: %d contests; %d require ACL conversion. Authors and references verified.\n", len(originals), len(pending))
	if !*apply {
		return nil
	}
	if *out == "" {
		return fmt.Errorf("--apply requires --backup /absolute/private/path.json")
	}
	if !filepath.IsAbs(*out) {
		return fmt.Errorf("backup path must be absolute")
	}
	if _, err = os.Stat(*out); err == nil {
		return fmt.Errorf("backup already exists; use a fresh path")
	}
	ddl, err := os.ReadFile(*schema)
	if err != nil {
		return err
	}
	if _, err = db.DB.ExecContext(ctx, string(ddl)); err != nil {
		return err
	}
	u, err := store.BeginUnit(db.DB, ctx, true, uuid.Nil, "MigrateContestACL", "replace contest participation with immutable author ACL")
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	u.EvidenceOnly = true
	b := backup{Before: []store.Row{}, After: map[string]string{}}
	changed := []store.Row{}
	for _, r := range pending {
		current, err := u.LoadOne(r.Table, r.Parent, r.ID)
		if err != nil {
			return err
		}
		if digest(current.Raw) != digest(r.Raw) {
			return fmt.Errorf("contest %s changed during preflight; stop writes", r.ID)
		}
		var c domain.Contest
		json.Unmarshal(r.Raw, &c)
		var old struct {
			Visibility string `json:"visibility"`
		}
		json.Unmarshal(r.Raw, &old)
		items := []domain.ContestGrant{}
		if c.DomainID != domain.GlobalDomainID {
			items = append(items, domain.ContestGrant{SubjectKind: "domain", SubjectID: c.DomainID, Permission: "view", Effect: "allow"}, domain.ContestGrant{SubjectKind: "domain", SubjectID: c.DomainID, DomainRoles: []domain.Role{domain.RoleAdmin, domain.RoleSuperAdmin, domain.RoleOwner}, Permission: "edit", Effect: "allow"})
		}
		if old.Visibility == "global" {
			items = append(items, domain.ContestGrant{SubjectKind: "domain", SubjectID: domain.GlobalDomainID, Permission: "view", Effect: "allow"})
		}
		people, err := u.Load("domain.participants", r.ID)
		if err != nil {
			return err
		}
		type member struct {
			ID   uuid.UUID
			Role string
		}
		members := []member{}
		for _, row := range people {
			var role string
			if json.Unmarshal(row.Raw, &role) != nil {
				return fmt.Errorf("invalid legacy attendance for %s", row.ID)
			}
			id, err := uuid.Parse(row.ID)
			if err != nil {
				return err
			}
			members = append(members, member{id, role})
		}
		for _, p := range members {
			before := store.NewRow("domain.participants", r.ID, p.ID.String(), p.Role)
			after := store.NewRow("domain.participants", r.ID, p.ID.String(), true)
			b.Before = append(b.Before, before)
			b.After[rowKey(before)] = digest(after.Raw)
			changed = append(changed, after)
			if p.ID == c.CreatedBy {
				continue
			}
			permission := "view"
			if p.Role == "manager" {
				permission = "edit"
			}
			items = append(items, domain.ContestGrant{SubjectKind: "user", SubjectID: p.ID, Permission: permission, Effect: "allow"})
		}
		if err = domain.InitializeContestACL(ctx, u.Tx, &c, c.CreatedBy, items, "convert previous contest access snapshot"); err != nil {
			return err
		}
		target := store.NewRow(r.Table, r.Parent, r.ID, c)
		b.Before = append(b.Before, r)
		b.After[rowKey(r)] = digest(target.Raw)
		changed = append(changed, target)
	}
	for _, table := range []string{"domain.global_overrides", "domain.domain_overrides"} {
		overrides, err := u.Load(table, "")
		if err != nil {
			return err
		}
		for _, r := range overrides {
			var v domain.Override
			if json.Unmarshal(r.Raw, &v) != nil {
				return fmt.Errorf("invalid permission override")
			}
			old := v
			v.Allow &^= (1 << 4) | (1 << 6)
			v.Deny &^= (1 << 4) | (1 << 6)
			if v == old {
				u.Ignore(r)
				continue
			}
			target := store.NewRow(r.Table, r.Parent, r.ID, v)
			b.Before = append(b.Before, r)
			b.After[rowKey(r)] = digest(target.Raw)
			changed = append(changed, target)
		}
	}
	raw, _ := json.MarshalIndent(b, "", "  ")
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = u.Save(changed); err != nil {
		return err
	}
	fmt.Printf("Converted %d contests (%d business rows); immutable revisions and conversion backup saved.\n", len(pending), len(changed))
	return nil
}

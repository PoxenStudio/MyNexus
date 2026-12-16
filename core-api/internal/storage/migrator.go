package storage

import (
	"database/sql"
	"embed"
	"fmt"
	"sort"
	"strings"
)

// RunMigrations applies migration files under dir (in fsys) that aren't yet
// recorded in the schema_migrations table, in filename order, each inside its
// own transaction. Shared by both the sqlite and postgres backends so the
// upgrade behavior — and the schema-check-on-connect requirement — is
// identical regardless of which database is configured.
//
// Today each backend only ships 0001_init.sql, which describes the complete
// schema — no production deployment exists yet, so later migrations were
// folded into it rather than kept as separate files. Recording applied
// filenames (rather than re-running every file's full contents on every
// startup, as the original single-file migration did) is what makes it safe
// to ship a future migration with a real ALTER TABLE: idempotent
// "CREATE ... IF NOT EXISTS" statements tolerate re-execution, ALTER TABLE ADD
// COLUMN does not. From now on, new schema changes should be added as a new
// numbered file (e.g. 0002_*.sql), not edits to 0001_init.sql.
//
// ALTER TABLE errors that signal the desired state already exists (duplicate
// column / table) are treated as success so the migration file can still be
// recorded — this covers manual DB edits (e.g. sqlite3 ALTER TABLE before
// core-api starts) that leave the schema right but schema_migrations stale.
func RunMigrations(db *sql.DB, fsys embed.FS, dir string) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		name       TEXT PRIMARY KEY,
		applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		return fmt.Errorf("create schema_migrations table: %w", err)
	}

	entries, err := fsys.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read migrations dir: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		applied, err := isApplied(db, name)
		if err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if applied {
			continue
		}

		script, err := fsys.ReadFile(dir + "/" + name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}

		if err := applyMigration(db, name, string(script)); err != nil {
			return err
		}
	}
	return nil
}

func isApplied(db *sql.DB, name string) (bool, error) {
	var exists int
	err := db.QueryRow(`SELECT 1 FROM schema_migrations WHERE name = ?`, name).Scan(&exists)
	switch err {
	case nil:
		return true, nil
	case sql.ErrNoRows:
		return false, nil
	default:
		return false, err
	}
}

// idempotentErr returns true when the DB reports that the object we were
// trying to create already exists — SQLite's "duplicate column name" / "table
// already exists" or Postgres's 42701 / 42P07. Treating these as success lets
// a manual sqlite3 ALTER TABLE (done before core-api first starts a given
// migration) roll forward cleanly.
func idempotentErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "duplicate column name") {
		return true
	}
	if strings.Contains(msg, "duplicate table name") {
		return true
	}
	if strings.Contains(msg, "already exists") {
		return true
	}
	if strings.Contains(msg, "42701") || strings.Contains(msg, "42p07") {
		return true
	}
	return false
}

func applyMigration(db *sql.DB, name, script string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", name, err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed

	// Split on ";" so this works against Postgres too: pgx's extended query
	// protocol (used by *sql.DB's prepared-statement path) rejects multiple
	// statements in a single Exec, unlike SQLite's driver.
	for _, stmt := range splitStatements(script) {
		// Wrap each statement in a SAVEPOINT so an idempotent error on
		// Postgres does not leave the outer transaction aborted (25P02).
		_, spErr := tx.Exec(`SAVEPOINT sp_migration`)
		if _, err := tx.Exec(stmt); err != nil {
			if idempotentErr(err) {
				if spErr == nil {
					if _, rbErr := tx.Exec(`ROLLBACK TO SAVEPOINT sp_migration`); rbErr != nil {
						return fmt.Errorf("rollback savepoint %s: %w", name, rbErr)
					}
					_, _ = tx.Exec(`RELEASE SAVEPOINT sp_migration`)
				}
				continue
			}
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if spErr == nil {
			_, _ = tx.Exec(`RELEASE SAVEPOINT sp_migration`)
		}
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations (name) VALUES (?)`, name); err != nil {
		return fmt.Errorf("record migration %s: %w", name, err)
	}
	return tx.Commit()
}

func splitStatements(script string) []string {
	parts := strings.Split(script, ";")
	stmts := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			stmts = append(stmts, s)
		}
	}
	return stmts
}

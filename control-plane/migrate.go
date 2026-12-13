package main

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// Versioned schema migrations, embedded in the binary so the control plane
// (the service that owns the database) can bring any database to the exact
// schema it was built against with no extra tooling:
//
//	control-plane migrate up        apply every pending migration
//	control-plane migrate down 1    roll back the most recent migration
//	control-plane migrate version   print the current version
//
// The files use golang-migrate's naming and bookkeeping (schema_migrations
// table), so the standard `migrate` CLI can operate on the same database.
//
// db/schema.sql is kept as a readable snapshot of the full current schema;
// CI fails if it drifts from what these migrations produce.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

func databaseURL() string {
	return envOr("DATABASE_URL", "postgres://postgres:demo_pw_local_only@127.0.0.1:5432/bandwidth_platform?sslmode=disable")
}

func newMigrator(db *sql.DB) (*migrate.Migrate, error) {
	src, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	driver, err := postgres.WithInstance(db, &postgres.Config{})
	if err != nil {
		return nil, err
	}
	return migrate.NewWithInstance("iofs", src, "postgres", driver)
}

// runMigrateCommand implements the `migrate` subcommand and returns the
// process exit code.
func runMigrateCommand(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: control-plane migrate up | down N | version")
		return 2
	}
	db, err := sql.Open("postgres", databaseURL())
	if err != nil {
		fmt.Fprintln(os.Stderr, "open database:", err)
		return 1
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		fmt.Fprintln(os.Stderr, "connect to database:", err)
		return 1
	}
	m, err := newMigrator(db)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init migrations:", err)
		return 1
	}

	switch args[0] {
	case "up":
		err = m.Up()
	case "down":
		var n int
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "migrate down needs an explicit step count, e.g. `migrate down 1`")
			return 2
		}
		if _, scanErr := fmt.Sscanf(args[1], "%d", &n); scanErr != nil || n <= 0 {
			fmt.Fprintln(os.Stderr, "step count must be a positive integer")
			return 2
		}
		err = m.Steps(-n)
	case "version":
		v, dirty, verr := m.Version()
		if errors.Is(verr, migrate.ErrNilVersion) {
			fmt.Println("version: none (no migrations applied)")
			return 0
		}
		if verr != nil {
			fmt.Fprintln(os.Stderr, verr)
			return 1
		}
		fmt.Printf("version: %d dirty: %v\n", v, dirty)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown migrate command %q\n", args[0])
		return 2
	}

	if err != nil && !errors.Is(err, migrate.ErrNoChange) {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		return 1
	}
	v, _, _ := m.Version()
	fmt.Printf("migrations OK, schema version %d\n", v)
	return 0
}

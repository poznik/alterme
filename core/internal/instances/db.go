package instances

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// DBName returns the database and role name of an instance: mod_<instance>.
func DBName(instance string) string {
	return "mod_" + strings.ReplaceAll(instance, "-", "_")
}

func generateDBPassword() ([]byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return []byte(base64.RawURLEncoding.EncodeToString(b)), nil
}

func quoteSQLString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// EnsureDatabase creates or updates role/database mod_<instance> with pgvector and pg_trgm.
func EnsureDatabase(ctx context.Context, pg Postgres, instance, pass string) error {
	return ensureDatabase(ctx, pg, instance, pass)
}

func ensureDatabase(ctx context.Context, pg Postgres, instance, pass string) error {
	dbName := DBName(instance)
	ident := pgx.Identifier{dbName}.Sanitize()

	admin, err := pg.Connect(ctx, "postgres")
	if err != nil {
		return err
	}
	defer func() { _ = admin.Close(context.WithoutCancel(ctx)) }()

	var roleExists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname = $1)", dbName).Scan(&roleExists); err != nil {
		return fmt.Errorf("проверка роли %s: %w", dbName, err)
	}
	if !roleExists {
		sql := fmt.Sprintf(
			"CREATE ROLE %s LOGIN PASSWORD %s NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT CONNECTION LIMIT 20",
			ident, quoteSQLString(pass),
		)
		if _, err := admin.Exec(ctx, sql); err != nil {
			return fmt.Errorf("создание роли %s: %w", dbName, err)
		}
	} else {
		sql := fmt.Sprintf("ALTER ROLE %s WITH PASSWORD %s", ident, quoteSQLString(pass))
		if _, err := admin.Exec(ctx, sql); err != nil {
			return fmt.Errorf("обновление роли %s: %w", dbName, err)
		}
	}

	var dbExists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)", dbName).Scan(&dbExists); err != nil {
		return fmt.Errorf("проверка базы %s: %w", dbName, err)
	}
	if !dbExists {
		if _, err := admin.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s OWNER %s", ident, ident)); err != nil {
			return fmt.Errorf("создание базы %s: %w", dbName, err)
		}
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf("REVOKE CONNECT, TEMPORARY ON DATABASE %s FROM PUBLIC", ident)); err != nil {
		return fmt.Errorf("права базы %s: %w", dbName, err)
	}
	_ = admin.Close(ctx)

	modDB, err := pg.Connect(ctx, dbName)
	if err != nil {
		return err
	}
	defer func() { _ = modDB.Close(context.WithoutCancel(ctx)) }()

	for _, ext := range []string{"vector", "pg_trgm"} {
		if _, err := modDB.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS "+pgx.Identifier{ext}.Sanitize()); err != nil {
			return fmt.Errorf("расширение %s в базе %s: %w", ext, dbName, err)
		}
	}
	return nil
}

func dropDatabase(ctx context.Context, pg Postgres, instance string) error {
	dbName := DBName(instance)
	ident := pgx.Identifier{dbName}.Sanitize()

	admin, err := pg.Connect(ctx, "postgres")
	if err != nil {
		return err
	}
	defer func() { _ = admin.Close(context.WithoutCancel(ctx)) }()

	if _, err := admin.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", ident)); err != nil {
		return fmt.Errorf("удаление базы %s: %w", dbName, err)
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf("DROP ROLE IF EXISTS %s", ident)); err != nil {
		return fmt.Errorf("удаление роли %s: %w", dbName, err)
	}
	return nil
}

package mariadb

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/imalimin/mass/db/migrations"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/transport/agui"
	"github.com/pressly/goose/v3"
)

type Store struct {
	DB            *sql.DB
	scopeOverride func(context.Context, *sql.Tx, string, string, bool) error
	systemScope   bool
	LiveUI        *agui.Live
	UIContent     *resource.ContentStore
	UIToolState   func(string, string) trace.Tool
}

func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("invalid database DSN")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.MultiStatements = false
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 10 * time.Second
	cfg.WriteTimeout = 10 * time.Second
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["time_zone"] = "'+00:00'"
	delete(cfg.Params, "charset")
	if err = cfg.Apply(mysql.Charset("utf8mb4", "utf8mb4_bin")); err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, errors.New("invalid database configuration")
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, errors.New("database connection failed")
	}
	return &Store{DB: db, LiveUI: &agui.Live{}}, nil
}
func (s *Store) Migrate(ctx context.Context) error {
	p, err := goose.NewProvider(goose.DialectMySQL, s.DB, migrations.Files)
	if err != nil {
		return err
	}
	_, err = p.Up(ctx)
	return err
}
func (s *Store) CheckSchema(ctx context.Context) error {
	var version int64
	if err := s.DB.QueryRowContext(ctx, "SELECT MAX(version_id) FROM goose_db_version WHERE is_applied=1").Scan(&version); err != nil {
		return errors.New("database schema unavailable; run mass migrate")
	}
	if version != migrations.CurrentVersion {
		return errors.New("database schema mismatch; run mass migrate with the matching binary")
	}
	return nil
}
func dbError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return identity.ErrNotFound
	}
	var e *mysql.MySQLError
	if errors.As(err, &e) && e.Number == 1062 {
		return identity.ErrConflict
	}
	return err
}

func checkError(stage string, err error) error {
	if err == nil {
		return nil
	}
	detail := &run.CheckError{Stage: stage, Err: err}
	var mysqlError *mysql.MySQLError
	if errors.As(err, &mysqlError) {
		detail.MySQLCode = mysqlError.Number
	}
	return detail
}
func (s *Store) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return dbError(err)
	}
	return dbError(tx.Commit())
}

type sqlQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Lock order: space, membership, resource. This serializes revocation with
// resource writes. The callback cannot execute model or other network I/O.
func authorize(ctx context.Context, tx *sql.Tx, actor, space string, owner bool) error {
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM spaces WHERE id=? FOR UPDATE", space).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = identity.ErrForbidden
		}
		return checkError("lock_space", err)
	}
	return authorizeRead(ctx, tx, actor, space, owner)
}

func authorizeRead(ctx context.Context, q sqlQuerier, actor, space string, owner bool) error {
	var isOwner bool
	if err := q.QueryRowContext(ctx, "SELECT is_owner FROM space_members WHERE space_id=? AND user_id=?", space, actor).Scan(&isOwner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = identity.ErrForbidden
		}
		return checkError("check_membership", err)
	}
	if owner && !isOwner {
		return identity.ErrForbidden
	}
	return nil
}

func (s *Store) scoped(ctx context.Context, actor, space string, owner bool, fn func(*sql.Tx) error) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		check := authorize
		if s.scopeOverride != nil {
			check = s.scopeOverride
		}
		if err := check(ctx, tx, actor, space, owner); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (s *Store) scopedRead(ctx context.Context, actor, space string, owner bool, fn func(sqlQuerier) error) error {
	if s.scopeOverride != nil {
		return s.scoped(ctx, actor, space, owner, func(tx *sql.Tx) error {
			return fn(tx)
		})
	}
	if err := authorizeRead(ctx, s.DB, actor, space, owner); err != nil {
		return err
	}
	return dbError(fn(s.DB))
}

func audit(ctx context.Context, tx *sql.Tx, actor, space, action, target string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO audit_logs(space_id,actor_id,action,target_id) VALUES(?,?,?,?)", space, actor, action, target)
	return err
}
func (s *Store) CheckAccess(ctx context.Context, actor, space string, owner bool) error {
	if s.scopeOverride != nil {
		return s.scoped(ctx, actor, space, owner, func(*sql.Tx) error { return nil })
	}
	return authorizeRead(ctx, s.DB, actor, space, owner)
}

func (s *Store) Audit(ctx context.Context, actor, space, action, target string) error {
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		return audit(ctx, tx, actor, space, action, target)
	})
}

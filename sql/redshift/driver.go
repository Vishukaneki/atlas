// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

// Package redshift implements the Atlas driver for Amazon Redshift.
package redshift

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlclient"
)

type (
	// Driver introspects Redshift schemas and plans schema migrations.
	Driver struct {
		*conn
		schema.Differ
		schema.Inspector
		migrate.PlanApplier
	}
	conn struct {
		schema.ExecQuerier
		schema   string
		version  string
		database string
	}
)

var _ interface {
	migrate.Driver
	migrate.StmtScanner
	schema.Normalizer
	schema.TypeParseFormatter
} = (*Driver)(nil)

const DriverName = "redshift"

func init() {
	sqlclient.Register(
		DriverName,
		sqlclient.OpenerFunc(opener),
		sqlclient.RegisterDriverOpener(Open),
		sqlclient.RegisterCodec(codec, codec),
		sqlclient.RegisterURLParser(parser{}),
	)
}

func opener(_ context.Context, u *url.URL) (*sqlclient.Client, error) {
	ur := parser{}.ParseURL(u)
	db, err := sql.Open("postgres", ur.DSN)
	if err != nil {
		return nil, err
	}
	drv, err := Open(db)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	drv.(*Driver).schema = ur.Schema
	return &sqlclient.Client{Name: DriverName, DB: db, URL: ur, Driver: drv}, nil
}

// Open opens a Redshift driver and rejects PostgreSQL-compatible servers that
// are not Amazon Redshift. Sharing the wire protocol is not dialect identity.
func Open(db schema.ExecQuerier) (migrate.Driver, error) {
	c := &conn{ExecQuerier: db}
	rows, err := db.QueryContext(context.Background(), paramsQuery)
	if err != nil {
		return nil, fmt.Errorf("redshift: querying system information: %w", err)
	}
	if err := sqlx.ScanOne(rows, &c.version, &c.database); err != nil {
		return nil, fmt.Errorf("redshift: scanning system information: %w", err)
	}
	if !strings.Contains(strings.ToLower(c.version), "redshift") {
		return nil, fmt.Errorf("redshift: connected server is not Amazon Redshift: %q", c.version)
	}
	return &Driver{
		conn:        c,
		Differ:      &sqlx.Diff{DiffDriver: &diff{}},
		Inspector:   &inspect{conn: c},
		PlanApplier: &planApply{conn: c},
	}, nil
}

// NormalizeRealm returns the database representation of a desired realm.
func (d *Driver) NormalizeRealm(ctx context.Context, r *schema.Realm) (*schema.Realm, error) {
	return (&sqlx.DevDriver{Driver: d}).NormalizeRealm(ctx, r)
}

// NormalizeSchema returns the database representation of a desired schema.
func (d *Driver) NormalizeSchema(ctx context.Context, s *schema.Schema) (*schema.Schema, error) {
	return (&sqlx.DevDriver{Driver: d}).NormalizeSchema(ctx, s)
}

// Lock implements schema.Locker. Redshift has no PostgreSQL advisory-lock
// equivalent that can safely back this contract.
func (*Driver) Lock(context.Context, string, time.Duration) (schema.UnlockFunc, error) {
	return nil, errors.New("redshift: advisory locks are not supported")
}

// Snapshot verifies the target is clean. A clean Redshift target has no state
// to restore, so its restore function is intentionally a no-op.
func (d *Driver) Snapshot(ctx context.Context) (migrate.RestoreFunc, error) {
	r, err := d.InspectRealm(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, s := range r.Schemas {
		if len(s.Tables) > 0 {
			return nil, &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found table %q in schema %q", s.Tables[0].Name, s.Name)}
		}
		if len(s.Views) > 0 {
			return nil, &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found view %q in schema %q", s.Views[0].Name, s.Name)}
		}
		if len(s.Objects) > 0 {
			return nil, &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found object %T in schema %q", s.Objects[0], s.Name)}
		}
		if s.Name != "public" && s.Name != d.schema {
			return nil, &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found schema %q", s.Name)}
		}
	}
	return func(context.Context) error { return nil }, nil
}

// CheckClean implements migrate.CleanChecker.
func (d *Driver) CheckClean(ctx context.Context, rev *migrate.TableIdent) error {
	r, err := d.InspectRealm(ctx, nil)
	if err != nil {
		return err
	}
	for _, s := range r.Schemas {
		if len(s.Tables) == 0 && len(s.Views) == 0 && len(s.Objects) == 0 && s.Name != "public" && (rev == nil || rev.Schema != s.Name) {
			return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found schema %q", s.Name)}
		}
		for _, t := range s.Tables {
			if rev == nil || rev.Schema != s.Name || rev.Name != t.Name {
				return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found table %q in schema %q", t.Name, s.Name)}
			}
		}
		for _, v := range s.Views {
			if rev == nil || rev.Schema != s.Name || rev.Name != v.Name {
				return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found view %q in schema %q", v.Name, s.Name)}
			}
		}
		for _, object := range s.Objects {
			m, ok := object.(*MaterializedView)
			if !ok || rev == nil || rev.Schema != s.Name || rev.Name != m.Name {
				return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found object %T in schema %q", object, s.Name)}
			}
		}
	}
	return nil
}

// Version returns the server version string reported by Redshift.
func (d *Driver) Version() string { return d.version }

func (*Driver) FormatType(t schema.Type) (string, error) { return FormatType(t) }
func (*Driver) ParseType(s string) (schema.Type, error)  { return ParseType(s) }

// StmtBuilder returns a Redshift SQL builder. Redshift uses PostgreSQL-style
// quoted identifiers and positional parameters.
func (*Driver) StmtBuilder(opts migrate.PlanOptions) *sqlx.Builder {
	return &sqlx.Builder{QuoteOpening: '"', QuoteClosing: '"', Schema: opts.SchemaQualifier, Indent: opts.Indent}
}

// ScanStmts implements migrate.StmtScanner.
func (*Driver) ScanStmts(input string) ([]*migrate.Stmt, error) {
	return (&migrate.Scanner{ScannerOptions: migrate.ScannerOptions{
		MatchBegin: true, MatchBeginAtomic: true, MatchDollarQuote: true, EscapedStringExt: true,
	}}).Scan(input)
}

type parser struct{}

func (parser) ParseURL(u *url.URL) *sqlclient.URL {
	du := *u
	du.Scheme = "postgres"
	return &sqlclient.URL{URL: u, DSN: du.String(), Schema: u.Query().Get("search_path")}
}

func (parser) ChangeSchema(u *url.URL, s string) *url.URL {
	nu := *u
	q := nu.Query()
	q.Set("search_path", s)
	nu.RawQuery = q.Encode()
	return &nu
}

const paramsQuery = "SELECT version(), current_database()"

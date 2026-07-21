// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"math/rand"
	"net/url"
	"reflect"
	"strconv"
	"time"

	"ariga.io/atlas/schemahcl"
	"ariga.io/atlas/sql/internal/specutil"
	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlclient"
	"ariga.io/atlas/sql/sqlspec"

	"github.com/zclconf/go-cty/cty"
)

type (
	// Driver represents a PostgreSQL driver for introspecting database schemas,
	// generating diff between schema elements and apply migrations changes.
	Driver struct {
		*conn
		schema.Differ
		schema.Inspector
		migrate.PlanApplier
	}

	// database connection and its information.
	conn struct {
		schema.ExecQuerier
		// The schema in the `search_path` parameter (if given).
		schema string
		// Maps to the connection default_table_access_method parameter.
		accessMethod string
		// System variables that are set on `Open`.
		version int
		crdb    bool
	}
)

var _ interface {
	migrate.StmtScanner
	schema.TypeParseFormatter
} = (*Driver)(nil)

// DriverName holds the name used for registration.
const DriverName = "postgres"

func init() {
	sqlclient.Register(
		DriverName,
		sqlclient.OpenerFunc(opener),
		sqlclient.RegisterDriverOpener(Open),
		sqlclient.RegisterFlavours("postgresql"),
		sqlclient.RegisterCodec(codec, codec),
		sqlclient.RegisterURLParser(parser{}),
	)
}

func opener(_ context.Context, u *url.URL) (*sqlclient.Client, error) {
	ur := parser{}.ParseURL(u)
	db, err := sql.Open(DriverName, ur.DSN)
	if err != nil {
		return nil, err
	}
	drv, err := Open(db)
	if err != nil {
		if cerr := db.Close(); cerr != nil {
			err = fmt.Errorf("%w: %v", err, cerr)
		}
		return nil, err
	}
	switch drv := drv.(type) {
	case *Driver:
		drv.schema = ur.Schema
	case noLockDriver:
		drv.noLocker.(*Driver).schema = ur.Schema
	}
	return &sqlclient.Client{
		Name:   DriverName,
		DB:     db,
		URL:    ur,
		Driver: drv,
	}, nil
}

// Open opens a new PostgreSQL driver.
func Open(db schema.ExecQuerier) (migrate.Driver, error) {
	c := &conn{ExecQuerier: db}
	rows, err := db.QueryContext(context.Background(), paramsQuery)
	if err != nil {
		return nil, fmt.Errorf("postgres: scanning system variables: %w", err)
	}
	var ver, am, crdb sql.NullString
	if err := sqlx.ScanOne(rows, &ver, &am, &crdb); err != nil {
		return nil, fmt.Errorf("postgres: scanning system variables: %w", err)
	}
	if c.version, err = strconv.Atoi(ver.String); err != nil {
		return nil, fmt.Errorf("postgres: malformed version: %s: %w", ver.String, err)
	}
	if c.version < 10_00_00 {
		return nil, fmt.Errorf("postgres: unsupported postgres version: %d", c.version)
	}
	c.accessMethod = am.String
	if c.crdb = sqlx.ValidString(crdb); c.crdb {
		return noLockDriver{
			&Driver{
				conn:        c,
				Differ:      &sqlx.Diff{DiffDriver: &crdbDiff{diff{c}}},
				Inspector:   &crdbInspect{inspect{c}},
				PlanApplier: &planApply{c},
			},
		}, nil
	}
	return &Driver{
		conn:        c,
		Differ:      &sqlx.Diff{DiffDriver: &diff{c}},
		Inspector:   &inspect{c},
		PlanApplier: &planApply{c},
	}, nil
}

func (d *Driver) dev() *sqlx.DevDriver {
	return &sqlx.DevDriver{
		Driver: d,
		PatchObject: func(s *schema.Schema, o schema.Object) {
			if e, ok := o.(*schema.EnumType); ok {
				e.Schema = s
			}
		},
	}
}

// NormalizeRealm returns the normal representation of the given database.
func (d *Driver) NormalizeRealm(ctx context.Context, r *schema.Realm) (*schema.Realm, error) {
	return d.dev().NormalizeRealm(ctx, r)
}

// NormalizeSchema returns the normal representation of the given database.
func (d *Driver) NormalizeSchema(ctx context.Context, s *schema.Schema) (*schema.Schema, error) {
	return d.dev().NormalizeSchema(ctx, s)
}

// Lock implements the schema.Locker interface.
func (d *Driver) Lock(ctx context.Context, name string, timeout time.Duration) (schema.UnlockFunc, error) {
	conn, err := sqlx.SingleConn(ctx, d.ExecQuerier)
	if err != nil {
		return nil, err
	}
	h := fnv.New32()
	h.Write([]byte(name))
	id := h.Sum32()
	if err := acquire(ctx, conn, id, timeout); err != nil {
		conn.Close()
		return nil, err
	}
	return func() error {
		defer conn.Close()
		rows, err := conn.QueryContext(ctx, "SELECT pg_advisory_unlock($1)", id)
		if err != nil {
			return err
		}
		switch released, err := sqlx.ScanNullBool(rows); {
		case err != nil:
			return err
		case !released.Valid || !released.Bool:
			return fmt.Errorf("sql/postgres: failed releasing lock %d", id)
		}
		return nil
	}, nil
}

// Snapshot implements migrate.Snapshoter.
func (d *Driver) Snapshot(ctx context.Context) (migrate.RestoreFunc, error) {
	// Postgres will only then be considered bound to a schema if the `search_path` was given.
	// In all other cases, the connection is considered bound to the realm.
	if d.schema != "" {
		s, err := d.InspectSchema(ctx, d.schema, nil)
		if err != nil {
			return nil, err
		}
		if len(s.Tables) > 0 {
			return nil, &migrate.NotCleanError{
				State:  schema.NewRealm(s),
				Reason: fmt.Sprintf("found table %q in connected schema", s.Tables[0].Name),
			}
		}
		return d.SchemaRestoreFunc(s), nil
	}
	// Not bound to a schema.
	realm, err := d.InspectRealm(ctx, nil)
	if err != nil {
		return nil, err
	}
	restore := d.RealmRestoreFunc(realm)
	// Postgres is considered clean, if there are no schemas or the public schema has no tables.
	if len(realm.Schemas) == 0 {
		return restore, nil
	}
	if s, ok := realm.Schema("public"); len(realm.Schemas) == 1 && ok {
		if len(s.Tables) > 0 {
			return nil, &migrate.NotCleanError{
				State:  realm,
				Reason: fmt.Sprintf("found table %q in schema %q", s.Tables[0].Name, s.Name),
			}
		}
		return restore, nil
	}
	return nil, &migrate.NotCleanError{
		State:  realm,
		Reason: fmt.Sprintf("found schema %q", realm.Schemas[0].Name),
	}
}

// SchemaRestoreFunc returns a function that restores the given schema to its desired state.
func (d *Driver) SchemaRestoreFunc(desired *schema.Schema) migrate.RestoreFunc {
	return func(ctx context.Context) error {
		current, err := d.InspectSchema(ctx, desired.Name, nil)
		if err != nil {
			return err
		}
		changes, err := d.SchemaDiff(current, desired)
		if err != nil {
			return err
		}
		return d.ApplyChanges(ctx, withCascade(changes))
	}
}

// RealmRestoreFunc returns a function that restores the given realm to its desired state.
func (d *Driver) RealmRestoreFunc(desired *schema.Realm) migrate.RestoreFunc {
	// Default behavior for Postgres is to have a single "public" schema.
	// In that case, all other schemas are dropped, but this one is cleared
	// object by object. To keep process faster, we drop the schema and recreate it.
	if !d.crdb && len(desired.Schemas) == 1 && desired.Schemas[0].Name == "public" {
		if pb := desired.Schemas[0]; len(pb.Tables)+len(pb.Objects) == 0 {
			return func(ctx context.Context) error {
				current, err := d.InspectRealm(ctx, nil)
				if err != nil {
					return err
				}
				changes, err := d.RealmDiff(current, desired)
				if err != nil {
					return err
				}
				// If there is no diff, do nothing.
				if len(changes) == 0 {
					return nil
				}
				// Else, prefer to drop the public schema and apply
				// database changes instead of executing changes one by one.
				if changes, err = d.RealmDiff(current, &schema.Realm{Attrs: desired.Attrs, Objects: desired.Objects}); err != nil {
					return err
				}
				if err := d.ApplyChanges(ctx, withCascade(changes)); err != nil {
					return err
				}
				// Recreate the public schema.
				return d.ApplyChanges(ctx, []schema.Change{
					&schema.AddSchema{S: pb, Extra: []schema.Clause{&schema.IfExists{}}},
				})
			}
		}
	}
	return func(ctx context.Context) (err error) {
		current, err := d.InspectRealm(ctx, nil)
		if err != nil {
			return err
		}
		changes, err := d.RealmDiff(current, desired)
		if err != nil {
			return err
		}
		return d.ApplyChanges(ctx, withCascade(changes))
	}
}

func withCascade(changes schema.Changes) schema.Changes {
	for _, c := range changes {
		switch c := c.(type) {
		case *schema.DropTable:
			c.Extra = append(c.Extra, &schema.IfExists{}, &Cascade{})
		case *schema.DropObject:
			c.Extra = append(c.Extra, &schema.IfExists{}, &Cascade{})
		}
	}
	return changes
}

// CheckClean implements migrate.CleanChecker.
func (d *Driver) CheckClean(ctx context.Context, revT *migrate.TableIdent) error {
	if revT == nil { // accept nil values
		revT = &migrate.TableIdent{}
	}
	if d.schema != "" {
		switch s, err := d.InspectSchema(ctx, d.schema, nil); {
		case err != nil:
			return err
		case len(s.Tables) == 0, (revT.Schema == "" || s.Name == revT.Schema) && len(s.Tables) == 1 && s.Tables[0].Name == revT.Name:
			return nil
		default:
			return &migrate.NotCleanError{State: schema.NewRealm(s), Reason: fmt.Sprintf("found table %q in schema %q", s.Tables[0].Name, s.Name)}
		}
	}
	r, err := d.InspectRealm(ctx, nil)
	if err != nil {
		return err
	}
	for _, s := range r.Schemas {
		switch {
		case len(s.Tables) == 0 && s.Name == "public":
		case len(s.Tables) == 0 || s.Name != revT.Schema:
			return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found schema %q", s.Name)}
		case len(s.Tables) > 1:
			return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found %d tables in schema %q", len(s.Tables), s.Name)}
		case len(s.Tables) == 1 && s.Tables[0].Name != revT.Name:
			return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found table %q in schema %q", s.Tables[0].Name, s.Name)}
		}
	}
	return nil
}

// Version returns the version of the connected database.
func (d *Driver) Version() string {
	return strconv.Itoa(d.conn.version)
}

// FormatType converts schema type to its column form in the database.
func (*Driver) FormatType(t schema.Type) (string, error) {
	return FormatType(t)
}

// ParseType returns the schema.Type value represented by the given string.
func (*Driver) ParseType(s string) (schema.Type, error) {
	return ParseType(s)
}

// StmtBuilder is a helper method used to build statements with PostgreSQL formatting.
func (*Driver) StmtBuilder(opts migrate.PlanOptions) *sqlx.Builder {
	return &sqlx.Builder{
		QuoteOpening: '"',
		QuoteClosing: '"',
		Schema:       opts.SchemaQualifier,
		Indent:       opts.Indent,
	}
}

// ScanStmts implements migrate.StmtScanner.
func (*Driver) ScanStmts(input string) ([]*migrate.Stmt, error) {
	return (&migrate.Scanner{
		ScannerOptions: migrate.ScannerOptions{
			MatchBegin:       true,
			MatchBeginAtomic: true,
			MatchDollarQuote: true,
			EscapedStringExt: true,
		},
	}).Scan(input)
}

// Use pg_try_advisory_lock to avoid deadlocks between multiple executions of Atlas (commonly tests).
// The common case is as follows: a process (P1) of Atlas takes a lock, and another process (P2) of
// Atlas waits for the lock. Now if P1 execute "CREATE INDEX CONCURRENTLY" (either in apply or diff),
// the command waits all active transactions that can potentially changed the index to be finished.
// P2 can be executed in a transaction block (opened explicitly by Atlas), or a single statement tx
// also known as "autocommit mode". Read more: https://www.postgresql.org/docs/current/sql-begin.html.
func acquire(ctx context.Context, conn schema.ExecQuerier, id uint32, timeout time.Duration) error {
	var (
		inter = 25
		start = time.Now()
	)
	for {
		rows, err := conn.QueryContext(ctx, "SELECT pg_try_advisory_lock($1)", id)
		if err != nil {
			return err
		}
		switch acquired, err := sqlx.ScanNullBool(rows); {
		case err != nil:
			return err
		case acquired.Bool:
			return nil
		case time.Since(start) > timeout:
			return schema.ErrLocked
		default:
			if err := rows.Close(); err != nil {
				return err
			}
			// 25ms~50ms, 50ms~100ms, ..., 800ms~1.6s, 1s~2s.
			d := min(time.Duration(inter)*time.Millisecond, time.Second)
			time.Sleep(d + time.Duration(rand.Intn(int(d))))
			inter += inter
		}
	}
}

// supportsIndexInclude reports if the server supports the INCLUDE clause.
func (c *conn) supportsIndexInclude() bool {
	return c.version >= 11_00_00
}

// supportsIndexNullsDistinct reports if the server supports the NULLS [NOT] DISTINCT clause.
func (c *conn) supportsIndexNullsDistinct() bool {
	return c.version >= 15_00_00
}

type parser struct{}

// ParseURL implements the sqlclient.URLParser interface.
func (parser) ParseURL(u *url.URL) *sqlclient.URL {
	return &sqlclient.URL{URL: u, DSN: u.String(), Schema: u.Query().Get("search_path")}
}

// ChangeSchema implements the sqlclient.SchemaChanger interface.
func (parser) ChangeSchema(u *url.URL, s string) *url.URL {
	nu := *u
	q := nu.Query()
	q.Set("search_path", s)
	nu.RawQuery = q.Encode()
	return &nu
}

// Standard column types (and their aliases) as defined in
// PostgreSQL codebase/website.
const (
	TypeBit     = "bit"
	TypeBitVar  = "bit varying"
	TypeBoolean = "boolean"
	TypeBool    = "bool" // boolean.
	TypeBytea   = "bytea"

	TypeCharacter = "character"
	TypeChar      = "char" // character
	TypeCharVar   = "character varying"
	TypeVarChar   = "varchar" // character varying
	TypeText      = "text"
	TypeBPChar    = "bpchar" // blank-padded character.
	typeName      = "name"   // internal type for object names

	TypeSmallInt = "smallint"
	TypeInteger  = "integer"
	TypeBigInt   = "bigint"
	TypeInt      = "int"  // integer.
	TypeInt2     = "int2" // smallint.
	TypeInt4     = "int4" // integer.
	TypeInt8     = "int8" // bigint.

	TypeXID  = "xid"  // transaction identifier.
	TypeXID8 = "xid8" // 64-bit transaction identifier.

	TypeCIDR     = "cidr"
	TypeInet     = "inet"
	TypeMACAddr  = "macaddr"
	TypeMACAddr8 = "macaddr8"

	TypeCircle  = "circle"
	TypeLine    = "line"
	TypeLseg    = "lseg"
	TypeBox     = "box"
	TypePath    = "path"
	TypePolygon = "polygon"
	TypePoint   = "point"

	TypeDate          = "date"
	TypeTime          = "time"   // time without time zone
	TypeTimeTZ        = "timetz" // time with time zone
	TypeTimeWTZ       = "time with time zone"
	TypeTimeWOTZ      = "time without time zone"
	TypeTimestamp     = "timestamp" // timestamp without time zone
	TypeTimestampTZ   = "timestamptz"
	TypeTimestampWTZ  = "timestamp with time zone"
	TypeTimestampWOTZ = "timestamp without time zone"

	TypeDouble = "double precision"
	TypeReal   = "real"
	TypeFloat8 = "float8" // double precision
	TypeFloat4 = "float4" // real
	TypeFloat  = "float"  // float(p).

	TypeNumeric = "numeric"
	TypeDecimal = "decimal" // numeric

	TypeSmallSerial = "smallserial" // smallint with auto_increment.
	TypeSerial      = "serial"      // integer with auto_increment.
	TypeBigSerial   = "bigserial"   // bigint with auto_increment.
	TypeSerial2     = "serial2"     // smallserial
	TypeSerial4     = "serial4"     // serial
	TypeSerial8     = "serial8"     // bigserial

	TypeArray       = "array"
	TypeXML         = "xml"
	TypeJSON        = "json"
	TypeJSONB       = "jsonb"
	TypeUUID        = "uuid"
	TypeMoney       = "money"
	TypeInterval    = "interval"
	TypeTSQuery     = "tsquery"
	TypeTSVector    = "tsvector"
	TypeUserDefined = "user-defined"

	TypeInt4Range      = "int4range"
	TypeInt4MultiRange = "int4multirange"
	TypeInt8Range      = "int8range"
	TypeInt8MultiRange = "int8multirange"
	TypeNumRange       = "numrange"
	TypeNumMultiRange  = "nummultirange"
	TypeTSRange        = "tsrange"
	TypeTSMultiRange   = "tsmultirange"
	TypeTSTZRange      = "tstzrange"
	TypeTSTZMultiRange = "tstzmultirange"
	TypeDateRange      = "daterange"
	TypeDateMultiRange = "datemultirange"

	// PostgreSQL internal object types and their aliases.
	typeOID           = "oid"
	typeRegClass      = "regclass"
	typeRegCollation  = "regcollation"
	typeRegConfig     = "regconfig"
	typeRegDictionary = "regdictionary"
	typeRegNamespace  = "regnamespace"
	typeRegOper       = "regoper"
	typeRegOperator   = "regoperator"
	typeRegProc       = "regproc"
	typeRegProcedure  = "regprocedure"
	typeRegRole       = "regrole"
	typeRegType       = "regtype"

	// PostgreSQL of supported pseudo-types.
	typeAny          = "any"
	typeAnyElement   = "anyelement"
	typeAnyArray     = "anyarray"
	typeAnyNonArray  = "anynonarray"
	typeAnyEnum      = "anyenum"
	typeInternal     = "internal"
	typeRecord       = "record"
	typeTrigger      = "trigger"
	typeEventTrigger = "event_trigger"
	typeVoid         = "void"
	typeUnknown      = "unknown"
)

// List of supported index types.
const (
	IndexTypeBTree       = "BTREE"
	IndexTypeBRIN        = "BRIN"
	IndexTypeHash        = "HASH"
	IndexTypeGIN         = "GIN"
	IndexTypeGiST        = "GIST"
	IndexTypeSPGiST      = "SPGIST"
	defaultPagesPerRange = 128
	defaultListLimit     = 4 * 1024
	defaultBtreeFill     = 90
)

const (
	storageParamFillFactor = "fillfactor"
	storageParamDedup      = "deduplicate_items"
	storageParamBuffering  = "buffering"
	storageParamFastUpdate = "fastupdate"
	storageParamListLimit  = "gin_pending_list_limit"
	storageParamPagesRange = "pages_per_range"
	storageParamAutoSum    = "autosummarize"
)

const (
	bufferingOff    = "OFF"
	bufferingOn     = "ON"
	bufferingAuto   = "AUTO"
	storageParamOn  = "ON"
	storageParamOff = "OFF"
)

// List of "GENERATED" types.
const (
	GeneratedTypeAlways    = "ALWAYS"
	GeneratedTypeByDefault = "BY_DEFAULT" // BY DEFAULT.
)

// List of PARTITION KEY types.
const (
	PartitionTypeRange = "RANGE"
	PartitionTypeList  = "LIST"
	PartitionTypeHash  = "HASH"
)

var (
	specOptions []schemahcl.Option
	specFuncs   = &specutil.SchemaFuncs{
		Table: tableSpec,
		View:  viewSpec,
	}
	scanFuncs = &specutil.ScanFuncs{
		Table:      convertTable,
		View:       convertView,
		ForeignKey: convertForeignKey,
	}
)

func tableAttrsSpec(*schema.Table, *sqlspec.Table) {
	// unimplemented.
}

func convertTableAttrs(*sqlspec.Table, *schema.Table) error {
	return nil // unimplemented.
}

// tableAttrDiff allows extending table attributes diffing with build-specific logic.
func (*diff) tableAttrDiff(_, _ *schema.Table) ([]schema.Change, error) {
	return nil, nil // unimplemented.
}

// addTableAttrs allows extending table attributes creation with build-specific logic.
func (*state) addTableAttrs(_ *schema.AddTable) {
	// unimplemented.
}

// alterTableAttr allows extending table attributes alteration with build-specific logic.
func (s *state) alterTableAttr(*sqlx.Builder, *schema.ModifyAttr) {
	// unimplemented.
}

func (s *state) addObject(add *schema.AddObject) error {
	switch o := add.O.(type) {
	case *schema.EnumType:
		create, drop := s.createDropEnum(o)
		s.append(&migrate.Change{
			Source:  add,
			Cmd:     create,
			Reverse: drop,
			Comment: fmt.Sprintf("create enum type %q", o.T),
		})
		if c := (schema.Comment{}); sqlx.Has(o.Attrs, &c) {
			s.append(s.enumComment(add, o, c.Text, ""))
		}
	case *Function:
		create, drop := s.createDropFunction(o)
		s.append(&migrate.Change{
			Source:  add,
			Cmd:     create,
			Reverse: drop,
			Comment: fmt.Sprintf("create function %q", o.Name),
		})
		if c := (schema.Comment{}); sqlx.Has(o.Attrs, &c) {
			s.append(s.functionComment(add, o, c.Text, ""))
		}
	case *Sequence:
		create, drop, err := s.createDropSequence(o)
		if err != nil {
			return err
		}
		s.append(&migrate.Change{
			Source:  add,
			Cmd:     create,
			Reverse: drop,
			Comment: fmt.Sprintf("create sequence %q", o.Name),
		})
		if c := (schema.Comment{}); sqlx.Has(o.Attrs, &c) {
			s.append(s.sequenceComment(add, o, c.Text, ""))
		}
	case *DomainType:
		create, drop, err := s.createDropDomain(o)
		if err != nil {
			return err
		}
		s.append(&migrate.Change{
			Source:  add,
			Cmd:     create,
			Reverse: drop,
			Comment: fmt.Sprintf("create domain %q", o.T),
		})
		if c := (schema.Comment{}); sqlx.Has(o.Attrs, &c) {
			s.append(s.domainComment(add, o, c.Text, ""))
		}
	case *MaterializedView:
		return s.addMaterializedView(add, o)
	default:
		return fmt.Errorf("adding schema object of type %T is not supported", add.O)
	}
	return nil
}

func (s *state) dropObject(drop *schema.DropObject) error {
	switch o := drop.O.(type) {
	case *schema.EnumType:
		create, dropE := s.createDropEnum(o)
		var reverse any = create
		if c := (schema.Comment{}); sqlx.Has(o.Attrs, &c) {
			reverse = []string{create, s.enumComment(nil, o, c.Text, "").Cmd}
		}
		s.append(&migrate.Change{
			Source:  drop,
			Cmd:     dropE,
			Reverse: reverse,
			Comment: fmt.Sprintf("drop enum type %q", o.T),
		})
	case *Function:
		create, dropF := s.createDropFunction(o)
		var reverse any = create
		if c := (schema.Comment{}); sqlx.Has(o.Attrs, &c) {
			reverse = []string{create, s.functionComment(nil, o, c.Text, "").Cmd}
		}
		s.append(&migrate.Change{
			Source:  drop,
			Cmd:     dropF,
			Reverse: reverse,
			Comment: fmt.Sprintf("drop function %q", o.Name),
		})
	case *Sequence:
		create, dropS, err := s.createDropSequence(o)
		if err != nil {
			return err
		}
		var reverse any = create
		if c := (schema.Comment{}); sqlx.Has(o.Attrs, &c) {
			reverse = []string{create, s.sequenceComment(nil, o, c.Text, "").Cmd}
		}
		s.append(&migrate.Change{
			Source:  drop,
			Cmd:     dropS,
			Reverse: reverse,
			Comment: fmt.Sprintf("drop sequence %q", o.Name),
		})
	case *DomainType:
		create, dropD, err := s.createDropDomain(o)
		if err != nil {
			return err
		}
		var reverse any = create
		if c := (schema.Comment{}); sqlx.Has(o.Attrs, &c) {
			reverse = []string{create, s.domainComment(nil, o, c.Text, "").Cmd}
		}
		s.append(&migrate.Change{
			Source:  drop,
			Cmd:     dropD,
			Reverse: reverse,
			Comment: fmt.Sprintf("drop domain %q", o.T),
		})
	case *MaterializedView:
		return s.dropMaterializedView(drop, o)
	default:
		return fmt.Errorf("dropping schema object of type %T is not supported", drop.O)
	}
	return nil
}

func (s *state) modifyObject(modify *schema.ModifyObject) error {
	if _, ok := modify.From.(*schema.EnumType); ok {
		return s.alterEnum(modify)
	}
	if from, ok := modify.From.(*Function); ok {
		to, ok := modify.To.(*Function)
		if !ok {
			return fmt.Errorf("altering objects (%T) to (%T) is not supported", modify.From, modify.To)
		}
		if from.Returns != to.Returns {
			return fmt.Errorf("function return type replacement was not expanded before planning")
		}
		s.append(&migrate.Change{
			Source:  modify,
			Cmd:     s.createFunction("CREATE OR REPLACE FUNCTION", to),
			Reverse: s.createFunction("CREATE OR REPLACE FUNCTION", from),
			Comment: fmt.Sprintf("modify function %q", to.Name),
		})
		if change := sqlx.CommentDiff(from.Attrs, to.Attrs); change != nil {
			cfrom, cto, err := commentChange(change)
			if err != nil {
				return err
			}
			s.append(s.functionComment(modify, to, cto, cfrom))
		}
		return nil
	}
	if from, ok := modify.From.(*Sequence); ok {
		to, ok := modify.To.(*Sequence)
		if !ok {
			return fmt.Errorf("altering objects (%T) to (%T) is not supported", modify.From, modify.To)
		}
		cmd, reverse, err := s.alterSequence(from, to)
		if err != nil {
			return err
		}
		if cmd != "" {
			s.append(&migrate.Change{
				Source:  modify,
				Cmd:     cmd,
				Reverse: reverse,
				Comment: fmt.Sprintf("modify sequence %q", to.Name),
			})
		}
		if change := sqlx.CommentDiff(from.Attrs, to.Attrs); change != nil {
			cfrom, cto, err := commentChange(change)
			if err != nil {
				return err
			}
			s.append(s.sequenceComment(modify, to, cto, cfrom))
		}
		return nil
	}
	if from, ok := modify.From.(*DomainType); ok {
		to, ok := modify.To.(*DomainType)
		if !ok {
			return fmt.Errorf("altering objects (%T) to (%T) is not supported", modify.From, modify.To)
		}
		return s.alterDomain(modify, from, to)
	}
	if from, ok := modify.From.(*MaterializedView); ok {
		to, ok := modify.To.(*MaterializedView)
		if !ok {
			return fmt.Errorf("altering objects (%T) to (%T) is not supported", modify.From, modify.To)
		}
		return s.modifyMaterializedView(modify, from, to)
	}
	return fmt.Errorf("modifying schema objects (%T to %T) is not supported", modify.From, modify.To)
}

// RealmObjectDiff returns a changeset for migrating realm (database) objects
// from one state to the other. For example, adding extensions or users.
func (*diff) RealmObjectDiff(_, _ *schema.Realm) ([]schema.Change, error) {
	return nil, nil // unimplemented.
}

// SchemaObjectDiff returns a changeset for migrating schema objects from
// one state to the other.
func (d *diff) SchemaObjectDiff(from, to *schema.Schema, _ *schema.DiffOptions) ([]schema.Change, error) {
	var changes []schema.Change
	// Drop or modify objects.
	for _, o1 := range from.Objects {
		switch o1 := o1.(type) {
		case *schema.EnumType:
			o2, ok := to.Object(func(o schema.Object) bool {
				e2, ok := o.(*schema.EnumType)
				return ok && o1.T == e2.T
			})
			if !ok {
				changes = append(changes, &schema.DropObject{O: o1})
				continue
			}
			if e2 := o2.(*schema.EnumType); !sqlx.ValuesEqual(o1.Values, e2.Values) || commentText(o1.Attrs) != commentText(e2.Attrs) {
				changes = append(changes, &schema.ModifyObject{From: o1, To: e2})
			}
		case *Function:
			o2, ok := to.Object(func(o schema.Object) bool {
				f2, ok := o.(*Function)
				return ok && sameFunction(o1, f2)
			})
			if !ok {
				changes = append(changes, &schema.DropObject{O: o1})
				continue
			}
			if f2 := o2.(*Function); functionChanged(o1, f2) {
				changes = append(changes, &schema.ModifyObject{From: o1, To: f2})
			}
		case *Sequence:
			o2, ok := to.Object(func(o schema.Object) bool {
				s2, ok := o.(*Sequence)
				return ok && sameSequence(o1, s2)
			})
			if !ok {
				changes = append(changes, &schema.DropObject{O: o1})
				continue
			}
			if s2 := o2.(*Sequence); sequenceChanged(o1, s2) {
				changes = append(changes, &schema.ModifyObject{From: o1, To: s2})
			}
		case *DomainType:
			o2, ok := to.Object(func(o schema.Object) bool {
				d2, ok := o.(*DomainType)
				return ok && sameDomain(o1, d2)
			})
			if !ok {
				changes = append(changes, &schema.DropObject{O: o1})
				continue
			}
			if d2 := o2.(*DomainType); domainChanged(o1, d2) {
				changes = append(changes, &schema.ModifyObject{From: o1, To: d2})
			}
		case *MaterializedView:
			o2, ok := to.Object(func(o schema.Object) bool {
				m2, ok := o.(*MaterializedView)
				return ok && sameMaterializedView(o1, m2)
			})
			if !ok {
				changes = append(changes, &schema.DropObject{O: o1})
				continue
			}
			if m2 := o2.(*MaterializedView); materializedViewChanged(o1, m2, d.accessMethod) {
				changes = append(changes, &schema.ModifyObject{From: o1, To: m2})
			}
		default:
			return nil, fmt.Errorf("diffing schema object of type %T is not supported", o1)
		}
	}
	// Add new objects.
	for _, o1 := range to.Objects {
		switch o1 := o1.(type) {
		case *schema.EnumType:
			if _, ok := from.Object(func(o schema.Object) bool {
				e2, ok := o.(*schema.EnumType)
				return ok && o1.T == e2.T
			}); !ok {
				changes = append(changes, &schema.AddObject{O: o1})
			}
		case *Function:
			if _, ok := from.Object(func(o schema.Object) bool {
				f2, ok := o.(*Function)
				return ok && sameFunction(o1, f2)
			}); !ok {
				changes = append(changes, &schema.AddObject{O: o1})
			}
		case *Sequence:
			if _, ok := from.Object(func(o schema.Object) bool {
				s2, ok := o.(*Sequence)
				return ok && sameSequence(o1, s2)
			}); !ok {
				changes = append(changes, &schema.AddObject{O: o1})
			}
		case *DomainType:
			if _, ok := from.Object(func(o schema.Object) bool {
				d2, ok := o.(*DomainType)
				return ok && sameDomain(o1, d2)
			}); !ok {
				changes = append(changes, &schema.AddObject{O: o1})
			}
		case *MaterializedView:
			if _, ok := from.Object(func(o schema.Object) bool {
				m2, ok := o.(*MaterializedView)
				return ok && sameMaterializedView(o1, m2)
			}); !ok {
				changes = append(changes, &schema.AddObject{O: o1})
			}
		default:
			return nil, fmt.Errorf("diffing schema object of type %T is not supported", o1)
		}
	}
	return changes, nil
}

func sameFunction(f1, f2 *Function) bool {
	return f1.Name == f2.Name && f1.Args == f2.Args
}

func sameSequence(s1, s2 *Sequence) bool {
	return s1.Name == s2.Name
}

func sameDomain(d1, d2 *DomainType) bool {
	return d1.T == d2.T
}

func functionChanged(f1, f2 *Function) bool {
	return f1.Returns != f2.Returns ||
		f1.Lang != f2.Lang ||
		f1.Volatility != f2.Volatility ||
		f1.SecurityDefiner != f2.SecurityDefiner ||
		f1.Strict != f2.Strict ||
		!reflect.DeepEqual(f1.Cost, f2.Cost) ||
		!reflect.DeepEqual(f1.Rows, f2.Rows) ||
		f1.Parallel != f2.Parallel ||
		!reflect.DeepEqual(f1.Set, f2.Set) ||
		!reflect.DeepEqual(f1.Attrs, f2.Attrs) ||
		sqlx.BodyDefChanged(f1.Body, f2.Body)
}

func sequenceChanged(s1, s2 *Sequence) bool {
	return sequenceTypeName(s1) != sequenceTypeName(s2) ||
		sequenceStart(s1) != sequenceStart(s2) ||
		sequenceIncrement(s1) != sequenceIncrement(s2) ||
		sequenceMin(s1) != sequenceMin(s2) ||
		sequenceMax(s1) != sequenceMax(s2) ||
		sequenceCache(s1) != sequenceCache(s2) ||
		s1.Cycle != s2.Cycle ||
		!reflect.DeepEqual(s1.Attrs, s2.Attrs)
}

func domainChanged(d1, d2 *DomainType) bool {
	return domainTypeName(d1) != domainTypeName(d2) ||
		d1.Null != d2.Null ||
		exprString(d1.Default) != exprString(d2.Default) ||
		!checksEqual(d1.Checks, d2.Checks) ||
		!reflect.DeepEqual(d1.Attrs, d2.Attrs)
}

func domainTypeName(d *DomainType) string {
	if d == nil || d.Type == nil {
		return ""
	}
	t, err := FormatType(d.Type)
	if err != nil {
		return ""
	}
	return t
}

func exprString(x schema.Expr) string {
	switch x := x.(type) {
	case nil:
		return ""
	case *schema.Literal:
		return quote(x.V)
	case *schema.RawExpr:
		return x.X
	default:
		return fmt.Sprint(x)
	}
}

func checksEqual(a, b []*schema.Check) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Expr != b[i].Expr || !reflect.DeepEqual(a[i].Attrs, b[i].Attrs) {
			return false
		}
	}
	return true
}

func sequenceTypeName(s *Sequence) string {
	if s == nil || s.Type == nil {
		return TypeBigInt
	}
	t, err := FormatType(s.Type)
	if err != nil {
		return ""
	}
	return t
}

func sequenceStart(s *Sequence) int64 {
	if s != nil && s.Start != 0 {
		return s.Start
	}
	if sequenceIncrement(s) < 0 {
		return -1
	}
	return defaultSeqStart
}

func sequenceIncrement(s *Sequence) int64 {
	if s != nil && s.Increment != 0 {
		return s.Increment
	}
	return defaultSeqIncrement
}

func sequenceCache(s *Sequence) int64 {
	if s != nil && s.Cache != 0 {
		return s.Cache
	}
	return defaultSeqCache
}

func sequenceMin(s *Sequence) int64 {
	if s != nil && s.Min != nil {
		return *s.Min
	}
	min, _ := sequenceTypeBounds(s)
	if sequenceIncrement(s) < 0 {
		return min
	}
	return 1
}

func sequenceMax(s *Sequence) int64 {
	if s != nil && s.Max != nil {
		return *s.Max
	}
	_, max := sequenceTypeBounds(s)
	if sequenceIncrement(s) < 0 {
		return -1
	}
	return max
}

func sequenceTypeBounds(s *Sequence) (int64, int64) {
	switch sequenceTypeName(s) {
	case TypeSmallInt, TypeInt2:
		return -32768, 32767
	case TypeInteger, TypeInt, TypeInt4:
		return -2147483648, 2147483647
	default:
		return -9223372036854775807 - 1, 9223372036854775807
	}
}

func convertDomains(domains []*domain, r *schema.Realm) (map[string]*DomainType, error) {
	byName := make(map[string]*DomainType)
	for _, spec := range domains {
		if byName[spec.Name] != nil {
			return nil, fmt.Errorf("duplicate domain %q", spec.Name)
		}
		ns, err := specutil.SchemaName(spec.Schema)
		if err != nil {
			return nil, fmt.Errorf("extract schema name from domain reference: %w", err)
		}
		s, ok := r.Schema(ns)
		if !ok {
			return nil, fmt.Errorf("schema %q defined on domain %q was not found in realm", ns, spec.Name)
		}
		if spec.Type == nil {
			return nil, fmt.Errorf("domain %q missing type", spec.Name)
		}
		typ, err := TypeRegistry.Type(spec.Type, nil)
		if err != nil {
			return nil, err
		}
		d := &DomainType{T: spec.Name, Schema: s, Type: typ, Null: true}
		if spec.Null != nil {
			d.Null = *spec.Null
		}
		if spec.Default != cty.NilVal && !spec.Default.IsNull() {
			if spec.Default.Type() != cty.String {
				return nil, fmt.Errorf("domain %q default must be a string expression", spec.Name)
			}
			d.Default = &schema.RawExpr{X: spec.Default.AsString()}
		}
		for _, c := range spec.Checks {
			ck, err := specutil.Check(c)
			if err != nil {
				return nil, err
			}
			d.Checks = append(d.Checks, ck)
		}
		if dep, ok := typ.(schema.Object); ok {
			d.Deps = appendDep(d.Deps, dep)
		}
		if attr, ok := spec.Attr("comment"); ok {
			c, err := attr.String()
			if err != nil {
				return nil, err
			}
			d.Attrs = append(d.Attrs, &schema.Comment{Text: c})
		}
		if attr, ok := spec.Attr("collate"); ok {
			c, err := attr.String()
			if err != nil {
				return nil, err
			}
			d.Attrs = append(d.Attrs, &schema.Collation{V: c})
		}
		s.AddObjects(d)
		byName[spec.Name] = d
	}
	return byName, nil
}

func convertAggregate(d *doc, _ *schema.Realm) error {
	if len(d.Aggregates) > 0 {
		return fmt.Errorf("postgres: aggregates are not supported by this version. Use: https://atlasgo.io/getting-started")
	}
	return nil
}

func convertSequences(_ []*sqlspec.Table, seqs []*sqlspec.Sequence, r *schema.Realm) error {
	for _, spec := range seqs {
		name, err := specutil.SchemaName(spec.Schema)
		if err != nil {
			return fmt.Errorf("cannot extract schema name for sequence %q: %w", spec.Name, err)
		}
		s, ok := r.Schema(name)
		if !ok {
			return fmt.Errorf("schema %q not found for sequence %q", name, spec.Name)
		}
		seq := &Sequence{Name: spec.Name, Schema: s}
		schemahcl.AppendPos(&seq.Attrs, spec.Range)
		if spec.Type != "" {
			typ, err := ParseType(spec.Type)
			if err != nil {
				return err
			}
			seq.Type = typ
		}
		if v, ok, err := optionalInt64(spec.Start); err != nil {
			return err
		} else if ok {
			seq.Start = v
		}
		if v, ok, err := optionalInt64(spec.Increment); err != nil {
			return err
		} else if ok {
			seq.Increment = v
		}
		if v, ok, err := optionalInt64(spec.Min); err != nil {
			return err
		} else if ok {
			seq.Min = &v
		}
		if v, ok, err := optionalInt64(spec.Max); err != nil {
			return err
		} else if ok {
			seq.Max = &v
		}
		if v, ok, err := optionalInt64(spec.Cache); err != nil {
			return err
		} else if ok {
			seq.Cache = v
		}
		seq.Cycle = spec.Cycle
		if attr, ok := spec.Attr("comment"); ok {
			c, err := attr.String()
			if err != nil {
				return err
			}
			seq.Attrs = append(seq.Attrs, &schema.Comment{Text: c})
		}
		s.Objects = append(s.Objects, seq)
	}
	return nil
}

func convertPolicies(_ []*sqlspec.Table, ps []*policy, _ *schema.Realm) error {
	if len(ps) > 0 {
		return fmt.Errorf("postgres: policies are not supported by this version. Use: https://atlasgo.io/getting-started")
	}
	return nil
}

func convertExtensions(exs []*extension, _ *schema.Realm) error {
	if len(exs) > 0 {
		return fmt.Errorf("postgres: extensions are not supported by this version. Use: https://atlasgo.io/getting-started")
	}
	return nil
}

func convertEventTriggers(evs []*eventTrigger, _ *schema.Realm) error {
	if len(evs) > 0 {
		return fmt.Errorf("postgres: event triggers are not supported by this version. Use: https://atlasgo.io/getting-started")
	}
	return nil
}

func normalizeRealm(*schema.Realm) error {
	return nil
}

// objectSpec converts from a concrete schema objects into specs.
func objectSpec(d *doc, spec *specutil.SchemaSpec, s *schema.Schema) error {
	for _, o := range s.Objects {
		if e, ok := o.(*schema.EnumType); ok {
			enumSpec := &enum{
				Name:   e.T,
				Values: e.Values,
				Schema: specutil.SchemaRef(spec.Schema.Name),
			}
			if c := (schema.Comment{}); sqlx.Has(e.Attrs, &c) {
				enumSpec.Extra.Attrs = append(enumSpec.Extra.Attrs, schemahcl.StringAttr("comment", c.Text))
			}
			d.Enums = append(d.Enums, enumSpec)
		} else if f, ok := o.(*Function); ok {
			d.Functions = append(d.Functions, functionSpec(f))
		} else if s, ok := o.(*Sequence); ok {
			seq, err := sequenceSpec(s)
			if err != nil {
				return err
			}
			d.Sequences = append(d.Sequences, seq)
		} else if dom, ok := o.(*DomainType); ok {
			spec, err := domainSpec(dom)
			if err != nil {
				return err
			}
			d.Domains = append(d.Domains, spec)
		} else if m, ok := o.(*MaterializedView); ok {
			spec, err := materializedViewSpec(m)
			if err != nil {
				return err
			}
			d.Materialized = append(d.Materialized, spec)
		} else {
			return fmt.Errorf("postgres: marshaling schema object of type %T is not supported", o)
		}
	}
	return nil
}

// convertEnums converts possibly referenced column types (like enums) to
// an actual schema.Type and sets it on the correct schema.Column.
func convertTypes(d *doc, r *schema.Realm) error {
	if len(d.Enums) == 0 && len(d.Domains) == 0 {
		return nil
	}
	enums := make(map[string]*schema.EnumType)
	for _, e := range d.Enums {
		if enums[e.Name] != nil {
			return fmt.Errorf("duplicate enum %q", e.Name)
		}
		ns, err := specutil.SchemaName(e.Schema)
		if err != nil {
			return fmt.Errorf("extract schema name from enum reference: %w", err)
		}
		es, ok := r.Schema(ns)
		if !ok {
			return fmt.Errorf("schema %q defined on enum %q was not found in realm", ns, e.Name)
		}
		e1 := &schema.EnumType{T: e.Name, Schema: es, Values: e.Values}
		if attr, ok := e.Attr("comment"); ok {
			comment, err := attr.String()
			if err != nil {
				return err
			}
			e1.Attrs = append(e1.Attrs, &schema.Comment{Text: comment})
		}
		es.AddObjects(e1)
		enums[e.Name] = e1
	}
	domains, err := convertDomains(d.Domains, r)
	if err != nil {
		return err
	}
	for _, t := range d.Tables {
		for _, c := range t.Columns {
			var typ schema.Type
			switch {
			case c.Type.IsRefTo("enum"):
				n, err := enumName(c.Type)
				if err != nil {
					return err
				}
				e, ok := enums[n]
				if !ok {
					return fmt.Errorf("enum %q was not found in realm", n)
				}
				typ = e
			case c.Type.IsRefTo("domain"):
				n, err := domainName(c.Type)
				if err != nil {
					return err
				}
				d, ok := domains[n]
				if !ok {
					return fmt.Errorf("domain %q was not found in realm", n)
				}
				typ = d
			default:
				if n, ok := arrayType(c.Type.T); ok {
					_, n = parseFmtType(n)
					if e, ok := enums[n]; ok {
						typ = e
					} else if d, ok := domains[n]; ok {
						typ = d
					}
				}
			}
			if typ == nil {
				continue
			}
			schemaT, err := specutil.SchemaName(t.Schema)
			if err != nil {
				return fmt.Errorf("extract schema name from table reference: %w", err)
			}
			ts, ok := r.Schema(schemaT)
			if !ok {
				return fmt.Errorf("schema %q not found in realm for table %q", schemaT, t.Name)
			}
			tt, ok := ts.Table(t.Name)
			if !ok {
				return fmt.Errorf("table %q not found in schema %q", t.Name, ts.Name)
			}
			cc, ok := tt.Column(c.Name)
			if !ok {
				return fmt.Errorf("column %q not found in table %q", c.Name, t.Name)
			}
			switch t := cc.Type.Type.(type) {
			case *ArrayType:
				t.Type = typ
			default:
				cc.Type.Type = typ
			}
		}
	}
	return nil
}

func indexToUnique(*schema.ModifyIndex) (*AddUniqueConstraint, bool) {
	return nil, false // unimplemented.
}

func uniqueConstChanged(_, _ []schema.Attr) bool {
	// Unsupported change in package mode (ariga.io/sql/postgres)
	// to keep BC with old versions.
	return false
}

func excludeConstChanged(_, _ []schema.Attr) bool {
	// Unsupported change in package mode (ariga.io/sql/postgres)
	// to keep BC with old versions.
	return false
}

func convertExclude(schemahcl.Resource, *schema.Table) error {
	return nil // unimplemented.
}

func (*state) sortChanges(changes []schema.Change) []schema.Change {
	return sqlx.SortChanges(changes, nil)
}

func (*state) detachCycles(changes []schema.Change) ([]schema.Change, error) {
	return sqlx.DetachCycles(changes)
}

func excludeSpec(*sqlspec.Table, *sqlspec.Index, *schema.Index, *Constraint) error {
	return nil // unimplemented.
}

const (
	// Query to list tables information.
	// Note, 'attrs' are not supported in this version.
	tablesQuery = `
SELECT
	t3.oid,
	t1.table_schema,
	t1.table_name,
	pg_catalog.obj_description(t3.oid, 'pg_class') AS comment,
	t4.partattrs AS partition_attrs,
	t4.partstrat AS partition_strategy,
	pg_get_expr(t4.partexprs, t4.partrelid) AS partition_exprs,
	'{}' AS attrs
FROM
	INFORMATION_SCHEMA.TABLES AS t1
	JOIN pg_catalog.pg_namespace AS t2 ON t2.nspname = t1.table_schema
	JOIN pg_catalog.pg_class AS t3 ON t3.relnamespace = t2.oid AND t3.relname = t1.table_name
	LEFT JOIN pg_catalog.pg_partitioned_table AS t4 ON t4.partrelid = t3.oid
	LEFT JOIN pg_depend AS t5 ON t5.classid = 'pg_catalog.pg_class'::regclass::oid AND t5.objid = t3.oid AND t5.deptype = 'e'
WHERE
	t1.table_type = 'BASE TABLE'
	AND NOT COALESCE(t3.relispartition, false)
	AND t1.table_schema IN (%s)
	AND t5.objid IS NULL
ORDER BY
	t1.table_schema, t1.table_name
`
	// Query to list tables by their names.
	// Note, 'attrs' are not supported in this version.
	tablesQueryArgs = `
SELECT
	t3.oid,
	t1.table_schema,
	t1.table_name,
	pg_catalog.obj_description(t3.oid, 'pg_class') AS comment,
	t4.partattrs AS partition_attrs,
	t4.partstrat AS partition_strategy,
	pg_get_expr(t4.partexprs, t4.partrelid) AS partition_exprs,
	'{}' AS attrs
FROM
	INFORMATION_SCHEMA.TABLES AS t1
	JOIN pg_catalog.pg_namespace AS t2 ON t2.nspname = t1.table_schema
	JOIN pg_catalog.pg_class AS t3 ON t3.relnamespace = t2.oid AND t3.relname = t1.table_name
	LEFT JOIN pg_catalog.pg_partitioned_table AS t4 ON t4.partrelid = t3.oid
	LEFT JOIN pg_depend AS t5 ON t5.classid = 'pg_catalog.pg_class'::regclass::oid AND t5.objid = t3.oid AND t5.deptype = 'e'
WHERE
	t1.table_type = 'BASE TABLE'
	AND NOT COALESCE(t3.relispartition, false)
	AND t1.table_schema IN (%s)
	AND t1.table_name IN (%s)
	AND t5.objid IS NULL
ORDER BY
	t1.table_schema, t1.table_name
`
)

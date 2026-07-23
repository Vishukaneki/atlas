// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package redshift

import (
	"context"
	"net/url"
	"regexp"
	"testing"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestOpen(t *testing.T) {
	for _, tt := range []struct {
		name    string
		version string
		wantErr string
	}{
		{name: "redshift", version: "PostgreSQL 8.0.2, Redshift 1.0.70000"},
		{name: "postgres", version: "PostgreSQL 16.4", wantErr: "is not Amazon Redshift"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			mock.ExpectQuery(regexp.QuoteMeta(paramsQuery)).
				WillReturnRows(sqlmock.NewRows([]string{"version", "database"}).AddRow(tt.version, "dev"))
			drv, err := Open(db)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "dev", drv.(*Driver).database)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestURLParser(t *testing.T) {
	u, err := url.Parse("redshift://user:pass@example.test:5439/dev?search_path=analytics&sslmode=require")
	require.NoError(t, err)
	p := parser{}
	parsed := p.ParseURL(u)
	require.Equal(t, "analytics", parsed.Schema)
	require.Equal(t, "postgres://user:pass@example.test:5439/dev?search_path=analytics&sslmode=require", parsed.DSN)
	require.Equal(t, "warehouse", p.ChangeSchema(u, "warehouse").Query().Get("search_path"))
}

func TestTypes(t *testing.T) {
	for _, tt := range []struct {
		raw, formatted string
	}{
		{"int4", "integer"},
		{"numeric(18, 2)", "decimal(18,2)"},
		{"varchar(256)", "character varying(256)"},
		{"varchar", "character varying(256)"},
		{"char", "character(1)"},
		{"timestamp without time zone", "timestamp without time zone"},
		{"varbyte(1024)", "varbyte(1024)"},
		{"super", "super"},
		{"hllsketch", "hllsketch"},
		{"geography", "geography"},
	} {
		t.Run(tt.raw, func(t *testing.T) {
			typ, err := ParseType(tt.raw)
			require.NoError(t, err)
			got, err := FormatType(typ)
			require.NoError(t, err)
			require.Equal(t, tt.formatted, got)
		})
	}
	_, err := ParseType("jsonb")
	require.ErrorContains(t, err, "unsupported Redshift type")
	_, err = ParseType("varchar(65536)")
	require.ErrorContains(t, err, "invalid Redshift character varying size")
	_, err = ParseType("char(4097)")
	require.ErrorContains(t, err, "invalid Redshift character size")
	_, err = ParseType("varchar(0)")
	require.ErrorContains(t, err, "invalid Redshift character varying size")
	_, err = ParseType("varbyte(0)")
	require.ErrorContains(t, err, "invalid Redshift varbyte size")
}

func TestInspectSchema(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery(regexp.QuoteMeta(schemasQuery + " AND nspname IN ($1) ORDER BY nspname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"name", "comment"}).AddRow("analytics", "warehouse schema"))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW TABLES FROM SCHEMA "dev"."analytics"`)).
		WillReturnRows(showRelationsRows().
			AddRow("dev", "analytics", "events", "TABLE", nil, "event facts", "owner", nil, nil, "KEY", "REGULAR TABLE"))
	mock.ExpectQuery(regexp.QuoteMeta(tablesQuery + " AND n.nspname IN ($1) ORDER BY n.nspname, c.relname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "table", "dist", "comment"}).AddRow("analytics", "events", 1, "event facts"))
	mock.ExpectQuery(regexp.QuoteMeta(columnsQuery+" AND schema_name IN ($2) ORDER BY schema_name, table_name, ordinal_position")).
		WithArgs("dev", "analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "table", "column", "type", "default", "nullable", "encoding", "distkey", "sortkey", "remarks"}).
			AddRow("analytics", "events", "event_id", "bigint", `"identity"(1, 0, '10,5'::text)`, "NO", "az64", true, -1, "event identifier").
			AddRow("analytics", "events", "created_at", "timestamp without time zone", "getdate()", "YES", "none", false, 2, nil))
	mock.ExpectQuery(regexp.QuoteMeta(keysQuery + " AND tc.table_schema IN ($1) ORDER BY tc.table_schema, tc.table_name, tc.constraint_name, kcu.ordinal_position")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "table", "name", "kind", "column", "position"}).
			AddRow("analytics", "events", "events_pkey", "PRIMARY KEY", "event_id", 1).
			AddRow("analytics", "events", "events_created_at_key", "UNIQUE", "created_at", 1))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW CONSTRAINTS FOREIGN KEYS FROM TABLE "dev"."analytics"."events"`)).
		WillReturnRows(sqlmock.NewRows([]string{"pk_database", "pk_schema", "pk_table", "pk_column", "fk_database", "fk_schema", "fk_table", "fk_column", "position", "fk_name", "pk_name", "update", "delete", "deferrability"}))
	drv := &Driver{conn: &conn{ExecQuerier: db, database: "dev"}}
	drv.Inspector = &inspect{conn: drv.conn}
	s, err := drv.InspectSchema(context.Background(), "analytics", nil)
	require.NoError(t, err)
	require.Equal(t, "warehouse schema", commentText(s.Attrs))
	require.Len(t, s.Tables, 1)
	table := s.Tables[0]
	require.Equal(t, "KEY", distStyle(table))
	require.Equal(t, "event facts", commentText(table.Attrs))
	require.Len(t, table.Columns, 2)
	require.False(t, table.Columns[0].Type.Null)
	var id Identity
	require.True(t, sqlx.Has(table.Columns[0].Attrs, &id))
	require.Equal(t, Identity{Generation: "ALWAYS", Seed: 10, Step: 5}, id)
	require.True(t, hasDistKey(table.Columns[0].Attrs))
	var enc Encoding
	require.True(t, sqlx.Has(table.Columns[0].Attrs, &enc))
	require.Equal(t, "AZ64", enc.Type)
	require.Equal(t, "event identifier", commentText(table.Columns[0].Attrs))
	require.Equal(t, "getdate()", table.Columns[1].Default.(*schema.RawExpr).X)
	key := sortKey(table)
	require.Equal(t, "INTERLEAVED", key.Type)
	require.Equal(t, []string{"event_id", "created_at"}, []string{key.Columns[0].Name, key.Columns[1].Name})
	require.Equal(t, "events_pkey", table.PrimaryKey.Name)
	require.Equal(t, "event_id", table.PrimaryKey.Parts[0].C.Name)
	require.Len(t, table.Indexes, 1)
	require.Equal(t, "events_created_at_key", table.Indexes[0].Name)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestInspectForeignKeys(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery(regexp.QuoteMeta(schemasQuery + " AND nspname IN ($1) ORDER BY nspname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"name", "comment"}).AddRow("analytics", nil))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW TABLES FROM SCHEMA "dev"."analytics"`)).
		WillReturnRows(showRelationsRows().
			AddRow("dev", "analytics", "accounts", "TABLE", nil, nil, "owner", nil, nil, "AUTO (KEY)", "REGULAR TABLE").
			AddRow("dev", "analytics", "events", "TABLE", nil, nil, "owner", nil, nil, "AUTO (ALL)", "REGULAR TABLE"))
	mock.ExpectQuery(regexp.QuoteMeta(tablesQuery + " AND n.nspname IN ($1) ORDER BY n.nspname, c.relname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "table", "dist", "comment"}).
			AddRow("analytics", "accounts", 9, nil).
			AddRow("analytics", "events", 9, nil))
	mock.ExpectQuery(regexp.QuoteMeta(columnsQuery+" AND schema_name IN ($2) ORDER BY schema_name, table_name, ordinal_position")).
		WithArgs("dev", "analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "table", "column", "type", "default", "nullable", "encoding", "distkey", "sortkey", "remarks"}).
			AddRow("analytics", "accounts", "id", "bigint", nil, "NO", "az64", true, 0, nil).
			AddRow("analytics", "events", "account_id", "bigint", nil, "YES", "az64", false, 0, nil))
	mock.ExpectQuery(regexp.QuoteMeta(keysQuery + " AND tc.table_schema IN ($1) ORDER BY tc.table_schema, tc.table_name, tc.constraint_name, kcu.ordinal_position")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "table", "name", "kind", "column", "position"}).
			AddRow("analytics", "accounts", "accounts_pkey", "PRIMARY KEY", "id", 1))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW CONSTRAINTS FOREIGN KEYS FROM TABLE "dev"."analytics"."accounts"`)).
		WillReturnRows(sqlmock.NewRows([]string{"pk_database", "pk_schema", "pk_table", "pk_column", "fk_database", "fk_schema", "fk_table", "fk_column", "position", "fk_name", "pk_name", "update", "delete", "deferrability"}))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW CONSTRAINTS FOREIGN KEYS FROM TABLE "dev"."analytics"."events"`)).
		WillReturnRows(sqlmock.NewRows([]string{"pk_database", "pk_schema", "pk_table", "pk_column", "fk_database", "fk_schema", "fk_table", "fk_column", "position", "fk_name", "pk_name", "update", "delete", "deferrability"}).
			AddRow("dev", "analytics", "accounts", "id", "dev", "analytics", "events", "account_id", 1, "events_account_id_fkey", "accounts_pkey", nil, nil, nil))
	drv := &Driver{conn: &conn{ExecQuerier: db, database: "dev"}}
	drv.Inspector = &inspect{conn: drv.conn}
	s, err := drv.InspectSchema(context.Background(), "analytics", nil)
	require.NoError(t, err)
	events, ok := s.Table("events")
	require.True(t, ok)
	require.Len(t, events.ForeignKeys, 1)
	fk := events.ForeignKeys[0]
	require.Equal(t, "events_account_id_fkey", fk.Symbol)
	require.Same(t, s.Tables[0], fk.RefTable)
	require.Same(t, s.Tables[0].Columns[0], fk.RefColumns[0])
	require.False(t, hasDistKey(s.Tables[0].Columns[0].Attrs), "AUTO(KEY) physical state must not become a declared DISTKEY")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestInspectViews(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery(regexp.QuoteMeta(schemasQuery + " AND nspname IN ($1) ORDER BY nspname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"name", "comment"}).AddRow("analytics", nil))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW TABLES FROM SCHEMA "dev"."analytics"`)).
		WillReturnRows(showRelationsRows().
			AddRow("dev", "analytics", "bound_events", "VIEW", nil, "bound view", "owner", nil, nil, nil, "REGULAR VIEW").
			AddRow("dev", "analytics", "child_events", "VIEW", nil, nil, "owner", nil, nil, nil, "REGULAR VIEW").
			AddRow("dev", "analytics", "late_events", "VIEW", nil, "late view", "owner", nil, nil, nil, "LATE BINDING VIEW"))
	mock.ExpectQuery(regexp.QuoteMeta(lateBindingColumnsQuery + " WHERE view_schema IN ($1) ORDER BY view_schema, view_name, col_num")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "view", "column", "type", "position"}).
			AddRow("analytics", "late_events", "event_id", "bigint", 1).
			AddRow("analytics", "late_events", "name", "character varying(128)", 2))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW VIEW "analytics"."bound_events"`)).
		WillReturnRows(sqlmock.NewRows([]string{"definition"}).AddRow("CREATE VIEW analytics.bound_events AS SELECT event_id FROM analytics.events;"))
	mock.ExpectQuery(regexp.QuoteMeta(viewColumnsQuery)).
		WithArgs(`"analytics"."bound_events"`).
		WillReturnRows(sqlmock.NewRows([]string{"column", "type", "position"}).AddRow("event_id", "bigint", 1))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW VIEW "analytics"."child_events"`)).
		WillReturnRows(sqlmock.NewRows([]string{"definition"}).AddRow("SELECT event_id FROM analytics.bound_events;"))
	mock.ExpectQuery(regexp.QuoteMeta(viewColumnsQuery)).
		WithArgs(`"analytics"."child_events"`).
		WillReturnRows(sqlmock.NewRows([]string{"column", "type", "position"}).AddRow("event_id", "bigint", 1))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW VIEW "analytics"."late_events"`)).
		WillReturnRows(sqlmock.NewRows([]string{"definition"}).
			AddRow("CREATE VIEW analytics.late_events AS SELECT event_id, name FROM analytics.events WITH NO SCHEMA BINDING;"))
	mock.ExpectQuery(regexp.QuoteMeta(viewDepsQuery + " AND vn.nspname IN ($1) ORDER BY vn.nspname, vc.relname, rn.nspname, rc.relname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"view_schema", "view", "ref_schema", "ref"}).
			AddRow("analytics", "child_events", "analytics", "bound_events").
			AddRow("analytics", "child_events", "analytics", "bound_events"))

	drv := &Driver{conn: &conn{ExecQuerier: db, database: "dev"}}
	drv.Inspector = &inspect{conn: drv.conn}
	s, err := drv.InspectSchema(context.Background(), "analytics", &schema.InspectOptions{Mode: schema.InspectViews})
	require.NoError(t, err)
	require.Len(t, s.Views, 3)
	bound, ok := s.View("bound_events")
	require.True(t, ok)
	require.Equal(t, "SELECT event_id FROM analytics.events", bound.Def)
	require.Equal(t, "bound view", commentText(bound.Attrs))
	require.Len(t, bound.Columns, 1)
	child, ok := s.View("child_events")
	require.True(t, ok)
	require.Equal(t, []schema.Object{bound}, child.Deps)
	late, ok := s.View("late_events")
	require.True(t, ok)
	require.True(t, hasNoSchemaBinding(late.Attrs))
	require.Equal(t, "SELECT event_id, name FROM analytics.events", late.Def)
	require.Len(t, late.Columns, 2)
	require.Equal(t, "character varying(128)", mustFormatType(t, late.Columns[1].Type.Type))
	require.Empty(t, late.Deps)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestInspectMaterializedViews(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery(regexp.QuoteMeta(schemasQuery + " AND nspname IN ($1) ORDER BY nspname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"name", "comment"}).AddRow("analytics", nil))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW TABLES FROM SCHEMA "dev"."analytics"`)).
		WillReturnRows(showRelationsRows().
			AddRow("dev", "analytics", "events_mv", "VIEW", nil, "daily events", "owner", nil, nil, "KEY", "MATERIALIZED VIEW").
			AddRow("dev", "analytics", "recent_events_mv", "VIEW", nil, nil, "owner", nil, nil, "EVEN", "MATERIALIZED VIEW"))
	mock.ExpectQuery(regexp.QuoteMeta(materializedViewsQuery+" AND schema_name IN ($2) ORDER BY schema_name, name")).
		WithArgs("dev", "analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "name", "autorefresh"}).
			AddRow("analytics", "events_mv", "1").
			AddRow("analytics", "recent_events_mv", "0"))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW VIEW "analytics"."events_mv"`)).
		WillReturnRows(sqlmock.NewRows([]string{"definition"}).
			AddRow("CREATE MATERIALIZED VIEW analytics.events_mv DISTSTYLE KEY DISTKEY (event_id) SORTKEY (created_at, event_id) AUTO REFRESH YES AS SELECT event_id, created_at FROM analytics.events;"))
	mock.ExpectQuery(regexp.QuoteMeta(`SHOW VIEW "analytics"."recent_events_mv"`)).
		WillReturnRows(sqlmock.NewRows([]string{"definition"}).
			AddRow("SELECT event_id, created_at FROM analytics.events_mv WHERE created_at > current_date - 7;"))
	mock.ExpectQuery(regexp.QuoteMeta(materializedLayoutsQuery + " WHERE n.nspname IN ($1) ORDER BY n.nspname, c.relname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "name", "diststyle"}).
			AddRow("analytics", "events_mv", 1).
			AddRow("analytics", "recent_events_mv", 9))
	mock.ExpectQuery(regexp.QuoteMeta(materializedColumnsQuery+" AND database_name = $1 AND schema_name IN ($2) ORDER BY schema_name, table_name, ordinal_position")).
		WithArgs("dev", "analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "table", "column", "type", "nullable", "distkey", "sortkey"}).
			AddRow("analytics", "events_mv", "event_id", "bigint", "NO", true, 2).
			AddRow("analytics", "events_mv", "created_at", "timestamp without time zone", "YES", false, 1).
			AddRow("analytics", "recent_events_mv", "event_id", "bigint", "NO", false, 0).
			AddRow("analytics", "recent_events_mv", "created_at", "timestamp without time zone", "YES", false, 0))
	mock.ExpectQuery(regexp.QuoteMeta(viewDepsQuery + " AND vn.nspname IN ($1) ORDER BY vn.nspname, vc.relname, rn.nspname, rc.relname")).
		WithArgs("analytics").
		WillReturnRows(sqlmock.NewRows([]string{"view_schema", "view", "ref_schema", "ref"}))
	mock.ExpectQuery(regexp.QuoteMeta(materializedViewDepsQuery+" AND schema_name IN ($2) ORDER BY schema_name, name, dependent_schema_name, dependent_name")).
		WithArgs("dev", "analytics").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "name", "dependency_schema", "dependency"}).
			AddRow("analytics", "recent_events_mv", "analytics", "events_mv").
			AddRow("analytics", "recent_events_mv", "analytics", "events_mv"))

	drv := &Driver{conn: &conn{ExecQuerier: db, database: "dev"}}
	drv.Inspector = &inspect{conn: drv.conn}
	s, err := drv.InspectSchema(context.Background(), "analytics", &schema.InspectOptions{Mode: schema.InspectViews})
	require.NoError(t, err)
	require.Empty(t, s.Views)
	require.Len(t, s.Objects, 2)
	events, ok := findMaterializedView(s, "events_mv")
	require.True(t, ok)
	require.Equal(t, "SELECT event_id, created_at FROM analytics.events", events.Def)
	require.Equal(t, "daily events", commentText(events.Attrs))
	require.True(t, materializedOptions(events).AutoRefresh)
	require.Equal(t, "KEY", materializedDistStyle(events))
	require.Equal(t, "event_id", materializedDistKey(events))
	require.Equal(t, []string{"created_at", "event_id"}, []string{
		materializedSortKey(events).Columns[0].Name,
		materializedSortKey(events).Columns[1].Name,
	})
	require.True(t, events.Columns[1].Type.Null)
	recent, ok := findMaterializedView(s, "recent_events_mv")
	require.True(t, ok)
	require.False(t, materializedOptions(recent).AutoRefresh)
	require.Equal(t, "AUTO", materializedDistStyle(recent))
	require.Equal(t, []schema.Object{events}, recent.Deps)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPlanAddTable(t *testing.T) {
	s := schema.New("analytics")
	id := schema.NewIntColumn("event_id", "bigint").AddAttrs(&DistributionKey{}, &Encoding{Type: "az64"})
	created := schema.NewTimeColumn("created_at", "timestamp without time zone").SetNull(true)
	table := schema.NewTable("events").SetSchema(s).AddColumns(id, created).
		AddAttrs(&DistributionStyle{V: "KEY"}, &SortKey{Type: "COMPOUND", Columns: []*schema.Column{created}})
	plan, err := DefaultPlan.PlanChanges(context.Background(), "add events", []schema.Change{&schema.AddTable{T: table}}, func(o *migrate.PlanOptions) {
		o.Indent = "  "
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 1)
	require.Equal(t, `CREATE TABLE "analytics"."events" (
  "event_id" bigint NOT NULL ENCODE AZ64 DISTKEY,
  "created_at" timestamp without time zone
) DISTSTYLE KEY COMPOUND SORTKEY ("created_at")`, plan.Changes[0].Cmd)
	require.Equal(t, `DROP TABLE "analytics"."events"`, plan.Changes[0].Reverse)

	table.Indexes = []*schema.Index{schema.NewIndex("unsupported")}
	_, err = DefaultPlan.PlanChanges(context.Background(), "bad", []schema.Change{&schema.AddTable{T: table}})
	require.ErrorContains(t, err, "secondary indexes are not supported")
}

func TestPlanViews(t *testing.T) {
	s := schema.New("analytics")
	id := schema.NewIntColumn("event_id", "bigint")
	from := schema.NewView("events_v", "SELECT event_id FROM analytics.events").
		SetSchema(s).
		AddColumns(id)
	to := schema.NewView("events_v", "SELECT event_id FROM analytics.events WHERE event_id > 0").
		SetSchema(s).
		AddColumns(schema.NewIntColumn("event_id", "bigint"))
	plan, err := DefaultPlan.PlanChanges(context.Background(), "replace view", []schema.Change{
		&schema.ModifyView{From: from, To: to},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 1)
	require.Equal(t, `CREATE OR REPLACE VIEW "analytics"."events_v" ("event_id") AS SELECT event_id FROM analytics.events WHERE event_id > 0`, plan.Changes[0].Cmd)

	late := schema.NewView("external_events", "SELECT event_id FROM spectrum.events").
		SetSchema(s).
		AddAttrs(&NoSchemaBinding{}, &schema.Comment{Text: "external events"})
	plan, err = DefaultPlan.PlanChanges(context.Background(), "add late view", []schema.Change{
		&schema.AddView{V: late},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 2)
	require.Equal(t, `CREATE VIEW "analytics"."external_events" AS SELECT event_id FROM spectrum.events WITH NO SCHEMA BINDING`, plan.Changes[0].Cmd)
	require.Equal(t, `COMMENT ON VIEW "analytics"."external_events" IS 'external events'`, plan.Changes[1].Cmd)

	commented := schema.NewView("events_v", from.Def).SetSchema(s).AddAttrs(&schema.Comment{Text: "events"})
	plan, err = DefaultPlan.PlanChanges(context.Background(), "comment view", []schema.Change{
		&schema.ModifyView{From: schema.NewView("events_v", from.Def).SetSchema(s), To: commented},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 1)
	require.Equal(t, `COMMENT ON VIEW "analytics"."events_v" IS 'events'`, plan.Changes[0].Cmd)
}

func TestPlanMaterializedViews(t *testing.T) {
	s := schema.New("analytics")
	id := schema.NewIntColumn("event_id", "bigint").AddAttrs(&DistributionKey{})
	created := schema.NewTimeColumn("created_at", "timestamp without time zone")
	m := NewMaterializedView("events_mv", "SELECT event_id, created_at FROM analytics.events").
		SetSchema(s).
		AddColumns(id, created).
		AddAttrs(
			&DistributionStyle{V: "KEY"},
			&SortKey{Type: "COMPOUND", Columns: []*schema.Column{created, id}},
			&MaterializedViewOptions{AutoRefresh: true},
			&schema.Comment{Text: "event projection"},
		)
	plan, err := DefaultPlan.PlanChanges(context.Background(), "add materialized view", []schema.Change{
		&schema.AddObject{O: m},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 2)
	require.Equal(t, `CREATE MATERIALIZED VIEW "analytics"."events_mv" DISTSTYLE KEY DISTKEY ("event_id") SORTKEY ("created_at", "event_id") AUTO REFRESH YES AS SELECT event_id, created_at FROM analytics.events`, plan.Changes[0].Cmd)
	require.Equal(t, `DROP MATERIALIZED VIEW "analytics"."events_mv"`, plan.Changes[0].Reverse)
	require.Equal(t, `COMMENT ON VIEW "analytics"."events_mv" IS 'event projection'`, plan.Changes[1].Cmd)

	auto := NewMaterializedView("automatic_mv", "SELECT event_id FROM analytics.events").
		SetSchema(s).
		AddAttrs(&DistributionStyle{V: "AUTO"})
	plan, err = DefaultPlan.PlanChanges(context.Background(), "add automatic materialized view", []schema.Change{
		&schema.AddObject{O: auto},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		`CREATE MATERIALIZED VIEW "analytics"."automatic_mv" AS SELECT event_id FROM analytics.events`,
		`ALTER MATERIALIZED VIEW "analytics"."automatic_mv" ALTER DISTSTYLE AUTO`,
	}, planCommands(plan))

	from := NewMaterializedView("events_mv", m.Def).
		SetSchema(s).
		AddColumns(
			schema.NewIntColumn("event_id", "bigint").AddAttrs(&DistributionKey{}),
			schema.NewTimeColumn("created_at", "timestamp without time zone"),
		).
		AddAttrs(
			&DistributionStyle{V: "KEY"},
			&SortKey{Type: "COMPOUND", Columns: []*schema.Column{{Name: "created_at"}}},
		)
	to := NewMaterializedView("events_mv", m.Def).
		SetSchema(s).
		AddColumns(
			schema.NewIntColumn("event_id", "bigint"),
			schema.NewTimeColumn("created_at", "timestamp without time zone"),
		).
		AddAttrs(
			&DistributionStyle{V: "ALL"},
			&MaterializedViewOptions{AutoRefresh: true},
			&schema.Comment{Text: "event projection"},
		)
	plan, err = DefaultPlan.PlanChanges(context.Background(), "alter materialized view", []schema.Change{
		&schema.ModifyObject{From: from, To: to},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		`ALTER MATERIALIZED VIEW "analytics"."events_mv" ALTER DISTSTYLE ALL`,
		`ALTER MATERIALIZED VIEW "analytics"."events_mv" ALTER SORTKEY NONE`,
		`ALTER MATERIALIZED VIEW "analytics"."events_mv" AUTO REFRESH YES`,
		`COMMENT ON VIEW "analytics"."events_mv" IS 'event projection'`,
	}, planCommands(plan))
}

func TestPlanMaterializedViewReplacementClosure(t *testing.T) {
	current := schema.New("analytics")
	base := NewMaterializedView("base_mv", "SELECT id FROM analytics.events").SetSchema(current)
	child := NewMaterializedView("child_mv", "SELECT id FROM analytics.base_mv").SetSchema(current).AddDeps(base)
	view := schema.NewView("child_v", "SELECT id FROM analytics.child_mv").SetSchema(current).AddDeps(child)
	current.AddObjects(base, child).AddViews(view)

	desired := schema.New("analytics")
	replacement := NewMaterializedView("base_mv", "SELECT id, name FROM analytics.events").SetSchema(desired)
	unchangedChild := NewMaterializedView("child_mv", child.Def).SetSchema(desired).AddDeps(replacement)
	unchangedView := schema.NewView("child_v", view.Def).SetSchema(desired).AddDeps(unchangedChild)
	desired.AddObjects(replacement, unchangedChild).AddViews(unchangedView)

	plan, err := DefaultPlan.PlanChanges(context.Background(), "replace materialized closure", []schema.Change{
		&schema.ModifyObject{From: base, To: replacement},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		`DROP VIEW "analytics"."child_v"`,
		`DROP MATERIALIZED VIEW "analytics"."child_mv"`,
		`DROP MATERIALIZED VIEW "analytics"."base_mv"`,
		`CREATE MATERIALIZED VIEW "analytics"."base_mv" AS SELECT id, name FROM analytics.events`,
		`CREATE MATERIALIZED VIEW "analytics"."child_mv" AS SELECT id FROM analytics.base_mv`,
		`CREATE VIEW "analytics"."child_v" AS SELECT id FROM analytics.child_mv`,
	}, planCommands(plan))
}

func TestPlanUnsafeViewReplacement(t *testing.T) {
	s := schema.New("analytics")
	base := schema.NewView("base_v", "SELECT id FROM analytics.events").
		SetSchema(s).
		AddColumns(schema.NewIntColumn("id", "bigint"))
	dependent := schema.NewView("dependent_v", "SELECT id FROM analytics.base_v").
		SetSchema(s).
		AddColumns(schema.NewIntColumn("id", "bigint")).
		AddDeps(base)
	replacement := schema.NewView("base_v", "SELECT id, name FROM analytics.events").
		SetSchema(s).
		AddColumns(
			schema.NewIntColumn("id", "bigint"),
			schema.NewColumn("name").SetType(&schema.StringType{T: "character varying", Size: 128}),
		)
	replacementDependent := schema.NewView("dependent_v", "SELECT id FROM analytics.base_v").
		SetSchema(s).
		AddColumns(schema.NewIntColumn("id", "bigint")).
		AddDeps(replacement)

	plan, err := DefaultPlan.PlanChanges(context.Background(), "recreate views", []schema.Change{
		&schema.ModifyView{From: base, To: replacement},
		&schema.DropView{V: dependent},
		&schema.AddView{V: replacementDependent},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 4)
	require.Equal(t, `DROP VIEW "analytics"."dependent_v"`, plan.Changes[0].Cmd)
	require.Equal(t, `DROP VIEW "analytics"."base_v"`, plan.Changes[1].Cmd)
	require.Equal(t, `CREATE VIEW "analytics"."base_v" ("id", "name") AS SELECT id, name FROM analytics.events`, plan.Changes[2].Cmd)
	require.Equal(t, `CREATE VIEW "analytics"."dependent_v" ("id") AS SELECT id FROM analytics.base_v`, plan.Changes[3].Cmd)
}

func TestPlanUnsafeViewReplacementRecreatesUnchangedDependents(t *testing.T) {
	current := schema.New("analytics")
	base := schema.NewView("base_v", "SELECT id FROM analytics.events").
		SetSchema(current).
		AddColumns(schema.NewIntColumn("id", "bigint"))
	dependent := schema.NewView("dependent_v", "SELECT id FROM analytics.base_v").
		SetSchema(current).
		AddColumns(schema.NewIntColumn("id", "bigint")).
		AddDeps(base)
	current.AddViews(base, dependent)

	desired := schema.New("analytics")
	replacement := schema.NewView("base_v", "SELECT id, name FROM analytics.events").
		SetSchema(desired).
		AddColumns(
			schema.NewIntColumn("id", "bigint"),
			schema.NewColumn("name").SetType(&schema.StringType{T: "character varying", Size: 128}),
		)
	unchanged := schema.NewView("dependent_v", dependent.Def).
		SetSchema(desired).
		AddColumns(schema.NewIntColumn("id", "bigint")).
		AddDeps(replacement)
	desired.AddViews(replacement, unchanged)

	plan, err := DefaultPlan.PlanChanges(context.Background(), "recreate dependent closure", []schema.Change{
		&schema.ModifyView{From: base, To: replacement},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 4)
	require.Equal(t, `DROP VIEW "analytics"."dependent_v"`, plan.Changes[0].Cmd)
	require.Equal(t, `DROP VIEW "analytics"."base_v"`, plan.Changes[1].Cmd)
	require.Equal(t, `CREATE VIEW "analytics"."base_v" ("id", "name") AS SELECT id, name FROM analytics.events`, plan.Changes[2].Cmd)
	require.Equal(t, `CREATE VIEW "analytics"."dependent_v" ("id") AS SELECT id FROM analytics.base_v`, plan.Changes[3].Cmd)
}

func TestPlanTableConstraintsAndIdentity(t *testing.T) {
	s := schema.New("analytics")
	id := schema.NewIntColumn("id", "bigint").AddAttrs(&Identity{Generation: "BY DEFAULT", Seed: 100, Step: 10})
	email := schema.NewColumn("email").SetType(&schema.StringType{T: "varchar", Size: 255})
	accountPK := schema.NewIntColumn("account_id", "bigint")
	accountID := schema.NewIntColumn("account_id", "bigint")
	accounts := schema.NewTable("accounts").SetSchema(s).AddColumns(accountPK).
		SetPrimaryKey(schema.NewPrimaryKey(accountPK).SetName("accounts_pkey"))
	events := schema.NewTable("events").SetSchema(s).AddColumns(id, email, accountID).
		SetPrimaryKey(schema.NewPrimaryKey(id).SetName("events_pkey")).
		AddIndexes(schema.NewUniqueIndex("events_email_key").AddColumns(email)).
		AddForeignKeys(schema.NewForeignKey("events_account_id_fkey").AddColumns(accountID).SetRefTable(accounts).AddRefColumns(accountPK))

	plan, err := DefaultPlan.PlanChanges(context.Background(), "constraints", []schema.Change{&schema.AddTable{T: events}}, func(o *migrate.PlanOptions) {
		o.Indent = "  "
	})
	require.NoError(t, err)
	require.Equal(t, `CREATE TABLE "analytics"."events" (
  "id" bigint GENERATED BY DEFAULT AS IDENTITY (100, 10) NOT NULL,
  "email" character varying(255) NOT NULL,
  "account_id" bigint NOT NULL,
  CONSTRAINT "events_pkey" PRIMARY KEY ("id"),
  CONSTRAINT "events_email_key" UNIQUE ("email"),
  CONSTRAINT "events_account_id_fkey" FOREIGN KEY ("account_id") REFERENCES "analytics"."accounts" ("account_id")
)`, plan.Changes[0].Cmd)
}

func TestIdentity(t *testing.T) {
	for _, tt := range []struct {
		expr       string
		generation string
		seed, step int64
		ok         bool
	}{
		{`"identity"(445178, 0, '1,1'::text)`, "ALWAYS", 1, 1, true},
		{`"default_identity"(445178, 0, '-10,5'::text)`, "BY DEFAULT", -10, 5, true},
		{`getdate()`, "", 0, 0, false},
	} {
		id, ok := parseIdentity(tt.expr)
		require.Equal(t, tt.ok, ok)
		if ok {
			require.Equal(t, tt.generation, id.Generation)
			require.Equal(t, tt.seed, id.Seed)
			require.Equal(t, tt.step, id.Step)
		}
	}
}

func TestPlanModifyConstraints(t *testing.T) {
	ns := schema.New("analytics")
	id := schema.NewIntColumn("id", "bigint")
	email := schema.NewStringColumn("email", "text")
	table := schema.NewTable("events").SetSchema(ns).AddColumns(id, email)
	pk := schema.NewPrimaryKey(id).SetName("events_pkey")
	uq := schema.NewUniqueIndex("events_email_key").AddColumns(email)
	plan, err := DefaultPlan.PlanChanges(context.Background(), "constraints", []schema.Change{
		&schema.ModifyTable{T: table, Changes: []schema.Change{
			&schema.AddPrimaryKey{P: pk},
			&schema.AddIndex{I: uq},
			&schema.DropIndex{I: uq},
			&schema.DropPrimaryKey{P: pk},
		}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		`ALTER TABLE "analytics"."events" ADD CONSTRAINT "events_pkey" PRIMARY KEY ("id")`,
		`ALTER TABLE "analytics"."events" ADD CONSTRAINT "events_email_key" UNIQUE ("email")`,
		`ALTER TABLE "analytics"."events" DROP CONSTRAINT "events_email_key"`,
		`ALTER TABLE "analytics"."events" DROP CONSTRAINT "events_pkey"`,
	}, changeCommands(plan))

	id.Type.Null = true
	_, err = DefaultPlan.PlanChanges(context.Background(), "bad primary key", []schema.Change{
		&schema.ModifyTable{T: table, Changes: []schema.Change{&schema.AddPrimaryKey{P: pk}}},
	})
	require.ErrorContains(t, err, "PRIMARY KEY columns must be NOT NULL")
}

func changeCommands(plan *migrate.Plan) []string {
	commands := make([]string, len(plan.Changes))
	for i, change := range plan.Changes {
		commands[i] = change.Cmd
	}
	return commands
}

func TestDiffIgnoresAutomaticEncoding(t *testing.T) {
	s := schema.New("analytics")
	from := schema.NewTable("events").SetSchema(s).AddColumns(schema.NewIntColumn("id", "int").AddAttrs(&Encoding{Type: "AZ64"}))
	to := schema.NewTable("events").SetSchema(s).AddColumns(schema.NewIntColumn("id", "integer"))
	changes, err := DefaultDiff.SchemaDiff(schema.New("analytics").AddTables(from), schema.New("analytics").AddTables(to))
	require.NoError(t, err)
	require.Empty(t, changes)
}

func TestDiffNormalizesDefaultCharacterSizes(t *testing.T) {
	s := schema.New("analytics")
	from := schema.NewTable("events").SetSchema(s).AddColumns(
		schema.NewColumn("name").SetType(&schema.StringType{T: "character varying", Size: 256}),
		schema.NewColumn("code").SetType(&schema.StringType{T: "character", Size: 1}),
	)
	to := schema.NewTable("events").SetSchema(s).AddColumns(
		schema.NewColumn("name").SetType(&schema.StringType{T: "varchar"}),
		schema.NewColumn("code").SetType(&schema.StringType{T: "char"}),
	)
	changes, err := DefaultDiff.SchemaDiff(schema.New("analytics").AddTables(from), schema.New("analytics").AddTables(to))
	require.NoError(t, err)
	require.Empty(t, changes)
}

func TestDiffTableRoundTrip(t *testing.T) {
	fromSchema := schema.New("analytics")
	fromID := schema.NewIntColumn("id", "bigint").AddAttrs(&Identity{Generation: "ALWAYS", Seed: 1, Step: 1})
	fromEmail := schema.NewColumn("email").SetType(&schema.StringType{T: "varchar", Size: 255})
	from := schema.NewTable("events").SetSchema(fromSchema).AddColumns(fromID, fromEmail).
		SetPrimaryKey(schema.NewPrimaryKey(fromID).SetName("events_pkey")).
		AddIndexes(schema.NewUniqueIndex("events_email_key").AddColumns(fromEmail))

	toSchema := schema.New("analytics")
	toID := schema.NewIntColumn("id", "bigint").AddAttrs(&Identity{Generation: "always", Seed: 1, Step: 1})
	toEmail := schema.NewColumn("email").SetType(&schema.StringType{T: "varchar", Size: 255})
	to := schema.NewTable("events").SetSchema(toSchema).AddColumns(toID, toEmail).
		SetPrimaryKey(schema.NewPrimaryKey(toID)).
		AddIndexes(schema.NewUniqueIndex("").AddColumns(toEmail))

	changes, err := DefaultDiff.SchemaDiff(fromSchema.AddTables(from), toSchema.AddTables(to))
	require.NoError(t, err)
	require.Empty(t, changes)
}

func TestPlanAlterPhysicalAttributes(t *testing.T) {
	fromSchema := schema.New("analytics")
	fromID := schema.NewIntColumn("id", "bigint").AddAttrs(&Encoding{Type: "AZ64"})
	fromCreated := schema.NewTimeColumn("created_at", "timestamp")
	from := schema.NewTable("events").SetSchema(fromSchema).
		AddColumns(fromID, fromCreated).
		AddAttrs(&DistributionStyle{V: "EVEN"}, &SortKey{Type: "AUTO"})
	fromSchema.AddTables(from)

	toSchema := schema.New("analytics")
	toID := schema.NewIntColumn("id", "bigint").AddAttrs(&Encoding{Type: "ZSTD"}, &DistributionKey{})
	toCreated := schema.NewTimeColumn("created_at", "timestamp")
	to := schema.NewTable("events").SetSchema(toSchema).
		AddColumns(toID, toCreated).
		AddAttrs(
			&DistributionStyle{V: "KEY"},
			&SortKey{Type: "COMPOUND", Columns: []*schema.Column{toCreated}},
		)
	toSchema.AddTables(to)

	changes, err := DefaultDiff.SchemaDiff(fromSchema, toSchema)
	require.NoError(t, err)
	plan, err := DefaultPlan.PlanChanges(context.Background(), "physical attributes", changes)
	require.NoError(t, err)
	require.Equal(t, []string{
		`ALTER TABLE "analytics"."events" ALTER COMPOUND SORTKEY ("created_at")`,
		`ALTER TABLE "analytics"."events" ALTER DISTSTYLE KEY DISTKEY "id"`,
		`ALTER TABLE "analytics"."events" ALTER COLUMN "id" ENCODE ZSTD`,
	}, changeCommands(plan))
	require.Equal(t, `ALTER TABLE "analytics"."events" ALTER SORTKEY AUTO`, plan.Changes[0].Reverse)
	require.Equal(t, `ALTER TABLE "analytics"."events" ALTER DISTSTYLE EVEN`, plan.Changes[1].Reverse)
	require.Empty(t, plan.Changes[2].Reverse)
	require.False(t, plan.Reversible)
}

func TestPlanAlterDistributionKey(t *testing.T) {
	fromSchema := schema.New("analytics")
	fromID := schema.NewIntColumn("id", "bigint").AddAttrs(&DistributionKey{})
	fromAccount := schema.NewIntColumn("account_id", "bigint")
	from := schema.NewTable("events").SetSchema(fromSchema).
		AddColumns(fromID, fromAccount).
		AddAttrs(&DistributionStyle{V: "KEY"})
	fromSchema.AddTables(from)

	toSchema := schema.New("analytics")
	toID := schema.NewIntColumn("id", "bigint")
	toAccount := schema.NewIntColumn("account_id", "bigint").AddAttrs(&DistributionKey{})
	to := schema.NewTable("events").SetSchema(toSchema).
		AddColumns(toID, toAccount).
		AddAttrs(&DistributionStyle{V: "KEY"})
	toSchema.AddTables(to)

	changes, err := DefaultDiff.SchemaDiff(fromSchema, toSchema)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	mod := changes[0].(*schema.ModifyTable)
	require.Len(t, mod.Changes, 1, "DISTKEY changes must be owned by the table-level distribution change")
	_, ok := mod.Changes[0].(*schema.ModifyAttr)
	require.True(t, ok)

	plan, err := DefaultPlan.PlanChanges(context.Background(), "distribution key", changes)
	require.NoError(t, err)
	require.Equal(t, []string{
		`ALTER TABLE "analytics"."events" ALTER DISTSTYLE KEY DISTKEY "account_id"`,
	}, changeCommands(plan))
	require.Equal(t, `ALTER TABLE "analytics"."events" ALTER DISTSTYLE KEY DISTKEY "id"`, plan.Changes[0].Reverse)
	require.True(t, plan.Reversible)
}

func TestPlanAlterPhysicalAttributesRejectsUnsupported(t *testing.T) {
	t.Run("distribution_target_mismatch", func(t *testing.T) {
		ns := schema.New("analytics")
		id := schema.NewIntColumn("id", "bigint")
		table := schema.NewTable("events").SetSchema(ns).AddColumns(id).
			AddAttrs(&DistributionStyle{V: "EVEN"})
		_, err := DefaultPlan.PlanChanges(context.Background(), "distribution", []schema.Change{
			&schema.ModifyTable{T: table, Changes: []schema.Change{
				&schema.ModifyAttr{
					From: &distribution{Style: "AUTO"},
					To:   &distribution{Style: "KEY", Key: "id"},
				},
			}},
		})
		require.ErrorContains(t, err, "does not match target table state")
	})

	t.Run("interleaved_target", func(t *testing.T) {
		ns := schema.New("analytics")
		id := schema.NewIntColumn("id", "bigint")
		table := schema.NewTable("events").SetSchema(ns).AddColumns(id).
			AddAttrs(&SortKey{Type: "INTERLEAVED", Columns: []*schema.Column{id}})
		_, err := DefaultPlan.PlanChanges(context.Background(), "interleaved", []schema.Change{
			&schema.ModifyTable{T: table, Changes: []schema.Change{
				&schema.ModifyAttr{
					From: &SortKey{Type: "COMPOUND", Columns: []*schema.Column{id}},
					To:   &SortKey{Type: "INTERLEAVED", Columns: []*schema.Column{id}},
				},
			}},
		})
		require.ErrorContains(t, err, "cannot create an interleaved sort key")
	})

	t.Run("encoding_on_interleaved", func(t *testing.T) {
		ns := schema.New("analytics")
		from := schema.NewIntColumn("id", "bigint").AddAttrs(&Encoding{Type: "AZ64"})
		to := schema.NewIntColumn("id", "bigint").AddAttrs(&Encoding{Type: "ZSTD"})
		table := schema.NewTable("events").SetSchema(ns).AddColumns(to).
			AddAttrs(&SortKey{Type: "INTERLEAVED", Columns: []*schema.Column{to}})
		_, err := DefaultPlan.PlanChanges(context.Background(), "encoding", []schema.Change{
			&schema.ModifyTable{T: table, Changes: []schema.Change{
				&schema.ModifyColumn{From: from, To: to, Change: schema.ChangeAttr},
			}},
		})
		require.ErrorContains(t, err, "encoding is not supported for tables with interleaved sort keys")
	})

	t.Run("reset_encoding", func(t *testing.T) {
		ns := schema.New("analytics")
		from := schema.NewIntColumn("id", "bigint").AddAttrs(&Encoding{Type: "AZ64"})
		to := schema.NewIntColumn("id", "bigint")
		table := schema.NewTable("events").SetSchema(ns).AddColumns(to)
		_, err := DefaultPlan.PlanChanges(context.Background(), "encoding", []schema.Change{
			&schema.ModifyTable{T: table, Changes: []schema.Change{
				&schema.ModifyColumn{From: from, To: to, Change: schema.ChangeAttr},
			}},
		})
		require.ErrorContains(t, err, "requires table-level ENCODE AUTO support")
	})
}

func TestPlanAlterVarchar(t *testing.T) {
	fromSchema := schema.New("analytics")
	fromColumn := schema.NewStringColumn("payload", "varchar").SetType(&schema.StringType{T: "varchar", Size: 128})
	from := schema.NewTable("events").SetSchema(fromSchema).AddColumns(fromColumn)
	fromSchema.AddTables(from)

	toSchema := schema.New("analytics")
	toColumn := schema.NewStringColumn("payload", "varchar").SetType(&schema.StringType{T: "varchar", Size: 1024})
	to := schema.NewTable("events").SetSchema(toSchema).AddColumns(toColumn)
	toSchema.AddTables(to)

	changes, err := DefaultDiff.SchemaDiff(fromSchema, toSchema)
	require.NoError(t, err)
	plan, err := DefaultPlan.PlanChanges(context.Background(), "widen varchar", changes)
	require.NoError(t, err)
	require.Equal(t, []string{
		`ALTER TABLE "analytics"."events" ALTER COLUMN "payload" TYPE character varying(1024)`,
	}, changeCommands(plan))
	require.False(t, plan.Transactional)
	require.False(t, plan.Reversible)
	require.Empty(t, plan.Changes[0].Reverse)
}

func TestPlanAlterVarcharRejectsUnsupported(t *testing.T) {
	tests := []struct {
		name      string
		from, to  *schema.Column
		configure func(*schema.Table)
		want      string
	}{
		{
			name: "shrink",
			from: schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 1024}),
			to:   schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 128}),
			want: "can only increase safely",
		},
		{
			name: "non_varchar",
			from: schema.NewIntColumn("payload", "integer"),
			to:   schema.NewIntColumn("payload", "bigint"),
			want: "supports only VARCHAR",
		},
		{
			name: "default",
			from: schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 128}).SetDefault(&schema.Literal{V: "unknown"}),
			to:   schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 1024}).SetDefault(&schema.Literal{V: "unknown"}),
			want: "with a default",
		},
		{
			name: "encoding",
			from: schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 128}).AddAttrs(&Encoding{Type: "BYTEDICT"}),
			to:   schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 1024}).AddAttrs(&Encoding{Type: "BYTEDICT"}),
			want: "with BYTEDICT encoding",
		},
		{
			name: "primary_key",
			from: schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 128}),
			to:   schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 1024}),
			configure: func(t *schema.Table) {
				t.SetPrimaryKey(schema.NewPrimaryKey(t.Columns[0]).SetName("events_pkey"))
			},
			want: "constrained VARCHAR",
		},
		{
			name: "too_large",
			from: schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 128}),
			to:   schema.NewColumn("payload").SetType(&schema.StringType{T: "varchar", Size: 65536}),
			want: "exceeds the maximum",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := schema.New("analytics")
			table := schema.NewTable("events").SetSchema(ns).AddColumns(tt.to)
			if tt.configure != nil {
				tt.configure(table)
			}
			_, err := DefaultPlan.PlanChanges(context.Background(), "alter varchar", []schema.Change{
				&schema.ModifyTable{T: table, Changes: []schema.Change{
					&schema.ModifyColumn{From: tt.from, To: tt.to, Change: schema.ChangeType},
				}},
			})
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func commentText(attrs []schema.Attr) string {
	for _, attr := range attrs {
		if c, ok := attr.(*schema.Comment); ok {
			return c.Text
		}
	}
	return ""
}

func showRelationsRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"database_name",
		"schema_name",
		"table_name",
		"table_type",
		"table_acl",
		"remarks",
		"owner",
		"last_altered_time",
		"last_modified_time",
		"dist_style",
		"table_subtype",
	})
}

func planCommands(plan *migrate.Plan) []string {
	commands := make([]string, len(plan.Changes))
	for i, change := range plan.Changes {
		commands[i] = change.Cmd
	}
	return commands
}

func mustFormatType(t *testing.T, typ schema.Type) string {
	t.Helper()
	formatted, err := FormatType(typ)
	require.NoError(t, err)
	return formatted
}

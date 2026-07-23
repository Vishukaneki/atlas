// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package redshift

import (
	"strings"
	"testing"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/schema"
	"github.com/stretchr/testify/require"
)

func TestSQLSpec(t *testing.T) {
	var s schema.Schema
	err := EvalHCLBytes([]byte(`
schema "analytics" {
  comment = "warehouse schema"
}

table "accounts" {
  schema = schema.analytics
  column "id" {
    type = bigint
    identity {
      generated = ALWAYS
    }
  }
  column "email" {
    type    = varchar(128)
    encode  = ZSTD
    comment = "account email"
  }
  primary_key "accounts_pkey" {
    columns = [column.id]
  }
  unique "accounts_email_key" {
    columns = [column.email]
  }
  dist_style = EVEN
  comment    = "accounts dimension"
}

table "events" {
  schema = schema.analytics
  column "id" {
    type = bigint
    identity {
      generated = BY_DEFAULT
      seed      = 100
      step      = 10
    }
  }
  column "account_id" {
    type     = bigint
    encode   = AZ64
    dist_key = true
  }
  column "created_at" {
    type    = timestamp
    default = sql("getdate()")
    encode  = AZ64
  }
  primary_key "events_pkey" {
    columns = [column.id]
  }
  foreign_key "events_account_id_fkey" {
    columns     = [column.account_id]
    ref_columns = [table.accounts.column.id]
  }
  dist_style = KEY
  sort_key {
    type    = COMPOUND
    columns = [column.created_at, column.account_id]
  }
}
`), &s, nil)
	require.NoError(t, err)
	require.Equal(t, "analytics", s.Name)
	require.Equal(t, "warehouse schema", commentText(s.Attrs))
	require.Len(t, s.Tables, 2)

	accounts, ok := s.Table("accounts")
	require.True(t, ok)
	require.Equal(t, "EVEN", distStyle(accounts))
	require.Equal(t, "accounts dimension", commentText(accounts.Attrs))
	require.Equal(t, "accounts_pkey", accounts.PrimaryKey.Name)
	require.True(t, accounts.PrimaryKey.Unique)
	require.Len(t, accounts.Indexes, 1)
	require.Equal(t, "accounts_email_key", accounts.Indexes[0].Name)
	require.True(t, accounts.Indexes[0].Unique)
	var enc Encoding
	require.True(t, sqlx.Has(accounts.Columns[1].Attrs, &enc))
	require.Equal(t, "ZSTD", enc.Type)
	require.Equal(t, "account email", commentText(accounts.Columns[1].Attrs))

	events, ok := s.Table("events")
	require.True(t, ok)
	id, ok := identity(events.Columns[0].Attrs)
	require.True(t, ok)
	require.Equal(t, &Identity{Generation: "BY DEFAULT", Seed: 100, Step: 10}, id)
	require.True(t, hasDistKey(events.Columns[1].Attrs))
	require.Equal(t, "getdate()", events.Columns[2].Default.(*schema.RawExpr).X)
	key := sortKey(events)
	require.Equal(t, "COMPOUND", key.Type)
	require.Equal(t, []string{"created_at", "account_id"}, []string{key.Columns[0].Name, key.Columns[1].Name})
	require.Len(t, events.ForeignKeys, 1)
	require.Same(t, accounts, events.ForeignKeys[0].RefTable)
	require.Same(t, accounts.Columns[0], events.ForeignKeys[0].RefColumns[0])
}

func TestSQLSpecRoundTrip(t *testing.T) {
	desired := codecTestSchema()
	hcl, err := MarshalHCL(desired)
	require.NoError(t, err)
	for _, fragment := range []string{
		`primary_key "accounts_pkey"`,
		`unique "accounts_email_key"`,
		`generated = BY_DEFAULT`,
		`dist_style = KEY`,
		`type    = COMPOUND`,
	} {
		require.Contains(t, string(hcl), fragment)
	}
	var actual schema.Schema
	require.NoError(t, EvalHCLBytes(hcl, &actual, nil))
	changes, err := DefaultDiff.SchemaDiff(&actual, desired)
	require.NoError(t, err)
	require.Empty(t, changes)
}

func TestSQLSpecViews(t *testing.T) {
	var desired schema.Realm
	err := EvalHCLBytes([]byte(`
schema "analytics" {}

table "events" {
  schema = schema.analytics
  column "id" {
    type = bigint
  }
}

view "events_v" {
  schema = schema.analytics
  as     = "SELECT id FROM analytics.events"
  depends_on = [table.events]
  comment    = "bound view"
}

view "external_events_v" {
  schema            = schema.analytics
  as                = "SELECT id FROM spectrum.events"
  no_schema_binding = true
}
`), &desired, nil)
	require.NoError(t, err)
	require.Len(t, desired.Schemas, 1)
	s := desired.Schemas[0]
	require.Len(t, s.Views, 2)
	require.Equal(t, []schema.Object{s.Tables[0]}, s.Views[0].Deps)
	require.True(t, hasNoSchemaBinding(s.Views[1].Attrs))

	hcl, err := MarshalHCL(&desired)
	require.NoError(t, err)
	require.Contains(t, string(hcl), "no_schema_binding = true")
	require.Contains(t, string(hcl), "depends_on = [table.events]")

	var actual schema.Realm
	require.NoError(t, EvalHCLBytes(hcl, &actual, nil))
	changes, err := DefaultDiff.RealmDiff(&actual, &desired)
	require.NoError(t, err)
	require.Empty(t, changes, "HCL source positions must not create view drift")
}

func TestSQLSpecMaterializedViews(t *testing.T) {
	var desired schema.Realm
	err := EvalHCLBytes([]byte(`
schema "analytics" {}

table "events" {
  schema = schema.analytics
  column "id" {
    type = bigint
  }
}

materialized_view "events_mv" {
  schema       = schema.analytics
  as           = "SELECT id FROM analytics.events"
  auto_refresh = true
  dist_style   = KEY
  dist_key     = "id"
  sort_key     = ["id"]
  depends_on   = [table.events]
  comment      = "event projection"
}

materialized_view "recent_events_mv" {
  schema     = schema.analytics
  as         = "SELECT id FROM analytics.events_mv WHERE id > 0"
  dist_style = "AUTO"
  depends_on = [materialized_view.events_mv]
}
`), &desired, nil)
	require.NoError(t, err)
	require.Len(t, desired.Schemas, 1)
	s := desired.Schemas[0]
	require.Len(t, s.Objects, 2)
	events, ok := findMaterializedView(s, "events_mv")
	require.True(t, ok)
	require.True(t, materializedOptions(events).AutoRefresh)
	require.Equal(t, "KEY", materializedDistStyle(events))
	require.Equal(t, "id", materializedDistKey(events))
	require.Equal(t, "COMPOUND", materializedSortKey(events).Type)
	require.Equal(t, "event projection", commentText(events.Attrs))
	require.Equal(t, []schema.Object{s.Tables[0]}, events.Deps)
	recent, ok := findMaterializedView(s, "recent_events_mv")
	require.True(t, ok)
	require.Equal(t, "AUTO", materializedDistStyle(recent))
	require.Equal(t, []schema.Object{events}, recent.Deps)

	hcl, err := MarshalHCL(&desired)
	require.NoError(t, err)
	for _, fragment := range []string{
		`materialized_view "events_mv"`,
		`auto_refresh = true`,
		`dist_style   = "KEY"`,
		`dist_key     = "id"`,
		`sort_key     = ["id"]`,
		`depends_on   = [table.events]`,
		`depends_on = [materialized_view.events_mv]`,
	} {
		require.Contains(t, string(hcl), fragment)
	}
	var actual schema.Realm
	require.NoError(t, EvalHCLBytes(hcl, &actual, nil))
	changes, err := DefaultDiff.RealmDiff(&actual, &desired)
	require.NoError(t, err)
	require.Empty(t, changes, "inspected result-column types are intentionally not HCL inputs")
}

func TestSQLSpecRejectsInvalidMaterializedViews(t *testing.T) {
	for _, tt := range []struct {
		name, attributes, want string
	}{
		{
			name:       "key_without_distkey",
			attributes: "dist_style = KEY",
			want:       "DISTSTYLE KEY without a DISTKEY",
		},
		{
			name: "distkey_with_even",
			attributes: `dist_style = EVEN
  dist_key = "id"`,
			want: "uses DISTSTYLE EVEN with a DISTKEY",
		},
		{
			name:       "unknown_backup",
			attributes: "backup = false",
			want:       "unsupported attribute materialized_view.events_mv.backup",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hcl := `schema "analytics" {}
materialized_view "events_mv" {
  schema = schema.analytics
  as     = "SELECT 1 AS id"
  ` + tt.attributes + `
}`
			var s schema.Schema
			err := EvalHCLBytes([]byte(hcl), &s, nil)
			require.ErrorContains(t, err, tt.want)
		})
	}

	var r schema.Realm
	err := EvalHCLBytes([]byte(`
schema "analytics" {}
materialized_view "base_mv" {
  schema = schema.analytics
  as = "SELECT 1 AS id"
}
materialized_view "child_mv" {
  schema = schema.analytics
  as = "SELECT id FROM analytics.base_mv"
  auto_refresh = true
  depends_on = [materialized_view.base_mv]
}
`), &r, nil)
	require.ErrorContains(t, err, "cannot enable auto_refresh when it depends on another materialized view")
}

func TestSQLSpecRejectsUnsupported(t *testing.T) {
	for _, tt := range []struct {
		name, body, want string
	}{
		{
			name: "index",
			body: `index "idx" {
  columns = [column.id]
}`,
			want: "secondary indexes are not supported",
		},
		{
			name: "check",
			body: `check "positive" {
  expr = "id > 0"
}`,
			want: "CHECK constraints are not supported",
		},
		{
			name: "column_attribute",
			body: `collate = "case_insensitive"`,
			want: "unsupported attribute column.id.collate",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hcl := `schema "analytics" {}
table "events" {
  schema = schema.analytics
  column "id" {
    type = bigint
    ` + tt.body + `
  }
}`
			if tt.name != "column_attribute" {
				hcl = `schema "analytics" {}
table "events" {
  schema = schema.analytics
  column "id" {
    type = bigint
  }
  ` + tt.body + `
}`
			}
			var s schema.Schema
			err := EvalHCLBytes([]byte(hcl), &s, nil)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func codecTestSchema() *schema.Schema {
	s := schema.New("analytics").AddAttrs(&schema.Comment{Text: "warehouse schema"})
	accountID := schema.NewIntColumn("id", "bigint").AddAttrs(&Identity{Generation: "ALWAYS", Seed: 1, Step: 1})
	email := schema.NewColumn("email").
		SetType(&schema.StringType{T: "character varying", Size: 128}).
		AddAttrs(&Encoding{Type: "ZSTD"}, &schema.Comment{Text: "account email"})
	accounts := schema.NewTable("accounts").SetSchema(s).
		AddColumns(accountID, email).
		SetPrimaryKey(schema.NewPrimaryKey(accountID).SetName("accounts_pkey")).
		AddIndexes(schema.NewUniqueIndex("accounts_email_key").AddColumns(email)).
		AddAttrs(&DistributionStyle{V: "EVEN"}, &schema.Comment{Text: "accounts dimension"})

	eventID := schema.NewIntColumn("id", "bigint").AddAttrs(&Identity{Generation: "BY DEFAULT", Seed: 100, Step: 10})
	accountRef := schema.NewIntColumn("account_id", "bigint").AddAttrs(&DistributionKey{}, &Encoding{Type: "AZ64"})
	createdAt := schema.NewTimeColumn("created_at", "timestamp without time zone").
		SetDefault(&schema.RawExpr{X: "getdate()"}).
		AddAttrs(&Encoding{Type: "AZ64"})
	events := schema.NewTable("events").SetSchema(s).
		AddColumns(eventID, accountRef, createdAt).
		SetPrimaryKey(schema.NewPrimaryKey(eventID).SetName("events_pkey")).
		AddForeignKeys(schema.NewForeignKey("events_account_id_fkey").
			AddColumns(accountRef).
			SetRefTable(accounts).
			AddRefColumns(accountID)).
		AddAttrs(
			&DistributionStyle{V: "KEY"},
			&SortKey{Type: "COMPOUND", Columns: []*schema.Column{createdAt, accountRef}},
		)
	s.AddTables(accounts, events)
	return s
}

func TestTypeRegistryRoundTrip(t *testing.T) {
	for _, raw := range []string{
		"boolean", "smallint", "integer", "bigint", "real", "double precision",
		"decimal(18,2)", "character(8)", "character varying(128)", "date",
		"time without time zone", "time with time zone", "timestamp without time zone",
		"timestamp with time zone", "varbyte(64)", "geometry", "geography", "super",
		"hllsketch", "interval year to month", "interval day to second",
	} {
		t.Run(strings.ReplaceAll(raw, " ", "_"), func(t *testing.T) {
			typ, err := ParseType(raw)
			require.NoError(t, err)
			spec, err := TypeRegistry.Convert(typ)
			require.NoError(t, err)
			got, err := TypeRegistry.Type(spec, nil)
			require.NoError(t, err)
			formatted, err := FormatType(got)
			require.NoError(t, err)
			require.Equal(t, raw, formatted)
		})
	}
}
